// main.cpp — Tether firmware entry point (v0.2.0 integration).
//
// This is the production app_main() for the LilyGO T3-S3 MVSR variant.
// It wires the full data plane:
//
//   mic → I2S → Opus encode → PSRAM ring → drain → radio_task → LoRa TX
//   LoRa RX → radio_task → decode → conv_manager (UI_UPDATE) / amp (TTS)
//
// The MVSR variant is selected at build time by CONFIG_TETHER_BOARD_T3S3_MVSR
// (see board.h). The M5 variant's app_main is structurally similar but
// uses the EPD + PCA9557; the MVSR uses the SSD1306 OLED and direct GPIO.
//
// On host (unit tests) a separate main() runs the smoke test; this file
// is not compiled in the host build.

#include "esp_log.h"
#include <cstring>
#include <cstdio>
#include <cmath>
#include <cstdint>
#include "esp_task_wdt.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"
#include "nvs_flash.h"

#include "audio_capture.h"
#include "board.h"
#include "buttons.h"
#include "conv_db.h"
#include "conv_manager.h"
#include "i2s_amp.h"
#include "i2s_mic.h"
#include "lora_sx1262.h"
#include "opus_dec.h"
#include "opus_enc.h"
#include "power_mgmt.h"
#include "protocol.h"
#include "psram_ring.h"
#include "ptt.h"
#include "radio_task.h"
#include "sd_card.h"
#include "spi_bus.h"
#include "storage_flush.h"
#include "ui_state.h"
#include "watchdog.h"

// Variant-specific display + I/O-expander components. All three are
// always required (see main/CMakeLists.txt) and always included here
// so that `if constexpr` branches that reference variant-specific
// types compile on BOTH builds. The #if guards below select which
// display init code runs.
#include "epd.h"
#include "pca9557.h"
#include "ssd1306.h"

namespace {
constexpr char kTag[] = "tether.main";

// Task priorities + stack sizes (research.md §7.1).
constexpr UBaseType_t kPrioAudio = 23;
constexpr UBaseType_t kPrioRadio = 23;
constexpr UBaseType_t kPrioStorage = 15;
constexpr UBaseType_t kPrioConvMgr = 16;
constexpr UBaseType_t kPrioUi = 8;
constexpr UBaseType_t kPrioWatchdog = 10;
constexpr size_t kStackAudio = 32768;
// Was 12288: SILK FLP pitch_analysis_core_FLP (reached ONLY with
// voiced audio — DTX silence never goes there, which is why this
// hid for weeks) overflows it and trips the FreeRTOS stack-canary
// watchpoint: "Guru Meditation: Stack canary watchpoint triggered
// (audio_capture)" the instant any real sound reached the encoder.
// Opus float encode needs ~24 KB per the upstream guidance.
constexpr size_t kStackRadio = 12288;
constexpr size_t kStackStorage = 4096;
constexpr size_t kStackConvMgr = 4096;
constexpr size_t kStackUi = 4096;

// The default broadcast conversation_id (all-zeros). In v1 the M5
// has a single conversation until the base station pushes UI_UPDATEs.
constexpr uint8_t kDefaultConvID[tether::m5::kConvIDSize] = {};

// Shared state (owned by app_main, passed to tasks).
tether::m5::LoraRadio *g_radio = nullptr;
tether::m5::RadioTask *g_radio_task = nullptr;
tether::m5::AudioCapture *g_capture = nullptr;
tether::m5::Ptt *g_ptt = nullptr;
static volatile uint32_t g_cmd_release_at = 0;
tether::m5::Ssd1306 *g_display = nullptr;
tether::m5::I2SAmp *g_amp = nullptr;

// Audio pipeline components.
tether::m5::PsramRing *g_ring = nullptr;
tether::m5::OpusEncoder *g_enc = nullptr;
tether::m5::OpusDecoder *g_dec = nullptr;
tether::m5::SdCard *g_sd = nullptr;
tether::m5::StorageFlush *g_flush = nullptr;

// Recording buffer: accumulates length-delimited Opus frames during
// PTT. The audio_capture writes 2-byte LE length + frame into the
// PSRAM ring; the AudioCaptureEntry task drains the ring into this
// buffer. On PTT release, this buffer is enqueued to the radio task
// as the message payload.
//
// The buffer and the recording flag are shared between the
// button-debounce task (OnPttStateChange: clear on press, move+clear
// on release) and the audio-capture task (drain loop). Concurrent
// std::vector mutation is UB, so every access takes g_recording_mutex
// (created in app_main). g_is_recording is read under the same lock.
std::vector<uint8_t> g_recording_buffer;
bool g_is_recording = false;
SemaphoreHandle_t g_recording_mutex = nullptr;

// TTS playback buffer: accumulates incoming TTS_DATA payloads until
// TTS_END arrives, then decodes and plays via I2S.
std::vector<uint8_t> g_tts_buffer;

// PTT -> audio capture -> radio enqueue.
void OnPttStateChange(tether::m5::PttState old_s, tether::m5::PttState new_s) {
  if (old_s != tether::m5::PttState::kRecording &&
      new_s == tether::m5::PttState::kRecording) {
    // PTT pressed - start recording. Take the mutex so a concurrent
    // drain in AudioCaptureEntry cannot interleave with the clear.
    xSemaphoreTake(g_recording_mutex, portMAX_DELAY);
    g_recording_buffer.clear();
    g_is_recording = true;
    xSemaphoreGive(g_recording_mutex);
    ESP_LOGI(kTag, "PTT: recording started");
    if (g_display) {
      g_display->Clear();
      g_display->DrawText(0, 0, "REC");
      g_display->Flush();
    }
  } else if (old_s == tether::m5::PttState::kRecording &&
             new_s == tether::m5::PttState::kQueued) {
    // PTT released - swap the recording out under the lock, then
    // enqueue it (no lock while the vector is moved).
    std::vector<uint8_t> payload;
    xSemaphoreTake(g_recording_mutex, portMAX_DELAY);
    g_is_recording = false;
    payload.swap(g_recording_buffer);
    g_recording_buffer.clear();
    xSemaphoreGive(g_recording_mutex);
    // Mic probe: interpret as PCM16 and report energy so a remote
    // operator can verify the microphone without a physical press.
    {
      const size_t n16 = payload.size() / 2;
      const int16_t *pcm = reinterpret_cast<const int16_t *>(payload.data());
      uint64_t acc = 0;
      int32_t peak = 0;
      for (size_t i = 0; i < n16; ++i) {
        const int32_t v = pcm[i];
        acc += (uint64_t)(v * v);
        const int32_t a = v < 0 ? -v : v;
        if (a > peak) peak = a;
      }
      const uint32_t rms = n16 ? (uint32_t)__builtin_sqrt((double)(acc / (n16 ? n16 : 1))) : 0;
      {
        char rb[16][8];
        int rn = (int)(n16 < 16 ? n16 : 16);
        for (int i = 0; i < rn; ++i)
          snprintf(rb[i], 8, "%d,", (int)pcm[i]);
        std::string rs;
        for (int i = 0; i < rn; ++i) rs += rb[i];
        ESP_LOGI(kTag, "MIC RAW: %s", rs.c_str());
      }
      ESP_LOGI(kTag, "MIC PROBE: samples=%u rms=%u peak=%d (%s)",
               (unsigned)n16, (unsigned)rms, (int)peak,
               (peak > 500) ? "SIGNAL" : (peak > 60 ? "LOW" : "SILENT"));
    }
    ESP_LOGI(kTag, "PTT: released, %u bytes -> radio queue",
             (unsigned)payload.size());
    if (g_capture) {
      ESP_LOGI(kTag, "CAPSTAT: enc=%u dropped=%u",
               (unsigned)g_capture->FramesEncoded(),
               (unsigned)g_capture->FramesDropped());
    }
    if (g_radio_task && !payload.empty()) {
      g_radio_task->Enqueue(kDefaultConvID, std::move(payload));
    }
    if (g_display) {
      g_display->Clear();
      g_display->DrawText(0, 0, "TX...");
      g_display->Flush();
    }
  } else if (new_s == tether::m5::PttState::kAcked) {
    ESP_LOGI(kTag, "PTT: acked");
    if (g_display) {
      g_display->Clear();
      g_display->DrawText(0, 0, "Sent OK");
      g_display->Flush();
    }
  } else if (new_s == tether::m5::PttState::kFailed) {
    ESP_LOGW(kTag, "PTT: TX failed (bridge offline or NACK)");
    if (g_display) {
      g_display->Clear();
      g_display->DrawText(0, 0, "TX FAILED");
      g_display->Flush();
    }
  }
}

// Incoming packet handler (TTS / UI_UPDATE).
//
// The radio task reassembles + dedups inbound fragments, so this
// handler sees COMPLETE messages: a TTS audio message is one kData
// envelope (audio_kind=TTS) whose payload is a whole length-delimited
// blob of Opus frames; TTS_END is a single envelope; UI_UPDATE is a
// complete ConvInfo protobuf. It also ACKs every inbound envelope, so
// lost markers are retransmitted by the base station instead of
// corrupting the TTS playback buffer.
void OnIncomingPacket(const tether::m5::IncomingPacket &pkt) {
  switch (pkt.header.msg_type) {
  case tether::m5::MsgType::kUnspecified:
  case tether::m5::MsgType::kStart:
  case tether::m5::MsgType::kEnd:
  case tether::m5::MsgType::kAck:
  case tether::m5::MsgType::kTtsData:
    // Reserved for uplink sync / logging; the radio task ACKs every
    // received envelope internally and TTS audio arrives as a single
    // kData envelope (audio_kind=TTS), so there is nothing to do.
    // (Listed before the kTtsEnd case so no case label jumps over
    // its initialized locals.)
    break;
  case tether::m5::MsgType::kData:
    if (pkt.header.audio_kind != tether::m5::AudioKind::kTts) {
      // DATA with AudioKind::mic is an uplink echo of our own PTT;
      // ignore.
      break;
    }
    // TTS audio message - append the reassembled Opus blob to the
    // TTS playback buffer. Dedup happened in the radio task, so each
    // blob is appended exactly once. We decode + play on TTS_END.
    g_tts_buffer.insert(g_tts_buffer.end(), pkt.payload.begin(),
                        pkt.payload.end());
    break;
  case tether::m5::MsgType::kTtsEnd: {
    // TTS_END - decode the buffered Opus frames and play via I2S.
    if (g_display) {
      g_display->Clear();
      g_display->DrawText(0, 0, "Playing TTS");
      g_display->Flush();
    }
    // Decode the length-delimited blob frame by frame. A zero-length
    // prefix aborts the remaining blob (agreed with the Go codec:
    // Framer.DecodeBlob returns an error on a 0-length frame — it is
    // treated as corruption, not skipped).
    size_t off = 0;
    while (off + 2 <= g_tts_buffer.size()) {
      uint16_t frameLen = g_tts_buffer[off] | (g_tts_buffer[off + 1] << 8);
      off += 2;
      if (frameLen == 0 || off + frameLen > g_tts_buffer.size())
        break;
      auto pcm = g_dec->DecodeFrame(g_tts_buffer.data() + off, frameLen);
      if (!pcm.empty() && g_amp) {
        g_amp->WritePCM(pcm.data(), pcm.size());
      }
      off += frameLen;
    }
    g_tts_buffer.clear();
    if (g_display) {
      g_display->Clear();
      g_display->DrawText(0, 0, "TTS done");
      g_display->Flush();
    }
    break;
  }
  case tether::m5::MsgType::kUiUpdate: {
    // Remote test/ops trigger: a UI_UPDATE whose payload begins
    // "CMD:" is a console command delivered over the air (the USB
    // CDC console drains ~1 char/4 s under load, which makes
    // scripted PTT unreliable; the downlink is the reliable path).
    // "CMD:PTT" = press + auto-release after 1.2 s (same as 't').
    if (pkt.payload.size() >= 4 && memcmp(pkt.payload.data(), "CMD:", 4) == 0) {
      std::string cmd(pkt.payload.begin() + 4, pkt.payload.begin() +
                      std::min<size_t>(pkt.payload.size(), 24));
      ESP_LOGI(kTag, "CMD: received [%s]", cmd.c_str());
      if (cmd.rfind("PTT", 0) == 0 && g_ptt) {
        if (g_ptt->State() != tether::m5::PttState::kIdle) g_ptt->Reset();
        g_ptt->OnButton({tether::m5::Button::kPtt, tether::m5::Event::kPress});
        g_cmd_release_at = (uint32_t)(xTaskGetTickCount() * portTICK_PERIOD_MS) + 4000;
      } else if (cmd.rfind("TONE", 0) == 0) {
        // 1.5 s of 440 Hz @ 8 kHz into the capture path, then PTT.
        static int16_t tone[12000];
        for (int i = 0; i < 12000; ++i) {
          double t = (double)i / 8000.0;
          tone[i] = (int16_t)(12000.0 * sin(2.0 * 3.14159265 * 440.0 * t));
        }
        { static tether::m5::I2SMic inj; inj.InjectForTest(tone, 12000); }
        if (g_ptt && g_ptt->State() != tether::m5::PttState::kIdle) g_ptt->Reset();
        if (g_ptt) g_ptt->OnButton({tether::m5::Button::kPtt, tether::m5::Event::kPress});
        g_cmd_release_at = (uint32_t)(xTaskGetTickCount() * portTICK_PERIOD_MS) + 1600;
        ESP_LOGI(kTag, "CMD: TONE injected");
      } else if ((cmd.rfind("MESH", 0) == 0 || cmd.rfind("TETHER", 0) == 0) &&
                 g_radio) {
        // Radio-profile switch over the air. The console 'm'/'n'
        // keys are effectively unreachable under radio load (CDC
        // drains ~1 char/4 s) and the profile is VOLATILE (every
        // boot resets to tether defaults while the bridge keeps its
        // kSetConfig profile — TRAP #19, the "flaky link" root
        // cause). CMD:MESH = Meshtastic LONG_FAST (BW250/CR45/2B @
        // 902.125), CMD:TETHER = same air params at 902.3 to match
        // the bridge's default channel.
        bool mesh = cmd.rfind("MESH", 0) == 0;
        tether::m5::Preset p;
        p.spread_factor = tether::m5::SpreadFactor::kSF11;
        p.bandwidth_hz = tether::m5::BandwidthHz::k250kHz;
        p.coding_rate = tether::m5::CodingRate::k4_5;
        p.tx_power_dbm = 20;
        p.sync_word = 0x2B;
        g_radio->Init(p);
        g_radio->SetFrequencyHz(mesh ? 902125000ULL : 902300000ULL);
        ESP_LOGI(kTag, "RADIOCFG(OTA): %s (SF11 BW250 CR45 sync2B %s)",
                 mesh ? "meshtastic LONG_FAST" : "mesh-like @902.3",
                 mesh ? "902.125" : "902.3");
      }
      break;
    }
    // UI_UPDATE - the conv_manager would handle this. For v1 we
    // just log it; full conv DB wiring is below.
    ESP_LOGI(kTag, "UI_UPDATE received (conv %02x%02x)",
             pkt.header.conversation_id[0], pkt.header.conversation_id[1]);
    break;
    }

  default:
    break;
  }
}

// FreeRTOS task entry points.
void RadioTaskEntry(void * /*arg*/) {
#ifdef ESP_TASK_WDT_H_
  // Dead-man: subscribe the radio pump to the task watchdog with
  // panic. If Step() ever blocks forever (RadioLib BUSY-poll against
  // a dead SX1261 did exactly that — log frozen at t=2230s while the
  // idle task kept the global WDT quiet), the WDT panics and the
  // board reboots into a fresh radio within 10 s.
  esp_task_wdt_init(&(esp_task_wdt_config_t){
      .timeout_ms = 10000, .idle_core_mask = 0, .trigger_panic = true});
  esp_task_wdt_add(nullptr);
#endif
  for (;;) {
    // Feed AFTER a completed Step(): a hang INSIDE Step() (RadioLib
    // BUSY-wait on a dead chip) must starve the feed and panic —
    // feeding at the top tolerated N hung iterations (observed: pump
    // frozen at "RX call#1" for 34 min, WDT silent).
    if (g_radio_task) {
      g_radio_task->Step();
#ifdef ESP_TASK_WDT_H_
      esp_task_wdt_reset();
#endif
      // Unattended link-probe beacon: every 30 s send a tiny DATA
      // message so bridge hits / tetherd decode / STT wiring can be
      // validated with nobody at the PTT button. Same chunking + ACK
      // path a real take rides. Remove once PTT E2E is signed off.
      {
        static uint32_t s_last_beacon = 0;
        static uint32_t s_bcn_seq = 0;
        uint32_t now = (uint32_t)(xTaskGetTickCount() * portTICK_PERIOD_MS);
        if (s_last_beacon == 0) s_last_beacon = now;
        if (now - s_last_beacon >= 30000) {
          s_last_beacon = now;
          // ~660B = 3 chunks at 240B: exercises fragmentation, the
          // per-chunk ACK path and tetherd reassembly, not just a
          // single-shot frame.
          std::string msg = "BEACON " + std::to_string(++s_bcn_seq) +
                            " " + std::string(640, 'x');
          std::vector<uint8_t> pl(msg.begin(), msg.end());
          static const uint8_t kConv[16] = {0};
          g_radio_task->Enqueue(kConv, std::move(pl));
        }
      }
      // Brief yield between steps; the radio task pumps TX + RX.
      vTaskDelay(pdMS_TO_TICKS(10));
    } else {
#ifdef ESP_TASK_WDT_H_
      esp_task_wdt_reset();
#endif
      vTaskDelay(pdMS_TO_TICKS(10));  // never busy-spin: g_radio_task
                                      // is null early boot; a yield-
                                      // free loop starves the idle
                                      // task into a WDT panic
    }
  }
}

void AudioCaptureEntry(void * /*arg*/) {
  for (;;) {
    // Check + drain under the mutex: OnPttStateChange may clear or
    // move the buffer (and toggle g_is_recording) at any moment from
    // the button task, so a mutex-free push_back would be a torn
    // vector write (UB).
    xSemaphoreTake(g_recording_mutex, portMAX_DELAY);
    if (g_capture && g_is_recording) {
      // Encode one frame into the PSRAM ring.
      g_capture->RunOnce();
      // Drain the ring into the recording buffer. The ring contains
      // 2-byte LE length-prefixed Opus frames. Read them out and
      // append to g_recording_buffer.
      uint8_t hdr[2];
      while (g_ring && g_ring->Available() >= 2) {
        g_ring->Read(hdr, 2);
        uint16_t frameLen = hdr[0] | (hdr[1] << 8);
        if (frameLen == 0)
          continue;
        // Ensure we have enough data in the ring for the full frame.
        if (g_ring->Available() < frameLen) {
          // Partial frame - can't unread; drop it (advance the read
          // cursor past it) instead of wiping the whole recording,
          // and let the next iteration pick up the next length
          // prefix. The old ResetForTest() erased EVERYTHING on a
          // single partial frame — silent loss of the whole take.
          ESP_LOGW(kTag, "dropping partial opus frame (%u bytes)", frameLen);
          g_ring->Discard(frameLen);
          break;
        }
        std::vector<uint8_t> frame(frameLen);
        g_ring->Read(frame.data(), frameLen);
        // Append the 2-byte length + frame to the recording buffer
        // (same format as the wire payload).
        g_recording_buffer.push_back(hdr[0]);
        g_recording_buffer.push_back(hdr[1]);
        g_recording_buffer.insert(g_recording_buffer.end(), frame.begin(),
                                  frame.end());
      }
    }
    xSemaphoreGive(g_recording_mutex);
    vTaskDelay(pdMS_TO_TICKS(20)); // 20 ms = 1 Opus frame
  }
}

void WatchdogEntry(void * /*arg*/) {
  tether::m5::Watchdog wdt;
  wdt.Register("radio_task");
  wdt.Register("audio_capture");
  for (;;) {
    wdt.FeedAll();
    vTaskDelay(pdMS_TO_TICKS(500));
  }
}

} // namespace

extern "C" void app_main(void) {
  ESP_LOGI(kTag, "tether boot (%s)", tether::m5::board::kBoardName);

  // 0. Recording-state mutex (guards g_recording_buffer + the
  //    g_is_recording flag shared by the button and audio tasks).
  g_recording_mutex = xSemaphoreCreateMutex();
  assert(g_recording_mutex != nullptr);

  // 1. NVS.
  esp_err_t err = nvs_flash_init();
  if (err == ESP_ERR_NVS_NO_FREE_PAGES ||
      err == ESP_ERR_NVS_NEW_VERSION_FOUND) {
    ESP_ERROR_CHECK(nvs_flash_erase());
    ESP_ERROR_CHECK(nvs_flash_init());
  }

  // 2. SD card (LittleFS on SD, store-and-forward queue).
  static tether::m5::SdCard sd;
  g_sd = &sd;
  if (sd.Mount() != ESP_OK) {
    ESP_LOGE(kTag, "SD mount failed; continuing without storage");
  }

  // 3. SPI buses. Bus() is LoRa (SPI2); SdBus() is SD (SPI3 on MVSR).
  tether::m5::Bus().AddDevice(
      /*LORA_CS=*/tether::m5::board::kPinLoraCs, 8'000'000);
  tether::m5::SdBus().AddDevice(
      /*SD_CS=*/tether::m5::board::kPinSdCs, 20'000'000);

  // 4. I2S mic + amp. The MVSR has them on separate I2S peripherals
  //    (I2S0 mic, I2S1 amp); no hardware mod needed.
  static tether::m5::I2SMic mic;
  if (!mic.Init()) {
    ESP_LOGE(kTag, "i2s_mic init failed; PTT will record silence");
  }
  static tether::m5::I2SAmp amp;
  g_amp = &amp;
  if (!amp.Init()) {
    ESP_LOGE(kTag, "i2s_amp init failed; no audio feedback");
  }

  // 4b. Display (variant-specific). The MVSR has a SSD1306 OLED.
  if constexpr (tether::m5::board::kHasPca9557) {
    static tether::m5::Pca9557 pca;
    if (!pca.Init()) {
      ESP_LOGE(kTag, "pca9557 init failed; LEDs/peripherals may be off");
    }
  }
#if defined(CONFIG_TETHER_BOARD_T3S3_MVSR)
  static tether::m5::Ssd1306 display;
  g_display = &display;
  if (display.Init()) {
    display.RenderBootScreen();
    display.Flush();
  } else {
    ESP_LOGE(kTag, "ssd1306 init failed; no display");
  }
#endif

  // 5. PSRAM ring + Opus encoder/decoder + audio capture.
  static tether::m5::PsramRing ring(32 * 1024);
  g_ring = &ring;
  static tether::m5::OpusEncoder enc;
  g_enc = &enc;
  static tether::m5::OpusDecoder dec;
  g_dec = &dec;
  static tether::m5::AudioCapture capture(ring, enc);
  g_capture = &capture;
  if (!capture.Init()) {
    ESP_LOGE(kTag, "audio_capture init failed");
  }

  // 6. Storage flush (drains PSRAM ring -> SD card).
  static tether::m5::StorageFlush flush(ring, sd);
  g_flush = &flush;
  if (!flush.Init()) {
    ESP_LOGE(kTag, "storage_flush init failed");
  }

  // 7. LoRa radio. Construct the RadioLib backend via the factory
  //    (the backend class is in an anonymous namespace in
  //    lora_sx1262.cpp). The SPI bus is already initialized.
  auto backend = tether::m5::MakeRadioLibBackend();
  static tether::m5::LoraRadio radio(backend);
  g_radio = &radio;
  radio.Init(tether::m5::Preset::Default());
  radio.SetChannel(0); // US915 ch 0 = 902.3 MHz

  // 8. Radio task (fragmentation, ACK, retransmit).
  static tether::m5::RadioTask radio_task(radio, /*sender_id=*/0x0001,
                                          /*target_id=*/0x0002);
  g_radio_task = &radio_task;
  radio_task.SetIncomingHandler(OnIncomingPacket);

  // 9. Buttons -> PTT state machine.
  static tether::m5::Ptt ptt;
  g_ptt = &ptt;
  ptt.OnStateChange(OnPttStateChange);
  static tether::m5::Buttons buttons;
  buttons.Init([](tether::m5::ButtonEvent ev) {
    if (g_ptt) {
      g_ptt->OnButton(ev);
    }
  });

  // 10. Conversation DB + manager.
  static tether::m5::ConvDb conv_db;
  if (conv_db.Init("/sdcard") != ESP_OK) {
    ESP_LOGE(kTag, "conv_db init failed; conv list will be empty");
  }
  static tether::m5::ConvManager conv_mgr(conv_db);
  conv_mgr.Start();

  // 11. Start FreeRTOS tasks (research.md §7.1).
  xTaskCreate(RadioTaskEntry, "radio_task", kStackRadio, nullptr, kPrioRadio,
              nullptr);
  xTaskCreate(AudioCaptureEntry, "audio_capture", kStackAudio, nullptr,
              kPrioAudio, nullptr);
  xTaskCreate(WatchdogEntry, "watchdog", 2048, nullptr, kPrioWatchdog, nullptr);

  ESP_LOGI(kTag, "tether ready");

  // 12. Main loop: keep the main task alive for ESP_LOG and display.
  // Remote test hooks via console stdin (USB-Serial-JTAG CDC):
  //   't' = synthetic PTT press + auto-release after 1.2 s
  //   'p'/'r' = manual press / release injection
  uint32_t inject_release_at = 0;
  for (;;) {
    if (g_cmd_release_at &&
        (int32_t)((uint32_t)(xTaskGetTickCount() * portTICK_PERIOD_MS) -
                  g_cmd_release_at) >= 0) {
      g_cmd_release_at = 0;
      if (g_ptt) g_ptt->OnButton({tether::m5::Button::kPtt, tether::m5::Event::kRelease});
      ESP_LOGI(kTag, "CMD: PTT auto-release");
    }
    const int c = getchar();
    if (c == 't' || c == 'p' || c == 'P') {
      ESP_LOGI(kTag, "INJECT: PTT press%s (state=%d)", (c == 't') ? " (auto-release 1.2s)" : "",
               (int)g_ptt->State());
      if (g_ptt->State() != tether::m5::PttState::kIdle) {
        // kQueued/kTransmitting/terminal states ignore presses; a
        // stuck radio session would wedge PTT forever. Recover first.
        g_ptt->Reset();
      }
      g_ptt->OnButton({tether::m5::Button::kPtt, tether::m5::Event::kPress});
      if (c == 't') inject_release_at = (uint32_t)(xTaskGetTickCount() * portTICK_PERIOD_MS) + 1200;
    } else if (c == 'm' || c == 'M') {
      // Shadow Meshtastic US LONG_FAST on the air: SF11 / BW250 /
      // CR 4/5 / sync 0x2B @ 902.125 MHz (= freq_start + bw/2 + 0
      // channels, channel_num pinned to 1 on the meshtastic side).
      // Lets a stock meshtastic node be the RF ground-truth peer for
      // the MVS without reflashing either side.
      if (g_radio) {
        tether::m5::Preset p;
        p.spread_factor = tether::m5::SpreadFactor::kSF11;
        p.bandwidth_hz = tether::m5::BandwidthHz::k250kHz;
        p.coding_rate = tether::m5::CodingRate::k4_5;
        p.tx_power_dbm = 20;
        p.sync_word = 0x2B;
        g_radio->Init(p);
        g_radio->SetFrequencyHz(902125000ULL);
        ESP_LOGI(kTag, "RADIOCFG: meshtastic LONG_FAST (SF11 BW250 CR45 sync2B 902.125)");
      }
    } else if (c == 'n' || c == 'N') {
      // Meshtastic-style air params at the TETHER frequency 902.3 MHz
      // (the tether bridge's lowest US channel) so both transmitters
      // — meshtastic nodes and our own bridge via CONFIG frames —
      // can be A/B-tested against this one handheld at one freq.
      if (g_radio) {
        tether::m5::Preset p;
        p.spread_factor = tether::m5::SpreadFactor::kSF11;
        p.bandwidth_hz = tether::m5::BandwidthHz::k250kHz;
        p.coding_rate = tether::m5::CodingRate::k4_5;
        p.tx_power_dbm = 20;
        p.sync_word = 0x2B;
        g_radio->Init(p);
        g_radio->SetFrequencyHz(902300000ULL);
        ESP_LOGI(kTag, "RADIOCFG: mesh-like @ 902.3 (SF11 BW250 CR45 sync2B)");
      }
    } else if (c == 'c' || c == 'C') {
      // CAD probe: preamble detection goes through BUSY only, NOT the
      // DIO1 line — distinguishes "RF/demod dead" from "DIO1 IRQ dead".
      if (g_radio) {
        for (int i = 0; i < 10; ++i) {
          bool free = g_radio->StartCAD();
          ESP_LOGI(kTag, "CAD[%d]=%s rssi=%.1f", i, free ? "FREE" : "BUSY",
                   (double)g_radio->Rssi());
          vTaskDelay(pdMS_TO_TICKS(200));
        }
      }
    } else if (c == 'a' || c == 'A') {
      // Host-side ACK loopback: pretend every unacked chunk of the
      // in-flight TX message was ACKED (the bridge hears our chunks
      // and tetherd acks over USB; only the ACK-over-air hop is
      // broken, so simulate it to exercise the full message lifecycle
      // while that path is debugged).
      if (g_radio_task) {
        g_radio_task->TestAckAll();
        ESP_LOGI(kTag, "INJECT: ack-all (chunk advance)");
      }
    } else if (c == 'v' || c == 'V') {
      // Live RSSI samples: peer TX present => floor jumps ~30+ dB even
      // if CFO/sync make the packet undecodable; floor unchanged => the
      // RF path itself is dead.
      if (g_radio) {
        for (int i = 0; i < 10; ++i) {
          ESP_LOGI(kTag, "RSSI[%d]=%.1f freqerr=%.1f", i,
                   (double)g_radio->Rssi(), (double)g_radio->FreqError());
          vTaskDelay(pdMS_TO_TICKS(120));
        }
      }
    } else if (c == 'd' || c == 'D') {
      if (g_radio) {
        g_radio->Init(tether::m5::Preset::Default());
        g_radio->SetChannel(0);
        ESP_LOGI(kTag, "RADIOCFG: tether default (SF11 BW125 CR48 syncF3 902.3)");
      }
    } else if (c == 'r' || c == 'R') {
      ESP_LOGI(kTag, "INJECT: PTT release");
      g_ptt->OnButton({tether::m5::Button::kPtt, tether::m5::Event::kRelease});
      inject_release_at = 0;
    }
    if (inject_release_at &&
        (uint32_t)(xTaskGetTickCount() * portTICK_PERIOD_MS) >= inject_release_at) {
      inject_release_at = 0;
      ESP_LOGI(kTag, "INJECT: auto-release");
      g_ptt->OnButton({tether::m5::Button::kPtt, tether::m5::Event::kRelease});
    }
    vTaskDelay(pdMS_TO_TICKS(50));
  }
}
