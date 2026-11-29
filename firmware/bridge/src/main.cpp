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
#include <string>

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

#ifdef TETHER_BEACON
// Beacon bring-up diagnostic: file-scope radio so loop() can tx without
// touching USB or the watchdog at all.
std::shared_ptr<tether::bridge::LoRaRadio> g_beacon_radio;
#endif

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
  explicit ArduinoHardwareSerial(Adafruit_USBD_CDC &serial) : serial_(serial) {
    // Bounded Stream timeouts: the nRF52 core's available() can report
    // bytes that read() then does not yield (see meshtastic
    // src/mesh/StreamAPI.cpp: "this can happen on rf52 adafruit
    // arduino"). A 2 ms ceiling makes any such lie survivable.
    serial_.setTimeout(2);
  }

  size_t Available() const override { return serial_.available(); }

  size_t Read(uint8_t *out, size_t len) override {
    // Deliberately NOT Stream::readBytes(out, len): readBytes blocks
    // until the FULL len bytes arrive, and with the nRF52 core's flaky
    // available() that can mean forever — loop() hangs and the 4 s
    // hardware watchdog resets the board (observed on real hardware
    // 2026-11-25: opening the CDC port on the host started an exact
    // 4.1 s disconnect/re-enumerate cycle). Stream::read() returns -1
    // immediately when the rx queue is empty, which is the read
    // discipline Meshtastic's own console uses.
    size_t got = 0;
    // available() is re-checked before EVERY byte: on this core a
    // read() issued against an empty rx queue can block indefinitely
    // (Meshtastic's console code never calls read() without a
    // preceding available()>0). A single read() past the last real
    // byte would hang loop() straight into the 4 s hardware watchdog.
    while (got < len && serial_.available() > 0) {
      const int c = serial_.read();
      if (c < 0) {
        break;
      }
      out[got++] = static_cast<uint8_t>(c);
    }
    return got;
  }

  void Write(std::span<const uint8_t> bytes) override {
    // The core's CDC write blocks (yield-loop on !dtr) until the host
    // opens the port — calling it with no host attached wedges
    // loop() forever (and with WDT0 armed, resets the board). Drop
    // frames while disconnected; the host polls state on connect.
    if (!serial_) {
      return;
    }
    serial_.write(bytes.data(), bytes.size());
  }

private:
  Adafruit_USBD_CDC &serial_;  // concrete type: operator bool = host attached
};

volatile uint32_t *g_wdt = nullptr; // set in setup()
bool g_banner_pending = false;
#ifdef TETHER_WDTDBG
bool g_wdt_dbg_wdt_started = false;
#endif

} // namespace


// ── Software watchdog (TIMER1) ─────────────────────────────────────────
// The nRF52840 hardware WDT is unusable from app code while the S140
// softdevice is resident: raw NRF_WDT register feeds are proxied/
// ignored, so any started WDT fires at CRV regardless of feeding
// (proven on hardware 2026-11-25: the identical build was flawless
// with the watchdog compiled out and reset on a strict 4.1 s cadence
// with it armed). This core ships no sd_wdt_* API. TIMER1 is free
// (the SD owns TIMER0/RTC0; nothing in this firmware uses TIMER1), so
// the watchdog is: a TIMER1 one-shot to 4 s whose ISR resets the chip
// unless loop() re-armed g_wdt_alive since the previous expiry. The
// ISR runs regardless of what loop() is wedged in — same protection
// semantics as the hardware WDT.
#ifndef TETHER_NO_WDT
volatile uint32_t g_wdt_alive = 0;

static void swdt_start(uint32_t timeout_ms) {
  NRF_TIMER1->TASKS_STOP = 1;
  NRF_TIMER1->TASKS_CLEAR = 1;
  NRF_TIMER1->MODE = TIMER_MODE_MODE_Timer;
  NRF_TIMER1->BITMODE = TIMER_BITMODE_BITMODE_32Bit;
  NRF_TIMER1->PRESCALER = 4;  // 16 MHz / 2^4 = 1 MHz tick
  NRF_TIMER1->CC[0] = timeout_ms;
  NRF_TIMER1->SHORTS = TIMER_SHORTS_COMPARE0_STOP_Msk;
  NRF_TIMER1->INTENSET = TIMER_INTENSET_COMPARE0_Msk;
  g_wdt_alive = 1;
  NVIC_ClearPendingIRQ(TIMER1_IRQn);
  NVIC_SetPriority(TIMER1_IRQn, 6);
  NVIC_EnableIRQ(TIMER1_IRQn);
  NRF_TIMER1->TASKS_START = 1;
}

extern "C" void TIMER1_IRQHandler(void) {
  NRF_TIMER1->EVENTS_COMPARE[0] = 1;  // clear (write-any)
  if (g_wdt_alive) {
    g_wdt_alive = 0;              // grace: loop() was alive last period
    NRF_TIMER1->TASKS_START = 1;  // rearm
  } else {
    NVIC_SystemReset();           // loop() wedged for two whole periods
  }
}
#endif  // !TETHER_NO_WDT

void setup() {
#ifdef TETHER_BRINGUP
  // Blink sanity FIRST, before anything can hang: RAK4631 RGB LED green=
  // P1.03 (Arduino 35), blue=P1.04 (36), active-high (meshtastic
  // variants/nrf52840/rak4631/variant.h). Green solid = entered setup().
  pinMode(35, OUTPUT);
  pinMode(36, OUTPUT);
  digitalWrite(35, HIGH);
#endif
  // USB-Serial at 921 600 baud (research.md §13.5 / frame.h).
  Serial.begin(921600);
  delay(100);
  // NOTE: never Serial.print here — the core blocks prints until the
  // host opens the CDC port (while(!_dtr) yield loop); with the
  // watchdog armed that = guaranteed reset. Banner is emitted from
  // loop() once a host is attached (see g_banner_pending).

#ifdef TETHER_BEACON
  // Beacon diagnostic: prove the image executes by putting a LoRa packet on
  // the air every second, observable on the paired tether handheld. No USB,
  // no watchdog involvement.
  {
    auto backend = tether::bridge::MakeRadioLibBackend(
        kPinSx1262Nss, kPinSx1262Reset, kPinSx1262Dio1, kPinSx1262Busy, SPI);
    g_beacon_radio = std::make_shared<tether::bridge::LoRaRadio>(backend);
    g_beacon_radio->Init(tether::bridge::Preset::Default());
    g_beacon_radio->SetChannel(0);
  }
  return;
#endif

#ifdef TETHER_BRINGUP
  return;
#endif


  // Configure and START the nRF52840 hardware watchdog. Previously
  // loop() wrote the reload magic to NRF_WDT->RR[0] every second, but
  // the WDT was never configured or started — a hung loop() reset
  // nothing. With the counter configured here (4 s at 32.768 kHz
  // LFCLK, RR[0] enabled, run-in-sleep + run-in-halt), the reload
  // writes in loop() actually feed it.
  // nRF52840 has exactly ONE watchdog (0x40010000) — verified against
  // nrf52840.h; there is no WDT1. WDT0 works fine under S140: every
  // "mysterious" 4.1 s reset cycle in this project's history was WDT0
  // CORRECTLY executing a genuinely hung loop() (first readBytes,
  // later the SX1262 re-init). Keep it armed — it is the only thing
  // that recovers the bridge from a radio-driver hang.
  constexpr uint32_t kWdtBase = 0x40010000u;
  g_wdt = reinterpret_cast<volatile uint32_t *>(kWdtBase);
  volatile uint32_t *wdt = g_wdt;
  wdt[0x50C / 4] = (WDT_CONFIG_SLEEP_Run << WDT_CONFIG_SLEEP_Pos) |
                   (WDT_CONFIG_HALT_Run << WDT_CONFIG_HALT_Pos); // CONFIG
  wdt[0x504 / 4] = 4 * 32768;                                   // CRV
  wdt[0x508 / 4] = WDT_RREN_RR0_Msk;                            // RREN
  wdt[0x000 / 4] = 1;                                           // TASKS_START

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

  g_banner_pending = true;  // emitted from loop() when a host is connected
}

#ifdef TETHER_BEACON
void loop() {
  static uint32_t last = 0;
  static uint32_t seq = 0;
  if (millis() - last >= 1000) {
    last = millis();
    if (g_beacon_radio) {
      const std::string payload = "TETHER_BEACON " + std::to_string(seq++);
      g_beacon_radio->Transmit(std::span<const uint8_t>(
          reinterpret_cast<const uint8_t *>(payload.data()), payload.size()));
    }
  }
  delay(10);
}
#endif

#ifdef TETHER_BRINGUP
void loop() {
  static uint32_t last = 0;
  if (millis() - last > 1000) {
    last = millis();
    Serial.println("tether: bringup alive");
    digitalWrite(36, !digitalRead(36)); // blue heartbeat 1 Hz
  }
  delay(10);
}
#endif

#if !defined(TETHER_BRINGUP) && !defined(TETHER_BEACON)
void loop() {
  static uint32_t last_feed_ms = 0;

  // Drive the serial link: drain serial → configure/TX, attempt
  // LoRa RX, flush pending CAD/TX-done frames. This is the bridge's
  // entire job — it's a pass-through.
  if (g_banner_pending && Serial) {
    g_banner_pending = false;
    Serial.println("tether: bridge ready");
#ifdef TETHER_WDTDBG
    if (g_wdt_dbg_wdt_started) {
      g_wdt_dbg_wdt_started = false;
      Serial.println("boot: wdt started");
    }
#endif
  }
  if (g_link) {
    g_link->Step();
  }

  // Feed the nRF52840 hardware watchdog (configured + started in
  // setup(): 4 s timeout, RR[0] enabled). Writing 0x6E524635 to
  // NRF_WDT->RR[0] reloads the counter.
  const uint32_t now = millis();
  if (now - last_feed_ms >= kWatchdogFeedPeriodMs) {
    last_feed_ms = now;
    // RR[0] at +0x600; reload magic "nRF5".
    // cppcheck-suppress redundantAssignment
    g_wdt[0x600 / 4] = 0x6E524635u;
  }
}
#endif
