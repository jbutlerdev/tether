// radio_task.cpp — implementation of tether::m5::RadioTask.
//
// Rewritten for v0.2.0 to use the 34-byte fixed-header wire format
// (protocol.h, research.md §8.1) instead of the placeholder 100-byte
// chunks. Outgoing packets are encoded with Protocol::Encode; incoming
// packets are decoded with Protocol::Decode; ACKs use the 28-byte
// self-describing format (§8.6).
//
// State machine (research.md §8.3):
//   IDLE → kSendingStart (3× START) → kSendingData (DATA chunks w/ ACK)
//        → kWaitingAck (per-chunk ACK window, 2 s) → kSendingData / kIdle
//
// ACK interpretation (§8.5/§8.6): the base station's ACKs are
// CUMULATIVE — every seq < next_expected_seq is acked, and the 32-bit
// bitmap covers [next, next+31]. This mirrors Go's protocol.AckBitmap
// exactly; the old absolute-bitmap OR made every LoRa message exhaust
// its retry budget (an ACK for chunk 0 arrives as next=1, bitmap=0).
//
// Inbound: START/DATA/END fragments are reassembled per
// (conversation_id, message_id), deduplicated per seq_num, and ACKed
// cumulatively on every arrival so the base station's Sender can
// advance (research.md §8.5). Complete messages are handed to the
// registered incoming handler; single-envelope messages (TTS_END,
// UI_UPDATE) are delivered immediately and ACKed.
//
// The chunk size is kMaxPayloadSize (221 bytes = 255 FIFO − 34 header).

#include "radio_task.h"

#include <algorithm>
#include <cstring>

#ifdef TETHER_M5_HOST_TEST
#include "freertos_shim.h"
#else
#include "esp_log.h"
#endif

#include "protocol.h"

namespace tether::m5 {

namespace {
constexpr char kTag[] = "tether.radio";
constexpr int kMaxRetransmits = 15;
constexpr int kStartRepeats = 3;
constexpr int kEndRepeats = 2;
// kStepPeriodMs is the task loop period (see RadioTaskEntry in
// main.cpp: Step() + vTaskDelay(10)). ACK deadlines are counted in
// steps so host tests are deterministic and on-target behavior tracks
// wall clock to within one loop period.
constexpr uint32_t kStepPeriodMs = 10;
} // namespace

RadioTask::RadioTask(LoraRadio &radio, uint16_t sender_id, uint16_t target_id,
                     uint32_t ack_timeout_ms)
    : radio_(radio), sender_id_(sender_id), target_id_(target_id) {
  // At least one step between transmissions.
  ack_wait_ticks_ = ack_timeout_ms / kStepPeriodMs;
  if (ack_wait_ticks_ < 1)
    ack_wait_ticks_ = 1;
}

uint32_t RadioTask::Enqueue(const uint8_t conversation_id[kConvIDSize],
                            std::vector<uint8_t> payload) {
  RadioMessage m{next_msg_id_++, {}, std::move(payload)};
  std::memcpy(m.conversation_id, conversation_id, kConvIDSize);
  outbox_.push(std::move(m));
  return m.msg_id;
}

void RadioTask::InjectRxForTest(std::vector<uint8_t> raw) {
  rx_queue_.push(std::move(raw));
}

void RadioTask::InjectAckForTest(uint32_t msg_id, uint32_t bitmap,
                                 uint16_t next_expected_seq) {
  // Build a 28-byte ACK payload for the test. Copy the
  // conversation_id from the current message or the outbox front.
  Ack ack{};
  ack.message_id = msg_id;
  ack.next_expected_seq = next_expected_seq;
  ack.ack_bitmap_lo = static_cast<uint16_t>(bitmap & 0xFFFF);
  ack.ack_bitmap_hi = static_cast<uint16_t>((bitmap >> 16) & 0xFFFF);
  if (state_ == RadioState::kSendingData ||
      state_ == RadioState::kSendingStart ||
      state_ == RadioState::kWaitingAck) {
    std::memcpy(ack.conversation_id, current_msg_.conversation_id, kConvIDSize);
  } else if (!outbox_.empty()) {
    std::memcpy(ack.conversation_id, outbox_.front().conversation_id,
                kConvIDSize);
  }
  HandleAck(ack);
}

void RadioTask::StartSending() {
  if (outbox_.empty())
    return;
  current_msg_ = std::move(outbox_.front());
  outbox_.pop();
  current_chunks_total_ =
      (current_msg_.payload.size() + kMaxPayloadSize - 1) / kMaxPayloadSize;
  if (current_chunks_total_ == 0)
    current_chunks_total_ = 1; // empty payload still sends 1 chunk
  current_chunks_acked_ = 0;
  next_expected_ = 0;
  acked_bitmap_ = 0;
  retransmits_left_ = kMaxRetransmits;
  retr_chunk_ = -1;
  start_repeats_remaining_ = kStartRepeats;
  pending_chunk_ = -1;
  state_ = RadioState::kSendingStart;
}

void RadioTask::TransmitPacket(const Header &hdr,
                               std::span<const uint8_t> payload) {
  uint8_t buf[kHeaderSize + kMaxPayloadSize];
  std::size_t n = Protocol::Encode(hdr, payload, buf);
  if (n == 0) {
#ifdef TETHER_M5_HOST_TEST
#else
    ESP_LOGE(kTag, "Encode failed");
#endif
    return;
  }
  radio_.Transmit(std::span<const uint8_t>(buf, n));
  pkts_sent_++;
}

void RadioTask::SendStartPacket() {
  Header hdr{};
  hdr.target_id = target_id_;
  hdr.sender_id = sender_id_;
  std::memcpy(hdr.conversation_id, current_msg_.conversation_id, kConvIDSize);
  hdr.message_id = current_msg_.msg_id;
  hdr.seq_num = 0;
  hdr.total_seqs = static_cast<uint16_t>(current_chunks_total_);
  hdr.msg_type = MsgType::kStart;
  hdr.audio_kind = AudioKind::kMic;
  // START carries the total payload size as a hint (first 4 bytes of
  // the payload, LE). This lets the receiver pre-allocate.
  uint8_t size_hint[4];
  uint32_t total = static_cast<uint32_t>(current_msg_.payload.size());
  size_hint[0] = total & 0xFF;
  size_hint[1] = (total >> 8) & 0xFF;
  size_hint[2] = (total >> 16) & 0xFF;
  size_hint[3] = (total >> 24) & 0xFF;
  TransmitPacket(hdr, size_hint);
  if (--start_repeats_remaining_ <= 0) {
    state_ = RadioState::kSendingData;
    pending_chunk_ = -1;
  }
}

void RadioTask::SendEndPacket() {
  Header hdr{};
  hdr.target_id = target_id_;
  hdr.sender_id = sender_id_;
  std::memcpy(hdr.conversation_id, current_msg_.conversation_id, kConvIDSize);
  hdr.message_id = current_msg_.msg_id;
  hdr.seq_num = static_cast<uint16_t>(current_chunks_total_);
  hdr.total_seqs = static_cast<uint16_t>(current_chunks_total_);
  hdr.msg_type = MsgType::kEnd;
  hdr.audio_kind = AudioKind::kMic;
  TransmitPacket(hdr, {});
}

void RadioTask::SendChunk(uint32_t idx) {
  const size_t payload_size = current_msg_.payload.size();
  if (idx >= current_chunks_total_)
    return;
  const size_t offset = static_cast<size_t>(idx) * kMaxPayloadSize;
  if (offset > payload_size)
    return; // defensive: chunk index points past the payload end
  const size_t len =
      std::min(static_cast<size_t>(kMaxPayloadSize), payload_size - offset);
  Header hdr{};
  hdr.target_id = target_id_;
  hdr.sender_id = sender_id_;
  std::memcpy(hdr.conversation_id, current_msg_.conversation_id, kConvIDSize);
  hdr.message_id = current_msg_.msg_id;
  hdr.seq_num = static_cast<uint16_t>(idx);
  hdr.total_seqs = static_cast<uint16_t>(current_chunks_total_);
  hdr.msg_type = MsgType::kData;
  hdr.audio_kind = AudioKind::kMic;
  TransmitPacket(
      hdr, std::span<const uint8_t>(current_msg_.payload.data() + offset, len));
}

int RadioTask::SendOneDataChunk() {
  // Find the lowest unacked chunk.
  for (uint32_t i = 0; i < current_chunks_total_; ++i) {
    if (!IsAcked(i)) {
      SendChunk(i);
      return static_cast<int>(i);
    }
  }
  return -1; // all chunks acked
}

bool RadioTask::IsAcked(uint32_t seq) const {
  if (seq < next_expected_)
    return true;
  const uint32_t offset = seq - next_expected_;
  if (offset >= 32)
    return false;
  return (acked_bitmap_ & (1u << offset)) != 0;
}

void RadioTask::HandleAck(const Ack &ack) {
  // Accept an ACK for the currently-sending message, or — when idle —
  // for the message at the front of the outbox (tests inject ACKs
  // before the first Step()). research.md §8.5/§8.6: ACKs are scoped
  // to a specific conversation_id + msg_id.
  const bool is_current = state_ == RadioState::kSendingData ||
                          state_ == RadioState::kSendingStart ||
                          state_ == RadioState::kWaitingAck;
  uint32_t target = current_msg_.msg_id;
  if (!is_current && !outbox_.empty()) {
    target = outbox_.front().msg_id;
  }
  if (ack.message_id != target)
    return;
  // Verify the conversation_id matches.
  const uint8_t *expected_conv = is_current ? current_msg_.conversation_id
                                            : outbox_.front().conversation_id;
  if (std::memcmp(ack.conversation_id, expected_conv, kConvIDSize) != 0)
    return;

  acks_received_++;
  if (!is_current)
    return; // nothing to advance yet

  // The ACK is a 32-bit sliding window starting at next_expected_seq
  // (research.md §8.6): every seq < ack.next_expected_seq is acked by
  // implication, and the bitmap covers [next, next+31]. Merge the
  // window into our TX-side window, rebasing if the base advanced.
  const uint32_t ack_next = ack.next_expected_seq;
  const uint32_t ack_bmp = static_cast<uint32_t>(ack.ack_bitmap_lo) |
                           (static_cast<uint32_t>(ack.ack_bitmap_hi) << 16);

  if (ack_next >= next_expected_) {
    // The receiver window moved forward: shift our bits down by the
    // delta (bits below the new base are acked by implication and can
    // be dropped), then OR in the new window.
    const uint32_t delta = ack_next - next_expected_;
    if (delta >= 32) {
      acked_bitmap_ = 0;
    } else if (delta > 0) {
      acked_bitmap_ >>= delta;
    }
    next_expected_ = ack_next;
    acked_bitmap_ |= ack_bmp;
  } else {
    // Stale ACK whose base is behind ours: rebase its bits up into
    // our window. Bits that shift past 31 are seqs we cannot represent
    // yet — they were never sent, so dropping them is safe.
    const uint32_t shift = next_expected_ - ack_next;
    if (shift < 32) {
      acked_bitmap_ |= ack_bmp << shift;
    }
  }
  // Trim bits beyond the message's chunk count (no effect on chunks
  // we actually have, but keeps the count exact).
  if (current_chunks_total_ < 32) {
    acked_bitmap_ &= (1u << current_chunks_total_) - 1u;
  }

  current_chunks_acked_ = 0;
  for (uint32_t i = 0; i < current_chunks_total_; ++i) {
    if (IsAcked(i))
      current_chunks_acked_++;
  }
  if (current_chunks_acked_ >= current_chunks_total_) {
    // All chunks acked — send END, then go idle.
    for (int i = 0; i < kEndRepeats; ++i) {
      SendEndPacket();
    }
    state_ = RadioState::kIdle;
    pending_chunk_ = -1;
    last_acked_ = true;
    last_failed_ = false;
  } else {
    // The ACK advanced the window: resume sending the next unacked
    // chunk on the next Step (an ACK arriving is proof the pending
    // chunk made it, so we don't need to keep waiting on it).
    state_ = RadioState::kSendingData;
    pending_chunk_ = -1;
  }
}

void RadioTask::PumpRx() {
  // Non-blocking read of one pending inbound packet. Runs in every
  // state: while waiting for a chunk ACK the half-duplex radio is in
  // RX between transmissions, so the base's ACK can land here.
  // Dwell most of the pump period (loop ticks every ~10 ms): a 1 ms
  // window gave the SX1262 ~10% duty cycle on receive, so multi-second
  // SF11 packets almost never landed. 8 ms keeps the state machine
  // responsive (ACK timeouts are orders of magnitude slower) while
  // listening ~80% of the time.
  if (auto raw = radio_.ReceiveBlocking(8); raw.has_value()) {
    rx_queue_.push(std::move(*raw));
  }
}

void RadioTask::HandleRxPacket(std::span<const uint8_t> raw) {
  // Verify the header CRC up front: Protocol::Decode signals failure
  // with an EMPTY payload span, which is also the legitimate payload
  // of a zero-body packet (TTS_END, START). Checking the CRC here
  // first makes Decode's empty result unambiguous.
  if (raw.size() < kHeaderSize) {
    return; // truncated
  }
  const uint16_t stored =
      static_cast<uint16_t>(raw[32]) | (static_cast<uint16_t>(raw[33]) << 8);
  if (Protocol::Crc16CCITT(raw.subspan(0, 32)) != stored) {
    return; // CRC mismatch — drop
  }
  Header hdr;
  auto payload = Protocol::Decode(raw, hdr);
  // Decode cannot fail here (the CRC was verified above); an empty
  // payload is legitimate for zero-body envelopes.
  // Ignore our own transmissions if the radio echoes them back.
  if (hdr.sender_id == sender_id_)
    return;
  if (hdr.msg_type == MsgType::kAck) {
    // It's an ACK — decode the 28-byte payload.
    Ack ack;
    if (Protocol::DecodeAck(payload, ack)) {
      HandleAck(ack);
    }
    return;
  }
  HandleInboundEnvelope(hdr, payload);
}

void RadioTask::HandleInboundEnvelope(const Header &hdr,
                                      std::span<const uint8_t> payload) {
  switch (hdr.msg_type) {
  case MsgType::kStart:
  case MsgType::kData:
  case MsgType::kEnd:
    HandleInboundData(hdr, payload);
    return;
  default:
    // Single-envelope messages (TTS_END, un-fragmented UI_UPDATE /
    // TTS_DATA). Deliver immediately and ACK so the base station's
    // Sender can retry a lost marker (research.md §8.5).
    DeliverEnvelope(hdr, payload, /*ack=*/true);
    return;
  }
}

void RadioTask::DeliverEnvelope(const Header &hdr,
                                std::span<const uint8_t> payload, bool ack) {
  if (incoming_handler_) {
    IncomingPacket pkt;
    pkt.header = hdr;
    pkt.payload.assign(payload.begin(), payload.end());
    incoming_handler_(pkt);
  }
  if (ack) {
    // seq 0 acked ⇒ next_expected=1, empty bitmap.
    EmitAck(hdr, 1, 0);
  }
}

void RadioTask::SetAckSeq(RxMessage *rx, uint32_t seq) {
  if (seq < rx->next_expected)
    return; // duplicate below the window — no-op
  const uint32_t offset = seq - rx->next_expected;
  if (offset < 32) {
    rx->bitmap |= 1u << offset;
  } else {
    // Past the window: rebase (mirrors protocol.AckBitmap.Set).
    rx->next_expected = seq - 31;
    rx->bitmap = 1u << 31;
  }
  // Advance the base over the contiguous set run from LSB —
  // cumulative semantics.
  uint32_t shift = 0;
  while (shift < 32 && (rx->bitmap & (1u << shift)) != 0) {
    ++shift;
  }
  if (shift > 0) {
    rx->next_expected += shift;
    rx->bitmap >>= shift;
  }
}

RadioTask::RxMessage *RadioTask::FindOrCreateRx(const Header &hdr) {
  for (auto &rx : rx_messages_) {
    if (rx.message_id == hdr.message_id &&
        std::memcmp(rx.conversation_id, hdr.conversation_id, kConvIDSize) ==
            0) {
      return &rx;
    }
  }
  if (rx_messages_.size() >= kMaxRxMessages) {
    // Table full — evict the oldest entry.
    rx_messages_.erase(rx_messages_.begin());
  }
  rx_messages_.emplace_back();
  RxMessage &rx = rx_messages_.back();
  std::memcpy(rx.conversation_id, hdr.conversation_id, kConvIDSize);
  rx.message_id = hdr.message_id;
  rx.msg_type = hdr.msg_type;
  rx.audio_kind = hdr.audio_kind;
  return &rx;
}

void RadioTask::RemoveRx(RxMessage *rx) {
  for (auto it = rx_messages_.begin(); it != rx_messages_.end(); ++it) {
    if (&*it == rx) {
      rx_messages_.erase(it);
      return;
    }
  }
}

void RadioTask::EmitAck(const Header &hdr, uint32_t next, uint32_t bitmap) {
  Ack ack{};
  std::memcpy(ack.conversation_id, hdr.conversation_id, kConvIDSize);
  ack.message_id = hdr.message_id;
  ack.next_expected_seq = static_cast<uint16_t>(next);
  ack.ack_bitmap_lo = static_cast<uint16_t>(bitmap & 0xFFFF);
  ack.ack_bitmap_hi = static_cast<uint16_t>((bitmap >> 16) & 0xFFFF);

  uint8_t ack_buf[kAckPayloadSize];
  if (Protocol::EncodeAck(ack, ack_buf) == 0)
    return;

  Header ah{};
  ah.target_id = hdr.sender_id; // reply to the sender
  ah.sender_id = sender_id_;
  std::memcpy(ah.conversation_id, hdr.conversation_id, kConvIDSize);
  ah.message_id = hdr.message_id;
  ah.seq_num = 0;
  ah.total_seqs = 1;
  ah.msg_type = MsgType::kAck;
  ah.audio_kind = AudioKind::kUnspecified;
  TransmitPacket(ah, ack_buf);
}

void RadioTask::HandleInboundData(const Header &hdr,
                                  std::span<const uint8_t> payload) {
  if (hdr.msg_type == MsgType::kStart) {
    // START: (re)arm the reassembly context. A duplicate START (the
    // sender repeats START 3×) just re-sets total_seqs — benign.
    if (RxMessage *rx = FindOrCreateRx(hdr); rx != nullptr) {
      if (hdr.total_seqs > 0)
        rx->total_seqs = hdr.total_seqs;
    }
    return;
  }
  if (hdr.msg_type == MsgType::kEnd) {
    RxMessage *rx = FindOrCreateRx(hdr);
    if (rx == nullptr)
      return;
    if (hdr.total_seqs > 0)
      rx->total_seqs = hdr.total_seqs;
    if (rx->next_expected < rx->total_seqs) {
      // END before all chunks arrived: still ACK what we have.
      EmitAck(hdr, rx->next_expected, rx->bitmap);
    }
    TryCompleteRx(*rx, hdr);
    return;
  }

  // DATA: dedup by seq, advance the cumulative window, ACK.
  const uint32_t seq = hdr.seq_num;
  if (seq >= (1u << 31))
    return; // guard against absurd seq values
  RxMessage *rx = FindOrCreateRx(hdr);
  if (rx == nullptr)
    return;
  if (hdr.total_seqs > 0)
    rx->total_seqs = hdr.total_seqs;
  if (rx->msg_type == MsgType::kUnspecified) {
    rx->msg_type = hdr.msg_type;
    rx->audio_kind = hdr.audio_kind;
  }
  if (rx->chunks.size() <= seq)
    rx->chunks.resize(seq + 1);
  const bool is_new = rx->chunks[seq].empty();
  if (is_new) {
    rx->chunks[seq].assign(payload.begin(), payload.end());
    SetAckSeq(rx, seq);
  }
  // Always re-emit the cumulative ACK — a duplicate DATA means the
  // base lost our previous ACK, and a fresh ACK unstalls its Sender
  // (mirrors radio.Receiver's duplicate handling).
  EmitAck(hdr, rx->next_expected, rx->bitmap);
  TryCompleteRx(*rx, hdr);
}

void RadioTask::TryCompleteRx(RxMessage &rx, const Header &hdr) {
  if (rx.total_seqs == 0)
    return;
  if (rx.chunks.size() < rx.total_seqs)
    return;
  for (uint16_t i = 0; i < rx.total_seqs; ++i) {
    if (rx.chunks[i].empty())
      return;
  }
  // All chunks present — assemble and dispatch.
  size_t total = 0;
  for (const auto &c : rx.chunks)
    total += c.size();
  std::vector<uint8_t> joined;
  joined.reserve(total);
  for (const auto &c : rx.chunks)
    joined.insert(joined.end(), c.begin(), c.end());

  IncomingPacket pkt;
  pkt.header = hdr;
  pkt.header.msg_type = rx.msg_type;
  pkt.header.audio_kind = rx.audio_kind;
  pkt.header.total_seqs = rx.total_seqs;
  pkt.payload = std::move(joined);
  RemoveRx(&rx);
  if (incoming_handler_) {
    incoming_handler_(pkt);
  }
}

bool RadioTask::Step() {
  // STATE TRACE: name every sender state change on-target (the
  // 2026-11-30 "TX call#1 then eternal silence" deadlock gave no
  // hint which state swallowed the message).
  {
    static RadioState s_last = state_;
    static int s_cnt = 0;
    if (state_ != s_last || (state_ != RadioState::kIdle && (++s_cnt % 500) == 0)) {
      ESP_LOGW("tether.rt", "STATE %d chunk=%d waits=%d retr_left=%d outbox=%d",
               (int)state_, (int)pending_chunk_, (int)wait_ticks_left_,
               (int)retransmits_left_, (int)outbox_.size());
      s_last = state_;
    }
  }
  // Pump the radio: pick up inbound packets (ACKs for our TX, or
  // downlink fragments) before deciding what to transmit.
  PumpRx();
  while (!rx_queue_.empty()) {
    auto raw = std::move(rx_queue_.front());
    rx_queue_.pop();
    HandleRxPacket(raw);
  }

  switch (state_) {
  case RadioState::kIdle:
    if (outbox_.empty())
      break;
    StartSending();
    // Send the first START immediately so a single Step() makes
    // progress (tests expect Enqueue + 1 Step -> PktsSent > 0).
    SendStartPacket();
    break;
  case RadioState::kSendingStart:
    SendStartPacket();
    break;
  case RadioState::kSendingData:
  case RadioState::kWaitingAck:
    if (state_ == RadioState::kSendingData) {
      int chunk = SendOneDataChunk();
      if (chunk < 0) {
        // All chunks acked; message complete.
        for (int i = 0; i < kEndRepeats; ++i) {
          SendEndPacket();
        }
        state_ = RadioState::kIdle;
        pending_chunk_ = -1;
        last_acked_ = true;
        last_failed_ = false;
        break;
      }
      // Chunk is on air; give the base station airtime to ACK it
      // before retransmitting (research.md §8.5: 2 s).
      pending_chunk_ = chunk;
      wait_ticks_left_ = ack_wait_ticks_;
      state_ = RadioState::kWaitingAck;
      break;
    }
    // kWaitingAck: retransmit only after the ACK deadline.
    if (wait_ticks_left_ > 0) {
      wait_ticks_left_--;
      break;
    }
    // Per-CHUNK retry budget. kMaxRetransmits used to be a
    // whole-message allowance (reset only in StartSending): a 45-chunk
    // voice take at the lab's ~50 % air loss burned the budget around
    // chunk 10 and the message was silently abandoned (bridge `hits`
    // froze at 10, no END, no transcript). Each distinct pending chunk
    // now gets its own budget; a chunk that exhausts it still fails
    // the message (bounded, no infinite retry).
    if (retr_chunk_ != pending_chunk_) {
      retr_chunk_ = pending_chunk_;
      retransmits_left_ = kMaxRetransmits;
    }
    retransmits_++;
    retransmits_left_--;
    if (retransmits_left_ < 0) {
      state_ = RadioState::kIdle;
      pending_chunk_ = -1;
      last_failed_ = true;
      last_acked_ = false;
      break;
    }
    if (pending_chunk_ >= 0) {
      // Per-CHUNK retry budget. kMaxRetransmits was previously a
      // whole-message allowance (reset only in StartSending): with a
      // 45-chunk voice take and the lab's ~50 % air loss the budget
      // died around chunk 10 and the message was silently abandoned
      // (hits froze at 10, no END, no transcript). Each chunk now
      // gets its own kMaxRetransmits; the overall message is still
      // bounded by kMaxPayloadSize*32 chunks.
      SendChunk(static_cast<uint32_t>(pending_chunk_));
    }
    wait_ticks_left_ = ack_wait_ticks_;
    break;
  case RadioState::kRxListening:
    // Reserved; the RX path is pumped above.
    break;
  }
  return state_ != RadioState::kIdle;
}

} // namespace tether::m5
