// serial_link.cpp — see serial_link.h. See plan.md §3.3.

#include <Arduino.h>
#include "serial_link.h"

extern "C" volatile bool g_radio_ready;  // defined at bottom of file
#include <cstring>
#include <cstdio>

#include <cstring>
#include <vector>

namespace tether::bridge {

namespace {

constexpr size_t kReadChunkSize = 64;

} // namespace

void SerialLink::QueueCadResult(bool channel_busy) {
  cad_results_.push_back(channel_busy);
}

void SerialLink::QueueTxDone() { tx_done_queue_.push_back(true); }

#ifdef TETHER_WDTDBG
namespace {
void WireLog(SerialPort *sp, const char *msg) {
  Frame f{};
  f.type = FrameType::kLog;
  f.payload.assign(msg, msg + strlen(msg));
  std::vector<uint8_t> bytes = EncodeFrame(f);
  sp->Write(tether::span<const uint8_t>(bytes.data(), bytes.size()));
}
} // namespace
#endif

void SerialLink::Step() {
  // 0. Apply any parked radio reconfiguration first (see
  //    pending_config_ in the header): doing this before draining
  //    the serial port means a hang here never strands frames that
  //    already arrived.
  if (pending_config_) {
    pending_config_ = false;
#ifdef TETHER_WDTDBG
    WireLog(serial_.get(), "p0 cfg>");
#endif
    radio_->Init(pending_preset_);
    if (pending_freq_) {
      radio_->SetFrequencyHz(pending_freq_hz_);
    }
#ifdef TETHER_WDTDBG
    WireLog(serial_.get(), "<cfg ok");
#endif
  }
  if (pending_channel_) {
    pending_channel_ = false;
#ifdef TETHER_WDTDBG
    WireLog(serial_.get(), "p0 ch>");
#endif
    radio_->SetChannel(pending_ch_);
#ifdef TETHER_WDTDBG
    WireLog(serial_.get(), "<ch ok");
#endif
  }

  // 1. Drain the serial port into the FrameDecoder.
  uint8_t buf[kReadChunkSize];
  while (serial_->Available() > 0) {
    const size_t n = serial_->Read(buf, kReadChunkSize);
    if (n == 0) {
      break;
    }
#ifdef TETHER_WDTDBG
    {
      char m[40];
      snprintf(m, sizeof m, "read %u (avail %u)", (unsigned)n,
               (unsigned)serial_->Available());
      WireLog(serial_.get(), m);
    }
#endif
    decoder_.Feed(tether::span<const uint8_t>(buf, n));
    Serial.printf("[BR] rd %u %02x %02x %02x %02x\n", (unsigned)n, buf[0],
                  buf[1], n > 2 ? buf[2] : 0, n > 3 ? buf[3] : 0);
  }

  // 2. Pull any complete frames out of the decoder and handle them.
  while (auto frame = decoder_.Next()) {
#ifdef TETHER_WDTDBG
    {
      char m[40];
      snprintf(m, sizeof m, "frame 0x%02x len %u",
               (unsigned)frame->type, (unsigned)frame->payload.size());
      WireLog(serial_.get(), m);
    }
#endif
    HandleSerialFrame(*frame);
  }

  // 3. Try one LoRa RX. On real hardware this would block up to
  //    rx_timeout_ms_; in the test build MockRadioBackend respects
  //    the timeout and returns std::nullopt.
#ifndef TETHER_SKIP_RADIO
#ifdef TETHER_WDTDBG
  WireLog(serial_.get(), "p3 rx>");
#endif
  TryReceiveOnce();
#ifdef TETHER_WDTDBG
  WireLog(serial_.get(), "<rx ok");
#endif
#endif

  // 4. Drain pending CAD / TX results to the serial port.
  DrainPendingOutgoing();
}

bool SerialLink::HandleSerialFrame(const Frame &f) {
  switch (f.type) {
  case FrameType::kSetChannel: {
    // Switch the LoRa channel. Payload = 1 byte: the US915 channel
    // index (0..63). The Go side used to silently no-op SetChannel;
    // now the frequency actually changes on the bridge.
    if (f.payload.size() < 1) {
      return false;
    }
    pending_ch_ = f.payload[0];
    pending_channel_ = true;
    return true;
  }

  case FrameType::kSetConfig: {
    // Payload: [sf:1][bw:1][cr:1][power:int8][sync:1]
    //   sf: 7..12, bw: 0=125, 1=250, 2=500 kHz,
    //   cr: 5..8 (4/5..4/8), power: -9..+22 dBm, sync: any.
    if (f.payload.size() < 5) {
      return false;
    }
    Preset p{};
    const uint8_t sf = f.payload[0];
    switch (sf) {
    case 7:
      p.spread_factor = SpreadFactor::kSF7;
      break;
    case 8:
      p.spread_factor = SpreadFactor::kSF8;
      break;
    case 9:
      p.spread_factor = SpreadFactor::kSF9;
      break;
    case 10:
      p.spread_factor = SpreadFactor::kSF10;
      break;
    case 11:
      p.spread_factor = SpreadFactor::kSF11;
      break;
    case 12:
      p.spread_factor = SpreadFactor::kSF12;
      break;
    default:
      return false;
    }
    switch (f.payload[1]) {
    case 0:
      p.bandwidth_hz = BandwidthHz::k125kHz;
      break;
    case 1:
      p.bandwidth_hz = BandwidthHz::k250kHz;
      break;
    case 2:
      p.bandwidth_hz = BandwidthHz::k500kHz;
      break;
    default:
      return false;
    }
    const uint8_t cr = f.payload[2];
    if (cr < 5 || cr > 8) {
      return false;
    }
    p.coding_rate = static_cast<CodingRate>(cr);
    p.tx_power_dbm = static_cast<int8_t>(f.payload[3]);
    p.sync_word = f.payload[4];
    pending_preset_ = p;
    pending_config_ = true;
    // Optional uint32 LE frequency override (Hz) in payload[5..8]:
    // the bw-dependent channel table cannot express every (bw, freq)
    // pair needed for cross-board A/B (e.g. BW250 @ 902.125 to shadow
    // a Meshtastic LONG_FAST node).
    if (f.payload.size() >= 9) {
      pending_freq_hz_ = static_cast<uint32_t>(f.payload[5]) |
                         (static_cast<uint32_t>(f.payload[6]) << 8) |
                         (static_cast<uint32_t>(f.payload[7]) << 16) |
                         (static_cast<uint32_t>(f.payload[8]) << 24);
      pending_freq_ = (pending_freq_hz_ >= 150000000ULL &&
                       pending_freq_hz_ <= 960000000ULL);
    } else {
      pending_freq_ = false;
    }
    return true;
  }

  case FrameType::kAck: {
      Serial.printf("[BR] kAck rdy=%d len=%u\n", (int)g_radio_ready,
                    (unsigned)f.payload.size());
      if (!g_radio_ready) {
        return false;  // pre-init frames are dropped, not queued
      }
    // Forward to the radio as a transmit. The payload is opaque
    // to the link; the radio's driver decides what to do with
    // it (typically: an ACK frame on the LoRa side).
    radio_->Transmit(f.payload);
    // RadioLib's transmit() is synchronous on this backend, so a
    // completed call means the packet is off the air: report it.
    // (Without this the bridge never emits kTxDone — QueueTxDone
    // was previously only wired up in unit tests — and the host
    // has no TX visibility at all.)
    QueueTxDone();
    return true;
  }

  case FrameType::kTxDone:
  case FrameType::kRxPacket:
  case FrameType::kCadResult:
  case FrameType::kLog:
  case FrameType::kError:
    // These are output-only frame types; the link ignores them
    // when they appear on the input.
    return false;
  }
  return false;
}

void SerialLink::TryReceiveOnce() {
  // The SX1262 is not powered/configured until deferred init completes.
  // Polling it before begin() pushes hundreds of garbage SPI
  // transactions into a chip that has not run SetPacketType yet —
  // begin() then "succeeds" but every later command dies with
  // RADIOLIB_ERR_SPI_CMD_FAILED. Gate all radio use on readiness.
  if (!g_radio_ready) {
    return;
  }
  auto rx = radio_->ReceiveBlocking(rx_timeout_ms_);
  if (!rx.has_value()) {
    return;
  }
  Frame f{};
  f.type = FrameType::kRxPacket;
  f.payload = std::move(*rx);
  std::vector<uint8_t> bytes = EncodeFrame(f);
  serial_->Write(tether::span<const uint8_t>(bytes.data(), bytes.size()));
}

void SerialLink::DrainPendingOutgoing() {
  if (!cad_results_.empty()) {
    const bool busy = cad_results_.front();
    cad_results_.pop_front();
    Frame f{};
    f.type = FrameType::kCadResult;
    f.payload = std::vector<uint8_t>{static_cast<uint8_t>(busy ? 0x01 : 0x00)};
    std::vector<uint8_t> bytes = EncodeFrame(f);
    serial_->Write(tether::span<const uint8_t>(bytes.data(), bytes.size()));
  }
  if (!tx_done_queue_.empty()) {
    tx_done_queue_.pop_front();
    Frame f{};
    f.type = FrameType::kTxDone;
    f.payload.clear();
    std::vector<uint8_t> bytes = EncodeFrame(f);
    serial_->Write(tether::span<const uint8_t>(bytes.data(), bytes.size()));
  }
}

} // namespace tether::bridge

// Radio-readiness gate (C linkage so the C sketch files can reach it):
// the mock backend (host tests) needs no bring-up, so the flag
// defaults true; firmware clears it at the top of setup() and sets it
// once Configure()/begin() completes.
extern "C" volatile bool g_radio_ready = true;
