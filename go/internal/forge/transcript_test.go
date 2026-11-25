// Tests for the Pipeline's OnTranscript observer hook (webui
// transcription log).

package forge_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jbutlerdev/tether/go/internal/codec"
	"github.com/jbutlerdev/tether/go/internal/conv"
	"github.com/jbutlerdev/tether/go/internal/forge"
	"github.com/jbutlerdev/tether/go/internal/stt"
	"github.com/jbutlerdev/tether/go/internal/tts"
)

// newTranscriptPipeline builds a pipeline whose conv id reverse-maps
// to a pre-created forge session (same seeding as
// newPipelineHarness). When events is nil the OnTranscript hook is
// left unset (back-compat path).
func newTranscriptPipeline(t *testing.T, events *[]forge.TranscriptEvent) (
	*forge.Pipeline, *stt.Mock, *forge.MockClient, []byte,
) {
	t.Helper()
	mc := forge.NewMockClient()
	sttm := stt.NewMock()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := conv.NewMemStore()

	var hook func(forge.TranscriptEvent)
	if events != nil {
		hook = func(ev forge.TranscriptEvent) {
			*events = append(*events, ev)
		}
	}
	p := forge.NewPipeline(forge.PipelineConfig{
		Forge:        mc,
		STT:          sttm,
		TTS:          tts.NewMock(),
		Codec:        codec.NewMock(),
		Store:        store,
		Radio:        &captureRadio{},
		Logger:       logger,
		OnTranscript: hook,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	id, err := mc.CreateSession(ctx, "coder")
	if err != nil {
		t.Fatalf("harness: create session: %v", err)
	}
	convID := forge.SessionToConvID16(id)
	if _, _, err := store.Upsert(ctx, convID, conv.ConvInfo{
		Name:   "transcript-test",
		Kind:   conv.KindForge,
		Target: id,
	}); err != nil {
		t.Fatalf("harness: upsert: %v", err)
	}
	convIDBytes := make([]byte, 16)
	copy(convIDBytes, convID[:])
	return p, sttm, mc, convIDBytes
}

// TestPipeline_OnTranscript_Success verifies the observer fires once
// with the recognised text and no error on the happy path.
func TestPipeline_OnTranscript_Success(t *testing.T) {
	var events []forge.TranscriptEvent
	p, _, mc, convID := newTranscriptPipeline(t, &events)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	audio := makeAudioFrame(2 * codec.FrameSize)
	audio.ConversationID = convID
	if err := p.HandleIncomingAudio(ctx, audio); err != nil {
		t.Fatalf("HandleIncomingAudio: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("transcript events: want 1, got %d", len(events))
	}
	ev := events[0]
	if ev.Err != nil {
		t.Errorf("Err: want nil, got %v", ev.Err)
	}
	if ev.Text == "" {
		t.Error("Text: empty")
	}
	if ev.MessageID != audio.MessageID {
		t.Errorf("MessageID: want %d, got %d", audio.MessageID, ev.MessageID)
	}
	if string(ev.ConversationID) != string(convID) {
		t.Errorf("ConversationID: got %q, want %q", ev.ConversationID, convID)
	}
	if ev.Duration <= 0 {
		t.Errorf("Duration: want > 0, got %v", ev.Duration)
	}
	mc.Close()
}

// TestPipeline_OnTranscript_STTError verifies the observer also fires
// (with Err set) when the STT engine fails — the console must log the
// failed clip, not swallow it.
func TestPipeline_OnTranscript_STTError(t *testing.T) {
	var events []forge.TranscriptEvent
	p, sttm, mc, convID := newTranscriptPipeline(t, &events)
	sttm.Close() // forces the next Transcribe to return an error

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	audio := makeAudioFrame(2 * codec.FrameSize)
	audio.ConversationID = convID
	if err := p.HandleIncomingAudio(ctx, audio); err == nil {
		t.Fatal("want STT error, got nil")
	}
	if len(events) != 1 {
		t.Fatalf("transcript events: want 1, got %d", len(events))
	}
	if events[0].Err == nil {
		t.Error("want Err set on failed transcript")
	}
	mc.Close()
}

// TestPipeline_OnTranscript_NilHook verifies the pipeline is usable
// with no observer configured (zero-config back-compat).
func TestPipeline_OnTranscript_NilHook(t *testing.T) {
	p, _, mc, convID := newTranscriptPipeline(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	audio := makeAudioFrame(2 * codec.FrameSize)
	audio.ConversationID = convID
	if err := p.HandleIncomingAudio(ctx, audio); err != nil {
		t.Fatalf("HandleIncomingAudio with nil hook: %v", err)
	}
	mc.Close()
}
