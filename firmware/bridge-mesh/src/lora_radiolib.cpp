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
static void RadioPowerCycle() {
  pinMode(37, OUTPUT);
  digitalWrite(37, LOW);
  delay(50);
  digitalWrite(37, HIGH);
  delay(100);  // rail settle + chip POR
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
class SX1262Tether : public SX1261 {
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
  using SX1261::SX1261;  // inherit ctors
  using SX1261::setFrequencyRaw;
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
      Serial.printf("[BR] reconfig sf=%d bw=%d cr=%d sync=%02x st=%d/%d/%d/%d/%d/%d/%d\n",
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
      Serial.printf("[BR] SPI probe: ver=%02x status=%02x\n",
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
      Serial.printf("[BR] GPIO busy=%d dio1=%d nss=%d\n",
                    digitalRead(46), digitalRead(47), digitalRead(42));
      pinMode(38, OUTPUT);
      digitalWrite(38, LOW); delayMicroseconds(200); digitalWrite(38, HIGH);
      delay(10);
      Serial.printf("[BR] post-reset busy=%d dio1=%d status=%02x\n",
                    digitalRead(46), digitalRead(47),
                    (unsigned)radio_.Status());
    }
    Serial.printf("[BR] begin st=%d f=%.2f sf=%d cr=%d bw=%.0f sync=%02x\n",
                  (int)bst, (double)freq_mhz_, (int)preset_.spread_factor,
                  (int)preset_.coding_rate, (double)((float)preset_.bandwidth_hz/1000.0f),
                  (unsigned)preset_.sync_word);
    // Retry theory test: SPIM peripheral may need a fresh begin()
    // (RadioLib 7.x hal init vs our construction order). Re-init SPI
    // and re-run begin up to 3 times.
    if (bst != RADIOLIB_ERR_NONE) {
      for (int retry = 1; retry <= 3 && bst != RADIOLIB_ERR_NONE; retry++) {
        delay(50);
        SPI.begin();
        delay(20);
        bst = radio_.begin(freq_mhz_,
                           (float)preset_.bandwidth_hz / 1000.0f,
                           (uint8_t)preset_.spread_factor,
                           (uint8_t)preset_.coding_rate,
                           preset_.sync_word,
                           preset_.tx_power_dbm,
                           (uint16_t)16,
                           /*tcxoVoltage=*/1.8f,
                           /*useRegulatorLDO=*/false);
        Serial.printf("[BR] retry %d st=%d\n", retry, (int)bst);
      }
      g_begin_st = bst;
    }
    // Post-begin sequence copied verbatim from Meshtastic's
    // SX126xInterface::init() for the RAK4631 (variant defines
    // SX126X_DIO2_AS_RF_SWITCH): without setDio2AsRfSwitch(true) the
    // chip transmits internally but the antenna switch stays closed —
    // packets never reach the air (observed: kTxDone with M5 silent).
    {
      // EXACT Meshtastic order/args (SX126xInterface.cpp:119-173):
      // setCurrentLimit BEFORE setDio2AsRfSwitch; RX gain boosted=true;
      // no setCRC call (RadioLib defaults CRC ON in begin).
      int16_t r2 = radio_.setCurrentLimit(0.14f);
      int16_t r1 = radio_.setDio2AsRfSwitch(true);
      // NOT verbatim-Meshtastic after all: Meshtastic GATES this behind
      // board.use_rf_boost, which rak4631 does not set. Worse, our
      // silicon is SX1261 (wire truth: 0x0320 = "SX1261 V2D 2D02"),
      // where this SX1262-only register write kills the RX LNA — TX
      // completes fine, RX is permanently deaf, every status byte
      // otherwise healthy. Caused 24h of mutual silence on both boards.
      int16_t r3 = RADIOLIB_ERR_NONE; // radio_.setRxBoostedGainMode(true)
      int16_t r4 = module_.SPIsetRegValue(0x8B5, 0x01, 0, 0);
      int16_t r5 = RADIOLIB_ERR_NONE; // setCRC: RadioLib defaults CRC ON
      Serial.printf("[BR] rfsw=%d ocp=%d rxg=%d reg8b5=%d crc=%d\n",
                    (int)r1,(int)r2,(int)r3,(int)r4,(int)r5);
    }
    // NB: no post-begin setTCXO()! The 1.8 V DIO3-TCXO setup is done
    // INSIDE begin() (tcxoVoltage arg). A second setTCXO() re-issues
    // SetDio3AsTcxo after the chip is live and wedges it: BUSY sticks
    // high, every later command fails instantly (-2) at ~8k calls/s.
    int16_t tst = RADIOLIB_ERR_NONE; g_tcxo_st = tst;
    Serial.printf("[BR] tcxo st=%d\n", (int)tst);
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
      Serial.printf("[BR] TX pre-clear dio1\\n");
    }
    int16_t st = radio_.transmit(buf.data(), buf.size());
    const uint32_t el = (uint32_t)(millis() - t0);
    Serial.printf("[BR] TX st=%d len=%u sf=%d bw=%d freq=%.1f el=%u\n", (int)st,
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
      Serial.println("[BR] PHANTOM TX: power-cycle+rst+reinit");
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
    uint8_t buf[256];
    int state = radio_.receive(buf, sizeof(buf), timeout_ms);
    g_rx_last_st = (int16_t)state;
    if (state != RADIOLIB_ERR_NONE) return std::nullopt;
    const size_t len = radio_.getPacketLength(false);
    if (len == 0 || len > sizeof(buf)) return std::nullopt;
    g_rx_hits++;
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
    // SCHEDULED SELF-HEAL: the SX1261 on this board deterministically
    // enters an RF-frozen state 2-6 min after every bring-up (no
    // preamble lock, RSSI pinned at -124 floor, stale FIFO re-reads,
    // phantom TxDone) while SPI register reads stay healthy — so no
    // SPI-level probe can detect it and Meshtastic's own driver never
    // hits it (its poll structure differs). We simply outrun it: a
    // periodic POR + full bring-up replay every 2 minutes. Cost: one
    // ~50 ms blind window per 120 s, far cheaper than 100 % deafness.
    {
      static uint32_t s_heal = millis();
      if ((uint32_t)(millis() - s_heal) > 120000) {
        s_heal = millis();
        Serial.println("[BR] SELFHEAL: periodic rst+reinit");
        pinMode(38, OUTPUT);
        digitalWrite(38, LOW); delayMicroseconds(300);
        digitalWrite(38, HIGH); delay(10);
        SPI.end(); delay(2); SPI.begin();  // SPIM re-init: must pair
                      // end()+begin() (begin() alone on a started SPIM
                      // deadlocks nrfx — observed 2026-11-30 hang)
        begun_ = false;
        rx_armed_ = false;
        Configure(preset_);
        g_rst_pulses++;
        return std::nullopt;
      }
    }
    if (g_verbose && g_rx_calls % 5000 == 7) {
      Serial.printf("[BR] RXC calls=%u armed=%d arm_ms=%u now=%u dio1=%d wd=%u\n",
                    g_rx_calls, (int)rx_armed_, (unsigned)arm_ms_, (unsigned)millis(),
                    (int)digitalRead(pin_dio1_), g_unarm_watchdog);
    }
    if (g_verbose && !rx_armed_ && (g_rx_calls % 2000 == 3)) {
      Serial.printf("[BR] RXUNARMED calls=%u unarm_wd=%u post=%d v=%02x\n",
                    g_rx_calls, g_unarm_watchdog, (int)g_spi_post_st, (unsigned)g_spi_post_v0);
    }
    if (!rx_armed_) {
      // Self-healing SPI probe — runs ONLY between RX windows (never
      // mid-preamble: raw register reads while the correlator is live
      // invite glitches).
      {
        uint8_t v4[4] = {0,0,0,0};
        const int16_t pre = radio_.ReadRegPub(0x0320, v4, 4);
        if (pre != RADIOLIB_ERR_NONE || v4[0] != 'S') {
          SPI.end(); SPI.begin(); delay(2);
          int16_t post = radio_.ReadRegPub(0x0320, v4, 4);
          if (post != RADIOLIB_ERR_NONE || v4[0] != 'S') {
            // Hard reset only. NOTE: pins 34/37 were previously force-driven
            // HIGH here as a "rail re-assert"; 37 is the FEM RXEN, and
            // static-driving it fights RadioLib's per-direction
            // setRfSwitchState() — removed. The reset pulse alone is safe.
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
            Serial.printf("[BR] chip-dead recovery: rst+full reinit post=%d v=%02x\n",
                          (int)post, (unsigned)v4[0]);
          }
          g_spi_reinit++;
          g_spi_post_st = (int16_t)post;
          g_spi_post_v0 = v4[0];
        } else {
          g_spi_ok++;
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
          Serial.println("[BR] busy-stuck: reset+reinit");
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
      int16_t s = radio_.startReceive(); // RX_TIMEOUT_INF, DIO1 on complete
      g_rx_last_st = (int16_t)s;
      if (s != RADIOLIB_ERR_NONE) {
        delay(5);
        return std::nullopt;
      }
      rx_armed_ = true;
      arm_ms_ = millis();
      return std::nullopt;
    }
    if (digitalRead(pin_dio1_) == LOW) {
      if ((uint32_t)(millis() - arm_ms_) > 30000) {
        rx_armed_ = false; // watchdog: DIO1 never fired
        g_unarm_watchdog++;
      }
      if (g_rx_calls % 200 == 7) { g_noise_rssi = radio_.getRSSI(); }
      return std::nullopt;
    }
    uint8_t buf[256];
    const size_t len = radio_.getPacketLength(false); // MUST precede readData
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
  uint32_t arm_ms_ = 0;     // arming timestamp for the 30 s watchdog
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
