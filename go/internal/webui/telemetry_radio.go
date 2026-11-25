// telemetry_radio.go — radio.Radio wrapper that publishes traffic and
// connection telemetry into a Bus.
//
// The daemon's bridge transport is wrapped in a TelemetryRadio at
// NewDaemon time (when the web console is enabled), so every Send and
// Receive on the single shared radio path is logged without the data
// plane needing to know about the console.

package webui

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"time"

	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
)

// TelemetryRadio decorates a radio.Radio with Bus instrumentation.
// It is a pass-through: it never mutates envelopes and never blocks
// longer than the wrapped radio.
type TelemetryRadio struct {
	inner radio.Radio
	bus   *Bus
}

// NewTelemetryRadio wraps inner with Bus telemetry. inner must not be
// nil; bus may be nil (in which case the wrapper is a pure pass-through).
func NewTelemetryRadio(inner radio.Radio, bus *Bus) *TelemetryRadio {
	return &TelemetryRadio{inner: inner, bus: bus}
}

// Init configures the wrapped radio and marks the bridge connected.
func (t *TelemetryRadio) Init(ctx context.Context, preset radio.Preset) error {
	err := t.inner.Init(ctx, preset)
	if t.bus != nil {
		t.bus.SetBridgeConnected("", err == nil)
	}
	return err
}

// Send hands an envelope to the bridge for LoRa transmission and
// records the attempt (direction, type, size, result).
func (t *TelemetryRadio) Send(ctx context.Context, env *protocolpb.Envelope) error {
	err := t.inner.Send(ctx, env)
	if t.bus != nil {
		t.bus.RecordBridgeSend(err)
		t.bus.RecordTraffic(trafficEntry("tx", env, err))
	}
	return err
}

// Receive blocks for the next inbound envelope and records it. En-
// velopes whose sender is the handheld (not the bridge's own frames)
// additionally update the M5 "last heard" indicator. Errors other
// than context cancellation / EOF are recorded as bridge receive
// errors.
func (t *TelemetryRadio) Receive(ctx context.Context) (*protocolpb.Envelope, error) {
	env, err := t.inner.Receive(ctx)
	if t.bus != nil {
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
			t.bus.RecordBridgeReceive(err)
		} else if err == nil {
			t.bus.RecordBridgeReceive(nil)
			t.bus.RecordTraffic(trafficEntry("rx", env, nil))
			if env.GetSenderId() != nil {
				t.bus.RecordM5Envelope(msgTypeName(env), env.GetSenderId().GetValue())
			}
		}
		return env, err
	}
	return env, err
}

// SetChannel switches the wrapped radio's US915 channel.
func (t *TelemetryRadio) SetChannel(ctx context.Context, ch radio.Channel) error {
	return t.inner.SetChannel(ctx, ch)
}

// Close releases the wrapped radio and marks the bridge disconnected.
func (t *TelemetryRadio) Close() error {
	err := t.inner.Close()
	if t.bus != nil {
		t.bus.SetBridgeConnected("", false)
	}
	return err
}

// trafficEntry builds a TrafficEntry from an envelope + result. A nil
// envelope (receive error) yields a zero-field entry with only the
// direction and error set.
func trafficEntry(dir string, env *protocolpb.Envelope, err error) TrafficEntry {
	e := TrafficEntry{Time: time.Now(), Dir: dir, OK: err == nil}
	if err != nil {
		e.Err = err.Error()
	}
	if env == nil {
		return e
	}
	e.MsgType = msgTypeName(env)
	e.SenderID = nodeIDValue(env.GetSenderId())
	e.TargetID = nodeIDValue(env.GetTargetId())
	e.MessageID = env.GetMessageId()
	e.Seq = env.GetSeqNum()
	e.TotalSeqs = env.GetTotalSeqs()
	e.Bytes = len(env.GetPayload())
	if env.GetAudioKind() != protocolpb.AudioKind_AUDIO_KIND_UNSPECIFIED {
		e.AudioKind = env.GetAudioKind().String()
	}
	if len(env.GetConversationId()) == 16 {
		e.ConversationID = hex.EncodeToString(env.GetConversationId())
	}
	return e
}

// msgTypeName returns the enum name of the envelope's message type.
func msgTypeName(env *protocolpb.Envelope) string {
	return env.GetMsgType().String()
}

// nodeIDValue dereferences an optional NodeId to its uint32 value.
func nodeIDValue(id *protocolpb.NodeId) uint32 {
	if id == nil {
		return 0
	}
	return id.GetValue()
}
