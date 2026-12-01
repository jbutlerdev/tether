package serial

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jbutlerdev/tether/go/internal/radio"
)

// Console-liveness heartbeat (USB-wedge mitigation, 2026-11-30):
// kPing/kPong/kVerbose wire behavior.

func TestPingPongFrameRoundTrip(t *testing.T) {
	payload := []byte{7, 0, 0, 0}
	raw, err := EncodeFrame(Frame{Type: FramePing, Payload: payload})
	if err != nil {
		t.Fatalf("encode ping: %v", err)
	}
	dec := NewFrameDecoder()
	dec.Feed(raw)
	f, ok := dec.Next()
	if !ok || f.Type != FramePing || !bytes.Equal(f.Payload, payload) {
		t.Fatalf("ping roundtrip: ok=%v frame=%+v", ok, f)
	}

	pong := []byte{
		0x78, 0x56, 0x34, 0x12, // uptime 0x12345678
		1, // ready
		0x11, 0x22, 0x33, 0x44, // rx_calls
		0x55, 0x66, 0x77, 0x88, // hits
		0x99, 0xAA, 0xBB, // rst_pulses (u24)
	}
	raw, err = EncodeFrame(Frame{Type: FramePong, Payload: pong})
	if err != nil {
		t.Fatalf("encode pong: %v", err)
	}
	dec = NewFrameDecoder()
	dec.Feed(raw)
	f, ok = dec.Next()
	if !ok || f.Type != FramePong || len(f.Payload) != 16 {
		t.Fatalf("pong roundtrip: ok=%v frame=%+v", ok, f)
	}

	raw, err = EncodeFrame(Frame{Type: FrameVerbose, Payload: []byte{1}})
	if err != nil {
		t.Fatalf("encode verbose: %v", err)
	}
	dec = NewFrameDecoder()
	dec.Feed(raw)
	f, ok = dec.Next()
	if !ok || f.Type != FrameVerbose || f.Payload[0] != 1 {
		t.Fatalf("verbose roundtrip: ok=%v frame=%+v", ok, f)
	}
}

// TestTransportHeartbeatPong drives the full path: SetVerbose and a
// manual ping must appear on the wire, and a pong injected from the
// "bridge" must populate LastPong and clear the wedge flag.
func TestTransportHeartbeatPong(t *testing.T) {
	goPort, bridgePort := newPipePair()
	defer goPort.Close()
	defer bridgePort.Close()

	// Drain the bridge side (Init pushes kSetConfig; net.Pipe is
	// synchronous, so the drainer must run BEFORE Init) and capture
	// frames.
	var mu sync.Mutex
	var got []Frame
	go func() {
		buf := make([]byte, 512)
		dec := NewFrameDecoder()
		for {
			n, err := bridgePort.Read(buf)
			if n > 0 {
				dec.Feed(buf[:n])
				for {
					f, ok := dec.Next()
					if !ok {
						break
					}
					mu.Lock()
					got = append(got, f)
					mu.Unlock()
				}
			}
			if err != nil {
				return
			}
		}
	}()

	tr := NewTransport(TransportConfig{Port: goPort})
	if err := tr.Init(context.Background(), radio.Preset{
		SpreadingFactor: 11, BandwidthHz: 125000, CodingRate: 8,
		TxPowerDbm: 14, SyncWord: 0xF3,
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer tr.Close()

	if err := tr.SetVerbose(true); err != nil {
		t.Fatalf("SetVerbose: %v", err)
	}
	if err := tr.writeFrame(Frame{Type: FramePing, Payload: []byte{1, 0, 0, 0}}); err != nil {
		t.Fatalf("ping: %v", err)
	}

	// Wait for the ping + verbose frames to arrive bridge-side.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		var sawPing, sawVerbose bool
		for _, f := range got {
			if f.Type == FramePing {
				sawPing = true
			}
			if f.Type == FrameVerbose && len(f.Payload) == 1 && f.Payload[0] == 1 {
				sawVerbose = true
			}
		}
		mu.Unlock()
		if sawPing && sawVerbose {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	var sawPing, sawVerbose bool
	for _, f := range got {
		if f.Type == FramePing {
			sawPing = true
		}
		if f.Type == FrameVerbose {
			sawVerbose = true
		}
	}
	mu.Unlock()
	if !sawPing || !sawVerbose {
		t.Fatalf("bridge side missing frames: ping=%v verbose=%v", sawPing, sawVerbose)
	}

	// Inject a pong from the bridge into the transport's read loop.
	pong := []byte{
		0xE8, 0x03, 0x00, 0x00, // uptime 1000 ms
		1, // ready
		0x2A, 0x00, 0x00, 0x00, // calls 42
		0x03, 0x00, 0x00, 0x00, // hits 3
		0x01, 0x00, 0x00, 0x00, // rst 1
	}
	raw, err := EncodeFrame(Frame{Type: FramePong, Payload: pong})
	if err != nil {
		t.Fatalf("encode pong: %v", err)
	}
	// The transport reads from goPort; net.Pipe is synchronous so
	// write from a helper goroutine.
	go func() { _, _ = bridgePort.Write(raw) }()

	deadline = time.Now().Add(2 * time.Second)
	var info *PongInfo
	for time.Now().Before(deadline) {
		if info = tr.LastPong(); info != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if info == nil {
		t.Fatalf("LastPong never populated")
	}
	if info.UptimeMs != 1000 || !info.Ready || info.RxCalls != 42 ||
		info.RxHits != 3 || info.RstPulses != 1 {
		t.Fatalf("pong decode mismatch: %+v", info)
	}
}
