// Tests for TelemetryRadio: pass-through semantics plus what the Bus
// sees for each Send/Receive outcome.

package webui

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
)

// errBoom is the canned failure used by error-path tests.
var errBoom = errors.New("boom")

// fakeRadio is a scriptable radio.Radio stand-in.
type fakeRadio struct {
	initErr   error
	sendErr   error
	recvErr   error
	recvEnvs  []*protocolpb.Envelope
	recvIndex int
	closed    bool
	chCalls   int
}

func (f *fakeRadio) Init(_ context.Context, _ radio.Preset) error { return f.initErr }
func (f *fakeRadio) Send(_ context.Context, _ *protocolpb.Envelope) error {
	return f.sendErr
}
func (f *fakeRadio) Receive(_ context.Context) (*protocolpb.Envelope, error) {
	if f.recvIndex < len(f.recvEnvs) {
		env := f.recvEnvs[f.recvIndex]
		f.recvIndex++
		return env, nil
	}
	return nil, f.recvErr
}
func (f *fakeRadio) SetChannel(_ context.Context, _ radio.Channel) error {
	f.chCalls++
	return nil
}
func (f *fakeRadio) Close() error { f.closed = true; return nil }

// testEnvelope builds an envelope for traffic tests.
func testEnvelope(sender uint32, mt protocolpb.MsgType, payload int) *protocolpb.Envelope {
	return &protocolpb.Envelope{
		ProtocolVersion: 1,
		SenderId:        &protocolpb.NodeId{Value: sender},
		TargetId:        &protocolpb.NodeId{Value: 0x0002},
		ConversationId:  make([]byte, 16),
		MessageId:       42,
		SeqNum:          1,
		TotalSeqs:       3,
		MsgType:         mt,
		AudioKind:       protocolpb.AudioKind_AUDIO_KIND_MIC,
		Payload:         make([]byte, payload),
	}
}

// TestTelemetryRadio_PassThrough verifies Send/Receive/SetChannel/Close
// delegate to the wrapped radio and preserve results.
func TestTelemetryRadio_PassThrough(t *testing.T) {
	env := testEnvelope(1, protocolpb.MsgType_MSG_TYPE_DATA, 8)
	inner := &fakeRadio{recvEnvs: []*protocolpb.Envelope{env}}
	tr := NewTelemetryRadio(inner, NewBus(0, 0))

	if err := tr.Init(context.Background(), radio.Preset{}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := tr.Send(context.Background(), env); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := tr.Receive(context.Background())
	if err != nil || got != env {
		t.Fatalf("Receive: got %v, %v", got, err)
	}
	if err := tr.SetChannel(context.Background(), radio.Channel{}); err != nil {
		t.Fatalf("SetChannel: %v", err)
	}
	if err := tr.Close(); err != nil || !inner.closed {
		t.Fatalf("Close: %v closed=%v", err, inner.closed)
	}
}

// TestTelemetryRadio_TrafficLogged verifies tx and rx rows reach the
// bus, and rx from the handheld updates the M5 indicator.
func TestTelemetryRadio_TrafficLogged(t *testing.T) {
	bus := NewBus(0, 0)
	env := testEnvelope(0x0001, protocolpb.MsgType_MSG_TYPE_DATA, 221)
	inner := &fakeRadio{recvEnvs: []*protocolpb.Envelope{env}}
	tr := NewTelemetryRadio(inner, bus)

	if err := tr.Send(context.Background(), env); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if _, err := tr.Receive(context.Background()); err != nil {
		t.Fatalf("Receive: %v", err)
	}

	s := bus.Snapshot()
	if len(s.Traffic) != 2 {
		t.Fatalf("traffic rows: want 2, got %d", len(s.Traffic))
	}
	tx, rx := s.Traffic[0], s.Traffic[1]
	if tx.Dir != "tx" || rx.Dir != "rx" {
		t.Errorf("dirs: %q %q", tx.Dir, rx.Dir)
	}
	if !tx.OK || !rx.OK {
		t.Error("rows should be OK")
	}
	if rx.MsgType != "MSG_TYPE_DATA" || rx.Bytes != 221 || rx.MessageID != 42 {
		t.Errorf("rx row: %+v", rx)
	}
	if rx.AudioKind != "AUDIO_KIND_MIC" {
		t.Errorf("audio kind: %q", rx.AudioKind)
	}
	if s.M5.EnvelopesRecv != 1 || s.M5.LastSenderID != 0x0001 {
		t.Errorf("m5 state: %+v", s.M5)
	}
	if s.Bridge.FramesSent != 1 || s.Bridge.FramesRecv != 1 {
		t.Errorf("bridge counters: %+v", s.Bridge)
	}
}

// TestTelemetryRadio_SendError verifies failures are recorded on both
// the bridge counters and the traffic row (OK=false + err).
func TestTelemetryRadio_SendError(t *testing.T) {
	bus := NewBus(0, 0)
	inner := &fakeRadio{sendErr: errBoom}
	tr := NewTelemetryRadio(inner, bus)

	err := tr.Send(context.Background(), testEnvelope(2, protocolpb.MsgType_MSG_TYPE_DATA, 4))
	if !errors.Is(err, errBoom) {
		t.Fatalf("want errBoom, got %v", err)
	}
	s := bus.Snapshot()
	if s.Bridge.SendErrors != 1 || s.Bridge.LastError == "" {
		t.Errorf("bridge: %+v", s.Bridge)
	}
	row := s.Traffic[0]
	if row.OK || row.Err != "boom" {
		t.Errorf("traffic row: %+v", row)
	}
}

// TestTelemetryRadio_ReceiveEOFIsNotAnError verifies the benign
// EOF/cancel paths do not count as bridge errors.
func TestTelemetryRadio_ReceiveEOFIsNotAnError(t *testing.T) {
	bus := NewBus(0, 0)
	inner := &fakeRadio{recvErr: io.EOF}
	tr := NewTelemetryRadio(inner, bus)

	if _, err := tr.Receive(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
	s := bus.Snapshot()
	if s.Bridge.ReceiveErrors != 0 {
		t.Errorf("EOF counted as error: %+v", s.Bridge)
	}

	// A real failure does count.
	inner.recvErr = errBoom
	if _, err := tr.Receive(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if s2 := bus.Snapshot(); s2.Bridge.ReceiveErrors != 1 {
		t.Errorf("bridge error not counted: %+v", s2.Bridge)
	}
}

// TestTelemetryRadio_NilBus verifies the wrapper is a transparent
// pass-through when no bus is configured.
func TestTelemetryRadio_NilBus(t *testing.T) {
	env := testEnvelope(1, protocolpb.MsgType_MSG_TYPE_DATA, 1)
	inner := &fakeRadio{recvEnvs: []*protocolpb.Envelope{env}}
	tr := NewTelemetryRadio(inner, nil)
	if _, err := tr.Receive(context.Background()); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := tr.Send(context.Background(), env); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
