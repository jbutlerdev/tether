# OTA firmware updates over BLE (no cable)

Validated end-to-end on the RAK4631 bridge (nRF52840, Meshtastic-recipe
build) on 2026-11-29: three production images flashed over BLE, including
two rescues of a board bricked by a bad image — zero physical access.

The bridge app (Meshtastic-recipe firmware) embeds the Nordic **legacy
DFU** service; the device reboots into the Adafruit-style BLE bootloader
(`AdaDFU`) which speaks the same protocol and accepts the `.zip` that
`scripts/build.sh` produces (`manifest.json` + `.bin` + `.dat`).

## Tool

`scripts/ble-dfu.py` (this repo, also mirrored at /tmp/ble-dfu.py on the
dev box). Usage:

```bash
# normal update (app is running, BLE advertising as Meshtastic_XXXX):
python -u ble-dfu.py firmware-tether_bridge-<ver>.zip

# board hung / bad image (BLE advertising as AdaDFU, bootloader waiting):
python -u ble-dfu.py firmware-tether_bridge-<ver>.zip boot
```

Run it under the serial group like everything serial on this box:
`printf 'exec bash -c "/tmp/esp/bin/python -u /tmp/ble-dfu.py <zip> > /tmp/bledfu.log 2>&1"\n' | newgrp uucp`
(bleak needs no uucp actually — plain invocation works too).

## The protocol reality (what the datasheet-folklore gets wrong)

Two legacy-DFU base UUIDs exist; **enumerate, don't hardcode**:

| base | used by |
|---|---|
| `00001530-1212-efde-1523-785feabcd123` | nRF5 SDK ≥ 7, **Adafruit nRF52 bootloader, Meshtastic** |
| `00001530-1212-EFEF-451C-770000000000` | Nordic SDK 4.3–6.0 (what most blog code hardcodes — wrong for us) |

Characteristics: `1531` control point (write-with-response + notify),
`1532` packet (write-no-response), `1534` revision (read). The response
**notification opcode is `0x10`** (`[0x10, op, status]`, status 0x01 =
success); old Nordic used 0x60/0x61 — the client accepts all three.

Control-point frames (full frame, all write-with-response):

| action | frame |
|---|---|
| enter bootloader (from app) | `[0x01, 0x01]` |
| Set PRN (disable receipts) | `[0x02, 0x02] + u32le(0)` |
| Create object | `[0x02, 0x01, type] + u32le(size)` (type 1=command/init, 2=data/bin) |
| Execute | `[0x02, 0x03, 0x01]` |

Data goes to `1532` **raw, no prefix**, chunk = MTU−3. Order: init as
command object (create → stream → execute), then firmware as data object
(create → stream → execute). BLE per-connection ordering guarantees the
queued no-response writes land before the Execute write — add a ~0.5 s
drain sleep before Execute anyway.

Mis-framing signature: writing a command without the `0x02` command
opcode gets it parsed as ENTER_BOOT_MODE with garbage and rejected with
ATT `UNLIKELY_ERROR (0x0E)`.

## Device-side prerequisites (all bit us)

1. **Bonding PIN is `123456`** — the Meshtastic app requests
   `Request passkey`; with no display attached it falls back to 123456.
   Pair once through an agent (`bluetoothctl` → `agent on` → `pair
   EB:72:39:A1:7F:37` → enter `123456`). Until bonded, every control
   write hangs then dies with ATT errors.
2. **BLE turns itself off 60 s after the last connection**
   (`bluetooth.wait_to_turnoff_secs = 60`): the device vanishes from
   scans and `bleak` finds nothing while `bluetoothctl` shows stale
   cache. Set `--set bluetooth.wait_to_turnoff_secs 3600` +
   `--set bluetooth.enabled true` over the serial CLI once.
3. Bonded devices may rotate **resolvable private addresses** — match by
   name prefix (`Meshtastic`/`AdaDFU`), not just the public MAC; BlueZ
   resolves the identity via the stored IRK.
4. Reboot into bootloader, then **wait ~6 s and rescan** — `AdaDFU`
   appears on the same address.
5. The bootloader **refuses to boot an image that hangs before USB init**
   and simply keeps advertising `AdaDFU` — so a bad OTA is always
   recoverable with `boot` mode, no buttons ever.

## Firmware landmine this uncovered

**Never `Serial.printf` from vendored RadioLib TUs in the Meshtastic-recipe
build.** A probe printf added to `SX126x_config.cpp::setSyncWord` deadlocked
boot before USB init (no CDC, no enumeration, only the BLE bootloader
reachable); the identical pattern in `SX126x_commands.cpp` (setModulation
Params, SM-CALL probe) boots fine — the difference is which init phase
first calls it. Treat RadioLib TUs as printf-hostile until proven
otherwise on hardware, keep probes in commands.cpp, and always validate
an image on-board once before trusting the OTA path.
