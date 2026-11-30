# Bridge / MVS hardware debug runbook

Validated on real hardware 2026-11-28 (RAK4631 bridge + LilyGO T3-S3 MVS
handheld — note: the firmware project is named `tether-m5` but the physical
handheld is a **T3-S3 MVS**, not a ThinkNode M5; radio pins match
`variants/esp32s3/tlora_t3s3_v1` exactly: SCK 5 / MISO 3 / MOSI 6 / CS 7 /
RST 8 / DIO1 33 / BUSY 34).

Board-proven binaries + capture manifest: `~/tether-artifacts/MANIFEST.txt`.

## The five traps that cost the most time

1. **Touching the radio before `Configure()` finishes kills the SX1262.**
   The deferred-init pattern must gate *every* radio call — the serial
   link's RX pump (`ReceiveBlocking`) and the `kAck → Transmit` path both
   fired on an unconfigured chip for the first seconds of every boot.
   ~300 premature SPI transactions leave the chip in a state where
   `begin()` returns 0 but every later command dies with
   `RADIOLIB_ERR_SPI_CMD_FAILED (-2)` forever (MISO reads 0xFF, physical
   BUSY low, SPI re-init and chip reset pulses do NOT recover it — only a
   power cycle does). Guard: `g_radio_ready` (serial_link.cpp, C linkage,
   cleared in `setup()`, set at the end of `Configure`).

2. **Both boards route the antenna through DIO2 as the RF switch.**
   Meshtastic's authoritative variants define `SX126X_DIO2_AS_RF_SWITCH`
   for rak4631 AND tlora_t3s3_v1, plus `SX126X_DIO3_TCXO_VOLTAGE 1.8`.
   Without `setDio2AsRfSwitch(true)` the chip transmits into its internal
   RX path: TX_DONE fires, everything looks healthy, **nothing radiates**.
   Also: use Meshtastic's command ORDER — `setCurrentLimit(0.14)` BEFORE
   `setDio2AsRfSwitch(true)`, `setRxBoostedGainMode(true)`, then the
   `0x8B5` RX patch. TCXO voltage must be passed to `begin()` (1.8) and
   never re-applied afterwards.

3. **The polling loop needs a real RX dwell.** `ReceiveBlocking(1)`
   (1 ms per ~10 ms loop) = 10% duty; SF11 packets (~1.5–2.5 s ToA) never
   land. 8 ms dwell ≈ 80%. Symmetrically, the bridge polls `receive(100 ms)`
   with a 20 ms pacing delay — without pacing, a failing SetRx re-issues at
   ~8 kHz and confuses the chip's busy state machine.

4. **The MCUboot swap is lazy; verify the flash landed.** After
   `adafruit-nrfutil dfu serial` reports "Device programmed", the new slot
   may not be swapped in until a *clean* reset; the board can keep running
   the old app indefinitely (observed: stale images poisoning an entire
   debug session). The flasher must (a) spam `'R'` over CDC for several
   seconds after `APP-UP` (the app's boot window for the reset hook is
   `millis()<2000`, and enumeration timing drifts), and (b) **verify the
   `__TIME__` stamp in the `alive` line** before believing any result.

5. **Stale USB OUT buffers replay into the next boot.** Frames written by
   the host (e.g. tether-sendtext) can linger in the kernel's USB stack and
   are dumped into the app's CDC RX ring on the *next* enumeration —
   pre-init `kAck` frames → a TX storm against a chip that hasn't run
   `SetPacketType` yet. Symptom: `Timeout in 100 ms` bursts from firmware
   t≈0.4 s. Mitigation: close all serial handles before flashing; attach a
   draining reader as early as possible; drop serial frames until
   `g_radio_ready`.

## Firmware ground rules (do not regress)

- `g_radio_ready` gates ALL radio use until `Configure()` completes.
- Post-begin sequence order/args as in `lora_radiolib.cpp` (Meshtastic
  verbatim). Do not stub or reorder it; it was validated on hardware.
- S140 softdevice owns WDT0 — use the TIMER1 software watchdog only.
- Adafruit core `available()` is a lie: never `Stream::read()` without
  `available() > 0`; never `readBytes()` (blocks for a full chunk).
- Host tests: `g_radio_ready` defaults true (mock backend needs no
  bring-up) — `pio test -e native` in `firmware/bridge` must stay green.

## Meshtastic-vs-tether air compatibility (important)

Stock Meshtastic US LONG_FAST is **SF11 / BW 250 kHz / CR 4/5 / sync 0x2B /
preamble 16 / freq 902.125 + ch·0.25 MHz** (ch = hash of channel name, or
pinned via `--set lora.channel_num N` → (N-1)).
Tether defaults are **SF11 / BW 125 / CR 4/8 / sync 0xF3 / 902.30 MHz**.
The two stacks are **not air-compatible on any parameter set by default** —
"worked with Meshtastic" never implies tether E2E works, and debugging must
compare like-for-like. To use a Meshtastic node as an RF ground truth
against the MVS: console `'m'` on the MVS switches it to Meshtastic params
(SF11/BW250/CR45/0x2B @ 902.125), and pin the meshtastic node with
`meshtastic --port /dev/ttyACMx --set lora.channel_num 1`.
Console `'d'` restores tether params.

## Flash + observe cheat-sheet

```bash
# flash bridge (spams R for swap):
printf 'exec bash /tmp/ab-flash.sh <zip>\n' | newgrp uucp
# (board-proven reference build + stamp check: see MANIFEST.txt)

# serial peek (30 s window, filters SPI spam):
printf 'exec /tmp/esp/bin/python /tmp/lwatch.py /dev/ttyACM1 30\n' | newgrp uucp

# healthy boot signature (bridge):
#   [BR] begin st=0 f=902.30 sf=11 cr=8 bw=125 sync=f3
#   [BR] alive <stamp> begin=0 calls=… hits=… st=-5/-6 … spiR=0 ok=… rst=0 … nrssi≈-116
#   st=-5/-6 with ok=all == HEALTHY RX idle. st=-2 or rising spiR == chip dying.

# tether burst TX (SF11 ToA ≈ 2 s — wait must exceed it):
/tmp/tether-sendtext -text 'HELLO' -count 6 -gap 3s -wait 8s

# MVS console hooks (write chars to /dev/ttyACM0):
#   t/p = PTT press (auto-release), r = release,
#   m = shadow meshtastic params, d = tether defaults
# Healthy uplink signature: "PTT: recording started" → "PTT: released, N
# bytes -> radio queue" → "RADIOOP: TX call#1".
# PTT self-recovers from a wedged radio session (Ptt::Reset on inject).
```

## Recovery states

- `239a:8029` = app running · `239a:002a` = serial DFU (bootloader) ·
  `239a:0029` = UF2 MSC drive.
- A racing flash (two openers of the port around DFU entry) can wedge the
  bootloader at `002a` with an unresponsive DFU protocol; **physical
  double-tap reset → MSC → copy the vanilla UF2** is the only recovery
  (`/tmp/race-copy3.sh` pattern; vanilla at
  `~/tether-artifacts/vanilla-meshtastic/firmware-rak4631-*.uf2`).
- Never run tetherd and tether-sendtext concurrently: both claim the bridge
  serial port.

## The mutual-deafness chain (2026-11-29) — both boards heard NOTHING for 24h

Four independent bugs stacked; each one alone produces the same
"everything healthy, hits=0" signature. All fixed; wire-verified.

1. **The chips are SX1261, not SX1262.** The version register at 0x0320
   reads `"SX1261 V2D 2D02"` on the bridge (and the MVS accepts the
   SX1261 class too). RadioLib's SX1262 class matches the family string
   and *silently* skips the 1261 power table/calibration bring-up: TX
   completes, RX is stone deaf. Drive these boards with the **SX1261**
   class. (`Found SX126x` boot log is the tell; the SPI read of 0x0320
   returning all-zeros at cold boot is a separate 1 s power-up race —
   the retry loop handles it.)
2. **`setRxBoostedGainMode(true)` kills the 1261 RX LNA.** It is an
   SX1262-only register write. "Meshtastic-verbatim" was NOT verbatim:
   Meshtastic gates the call behind `board.use_rf_boost`, which rak4631
   and tlora_t3s3_v1 do not set. Keep it off on both boards.
3. **`setCodingRate(cr, true)` is the LR-FHSS interleave map.** The MVS
   profile's `true` wrote reserved modulation code `05` into
   SET_MODULATION_PARAMS on every startReceive → energy visible (RSSI
   updates!) but the preamble detector never locks. Plain LoRa must use
   `false` (codingRate = cr−4). Boot `begin()` uses the false path —
   that's why *boot* params worked while every console/host reconfig
   went silently deaf.
4. **RadioLib 7.x `transmit(buf,len)` is fire-and-forget**; returning 0
   does NOT prove DIO1/TxDone. Never treat it as air confirmation —
   cross-check with the RawLog `TX st=` tap or a second receiver.

**Verification tooling born here (keep using them):** unconditional wire
probes `SM-CALL` (setModulationParams args), `FRF-CALL` (freq word —
902.3 MHz must read `frf=3864cd00`), `SYNC-CALL` in the vendored
RadioLib; the Go transport's `RawLog()` tap for `[BR]` lines; console
`v` (RSSI + getFrequencyError) and `c` (CAD — preamble detection via
BUSY only, separates "no RF" from "DIO1 dead"). **RSSI moving during
peer TX proves the RF path; a frozen floor while the peer logs
`Packet TX` means antenna/PA/deafness — ask someone to LOOK at the
antenna before burning a day.** (The antennas were fine.)

If the bridge app hangs before USB init (enumerates 239a:8029 then
silent serial, no re-enumeration): that's a spin/printf in radio init
starving TinyUSB — see docs/OTA-BLE.md "Firmware landmine"; the board is
recoverable by reflashing via the `AdaDFU` BLE bootloader, no buttons.

## Session 2026-11-30: the "flaky radio" meta-traps (16-20)

TRAP #16 — FEM pins on RAK4631: `setRfSwitchPins(37, 39)` flips
RadioLib into software RF-switch and MUTES TX at the FEM. Meshtastic's
canonical rak4631 variant comments out TXEN/RXEN and uses only
`setDio2AsRfSwitch(true)`. Symptom: `TX st=0` forever, zero AIR RX.

TRAP #17 — fake `TX st=0`: RadioLib `transmit()` polls
`while(!digitalRead(IRQ))`; a DIO1 latched HIGH by a previously
delivered RX packet (continuous RX leaves it set until `readData`)
makes it exit instantly — success without RF. Fix on BOTH boards:
clear IRQs (`clearIrq(RADIOLIB_SX126X_IRQ_ALL)`) immediately before
`transmit()`. The bridge-side variant degraded with uptime: fresh
boards hear each other; after ~30-60 min TX goes phantom while RX,
serial and liveness all look perfect. Until the pre-clear build is
flashed everywhere, **treat "X stopped hearing Y" as "restart both
radios" before any protocol debugging.**

TRAP #18 — ACK-over-air was never a CRC problem: it is duty-cycle
math. At SF11/250 a 240 B chunk is ~2.2 s on air and the sender
retried every 2 s → ~100% TX duty → a 1.3 s ACK can never fit a gap.
kDefaultAckTimeoutMs 6000 opens ~4 s TX-free cycles; tetherd answers
each chunk ACK with a 12x/1 s repeat train. Verified end-to-end:
chunk flow collapsed to real over-air ACKs (AIR RX #44-48,
`uplink message complete msg_id=1 payload=241`).

TRAP #19 — the 'm' profile is volatile: MVS boots on tether defaults
(BW125/CR4:8/sync F3/902.3) and only speaks to the bridge after the
console 'm' (Meshtastic LONG_FAST). A board reboot silently un-does
'm' — this explains nearly ALL "link died at random times" episodes
(both ends must be re-aligned with 'm' + kSetConfig after ANY boot).
Automate or make the profile persistent before trusting field tests.

TRAP #20 — receiver-thread starvation in tetherd: OnMessage/OnAck ran
inline on the Receiver goroutine; one hung STT/forge HTTP call (no
timeout) or an inline ACK repeat sleep wedged reassembly and dropped
every later chunk with ZERO logs (transport drops silently when its
rx channel is full). Both handlers are now own-goroutine + deadline.
Symptom to recognize: bridge serial shows `rd` chunk frames but
tetherd never logs `uplink message complete`.

Mic status (open): a 4 s take encodes 94 Opus frames (CAPSTAT) but
every frame is 6 B (DTX silence) and MIC PROBE reports rms 13k/peak
32626 CONSTANT for silent AND loud input — the I2S-std MSM261 pins
(47/15/48, EN 35) sample a constant digital pattern, i.e. the mic is
not actually driving DATA. Next experiments: MIC RAW hex dump (in
firmware), try ws_pol/bit_shift/slot variants, and confirm the MVS
backplate mic part number (MP34DT05 PDM on some revisions -> would
need kMicInterface kPdm, CLK=WS pin, DATA=DIN pin).

## TRAP #21 (SOLVED 2026-11-30) — voiced audio reboots the handheld: stack canary in SILK

`CMD:TONE` (440 Hz PCM injected into `I2SMic::ReadSamples`, then PTT)
reproduced it instantly: `Guru Meditation: Stack canary watchpoint
triggered (audio_capture)` inside `silk_pitch_analysis_core_FLP`
(backtrace `silk_Encode -> opus_encode_native -> OpusEncoder::EncodeFrame
-> AudioCapture::RunOnce`). The 12 KB capture-task stack suffices for
DTX-silence frames ONLY — SILK float pitch search runs solely on voiced
input. So "mic frames arrive but nothing ever transcribes" was really
"the board REBOOTS the moment real sound reaches the encoder", and those
reboots looked like the earlier mystery resets. Fix: `kStackAudio 12288
-> 32768`. Validated immediately: voiced frames (avg 20 B) -> LoRa ->
bridge -> tetherd -> Parakeet -> **webui transcript `Yeah.`**, with
genuine over-air 62 B ACK frames driving `uplink message complete`.

**Lesson**: any encoder whose silent path short-circuits (DTX/VAD/CBR)
must be integration-tested with a SYNTHETIC VOICED signal, not room
silence — silence exercises ~30 % of the DSP stack.

## Mic die itself (STILL OPEN)

With the crash fixed, ambient capture STILL returns the deterministic
`6,1800,-19514,-14834` pattern: the MSM261 is not driving DATA. Ruled
out so far (each reflashed + retested): std `bit_shift=false`, PDM RX
@8 kHz and @16 kHz (CLK=GPIO15, DATA=GPIO48), std + MCLK on GPIO46.
The pattern is byte-identical across silent AND loud takes in every
configuration -> the die is not clocked/biased per datasheet.
**Next**: the MVSR backplate schematic (LilyGo publishes per-backplate
pin_maps) or a scope on BCLK/WS/MCLK/DATA at the backplate header during
a take to find the dead line. `CMD:TONE` remains the way to exercise the
full voice chain independent of the mic.
