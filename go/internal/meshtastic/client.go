// Package meshtastic is a dependency-light client for a Meshtastic
// node attached over USB serial — the "PTP over Meshtastic's PHY"
// architecture (see docs/MESHTASTIC-PTP.md).
//
// The prototype deliberately does NOT fork or patch the firmware:
// the bridge (and later the handheld) run stock Meshtastic and
// tetherd speaks the node's native protocol — the same 0x94C3-framed
// ToRadio/FromRadio protobuf stream the official clients use —
// implemented in Go on top of the firmware's protobufs (generated
// into ./mtproto; regenerate with scripts/gen-mtproto.sh).
//
// Wire format (firmware StreamAPI state machine — 4-byte header, no
// checksum; verified against src/mesh/StreamAPI.cpp HEADER_LEN==4):
//
//	0x94 0xC3 len_hi len_lo <protobuf>
package meshtastic

import (
	"context"
	crand "crypto/rand"
	binary "encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto" // pkg name is `generated`
	"google.golang.org/protobuf/proto"
)

// KeepaliveInterval: the firmware considers a serial/TCP client
// "connected" only while it has heard bytes from us within ~2 min
// (SERIAL_CONNECTION_TIMEOUT), and only pushes received packets to
// *connected* clients. An empty ToRadio{} frame (just the 4-byte
// 0x94C3 header) counts as contact without triggering a config
// re-dump, so received traffic keeps flowing between the full
// want_config refreshes.
const KeepaliveInterval = 60 * time.Second

// ConfigRequestInterval matches the official clients: re-request
// config periodically so a node that rebooted re-populates our DB.
const ConfigRequestInterval = 5 * time.Minute

// Port is the serial abstraction (same shape as internal/serial.Port)
// so tests can run over an in-memory pipe.
type Port interface {
	io.ReadWriteCloser
}

// NodeRecord is one entry of the node DB as the console wants it.
type NodeRecord struct {
	Num       uint32
	LongName  string
	ShortName string
	Lat       float64
	Lon       float64
	SNR       float64
	Battery   int32 // -1 unknown
	LastHeard time.Time
}

// Packet is a decoded over-the-air packet handed to the sink.
type Packet struct {
	From    uint32
	To      uint32
	Portnum uint32
	Payload []byte
	SNR     float32
	RSSI    int32
	WantAck bool
}

// Config bundles the knobs a Client needs.
type Config struct {
	// OpenPort returns a fresh serial port. Called on every (re)connect.
	OpenPort func() (Port, error)
	// RetryInterval between reconnect attempts (default 3s).
	RetryInterval time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Client maintains the serial link + node DB for one Meshtastic node.
type Client struct {
	cfg Config

	mu    sync.Mutex
	port  Port
	nodes map[uint32]*NodeRecord
	// lastSeen records when we overheard any over-the-air packet
	// originated by a node (even encrypted ones, which carry no
	// payload we could act on — their mere decoding is proof of
	// life). Meshtastic firmware does not persist last_heard in
	// the nodedb dump, so this is the only liveness signal.
	lastSeen  map[uint32]time.Time
	myNodeNum uint32
	configOK  bool
	lastRx    time.Time

	onPacket func(Packet)
}

// New constructs a Client. cfg.OpenPort is required.
func New(cfg Config) *Client {
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = 3 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Client{cfg: cfg, nodes: map[uint32]*NodeRecord{}, lastSeen: map[uint32]time.Time{}}
}

// Start runs the connect/read loop until ctx is cancelled. onPacket
// may be nil. Reconnects forever on port error (the USB node comes
// and goes with re-enumeration); returns only ctx.Err().
func (c *Client) Start(ctx context.Context, onPacket func(Packet)) error {
	c.mu.Lock()
	c.onPacket = onPacket
	c.mu.Unlock()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = c.session(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.cfg.RetryInterval):
		}
	}
}

// session opens one port connection and pumps FromRadio until error.
func (c *Client) session(ctx context.Context) error {
	p, err := c.cfg.OpenPort()
	if err != nil {
		return err
	}
	defer p.Close()

	c.mu.Lock()
	c.port = p
	c.configOK = false
	c.mu.Unlock()

	if err := c.requestConfig(p); err != nil {
		return err
	}

	dec := newFrameDecoder(p)
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	// One reader goroutine per session; closing the port on session
	// teardown unblocks a blocked Read.
	go func() {
		for {
			b, err := dec.next()
			select {
			case ch <- res{b, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	ticker := time.NewTicker(KeepaliveInterval)
	defer ticker.Stop()
	sinceDump := time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-ch:
			if r.err != nil {
				return r.err
			}
			var fr mtproto.FromRadio
			if err := proto.Unmarshal(r.b, &fr); err != nil {
				continue // tolerate unknown/newer message types
			}
			c.handle(&fr)
		case <-ticker.C:
			// Empty ToRadio: keeps the firmware's client-connection
			// timer fresh so it keeps pushing our way.
			if err := c.send(p, &mtproto.ToRadio{}); err != nil {
				return err
			}
			sinceDump += KeepaliveInterval
			if sinceDump >= ConfigRequestInterval {
				sinceDump = 0
				if err := c.requestConfig(p); err != nil {
					return err
				}
			}
		}
	}
}

func (c *Client) requestConfig(p Port) error {
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_WantConfigId{
		WantConfigId: uint32(c.cfg.Now().Unix()),
	}})
}

func (c *Client) handle(fr *mtproto.FromRadio) {
	c.mu.Lock()
	c.lastRx = c.cfg.Now()
	cb := c.onPacket
	switch k := fr.PayloadVariant.(type) {
	case *mtproto.FromRadio_MyInfo:
		c.myNodeNum = k.MyInfo.GetMyNodeNum()
	case *mtproto.FromRadio_NodeInfo:
		c.upsertNodeInfo(k.NodeInfo)
	case *mtproto.FromRadio_ConfigCompleteId:
		c.configOK = true
	case *mtproto.FromRadio_Packet:
		p := k.Packet
		if f := p.GetFrom(); f != 0 {
			c.lastSeen[f] = c.cfg.Now()
		}
		if dec := p.GetDecoded(); dec != nil {
			// Positions learned over the air are live-nodedb truth:
			// firmware nodedb dumps lag (or, on headless nodes with a
			// dead GPS provider, never move at all), but every
			// POSITION_APP we relay/observe updates our map view
			// immediately — same signal the official apps use.
			if dec.GetPortnum() == mtproto.PortNum_POSITION_APP && p.GetFrom() != 0 {
				var pos mtproto.Position
				if err := proto.Unmarshal(dec.GetPayload(), &pos); err == nil && (pos.GetLatitudeI() != 0 || pos.GetLongitudeI() != 0) {
					if rec, ok := c.nodes[p.GetFrom()]; ok {
						rec.Lat = float64(pos.GetLatitudeI()) / 1e7
						rec.Lon = float64(pos.GetLongitudeI()) / 1e7
					}
				}
			}
		}
		if dec := p.GetDecoded(); dec != nil && cb != nil {
			pk := Packet{
				From:    p.GetFrom(),
				To:      p.GetTo(),
				Portnum: uint32(dec.GetPortnum()),
				Payload: dec.GetPayload(),
				SNR:     p.GetRxSnr(),
				RSSI:    p.GetRxRssi(),
				WantAck: p.GetWantAck(),
			}
			c.mu.Unlock()
			cb(pk)
			return
		}
	}
	c.mu.Unlock()
}

func (c *Client) upsertNodeInfo(ni *mtproto.NodeInfo) {
	if ni == nil || ni.GetNum() == 0 {
		return
	}
	rec, ok := c.nodes[ni.GetNum()]
	if !ok {
		rec = &NodeRecord{Num: ni.GetNum(), Battery: -1}
		c.nodes[ni.GetNum()] = rec
	}
	if u := ni.GetUser(); u != nil {
		if u.GetLongName() != "" {
			rec.LongName = u.GetLongName()
		}
		if u.GetShortName() != "" {
			rec.ShortName = u.GetShortName()
		}
	}
	if pos := ni.GetPosition(); pos != nil {
		// latitude_i/longitude_i are degrees * 1e7.
		if pos.GetLatitudeI() != 0 {
			rec.Lat = float64(pos.GetLatitudeI()) / 1e7
		}
		if pos.GetLongitudeI() != 0 {
			rec.Lon = float64(pos.GetLongitudeI()) / 1e7
		}
	}
	rec.SNR = float64(ni.GetSnr())
	if dm := ni.GetDeviceMetrics(); dm != nil && dm.BatteryLevel != nil {
		rec.Battery = int32(dm.GetBatteryLevel())
	}
	if t := ni.GetLastHeard(); t != 0 {
		rec.LastHeard = time.Unix(int64(t), 0)
	}
}

// nextPacketID mirrors the firmware's "partially randomized packet
// id". Never originate id=0: receivers keep a recent-id duplicate
// cache, so the first id-0 packet passes and every later one is
// silently dropped as an echo.
func (c *Client) nextPacketID() uint32 {
	for attempt := 0; attempt < 8; attempt++ {
		var b [4]byte
		if _, err := crand.Read(b[:]); err != nil {
			break
		}
		if id := binary.BigEndian.Uint32(b[:]); id != 0 {
			return id
		}
	}
	return uint32(c.cfg.Now().UnixNano())
}

// SendNodeinfoPing asks the attached node to immediately rebroadcast
// its own nodeinfo (ToRadio.heartbeat nonce=1 — an upstream firmware
// affordance). Freshly (re)provisioned nodes hold stale identities in
// everyone else's nodedb, and 2.6-style DMs are encrypted with the
// destination's *public key*: until the updated nodeinfo — key
// included — reaches the air, peers "refuse to send legacy DM" with
// PKC_ERROR. Pair with a peer-side nodeinfo request to unblock.
func (c *Client) SendNodeinfoPing() error {
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Heartbeat{
		Heartbeat: &mtproto.Heartbeat{Nonce: 1},
	}})
}

// SendText sends a UTF-8 text message (TEXT_MESSAGE_APP) to node
// (0 = broadcast). Returns after the frame is written; delivery ACKs
// arrive as ROUTING_APP packets via onPacket.
func (c *Client) SendText(to uint32, text string) error {
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Packet{Packet: &mtproto.MeshPacket{
		Id:       c.nextPacketID(),
		To:       to,
		WantAck:  to != 0,
		Priority: mtproto.MeshPacket_RELIABLE,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: mtproto.PortNum_TEXT_MESSAGE_APP,
			Payload: []byte(text),
		}},
	}}})
}

// SendRaw sends an arbitrary payload on a portnum to node (0 =
// broadcast).
// SendRaw sends payload on portnum to `to` (0 = broadcast), requesting
// an ack (and hence firmware retransmission) for unicasts. See
// SendRawAck when retransmission is counterproductive — e.g. periodic
// POSITION updates on meshzerod, whose PacketHistory slot reuse can
// recycle a pending retransmit's payload (a later push then reaches the
// peer under an earlier packet's id with stale bytes).
func (c *Client) SendRaw(to uint32, portnum mtproto.PortNum, payload []byte) error {
	return c.SendRawAck(to, portnum, payload, to != 0)
}

// SendRawAck is SendRaw with explicit ack/retransmit control.
func (c *Client) SendRawAck(to uint32, portnum mtproto.PortNum, payload []byte, wantAck bool) error {
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Packet{Packet: &mtproto.MeshPacket{
		Id:       c.nextPacketID(),
		To:       to,
		WantAck:  wantAck,
		Priority: mtproto.MeshPacket_RELIABLE,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: portnum,
			Payload: payload,
		}},
	}}})
}

// SendAdmin delivers an AdminMessage to node (use MyNode()'s num to
// configure the locally-attached node over its own serial console).
func (c *Client) SendAdmin(to uint32, am *mtproto.AdminMessage) error {
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	blob, err := proto.Marshal(am)
	if err != nil {
		return err
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Packet{Packet: &mtproto.MeshPacket{
		To:       to,
		WantAck:  true,
		Priority: mtproto.MeshPacket_RELIABLE,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: mtproto.PortNum_ADMIN_APP,
			Payload: blob,
		}},
	}}})
}

// NameFor returns the long name (falling back to short, then hex of
// the node number) from the node DB.
func (c *Client) NameFor(num uint32) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.nodes[num]; ok {
		if r.LongName != "" {
			return r.LongName
		}
		if r.ShortName != "" {
			return r.ShortName
		}
	}
	return fmt.Sprintf("!%08x", num)
}

func (c *Client) send(p Port, tr *mtproto.ToRadio) error {
	b, err := proto.Marshal(tr)
	if err != nil {
		return err
	}
	frame, err := encodeFrame(b)
	if err != nil {
		return err
	}
	_, err = p.Write(frame)
	return err
}

// Nodes returns a snapshot of the node DB (excluding the attached
// node itself).
func (c *Client) Nodes() []NodeRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]NodeRecord, 0, len(c.nodes))
	for num, r := range c.nodes {
		if num == c.myNodeNum {
			continue
		}
		out = append(out, *r)
	}
	return out
}

// NodeByNum returns the raw nodedb record for num, including the
// attached node itself (which Nodes() deliberately omits).
func (c *Client) NodeByNum(num uint32) (NodeRecord, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.nodes[num]; ok {
		return *r, true
	}
	return NodeRecord{}, false
}

// MyNode reports the locally-attached node's number, whether the
// config handshake completed, and the last FromRadio activity.
// LastSeen returns the instant we last overheard an over-the-air
// packet originated by num, or the zero time if never.
func (c *Client) LastSeen(num uint32) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastSeen[num]
}

// Connected reports a live serial session that completed its config
// handshake with the node.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.port != nil && c.configOK
}

func (c *Client) MyNode() (num uint32, configOK bool, lastRx time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.myNodeNum, c.configOK, c.lastRx
}
