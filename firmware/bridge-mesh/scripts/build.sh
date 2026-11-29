#!/usr/bin/env bash
# build.sh — build the Tether bridge inside Meshtastic's proven RAK4631
# build scaffold and emit UF2 images into bridge-mesh/out/.
#
# The build tree is a shallow meshtastic/firmware checkout at
# $MESHFW (default /tmp/meshfw), pinned to tag v2.7.26.54e0d8d — the
# exact commit the known-good firmware-rak4631-2.7.26.54e0d8d.uf2 was
# built from. We replace its root platformio.ini with ours and its src/
# with the bridge app; everything else stays meshtastic's.
#
# Usage: scripts/build.sh [pio args ...]     e.g. scripts/build.sh -e tether_beacon
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MESHFW="${MESHFW:-/tmp/meshfw}"
MESH_TAG="${MESH_TAG:-v2.7.26.54e0d8d}"
TOOLCHAIN="$HOME/.platformio/packages/toolchain-gccarmnoneeabi@1.90301.200702/bin"
OBJCOPY="$TOOLCHAIN/arm-none-eabi-objcopy"
MKUF2="${MKUF2:-$HERE/scripts/mkuf2.py}"   # familyID 0xADA52840 — see scripts/mkuf2.py header
PIO="${PIO:-$(command -v pio || echo "$HOME/pio/bin/pio")}"
APP_BASE=0x26000   # RAK4631 UF2 bootloader 0.4.3 app base (S140 6.1.1 @ 0x0..0x26000)

# ── 1. Ensure the meshtastic scaffold exists at the proven tag ────────────
if [ ! -d "$MESHFW/.git" ]; then
  git clone --depth 1 --branch "$MESH_TAG" \
    https://github.com/meshtastic/firmware "$MESHFW"
fi
git -C "$MESHFW" checkout -q "$MESH_TAG" 2>/dev/null || true

# Keep meshtastic's root ini out of the way (once); ours becomes the
# project config. Our variants' envs are never loaded (no extra_configs).
if [ -f "$MESHFW/platformio.ini" ] && ! grep -q "tether_beacon" "$MESHFW/platformio.ini"; then
  cp "$MESHFW/platformio.ini" "$MESHFW/platformio.ini.meshtastic.orig"
fi
cp "$HERE/platformio.ini" "$MESHFW/platformio.ini"

# ── 2. Replace src/ with the bridge app ──────────────────────────────────
rm -rf "$MESHFW/src"
cp -a "$HERE/src" "$MESHFW/src"

# ── 3. Build both envs ───────────────────────────────────────────────────
cd "$MESHFW"
"$PIO" run "$@"

# ── 4. Emit bin + uf2 per env ────────────────────────────────────────────
mkdir -p "$HERE/out"
declare -A OUTNAME=([tether_beacon]=tether-beacon [tether_bridge]=tether-bridge)
for env in tether_beacon tether_bridge; do
  if [ -n "$*" ] && ! printf '%s\n' "$@" | grep -q "$env"; then continue; fi
  elf=$(ls "$MESHFW"/.pio/build/$env/firmware-*.elf 2>/dev/null | head -1 || true)
  [ -n "$elf" ] || { echo "no elf for $env" >&2; exit 1; }
  base="${OUTNAME[$env]}"
  "$OBJCOPY" -O binary "$elf" "$HERE/out/$base.bin"
  # sanity: first vector = initial SP, second = reset vector
  sp=$(od -An -tx4 -N4 "$HERE/out/$base.bin" | tr -d ' ')
  rst=$(od -An -tx4 -j4 -N4 "$HERE/out/$base.bin" | tr -d ' ')
  echo "$env: SP=0x$sp reset=0x$rst"
  python3 "$MKUF2" "$HERE/out/$base.bin" "$APP_BASE" "$HERE/out/$base.uf2"
  ls -l "$HERE/out/$base.uf2"
done
