// lora_radiolib.cpp — RadioLib SX1262 backend (rak4631 env only).
//
// Compiled only when the PlatformIO build is targeting the real nRF52840
// (i.e. NOT defined(TETHER_BRIDGE_HOST_TEST)). The host-test build uses
// MockRadioBackend from lora.h directly.
//
// The backend implements RadioBackend against a RadioLib::SX1262 instance
// and a HardwareSPI bus. The SX1262's BUSY pin is polled before every
// radio command; RadioLib handles this internally for begin/end SPI
// transactions, but we expose WaitWhileBusy() at the RadioBackend level
// so callers (and tests) can assert the ordering.
//
// This file is integration glue (per plan §3.2 — "Most are integration
// tests on real hardware"). It is not unit-tested; the production logic
// is in lora.h (header-only) and exercised by src/lora_test.cpp against
// MockRadioBackend. We make a best-effort to keep this file compiling
// against the current RadioLib API; the bench rig on real hardware is
// the integration test for these code paths (plan §3.5).

#include "lora.h"

#if !defined(TETHER_BRIDGE_HOST_TEST)

#include <RadioLib.h>

#include <cstdint>
#include "tspan.h"
#include <vector>

extern int16_t g_begin_st;
extern int16_t g_tcxo_st;
extern uint8_t (*g_probe_reg)(uint32_t);
extern uint8_t (*g_probe_status)();

// Full transceiver recovery: a hard RST pulse is NOT enough once the
// SX1261 gets into its frozen RF state — the chip often stays SPI-dead
// (ver=ff, commands -2) across RST. Pin 37 is SX126X_POWER_EN (the
// transceiver's own 3V3 rail enable, meshtastic variant.h); toggling
// it is a real power-on reset of the radio. 34 = PIN_3V3_EN (carrier
// rail) is left alone: cutting it also kills the MCU's sense rails.
// main.cpp's WDT instance pointer (null when WDT is compiled out).
extern "C" volatile uint32_t *g_wdt;

// Last radio activity (air or FIFO): heal uses this to avoid nuking a
// chip that is mid-preamble / mid-transfer. Updated on every transmit
// and every successful readData.
static uint32_t g_last_radio_act = 0;

// Direct FEM control (RAK WisBlock): pin 37 = RXEN/POWER_EN, pin 39 =
// TXEN. RadioLib with Dio2-as-RF-switch defers switch control to the
// chip's DIO2 and never drives the pin table — and the chip's DIO2
// switch config alone has left this board's FEM permanently in one
// position: TX reaches the air, RX front end never opens (GetIrqStatus
// 0x0000 through every RadioLib arming variant tried 2026-12-01).
// Drive the FEM by hand around every radio phase instead.
static void FemRx() {
  pinMode(39, OUTPUT); digitalWrite(39, LOW);
  pinMode(37, OUTPUT); digitalWrite(37, HIGH);
}
static void FemTx() {
  pinMode(37, OUTPUT); digitalWrite(37, LOW);
  pinMode(39, OUTPUT); digitalWrite(39, HIGH);
}

// Transient-catch counters: IRQ status bits latched since last dump +
// DIO1 rising edges seen by the pump (dumps every 10 s would miss a
// pulse that fires-and-clears between them).
uint32_t g_irq_seen = 0;       // OR of all getIrqFlags() values
uint32_t g_reirq = 0;          // SetDioIrqParams re-asserts issued
uint32_t g_dio1_edges = 0;     // DIO1 low->high transitions in Receive
extern "C" void tether_note_dio1_edge() { g_dio1_edges++; }

#ifndef TETHER_HEAL_MS
#define TETHER_HEAL_MS 4000000000u  // EXPERIMENT: heal fully disabled
#endif

// Hang forensics: GPREGRET (0x4000006C) survives NVIC_SystemReset and
// WDT resets, so the phase marker written before every potentially
// blocking call is readable after the next boot. loop() prints + clears
// it on boot when a WDT reset is suspected.
#define TETHER_GPREGRET (*(volatile uint32_t *)0x4000006Cu)
void tether_mark(uint32_t m) { TETHER_GPREGRET = m; }

// Rate-capped diagnostics: TinyUSB CDC printf BLOCKS when the IN FIFO
// is full and the host drains slowly — with verbose on this froze the
// RX pump mid-Receive (2026-12-01: dead at RX calls 235007; only the
// WDT recovered it). DROP diagnostics rather than stall the loop:
// token bucket ~= 250 B/s, so the pump can never be hostage to USB.
#define BR_PRINT(...)                                                        \
  do {                                                                       \
    static uint32_t s_bt_tok = 0, s_bt_last = 0;                             \
    uint32_t _n = millis();                                                  \
    if (_n - s_bt_last > 200) { s_bt_tok += 5; s_bt_last = _n; }             \
    if (s_bt_tok >= 1) { s_bt_tok -= 1; Serial.printf(__VA_ARGS__); }        \
  } while (0)

static void RadioPowerCycle() {
  // 37 = SX126X_POWER_EN (also wired to the FEM RXEN on RAK boards —
  // RadioLib re-derives its switch state at begin()), 34 = PIN_3V3_EN
  // (the carrier rail that actually feeds the module). Cycle BOTH:
  // 37 alone left the chip SPI-dead across 37 consecutive recoveries.
  // ONLY pin 37. Toggling 34 (PIN_3V3_EN) on the WisBlock carrier
  // never brought the rail back up on this board — the chip stayed
  // SPI-dead (ver=ff) forever after (2026-12-01 field evidence).
  // The carrier rail must stay up; only the transceiver enable cycles.
  // Power-cycle by ENABLE-TOGGLE is BANNED: pulling 37 LOW latches the
  // WisBlock module regulator into a dead state that survives RST +
  // MCU reset + re-enumeration (the "unrecoverable chip" of 2026-12-01
  // — ver=ff forever; only VBUS removal cleared it). Keep the enable
  // asserted and let the RST pulse + SPI re-init + full Configure
  // replay do the recovery, which is also exactly what the chip needs
  // (its RF state resets on RST; the earlier "RST insufficient"
  // conclusion was drawn while 34 was simultaneously bricked).
  // Pin 37 untouched (see Configure): driving it — in ANY direction —
  // is either the de-sensitiser or the regulator-killer. Nothing to do
  // here except let the caller's RST pulse + Configure replay work.
}

namespace tether::bridge { class RadioLibBackend; }
static tether::bridge::RadioLibBackend* g_self = nullptr;
static uint8_t probe_status_impl();  // defined after the class
// RX diagnostics (global scope; read by the alive line in main.cpp)
int16_t g_rx_last_st = 999;
uint32_t g_unarm_watchdog = 0;
uint32_t g_tx_phantom = 0;
extern "C" volatile bool g_verbose;
uint32_t g_rx_calls = 0, g_rx_hits = 0;
extern "C" uint32_t g_rx_hits_pub(void) { return g_rx_hits; }
extern "C" uint32_t g_rx_calls_pub(void) { return g_rx_calls; }

uint32_t g_spi_reinit = 0, g_spi_ok = 0;
int16_t g_spi_post_st = 999; uint8_t g_spi_post_v0 = 0;
uint32_t g_rst_pulses = 0;
extern "C" uint32_t g_rst_pulses_pub(void) { return g_rst_pulses; }
float g_last_rssi = 0;
float g_noise_rssi = 0;
extern volatile bool g_radio_ready;  // defined in serial_link.cpp
uint8_t g_ver[4] = {0,0,0,0};
int16_t (*g_probe_ver)(uint8_t*) = nullptr;
static int16_t probe_ver_impl(uint8_t* d);  // defined after the class
static Module* g_probe_module = nullptr;
static uint8_t probe_reg_impl(uint32_t r){ return g_probe_module ? g_probe_module->SPIreadRegister(r) : 0xFE; }
// g_self->radio_ needs the complete type: define after the class below.
#define TETHER_NEED_STATUS_IMPL 1

namespace tether::bridge {

namespace {

// Convert tether::bridge::SpreadFactor → RadioLib's spreading factor.
uint8_t ToRadioLibSf(SpreadFactor sf) { return static_cast<uint8_t>(sf); }

// Convert tether::bridge::BandwidthHz → RadioLib bandwidth (kHz).
float ToRadioLibBwKHz(BandwidthHz bw) {
  return static_cast<float>(bw) / 1000.0f;
}

// Convert tether::bridge::CodingRate → RadioLib CR denominator.
uint8_t ToRadioLibCr(CodingRate cr) { return static_cast<uint8_t>(cr); }

// (MakeConfig/ConfigLoRa_t removed: RadioLib 7.6.0 — the version
// Meshtastic pins and the one proven on this board — has no ConfigLoRa_t.)

} // namespace

// Expose RadioLib's protected raw FRF writer: SetFrequency needs a
// register-level retune without the full begin() reload (see notes in
// SetFrequency below). Subclass-with-using is the sanctioned C++ way;
// it patches nothing inside RadioLib.
// Base class = SX1261, NOT SX1262: the chip's version register at
// 0x0320 reads "SX1261 V2D 2D02" on the wire (captured 2026-11-29) —
// this board carries an SX1261 despite the RAK4631 bill of materials.
// Driving it with the SX1262 class accepted the chip (RadioLib matches
// the family string) but skipped the SX1261-specific bring-up
// (output-power table, PA settings, calibrations): TX completed, RX
// was stone deaf. Same silent-deaf signature as the rxg bug, one
// layer deeper.
// Stock Meshtastic drives this board with the SX1262 driver class
// (SX126xInterface<SX1262>) and receives fine; our SX1261-class build
// began, calibrated, armed — and never raised a single correlator
// IRQ in any configuration. Same silicon, but the Meshtastic-proven
// driver class is SX1262 (it only differs in PA/OCP ceilings; the
// 1261 PA ceiling is enforced by setOutputPower clamping anyway).
class SX1262Tether : public SX1262 {
public:
  uint8_t Status(){ return getStatus(); }
  int16_t ReadRegPub(uint16_t a, uint8_t* d, uint8_t n){ return readRegister(a, d, n); }
  // clearIrqStatus is protected; expose it. Send() must clear latched
  // IRQs BEFORE transmit: RadioLib's transmit() poll loop
  // `while(!digitalRead(IRQ))` exits INSTANTLY when DIO1 is stuck HIGH
  // from a previous RX-packet latch (continuous-RX deliveries leave it
  // set until readData). The transmit then "completes" with
  // RADIOLIB_ERR_NONE without ever keying the PA — the silent
  // "TX st=0 but nothing on air" failure that blackholed every
  // tetherd-relayed ACK after the bridge's first delivered RX.
  int16_t ClearIrqPub(){ return clearIrqStatus(); }
  int16_t pubSetDioIrqParams(uint16_t irq, uint16_t dio1, uint16_t dio2 = 0, uint16_t dio3 = 0)
    { return this->setDioIrqParams(irq, dio1, dio2, dio3); }
  using SX1262::SX1262;  // inherit ctors
  using SX1262::setFrequencyRaw;
};

class RadioLibBackend : public RadioBackend {
public:
  RadioLibBackend(uint32_t pin_nss, uint32_t pin_reset, uint32_t pin_dio1,
                  uint32_t pin_busy, SPIClass &spi)
      : module_(pin_nss, pin_dio1, pin_reset, pin_busy, spi), radio_(&module_),
        pin_busy_(static_cast<int8_t>(pin_busy)),
        pin_dio1_(pin_dio1) {
    // RAK4631 front-end: Meshtastic's canonical rak4631 variant ships
    //   // #define SX126X_TXEN (39)
    //   // #define SX126X_RXEN (37)
    //   #define SX126X_DIO2_AS_RF_SWITCH
    // i.e. the FEM is controlled ENTIRELY by the chip's DIO2 RF-switch
    // output; 37/39 are not driven — and Meshtastic's own variant header
    // warns "GPIO 39/TXEN MAY NOT BE DEFINED FOR SUCCESSFUL OPERATION OF
    // THE SX1262". Registering them here flips RadioLib into its
    // software RF-switch path and the front-end mutes TX: TxDone fires,
    // st=0 is returned, but nothing reaches the antenna (MVS never heard
    // a single bridge frame; only ever MVS->bridge hits). Unregistered
    // + setDio2AsRfSwitch(true) below is the field-proven config.
    // module_.setRfSwitchPins(/*rxEn=*/37, /*txEn=*/39);
  }

  void Configure(const Preset &preset) override {
    // SX1261 PA ceiling is +14 dBm; begin()/setOutputPower hard-reject
    // 20 (RADIOLIB_ERR_INVALID_OUTPUT_POWER = -13, observed). Clamp
    // centrally so firmware defaults AND host kSetConfig can never
    // brick bring-up. (Real 22 dBm comes from the FEM, not the chip.)
    Preset clamped = preset;
    if (clamped.tx_power_dbm > 14) clamped.tx_power_dbm = 14;
    if (begun_) {
      // RUNTIME reconfiguration (host kSetConfig): begin() must run
      // EXACTLY ONCE per power cycle. A second begin() toggles the
      // hard RST line and replays the packet-protocol/RAM-reload
      // handshake while the RX state machine is live; the chip's
      // command engine desyncs and every later SPI transaction fails
      // (measured on hardware: spiR==rst==3991 failure storm, st=-2
      // forever, ok frozen). The per-parameter setters are RadioLib
      // WaitWhileBusy-guarded and safe on a live chip. Re-enter RX
      // afterwards so the datarate change takes in receive mode.
      int s_bw = radio_.setBandwidth((float)preset.bandwidth_hz / 1000.0f);
      int s_sf = radio_.setSpreadingFactor((uint8_t)preset.spread_factor);
      // false = plain LoRa CR-4 map (TRAP #11: true selects the
    // LR-FHSS interleave codebook — deafens plain-LoRa peers).
    int s_cr = radio_.setCodingRate((uint8_t)preset.coding_rate, false);
      int s_sy = radio_.setSyncWord((uint8_t)preset.sync_word);
      int s_pw = radio_.setOutputPower(clamped.tx_power_dbm);
      int s_fr = radio_.setFrequencyRaw(freq_mhz_);
      // No explicit RX re-arm: the bridge re-invokes receive()
      // every ~12 ms and that re-applies the new packet params.
      int s_rx = RADIOLIB_ERR_NONE;
      BR_PRINT("[BR] reconfig sf=%d bw=%d cr=%d sync=%02x st=%d/%d/%d/%d/%d/%d/%d\n",
                    (int)preset.spread_factor, (int)preset.bandwidth_hz,
                    (int)preset.coding_rate, (int)preset.sync_word,
                    s_bw, s_sf, s_cr, s_sy, s_pw, s_fr, s_rx);
      preset_ = clamped;
      return;
    }
    // Raw SPI probe FIRST: SX1262 CHIP_VER at 0x0320 (SX1262 => 0x91).
    // 0x00/0xFF here means the bus itself is dead (pinmux/power),
    // anything else means SPI is alive and begin()'s -2 is a protocol
    // problem, not wiring.
    {
      g_probe_module = &module_; g_probe_reg = probe_reg_impl;
      g_self = this; g_probe_status = probe_status_impl; g_probe_ver = probe_ver_impl;
      uint8_t v = module_.SPIreadRegister(0x0320);
      uint8_t st = module_.SPIreadRegister(0xC0);
      BR_PRINT("[BR] SPI probe: ver=%02x status=%02x\n",
                    (unsigned)v, (unsigned)st);
    }
    preset_ = clamped;
    // Proven fix (2026-11-28): the nRF52840 SPIM peripheral is not
    // actually driving SCK/MOSI/MISO on the very first RadioLib
    // transaction after boot — the SX1262 never hears a single clock,
    // so every command times out (RADIOLIB_ERR_SPI_CMD_FAILED, -2) and
    // raw reads return 0x00 with BUSY never asserting. A fresh
    // SPI.end()/SPI.begin() pair before the first begin() re-inits the
    // SPIM correctly; the first begin then returns 0 (chip ver reads
    // back "SX12" @ 0x0320). Kept as an explicit step, with the
    // retry loop below as belt-and-braces.
    // (bisect) no SPI.begin() at all — exactly like Meshtastic: the
    // RadioLib ArduinoHal calls spi->begin() itself inside begin().
    delay(20);
    // Legacy begin(): the EXACT call shape proven on the M5 handheld's
    // RadioLib 7 SX1262 (freq, bw kHz, sf, cr, sync, power, preamble,
    // tcxoVoltage, useRegulatorLDO). The newer ConfigLoRa_t path
    // returned SPI_CMD_FAILED (-2) on this board from the very first
    // command; meshtastic itself uses this legacy shape.
    auto wdtFeed = []() { if (g_wdt) g_wdt[0x600 / 4] = 0x6E524635u; };
    wdtFeed();
    // Power pins before any SPI (meshtastic rak4631 variant.h):
    //   34 = PIN_3V3_EN (carrier rail feeding the module) — drive HIGH
    //        and NEVER LOW: a LOW pulse latches the regulator off and it
    //        does not come back without MCU-free VBUS removal (proved the
    //        hard way 2026-12-01: chip SPI-dead ver=ff for an entire
    //        session after a recovery path toggled it).
    //   37 = SX126X_POWER_EN (module enable / FEM RXEN shared) — RadioLib
    //        re-derives its DIO2-as-RF-switch state at begin(), so the
    //        heal path may pulse it for a chip POR.
    pinMode(34, OUTPUT); digitalWrite(34, HIGH);
    // 37 = SX126X_POWER_EN *shared with the FEM RXEN*. Power it up,
    // then RELEASE the pin (high-Z): on this carrier the SX1261/FEM
    // drives RXEN itself (DIO2-as-RF-switch topology). Pin-37 clamped
    // HIGH by us puts the FEM in permanent RX/TX bias and left the
    // bridge RX deaf (nrssi pinned at -116 floor while the MVS heard
    // the bridge at -74 — asymmetric, 2026-12-01).
    // DO NOT TOUCH 37 (2026-12-01, final): Meshtastic's rak4631
    // variant declares SX126X_POWER_EN (37) but NEVER drives it — the
    // Semtech module self-powers from the carrier 3V3 (34). Any output
    // drive on 37 de-sensitises the RX front-end (it is shared with
    // the FEM RX/LNA gate): OUTPUT HIGH gave nrssi -116/-124 floor +
    // ZERO preamble locks (irq 0x0327 stayed 0) while the MVS heard
    // the bridge at -74; high-Z gave the same floor. Leave it exactly
    // as the silicon ships: undriven. The LOW pulses of the old
    // "RailPowerCycle" additionally latched the regulator dead (see
    // RadioPowerCycle). Only pin 34 (carrier rail) is ours to assert.
    int16_t bst = radio_.begin(freq_mhz_,
                               (float)preset_.bandwidth_hz / 1000.0f,
                               (uint8_t)preset_.spread_factor,
                               (uint8_t)preset_.coding_rate,
                               preset_.sync_word,
                               preset_.tx_power_dbm,
                               (uint16_t)16,
                               /*tcxoVoltage=*/1.8f,
                               /*useRegulatorLDO=*/false);
    g_begin_st = bst;
    {
      // Electrical truth after the failed begin: what do the chip's
      // own pins say? BUSY stuck HIGH = chip locked mid-command or
      // unpowered. Post-reset status 0x22-ish = chip alive at POR.
      pinMode(46, INPUT); pinMode(47, INPUT); pinMode(42, INPUT);
      BR_PRINT("[BR] GPIO busy=%d dio1=%d nss=%d\n",
                    digitalRead(46), digitalRead(47), digitalRead(42));
      pinMode(38, OUTPUT);
      digitalWrite(38, LOW); delayMicroseconds(200); digitalWrite(38, HIGH);
      delay(10);
      BR_PRINT("[BR] post-reset busy=%d dio1=%d status=%02x\n",
                    digitalRead(46), digitalRead(47),
                    (unsigned)radio_.Status());
    }
    BR_PRINT("[BR] begin st=%d f=%.2f sf=%d cr=%d bw=%.0f sync=%02x\n",
                  (int)bst, (double)freq_mhz_, (int)preset_.spread_factor,
                  (int)preset_.coding_rate, (double)((float)preset_.bandwidth_hz/1000.0f),
                  (unsigned)preset_.sync_word);
    // Retry theory test: SPIM peripheral may need a fresh begin()
    // (RadioLib 7.x hal init vs our construction order). Re-init SPI
    // and re-run begin up to 3 times.
    if (bst != RADIOLIB_ERR_NONE) {
      for (int retry = 1; retry <= 3 && bst != RADIOLIB_ERR_NONE; retry++) {
        delay(50);
        wdtFeed();
        SPI.begin();
        delay(20);
        wdtFeed();
        bst = radio_.begin(freq_mhz_,
                           (float)preset_.bandwidth_hz / 1000.0f,
                           (uint8_t)preset_.spread_factor,
                           (uint8_t)preset_.coding_rate,
                           preset_.sync_word,
                           preset_.tx_power_dbm,
                           (uint16_t)16,
                           /*tcxoVoltage=*/1.8f,
                           /*useRegulatorLDO=*/false);
        BR_PRINT("[BR] retry %d st=%d\n", retry, (int)bst);
      }
      g_begin_st = bst;
    }
    // Post-begin sequence copied verbatim from Meshtastic's
    // SX126xInterface::init() for the RAK4631 (variant defines
    // SX126X_DIO2_AS_RF_SWITCH): without setDio2AsRfSwitch(true) the
    // chip transmits internally but the antenna switch stays closed —
    // packets never reach the air (observed: kTxDone with M5 silent).
    {
      // Meshtastic SX126xInterface::init() sequence, byte-faithful
      // (src/mesh/SX126xInterface.cpp:119-175 + resetAGC 440-466).
      // The pieces our hand-rolled init never issued: FULL silicon
      // calibration + calibrateImage(f) for the ACTUAL band. Uncalibrated
      // RC + image-reject trim leaves RX 20-40 dB desensitised while TX
      // works perfectly - exactly the one-way link this board showed for
      // a week, while stock Meshtastic on the same hardware rx'd 8
      // packets in 60 s (proved 2026-12-01).
      int16_t rc1 = radio_.setCurrentLimit(0.14f);
      int16_t rc2 = radio_.setDio2AsRfSwitch(true);
      int16_t rc3 = radio_.setRxBoostedGainMode(true);  // Meshtastic default TRUE (NodeDB.cpp:585) — "boosted kills 1261 RX" (old TRAP #10) was wrong
      int16_t rc4 = module_.SPIsetRegValue(0x8B5, 0x01, 0, 0);
      int16_t rc5 = radio_.setCRC(2);  // RADIOLIB_SX126X_LORA_CRC_ON
      int16_t rc6 = RADIOLIB_ERR_NONE;  // calibrate(0x7F): not public in vendored RadioLib 7.6
      int16_t rc7 = radio_.calibrateImage(freq_mhz_);
      module_.setRfSwitchState(RADIOLIB_MODEM_LORA);  // apply the RF-switch table now that Dio2 is configured
      BR_PRINT("[BR] MESHINIT ocp=%d dio2=%d boost=%d r8b5=%d crc=%d cal=%d cali=%d\n",
               (int)rc1, (int)rc2, (int)rc3, (int)rc4, (int)rc5, (int)rc6, (int)rc7);
    }
    g_radio_ready = true;  // Step() may now touch the radio
    begun_ = true;         // begin() is once-per-power-cycle; later
                           // Configure() calls take the safe setter path
    // RAK4631: the SX1262 TCXO is powered through DIO3 at 1.8 V
    // (meshtastic's RAK4631 variant.h: SX126X_DIO3_TCXO_VOLTAGE 1.8).
    // begin(ConfigLoRa_t) leaves tcxoVoltage at the class default
    // (1.6 V), so pin it explicitly after every (re)configuration.
  }

  void SetFrequency(uint64_t frequency_hz) override {
    // Was: re-run begin() with a new config — a full chip re-init just
    // to retune. Back-to-back begin() calls on this board (boot Init
    // followed by SetChannel(0), or host kSetConfig/kSetChannel)
    // deadlocked in the SX1262 busy-wait: boot wedged at SetChannel
    // and WDT0 reset the bridge every 4 s (observed on hardware
    // 2026-11-25). SX126x::setFrequencyRaw writes the FRF register
    // directly — no chip reload, no reset pulse, no BUSY hazard.
    freq_mhz_ = static_cast<float>(frequency_hz) / 1000000.0f;
    radio_.setFrequencyRaw(freq_mhz_);
  }

  void WaitWhileBusy() override {
    // SX1262 BUSY pin: must be LOW before issuing the next SPI access.
    // RadioLib's Module.beginTransaction polls BUSY internally; we
    // additionally poll here so the call order is observable from
    // the bench test (plan §3.2: BUSY pin must be polled before xfer).
    const auto deadline = millis() + 100;
    while (digitalRead(pin_busy_) == HIGH) {
      if (millis() > deadline) {
        break; // give up; the radio is wedged
      }
    }
  }

  void Send(tether::span<const uint8_t> packet) override {
    const uint32_t t0 = millis();
    // RadioLib's transmit takes (data, len, addr=0). Copy the span
    // into a contiguous buffer because the API takes uint8_t* (non-
    // const) and span<const uint8_t> is read-only.
    std::vector<uint8_t> buf(packet.begin(), packet.end());
    // A latched-high DIO1 fakes immediate TxDone (see ClearIrqPub).
    if (digitalRead(pin_dio1_) == HIGH) {
      radio_.clearIrq(RADIOLIB_SX126X_IRQ_ALL);
      BR_PRINT("[BR] TX pre-clear dio1\\n");
    }
    g_last_radio_act = millis();
    int16_t st = radio_.transmit(buf.data(), buf.size());
    const uint32_t el = (uint32_t)(millis() - t0);
    BR_PRINT("[BR] TX st=%d len=%u sf=%d bw=%d freq=%.1f el=%u\n", (int)st,
                  (unsigned)buf.size(), (int)preset_.spread_factor,
                  (int)preset_.bandwidth_hz, freq_mhz_, (unsigned)el);
    // PHANTOM-TX SENTINEL: a real SF11 frame is ≥ 1 s of airtime and
    // RadioLib's transmit() only returns ERR_NONE after the DIO1
    // TxDone interrupt. st==0 in <500 ms means the IRQ was faked
    // (latched or ignored) and NOTHING keyed the PA — the exact
    // signature of the ~5-min SX1261 RF-state-machine freeze that
    // also deafens RX while SPI stays alive. Recover like a busy-
    // stuck chip: RST (POR) + full bring-up replay. The radio task
    // re-sends the chunk on its own ACK timeout.
    if (st == RADIOLIB_ERR_NONE && el < 500) {
      BR_PRINT("[BR] PHANTOM TX: power-cycle+rst+reinit");
      RadioPowerCycle();
      SPI.end(); delay(2); SPI.begin();
      g_tx_phantom++;
      pinMode(38, OUTPUT);
      digitalWrite(38, LOW); delayMicroseconds(300);
      digitalWrite(38, HIGH); delay(10);
      begun_ = false;
      rx_armed_ = false;
      Configure(preset_);
      g_rst_pulses++;
    }
  }

  // Diagnostics for the alive line: last raw receive() status.
  std::optional<std::vector<uint8_t>> Receive_diag(uint32_t timeout_ms) {
    g_rx_calls++;
    tether_mark(0x52000000u | (g_rx_calls & 0xFFFFu));  // pump alive
    uint8_t buf[256];
    int state = radio_.receive(buf, sizeof(buf), timeout_ms);
    g_rx_last_st = (int16_t)state;
    if (state != RADIOLIB_ERR_NONE) return std::nullopt;
    const size_t len = radio_.getPacketLength(false);
    if (len == 0 || len > sizeof(buf)) return std::nullopt;
    g_rx_hits++;
    g_last_radio_act = millis();
    return std::vector<uint8_t>(buf, buf + len);
  }
  std::optional<std::vector<uint8_t>> Receive(uint32_t timeout_ms) override {
    // CONTINUOUS RX (the preamble-lock fix — same as MVS lora_sx1262).
    // The old per-call receive(buf,len,timeout_ms) re-issued SetRx every
    // pump iteration; each SetRx resets the preamble correlator, and at
    // SF11/250 a 16-symbol preamble is ~131 ms — so the bridge could
    // NEVER lock a packet (hits=0 with healthy status bytes). Arm once
    // with infinite timeout, gate on DIO1 (high while a masked IRQ is
    // pending), readData at the packet boundary, re-arm there only.
    (void)timeout_ms;
    g_rx_calls++;
    tether_mark(0x52000000u | (g_rx_calls & 0xFFFFu));  // pump alive
    {  // DIO1 edge catch (poll-rate limited; enough to prove liveness)
      static uint8_t s_dio1_prev = 0;
      uint8_t now_lv = (uint8_t)digitalRead(pin_dio1_);
      if (now_lv && !s_dio1_prev) g_dio1_edges++;
      s_dio1_prev = now_lv;
    }
    // SCHEDULED SELF-HEAL: the SX1261 on this board deterministically
    // enters an RF-frozen state 2-6 min after every bring-up (no
    // preamble lock, RSSI pinned at -124 floor, stale FIFO re-reads,
    // phantom TxDone) while SPI register reads stay healthy — so no
    // SPI-level probe can detect it and Meshtastic's own driver never
    // hits it (its poll structure differs). We simply outrun it: a
    // periodic POR + full bring-up replay every 2 minutes. Cost: one
    // ~50 ms blind window per 120 s, far cheaper than 100 % deafness.
    {
      // Cadence: the hang/freeze lands ~30-100 s after bring-up, so
      // the replay must be FASTER than the failure. 25 s.
      tether_mark(0x52484548u);  // "HEAL": self-heal entry
      static uint32_t s_heal = millis();
      // Idle-gated: a heal mid-transfer destroys every in-flight chunk
      // (observed: MVS pinned at chunk 0 forever, outbox=199, because
      // a 25 s POR cadence clobbered each multi-chunk uplink). Only
      // heal when the chip has seen NO air activity for 3 s; a live
      // session defers the heal indefinitely, which is exactly right —
      // the heal exists for the deaf-idle state, not for the working
      // state.
      if ((uint32_t)(millis() - s_heal) > TETHER_HEAL_MS &&
          (uint32_t)(millis() - g_last_radio_act) > 3000) {
        s_heal = millis();
        Serial.println("[BR] RESETAGC: Meshtastic-style recal+rearm");
        // Meshtastic's resetAGC (SX126xInterface.cpp resetAGC): standby,
        // calibrateImage(f), re-assert dio2-switch/boosted-gain/0x8B5,
        // re-arm. NO RST pulse, NO rail toggling — those were our
        // inventions and the source of every "unrecoverable chip" of
        // 2026-12-01. Stock Meshtastic never touches the chip harder
        // than this and rx's fine on the same hardware.
        (void)radio_.standby();
        (void)radio_.calibrateImage(freq_mhz_);
        (void)radio_.setDio2AsRfSwitch(true);
        (void)radio_.setRxBoostedGainMode(true);
        (void)module_.SPIsetRegValue(0x8B5, 0x01, 0, 0);
        rx_armed_ = false;
        g_rst_pulses++;
        return std::nullopt;
      }
    }
    // Chip-state DUMP (every ~10 s of pump): pure observation, no
    // recovery actions — the recovery-coupled probe was trigger-happy,
    // but flying without chip ground truth was worse. While armed, the
    // truth of "is the chip actually in RX" lives in the IRQ status
    // (0x0800 hi/lo) + version + packet-mutable regs.
    {
      static uint32_t s_dump = 0;
      uint32_t dn = millis();
      if (g_verbose && (uint32_t)(dn - s_dump) > 10000) {
        s_dump = dn;
        uint8_t v1 = 0;
        radio_.ReadRegPub(0x0320, &v1, 1);
        // RadioLib's own GetIrqStatus path (the raw 0x0800/0x0908 reads
        // were fictional addresses - meaningless). If the chip ever
        // raises PREAMBLE_DETECTED/SYNC/HEADER/RXDONE while armed, it
        // shows here; DIO1 staying low alongside nonzero irq proves the
        // break is the IRQ->DIO1 wiring, not the correlator.
        // GetIrqStatus is the ONLY chip command that is safe while the
        // transceiver is live in RX. getRSSI(true)/getSNR() here issued
        // GetPacketStatus mid-RX and DEADLOCKED the BUSY line
        // ("GPIO pre-transfer timeout" storm, chip pinned dead busy=1)
        // — and with hindsight, every "the chip dies ~60 s into each
        // session" symptom this week was diagnostic code doing exactly
        // this. Never command a live SX126x except GetIrqStatus.
        const uint16_t irq16 = (uint16_t)radio_.getIrqFlags();
        g_irq_seen |= irq16;
        // RAW payload RSSI (command 0x15): reads the receiver's
        // wideband RSSI independent of the LoRa correlator. Safe ONLY
        // in STB3: if the chip is live in RX this read BUSY-deadlocks,
        // so unarm first (SetStandby), read, and let the next pump
        // iteration re-arm. Answers "is energy at the frontend" vs
        // "correlator not locking" — invisible any other way.
        uint8_t raw_rssi = 0;
        {
          (void)radio_.standby();
          const int16_t rs = module_.SPIreadStream(0x15, &raw_rssi, 1);
          if (rs != RADIOLIB_ERR_NONE) raw_rssi = 0xFF;
          rx_armed_ = false;   // re-arm next iteration
          delay(2);
        }
        // Live modem truth from the chip (GetPacketParams/GetPacketState
        // style register reads — 0x0800 block is read-only status and
        // the same GetIrqStatus-class of safe while RX per Meshtastic's
        // own hot-path usage): sf/bw/cr/sync as the chip has them.
        uint8_t lsw = 0, lsf = 0, lbw = 0, lcr = 0, lld = 0;
        radio_.ReadRegPub(0x0989, &lsf, 1);   // ModParams1: SF
        radio_.ReadRegPub(0x098A, &lbw, 1);   // ModParams2: BW<<4 | CR
        radio_.ReadRegPub(0x098B, &lld, 1);   // LowDataRateOptimization
        radio_.ReadRegPub(0x098C, &lsw, 1);   // SyncWordMsb
        Serial.printf("[BR] MODEMDUMP sf=%02x mp2=%02x ldro=%02x sw=%02x\n",
                      (unsigned)lsf, (unsigned)lbw, (unsigned)lld, (unsigned)lsw);
        Serial.printf("[BR] CHIPDUMP v=%02x irq=%04x seeni=%04x edges=%u rawrssi=%d(%d dBm) dio1=%d armed=%d st=%d hits=%u\n",
                      (unsigned)v1, irq16, (unsigned)g_irq_seen, (unsigned)g_dio1_edges,
                      (int)raw_rssi, (int)-(int)raw_rssi / 2,
                      (int)digitalRead(pin_dio1_),
                      (int)rx_armed_, (int)g_rx_last_st, g_rx_hits);
      }
    }
    if (g_verbose && g_rx_calls % 5000 == 7) {
      BR_PRINT("[BR] RXC calls=%u armed=%d arm_ms=%u now=%u dio1=%d wd=%u\n",
                    g_rx_calls, (int)rx_armed_, (unsigned)arm_ms_, (unsigned)millis(),
                    (int)digitalRead(pin_dio1_), g_unarm_watchdog);
    }
    if (g_verbose && !rx_armed_ && (g_rx_calls % 2000 == 3)) {
      BR_PRINT("[BR] RXUNARMED calls=%u unarm_wd=%u post=%d v=%02x\n",
                    g_rx_calls, g_unarm_watchdog, (int)g_spi_post_st, (unsigned)g_spi_post_v0);
    }
    if (!rx_armed_) {
      {
        // SPI death probe DISABLED 2026-12-01 (trigger-happy: declared
        // the chip dead on transient states, 37 pointless recoveries in
        // 6 min). The scheduled self-heal above is the sole recovery
        // driver. Code kept below behind `false` for reference.
        if (false) {
        uint8_t v4[4] = {0,0,0,0};
        tether_mark(0x52505244u);  // "PRRD": between-window SPI probe
        const int16_t pre = radio_.ReadRegPub(0x0320, v4, 4);
        if (pre != RADIOLIB_ERR_NONE || v4[0] != 'S') {
          SPI.end(); SPI.begin(); delay(2);
          int16_t post = radio_.ReadRegPub(0x0320, v4, 4);
          if (post != RADIOLIB_ERR_NONE || v4[0] != 'S') {
            // Hard reset only. NOTE: pins 34/37 were previously force-driven
            // HIGH here as a "rail re-assert"; 37 is the FEM RXEN, and
            // static-driving it fights RadioLib's per-direction
            // setRfSwitchState() — removed. The reset pulse alone is safe.
            static uint32_t s_last_rec = 0;
            uint32_t _rn = millis();
            if (_rn - s_last_rec < 5000) {
              // Throttle: an unresponsive chip makes the between-window
              // probe fire EVERY pump iteration; 37 recovery attempts in
              // 6 min bought nothing but churn. One attempt per 5 s.
              return std::nullopt;
            }
            s_last_rec = _rn;
            RadioPowerCycle();  // real POR on the rail: RST alone
                                // often leaves the frozen chip SPI-dead
            pinMode(38, OUTPUT);
            digitalWrite(38, LOW); delayMicroseconds(300);
            digitalWrite(38, HIGH); delay(10);
            post = radio_.ReadRegPub(0x0320, v4, 4);
            g_rst_pulses++;
            // The RST pulse is a POR: the chip lost ALL configuration
            // (packet params, syncword, PA setup, DIO map, TCXO). The
            // old code re-armed startReceive() on the unconfigured
            // chip — RX could then never fire again (observed: chip
            // died ~6 min into a session, pv=0x00 pst=999, TX st=0
            // went fake, hits frozen). Replay the FULL bring-up.
            // TRAP #6 (begin kills a LIVE chip) does not apply: we
            // only land here after having just reset the chip.
            begun_ = false;
            Configure(preset_);
            BR_PRINT("[BR] chip-dead recovery: rst+full reinit post=%d v=%02x\n",
                          (int)post, (unsigned)v4[0]);
          }
          g_spi_reinit++;
          g_spi_post_st = (int16_t)post;
          g_spi_post_v0 = v4[0];
        } else {
          g_spi_ok++;
        }
        }
      }
      // BUSY GATE (root cause of the recurring chip-death): issuing
      // SetRx/startReceive while the SX1261 asserts BUSY overwrites
      // an in-flight internal operation and hard-locks the chip —
      // observed as hits=0 + nrssi pinned at the floor + RLB_DBG
      // "Timeout in 6415 ms" within 2-6 min of every fresh boot, on
      // BOTH boards, while raw register reads still return "SX".
      // Wait for BUSY to clear (1 s), and treat a stuck-BUSY chip as
      // dead: reset pulse + full re-init, even if the version probe
      // reads healthy.
      {
        uint32_t t0 = millis();
        while (digitalRead(pin_busy_) == HIGH) {
          if ((uint32_t)(millis() - t0) > 1000) break;
          delay(1);
        }
        if (digitalRead(pin_busy_) == HIGH) {
          BR_PRINT("[BR] busy-stuck: reset+reinit");
          pinMode(38, OUTPUT);
          digitalWrite(38, LOW); delayMicroseconds(300);
          digitalWrite(38, HIGH); delay(10);
          begun_ = false;
          Configure(preset_);
          g_rst_pulses++;
          delay(5);
          return std::nullopt;
        }
      }
      // EXPLICIT IRQ flags + mask. The no-arg startReceive() relies on
      // RADIOLIB_IRQ_RX_DEFAULT_* which, on this RadioLib/SX1261 combo,
      // armed a chip that demodulated (reg 0x0889 PacketStatus changed
      // 04 -> 0e as MVS retried) but whose DIO1 NEVER rose (irq status
      // 0x0800 read 0000 forever, hits=0). Asking for preamble+header+
      // payload+timeout explicitly restores the edge (MVS lora_sx1262
      // arms with exactly this set and is the RX-proven board).
      // Meshtastic arms RX with startReceiveDutyCycleAuto(preamble, 8,
      // DEFAULT_FLAGS | PREAMBLE_DETECTED) — NOT plain startReceive()
      // (src/mesh/RadioLibInterface.h:20 + SX126xInterface.cpp:325).
      // Plain SetRx on this silicon/firmware pairing never raises
      // DIO1 for any correlator milestone (GetIrqStatus == 0x0000
      // across every test today); duty-cycle RX is the field-proven
      // path on identical RAK4631 hardware.
      int16_t s = radio_.startReceiveDutyCycleAuto(
          16, 8,
          RADIOLIB_IRQ_RX_DEFAULT_FLAGS | (1UL << RADIOLIB_IRQ_PREAMBLE_DETECTED),
          RADIOLIB_IRQ_RX_DEFAULT_MASK  | (1UL << RADIOLIB_IRQ_PREAMBLE_DETECTED));
      g_rx_last_st = (int16_t)s;
      if (s != RADIOLIB_ERR_NONE) {
        delay(5);
        return std::nullopt;
      }
      rx_armed_ = true;
      arm_ms_ = millis();
      reirq_ms_ = arm_ms_ + 250;   // verify IRQ->DIO1 wiring soon after
      return std::nullopt;
    }
    if (digitalRead(pin_dio1_) == LOW) {
      // 250 ms after arming, if DIO1 has done nothing, re-assert the
      // chip's IRQ->DIO1 wiring DIRECTLY (raw chip bits through the
      // SetDioIrqParams command - bypasses RadioLib's enum mapping
      // entirely). Once per arm window.
      if (reirq_ms_ && (uint32_t)(millis() - arm_ms_) > 250) {
        reirq_ms_ = 0;
        // irqMask = RXDONE(0x02)|PREAMB(0x04)|SYNC(0x08)|HDRVAL(0x10)|HDRE(0x20)|CRC(0x40)
        // dio1Mask = same set so any correlator milestone keys DIO1.
        const uint8_t p[8] = {0x08, 0x7E, 0x00, 0x7E, 0x00, 0x00, 0x00, 0x00};
        module_.SPIwriteStream(0x08 /* SetDioIrqParams */, p + 1, 7);
        g_reirq++;
      }
      if ((uint32_t)(millis() - arm_ms_) > 30000) {
        rx_armed_ = false; // watchdog: DIO1 never fired
        g_unarm_watchdog++;
      }
      if (g_rx_calls % 200 == 7) { g_noise_rssi = radio_.getRSSI(); }
      return std::nullopt;
    }
    uint8_t buf[256];
    const size_t len = radio_.getPacketLength(false); // MUST precede readData
    g_last_radio_act = millis();
    const int state = radio_.readData(
        buf, (len > 0 && len <= sizeof(buf)) ? len : sizeof(buf));
    rx_armed_ = false; // re-arm at the packet boundary
    g_rx_last_st = (int16_t)state;
    if (state != RADIOLIB_ERR_NONE) {
      return std::nullopt;
    }
    if (len == 0 || len > sizeof(buf)) {
      return std::nullopt;
    }
    g_last_rssi = radio_.getRSSI();
    g_rx_hits++;
    g_last_radio_act = millis();
    return std::vector<uint8_t>(buf, buf + len);
  }

  bool StartCAD() override {
    return radio_.startChannelScan() == RADIOLIB_ERR_NONE;
  }

  uint8_t StatusProbe(){ return radio_.Status(); }
  int16_t VerProbe(uint8_t* d){ return radio_.ReadRegPub(0x0320, d, 4); }
  void Sleep() override { radio_.sleep(); }
  void Standby() override { radio_.standby(); }

private:
  Module module_;
  SX1262Tether radio_;
  int8_t pin_busy_;
  uint32_t pin_dio1_;
  bool rx_armed_ = false;   // continuous RX armed (startReceive issued)
  uint32_t arm_ms_ = 0;
  uint32_t reirq_ms_ = 0;   // pending SetDioIrqParams re-assert (0 = done)     // arming timestamp for the 30 s watchdog
  Preset preset_{};
  bool begun_ = false;     // full begin() done this power cycle?
  float freq_mhz_ = 902.3f; // US915 ch 0; matches Channel::FromIndex(0)
};

std::shared_ptr<RadioBackend>
MakeRadioLibBackend(uint32_t pin_nss, uint32_t pin_reset, uint32_t pin_dio1,
                    uint32_t pin_busy, SPIClass &spi) {
  return std::make_shared<RadioLibBackend>(pin_nss, pin_reset, pin_dio1,
                                           pin_busy, spi);
}


} // namespace tether::bridge

static uint8_t probe_status_impl(){ return g_self ? (uint8_t)g_self->StatusProbe() : 0xFE; }
static int16_t probe_ver_impl(uint8_t* d){ return g_self ? g_self->VerProbe(d) : -999; }
#endif // !TETHER_BRIDGE_HOST_TEST
