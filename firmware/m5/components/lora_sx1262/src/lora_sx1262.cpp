// lora_sx1262.cpp — production RadioLib-backed implementation of
// tether::m5::LoraRadio (plan.md §4.2).
//
// On real hardware this file wraps the RadioLib SX1262 module. The
// M5 hardware design uses:
//   * SPI bus shared with SD and EPD (Bus() singleton).
//   * SX1262 BUSY pin (input) — must be polled before every SPI
//     transaction (research.md §7.4).
//   * SX1262 IRQ pin (input edge) — flag-setter only; radio task does
//     heavy SPI work after taking the mutex.
//   * SX1262 CS pin (output high), RST pin (output high).
//
// The PinMap comes from hardware.md and the ThinkNode M5 schematic.
// The radio task (firmware/m5/components/radio_task/) is the only
// caller of this class.
//
// This file is written against the REAL jgromes/RadioLib v7 API
// (registry component `jgromes/radiolib`, resolved via
// main/idf_component.yml). The previous version of this file targeted a
// stub header whose begin() signature (bw, sf, cr, …) drifted from the
// real library's begin(freq, bw, sf, cr, syncWord, power, …) — swapping
// in the real component would not have compiled. All calls below were
// verified against RadioLib 7.7.1 headers.
//
// RadioLib's ESP-IDF HAL (EspHal) initializes the SPI bus lazily and
// tolerates an already-initialized shared bus (ESP_ERR_INVALID_STATE),
// which is exactly the arrangement this board uses: the sd eink and SD
// card share SPI2 via the spi_bus component, so we hand EspHal the same
// pins/host and add the SX1262 as one more device on that bus.

#include "lora_sx1262.h"

#include <RadioLib.h>

#include "esp_log.h"
#include "spi_bus.h"

#include "board.h"

namespace tether::m5 {

namespace {

// Pin map for the ThinkNode M5 (hardware.md + meshtastic variant.h).
// RST, BUSY, IRQ/DIO1, and CS are hard-coded per the M5 schematic —
// the SX1262 module is wired to a fixed set of pads. The SPI bus
// (SCK/MOSI/MISO) is shared with the EPD and SD card.
constexpr int8_t kPinSx1262Cs = static_cast<int8_t>(board::kPinLoraCs); // 17
constexpr int8_t kPinSx1262Reset =
    static_cast<int8_t>(board::kPinLoraReset);                              // 6
constexpr int8_t kPinSx1262Busy = static_cast<int8_t>(board::kPinLoraBusy); // 5
constexpr int8_t kPinSx1262Irq =
    static_cast<int8_t>(board::kPinLoraDio1); // 4 (DIO1)
constexpr int8_t kPinSx1262Sck =
    static_cast<int8_t>(board::kPinLoraSck); // 16 (shared SPI2)
constexpr int8_t kPinSx1262Miso =
    static_cast<int8_t>(board::kPinLoraMiso); // 7 (shared SPI2)
constexpr int8_t kPinSx1262Mosi =
    static_cast<int8_t>(board::kPinLoraMosi); // 15 (shared SPI2)

// Fallback / default frequency (US915 channel 0 = 902.3 MHz) used for
// the first begin() until SetChannel lands.
constexpr float kDefaultFreqMhz = 902.3f;

class RadioLibBackend : public RadioBackend {
public:
  // The module is constructed on first use; the SPI bus mutex is taken
  // around every operation to honor the load-bearing pattern from
  // research.md §7.4. RadioLib's EspHal handles radio SPI transactions
  // on the shared SPI2 host (it tolerates the bus already being
  // initialized by the spi_bus component).
  RadioLibBackend()
      : hal_(new EspHal(kPinSx1262Sck, kPinSx1262Miso, kPinSx1262Mosi,
                        /*host=*/SPI2_HOST, /*clockHz=*/8'000'000)),
        // SX1261 class: these LilyGo/RAK boards ship SX1261-marked
// silicon (bridge's version reg reads "SX1261 V2D 2D02"); the
// SX1262 class brings the chip up deaf (skipped 1261 power table /
// calibrations). If the chip is a true 1262, begin() returns -2 and
// the boot log says so loudly — revert both lines.
        module_(new SX1261(new Module(hal_.get(),
                                      /*cs=*/kPinSx1262Cs,
                                      /*irq=*/kPinSx1262Irq,
                                      /*rst=*/kPinSx1262Reset,
                                      /*busy=*/kPinSx1262Busy))) {}

  void Configure(const Preset &preset) override {
    if (begun_) {
      // begin() is once-per-power-cycle. A second begin() hard-resets
      // the chip mid-RX and permanently desyncs its command engine
      // (bridge hardware: spiR==rst==3991 failure storm after a host
      // kSetConfig re-Init). The public per-parameter setters are
      // WaitWhileBusy-guarded and runtime-safe; the radio task's next
      // receive() re-arms RX with the new packet params.
      int16_t e1 = module_->setBandwidth(
          static_cast<float>(preset.bandwidth_hz) / 1000.0f);
      int16_t e2 = module_->setSpreadingFactor(
          static_cast<int8_t>(preset.spread_factor));
      int16_t e3 =
          // longInterleave MUST be false: it selects the LR-FHSS interleave
// map (cr 5 -> raw 05), an invalid modulation code in plain LoRa —
// the chip then measures energy (RSSI fine) but never locks a
// preamble (hits=0 forever, all status bytes healthy). Boot begin()
// uses the false path, which is why boot params worked and every
// console/host reconfig went silently deaf.
module_->setCodingRate(static_cast<uint8_t>(preset.coding_rate), false);
      int16_t e4 = module_->setSyncWord(static_cast<uint8_t>(preset.sync_word));
      int16_t e5 = module_->setOutputPower(preset.tx_power_dbm);
      int16_t e6 = module_->setFrequency(freq_mhz_);
      ESP_LOGI("tether.lora",
               "reconfig sf=%d bw=%d cr=%d sync=%02x st=%d/%d/%d/%d/%d/%d",
               (int)preset.spread_factor, (int)preset.bandwidth_hz,
               (int)preset.coding_rate, (int)preset.sync_word, (int)e1, (int)e2,
               (int)e3, (int)e4, (int)e5, (int)e6);
      return;
    }
    int8_t sf = static_cast<int8_t>(preset.spread_factor);
    float bw = static_cast<float>(preset.bandwidth_hz) / 1000.0f; // kHz
    uint8_t cr = static_cast<uint8_t>(preset.coding_rate);
    // Real RadioLib v7 signature:
    //   begin(float freq, float bw, uint8_t sf, uint8_t cr,
    //         uint8_t syncWord, int8_t power, uint16_t preambleLength,
    //         float tcxoVoltage, bool useRegulatorLDO)
    // (The old stub-driven call passed bw first and omitted freq.)
    // SX1261 PA ceiling +14 dBm; 20 → INVALID_OUTPUT_POWER (-13) kills
    // bring-up entirely (observed on the bridge).
    const int8_t power =
        (preset.tx_power_dbm > 14) ? 14 : preset.tx_power_dbm;
    int16_t err = module_->begin(
        /*freq=*/freq_mhz_, bw, sf, cr, preset.sync_word,
        /*power=*/power, /*preambleLength=*/16,
        /*tcxoVoltage=*/1.8f, /*useRegulatorLDO=*/false);
    if (err != RADIOLIB_ERR_NONE) {
      ESP_LOGE("tether.lora", "begin() failed: %d", err);
      return;
    }
    // Meshtastic's authoritative T3-S3 bring-up (variants/esp32s3/
    // tlora_t3s3_v1/variant.h: SX126X_DIO2_AS_RF_SWITCH +
    // SX126X_DIO3_TCXO_VOLTAGE 1.8): the board routes the antenna
    // through DIO2 as the TX/RX switch. Without setDio2AsRfSwitch(true)
    // the SX1262 transmits into its internal RX path — TX_DONE fires
    // but nothing reaches the antenna (every over-the-air test fails
    // with both sides healthy).
    int16_t lim = module_->setCurrentLimit(0.14f);
    int16_t sw = module_->setDio2AsRfSwitch(true);
    // SX1262-only register; our chip self-reports "SX1261 V2D" (T3-S3
    // boards ship 1261/1262 swaps). Writing it on SX1261 kills the RX
    // LNA — deaf RX with healthy telemetry. Meshtastic gates this off
    // for these boards (board.use_rf_boost is unset for rak4631/tlora).
    int16_t rg = RADIOLIB_ERR_NONE; // module_->setRxBoostedGainMode(true)
    ESP_LOGI("tether.lora", "rf-config ocp=%d dio2_sw=%d rxgain=%d", (int)lim,
             (int)sw, (int)rg);
    begun_ = true;  // later Configure() calls take the safe setter path
  }

  void SetFrequency(uint64_t frequency_hz) override {
    float mhz = static_cast<float>(frequency_hz) / 1'000'000.0f;
    freq_mhz_ = mhz;
    int16_t err = module_->setFrequency(mhz);
    if (err != RADIOLIB_ERR_NONE) {
      ESP_LOGE("tether.lora", "setFrequency() failed: %d", err);
    }
  }

  void WaitWhileBusy() override {
    // RadioLib's Module polls the BUSY pin internally on every SPI
    // transaction, so this is a no-op. Kept for interface symmetry
    // with the mock and to allow unit tests to assert the ordering.
  }

  void Send(std::span<const uint8_t> packet) override {
    // RadioLib v7 transmit is (const uint8_t*, size_t, addr=0) — the
    // payload can be passed straight from the span.
    int16_t err =
        module_->transmit(packet.data(), static_cast<size_t>(packet.size()));
    if (err != RADIOLIB_ERR_NONE) {
      ESP_LOGW("tether.lora", "transmit() returned %d", err);
    }
  }

  std::optional<std::vector<uint8_t>> Receive(uint32_t timeout_ms) override {
    uint8_t buf[256];
    // v7 receive is (buf, len, timeout). timeout=0 would block until a
    // packet arrives; the caller's timeout keeps the RX pump non-blocking.
    int16_t state = module_->receive(buf, sizeof(buf), timeout_ms);
    if (state == RADIOLIB_ERR_RX_TIMEOUT) {
      return std::nullopt; // normal: nothing arrived within the window
    }
    if (state != RADIOLIB_ERR_NONE) {
      static int16_t s_last_err = 0; static uint32_t s_err_n = 0;
      if (state != s_last_err) { s_last_err = state; s_err_n = 0; }
      if ((++s_err_n % 20) == 1)
        ESP_LOGW("tether.lora", "receive() err %d (x%u) - packets arriving but corrupt?",
                 (int)state, (unsigned)s_err_n);
      return std::nullopt;
    }
    {
      static uint32_t s_hits = 0;
      ++s_hits;
      ESP_LOGI("tether.lora", "AIR RX #%u len=%u rssi=%.1f bytes=%02x %02x %02x %02x",
               (unsigned)s_hits, (unsigned)module_->getPacketLength(false),
               (double)module_->getRSSI(), buf[0], buf[1], buf[2], buf[3]);
    }
    size_t n = module_->getPacketLength();
    if (n == 0 || n > sizeof(buf)) {
      return std::nullopt;
    }
    return std::vector<uint8_t>(buf, buf + n);
  }

  float Rssi() override { return module_->getRSSI(); }
  float FreqError() override { return module_->getFrequencyError(); }

  bool StartCAD() override {
    // v7 startChannelScan returns RADIOLIB_LORA_DETECTED when LoRa
    // activity is present; RADIOLIB_CHANNEL_FREE when the channel is
    // clear (the old RADIOLIB_PREAMBLE_DETECTED is not used by this
    // API anymore).
    int16_t res = module_->startChannelScan();
    if (res == RADIOLIB_LORA_DETECTED) {
      return false; // busy
    }
    return true; // clear (CAD done, no preamble)
  }

  void Sleep() override { module_->sleep(); }
  void Standby() override { module_->standby(); }

private:
  // Owned via a pointer so the destructor runs before the underlying
  // module is destroyed (the SX1262 object must outlive the SPI bus).
  std::unique_ptr<EspHal> hal_;
  std::unique_ptr<SX1261> module_;
  bool begun_ = false;  // full begin() done this power cycle?
  float freq_mhz_ = kDefaultFreqMhz;
};

} // namespace

std::shared_ptr<RadioBackend> MakeRadioLibBackend() {
  return std::make_shared<RadioLibBackend>();
}

LoraRadio::LoraRadio(std::shared_ptr<RadioBackend> backend)
    : backend_(std::move(backend)) {}

void LoraRadio::Init(const Preset &preset) {
  Bus().Lock(portMAX_DELAY);
  backend_->Configure(preset);
  Bus().Unlock();
}

bool LoraRadio::SetChannel(uint8_t ch) {
  auto channel = Channel::FromIndex(ch);
  if (!channel.has_value())
    return false;
  Bus().Lock(portMAX_DELAY);
  backend_->SetFrequency(channel->frequency_hz);
  Bus().Unlock();
  return true;
}

void LoraRadio::SetFrequencyHz(uint64_t frequency_hz) {
  Bus().Lock(portMAX_DELAY);
  backend_->SetFrequency(frequency_hz);
  Bus().Unlock();
}

float LoraRadio::Rssi() {
  Bus().Lock(portMAX_DELAY);
  float r = backend_->Rssi();
  Bus().Unlock();
  return r;
}

float LoraRadio::FreqError() {
  Bus().Lock(portMAX_DELAY);
  float r = backend_->FreqError();
  Bus().Unlock();
  return r;
}

bool LoraRadio::StartCAD() {
  static uint32_t ctr_0=0; if((++ctr_0 % 200)==1) ESP_LOGI("RADIOOP","CAD call#%u", (unsigned)ctr_0);
  Bus().Lock(portMAX_DELAY);
  backend_->WaitWhileBusy();
  bool clear = backend_->StartCAD();
  Bus().Unlock();
  return clear;
}

void LoraRadio::Transmit(std::span<const uint8_t> packet) {
  static uint32_t ctr_1=0; if((++ctr_1 % 200)==1) ESP_LOGI("RADIOOP","TX call#%u", (unsigned)ctr_1);
  Bus().Lock(portMAX_DELAY);
  backend_->WaitWhileBusy();
  backend_->Send(packet);
  Bus().Unlock();
}

std::optional<std::vector<uint8_t>>
LoraRadio::ReceiveBlocking(uint32_t timeout_ms) {
  static uint32_t ctr_2=0; if((++ctr_2 % 200)==1) ESP_LOGI("RADIOOP","RX call#%u", (unsigned)ctr_2);
  Bus().Lock(portMAX_DELAY);
  backend_->WaitWhileBusy();
  auto out = backend_->Receive(timeout_ms);
  Bus().Unlock();
  return out;
}

void LoraRadio::Sleep() {
  Bus().Lock(portMAX_DELAY);
  backend_->Sleep();
  Bus().Unlock();
}

void LoraRadio::Standby() {
  Bus().Lock(portMAX_DELAY);
  backend_->Standby();
  Bus().Unlock();
}

} // namespace tether::m5
