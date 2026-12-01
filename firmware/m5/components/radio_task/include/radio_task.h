// radio_task.h — Tether M5 radio task (plan.md §4.8.4).
//
// The radio task owns the LoRa state machine: it picks pending files
// from the queue, fragments them into 34-byte-header packets
// (protocol.h, research.md §8.1), sends START / DATA / END, and
// handles ACKs with the self-describing 28-byte ACK format (§8.6).
// On real hardware it runs at priority 23 on core 1; on host tests
// we expose the state machine directly.
//
// ACK semantics (research.md §8.5/§8.6, mirrored from Go's
// protocol.AckBitmap): the base station's ACKs are CUMULATIVE. An
// ACK carries a 32-bit window relative to next_expected_seq — every
// seq < next_expected_seq is acked by implication, and bitmap bit i
// (LSB = i=0) covers seq (next_expected_seq + i). This task keeps the
// same sliding window on the TX side (next_expected_ + acked_bitmap_)
// so messages longer than 32 chunks work and absolute-vs-cumulative
// ACK confusion is impossible.
//
// The task also performs inbound reassembly (mirroring Go's
// radio.Receiver): START/DATA/END fragments keyed by
// (conversation_id, message_id) are buffered, deduplicated per seq,
// and ACKed cumulatively on every DATA/END arrival. When a message
// is complete it is handed to the incoming handler with the
// reassembled payload. Single-envelope messages (TTS_END, UI_UPDATE,
// TTS_DATA without fragmentation) are delivered immediately and
// ACKed so the base station's Sender can treat them as reliable.

#pragma once

#include <cstdint>
#include <functional>
#include <queue>
#include <string>
#include <vector>

#include "lora_sx1262.h"
#include "protocol.h"

namespace tether::m5 {

// RadioMessage is a queued outbound transmission. The conversation_id
// identifies which conversation this message belongs to (research.md
// §8.1); the msg_id is assigned by Enqueue.
struct RadioMessage {
  uint32_t msg_id = 0;
  uint8_t conversation_id[kConvIDSize] = {};
  std::vector<uint8_t> payload;
};

// IncomingPacket is a decoded LoRa packet from the radio. The radio
// task decodes the 34-byte header and hands the payload + header to
// the registered handler.
struct IncomingPacket {
  Header header;
  std::vector<uint8_t> payload;
};

// IncomingHandler is called for every decoded non-ACK packet. The
// handler dispatches to conv_manager (UI_UPDATE) or the TTS playback
// path (TTS_DATA / TTS_END).
using IncomingHandler = std::function<void(const IncomingPacket &pkt)>;

enum class RadioState : uint8_t {
  kIdle = 0,
  kSendingStart = 1,
  kSendingData = 2,
  kWaitingAck = 3,
  kRxListening = 4,
};

// kDefaultAckTimeoutMs is how long the task waits for a per-chunk ACK
// before retransmitting (research.md §8.5: 2 s). On host tests the
// wait must be a few milliseconds so a tight Step() loop makes
// progress in wall-clock time.
// Bumped 2000 -> 6000 (2026-11-30). At SF11/250 a 240B chunk is on
// air ~2.2 s. With the 2 s wait the sender was TX-duty-cycled ~100%
// (2.2 s TX + 2 s wait + immediate retransmit), so a 1.3 s ACK frame
// could NEVER fit a gap: every real over-air ACK train died against
// the sender's own retransmits. A 6 s wait leaves ~4 s TX-free every
// cycle — enough for an ACK (or two) to land, matching Meshtastic's
// own airtime-aware backoff philosophy.
inline constexpr uint32_t kDefaultAckTimeoutMs =
#ifdef TETHER_M5_HOST_TEST
    4;
#else
    6000;
#endif

// kMaxRxMessages bounds the inbound reassembly table. A downlink
// burst is a handful of in-flight messages (TTS_DATA + TTS_END per
// sentence); 4 is ample and keeps the table tiny.
inline constexpr size_t kMaxRxMessages = 4;

class RadioTask {
public:
  // sender_id is this node's address (M5 = 0x0001);
  // target_id is the base station's address (0x0002).
  // ack_timeout_ms is the per-chunk ACK wait before a retransmit
  // (defaults to kDefaultAckTimeoutMs).
  RadioTask(LoraRadio &radio, uint16_t sender_id = 0x0001,
            uint16_t target_id = 0x0002,
            uint32_t ack_timeout_ms = kDefaultAckTimeoutMs);

  // Queue a new outbound message. Returns the assigned msg_id.
  uint32_t Enqueue(const uint8_t conversation_id[kConvIDSize],
                   std::vector<uint8_t> payload);

  // Set the handler for decoded incoming packets (DATA, TTS_DATA,
  // TTS_END, UI_UPDATE). ACKs are handled internally.
  void SetIncomingHandler(IncomingHandler h) {
    incoming_handler_ = std::move(h);
  }

  // Inject an inbound raw LoRa packet (used by tests to simulate a
  // packet received over LoRa). The packet is a 34-byte-header +
  // payload buffer.
  void InjectRxForTest(std::vector<uint8_t> raw);

  // Inject an ACK bitmap (used by tests to simulate the bridge
  // acknowledging chunks). The bitmap covers the current message.
  // next_expected_seq defaults to 0 (absolute bitmap); pass a
  // cumulative base to exercise the §8.6 sliding window.
  void InjectAckForTest(uint32_t msg_id, uint32_t bitmap,
                        uint16_t next_expected_seq = 0);

  // Pump the state machine one step. Returns true if the task is
  // still busy (caller should call again).
  bool Step();

  // Total packets transmitted (START + DATA + retransmits).
  uint64_t PktsSent() const { return pkts_sent_; }
  // Total ACKs received.
  uint64_t AcksReceived() const { return acks_received_; }
  // Total retransmits.
  uint64_t Retransmits() const { return retransmits_; }
  // True if the most recently completed message is fully acked.
  bool LastMessageAcked() const { return last_acked_; }
  // TestAckAll simulates a fully-acked TX window (host-side ACK
  // loopback): advances the cumulative TX window past every chunk of
  // the in-flight message so the state machine proceeds to END. Used
  // while the bridge->air ACK path is under debug.
  void TestAckAll() {
    // Host-side ACK loopback tick: advance one chunk of the window and
    // retransmit everything already sent but not yet acked, mirroring
    // the real kWaitingAck retry cadence (air loss is ~50% and real
    // ACKs never arrive until the bridge TX lock bug is fixed).
    if (next_expected_ < current_chunks_total_) ++next_expected_;
    acked_bitmap_ = 0;
    // Pace retransmits like the real 2 s ACK-timeout path (each TX is
    // ~2 s of bus at SF11/125); hammering one per tick starves the RX
    // pump and the state machine. Only the just-advanced chunk.
    if (next_expected_ > 0 && next_expected_ - 1 < current_chunks_total_) {
      SendChunk(next_expected_ - 1);
    }
  }
  // True if the most recently completed message hit the retry budget.
  bool LastMessageFailed() const { return last_failed_; }

  RadioState State() const { return state_; }
  uint32_t NextMsgId() const { return next_msg_id_; }

private:
  void StartSending();
  void SendStartPacket();
  // SendOneDataChunk transmits the lowest unacked chunk and returns
  // its index, or -1 if every chunk is acked.
  int SendOneDataChunk();
  void SendEndPacket();
  // SendChunk transmits chunk `idx` (bounds-checked). Used by both
  // SendOneDataChunk (first send) and the kWaitingAck retransmit.
  void SendChunk(uint32_t idx);
  void HandleRxPacket(std::span<const uint8_t> raw);
  void HandleAck(const Ack &ack);
  void HandleInboundEnvelope(const Header &hdr,
                             std::span<const uint8_t> payload);
  void HandleInboundData(const Header &hdr, std::span<const uint8_t> payload);
  // Deliver a single-envelope message (TTS_END / UI_UPDATE / big
  // unfragmented bodies) to the incoming handler and ACK it.
  void DeliverEnvelope(const Header &hdr, std::span<const uint8_t> payload,
                       bool ack);
  // AckWindow is the per-message inbound cumulative-ACK window.
  struct RxMessage {
    uint8_t conversation_id[kConvIDSize] = {};
    uint32_t message_id = 0;
    uint16_t total_seqs = 0;
    MsgType msg_type = MsgType::kUnspecified;
    AudioKind audio_kind = AudioKind::kUnspecified;
    uint32_t next_expected = 0; // All seqs < next_expected are acked.
    uint32_t bitmap = 0;        // Window bits relative to next_expected.
    std::vector<std::vector<uint8_t>> chunks; // payloads by seq_num
  };
  RxMessage *FindOrCreateRx(const Header &hdr);
  void RemoveRx(RxMessage *rx);
  // SetAckSeq mirrors protocol.AckBitmap.Set (cumulative window).
  void SetAckSeq(RxMessage *rx, uint32_t seq);
  // EmitAck builds and transmits a self-describing 28-byte ACK for hdr
  // reflecting the given cumulative window.
  void EmitAck(const Header &hdr, uint32_t next, uint32_t bitmap);
  void TryCompleteRx(RxMessage &rx, const Header &hdr);
  // Transmit a protocol-encoded packet on the radio.
  void TransmitPacket(const Header &hdr, std::span<const uint8_t> payload);
  // IsAcked returns true if seq is acked per the cumulative window.
  bool IsAcked(uint32_t seq) const;
  // PumpRx pulls one pending inbound packet off the radio into
  // rx_queue_ (non-blocking).
  void PumpRx();

  LoraRadio &radio_;
  uint16_t sender_id_;
  uint16_t target_id_;
  IncomingHandler incoming_handler_;

  std::queue<RadioMessage> outbox_;
  RadioMessage current_msg_;
  uint32_t current_chunks_total_ = 0;
  uint32_t current_chunks_acked_ = 0;
  // Which chunk the current retransmits_left_ budget belongs to
  // (per-chunk retry accounting; -1 = none in flight).
  int32_t retr_chunk_ = -1;
  // TX-side cumulative ACK window (research.md §8.6): every seq <
  // next_expected_ is acked by implication; acked_bitmap_ bit i covers
  // seq (next_expected_ + i).
  uint32_t next_expected_ = 0;
  uint32_t acked_bitmap_ = 0;
  int retransmits_left_ = 0;
  int start_repeats_remaining_ = 0;
  // pending_chunk_ is the chunk currently on air awaiting its ACK.
  // The ACK deadline is measured in Step() ticks (wait_ticks_left_),
  // because the task loop runs at a fixed period (10 ms on target) and
  // a tick-counted deadline keeps host tests deterministic.
  int pending_chunk_ = -1;
  uint32_t wait_ticks_left_ = 0;
  uint32_t ack_wait_ticks_ = 0; // ticks per ACK wait (computed in ctor)
  RadioState state_ = RadioState::kIdle;

  // Inbound reassembly table (bounded by kMaxRxMessages).
  std::vector<RxMessage> rx_messages_; // Ordered by arrival; front is
                                       // the oldest (eviction target).

  // Inbound queue (test-injected or radio-received).
  std::queue<std::vector<uint8_t>> rx_queue_;

  // Counters.
  uint64_t pkts_sent_ = 0;
  uint64_t acks_received_ = 0;
  uint64_t retransmits_ = 0;
  uint32_t next_msg_id_ = 1;
  bool last_acked_ = false;
  bool last_failed_ = false;
};

} // namespace tether::m5
