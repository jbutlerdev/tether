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
#include "driver/gpio.h"
#include "esp_timer.h"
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

// Expose the protected clearIrqStatus(): Send() must drop any
// latched IRQ before transmit(). RadioLib's transmit() poll loop
// `while(!digitalRead(IRQ))` exits INSTANTLY when DIO1 is stuck HIGH
// from a delivered RX packet (continuous RX leaves it latched until
// readData), "completing" with ERR_NONE without keying the PA — the
// fake-TxDone that silently killed MVS TX after ~10 min of uptime
// (every frame "sent", none ever on air). Same bug + fix as the
// bridge's ClearIrqPub.
class SX1261Tether : public SX1261 {
 public:
  using SX1261::SX1261;
  int16_t ClearIrqPub() { return clearIrqStatus(); }
  uint8_t StatusPub() { return getStatus(); }
  uint16_t IrqFlagsPub() { return getIrqFlags(); }
};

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
        module_(new SX1261Tether(new Module(hal_.get(),
                                      /*cs=*/kPinSx1262Cs,
                                      /*irq=*/kPinSx1262Irq,
                                      /*rst=*/kPinSx1262Reset,
                                      /*busy=*/kPinSx1262Busy))) {}

  void Configure(const Preset &preset) override {
    last_preset_ = preset;  // for busy-stuck reset+reinit recovery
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
      rx_armed_ = false; // setters push the chip to STBY; re-arm RX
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
    // Any mode change (TX) ends the continuous RX window; the next
    // Receive() re-arms.
    rx_armed_ = false;
    // Clear any latched IRQ first: a stuck-high DIO1 (left by a
    // delivered RX packet) makes transmit()'s poll loop exit
    // immediately — fake success, nothing on air (observed: MVS TX
    // went permanently deaf after ~10 min uptime while every
    // transmit() returned ERR_NONE).
    if (gpio_get_level(static_cast<gpio_num_t>(kPinSx1262Irq)) == 1) {
      module_->clearIrq(RADIOLIB_SX126X_IRQ_ALL);
    }
    // RadioLib v7 transmit is (const uint8_t*, size_t, addr=0) — the
    // payload can be passed straight from the span.
    int16_t err =
        module_->transmit(packet.data(), static_cast<size_t>(packet.size()));
    if (err != RADIOLIB_ERR_NONE) {
      ESP_LOGW("tether.lora", "transmit() returned %d", err);
    }
  }

  // CONTINUOUS RX (the preamble-lock fix).
  //
  // The old per-call receive(buf,len,timeout_ms) restarted SetRx every
  // pump iteration (~24 ms at SF11/250). At SF11/250 a 16-symbol
  // preamble is ~131 ms; every restart reset the preamble correlator
  // mid-preamble, so BOTH radios were structurally incapable of ever
  // locking a packet — hits=0 forever with every status byte healthy.
  // Meshtastic does it the other way around: arm RX once (timeout
  // infinity), and re-arm ONLY at packet boundaries. DIO1 (held high by
  // the chip while a masked IRQ is pending) is the non-blocking gate;
  // readData() clears the IRQ. A 30 s watchdog re-arm covers a lost
  // edge (e.g. DIO1 missed while the chip was put in standby elsewhere).
  std::optional<std::vector<uint8_t>> Receive(uint32_t /*timeout_ms*/) override {
    static uint32_t s_rx_probe = 0;
    if ((s_rx_probe++ % 2000) == 0) {
      ESP_LOGI("tether.lora", "RXPROBE armed=%d dio1=%d st=0x%02x irq=0x%04x rssi=%.1f",
               (int)rx_armed_,
               (int)gpio_get_level(static_cast<gpio_num_t>(kPinSx1262Irq)),
               (unsigned)module_->StatusPub(),
               (unsigned)module_->IrqFlagsPub(),
               (double)module_->getRSSI());
    }
    // SCHEDULED SELF-HEAL (see bridge lora_radiolib.cpp): the SX1261
    // deterministically enters an RF-frozen state 2-6 min after
    // bring-up — no preamble lock, RSSI pinned at floor, DIO1 dead —
    // while SPI register reads stay healthy, so no in-band probe can
    // detect it. Replay a full POR + bring-up every 120 s; the one
    // ~50 ms blind window per cycle is far cheaper than permanent
    // deafness.
    {
      static uint32_t s_last_heal = 0;
      uint32_t now = (uint32_t)(esp_timer_get_time() / 1000);
      if (now - s_last_heal > 120000) {
        s_last_heal = now;
        ESP_LOGI("tether.lora", "SELFHEAL: periodic rst+reinit");
        gpio_set_level(static_cast<gpio_num_t>(kPinSx1262Reset), 0);
        esp_rom_delay_us(300);
        gpio_set_level(static_cast<gpio_num_t>(kPinSx1262Reset), 1);
        vTaskDelay(pdMS_TO_TICKS(10));
        begun_ = false;
        rx_armed_ = false;
        Configure(last_preset_);
        return std::nullopt;
      }
    }
    if (!rx_armed_) {
      // BUSY GATE (see bridge lora_radiolib.cpp for the full story):
      // startReceive while SX1261 asserts BUSY hard-locks the chip
      // (hits=0 + RSSI floor + permanent deafness within minutes of
      // boot, on both boards). Wait for BUSY to clear; a stuck-BUSY
      // chip is dead -> RST pulse + full re-init.
      uint32_t t0 = (uint32_t)(esp_timer_get_time() / 1000);
      while (gpio_get_level(static_cast<gpio_num_t>(kPinSx1262Busy)) == 1) {
        if ((uint32_t)(esp_timer_get_time() / 1000) - t0 > 1000) break;
        vTaskDelay(pdMS_TO_TICKS(1));
      }
      if (gpio_get_level(static_cast<gpio_num_t>(kPinSx1262Busy)) == 1) {
        ESP_LOGW("tether.lora", "busy-stuck: reset+reinit");
        gpio_set_level(static_cast<gpio_num_t>(kPinSx1262Reset), 0);
        esp_rom_delay_us(300);
        gpio_set_level(static_cast<gpio_num_t>(kPinSx1262Reset), 1);
        vTaskDelay(pdMS_TO_TICKS(10));
        begun_ = false;
        rx_armed_ = false;
        Configure(last_preset_);
        return std::nullopt;
      }
      int16_t s = module_->startReceive(); // RX_TIMEOUT_INF, DIO1 on rx-complete
      if (s != RADIOLIB_ERR_NONE) {
        static int16_t s_last = 0;
        if (s != s_last) { s_last = s; ESP_LOGW("tether.lora", "startReceive %d", (int)s); }
        return std::nullopt;
      }
      rx_armed_ = true;
      arm_ms_ = (uint32_t)(esp_timer_get_time() / 1000);
      return std::nullopt;
    }
    if (gpio_get_level(static_cast<gpio_num_t>(kPinSx1262Irq)) == 0) {
      if ((uint32_t)(esp_timer_get_time() / 1000) - arm_ms_ > 30000) {
        rx_armed_ = false; // watchdog: DIO1 never fired
      }
      return std::nullopt;
    }
    uint8_t buf[256];
    size_t want = module_->getPacketLength(false); // must precede readData
    if (want == 0 || want > sizeof(buf)) want = sizeof(buf);
    int16_t state = module_->readData(buf, want);
    rx_armed_ = false; // re-arm on the next call (packet boundary)
    if (state == RADIOLIB_ERR_SPI_CMD_FAILED || state < -200) {
      // Error paths that did not clear the IRQ leave DIO1 stuck high;
      // force STBY so the next startReceive() re-arms from a clean
      // state (otherwise every pump iteration does SPI + BUSY-poll
      // against a wedged chip and starves IDLE -> task_wdt storm).
      module_->standby();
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
               (unsigned)s_hits, (unsigned)want,
               (double)module_->getRSSI(), buf[0], buf[1], buf[2], buf[3]);
    }
    // getPacketLength is only valid BEFORE readData (readData clears the
    // length register) — `want` is the authoritative payload length.
    return std::vector<uint8_t>(buf, buf + want);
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
  bool rx_armed_ = false;   // continuous RX armed (startReceive issued)
  uint32_t arm_ms_ = 0;     // arming timestamp for the 30 s watchdog
  // Owned via a pointer so the destructor runs before the underlying
  // module is destroyed (the SX1262 object must outlive the SPI bus).
  std::unique_ptr<EspHal> hal_;
  std::unique_ptr<SX1261Tether> module_;
  bool begun_ = false;  // full begin() done this power cycle?
  Preset last_preset_;  // most recent Configure() args (reinit replay)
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
