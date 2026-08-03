// main.cpp — Tether RAK4631 bridge entry point.
//
// The bridge is a pass-through between the Go base station (USB-
// Serial, 921 600 baud, frame protocol from frame.h) and the LoRa
// radio (SX1262 via RadioLib). setup() brings up the serial port,
// initializes the SX1262 with the default preset (SF11/BW125/CR4/8,
// 20 dBm, sync 0xF3 — research.md §6.1), configures + starts the
// nRF52840 hardware watchdog, and constructs the SerialLink. loop()
// drives SerialLink::Step() in a tight loop and feeds the watchdog
// every second.
//
// This file is compiled only in the [env:rak4631] environment; the
// [env:native] host test build excludes it via build_src_filter so the
// host harness can compile without <Arduino.h>.
//
// The RAK4631 wiring (SX1262 on the WisBlock): NSS=P0.42, DIO1=P0.47,
// RESET=P0.38, BUSY=P0.46 — see the pin block below (cross-checked
// against Meshtastic's RAK4631 variant.h).

#include <Arduino.h>
#include <RadioLib.h>
#include <SPI.h>

#include <cstdint>
#include <memory>
#include <span>

#include "frame.h"
#include "lora.h"
#include "lora_radiolib.h"
#include "serial_link.h"

namespace {

// Hardware watchdog feeding period. The nRF52840 WDT is configured
// for 4 s; we feed every 1 s so a single missed iteration still has
// slack before the reset fires.
constexpr uint32_t kWatchdogFeedPeriodMs = 1000;

// RAK4631 SX1262 pin map. Cross-checked against Meshtastic's RAK4631
// variant.h (variants/nrf52840/rak4631/variant.h), which ships these
// exact values in production: the SX1262 lives on the high-numbered
// nRF52840 pins P0.38/P0.42/P0.46/P0.47 (not exposed on the WisBlock
// connector - the radio is on-module). Note: the RADIOLIB_NRST /
// RADIOLIB_DIO1 / RADIOLIB_BUSY "constants" this file previously
// referenced never existed in any RadioLib release, so the rak4631
// env never compiled.
constexpr uint32_t kPinSx1262Nss = 42;   // P0.42, SX1262 NSS
constexpr uint32_t kPinSx1262Dio1 = 47;  // P0.47, SX1262 DIO1
constexpr uint32_t kPinSx1262Reset = 38; // P0.38, SX1262 RESET
constexpr uint32_t kPinSx1262Busy = 46;  // P0.46, SX1262 BUSY

// File-scope pointer to the SerialLink, set in setup() and read in
// loop(). This avoids a global constructor-order problem (the link
// depends on Serial + SPI, which are initialized by the Arduino
// runtime before setup()).
std::shared_ptr<tether::bridge::SerialLink> g_link;

// ArduinoHardwareSerial wraps Arduino's Serial (the USB CDC port)
// as a SerialPort for the SerialLink. The RAK4631's native USB port
// appears as /dev/ttyACM0 on the host.
//
// The parameter is Stream&, not HardwareSerial&: on the Adafruit
// nRF52 core, `Serial` is a `Adafruit_USBD_CDC`, which derives from
// Stream (not from HardwareSerial), so a HardwareSerial& reference
// does not bind. available/readBytes/write are all Stream/Print.
class ArduinoHardwareSerial : public tether::bridge::SerialPort {
public:
  explicit ArduinoHardwareSerial(Stream &serial) : serial_(serial) {}

  size_t Available() const override { return serial_.available(); }

  size_t Read(uint8_t *out, size_t len) override {
    return serial_.readBytes(out, len);
  }

  void Write(std::span<const uint8_t> bytes) override {
    serial_.write(bytes.data(), bytes.size());
  }

private:
  Stream &serial_;
};

} // namespace

void setup() {
  // USB-Serial at 921 600 baud (research.md §13.5 / frame.h).
  Serial.begin(921600);
  delay(100);
  Serial.println("tether: bridge boot");

  // Configure and START the nRF52840 hardware watchdog. Previously
  // loop() wrote the reload magic to NRF_WDT->RR[0] every second, but
  // the WDT was never configured or started — a hung loop() reset
  // nothing. With the counter configured here (4 s at 32.768 kHz
  // LFCLK, RR[0] enabled, run-in-sleep + run-in-halt), the reload
  // writes in loop() actually feed it.
  NRF_WDT->CONFIG = (WDT_CONFIG_SLEEP_Run << WDT_CONFIG_SLEEP_Pos) |
                    (WDT_CONFIG_HALT_Run << WDT_CONFIG_HALT_Pos);
  NRF_WDT->CRV = 4 * 32768;         // 4 s timeout
  NRF_WDT->RREN = WDT_RREN_RR0_Msk; // reload register 0 enabled
  NRF_WDT->TASKS_START = 1;

  // Construct the LoRa radio: RadioLib backend on the RAK4631's
  // hardware SPI bus, wrapped in LoRaRadio.
  auto backend = tether::bridge::MakeRadioLibBackend(
      kPinSx1262Nss, kPinSx1262Reset, kPinSx1262Dio1, kPinSx1262Busy, SPI);
  auto radio = std::make_shared<tether::bridge::LoRaRadio>(backend);

  // Initialize with the default preset (research.md §6.1).
  radio->Init(tether::bridge::Preset::Default());
  radio->SetChannel(0); // US915 ch 0 = 902.3 MHz

  // Construct the serial link: ArduinoHardwareSerial + LoRaRadio.
  auto serial_port = std::make_shared<ArduinoHardwareSerial>(Serial);
  g_link = std::make_shared<tether::bridge::SerialLink>(serial_port, radio);

  Serial.println("tether: bridge ready");
}

void loop() {
  static uint32_t last_feed_ms = 0;

  // Drive the serial link: drain serial → configure/TX, attempt
  // LoRa RX, flush pending CAD/TX-done frames. This is the bridge's
  // entire job — it's a pass-through.
  if (g_link) {
    g_link->Step();
  }

  // Feed the nRF52840 hardware watchdog (configured + started in
  // setup(): 4 s timeout, RR[0] enabled). Writing 0x6E524635 to
  // NRF_WDT->RR[0] reloads the counter.
  const uint32_t now = millis();
  if (now - last_feed_ms >= kWatchdogFeedPeriodMs) {
    last_feed_ms = now;
    volatile uint32_t *wdt_rr =
        reinterpret_cast<volatile uint32_t *>(0x40010600u);
    // cppcheck-suppress redundantAssignment
    *wdt_rr = 0x6E524635u;
  }
}
