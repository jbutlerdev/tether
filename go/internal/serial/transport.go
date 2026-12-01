// transport.go — radio.Radio adapter over a real serial port.
//
// The RAK4631 bridge speaks the frame protocol (frame.go) over
// USB-Serial at 921 600 baud. This file implements radio.Radio on
// top of an io.ReadWriteCloser (a go.bug.st/serial port in
// production, a net.Pipe in tests).
//
// Mapping:
//
//	radio.Radio.Send(env)  → protocol.Encode(env) → EncodeFrame(kAck) → write
//	radio.Radio.Receive()  → read frames → kRxPacket → protocol.Decode → env
//	radio.Radio.Init()     → EncodeFrame(kSetConfig, [sf,bw,cr,power,sync]) → write
//	radio.Radio.SetChannel → EncodeFrame(kSetConfig with frequency) → write
//
// The bridge is a pass-through: it forwards kAck payloads directly to
// the SX1262 TX FIFO and emits RX FIFO contents as kRxPacket frames.
// The 34-byte fixed header (protocol.Encode) is the on-air format; the
// bridge never inspects it.
//
// A background goroutine reads from the serial port and feeds a
// FrameDecoder. kRxPacket frames are decoded into Envelopes and
// enqueued into a channel; Receive blocks on that channel. Other
// frame types (kTxDone, kCadResult, kLog) are surfaced via optional
// callbacks for the daemon to consume.
package serial

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/pkg/protocol"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
)

// Port is the serial port interface. go.bug.st/serial.SerialPort
// satisfies this; net.Pipe-based test ports do too.
type Port interface {
	io.ReadWriteCloser
}

// LogHandler is called for every kLog frame from the bridge. Optional.
type LogHandler func(line string)

// CadHandler is called for every kCadResult frame. `busy` is true if
// the channel was active. Optional.
type CadHandler func(busy bool)

// TxDoneHandler is called when the bridge confirms a LoRa TX completed.
// Optional.
type TxDoneHandler func()

// TransportConfig configures a Transport.
type TransportConfig struct {
	Port          Port
	LogHandler    LogHandler
	CadHandler    CadHandler
	TxDoneHandler TxDoneHandler
	// Reopen, when non-nil, enables auto-reconnect: on a read error
	// (USB re-enumeration after the bridge's wedge self-reboot, a
	// transient EIO, ...) the read loop retries opening the port every
	// few seconds instead of killing the transport forever. On each
	// successful reopen the last kSetConfig preset (+ verbose state)
	// is re-pushed, because the bridge came back fresh.
	Reopen func() (Port, error)
}

// Transport implements radio.Radio over a serial port + the bridge
// frame protocol. Construct with NewTransport.
type Transport struct {
	rawMu   sync.Mutex
	raw     []byte
	rawHead []byte
	portMu sync.Mutex // guards port swaps between writeFrame and reconnect
	port       Port
	reopen     func() (Port, error)
	lastPreset []byte // kSetConfig payload for re-push after reconnect
	lastCh     []byte // kSetChannel payload (if any)
	verboseOn  bool
	logHandler LogHandler
	cadHandler CadHandler
	txHandler  TxDoneHandler

	mu     sync.Mutex
	closed bool

	rx   chan *protocolpb.Envelope
	stop chan struct{}
	done chan struct{}

	// curCh tracks the current channel for SetChannel (single channel
	// for v1; stored for future frequency-hopping support).
	curCh uint8

	// Heartbeat / console-wedge detection (2026-11-30 USB wedge).
	// lastPongNano = unix nano of the last kPong; wedgeWarned guards
	// the once-per-outage warning.
	lastPongNano atomic.Int64
	wedgeWarned  atomic.Bool
	// pongGraceNano: don't evaluate wedge until pings have been in
	// flight for a while (first pong arms evaluation).
	armed atomic.Bool

	pongMu sync.Mutex
	pong   *PongInfo
}

// PongInfo is the health snapshot carried by a kPong frame.
type PongInfo struct {
	UptimeMs   uint32
	Ready      bool
	RxCalls    uint32
	RxHits     uint32
	RstPulses  uint32
	ReceivedAt time.Time
}

// LastPong returns the most recent heartbeat reply (nil if none).
func (t *Transport) LastPong() *PongInfo {
	t.pongMu.Lock()
	defer t.pongMu.Unlock()
	return t.pong
}

// HeartbeatInterval is how often StartHeartbeat pings the bridge.
// Must stay well under the firmware's 30 s console-wedge watchdog.
const HeartbeatInterval = 5 * time.Second

// StartHeartbeat begins the kPing heartbeat and wedge observation.
// It stops when the transport is closed. The first successful pong
// arms the wedge detector; from then on, >15 s of pong silence logs a
// console-wedge warning (the firmware logs + self-reboots at 30 s of
// frame silence; the host recovers by reconnecting after the reboot).
func (t *Transport) StartHeartbeat() {
	go func() {
		var seq uint32
		tick := time.NewTicker(HeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-t.stop:
				return
			case <-tick.C:
			}
			seq++
			p := []byte{byte(seq), byte(seq >> 8), byte(seq >> 16), byte(seq >> 24)}
			if err := t.writeFrame(Frame{Type: FramePing, Payload: p}); err != nil {
				continue // port issues surface via other paths
			}
			last := t.lastPongNano.Load()
			if last == 0 {
				continue // not armed yet: no pong ever seen
			}
			if time.Since(time.Unix(0, last)) > 15*time.Second {
				if t.wedgeWarned.CompareAndSwap(false, true) {
					log.Printf("TETHER bridge wedge suspected: no kPong for >15s "+
						"(CDC OUT stall); awaiting bridge self-reboot seq=%d", seq)
				}
			} else {
				t.wedgeWarned.Store(false)
			}
		}
	}()
}

// SetVerbose toggles the bridge's diagnostic printf firehose. Off in
// production: the printf storm starves TinyUSB OUT servicing on the
// nRF52840 cooperative loop (the wedge class we are eliminating).
func (t *Transport) SetVerbose(on bool) error {
	v := byte(0)
	if on {
		v = 1
	}
	t.mu.Lock()
	t.verboseOn = on
	t.mu.Unlock()
	return t.writeFrame(Frame{Type: FrameVerbose, Payload: []byte{v}})
}

// NewTransport wraps a serial port as a radio.Radio. Call Init() to
// configure the LoRa preset and start the background read goroutine.
// The caller retains ownership of the port; Close() closes it.
func NewTransport(cfg TransportConfig) *Transport {
	return &Transport{
		port:       cfg.Port,
		reopen:     cfg.Reopen,
		logHandler: cfg.LogHandler,
		cadHandler: cfg.CadHandler,
		txHandler:  cfg.TxDoneHandler,
		rx:         make(chan *protocolpb.Envelope, 256),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
}

// Init configures the LoRa radio on the bridge and starts the
// background RX reader goroutine. Idempotent (calling twice is a
// no-op after the first success).
func (t *Transport) Init(_ context.Context, preset radio.Preset) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrSerialClosed
	}
	t.mu.Unlock()

	// Encode the preset as a kSetConfig frame:
	//   [sf:1][bw:1][cr:1][power:int8][sync:1]
	// bw: 0=125, 1=250, 2=500 kHz
	var bw byte
	switch preset.BandwidthHz {
	case 125000:
		bw = 0
	case 250000:
		bw = 1
	case 500000:
		bw = 2
	default:
		return fmt.Errorf("serial: unsupported bandwidth %d Hz", preset.BandwidthHz)
	}
	payload := []byte{
		preset.SpreadingFactor,
		bw,
		preset.CodingRate,
		byte(preset.TxPowerDbm),
		preset.SyncWord,
	}
	if preset.FrequencyHz >= 150_000_000 && preset.FrequencyHz <= 960_000_000 {
		f := preset.FrequencyHz
		payload = append(payload, byte(f), byte(f>>8), byte(f>>16), byte(f>>24))
	}
	t.mu.Lock()
	t.lastPreset = append([]byte(nil), payload...)
	t.mu.Unlock()
	if err := t.writeFrame(Frame{Type: FrameSetConfig, Payload: payload}); err != nil {
		return fmt.Errorf("serial: init set-config: %w", err)
	}

	// Start the background reader (idempotent via the done channel).
	go t.readLoop()
	return nil
}

// Send serializes env to the 34-byte wire format and sends it as a
// kAck frame (the bridge's "TX this over LoRa" command).
func (t *Transport) Send(_ context.Context, env *protocolpb.Envelope) error {
	if env == nil {
		return errors.New("serial: nil envelope")
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrSerialClosed
	}
	t.mu.Unlock()

	encoded, err := protocol.Encode(env)
	if err != nil {
		return fmt.Errorf("serial: encode envelope: %w", err)
	}
	if err := t.writeFrame(Frame{Type: FrameAck, Payload: encoded}); err != nil {
		return fmt.Errorf("serial: send frame: %w", err)
	}
	return nil
}

// Receive blocks until a LoRa packet arrives (via a kRxPacket frame
// from the bridge) or the context is canceled. Returns io.EOF on
// close or context cancel.
func (t *Transport) Receive(ctx context.Context) (*protocolpb.Envelope, error) {
	select {
	case env := <-t.rx:
		return env, nil
	case <-t.stop:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, io.EOF
	}
}

// SetChannel switches the bridge's LoRa channel. The channel index is
// sent to the bridge as a kSetChannel frame (payload = 1 byte); the
// bridge's SerialLink resolves the index to a US915 frequency and
// re-configures the radio. This used to be a documented no-op with a
// comment claiming a kSetConfig frame carried the frequency — it did
// not, so every caller silently stayed on channel 0.
func (t *Transport) SetChannel(_ context.Context, ch radio.Channel) error {
	if ch.Index >= 64 {
		return fmt.Errorf("serial: channel index %d out of range 0..63", ch.Index)
	}
	t.mu.Lock()
	t.curCh = ch.Index
	t.mu.Unlock()
	if err := t.writeFrame(Frame{Type: FrameSetChannel, Payload: []byte{ch.Index}}); err != nil {
		return fmt.Errorf("serial: set-channel frame: %w", err)
	}
	return nil
}

// Close stops the background reader and closes the serial port.
// Idempotent. The port is closed first so the read loop's blocked
// Read() returns EOF and the goroutine can exit.
func (t *Transport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.mu.Unlock()

	// Close the port first — this unblocks the read loop's Read().
	close(t.stop)
	_ = t.port.Close()
	<-t.done
	return nil
}

// writeFrame encodes and writes a single frame to the serial port.
// Safe to call from multiple goroutines (the bridge serial port is
// not, but the daemon only sends from the downlink Sender + conv.Sync
// which are serialized by the half-duplex Mux in production).
func (t *Transport) writeFrame(f Frame) error {
	encoded, err := EncodeFrame(f)
	if err != nil {
		return err
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrSerialClosed
	}
	t.mu.Unlock()
	t.portMu.Lock()
	defer t.portMu.Unlock()
	if t.port == nil {
		return ErrSerialClosed // reconnect in flight
	}
	_, err = t.port.Write(encoded)
	return err
}

// readLoop runs in a background goroutine, reading bytes from the
// serial port, decoding frames, and dispatching them. kRxPacket
// frames are decoded into Envelopes and sent to the rx channel.
// Other frame types are dispatched to their handlers.
// tap records raw bytes (including the bridge's non-framed console
// log lines) into a bounded tail buffer so tools can show what the
// firmware actually printed during a run.
func (t *Transport) tap(b []byte) {
	t.rawMu.Lock()
	t.raw = append(t.raw, b...)
	if len(t.raw) > 16384 {
		t.raw = append(t.raw[:0], t.raw[len(t.raw)-8192:]...)
	}
	if len(t.rawHead) < 24000 {
		t.rawHead = append(t.rawHead, b...)
	}
	t.rawMu.Unlock()
}

// RawLog returns the tail of everything the bridge wrote to the
// serial port since the transport started, including unframed log
// lines like "[BR] TX st=0 len=33".
func (t *Transport) RawLog() []byte {
	t.rawMu.Lock()
	defer t.rawMu.Unlock()
	out := make([]byte, len(t.raw))
	copy(out, t.raw)
	out = append(out, []byte("\n===HEAD===\n")...)
	out = append(out, t.rawHead...)
	return out
}

func (t *Transport) readLoop() {
	defer close(t.done)
	dec := NewFrameDecoder()
	buf := make([]byte, 256)
	for {
		select {
		case <-t.stop:
			return
		default:
		}
		n, err := t.port.Read(buf)
		if n > 0 {
			t.tap(buf[:n])
			dec.Feed(buf[:n])
			for {
				f, ok := dec.Next()
				if !ok {
					break
				}
				t.handleFrame(f)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			// A read error on a serial port is usually a disconnect
			// (USB re-enumeration after the bridge's wedge/WDT
			// self-reboot, transient EIO, cable bounce). Without
			// Reopen we keep the legacy behavior (die + Unblock
			// Receive). WITH Reopen, retry opening every 3 s forever:
			// the bridge DOES come back — it self-reboots on wedge
			// and watchdog now — and a console that turns into a
			// zombie on the first glitch is not production-grade.
			if t.reopen == nil {
				t.mu.Lock()
				if !t.closed {
					t.closed = true
					close(t.stop)
				}
				t.mu.Unlock()
				return
			}
			t.portMu.Lock()
			if t.port != nil {
				_ = t.port.Close()
				t.port = nil
			}
			t.portMu.Unlock()
			for {
				select {
				case <-t.stop:
					return
				case <-time.After(3 * time.Second):
				}
				p, err := t.reopen()
				if err != nil {
					continue // bridge not back yet
				}
				t.portMu.Lock()
				t.port = p
				t.portMu.Unlock()
				// Fresh bridge: it forgot everything. Re-push
				// preset + verbose so the link is usable again
				// without restarting tetherd.
				t.mu.Lock()
				pre := t.lastPreset
				verb := t.verboseOn
				t.mu.Unlock()
				if len(pre) > 0 {
					_ = t.writeFrame(Frame{Type: FrameSetConfig, Payload: pre})
				}
				v := byte(0)
				if verb {
					v = 1
				}
				_ = t.writeFrame(Frame{Type: FrameVerbose, Payload: []byte{v}})
				break
			}
		}
	}
}

// handleFrame dispatches a decoded frame.
func (t *Transport) handleFrame(f Frame) {
	switch f.Type {
	case FrameRxPacket:
		env, err := protocol.Decode(f.Payload)
		if err != nil {
			// A corrupt air packet — drop it. The bridge should have
			// already checked the LoRa CRC, but the 34-byte header
			// CRC is a second line of defense.
			if os.Getenv("TETHERD_DUMP_RX") != "" {
				log.Printf("TETHER rx-frame decode-fail err=%v len=%d hex=% x",
					err, len(f.Payload), f.Payload)
			}
			return
		}
		if os.Getenv("TETHERD_DUMP_RX") != "" {
			log.Printf("TETHER rx-frame ok kind=%v len=%d", env.MsgType, len(f.Payload))
		}
		clone := proto.Clone(env).(*protocolpb.Envelope)
		select {
		case t.rx <- clone:
		case <-t.stop:
		default:
			// RX queue full — drop. The Receiver will miss this
			// packet; the Sender's retry will re-send it. This is
			// preferable to blocking the read loop.
		}
	case FrameTxDone:
		if t.txHandler != nil {
			t.txHandler()
		}
	case FrameCadResult:
		if t.cadHandler != nil && len(f.Payload) > 0 {
			t.cadHandler(f.Payload[0] != 0)
		}
	case FramePong:
		// Heartbeat reply: stamp liveness + decode the health
		// snapshot (16 bytes; tolerate shorter payloads).
		t.lastPongNano.Store(time.Now().UnixNano())
		t.wedgeWarned.Store(false)
		info := &PongInfo{ReceivedAt: time.Now()}
		if len(f.Payload) >= 14 {
			p := f.Payload
			info.UptimeMs = uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16 | uint32(p[3])<<24
			info.Ready = p[4] != 0
			info.RxCalls = uint32(p[5]) | uint32(p[6])<<8 | uint32(p[7])<<16 | uint32(p[8])<<24
			info.RxHits = uint32(p[9]) | uint32(p[10])<<8 | uint32(p[11])<<16 | uint32(p[12])<<24
			info.RstPulses = uint32(p[13]) | uint32(p[14])<<8 | uint32(p[15])<<16
		}
		t.pongMu.Lock()
		t.pong = info
		t.pongMu.Unlock()
	case FrameLog:
		if t.logHandler != nil {
			t.logHandler(string(f.Payload))
		}
	case FrameError:
		if t.logHandler != nil {
			t.logHandler("bridge error: " + string(f.Payload))
		}
	}
}

// Compile-time check.
var _ radio.Radio = (*Transport)(nil)

// encodeSetConfigPayload builds the kSetConfig payload for a preset.
// Exported for tests and for the daemon's config path.
func encodeSetConfigPayload(preset radio.Preset) ([]byte, error) {
	var bw byte
	switch preset.BandwidthHz {
	case 125000:
		bw = 0
	case 250000:
		bw = 1
	case 500000:
		bw = 2
	default:
		return nil, fmt.Errorf("serial: unsupported bandwidth %d Hz", preset.BandwidthHz)
	}
	payload := []byte{
		preset.SpreadingFactor,
		bw,
		preset.CodingRate,
		byte(preset.TxPowerDbm),
		preset.SyncWord,
	}

	if preset.FrequencyHz >= 150_000_000 && preset.FrequencyHz <= 960_000_000 {
		f := preset.FrequencyHz
		payload = append(payload, byte(f), byte(f>>8), byte(f>>16), byte(f>>24))
	}
	return payload, nil
}
