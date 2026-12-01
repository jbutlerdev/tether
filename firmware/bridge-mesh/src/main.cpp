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
#include "tspan.h"
#include <string>

#include "frame.h"
#include "lora.h"
#include "lora_radiolib.h"
#include "serial_link.h"

extern "C" volatile bool g_radio_ready;  // serial_link.cpp
extern "C" volatile bool g_verbose;    // serial_link.cpp (printf firehose)

int16_t g_begin_st = 999;
int16_t g_tcxo_st = 999;
uint8_t (*g_probe_reg)(uint32_t) = nullptr;
uint8_t (*g_probe_status)() = nullptr;
extern uint8_t g_ver[4];
extern int16_t (*g_probe_ver)(uint8_t*);
std::shared_ptr<tether::bridge::LoRaRadio> g_radio_pending;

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
  explicit ArduinoHardwareSerial(Stream &serial) : serial_(serial) {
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

  void Write(tether::span<const uint8_t> bytes) override {
    serial_.write(bytes.data(), bytes.size());
  }

private:
  Stream &serial_;
};

extern "C" volatile uint32_t *g_wdt = nullptr; // set in setup()

} // namespace

void setup() {
  g_radio_ready = false;
#ifdef TETHER_BRINGUP
  // Blink sanity FIRST, before anything can hang: RAK4631 RGB LED green=
  // P1.03 (Arduino 35), blue=P1.04 (36), active-high (meshtastic
  // variants/nrf52840/rak4631/variant.h). Green solid = entered setup().
  pinMode(35, OUTPUT);
  pinMode(36, OUTPUT);
  digitalWrite(35, HIGH);
#endif
#ifndef TETHER_BEACON
  // USB-Serial at 921 600 baud (research.md §13.5 / frame.h).
  // Hang forensics: GPREGRET marker written by the RX pump survives
  // the WDT reset — print it so the last phase before death is known.
  Serial.begin(921600);
  // CRITICAL (hang of 2026-11-30/12-01): Adafruit TinyUSB CDC blocks
  // in printf when the IN FIFO is full and the host isn't draining
  // fast enough — a verbose pump + tetherd's 6 s batched reads
  // eventually stalled printf mid-Receive(), freezing the loop until
  // the WDT. TX timeout 0 = DROP bytes instead of blocking: diagnostics
  // may lose lines, the loop never dies.
  (void)0;  // setTxTimeoutMs absent on this core; lora_radiolib.cpp
            // gates its prints on tud_cdc_write_available() instead.
  delay(100);
  Serial.println("tether: bridge boot");
#endif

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
#ifndef TETHER_NO_WDT
#ifdef TETHER_WDT1
  // WDT1 (0x4002A000): free. WDT0 is owned by the S140 softdevice —
  // writes to its registers are silently ignored, so feeding WDT0 never
  // reloads the counter and it fires at exactly CRV (4.1 s reset cycle
  // observed 2026-11-25 whenever the host opened the CDC port).
  constexpr uint32_t kWdtBase = 0x4002A000u;
#else
  constexpr uint32_t kWdtBase = 0x40010000u;
#endif
  // WDT clock source: the counter runs off LFCLK (32.768 kHz). This
  // app links the S140 softdevice but never calls
  // sd_softdevice_enable(), so nothing starts LFCLK — a WDT configured
  // without LFCLK simply never ticks (observed: loop hung >10 min in a
  // RadioLib BUSY-wait with WDT1 "armed"). Start it at the register
  // level: SRC=RC, TASKS_LFCLKSTART.
  {
    volatile uint32_t *clock = reinterpret_cast<volatile uint32_t *>(0x40000000u);
    clock[0x518 / 4] = 0;  // LFCLKSRC = RC (no external xtal dependency)
    clock[0x000 / 4] = 1;  // TASKS_LFCLKSTART (note: same offset is
                           // EVENTS_LFCLKSTARTED; the write starts it)
    // RC startup ~ms; do not block on EVENTS_LFCLKSTARTED here.
  }
  g_wdt = reinterpret_cast<volatile uint32_t *>(kWdtBase);
  volatile uint32_t *wdt = g_wdt;
  wdt[0x50C / 4] = (WDT_CONFIG_SLEEP_Run << WDT_CONFIG_SLEEP_Pos) |
                   (WDT_CONFIG_HALT_Run << WDT_CONFIG_HALT_Pos); // CONFIG
  // 10 s CRV (was 4 s): the boot bring-up — begin() + up to 3 SPI
  // retries + RailPowerCycle settles — legitimately runs several
  // seconds, and a 4 s window bit the WDT mid-begin() (observed:
  // double boot prints, rfsw=-2 storm). Loop feeds every 1 s, so a
  // real hang is still caught in <=10 s.
  wdt[0x504 / 4] = 10 * 32768;                                  // CRV
  wdt[0x508 / 4] = WDT_RREN_RR0_Msk;                            // RREN
  wdt[0x000 / 4] = 1;                                           // TASKS_START
#endif

  // Construct the LoRa radio: RadioLib backend on the RAK4631's
  // hardware SPI bus, wrapped in LoRaRadio.
  auto backend = tether::bridge::MakeRadioLibBackend(
      kPinSx1262Nss, kPinSx1262Reset, kPinSx1262Dio1, kPinSx1262Busy, SPI);
  auto radio = std::make_shared<tether::bridge::LoRaRadio>(backend);

  // Initialize with the default preset (research.md §6.1).
  // SX126X_POWER_EN (meshtastic variant.h: pin 37) — the WisBlock
  // carrier gates the SX1262's 3.3V rail through this core pin. We were
  // never driving it: begin() returned RADIOLIB_ERR_SPI_CMD_FAILED (-2)
  // against an unpowered transceiver. Power up BEFORE any SPI command.
  // WisBlock carrier power chain, both gates must be HIGH or the
  // SX1262 is unpowered (raw SPI reads 0x00, begin -> -2):
  //   PIN_3V3_EN (34): the carrier's 3V3 rail (WB_IO2) — feeds the module
  //   SX126X_POWER_EN (37): the transceiver's own enable
  pinMode(34, OUTPUT);
  digitalWrite(34, HIGH);
  pinMode(37, OUTPUT);
  digitalWrite(37, HIGH);
  delay(20);  // rail settle
  // Deferred to loop() so the host has a chance to attach its CDC reader
  // and actually SEE the begin()/SPI debug output.
  g_radio_pending = radio;

  // Wedge self-reboot hook: serial_link's host-silence watchdog calls
  // this when the heartbeat dies (30 s of ping silence = the TinyUSB
  // CDC OUT endpoint is latched off; only a reset recovers).
  // NVIC_SystemReset is a bare peripheral reset — the UF2 bootloader
  // re-applies our image and tetherd resumes on the fresh enumeration.
  g_system_reset_fn = []() { NVIC_SystemReset(); };

  // Construct the serial link: ArduinoHardwareSerial + LoRaRadio.
  auto serial_port = std::make_shared<ArduinoHardwareSerial>(Serial);
  g_link = std::make_shared<tether::bridge::SerialLink>(serial_port, radio);
  // Poll the radio with a real dwell time: rx_timeout_ms_ defaulted to
  // 0, turning receive() into a 20k Hz SPI hammer that never let the
  // SX1262 complete a receive cycle (every command -> -2).
  g_link->SetReceiveTimeoutMs(100);

  Serial.println("tether: bridge ready");
}

#ifdef TETHER_BEACON
void loop() {
  static uint32_t hb=0; if(millis()-hb>3000){hb=millis(); Serial.println("[BR] alive"); Serial.flush();}

  static uint32_t last = 0;
  static uint32_t seq = 0;
  if (millis() - last >= 1000) {
    last = millis();
    if (g_beacon_radio) {
      const std::string payload = "TETHER_BEACON " + std::to_string(seq++);
      g_beacon_radio->Transmit(tether::span<const uint8_t>(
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
  extern int16_t g_begin_st; extern int16_t g_tcxo_st;
  static bool boot_printed = false;
  if (!boot_printed) { boot_printed = true;
    Serial.println("[BR] BOOTv10 " __DATE__ " " __TIME__);
    Serial.flush();
  }
  // Post-DFU bounce: nrfutil's "Activate" reset does NOT always let
  // mcuboot finish the slot swap on the first boot (observed: stale
  // image despite "Device programmed"). Sending 'R' on CDC within the
  // first 2 s forces a clean second reset so the swap lands.
  // Window widened 2s->60s: serial capture tools need an on-demand
  // reset that lands while a reader is already attached (a 2s window
  // races CDC enumeration and the boot log — the very evidence we
  // chase — is emitted before any reader can attach).
  if (millis() < 60000) {
    while (Serial.available() > 0 && Serial.read() == 'R') {
      Serial.println("[BR] R received -> system reset");
      Serial.flush();
      NVIC_SystemReset();
    }
  }
  if (g_radio_pending && millis() > 6000) {
    auto r = g_radio_pending; g_radio_pending = nullptr;
    Serial.println("[BR] deferred radio init...");
    r->Init(tether::bridge::Preset::Default());
    r->SetChannel(0);
    Serial.printf("[BR] deferred init done begin=%d tcxo=%d\n",(int)g_begin_st,(int)g_tcxo_st);
  }
  static uint32_t hb=0; if(millis()-hb>3000){hb=millis();
    // Probe calls disabled: raw SPI pokes between real traffic can
    // perturb chip state. begin=0 in the line is the health signal.
    extern int16_t g_rx_last_st; extern uint32_t g_rx_calls, g_rx_hits; extern uint32_t g_tx_phantom;
    const int busy_lv = digitalRead(46), dio1_lv = digitalRead(47);
    extern uint32_t g_spi_reinit, g_spi_ok, g_rst_pulses; extern int16_t g_spi_post_st; extern uint8_t g_spi_post_v0;
    extern float g_noise_rssi, g_last_rssi;
    if (g_verbose) {
      Serial.printf("[BR] alive " __TIME__ " begin=%d calls=%u hits=%u st=%d busy=%d dio1=%d spiR=%u ok=%u rst=%u ph=%u pst=%d pv=%c nrssi=%.1f hrssi=%.1f\n",(int)g_begin_st,g_rx_calls,g_rx_hits,(int)g_rx_last_st,busy_lv,dio1_lv,g_spi_reinit,g_spi_ok,g_rst_pulses,g_tx_phantom,(int)g_spi_post_st,(char)g_spi_post_v0,g_noise_rssi,g_last_rssi); Serial.flush(); } }
  static uint32_t last_feed_ms = 0;

  // Drive the serial link: drain serial → configure/TX, attempt
  // LoRa RX, flush pending CAD/TX-done frames. This is the bridge's
  // entire job — it's a pass-through.
  if (g_link) {
    g_link->Step();
  }

#ifdef TETHER_HB
  {
    static uint32_t hb_last = 0;
    const uint32_t hb_now = millis();
    if (hb_now - hb_last >= 500) {
      hb_last = hb_now;
      Serial.printf("hb %lu\n", (unsigned long)hb_now);
    }
  }
#endif

  // Feed the nRF52840 hardware watchdog (configured + started in
  // setup(): 4 s timeout, RR[0] enabled). Writing 0x6E524635 to
  // NRF_WDT->RR[0] reloads the counter.
#ifndef TETHER_NO_WDT
  const uint32_t now = millis();
  if (now - last_feed_ms >= kWatchdogFeedPeriodMs) {
    last_feed_ms = now;
    // RR[0] at +0x600; reload magic "nRF5".
    // cppcheck-suppress redundantAssignment
    g_wdt[0x600 / 4] = 0x6E524635u;
  }
#endif
}
#endif
