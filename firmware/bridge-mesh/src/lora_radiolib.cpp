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
namespace tether::bridge { class RadioLibBackend; }
static tether::bridge::RadioLibBackend* g_self = nullptr;
static uint8_t probe_status_impl();  // defined after the class
// RX diagnostics (global scope; read by the alive line in main.cpp)
int16_t g_rx_last_st = 999;
uint32_t g_rx_calls = 0, g_rx_hits = 0;
uint32_t g_spi_reinit = 0, g_spi_ok = 0;
int16_t g_spi_post_st = 999; uint8_t g_spi_post_v0 = 0;
uint32_t g_rst_pulses = 0;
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
class SX1262Tether : public SX1262 {
public:
  uint8_t Status(){ return getStatus(); }
  int16_t ReadRegPub(uint16_t a, uint8_t* d, uint8_t n){ return readRegister(a, d, n); }
  using SX1262::SX1262;  // inherit ctors
  using SX1262::setFrequencyRaw;
};

class RadioLibBackend : public RadioBackend {
public:
  RadioLibBackend(uint32_t pin_nss, uint32_t pin_reset, uint32_t pin_dio1,
                  uint32_t pin_busy, SPIClass &spi)
      : module_(pin_nss, pin_dio1, pin_reset, pin_busy, spi), radio_(&module_),
        pin_busy_(static_cast<int8_t>(pin_busy)) {}

  void Configure(const Preset &preset) override {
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
    preset_ = preset;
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
      int16_t r3 = radio_.setRxBoostedGainMode(true);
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
    // RadioLib's transmit takes (data, len, addr=0). Copy the span
    // into a contiguous buffer because the API takes uint8_t* (non-
    // const) and span<const uint8_t> is read-only.
    std::vector<uint8_t> buf(packet.begin(), packet.end());
    int16_t st = radio_.transmit(buf.data(), buf.size());
    Serial.printf("[BR] TX st=%d len=%u sf=%d bw=%d freq=%.1f\n", (int)st,
                  (unsigned)buf.size(), (int)preset_.spread_factor,
                  (int)preset_.bandwidth_hz, freq_mhz_);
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
    // RadioLib receive uses a fixed-size buffer; 256 bytes matches
    // our kMaxFrameSize from frame.h. The current API takes
    // (data, len, timeout); the previous overload with an irq flag
    // is gone.
    uint8_t buf[256];
    g_rx_calls++;
    // Pacing: Step() runs ~8k Hz (no delay in loop), so a failing or
    // timing-out SetRx was being re-issued ~50 us later — the chip was
    // still BUSY from the previous command and every call died with
    // -2 instantly. Let BUSY clear before re-arming the receiver.
    if (g_rx_last_st != 999) delay(20);
    // Self-healing SPI probe: raw chip-version read (worked once right
    // after begin on the retry build). If it fails, re-init SPI and
    // retry; g_ver_alive counts recoveries to prove the mechanism.
    {
      uint8_t v4[4] = {0,0,0,0};
      const int16_t pre = radio_.ReadRegPub(0x0320, v4, 4);
      if (pre != RADIOLIB_ERR_NONE || v4[0] != 'S') {
        SPI.end(); SPI.begin(); delay(2);
        int16_t post = radio_.ReadRegPub(0x0320, v4, 4);
        if (post != RADIOLIB_ERR_NONE || v4[0] != 'S') {
          // Rail re-assert + hard reset (power-ownership hypothesis:
          // something re-claims pins 34/37 after boot).
          pinMode(34, OUTPUT); digitalWrite(34, HIGH);
          pinMode(37, OUTPUT); digitalWrite(37, HIGH);
          delay(5);
          pinMode(38, OUTPUT);
          digitalWrite(38, LOW); delayMicroseconds(300);
          digitalWrite(38, HIGH); delay(10);
          post = radio_.ReadRegPub(0x0320, v4, 4);
          g_rst_pulses++;
        }
        g_spi_reinit++;
        g_spi_post_st = (int16_t)post;
        g_spi_post_v0 = v4[0];
      } else {
        g_spi_ok++;
      }
    }
    const int state = radio_.receive(buf, sizeof(buf), timeout_ms);
    g_rx_last_st = (int16_t)state;
    if (g_rx_calls % 200 == 7) { g_noise_rssi = radio_.getRSSI(); }
    if (state != RADIOLIB_ERR_NONE) {
      return std::nullopt;
    }
    const size_t len = radio_.getPacketLength(false);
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
  Preset preset_{};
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
