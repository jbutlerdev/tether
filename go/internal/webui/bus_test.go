// Tests for the webui Bus: ring bounds, snapshot isolation, and the
// connection-state recorders.

package webui

import (
	"testing"
	"time"
)

// TestBus_RingBounds verifies traffic and transcript rings drop the
// oldest entries once full and keep the newest.
func TestBus_RingBounds(t *testing.T) {
	b := NewBus(3, 2)
	for i := range uint32(5) {
		b.RecordTraffic(TrafficEntry{Dir: "tx", MessageID: i})
	}
	for i := range uint32(4) {
		b.RecordTranscript(TranscriptEntry{Text: "t", MessageID: i})
	}
	s := b.Snapshot()
	if len(s.Traffic) != 3 {
		t.Fatalf("traffic: want 3, got %d", len(s.Traffic))
	}
	if s.Traffic[0].MessageID != 2 || s.Traffic[2].MessageID != 4 {
		t.Errorf("traffic: want newest 2..4, got %d..%d",
			s.Traffic[0].MessageID, s.Traffic[2].MessageID)
	}
	if len(s.Transcripts) != 2 {
		t.Fatalf("transcripts: want 2, got %d", len(s.Transcripts))
	}
	if s.Transcripts[1].MessageID != 3 {
		t.Errorf("transcripts: newest want 3, got %d", s.Transcripts[1].MessageID)
	}
	for _, e := range s.Traffic {
		if e.Time.IsZero() {
			t.Error("traffic entry: Time not stamped")
		}
	}
}

// TestBus_SnapshotIsolation verifies mutating the bus after a
// snapshot does not alter the returned slices.
func TestBus_SnapshotIsolation(t *testing.T) {
	b := NewBus(10, 10)
	b.RecordTraffic(TrafficEntry{Dir: "tx"})
	s := b.Snapshot()
	s.Traffic[0].Dir = "mutated"
	b.RecordTranscript(TranscriptEntry{Text: "x"})

	again := b.Snapshot()
	if again.Traffic[0].Dir != "tx" {
		t.Error("snapshot slices share backing arrays with the bus")
	}
	if len(again.Transcripts) != 1 || len(s.Transcripts) != 0 {
		t.Error("snapshot count changed after write")
	}
}

// TestBus_BridgeState verifies counters, error tracking, and liveness.
func TestBus_BridgeState(t *testing.T) {
	b := NewBus(0, 0)
	b.SetBridgeConnected("/dev/ttyACM0", true)
	b.RecordBridgeSend(nil)
	b.RecordBridgeSend(nil)
	b.RecordBridgeSend(errBoom)
	b.RecordBridgeReceive(nil)
	b.RecordBridgeReceive(errBoom)

	s := b.Snapshot()
	if !s.Bridge.Connected || s.Bridge.Port != "/dev/ttyACM0" {
		t.Errorf("bridge: %+v", s.Bridge)
	}
	if s.Bridge.FramesSent != 3 || s.Bridge.SendErrors != 1 {
		t.Errorf("send counters: %+v", s.Bridge)
	}
	if s.Bridge.FramesRecv != 1 || s.Bridge.ReceiveErrors != 1 {
		t.Errorf("recv counters: %+v", s.Bridge)
	}
	if s.Bridge.LastError == "" {
		t.Error("last error not recorded")
	}
	if s.Bridge.LastFrameAt.IsZero() {
		t.Error("last frame time not stamped")
	}

	b.SetBridgeConnected("/dev/ttyACM0", false)
	if s2 := b.Snapshot(); s2.Bridge.Connected {
		t.Error("bridge still connected after disconnect")
	}
}

// TestBus_M5State verifies the handheld "last heard" indicator.
func TestBus_M5State(t *testing.T) {
	b := NewBus(0, 0)
	before := time.Now()
	b.RecordM5Envelope("MSG_TYPE_DATA", 0x0001)
	s := b.Snapshot()
	if s.M5.EnvelopesRecv != 1 {
		t.Fatalf("envelopes: %d", s.M5.EnvelopesRecv)
	}
	if s.M5.LastMsgType != "MSG_TYPE_DATA" || s.M5.LastSenderID != 1 {
		t.Errorf("m5: %+v", s.M5)
	}
	if s.M5.LastHeardAt.Before(before) {
		t.Error("last heard not stamped")
	}
}

// A bridge faulted at startup (serial open failed) must stay offline
// even though a fallback transport happily "succeeds" at sends —
// regression: console showed connected:true with no board attached.
func TestBusBridgeErrorIsSticky(t *testing.T) {
	b := NewBus(8, 8)
	b.SetBridgeConnected("/dev/ttyACM1", true)
	b.SetBridgeError("/dev/ttyACM1", "serial /dev/ttyACM1: no such file")
	b.SetBridgeConnected("/dev/ttyACM1", true) // startup re-mark must not resurrect
	b.RecordBridgeSend(nil)                    // fallback-pair success
	st := b.Snapshot()
	if st.Bridge.Connected {
		t.Error("faulted bridge re-asserted connected")
	}
	if st.Bridge.Error == "" {
		t.Error("fault reason missing")
	}
	if st.Bridge.Port != "/dev/ttyACM1" {
		t.Errorf("port lost: %q", st.Bridge.Port)
	}
}

func TestBusSetNodesRoundTrip(t *testing.T) {
	b := NewBus(4, 4)
	b.SetNodes([]Node{{Name: "RAK bridge", Kind: "base", Lat: 41.87, Lon: -87.64}})
	b.SetNodes([]Node{{Name: "LilyGo", Kind: "handheld", Lat: 1, Lon: 2},
		{Name: "base", Kind: "base", Lat: 3, Lon: 4}})
	st := b.Snapshot()
	if len(st.Nodes) != 2 {
		t.Fatalf("nodes = %d, want 2 (replace semantics)", len(st.Nodes))
	}
	if st.Nodes[0].Name != "LilyGo" || st.Nodes[0].Kind != "handheld" {
		t.Errorf("node0 = %+v", st.Nodes[0])
	}
	// Snapshot must be a copy: mutating it must not corrupt the bus.
	st.Nodes[0].Lat = 999
	if b.Snapshot().Nodes[0].Lat == 999 {
		t.Error("Snapshot leaked the internal nodes slice")
	}
}

func TestBusSetBridgeHeartbeat(t *testing.T) {
	b := NewBus(0, 0)
	t1 := time.Now()
	b.SetBridgeHeartbeat(t1)
	if !b.Snapshot().Bridge.LastFrameAt.Equal(t1) {
		t.Fatalf("heartbeat not recorded: %v", b.Snapshot().Bridge.LastFrameAt)
	}
	b.SetBridgeHeartbeat(t1.Add(-time.Hour)) // never rewinds
	if !b.Snapshot().Bridge.LastFrameAt.Equal(t1) {
		t.Fatal("heartbeat rewound")
	}
	b.SetBridgeError("/dev/x", "boom")
	b.SetBridgeHeartbeat(time.Now()) // faulted: stays dead
	if b.Snapshot().Bridge.Connected {
		t.Fatal("heartbeat resurrected faulted bridge")
	}
}
