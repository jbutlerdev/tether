// buttons.cpp — implementation of tether::m5::Buttons.
//
// The state machine debounces a raw GPIO input and fires semantic
// events. On real hardware the GPIO ISR (or the GPIO task that polls
// the pins) writes to `raw_pressed`; on host tests the
// SimulatePressForTest / SimulateReleaseForTest hooks do the same.
//
// Long-press fires only once per press, while the button is still
// held. The matching kRelease event is suppressed when a long-press
// has fired.
//
// The M5 has 2 physical buttons (see buttons.h). The third M5
// "control" is a GPS toggle switch and is exposed as a digital
// input on a separate pin (board.h::kPinGpsSwitch), not as a
// button.

#include "buttons.h"

#include <cstring>

#ifdef TETHER_M5_HOST_TEST
#include "freertos_shim.h"
#else
#include "board.h"
#include "driver/gpio.h"
#include "esp_log.h"
#endif

namespace tether::m5 {

namespace {
constexpr char kTag[] = "tether.buttons";

// FreeRTOS task that calls Tick(period_ms) repeatedly.
void DebounceTaskEntry(void *arg) {
  auto *self = static_cast<Buttons *>(arg);
  constexpr uint32_t kPeriod = 10;
  while (self->IsDebounceTaskRunningForTask()) {
#ifndef TETHER_M5_HOST_TEST
    self->PollHardwareGpios();
#endif
    self->Tick(kPeriod);
    vTaskDelay(pdMS_TO_TICKS(kPeriod));
  }
  vTaskDelete(nullptr);
}
} // namespace

Buttons::~Buttons() { StopDebounceTask(); }

bool Buttons::Init(EventHandler handler) {
  if (!handler)
    return false;
  handler_ = std::move(handler);
  for (auto &p : state_) {
    p = PinState{};
  }
  now_ms_ = 0;
#ifndef TETHER_M5_HOST_TEST
  // Hardware build: configure the two button GPIOs (from board.h) as
  // inputs with internal pull-ups and start the polling/debounce
  // task. On the T3-S3 MVSR, kPinButtonPtt is the BOOT button
  // (GPIO 0) repurposed as PTT; kPinButtonMenu is the optional
  // external menu button (GPIO 4). Host tests drive Tick() directly
  // and use SimulatePress/ReleaseForTest, so neither runs there.
  const gpio_num_t pins[kButtonCount] = {tether::m5::board::kPinButtonPtt,
                                         tether::m5::board::kPinButtonMenu};
  for (size_t i = 0; i < kButtonCount; ++i) {
    if (pins[i] == GPIO_NUM_NC)
      continue;
    gpio_reset_pin(pins[i]);
    gpio_config_t cfg = {};
    cfg.pin_bit_mask = 1ULL << static_cast<int>(pins[i]);
    cfg.mode = GPIO_MODE_INPUT;
    cfg.pull_up_en = GPIO_PULLUP_ENABLE;
    cfg.pull_down_en = GPIO_PULLDOWN_DISABLE;
    cfg.intr_type = GPIO_INTR_DISABLE; // polled at 10 ms by the debounce task
    if (gpio_config(&cfg) != ESP_OK) {
      ESP_LOGE(kTag, "gpio_config failed for button %d (GPIO %d)",
               static_cast<int>(i), static_cast<int>(pins[i]));
      return false;
    }
  }
  if (!StartDebounceTask(10)) {
    ESP_LOGE(kTag, "debounce task start failed");
    return false;
  }
  ESP_LOGI(kTag, "buttons: PTT=GPIO%d menu=GPIO%d (active-low, polled 10 ms)",
           static_cast<int>(tether::m5::board::kPinButtonPtt),
           static_cast<int>(tether::m5::board::kPinButtonMenu));
#endif
  return true;
}

#ifndef TETHER_M5_HOST_TEST
// Poll the button GPIOs into the raw state. Active-low: the line is
// low while the button is held (internal pull-up otherwise). Kept
// deliberately dumb — edge detection, debounce, and long-press all
// live in Tick(). The host-test build compiles this out entirely.
void Buttons::PollHardwareGpios() {
  const gpio_num_t pins[kButtonCount] = {tether::m5::board::kPinButtonPtt,
                                         tether::m5::board::kPinButtonMenu};
  for (size_t i = 0; i < kButtonCount; ++i) {
    if (pins[i] == GPIO_NUM_NC)
      continue;
    const bool pressed = (gpio_get_level(pins[i]) == 0);
    if (state_[i].raw_pressed != pressed) {
      state_[i].raw_pressed = pressed;
      state_[i].last_raw_change_at_ms = now_ms_;
      state_[i].pending_change = true;
    }
  }
}
#endif

void Buttons::SimulatePressForTest(Button b) {
  size_t i = static_cast<size_t>(b);
  if (i >= kButtonCount)
    return;
  if (state_[i].raw_pressed != true) {
    state_[i].raw_pressed = true;
    state_[i].last_raw_change_at_ms = now_ms_;
    state_[i].pending_change = true;
  }
}

void Buttons::SimulateReleaseForTest(Button b) {
  size_t i = static_cast<size_t>(b);
  if (i >= kButtonCount)
    return;
  if (state_[i].raw_pressed != false) {
    state_[i].raw_pressed = false;
    state_[i].last_raw_change_at_ms = now_ms_;
    state_[i].pending_change = true;
  }
}

void Buttons::Tick(uint32_t elapsed_ms) {
  now_ms_ += elapsed_ms;
  for (size_t i = 0; i < kButtonCount; ++i) {
    auto &s = state_[i];
    if (s.raw_pressed != s.debounced_pressed) {
      // Pending change; check if it's settled.
      if (!s.pending_change) {
        // Internal mismatch (shouldn't happen) — settle immediately.
        s.debounced_pressed = s.raw_pressed;
      } else if ((now_ms_ - s.last_raw_change_at_ms) >= debounce_ms_) {
        // Settled.
        s.debounced_pressed = s.raw_pressed;
        s.pending_change = false;
        if (s.debounced_pressed) {
          s.press_started_at_ms = now_ms_;
          s.long_press_fired = false;
          if (handler_) {
            ButtonEvent ev{static_cast<Button>(i), Event::kPress};
            handler_(ev);
          }
        } else if (!s.long_press_fired) {
          if (handler_) {
            ButtonEvent ev{static_cast<Button>(i), Event::kRelease};
            handler_(ev);
          }
        }
      }
    } else if (s.debounced_pressed && !s.long_press_fired) {
      // Still held; check for long-press.
      uint32_t held_ms = now_ms_ - s.press_started_at_ms;
      bool should_fire_long = false;
      Event long_event = Event::kPress;
      if (i == static_cast<size_t>(Button::kPtt) && held_ms >= long_ptt_ms_) {
        should_fire_long = true;
        long_event = Event::kLongPressPtt;
      } else if (i == static_cast<size_t>(Button::kMenu) &&
                 held_ms >= long_next_ms_) {
        should_fire_long = true;
        long_event = Event::kLongPressMenu;
      }
      if (should_fire_long) {
        s.long_press_fired = true;
        if (handler_) {
          ButtonEvent ev{static_cast<Button>(i), long_event};
          handler_(ev);
        }
      }
    }
  }
}

bool Buttons::StartDebounceTask(uint32_t period_ms) {
  (void)period_ms;
  if (task_running_)
    return true;
  task_running_ = true;
  BaseType_t rc = xTaskCreate(DebounceTaskEntry, "buttons_debounce", 2048, this,
                              5, &task_handle_);
  if (rc != pdPASS) {
    task_running_ = false;
    return false;
  }
  return true;
}

void Buttons::StopDebounceTask() {
  if (!task_running_)
    return;
  task_running_ = false;
  // The task self-deletes when it sees task_running_ = false.
  task_handle_ = nullptr;
}

} // namespace tether::m5
