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
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto" // pkg name is `generated`
	"google.golang.org/protobuf/proto"
)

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

	ticker := time.NewTicker(ConfigRequestInterval)
	defer ticker.Stop()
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
			if err := c.requestConfig(p); err != nil {
				return err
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
func (c *Client) SendRaw(to uint32, portnum mtproto.PortNum, payload []byte) error {
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Packet{Packet: &mtproto.MeshPacket{
		To:       to,
		WantAck:  to != 0,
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
