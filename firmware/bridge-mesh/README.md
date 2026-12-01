# bridge-mesh — Tether RAK4631 bridge on Meshtastic's proven build stack

> **⚠️ FROZEN (2026-12-01).** The bridge is now a **stock Meshtastic
> node** driven by tetherd's native Go protobuf client — see
> [`docs/MESHTASTIC-PTP.md`](../../docs/MESHTASTIC-PTP.md). This
> hand-rolled RadioLib application is kept for archaeology only (its
> traps are documented in `docs/HARDWARE-DEBUG.md`); it is no longer
> the deploy path and should not be flashed for new setups.

The bridge app (serial ↔ SX1262 LoRa pass-through) rebuilt inside
**meshtastic/firmware @ tag `v2.7.26.54e0d8d`** — the exact commit the
known-booting `firmware-rak4631-2.7.26.54e0d8d.uf2` was cut from. Standalone
PlatformIO builds of `../bridge/` compile but the RAK4631 UF2 bootloader 0.4.3
refuses them; replicating Meshtastic's recipe (platform, core fork, toolchain,
flags, extra scripts, board json, variant) is the point of this directory.
`../bridge/` is untouched.

## Layout

```
bridge-mesh/
├── platformio.ini          THE build config (copied to the meshtastic
│                           checkout root by scripts/build.sh; replaces theirs)
├── src/                    bridge app ONLY:
│   ├── main.cpp            (as bridge/ except: USB boot banner compiled out
│   │                       under -DTETHER_BEACON; std::span → tether::span)
│   ├── frame.{h,cpp}       std::span → tether::span
│   ├── serial_link.{h,cpp}   "
│   ├── lora.h              (RadioBackend iface + mock; header-only)
│   ├── lora_radiolib.{h,cpp} RadioLib SX1262 backend (pins NSS 42 / DIO1 47
│   │                       / RESET 38 / BUSY 46, TCXO 1.8 V)
│   └── tspan.h             NEW: std::span compat (see below)
├── scripts/build.sh        drives the whole build (see Usage)
├── scripts/mkuf2.py        UF2 emitter (familyID 0xADA52840, see deltas #7)
└── out/                    tether-beacon.uf2 / .bin, tether-bridge.uf2 / .bin
```

## How the build works

`scripts/build.sh` (no hardware/USB/serial access; software only):

1. Ensures `/tmp/meshfw` is a `--depth 1` checkout of meshtastic/firmware at
   tag `v2.7.26.54e0d8d` (override: `MESHFW=...`).
2. Replaces that checkout's root `platformio.ini` with ours (original kept at
   `platformio.ini.meshtastic.orig`) and its `src/` with `bridge-mesh/src/`.
   Everything else stays Meshtastic's: `boards/wiscore_rak4631.json`,
   `variants/nrf52840/{rak4631,cpp_overrides}`, `extra_scripts/nrf52_extra.py`,
   `bin/platformio-{pre,custom}.py`, `version.properties`, `userPrefs.jsonc`.
3. `pio run -e tether_beacon -e tether_bridge`.
4. Per env: `arm-none-eabi-objcopy -O binary` (toolchain
   `toolchain-gccarmnoneeabi@1.90301.200702`) → `.pio/build/<env>/*.elf`,
   verifies `bin[0:4] == SP 0x20040000`, then
   `python3 scripts/mkuf2.py <bin> 0x26000 <out.uf2>` into `out/`
   (repo-local emitter; `MKUF2=/tmp/mkuf2.py scripts/build.sh` to override).

```bash
scripts/build.sh                          # both envs
scripts/build.sh -e tether_beacon         # one env
```

## Envs

| env | defines | purpose |
|---|---|---|
| `tether_beacon` | `-DTETHER_BEACON` | 1 Hz LoRa beacon on US915 ch0 (902.3 MHz, SF11/BW125/CR4/8, 20 dBm, sync 0xF3). No USB (Serial compiled out), no WDT. Proves the image executes. |
| `tether_bridge` | — | production pass-through: USB-CDC 921600 ↔ SX1262, WDT 4 s fed at 1 Hz. |

Both build **SUCCESS** on the proven stack:
platform `platformio/nordicnrf52@10.12.0`,
`framework-arduinoadafruitnrf52 @ meshtastic/Adafruit_nRF52_Arduino#cpp17-platform`
(resolves `1.10601.0+sha.9ddcbc9`),
`toolchain-gccarmnoneeabi@1.90301.200702` (GCC 9.3.1), board `wiscore_rak4631`,
`lib_deps = jgromes/RadioLib@7.7.1`.

Sizes: beacon RAM 8176 B / Flash 82392 B; bridge RAM 8176 B / Flash 85280 B.
UF2s: beacon 324 blocks, bridge 336 blocks, all blocks validated (magic0/1,
flags 0x2000, addr base 0x26000, blockNo/numBlocks, MAGIC_END 0x0AB16F30).
Bin vector tables: SP=0x20040000, reset vectors 0x31715 / 0x32415 (thumb bit
set, inside image). Meshtastic's own post-action uf2 (via their
`extra_scripts/nrf52_extra.py` + `bin/uf2conv.py`) is produced in the build
dir too and has the identical block layout.

## std::span compat (`src/tspan.h`)

GCC 9.3's libstdc++ has no `<span>` (`__cpp_lib_span` undefined). Bridge
sources use `tether::span<T>`: an alias of `std::span<T>` when the toolchain
has it, else a minimal polyfill — `(ptr, size)` ctor + an implicit container
ctor mirroring `std::span`'s (needed by `radio_->Transmit(f.payload)`),
`data()/size()/begin()/end()/operator[]`. `std::optional` is fine on GCC 9.3.

## Deltas from the Meshtastic recipe (all deliberate)

1. **`-fexceptions`** (and unflag core's `-fno-exceptions`): `frame.cpp`
   throws `std::invalid_argument` on oversize payload; the original bridge
   env did the same. Does not touch link layout.
2. **`lib_deps` = RadioLib only** (task-mandated strip of Meshtastic's
   environmental/networking/graphics/crypto libs). Note Meshtastic pins
   RadioLib **7.6.0**; we use the bridge's **7.7.1** pin per task — the
   SX1262 `ConfigLoRa_t` API the bridge uses compiles against it.
3. **`build_src_filter`** = bridge sources + Meshtastic's own
   `+<../variants/nrf52840/rak4631>` (their recipe; provides
   `g_ADigitalPinMap`). Their meshtastic `src/`, `platform/nrf52` and test
   sources are not compiled.
4. **Beacon USB**: `Serial.begin`/banner guarded out under
   `-DTETHER_BEACON` (env spec says "no USB"). Production bridge unchanged.
5. **`monitor_speed = 921600`** (bridge UART, from the original bridge ini).
6. `extra_configs` (their ~200 variant env files) not loaded — our root ini
   defines only the two tether envs; all per-variant flags they'd have given
   `env:rak4631` are replicated inline.
7. **familyID**: shipped UF2s are emitted by `scripts/mkuf2.py` with
   `familyID=0xADA52840` ("nRF52840 with softdevice"), byte-matching the
   official release uf2 block-0 header (`flags=0x2000` sets
   FLAG_FAMILY_ID_PRESENT, so a zero familyID would be a header lie — the
   task's `/tmp/mkuf2.py` wrote 0; Meshtastic's own emitter calls
   `bin/uf2conv.py -c -f 0xADA52840`, so 0xADA52840 is the proven value).
   Block layout is otherwise byte-identical in structure (verified block-0
   vs official), and our per-block payloads + addresses are byte-identical
   to the uf2 Meshtastic's own `nrf52_extra.py` post-action generates for
   these same builds.
8. Everything else — platform/framework/toolchain pins, every `-D`/`-I`/`-O`
   flag from their `[env]`+`[arduino_base]`+`[nrf52_base]`+`[nrf52840_base]`
   +`[env:rak4631]` (incl. the full `RADIOLIB_EXCLUDE_*` set,
   `-include variants/nrf52840/cpp_overrides/lfs_util.h`,
   `-DSERIAL_BUFFER_SIZE=4096`, `-DLED_BUILTIN=-1`, `RAK_4631`), their
   `build_unflags`, their extra_scripts, board json, and PROGNAME/version
   pipeline — is replicated verbatim.

## Provenance / not replicated

- Meshtastic **master** has drifted (platform 11.0.0, GCC 12.3, LTO +
  warm-region/postlink guard scripts); we pinned tag `v2.7.26.54e0d8d` so the
  recipe matches the proven 2.7.26 uf2. At that tag the only nrf52 extra
  script is `nrf52_extra.py` (kept) — nothing from the recipe was dropped.
- Task says platform **10.12.0**; the tag's `nrf52.ini` pins 10.11.0. We used
  10.12.0 as instructed (matches the earlier `env:meshtastic_stack` control
  build in `../bridge/platformio.ini`).
- No flashing/upload was performed (per task: software only).

## Flashing real hardware (validated on FE937E616F38FE1A, 2026-11-25)

The board has **no JTAG/DFU-pin access**, so the only doors are the UF2 MSC
drive (bootloader 0.4.3, `239a:0029`) and the core's **serial DFU bootloader**
(`239a:002a`). Hard-won rules:

1. **Use serial DFU — it needs no buttons.** With any of our apps running,
   touch the app's CDC port at 1200 baud (`dtr=False, rts=True`, close):
   the core's line-coding hook jumps into serial DFU. Then flash the
   Meshtastic-versioned **zip** the build emits (it is the DFU package):

   ```bash
   python - <<'PY'   # 1200-baud touch  (port = the running app's ttyACMx)
   import serial, time
   s = serial.Serial('/dev/ttyACM1', 1200); s.dtr = False; s.rts = True
   time.sleep(0.5); s.close()
   PY
   # board re-enumerates 239a:002a on a NEW ttyACMx — give it ~5 s
   PYTHONPATH=~/.platformio/packages/tool-adafruit-nrfutil/site-packages \
     python ~/.platformio/packages/tool-adafruit-nrfutil/adafruit-nrfutil.py \
     dfu serial -pkg .pio/build/tether_bridge/firmware-tether_bridge-2.7.26.54e0d8d.zip \
     -p /dev/ttyACM2
   # → "Activating new firmware / Device programmed."
   ```

   If the touch races a half-dead app and nrfutil says "Target is not in DFU
   mode", power-cycle the board once and retry.

2. **UF2 MSC works but is flaky**: write `*.UF2` to the `RAK4631`/`FTHR840BOOT`
   drive with `dd oflag=direct`, `sync`, wait ~3 s before unmounting. The
   0.4.3 bootloader silently ignores some writes; serial DFU (1) is the
   reliable path. A board whose app region is garbage comes up in the MSC
   bootloader by itself (invalid-app fallback).

3. **Only Meshtastic-recipe images boot at all.** Standalone PlatformIO
   builds of `../bridge/` enumerate as `239a:8029` at best and never come up;
   builds from this tree boot in ~3 s. Root cause we could pin down: the
   platform "naively enables" the Adafruit USB stack and Meshtastic kills it
   after the fact via `extra_scripts/disable_adafruit_usb.py` — a standalone
   build MUST include that script (it is now also wired into `../bridge/`),
   and the rest of the pins in this tree are what the bootloader + startup
   have been battle-tested against. Do not "simplify" this tree.

4. **The 4-second reset loop bug (fixed 2026-11-25):** opening the bridge's
   CDC port on the host started an exact 4.1 s USB disconnect/re-enumerate
   cycle. Culprit: **the S140 softdevice owns WDT0** — direct writes to
   `NRF_WDT` (0x40010000) are silently ignored, so our feed never reloaded
   the counter and the watchdog fired at exactly CRV (4 s) whenever the
   bridge got busy. Proof: the identical build with the WDT compiled out
   ran its 500 ms heartbeat flawlessly with the port open. The bridge now
   uses **WDT1 (0x4002A000)**, which is free (`-DTETHER_WDT1` selects it;
   keep that in any new production env). Two latent hazards were fixed on
   the way there and must not be reverted either:
   - `ArduinoHardwareSerial::Read` must never use `Stream::readBytes`
     (blocks until the FULL chunk arrives); read one byte at a time.
   - `read()` must never be called without a preceding `available() > 0`
     (a read against the core's empty rx queue can block forever — see
     Meshtastic's `StreamAPI.cpp` comment: *"this can happen on rf52
     adafruit arduino"*). Any new serial path on
   this core must follow it.

## Environments

| env | defines | purpose |
|---|---|---|
| `tether_beacon` | `-DTETHER_BEACON` | no USB, no WDT; LoRa beacon every 1 s — first-flight boot proof |
| `tether_bridge` | — | production bridge (serial ↔ LoRa, 4 s HW WDT) |
| `tether_bridge_hb` | `-DTETHER_NO_WDT -DTETHER_HB` | diagnostics: prints `hb <ms>` every 500 ms, WDT off |
| `tether_bridge_wdt1` | `-DTETHER_WDT1` | **production + working watchdog** (WDT1; the default env's WDT0 is S140-owned and misfires) |
