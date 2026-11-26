#!/usr/bin/env bash
# flash-serial.sh — flash a built bridge image over the core's SERIAL DFU
# bootloader: no buttons, no UF2 MSC drive roulette.
#
#   1. 1200-baud "touch" the running app's CDC port -> the Adafruit-core
#      line-coding hook jumps into the serial DFU bootloader (239a:002a),
#      which appears on a NEW ttyACMx.
#   2. adafruit-nrfutil (from PlatformIO's tool package) flashes the
#      Meshtastic-versioned DFU ZIP that scripts/build.sh emits.
#
# Usage:
#   scripts/flash-serial.sh [env]            # env: tether_bridge (default),
#                                            #        tether_beacon, tether_bridge_hb
#   APP_PORT=/dev/ttyACM1 scripts/flash-serial.sh tether_bridge
#
# If the touch fails (app dead / port missing / board wedged), power-cycle
# the board once and re-run. If the board comes up as an MSC drive instead
# (invalid app region), dd the matching .uf2 from .pio/build/<env>/ to it.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MESHFW="${MESHFW:-/tmp/meshfw}"
ENV="${1:-tether_bridge}"
VER="2.7.26.54e0d8d"
PKG="$MESHFW/.pio/build/$ENV/firmware-$ENV-$VER.zip"
NRFUTIL="$HOME/.platformio/packages/tool-adafruit-nrfutil"
if [ -z "${PYTHON:-}" ]; then
  for cand in python3 "$HOME/esp/bin/python" /tmp/esp/bin/python; do
    if "$cand" -c "import serial" 2>/dev/null; then PYTHON="$cand"; break; fi
  done
  PYTHON="${PYTHON:-python3}"
fi

[ -f "$PKG" ] || { echo "no DFU package $PKG — run scripts/build.sh -e $ENV first" >&2; exit 1; }

usb_id() {
  for d in /sys/bus/usb/devices/*; do
    [ -e "$d/idVendor" ] || continue
    v=$(cat "$d/idVendor"); p=$(cat "$d/idProduct")
    [ "$v" = "239a" ] && { echo "$v:$p"; return; }
  done
  echo none
}

port=${APP_PORT:-}
if [ -z "$port" ]; then
  port=$(ls /dev/ttyACM* 2>/dev/null | head -n +2 | tail -1 || true)   # heuristic: RAK is the later ACM
  [ -n "$port" ] || port=/dev/ttyACM1
fi

echo "==> 1200-baud touch on $port"
"$PYTHON" - "$port" <<'PY' || echo "   (touch failed — power-cycle the board and retry)"
import serial, sys, time
try:
    s = serial.Serial(sys.argv[1], 1200)
    s.dtr = False; s.rts = True
    time.sleep(0.5); s.close()
except Exception as e:
    sys.exit(f"touch: {e}")
PY

echo "==> waiting for serial DFU bootloader (239a:002a)"
for _ in $(seq 1 15); do
  sleep 2
  id=$(usb_id)
  echo "    $id"
  [[ "$id" == *002a* ]] && break
done
[[ "$id" == *002a* ]] || { echo "board not in DFU (got $id) — power-cycle and re-run" >&2; exit 1; }
sleep 4   # let the DFU CDC settle

# the DFU bootloader enumerates on a NEW ttyACMx — prefer the highest.
dport=$(ls /dev/ttyACM* 2>/dev/null | sort | tail -1)
echo "==> adafruit-nrfutil dfu serial -pkg $(basename "$PKG") -p $dport"
PYTHONPATH="$NRFUTIL/site-packages" "$PYTHON" "$NRFUTIL/adafruit-nrfutil.py" \
  dfu serial -pkg "$PKG" -p "$dport"

echo "==> waiting for the app to come up (239a:8029)"
for _ in $(seq 1 10); do
  sleep 2
  id=$(usb_id)
  echo "    $id"
  [[ "$id" == *8029* ]] && { echo "BOOTED OK — $ENV running"; exit 0; }
done
echo "WARN: board did not enumerate as 8029 (got $id) — check dmesg / re-run" >&2
exit 1
