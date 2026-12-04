// adapter.go — radio.Radio implementation over a stock Meshtastic
// node (docs/MESHTASTIC-PTP.md).
//
// The daemon keeps its envelope pipeline unchanged: tether envelopes
// ride Meshtastic packets on a custom portnum (260) with the
// protocolpb Envelope protobuf as the raw payload. TEXT_MESSAGE_APP
// packets are surfaced via OnText for the console (the stock
// handheld's native messages show up as transcript rows).

package meshtastic

import (
	"os"
	"path/filepath"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/internal/serial"
	"github.com/jbutlerdev/tether/go/internal/webui"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
	"google.golang.org/protobuf/proto"
)

// TetherPortnum is the Meshtastic port our envelopes ride (custom
// range; stock nodes ignore unknown portnums).
const TetherPortnum = mtproto.PortNum(260)

// BridgeCfg configures a Bridge.
type BridgeCfg struct {
	Port string
	Baud int
	// InitGrace bounds the wait for config_complete after my_info
	// arrived before attaching anyway (stale-session tolerance).
	// Zero = 20s default. Tests shrink it.
	InitGrace time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
	// OnText is called for every TEXT_MESSAGE_APP packet received
	// (may be nil).
	OnText func(from uint32, fromName, text string)
	// Heartbeat: broadcast a POSITION_APP from the bridge every
	// PingMinutes so idle-powered nodes stay "recently heard" in
	// every peer's nodedb (this firmware line has no network ping;
	// a headless base station is otherwise silent for hours and
	// looks dead in other nodes' rosters). Lat/Lon (degrees) place
	// the base station on the console map; both zero => time-only
	// presence packet (never pollutes peers' map with a fake spot).
	// PingMinutes <= 0 disables the heartbeat.
	Lat, Lon    float64
	PingMinutes int
	// HeartbeatInterval: ToRadio{heartbeat} keepalive cadence for
	// the serial console session (0 = client default 200s).
	HeartbeatInterval time.Duration
	// Logf receives client operational notices.
	Logf func(format string, args ...any)
	// StallEscalate: host-side recovery beyond session reopen
	// (USB device reset); see Client Config.StallEscalate.
	StallEscalate func()
	// ResolvePort, when set, is called on EVERY port open attempt
	// (initial attach and each internal 3s retry) and may override
	// Port by returning a different path ("" = keep Port). USB CDC
	// devices re-enumerate across /dev/ttyACM* on resets, so a path
	// resolved once at construction goes stale while the client is
	// still alive and would leave its retry loop hammering a device
	// node that no longer exists.
	ResolvePort func() string
}

// Bridge implements radio.Radio over one attached Meshtastic node.
type Bridge struct {
	cfg      BridgeCfg
	client   *Client
	pkts     chan Packet
	textSink func(from uint32, fromName, text string)
	cancel   context.CancelFunc // tears down the client session on Close
}

// SetTextSink installs (or replaces) the TEXT_MESSAGE_APP sink after
// construction — the webui bus only exists once the daemon is built.
func (b *Bridge) SetTextSink(fn func(from uint32, fromName, text string)) {
	b.textSink = fn
}

// NewBridge opens the console and starts the client loop. The port
// must not be held by anything else (tetherd's legacy frame
// transport is skipped when Meshtastic mode is on).
func NewBridge(cfg BridgeCfg) (*Bridge, error) {
	if cfg.Baud == 0 {
		cfg.Baud = 115200
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	b := &Bridge{cfg: cfg, pkts: make(chan Packet, 32)}
	b.client = New(Config{
		OpenPort: func() (Port, error) {
			port := cfg.Port
			if cfg.ResolvePort != nil {
				if r := cfg.ResolvePort(); r != "" {
					port = r
				}
			}
			// "tcp://host:port" reaches a networked node (e.g. the
			// meshzerod Pi at :4403): the TCP API speaks the exact
			// same StreamAPI framing as the serial console, so the
			// only difference is how we get a byte pipe — and no
			// DTR wake dance.
			if hostport := strings.TrimPrefix(port, "tcp://"); hostport != port {
				return net.DialTimeout("tcp", hostport, 5*time.Second)
			}
			p, err := serial.OpenSerialPort(port, cfg.Baud)
			if err != nil {
				return nil, err
			}
			wakeConsole(p, port)
			return p, nil
		},
		Now:               cfg.Now,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Logf:              cfg.Logf,
		StallEscalate:     cfg.StallEscalate,
	})
	return b, nil
}

// Client exposes the underlying client for console polling.
func (b *Bridge) Client() *Client { return b.client }

// Init waits for the want_config handshake (my_info +
// config_complete) so callers can treat "Init ok" as "board alive".
func (b *Bridge) Init(ctx context.Context, _ radio.Preset) error {
	sess, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	go func() {
		_ = b.client.Start(sess, func(p Packet) {
			switch p.Portnum {
			case uint32(mtproto.PortNum_TEXT_MESSAGE_APP):
				if b.cfg.OnText != nil || b.textSink != nil {
					name := b.client.NameFor(p.From)
					if b.cfg.OnText != nil {
						b.cfg.OnText(p.From, name, string(p.Payload))
					}
					if b.textSink != nil {
						b.textSink(p.From, name, string(p.Payload))
					}
				}
			case uint32(TetherPortnum):
				select {
				case b.pkts <- p:
				default: // drop on overflow; envelope retransmits recover
				}
			}
		})
	}()
	if b.cfg.PingMinutes > 0 {
		go b.heartbeatLoop(time.Duration(b.cfg.PingMinutes) * time.Minute)
	}
	grace := b.cfg.InitGrace
	if grace == 0 {
		grace = 20 * time.Second
	}
	deadline := time.Now().Add(grace)
	for {
		num, ok, _ := b.client.MyNode()
		if num != 0 && ok {
			return nil
		}
		if num != 0 && time.Now().After(deadline) {
			// my_info landed but the node never (re-)streamed its
			// config: a stale PhoneAPI session from a previous client
			// suppresses the stream until SERIAL_CONNECTION_TIMEOUT
			// (~15 min) expires. The session is fully usable — sends,
			// admin, and packets all flow — so treat it as attached
			// rather than dead-ending every second connect.
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("meshtastic: handshake timeout (no config_complete)")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Send hands a tether envelope to the node as a Meshtastic packet.
func (b *Bridge) Send(ctx context.Context, env *protocolpb.Envelope) error {
	blob, err := proto.Marshal(env)
	if err != nil {
		return err
	}
	var to uint32
	if t := env.GetTargetId(); t != nil {
		to = t.GetValue()
	}
	if to == 0xFFFF {
		to = 0 // broadcast
	}
	return b.client.SendRaw(to, TetherPortnum, blob)
}

// Receive returns the next tether envelope.
func (b *Bridge) Receive(ctx context.Context) (*protocolpb.Envelope, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, io.EOF
		case p := <-b.pkts:
			var env protocolpb.Envelope
			if err := proto.Unmarshal(p.Payload, &env); err != nil {
				continue
			}
			return &env, nil
		}
	}
}

// SetChannel is a no-op: air parameters belong to the Meshtastic
// node's own config (region/channel), not the daemon.
func (b *Bridge) SetChannel(ctx context.Context, ch radio.Channel) error { return nil }

// Close is idempotent; the client loop stops when the port closes.
// Close tears the PhoneAPI session down for real: cancelling the
// session ctx unblocks the reader and the deferred port Close runs,
// releasing the single console seat for the next client (phone app,
// meshconfig, or the next dock-and-heal). A no-op Close previously
// leaked the seat into the 15-min SERIAL_CONNECTION_TIMEOUT.
func (b *Bridge) Close() error {
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	return nil
}

// LastRx returns the instant any FromRadio frame arrived from the
// attached node (zero if never): the Meshtastic-mode analogue of the
// legacy transport's last-frame heartbeat.
func (b *Bridge) LastRx() time.Time {
	_, _, t := b.client.MyNode()
	return t
}

// RadioNodes converts the node DB for the web console.
func (b *Bridge) RadioNodes(stale time.Duration) []webui.RadioNode {
	now := b.cfg.Now()
	out := []webui.RadioNode{}
	myNum, _, _ := b.client.MyNode()
	for _, n := range b.client.Nodes() {
		heard := n.LastHeard
		if ls := b.client.LastSeen(n.Num); ls.After(heard) {
			heard = ls
		}
		alive := !heard.IsZero() && now.Sub(heard) <= stale
		if n.Num == myNum && b.client.Connected() {
			// The attached node itself: the live serial session is
			// the heartbeat; it never originates packets to itself.
			alive = true
			if heard.IsZero() {
				heard = now
			}
		}
		rn := webui.RadioNode{
			Num: n.Num, Name: n.LongName, Short: n.ShortName,
			SNR: n.SNR, Battery: n.Battery, Lat: n.Lat, Lon: n.Lon,
			LastHeard: heard,
			Alive:     alive,
		}
		out = append(out, rn)
	}
	// The attached node itself never appears in Nodes() (self-filter);
	// synthesize it: the live serial session is its heartbeat.
	if myNum != 0 && b.client.Connected() {
		rec, _ := b.client.NodeByNum(myNum)
		heard := rec.LastHeard
		if ls := b.client.LastSeen(myNum); ls.After(heard) {
			heard = ls
		}
		if heard.IsZero() {
			heard = now
		}
		out = append(out, webui.RadioNode{
			Num: myNum, Name: rec.LongName, Short: rec.ShortName,
			SNR: rec.SNR, Battery: rec.Battery, Lat: rec.Lat, Lon: rec.Lon,
			LastHeard: heard, Alive: true,
		})
	}
	return out
}

var _ radio.Radio = (*Bridge)(nil)

// wakeConsole primes the esp32-s3 USB-Serial-JTAG console the Meshtastic
// esp32 builds enumerate their PhoneAPI on: RX is only serviced after a
// DTR *edge* following open (a static DTR-high open silently drops
// ToRadio frames — empirically pinned down on the T3-S3 MVS; the nrf52
// bridge console does not need this). Ports without modem-control
// support (loopback, tests) skip it.
// shouldToggleDTR reports whether path is a native USB-Serial-JTAG
// console (ttyACM*) where RX is only serviced after a DTR edge. On a
// UART-bridge console (ttyUSB*: the oracle's CH9102) DTR/RTS are wired
// into the auto-program circuit — RTS is EN and DTR is GPIO0 — so the
// very toggle that wakes the JTAG console is a hardware RESET there:
// every attach was secretly rebooting the node (and mid-write resets
// are how prefs get corrupted). Toggle only on ACM.
func shouldToggleDTR(path string) bool {
	if strings.HasPrefix(path, "/dev/ttyUSB") || strings.HasPrefix(path, "tcp://") {
		return false
	}
	if !strings.HasPrefix(path, "/dev/ttyACM") {
		return false
	}
	// The DTR wake dance exists for ESP32-S3 (vendor 303a) native
	// USB, whose console sleeps unless DTR is pulsed on open. On the
	// nRF52840 (239a) TinyUSB CDC it is actively destructive:
	// line-state flapping races the cdc RX callback and wedges the
	// data endpoints (writes EIO, session "Lost phone connection"),
	// which is exactly the sporadic console death tetherd kept
	// hitting on the RAK bridge. Toggle ONLY for 303a.
	return ttyUSBVendor(path) == "303a"
}

// ttyUSBVendor reads the USB idVendor backing a /dev/ttyACMn, via
// sysfs. "" when unknown (fail closed: no DTR toggling).
func ttyUSBVendor(path string) string {
	name := filepath.Base(path) // ttyACM7
	b, err := os.ReadFile("/sys/class/tty/" + name + "/device/../idVendor")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func wakeConsole(p Port, path string) {
	if !shouldToggleDTR(path) {
		return
	}
	type dtrSetter interface {
		SetDTR(bool) error
		SetRTS(bool) error
	}
	ds, ok := p.(dtrSetter)
	if !ok {
		return
	}
	_ = ds.SetRTS(false) // RTS = EN on this peripheral: never hold it
	_ = ds.SetDTR(false)
	time.Sleep(60 * time.Millisecond)
	_ = ds.SetDTR(true)
	time.Sleep(20 * time.Millisecond)
}

// heartbeatLoop broadcasts the bridge presence packet every every.
// Errors are swallowed: a blip on the console just skips a beat; the
// transport reconnect and the next tick carry presence again.
func (b *Bridge) heartbeatLoop(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	tick := 0
	for range t.C {
		tick++
		if tick%15 == 0 {
			// Fleet NTP. The ESP32 handhelds/oracles have no
			// battery-backed RTC: after any power cycle every
			// last_heard stamps near-1970 and their screens show
			// "0 online" forever. Nothing in the firmware heals
			// RTC from overheard packets — set_time_only admin is
			// the ONLY cure, and upstream accepts it over the air
			// without an admin key (time is not sensitive).
			now := uint32(time.Now().Unix())
			_ = b.client.SendAdmin(0xFFFFFFFF, &mtproto.AdminMessage{
				PayloadVariant: &mtproto.AdminMessage_SetTimeOnly{SetTimeOnly: now},
			})
			continue
		}
		// Alternate: presence position one beat, fleet rollcall the
		// next — the console stays fresh both ways (our position in
		// their rosters, their nodeinfos in ours).
		if tick%2 == 0 {
			b.Rollcall()
			continue
		}
		blob, err := b.presencePacket()
		if err != nil {
			continue
		}
		_ = b.client.SendRaw(0xFFFFFFFF, mtproto.PortNum_POSITION_APP, blob)
	}
}

// Rollcall fires the "everybody check in" broadcast (see
// Client.SendNodeinfoRequest). Errors are returned for the console
// button; the heartbeat loop ignores them.
func (b *Bridge) Rollcall() error {
	return b.client.SendNodeinfoRequest()
}

// presencePacket marshals the bridge's POSITION_APP payload: a time
// stamp always, plus the fixed station position when configured.
func (b *Bridge) presencePacket() ([]byte, error) {
	now := time.Now
	if b.cfg.Now != nil {
		now = b.cfg.Now
	}
	pos := &mtproto.Position{Time: uint32(now().Unix())}
	if b.cfg.Lat != 0 || b.cfg.Lon != 0 {
		pos.LatitudeI = proto.Int32(int32(b.cfg.Lat * 1e7))
		pos.LongitudeI = proto.Int32(int32(b.cfg.Lon * 1e7))
		pos.LocationSource = mtproto.Position_LOC_MANUAL
	}
	return proto.Marshal(pos)
}
