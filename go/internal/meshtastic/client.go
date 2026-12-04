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
	"sync/atomic"
	"context"
	crand "crypto/rand"
	binary "encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"github.com/jbutlerdev/tether/go/internal/radio"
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
	// PosLive marks a position learned from an overheard
	// POSITION_APP packet. Those beat nodedb dumps: the periodic
	// want_config re-dump replays the firmware's (possibly stale,
	// e.g. headless node with a dead GPS provider) cached
	// position and silently reverts the live one.
	PosLive bool `json:"-"`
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
	// HeartbeatInterval between ToRadio{heartbeat} keepalives while
	// the session is open (default 200s). The firmware's serial
	// console treats a client silent past its connection timeout as
	// gone and closes the session (stock 15 min; lab fork 6 min) —
	// ANY ToRadio refreshes it, and the firmware answers a heartbeat
	// with a queueStatus, which is free send-backpressure telemetry.
	HeartbeatInterval time.Duration
	// OnPosition fires for every overheard POSITION_APP with a
	// usable fix. t is the packet's own timestamp when the sending
	// node's clock looked sane (so an on-node backlog replayed after
	// reconnect lands on the historical timeline, not "now"), else
	// arrival time. Used by the history store.
	OnPosition func(PositionObs)
	// Logf receives operational notices (keepalive/reopen events).
	// nil silences them.
	Logf func(format string, args ...any)
	// StallEscalate, when set, is called after each forced reopen
	// from the keepalive watchdog. Hosts use it for recovery that
	// the library cannot do (USBDEVFS_RESET on a TinyUSB stack that
	// has stopped servicing endpoints entirely). Called from a
	// goroutine; must be safe to call repeatedly.
	StallEscalate func()
}

func (c *Client) logf(format string, args ...any) {
	if c.cfg.Logf != nil {
		c.cfg.Logf(format, args...)
	}
}

// PositionObs is one overheard position for the history sink.
type PositionObs struct {
	Node   uint32
	Lat    float64
	Lon    float64
	Alt    int32
	At     time.Time
	SNR    float32
	Source string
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
	// nodeCfg is the node's own Config stream (region, PHY, position)
	// captured during the want_config handshake; nil until seen.
	// The firmware streams one section per FromRadio record, so we
	// merge per-section instead of keeping only the last one.
	nodeCfg *mtproto.Config
	cfgLora *mtproto.Config_LoRaConfig
	cfgPos  *mtproto.Config_PositionConfig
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

	c.mu.Lock()
	c.port = p
	c.configOK = false
	// Fresh liveness slate per session: the watchdog measures silence
	// from THIS attempt's start, so a stale lastRx from a previous
	// (wedged) session can't make it condemn a session before its
	// handshake even had a chance. A healthy device answers
	// want_config in milliseconds.
	c.lastRx = c.cfg.Now()
	c.mu.Unlock()

	// Keepalive: without it a merely-idle client (quiet mesh, no
	// sends) is declared gone by the firmware console timeout and
	// the session goes deaf until re-handshake.
	hb := c.cfg.HeartbeatInterval
	if hb <= 0 {
		hb = 200 * time.Second
	}
	// sentAt tracks whether our keepalives are going out; paired
	// with lastRx it proves DIRECTION of a stall: we wrote a healthy
	// keepalive and the device has answered nothing for three whole
	// rounds => the console is wedged (stock nRF52 TinyUSB OUT/IN
	// race that our custom bridge firmware's yield-fix exists for).
	// Reopening the fd is the cheap unwedge; if reopen does not
	// help, the Start loop's reconnect does.
	var sentAt atomic.Int64
	go func() {
		t := time.NewTicker(hb)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				go func() {
					// Detached: on the TinyUSB wedge p.Write blocks
					// in the kernel forever; the ticker must keep
					// ticking (and the watchdog keep judging).
					if err := c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Heartbeat{
						Heartbeat: &mtproto.Heartbeat{},
					}}); err == nil {
						sentAt.Store(time.Now().UnixNano())
					} else {
						c.logf("keepalive write failed: %v", err)
					}
				}()
			}
		}
	}()
	go func() {
		t := time.NewTicker(hb / 2)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// Host-side liveness ping: a ToRadio write from a
				// FRESH fd. Writes queue in the kernel even when the
				// wedged OUT pipe never drains them, so writes cannot
				// prove anything; the PROOF is the queueStatus the
				// firmware answers a live heartbeat with, landing in
				// our reader (lastRx). No answer for 3+ rounds means
				// the link is dead in at least one direction —
				// reopen and re-handshake from scratch.
				_, _, rx := c.MyNode()
				if time.Since(rx) > 3*hb {
					// Ping from a FRESH fd — detached, because on a
					// wedged device even the write can block in the
					// kernel and the watchdog tick must survive it.
					if c.cfg.OpenPort != nil {
						go func() {
							pp, err := c.cfg.OpenPort()
							if err != nil {
								return
							}
							_ = c.send(pp, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Heartbeat{
								Heartbeat: &mtproto.Heartbeat{},
							}})
							if pc, ok := pp.(io.Closer); ok {
								time.Sleep(5 * time.Second)
								_ = pc.Close()
							}
						}()
					}
				}
				// One full round after the first ping: no queueStatus
				// answer means the link is done; close the session fd
				// (also detached — Close can wait on pending URBs).
				if time.Since(rx) > 4*hb {
					c.logf("meshtastic: console silent past keepalive window, forcing reopen")
					go func() { _ = p.Close() }()
					if c.cfg.StallEscalate != nil {
						go c.cfg.StallEscalate()
					}
					return
				}
			}
		}
	}()

	// Goodbye matters on serial: the firmware cannot see us leave, so
	// without ToRadio{disconnect} it holds the single console seat
	// open for SERIAL_CONNECTION_TIMEOUT (15 min of "no config" for
	// every next client). The protobuf comment says it outright:
	// "useful for serial links where there is no hardware/protocol
	// based notification that the client has dropped the link".
	// Best-effort: a dead link just errors, same as no goodbye.
	defer func() {
		_ = c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Disconnect{Disconnect: true}})
		p.Close()
	}()

	if err := c.requestConfig(p); err != nil {
		return err
	}

	dec := newFrameDecoder(p)
	// Validate every candidate frame as a FromRadio before accepting it:
	// log-noisy nodes (ThinkNode USB-UART) emit bytes that mimic frame
	// headers, and a trusted false header silently eats real frames.
	dec.validate = func(b []byte) bool {
		var fr mtproto.FromRadio
		return proto.Unmarshal(b, &fr) == nil
	}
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
	// Position observations are QUEUED, not delivered under the lock:
	// the sink (tetherd's history store) re-enters the client via
	// NameFor(), and sync.Mutex is not reentrant — delivering inline
	// deadlocks the reader holding c.mu, freezing lastRx updates, the
	// keepalive watchdog and the whole session (the bug that hid
	// behind "rx fresh but nothing decoded" for an evening).
	var obs []PositionObs
	switch k := fr.PayloadVariant.(type) {
	case *mtproto.FromRadio_MyInfo:
		c.myNodeNum = k.MyInfo.GetMyNodeNum()
	case *mtproto.FromRadio_Config:
		if c.nodeCfg == nil {
			c.nodeCfg = &mtproto.Config{}
		}
		switch k2 := k.Config.GetPayloadVariant().(type) {
		case *mtproto.Config_Lora:
			c.cfgLora = k2.Lora
		case *mtproto.Config_Position:
			c.cfgPos = k2.Position
		}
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
					rec, ok := c.nodes[p.GetFrom()]
					if !ok {
						rec = &NodeRecord{Num: p.GetFrom(), Battery: -1}
						c.nodes[p.GetFrom()] = rec
					}
					rec.Lat = float64(pos.GetLatitudeI()) / 1e7
					rec.Lon = float64(pos.GetLongitudeI()) / 1e7
					rec.PosLive = true
					at := time.Now()
					if t := pos.GetTime(); t > 1577836800 { // 2020-01-01
						at = time.Unix(int64(t), 0)
					}
					obs = append(obs, PositionObs{
						Node: p.GetFrom(),
						Lat:  rec.Lat, Lon: rec.Lon,
						Alt: int32(pos.GetAltitude()),
						At:  at, SNR: p.GetRxSnr(), Source: "air",
					})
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
			c.deliverObs(obs)
			cb(pk)
			return
		}
	}
	c.mu.Unlock()
	c.deliverObs(obs)
}

// deliverObs hands queued position observations to the sink. MUST be
// called with c.mu NOT held.
func (c *Client) deliverObs(obs []PositionObs) {
	if c.cfg.OnPosition == nil {
		return
	}
	for _, o := range obs {
		c.cfg.OnPosition(o)
	}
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
	if pos := ni.GetPosition(); pos != nil && !rec.PosLive {
		// latitude_i/longitude_i are degrees * 1e7. Air-learned
		// positions (PosLive) win: dumps replay stale firmware
		// caches (anchor re-broadcast its boot-time fix for days).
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
		HopLimit: c.hopLimit(),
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
		HopLimit: c.hopLimit(),
		To:       to,
		WantAck:  wantAck,
		Priority: mtproto.MeshPacket_RELIABLE,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: portnum,
			Payload: payload,
		}},
	}}})
}

// hopLimit returns the LoRa hop_limit from the node's own config (filled
// at config_complete), defaulting to 3. Firmware only backfills hop_limit
// for API packets that set want_ack (Router.cpp: RX_SRC_USER && want_ack &&
// hop_limit == 0), so wantAck=false injections with hop 0 never reach the
// air — a silent killer for background broadcasts (position heartbeats,
// neighbour info). Stamp it ourselves.
func (c *Client) hopLimit() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfgLora != nil && c.cfgLora.GetHopLimit() > 0 {
		return c.cfgLora.GetHopLimit()
	}
	return 3
}

// MyNodeNum returns the attached node's number (0 before handshake).
func (c *Client) MyNodeNum() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.myNodeNum
}

// SendNeighborInfoRequest injects a port-71 (NEIGHBORINFO_APP) packet
// with want_response set. Any node that answers it registers the
// requester in its neighbour table (handleReceivedProtobuf ->
// updateNeighbors), and its reply registers us on their screen — the
// bootstrap for freshly-flashed nodes whose table starts empty and
// whose scheduled broadcasts stay silent while empty (and are floored
// at 4 h anyway by min_neighbor_info_broadcast_secs).
func (c *Client) SendNeighborInfoRequest(to uint32) error {
	blob, _ := proto.Marshal(&mtproto.NeighborInfo{})
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Packet{Packet: &mtproto.MeshPacket{
		Id:       c.nextPacketID(),
		HopLimit: c.hopLimit(),
		To:       to,
		Priority: mtproto.MeshPacket_BACKGROUND,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum:      mtproto.PortNum_NEIGHBORINFO_APP,
			Payload:      blob,
			WantResponse: true,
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

// NodeConfig returns the node's own config (region, PHY, position)
// captured during the want_config handshake; nil until it arrives.
func (c *Client) NodeConfig() *mtproto.Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nodeCfg == nil && (c.cfgLora != nil || c.cfgPos != nil) {
		c.nodeCfg = &mtproto.Config{}
	}
	if c.nodeCfg != nil {
		if c.cfgLora != nil {
			c.nodeCfg.PayloadVariant = &mtproto.Config_Lora{Lora: c.cfgLora}
		} else if c.cfgPos != nil {
			c.nodeCfg.PayloadVariant = &mtproto.Config_Position{Position: c.cfgPos}
		}
	}
	return c.nodeCfg
}

// NodeLoRa / NodePos return the merged per-section config directly.
func (c *Client) NodeLoRa() *mtproto.Config_LoRaConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfgLora
}

func (c *Client) NodePos() *mtproto.Config_PositionConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfgPos
}

func (c *Client) MyNode() (num uint32, configOK bool, lastRx time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.myNodeNum, c.configOK, c.lastRx
}

// SendNodeinfoRequest broadcasts a NODEINFO_APP packet with
// want_response set — the firmware's "everybody check in" signal.
// Every node that hears it unicasts its own nodeinfo back to us
// (NodeInfoModule::handleReceivedProtobuf replies path), which lights
// up our console liveness immediately instead of waiting for the next
// 15-min telemetry cycle. Peers dedupe replies per requester on a
// 12-hour window, so repeat requests within that window still only
// refresh their "heard from you" (they hear the request itself) but
// may not re-answer.
//
// The payload is our own User record: the receiver's is_licensed
// mismatch guard drops requests otherwise, and the coerced id keeps
// the reply path pointed at us.
func (c *Client) SendNodeinfoRequest() error {
	c.mu.Lock()
	p := c.port
	c.mu.Unlock()
	if p == nil {
		return errors.New("meshtastic: not connected")
	}
	myNum, _, _ := c.MyNode()
	name := c.NameFor(myNum)
	if name == "" {
		name = "Tether Bridge"
	}
	user := &mtproto.User{
		Id:       fmt.Sprintf("!%08x", myNum),
		LongName: name,
	}
	blob, err := proto.Marshal(user)
	if err != nil {
		return err
	}
	return c.send(p, &mtproto.ToRadio{PayloadVariant: &mtproto.ToRadio_Packet{Packet: &mtproto.MeshPacket{
		Id:       c.nextPacketID(),
		HopLimit: c.hopLimit(),
		To:       0xFFFFFFFF,
		Priority: mtproto.MeshPacket_BACKGROUND,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum:      mtproto.PortNum_NODEINFO_APP,
			Payload:      blob,
			WantResponse: true,
		}},
	}}})
}

// SetTimeOnce briefly attaches to a node's console and sends
// set_time_only (serial admin needs no authorization), then hangs up.
// This is the ONLY way to heal the clock of ESP32 nodes without a
// battery-backed RTC: 2.7 rejects every OTA AdminMessage unless it is
// PKC-authorized (legacy admin is disabled), so a power-cycled
// handheld's RTC stays at 1970 forever over the air — which stamps
// every last_heard near-1970 and leaves its screen showing "0 online"
// even while it hears the fleet every minute. Built on the exact
// attach path meshconfig uses (NewBridge/Init), and Close releases the
// single PhoneAPI seat when done.
func SetTimeOnce(path string, baud int) error {
	b, err := NewBridge(BridgeCfg{Port: path, Baud: baud, InitGrace: 12 * time.Second})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := b.Init(ctx, radio.Preset{}); err != nil {
		b.Close()
		return err
	}
	defer b.Close()
	num := b.client.MyNodeNum()
	if num == 0 {
		return errors.New("meshtastic: SetTimeOnce: no my_info")
	}
	am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetTimeOnly{
		SetTimeOnly: uint32(time.Now().Unix()),
	}}
	if err := b.client.SendAdmin(num, am); err != nil {
		return err
	}
	time.Sleep(400 * time.Millisecond) // let the firmware drain the frame
	return nil
}
// NeighborSeed is one entry of the operator-asserted fleet neighbour
// table (node number + nominal SNR).
type NeighborSeed struct {
	Num uint32
	Snr float32
}

// DockHeal is SetTimeOnce plus a neighbour-table injection: one short
// console session leaves a docked node clock-synced AND with a fresh
// neighbour broadcast (its internal neighbor_info loop is unreliable
// on some builds — the module reports enabled yet never sends
// port-71, so the fleet consoles never count it as heard; the dock
// injects the table through the API instead, same mechanism as
// tether-nbrinject).
func DockHeal(path string, baud int, nbrs []NeighborSeed) error {
	b, err := NewBridge(BridgeCfg{Port: path, Baud: baud, InitGrace: 12 * time.Second})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := b.Init(ctx, radio.Preset{}); err != nil {
		b.Close()
		return err
	}
	defer b.Close()
	c := b.client
	num := c.MyNodeNum()
	if num == 0 {
		return errors.New("meshtastic: DockHeal: no my_info")
	}
	am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetTimeOnly{
		SetTimeOnly: uint32(time.Now().Unix()),
	}}
	if err := c.SendAdmin(num, am); err != nil {
		return err
	}
	if len(nbrs) > 0 {
		now := uint32(time.Now().Unix())
		list := make([]*mtproto.Neighbor, 0, len(nbrs))
		for _, n := range nbrs {
			if n.Num == num {
				continue // do not list oneself as own neighbour
			}
			list = append(list, &mtproto.Neighbor{
				NodeId: n.Num, Snr: n.Snr, LastRxTime: now,
			})
		}
		blob, _ := proto.Marshal(&mtproto.NeighborInfo{Neighbors: list, LastSentById: num})
		if err := c.SendRawAck(0xFFFFFFFF, mtproto.PortNum_NEIGHBORINFO_APP, blob, false); err != nil {
			return err
		}
	}
	time.Sleep(400 * time.Millisecond) // let the firmware drain the frames
	return nil
}

// SetPositionSink installs the history sink after construction (the
// bus/store only exists once the daemon is wired). Call before Start,
// or from a quiescent point; it mutates cfg under the client lock.
func (c *Client) SetPositionSink(fn func(PositionObs)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.OnPosition = fn
}
