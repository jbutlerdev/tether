# Meshtastic PTP — the firmware pivot (decision record)

Date: 2026-12-01 · Status: **adopted** · Supersedes: the bespoke
bridge radio stack in `firmware/bridge-mesh/` (kept for reference,
frozen).

## TL;DR

The two radios talk through **stock Meshtastic firmware**; `tetherd`
speaks the native Meshtastic serial protobuf API **in Go**. The
handheld's PTT/voice stack becomes a **module in a Meshtastic fork**
(next milestone), not a from-scratch RadioLib application. This is a
**point-to-point link**, not a mesh deployment — we use Meshtastic
for its battle-tested PHY/MAC and node model, and we are free to run
custom (much higher bandwidth) air parameters via `RadioConfig.lora`
custom mode.

## Why (the evidence)

The same RAK4631 board, same antenna, same RadioLib 7.6.0
(byte-identical vendored copy):

| firmware | RX on tether air params |
|---|---|
| our `bridge-mesh` (hand-rolled RadioLib lifecycle) | **0 packets in days**; `GetIrqStatus` dead-zero in every configuration tried |
| **stock Meshtastic `rak4631`** | decodes the LilyGo's retransmits within seconds (`[RadioIf] Ignore received packet without sender` = PHY fine, protocol mismatch) |

Days of debugging produced ~10 distinct root causes on our side
(softdevice-owned WDT0, SPI end/begin pairing, `getSNR()`-mid-RX BUSY
deadlocks, our own recovery code latching the carrier's 3V3 rail off,
phantom-heal dead code, DFU no-jump, …). Meshtastic carries thousands
of node-hours of exactly this hardening. Continuing to hand-roll the
radio lifecycle has no upside: **the radio was never the interesting
part of tether — voice→LoRa→STT→console is.**

## Decisions

1. **Stock firmware first, fork later.** The prototype runs entirely
   on official Meshtastic builds (`rak4631` now; `tlora_t3s3_v1` for
   the LilyGo when the voice module lands). No firmware patching is
   required to get the console, node DB, map, and text traffic
   working. The fork exists only to add the tether voice module
   (BOOT=PTT → PDM → Opus → chunked reliable packets).
2. **Go + protobuf, no Python.** `go/internal/meshtastic/` implements
   the 0x94C3 StreamString framing + CRC-16/CCITT-FALSE and the
   ToRadio/FromRadio client directly. Bindings are generated from the
   *firmware's own* protobufs submodule (`scripts/gen-mtproto.sh`) so
   tetherd and the node can't drift on message shape. No
   meshtastic-python anywhere in the runtime path.
3. **PTP, not mesh.** One handheld ⇄ one bridge. Consequences:
   - No routing/hops/flooding assumptions; we can shrink
     `hop_limit` and skip flood-redundancy later.
   - A dedicated private channel (own PSK, custom **portnum 260** =
     `TetherPortnum`) carries tether envelopes (`protocolpb.Envelope`
     protobuf as the raw payload) so stock nodes ignore them.
   - Stock `TEXT_MESSAGE_APP` traffic from the handheld shows up in
     the console transcript with zero firmware work.
4. **Custom PHY is on the table.** Meshtastic's public presets top
   out at SF12/BW500 (`LONG_FAST` = SF11/BW250 — what we air-proved).
   `RadioConfig.lora` accepts `modem_preset = CUSTOM` with explicit
   `spread_factor` (5–12) / `bandwidth` (7.8–500 kHz) /
   `coding_rate` (4–8). For a co-located PTP link the sensible
   starting points, in order of ambition:
   - `SF7/250/4:5` ≈ 2× the airtime throughput of LONG_FAST,
   - `SF5/500/4:5` — SX1261 ceiling territory; a 3-second Opus take
     drops from ~25 min to well under a minute,
   - `SF7/500/4:5` as the robustness fallback.
   These are **not** mesh-polite (Meshtastic's firmware enforces
   duty-cycle/fairness around them); acceptable for PTP on our own
   channel. Set them via `AdminMessage.set_config` from tetherd or a
   one-off `meshtastic` CLI session, both nodes to the same values.
   Until then both sides stay on `LONG_FAST`.

## Architecture (prototype)

```
LilyGo T3-S3 MVS          RAK4631 (stock Meshtastic)        this machine
┌───────────────┐  SF11/250/2B  ┌────────────────────┐  USB 115200  ┌──────────────┐
│ (today: tether │   LONG_FAST  │ ToRadio/FromRadio  │ 0x94C3+pb   │ tetherd       │
│  firmware, PTT │ ───────────► │ protobuf console on │ ──────────► │  internal/     │
│  + Opus)       │              │ UART                │             │  meshtastic   │
│ (next: mesht.  │              │ node DB, TEXT_APP,  │             │  → console    │
│  fork + voice  │              │ portnum 260         │             │  → STT/TTS    │
│  module)       │              └────────────────────┘             │  → transcript │
└───────────────┘                                                   └──────────────┘
```

- `meshtastic.Client`: framing (`0x94 0xC3 len16be <protobuf>` — the
  firmware state machine has no checksum and no length complement),
  handshake (`want_config_id`), node DB, reconnect loop (USB
  re-enumeration safe).
- `meshtastic.Bridge`: `radio.Radio` adapter — the daemon's envelope
  pipeline is unchanged; envelopes ride portnum 260.
- Config:

  ```toml
  [meshtastic]
  enabled = true
  port    = "/dev/ttyACM0"
  baud    = 115200
  m5_name = "MVS"      # node whose sightings light the console M5 pill
  ```

  When enabled, the legacy frame-protocol serial transport is
  **skipped entirely** (it would fight the Meshtastic console for the
  port).
- Console additions: `/api/state` gains `radio_nodes[]` (name, SNR,
  battery, position, last-heard, alive) from the live node DB; the
  M5 pill lights when a node matching `m5_name` was heard within
  10 min; native `TEXT_MESSAGE_APP` packets appear in the transcript.

## What is frozen / kept / next

- **Frozen** (`firmware/bridge-mesh/`): the frame-protocol bridge,
  self-heal ladder, kPing/wedge watchdog. Not built by CI anymore in
  spirit; kept for archaeology — the traps are documented in
  `docs/HARDWARE-DEBUG.md` and remain valid RF/SX126x knowledge.
- **Kept**: all of `go/` (daemon, console, map, STT/TTS, forge), the
  LilyGo mic/Opus stack (it becomes the fork's voice module core).
- **Next milestones**
  1. Bridge on stock `rak4631`; console shows node DB (this commit).
  2. LilyGo on stock `tlora_t3s3_v1` — appears as a node; PTT-as-text
     via its user button (stock canned-message) proves the console
     loop end to end.
  3. Meshtastic fork + `tether-voice` module: BOOT-held PTT → PDM →
     Opus → chunked `TetherPortnum` packets (reuses
     `firmware/m5/components/opus_enc` + the MVS PDM driver).
  4. Custom PHY (SF7/250 → SF5/500) via `RadioConfig.lora` on both
     nodes; re-measure take times.
  5. BLE OTA: standard Meshtastic nRF52840 BLE DFU (already the
     platform's supported path; `docs/OTA-BLE.md` script applies).

## Ops notes

- The Meshtastic USB console is **exclusive**: nothing else may hold
  `/dev/ttyACM0` while `[meshtastic].enabled` (no `cat`, no CLI
  monitor + tetherd at once).
- A factory-fresh node sits in the "want_config" no-display state
  until a client completes onboarding; tetherd's
  `want_config_id` does this automatically.
- Region: both nodes must be `US` (TX enable) on channel 0 with the
  same preset; the tether profile historically used
  SF11/BW250/CR4:5/sync 0x2B @ ~902–907 MHz = `LONG_FAST` US.
- `num_packets_rx_bad` climbing on the node is the *expected* sign
  the old tether-firmware handheld is still shouting at it (frames
  decode at PHY, fail Meshtastic framing).

## TRAP #42 — PKC-locked DMs on fresh nodes (the "silently deaf DM" bug)

Symptom: a freshly (re)provisioned node accepts `ToRadio.packet` DMs from
its API ("sent") and the peer's journal says:

    [ServerAPI] Unknown public key for destination node 0x… (portnum 1),
                refusing to send legacy DM
    ERROR Error=39, return NAK and drop packet

Cause: since 2.6 DM payloads are encrypted with the **destination's
public key**, which lives in *your* nodedb copy of the *peer's* nodeinfo.
A fresh nodedb has none; idle nodes (no originator) also never
rebroadcast their own nodeinfo, so the pair can stay mutually deaf
indefinitely.

Cure (both sides): `ToRadio.heartbeat{nonce:1}` — an upstream firmware
affordance that makes the node immediately broadcast its own nodeinfo
(public key included). `tether-meshconfig -ping` wraps it; provisioning
now fires it automatically. Verify with a DM: it must land in the
console transcript and flip the node's pill to alive.

Companion fixes this came in with (all live-tested against
!62d92240 / !39a17f37 / !af90d420):

* **Packet ids must be randomized.** `MeshPacket.id` left at 0 passes the
  receiver's duplicate cache exactly once; every later id-0 packet is
  silently dropped as an echo. `nextPacketID()` mirrors the firmware's
  partially-randomized ids.
* **Liveness comes from overheard packets, not the nodedb.** Firmware
  does not persist `last_heard` in nodeinfo dumps; the client's
  per-node `lastSeen` (updated from every `FromRadio.packet`, encrypted
  included) is what makes the console pills honest.
* **TCP transport** (`tcp://host:4403`) for networked nodes
  (meshzerod Pi). Identical framing; keepalive = empty `ToRadio{}`
  every 60 s (firmware `SERIAL_CONNECTION_TIMEOUT` is 15 min).

## MVS power-aware sleep (2026-12-02)

**Symptom:** the T3-S3 MVS, plugged into USB, went deaf for hours — no
rollcall answer, no overheard packets, while its serial console stayed
perfectly responsive (a sleeping ESP32 does not answer `want_config`,
so it was light sleep with a stalled RX pump, not deep sleep).

**Root cause (stock firmware source):** `isPowered()` in
`src/PowerFSM.cpp` short-circuits to "always external" only when the
build defines *no* power source at all. `tlora-t3s3-v1` defines
`BATTERY_PIN=1` but **not** `HAS_AXP2101` and has no `EXT_PWR_DETECT`,
so PowerFSM falls into the battery logic with `powerStatus->getHasUSB()
== false` forever: it believes "on battery" even at 100 % charging,
enters power-saving, and light-sleeps after `config.power.ls_secs`
(300 s default). There is **no config knob** that makes this board
power-source aware — awareness lives in the PMIC driver that the
variant never compiles.

**Stopgap (applied, config-only):** `tether-meshconfig -port /dev/ttyACM2
-ls-secs 4294967295` pins `power.ls_secs` so PowerFSM's
`secsSlept < ls_secs` gate never fires. Verified: node answers rollcall
after reboots; idle test at t+11 min must still answer (old behaviour
was deaf by t+5).

**Proper cure (fork milestone — do it with the voice module):**
1. Probe I2C for an AXP2101 (0x34/0x35) on both buses (RTC GPIO 45/42,
   OLED GPIO 17/18). If present — LilyGo T3-S3 revisions carry one — add
   `-D HAS_AXP2101=1` to our variant env; the Axp2101 driver feeds
   `powerStatus->getHasUSB()` and PowerFSM becomes genuinely
   power-source aware for free (POWER state on USB, light sleep only on
   battery).
2. If absent, find the charge-IC CHRG/VBUS net and wire it as
   `EXT_PWR_DETECT` (firmware `isVbusIn()` reads it).
3. Battery telemetry comes free with either (INA or ADC), which the
   console battery column will use.

**Client-side lessons from the same hunt:**
* The single PhoneAPI session is *exclusive*: concurrent tools (and
  `timeout`-killed clients!) make the node mute for ~15 min
  (`SERIAL_CONNECTION_TIMEOUT`). `InitGrace` now attaches on
  `my_info` alone rather than dead-ending; tools must run strictly
  one-at-a-time against a port.
* ESP32-S3 re-enumeration shuffles `/dev/ttyACM*` — always resolve the
  port by udev `ID_VENDOR_ID` (303a = LilyGo, 239a = RAK), never by
  name.

## ThinkNode M5 resurrection (2026-12-02)

**It is an ESP32-S3, not an nRF52840.** `hw_model=107` =
`THINKNODE_M5` in the official protobufs ("Elecrow ThinkNode M5
Meshtastic LoRa Signal Transceiver ESP32-S3"). All nRF-era assumptions
about this board (DFU zips, WDT lore, "never flash it") were wrong.
Its USB console is a CH9102 (1a86:7522) UART bridge → `/dev/ttyUSB0`.

**"Dead TX" was a software wound, not hardware.** The unit exhibited
the pathological signature: RX decoded everything (fresh SNRs for all
peers), telemetry reported TxDone + nonzero `air_util_tx`, yet zero
listeners (bridge, anchor) ever heard a packet. Diagnosis "PA dead,
RMA it" was WRONG. A clean flash of the correct upstream
`thinknode_m5` ESP32-S3 build (2.7.26.54e0d8d, esptool over the UART
bridge, full erase, factory.bin@0x0 + littlefs@**0x300000** — 4 MB
part, NOT the MVS's 0x3c0000) restored TX completely: it is now heard
by every node, and an anchor→oracle PKC DM was received and verified
on its own serial API.

Procedure recap (repeatable): `pio run -e thinknode_m5` (from the
stock tree) → esptool erase/write → `tether-meshconfig -port
/dev/ttyUSB0 -name ... -region US -preset long_fast -hop-limit 3 -ping
-reboot 5` → force a nodeinfo rebroadcast later with `-ping` (peers
need its 32-byte public key for PKC DMs; absence looks exactly like
"not sending its public key" until the rebroadcast lands).

**Diagnostics that cracked it** (all merged): `-show` (region/PHY/
txEnabled + neighbour table with per-node `pk_len`), the debug-UART
`air_util_tx` reading (radio TIME on air, independent of radiation),
`tether-observe` on a second node as an independent listener, and the
anchor-side DM receipt check. Note the ESP32-S3 consoles ignore plain
pyserial opens — only the Go client's DTR-edge `wakeConsole()` gets
through; a "silent" python probe is usually a false negative.

## TRAP #43 — the neighbour-info black hole (hop_limit 0 + the RX module gate)

Symptom: a node never appears in another node's *neighbours* screen even
though both hear each other's text/telemetry fine, SNRs excellent. The
"missing" node's `neighbor_info` module reads `enabled=True`, yet no
port-71 packet from it is ever heard on air.

Three stacked causes, all silent:

1. **`SendRawAck`-style API injections went out with `hop_limit = 0`.**
   The firmware only backfills hop_limit for API packets *that set
   want_ack* (`Router.cpp`: `src == RX_SRC_USER && want_ack &&
   hop_limit == 0`), so `wantAck=false` background broadcasts were
   grounded at TX with no NAK and no log. This killed our position
   heartbeats, gpspush injections on stock nodes, and neighbour-info —
   everything we send wantAck-less. The Go client now stamps
   `HopLimit` from the node's own LoRa config (`hopLimit()`, default 3).
   Regression test: `TestClientStampsHopLimit`.
2. **Receiving side drops port 71 when its `neighbor_info` module is
   disabled** (`Router.cpp`: "Neighbor info module is disabled, ignore
   neighbor packet" — no log above DEBUG). Every node that should *see*
   neighbours must have the module enabled, not just the sender:
   `tether-meshconfig -neighbor-info` (also sets
   `transmit_over_lora=true` — without that flag `sendNeighborInfo()`
   targets `NO_LORA` and the packet never hits the air at all).
3. **Chicken-and-egg**: a node with an empty neighbour table never
   broadcasts (send is gated on `neighbors_count > 0`), and scheduled
   broadcasts are floored at 4 h (`min_neighbor_info_broadcast_secs`).
   Bootstrap with `tether-nbrinject -port <console> -neighbor
   "hex:snr,hex:snr,..."`, which injects the operator-asserted table as
   a port-71 broadcast through the node's own API (gpspush pattern). The
   receiver's `handleReceivedProtobuf` registers both the payload's
   neighbours *and* the sender.

Side discovery: `position.enabled` doesn't exist in config.proto —
silence a headless node's stale PositionModule re-broadcasts (which
re-polluted peer maps with the boot-time fix every 15 min) with
`tether-meshconfig -pos-module=false`, which sets
`position_broadcast_secs = maxint` ("update only once at boot").
`tether-gpspush -fallback-lat/-fallback-lon` keeps the map honest when
an indoor ATGM336H never gets a fix.

## TRAP #44 — position precision 14: the "stale position" ghost (2.2 km grid)

Symptom: you inject a position (gpspush, set_fixed_position, whatever),
the node's own journal logs `Set local position: lat=<correct>`,
`Packet TX` fires — yet every capture on air and every peer map shows
the *same wrong coordinates forever*, invariant to reboots, config
rewrites, nodedb patches, and history wipes.

It was never stale. The old-channel default `position_precision = 14`
quantizes lat/lon to a 360/2^14 ≈ 0.022° ≈ 2.2 km grid before TX
(firmware log: `Truncate phone position to channel precision 14`).
Our `42.054801` truncated onto that grid is `42.0610048` — a value that
looks like a cached ghost because it is *deterministic*. Prove it by
injecting a probe with distinct coords: if the wire value lands on the
same grid, precision is the culprit.

Cure: `tether-meshconfig -pos-precision 19` (≈7 m) sets the primary
channel's `ModuleSettings.position_precision`; reboot meshzerod
(modules cache config at boot), push again, and the wire carries the
true fix (`420548608` for our `420548010`).

Meshzerod-specific facts learned the hard way in the same hunt:
- `position.fixed_position = true` makes the PositionModule **eath**
  every API-injected position ("Ignore incoming position update from
  myself except for time"). Operator-injected nodes need
  `fixed=false` — `-pos-module=false` now forces it (full-struct
  replacement admin; the old `FixedPosition:*fixed` default re-pinned
  it and haunted us for an hour).
- `set_fixed_position` admin is **not implemented** in meshzerod
  (only payload 3 = set_config is handled).
- config/module changes are cached at boot: **restart meshzero** after
  every admin config write or you measure the old config.
- The Meshtastic **phone app** (wifi client) grabs the single ServerAPI
  seat from time to time — old pylib CLI runs then die in `BrokenPipe`
  loops. Close the app before scripted sessions.

## TRAP #45 — 2.7.26 rejects ALL unauthorized OTA AdminMessage (fleet NTP is serial-only)

`AdminModule::handleReceivedProtobuf` (2.7.26) gates every OTA admin
before the payload switch: allowed only as an admin *response*, from a
local session (`mp.from == 0`, i.e. serial/API), on an enabled admin
channel, or as a **PKC-encrypted packet from a public key listed in
`security.admin_key`**. Everything else: `NOT_AUTHORIZED`, silently.
The "set_time_only is not sensitive, allow it OTA" behaviour from
older firmware is GONE. Consequences:

- The bridge heartbeat's `set_time_only` broadcast is a no-op on
  2.7.26 nodes (kept for a future fork that re-whitelists it — or for
  downgrades). Do not trust it to heal clocks.
- The ONLY clock heal without PKC key provisioning is the serial one:
  `meshtastic.SetTimeOnce` (tetherd `m5_serial` loop, every 10 min).
- Go-side PKC (x25519 + AES-CTR, firmware-compatible framing) is the
  proper future path: set each node's `admin_key[0]` to the bridge's
  public identity key, then time/admin flows OTA, authorized. Not yet
  implemented in `internal/meshtastic`.

## MVS coin-cell RTC was software-orphaned (the "0 online / no clock / no neighbours" triple)

The T3-S3 MVS carries a **PCF8563-family PCF85063 RTC at I²C 0x51 on
GPIO 42/45** (SDA 42 / SCL 45, INT 16) with a coin cell — verified in
our own `board_t3s3_mvsr.h` from the tether-firmware bring-up. The
stock `tlora_t3s3_v1` variant declares **no RTC at all** and puts its
second I²C bus on 43/44 (which is UART0 on this board). The firmware
never even scanned for the chip; the cell backed a chip nobody talked
to. Every power cycle (or watchdog reboot) → RTC at 1970 →
`getValidTime` returns 0 → every received packet stamps
`last_heard = 0` → the nodes screen shows **0 online**, the neighbour
table builder (90-min freshness filter) shows **no neighbours**, and
the LCD clock never renders. All three "different" bugs, one root.

Cure: `firmware/meshtastic-patches/tlora-t3s3-v1-mvs-rtc.patch` —
`PCF85063_RTC 0x51`, primary bus 42/45, OLED bus moved to the
declared secondary (18/17, where it physically is), plus
`lewisxhe/SensorLib@0.3.4` via `${esp32s3_base.lib_deps}` (a bare
`lib_deps` in the variant ini REPLACES the base list and breaks the
nanopb build — the classic PlatformIO inheritance gotcha). After
flashing, ONE `set_time_only` (tetherd heal does it automatically)
primes the chip; the coin cell keeps it thereafter.

Related gotcha discovered the hard way: a PhoneAPI client that writes
bytes then vanishes extends the 15-min `SERIAL_CONNECTION_TIMEOUT`
seat lockout **from its last write**, and each failed re-attach
chains the lockout forward. If a console refuses `want_config` but
debug logs flow, STOP probing for the full 15 min (or just reboot the
node — a flash reset clears it).
