// Command tetherd is the Tether base-station daemon.
//
// It wires the full data plane into one process:
//
//	bridge serial ──► radio.Receiver ──► forge.Pipeline ──► forge SSE
//	   (M5 mic)         (reassemble)        (STT → POST)
//
//	forge SSE ──► Pipeline (TTS) ──► FragmentAndSend ──► bridge serial
//	   (agent reply)   (synthesize+encode)    (LoRa TX)      (M5 speaker)
//
//	conv.Store ──► conv.Sync ──► UI_UPDATE ──► bridge serial
//	   (mutations)     (watch)     (LoRa TX)        (M5 conv list)
//
// The daemon owns a single radio.Radio (the RAK4631 bridge transport).
// Both directions time-multiplex over it; on real hardware the radio is
// half-duplex, on the loopback/test transport the directions are
// independent. All external dependencies are interfaces, so the daemon
// is unit-testable end-to-end with in-process mocks (the same mocks the
// e2e simulator uses). main() constructs the daemon with mocks; the
// real serial/STT/TTS wiring lands behind build tags when the hardware
// paths are ready (research.md §3.1, §4.3, §5.5).
//
// This binary is the production-shaped counterpart to the e2e simulator
// (go/internal/e2e): where the simulator hand-wires two loopback pairs
// to model both ends, the daemon models only the base station and lets
// a test (or a real M5) drive the other end of the bridge.
package main

import (
	"strconv"
	"path/filepath"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jbutlerdev/tether/go/internal/codec"
	"github.com/jbutlerdev/tether/go/internal/conv"
	"github.com/jbutlerdev/tether/go/internal/forge"
	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/internal/stt"
	"github.com/jbutlerdev/tether/go/internal/tts"
	"github.com/jbutlerdev/tether/go/internal/webui"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
)

// DaemonConfig configures a Daemon. All fields are required unless
// noted; main() fills in the production values, tests fill in mocks.
type DaemonConfig struct {
	// Bridge is the LoRa radio transport (the RAK4631 bridge over
	// USB-serial). The daemon owns it for the lifetime of Run.
	Bridge radio.Radio
	// Store is the conversation store. The daemon writes forge session
	// rows here (via the pipeline) and the conv.Sync watches it.
	Store conv.Store
	// Forge is the forge HTTP + SSE client.
	Forge forge.Client
	// STT is the speech-to-text engine (Parakeet via sherpa-onnx cgo
	// in production; stt.Mock in tests).
	STT stt.Transcriber
	// TTS is the text-to-speech engine (Piper subprocess in
	// production; tts.Mock in tests).
	TTS tts.Synthesizer
	// Codec is the Opus encode/decode wrapper.
	Codec codec.Opus
	// Logger is the structured logger. Defaults to slog.Default().
	Logger *slog.Logger
	// AckTimeout is the per-ACK timeout for downlink Senders
	// (research.md §8.5: 2 s). Defaults to the Sender default.
	AckTimeout time.Duration
	// MaxRetry is the per-envelope retransmit budget (research.md
	// §8.5: 5). Defaults to the Sender default.
	MaxRetry int
	// SenderID is the base-station node id (e.g. 0x0002) for
	// UI_UPDATE envelopes.
	SenderID uint32
	// TargetID is the M5 node id (0xFFFF = broadcast) for UI_UPDATEs.
	TargetID uint32
	// SerialPort is the USB-serial device behind the bridge radio
	// (display-only; shown on the web console's bridge card).
	SerialPort string
	// Meshtastic carries the [meshtastic] section (PTP-over-
	// Meshtastic mode; see docs/MESHTASTIC-PTP.md).
	Meshtastic MeshtasticConfig
	// Web configures the operator web console (link state of both
	// radios, envelope traffic, STT transcripts). The zero value
	// (empty Addr) disables the console. When enabled, the daemon
	// creates a webui.Bus, wraps the bridge radio in a
	// webui.TelemetryRadio, hooks the pipeline's OnTranscript, and
	// Run serves the console until ctx is canceled.
	Web webui.Config
}

// Daemon is the wired-up Tether base station. Construct with
// NewDaemon and call Run on a dedicated goroutine (or blocking in
// main). Run blocks until ctx is canceled.
type Daemon struct {
	cfg      DaemonConfig
	bridge   radio.Radio
	mux      *radio.Mux
	pipeline *forge.Pipeline
	sync     *conv.Sync
	store    conv.Store
	recv     *radio.Receiver
	logger   *slog.Logger
	bus      *webui.Bus
	webSrv   *webui.Server

	// msgID is the monotonic downlink (TTS) message id. Uplink
	// message ids come from the M5; conv.Sync uses its own counter.
	msgID atomic.Uint32

	// ctx/cancel own the long-lived receiver + sync goroutines.
	ctx    context.Context
	cancel context.CancelFunc
}

// NewDaemon wires the receiver, pipeline, and conv.Sync over the
// configured bridge radio. It does NOT start any goroutines — call
// Run for that.
func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	if cfg.Bridge == nil {
		return nil, errors.New("tetherd: nil bridge radio")
	}
	if cfg.Store == nil {
		return nil, errors.New("tetherd: nil store")
	}
	if cfg.Forge == nil {
		return nil, errors.New("tetherd: nil forge client")
	}
	if cfg.STT == nil || cfg.TTS == nil || cfg.Codec == nil {
		return nil, errors.New("tetherd: nil STT/TTS/codec")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	d := &Daemon{
		cfg:    cfg,
		store:  cfg.Store,
		logger: logger,
	}

	// Operator web console (optional): create the telemetry bus and
	// wrap the bridge radio so every Send/Receive on the single
	// shared radio path is published to the console. When disabled
	// the bridge is used unwrapped (zero overhead).
	bridge := cfg.Bridge
	if cfg.Web.Addr != "" {
		d.bus = webui.NewBus(0, 0)
		bridge = webui.NewTelemetryRadio(cfg.Bridge, d.bus)
		// Meshtastic mode: native TEXT_MESSAGE_APP packets from the
		// handheld (stock firmware, no fork needed) land in the
		// console transcript as "Name: text" rows.
		if DaemonMeshtastic != nil {
			DaemonMeshtastic.SetTextSink(func(from uint32, name, text string) {
				d.bus.RecordTranscript(webui.TranscriptEntry{
					Time:           time.Now(),
					ConversationID: "meshtastic",
					Text:           name + ": " + text,
				})
			})
		}
		// The transport was opened + initialised by the wiring
		// layer before wrapping, so the TelemetryRadio never sees
		// the Init call — mark it live here.
		d.bus.SetBridgeConnected(cfg.SerialPort, true)
		srvCfg := cfg.Web
		srvCfg.Logger = logger
		srv, err := webui.NewServer(srvCfg, d.bus)
		if err != nil {
			return nil, fmt.Errorf("tetherd: web console: %w", err)
		}
		d.webSrv = srv
	}
	d.bridge = bridge
	d.mux = radio.NewMux(bridge)
	d.msgID.Store(1)

	// forge voice pipeline. Its Radio is the downlink adapter that
	// fragments each TTS_DATA envelope and runs a Sender over the
	// bridge's ACK sub-radio (research.md §5.4). Using the Mux's
	// AckRadio means the downlink Sender's Receive-based ACK loop
	// does not race the uplink Receiver for the bridge's single RX
	// path.
	var onTranscript func(forge.TranscriptEvent)
	if d.bus != nil {
		onTranscript = func(ev forge.TranscriptEvent) {
			d.bus.RecordTranscript(webui.TranscriptEntry{
				ConversationID: hex.EncodeToString(ev.ConversationID),
				MessageID:      ev.MessageID,
				Text:           ev.Text,
				DurationMs:     ev.Duration.Milliseconds(),
				Error:          errString(ev.Err),
			})
		}
	}

	d.pipeline = forge.NewPipeline(forge.PipelineConfig{
		Forge:        cfg.Forge,
		STT:          cfg.STT,
		TTS:          cfg.TTS,
		Codec:        cfg.Codec,
		Store:        cfg.Store,
		Radio:        &downlinkAdapter{d: d},
		Logger:       logger,
		OnTranscript: onTranscript,
	})

	// Uplink receiver: reassembles M5 mic fragments → pipeline. It
	// reads from the Mux's DataRadio so it only sees DATA/START/END,
	// not the downlink's ACKs. OnAck relays the cumulative-bitmap ACK
	// back over the bridge so the M5 sender can advance (research.md
	// §8.5/§8.6).
	d.recv = radio.NewReceiver(d.mux.DataRadio(),
		radio.ReceiverOptionOnMessage(d.handleUplink),
		radio.ReceiverOptionOnAck(d.handleUplinkAck),
		// 180 s: the messageTimeout is for abandoning truly stuck
		// messages, not slowly-transmitting ones. With §8.5's 2 s
		// ACK timeout, 5 retries, and up to ~36 chunks per message,
		// a lossy uplink can legitimately take minutes; a 5 s timeout
		// would sweep the reassembly state mid-transmit (silent data
		// loss — the sender gets per-chunk ACKs so it thinks it
		// delivered). 180 s covers the realistic worst case.
		radio.ReceiverOptionMessageTimeout(180*time.Second),
		radio.ReceiverOptionLogger(logger),
	)

	// conv.Sync: watch the store and push UI_UPDATEs to the M5. It
	// sends over the Mux's AckRadio so oversized UI_UPDATEs can be
	// fragmented with per-chunk ACKs (the M5's radio task reassembles
	// and ACKs them; the Sender reads those ACKs from the ack channel).
	d.sync = conv.NewSync(conv.SyncConfig{
		Store:    cfg.Store,
		Radio:    d.mux.AckRadio(),
		SenderID: cfg.SenderID,
		TargetID: cfg.TargetID,
		Logger:   logger,
	})

	return d, nil
}

// Run starts the radio demuxer, uplink receiver, and conv.Sync
// goroutines and blocks until ctx is canceled. It is safe to call
// once; calling twice panics.
func (d *Daemon) Run(ctx context.Context) error {
	d.ctx, d.cancel = context.WithCancel(ctx)
	defer d.cancel()
	defer d.mux.Close()

	errCh := make(chan error, 4)
	goroutines := 3
	go func() { errCh <- d.mux.Run(d.ctx) }()
	go func() { errCh <- d.recv.Run(d.ctx) }()
	go func() { errCh <- d.sync.Run(d.ctx) }()
	if d.webSrv != nil {
		goroutines++
		go func() { errCh <- d.webSrv.Start(d.ctx) }()
		// The ticker + dock-heal loops run whenever meshtastic is
		// ENABLED, not merely attached: the bridge may come up later
		// via the background retry, and the ticker must be ready to
		// publish it (it nil-guards each tick).
		if d.cfg.Meshtastic.Enabled {
			goroutines++
			go func() { errCh <- d.runMeshtasticTicker(d.ctx) }()
			go func() { d.runM5ClockHeal(d.ctx) }()
		}
	}

	d.logger.Info("tetherd: running")
	defer d.logger.Info("tetherd: stopped")

	// Block until the context is canceled. All goroutines exit on
	// ctx.Done(); a cancel is not an error.
	for i := 0; i < goroutines; i++ {
		if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
			return fmt.Errorf("tetherd: %w", err)
		}
	}
	return nil
}

// Pipeline returns the forge voice pipeline. Callers (tests, the CLI)
// use it to create sessions and subscribe to SSE streams.
func (d *Daemon) Pipeline() *forge.Pipeline { return d.pipeline }

// errString renders an error as a loggable string, "" for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// handleUplink is the receiver's OnMessage: hand the reassembled Opus
// to the forge pipeline (STT → forge POST).
func (d *Daemon) handleUplink(msg *radio.IncomingMessage) {
	d.logger.Info("tetherd: uplink message complete",
		"msg_id", msg.MessageID, "payload", len(msg.Payload),
		"audio_kind", msg.AudioKind.String(), "sender", msg.SenderID)
	if d.bus != nil {
		// Console heartbeat: this IS the "heard from the LilyGo"
		// signal — the M5 pill goes online for M5_ONLINE_S seconds
		// on every reassembled uplink (the 30 s beacon keeps it lit
		// unattended; a real PTT take lights it too).
		d.bus.RecordM5Envelope(msg.AudioKind.String(), msg.SenderID)
	}
	if os.Getenv("TETHERD_DUMP_OPUS") != "" {
		fn := fmt.Sprintf("/tmp/tetherd-capture-%d.opus", msg.MessageID)
		_ = os.WriteFile(fn, msg.Payload, 0o644)
		d.logger.Info("tetherd: captured uplink opus", "file", fn, "bytes", len(msg.Payload))
	}
	audio := &forge.IncomingAudio{
		ConversationID: append([]byte(nil), msg.ConversationID...),
		MessageID:      msg.MessageID,
		Payload:        append([]byte(nil), msg.Payload...),
		CompletedAt:    msg.CompletedAt,
	}
	// The Receiver loop must NEVER block on network I/O: this
	// handler runs on the receiver goroutine, and a hung STT or
	// forge POST used to wedge the whole uplink (dataCh fills,
	// every subsequent chunk is dropped with zero logs — observed
	// as "bridge receives chunks but tetherd never completes").
	// Dispatch asynchronously with a hard deadline.
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, 60*time.Second)
		defer cancel()
		if err := d.pipeline.HandleIncomingAudio(ctx, audio); err != nil {
			d.logger.Warn("tetherd: uplink handle", "err", err)
		}
	}()
}

// handleUplinkAck is the receiver's OnAck: relay the cumulative-bitmap
// ACK back over the bridge so the M5 sender can advance.
func (d *Daemon) handleUplinkAck(ack *radio.OutgoingAck) {
	// Repeat the ACK: the handheld only re-arms its RX between
	// chunks and while its own retransmits run, so a single ACK
	// frame has a low chance of landing inside an armed window
	// (observed: chunk retransmit cadence never collapsed to the
	// 2 s ACK-timeout path with one copy). Three copies ~1 s apart
	// covers the sender's retry window; ACK handling is idempotent.
	// The handheld retransmits the pending chunk every ~2 s and each
	// SF11 TX lasts ~2.2 s, so it is TX duty-cycled nearly 100%:
	// an ACK (also ~1.3 s on air) only lands if it starts inside the
	// sender's inter-retry gap. A long repeat train guarantees at
	// least one ACK lands fully inside some gap.
	// Repeats: 1 = the immediate ACK that loopback/host tests
	// consume synchronously; 2..N are 1 s apart and target the
	// handheld's inter-retry gaps (duty-cycle contention — see
	// comment above). The wait is done BEFORE dispatching
	// repeat i (i == 0 dispatches immediately): a post-dispatch
	// sleep would let a cancelled d.ctx (test teardown) abort
	// the remaining dispatches and starve a slow receiver.
	// Own goroutine: OnAck runs on the Receiver thread, and the
	// repeat train takes seconds — inline here it blocks the
	// receiver from reassembling the NEXT chunk (loopback test
	// caught it: chunk 0 acked, sender retry budget exhausted
	// while the receiver slept 1 s per repeat).
	go func() {
		for i := 0; i < 12; i++ {
			if i > 0 {
				select {
				case <-d.ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
			ctx, cancel := context.WithTimeout(d.ctx, 500*time.Millisecond)
			err := radio.SendAck(ctx, d.bridge, ack)
			cancel()
			if err != nil {
				d.logger.Warn("tetherd: relay ack", "err", err)
				return
			}
		}
	}()
}

// downlinkAdapter implements forge.Radio. The pipeline hands it a
// TTS_DATA (or TTS_END) envelope; the adapter fragments the payload
// and runs a real radio.Sender over the bridge so the M5 receiver
// reassembles it with ACK + retransmit — the same transport the
// uplink uses (research.md §5.4).
type downlinkAdapter struct {
	d *Daemon
}

func (a *downlinkAdapter) Send(ctx context.Context, env *protocolpb.Envelope) error {
	if env.MsgType == protocolpb.MsgType_MSG_TYPE_TTS_END || len(env.Payload) == 0 {
		// TTS_END is a stream marker; it carries no audio. It MUST be
		// reliable: if it is lost on the air, the M5 never flushes its
		// TTS buffer and stale audio is prepended to the next
		// utterance. Send it through the fragment/ACK path as a
		// single-envelope message — the M5's radio task ACKs
		// single-envelope TTS_END messages, so a lost marker is
		// retransmitted by the Sender here.
		marker := &protocolpb.Envelope{
			ProtocolVersion: 1,
			MsgType:         protocolpb.MsgType_MSG_TYPE_TTS_END,
			ConversationId:  append([]byte(nil), env.ConversationId...),
			MessageId:       a.d.msgID.Add(1),
			SeqNum:          0,
			TotalSeqs:       1,
		}
		timeout := a.d.cfg.AckTimeout
		maxRetry := a.d.cfg.MaxRetry
		var opts []radio.SenderOption
		if timeout > 0 {
			opts = append(opts, radio.SenderOptionTimeout(timeout))
		}
		if maxRetry > 0 {
			opts = append(opts, radio.SenderOptionMaxRetry(maxRetry))
		}
		sender := radio.NewSender(a.d.mux.AckRadio(), []*protocolpb.Envelope{marker},
			opts...)
		_, failed, _, err := sender.Run(ctx)
		if err != nil {
			return err
		}
		if failed != nil {
			return radio.ErrMaxRetries
		}
		return nil
	}
	convID := make([]byte, len(env.ConversationId))
	copy(convID, env.ConversationId)
	// FragmentAndSend over the Mux's AckRadio so the downlink Sender
	// reads ACKs from the demuxer's ack channel (not the bridge's
	// shared RX path), avoiding the race with the uplink Receiver.
	return radio.FragmentAndSend(ctx, a.d.mux.AckRadio(), env.Payload, a.d.msgID.Add(1),
		convID, protocolpb.MsgType_MSG_TYPE_DATA, protocolpb.AudioKind_AUDIO_KIND_TTS,
		a.d.cfg.AckTimeout, a.d.cfg.MaxRetry)
}

// DaemonMeshtastic is the live Meshtastic bridge when
// [meshtastic].enabled (set by the wiring layer), else nil. The
// console ticker polls it for the node list + M5 pill.
var DaemonMeshtastic *meshtastic.Bridge

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	// Wire dependencies. In mock mode (default build) this uses
	// in-process mocks; in production mode (-tags production) it
	// reads tetherd.toml and wires real serial/Opus/STT/TTS/forge.
	configPath := "tetherd.toml"
	if p := os.Getenv("TETHERD_CONFIG"); p != "" {
		configPath = p
	}
	dcfg, cleanup, err := wireDependencies(configPath, logger)
	if err != nil {
		logger.Error("tetherd: wire", "err", err)
		os.Exit(1)
	}
	defer cleanup()

	d, err := NewDaemon(dcfg)
	if err != nil {
		logger.Error("tetherd: init", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := d.Run(ctx); err != nil {
		logger.Error("tetherd: run", "err", err)
		os.Exit(1)
	}
}

// runM5ClockHeal periodically docks the handheld's console for one
// set_time_only frame. ESP32 boards have no battery-backed RTC, and
// Meshtastic 2.7 refuses OTA time sets (legacy admin disabled), so a
// power-cycled handheld stays at 1970 forever — which stamps every
// last_heard near-1970 and leaves its screen at "0 online" even while
// it hears the fleet fine. Serial admin needs no auth, so a 1-second
// attach heals it. The session is opened + closed per heal so the
// single PhoneAPI seat is otherwise free for the phone app.
func (d *Daemon) runM5ClockHeal(ctx context.Context) {
	type dock struct {
		label, path, vendor string
	}
	var docks []dock
	if p := d.cfg.Meshtastic.M5Serial; p != "" {
		docks = append(docks, dock{"m5", p, "303a"})
	}
	if p := d.cfg.Meshtastic.DockSerial; p != "" {
		docks = append(docks, dock{"oracle", p, ""})
	}
	if len(docks) == 0 {
		return
	}
	var nbrs []meshtastic.NeighborSeed
	for _, e := range strings.Split(d.cfg.Meshtastic.FleetNeighbors, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		parts := strings.SplitN(e, ":", 2)
		v, err := strconv.ParseUint(parts[0], 16, 32)
		if err != nil {
			continue
		}
		snr := float32(7.0)
		if len(parts) == 2 {
			if f, err := strconv.ParseFloat(parts[1], 32); err == nil {
				snr = float32(f)
			}
		}
		nbrs = append(nbrs, meshtastic.NeighborSeed{Num: uint32(v), Snr: snr})
	}
	// A failed attach still WRITES its want_config, which counts as
	// contact for the firmware's 15-min PhoneAPI seat timeout — so
	// healing on a fixed cadence while starved just extends the
	// lockout forever. On failure, back off past the timeout.
	const seatTimeout = 15 * time.Minute
	heal := func(k dock) (backoff time.Duration) {
		p := k.path
		if k.vendor != "" {
			p = resolveVendorPort(k.vendor, k.path)
		}
		if err := meshtastic.DockHeal(p, 115200, nbrs); err != nil {
			d.logger.Warn("tetherd: dock heal failed, backing off",
				"dock", k.label, "port", p, "err", err, "backoff", seatTimeout+3*time.Minute)
			return seatTimeout + 3 * time.Minute
		}
		d.logger.Info("tetherd: dock healed", "dock", k.label, "port", p, "nbrs", len(nbrs))
		return 10 * time.Minute
	}
	gaps := make([]time.Duration, len(docks))
	next := make([]time.Time, len(docks))
	for i, k := range docks {
		gaps[i] = heal(k)
		next[i] = time.Now().Add(gaps[i])
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			for i, k := range docks {
				if now.Before(next[i]) {
					continue
				}
				gaps[i] = heal(k)
				next[i] = now.Add(gaps[i])
			}
		}
	}
}

// resolveVendorPort returns /dev/<ttyACM*> whose USB device reports
// idVendor == vendor (ESP32-S3 boards re-enumerate across ports),
// falling back to prefer when no vendor match exists.
func resolveVendorPort(vendor, prefer string) string {
	matches, _ := filepath.Glob("/sys/class/tty/ttyACM*")
	for _, m := range matches {
		// ttyACMn/device is the USB INTERFACE (…/3-2:1.0); idVendor
		// lives on the parent DEVICE (…/3-2). Reading device/idVendor
		// silently never matched and every caller fell through to
		// the stale configured path — the bug that hid behind
		// "handshake timeout" for a whole debugging afternoon.
		// NOT filepath.Join: Join cleans ".." away at string level.
		b, err := os.ReadFile(m + "/device/../idVendor")
		if err != nil || strings.TrimSpace(string(b)) != vendor {
			continue
		}
		return "/dev/" + filepath.Base(m)
	}
	return prefer
}

// runMeshtasticTicker publishes the attached Meshtastic node DB to
// the console: the node list and the M5 pill (a node whose name
// matches [meshtastic].m5_name). EVERY status on the console is
// derived here from the Meshtastic client — one liveness oracle, one
// window (linkStale), real last-heard times. The browser renders
// verdicts; it no longer keeps its own clocks.
func (d *Daemon) runMeshtasticTicker(ctx context.Context) error {
	stale := time.Duration(d.cfg.Meshtastic.LinkStaleMinutes) * time.Minute
	if stale <= 0 {
		stale = 10 * time.Minute
	}
	d.bus.SetLinkStale(stale)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if DaemonMeshtastic == nil {
				continue // bridge still in background retry
			}
			nodes := DaemonMeshtastic.RadioNodes(stale)
			d.bus.SetRadioNodes(nodes)
			if t := DaemonMeshtastic.LastRx(); !t.IsZero() {
				d.bus.SetBridgeHeartbeat(t)
			}
			want := strings.ToLower(d.cfg.Meshtastic.M5Name)
			if want == "" {
				continue
			}
			for _, n := range nodes {
				// Feed the pill with the node's TRUE last-heard,
				// alive or not: the bus turns that into the online
				// verdict with the same window the node list uses.
				// (Skipping !alive here made the pill freeze at
				// whatever it last stamped and lie both ways.)
				if strings.Contains(strings.ToLower(n.Name), want) ||
					strings.Contains(strings.ToLower(n.Short), want) {
					d.bus.RecordM5RadioHeard(n.LastHeard, "meshtastic", n.Num)
					break
				}
			}
		}
	}
}
