package meshtastic

import (
	"sync"
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"google.golang.org/protobuf/proto"
)

func TestCRC16(t *testing.T) {
	// canonical CCITT-FALSE check value for "123456789"
	if got := crc16CCITT([]byte("123456789")); got != 0x29B1 {
		t.Fatalf("crc16CCITT = %04x, want 29B1", got)
	}
}

func TestFrameRoundtrip(t *testing.T) {
	payload := []byte{0x08, 0x01, 0x12, 0x03, 'a', 'b', 'c'}
	f, err := EncodeOne(payload)
	if err != nil {
		t.Fatal(err)
	}
	if f[0] != 0x94 || f[1] != 0xC3 {
		t.Fatalf("missing magic: %x", f[:2])
	}
	got, err := DecodeOne(bytes.NewReader(f))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("roundtrip: got %x want %x", got, payload)
	}
}

func TestFrameResyncGarbage(t *testing.T) {
	payload := []byte{0x01, 0x02}
	f, _ := EncodeOne(payload)
	// leading garbage + a false magic, then a real frame
	stream := append([]byte("boot log noise \x94\xC3\xFF\xFF junk"), f...)
	got, err := DecodeOne(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("resync failed: %x", got)
	}
}

func TestFrameOversizeLenResync(t *testing.T) {
	good, _ := EncodeOne([]byte{0xAA})
	// a frame advertising an over-max length must be skipped, then the
	// decoder must resynchronise onto the next real frame.
	bad := []byte{0x94, 0xC3, 0xFF, 0xFF, 0xDE, 0xAD}
	stream := append(append([]byte{}, bad...), good...)
	got, err := DecodeOne(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 0xAA {
		t.Fatalf("oversize frame not skipped: %x", got)
	}
}

func TestFrameTooLarge(t *testing.T) {
	if _, err := EncodeOne(make([]byte, maxPayload+1)); err == nil {
		t.Fatal("expected ErrFrameTooLarge")
	}
}

// fakeNode answers want_config with my_info/node_info/config_complete
// and can push arbitrary FromRadio frames, like a real bridge would.
type fakeNode struct {
	r      io.Reader
	w      chan []byte
	out    chan []byte
	closed chan struct{}
	once   sync.Once
}

func newFake() *fakeNode {
	return &fakeNode{w: make(chan []byte, 16), out: make(chan []byte, 16), closed: make(chan struct{})}
}

func (f *fakeNode) Read(p []byte) (int, error) {
	select {
	case <-f.closed:
		return 0, io.ErrClosedPipe
	case b, ok := <-f.out:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, b), nil
	}
}
func (f *fakeNode) Write(p []byte) (int, error) {
	cp := append([]byte{}, p...)
	f.w <- cp
	return len(p), nil
}
func (f *fakeNode) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func fromRadio(fr *mtproto.FromRadio) []byte {
	b, err := proto.Marshal(fr)
	if err != nil {
		panic(err)
	}
	f, err := EncodeOne(b)
	if err != nil {
		panic(err)
	}
	return f
}

func TestClientHandshakeAndNodes(t *testing.T) {
	fn := newFake()
	c := New(Config{OpenPort: func() (Port, error) { return fn, nil }, Now: func() time.Time { return time.Unix(1000, 0) }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pkts := make(chan Packet, 4)
	go c.Start(ctx, func(p Packet) { pkts <- p })

	// client must send want_config
	toFrame := <-fn.w
	var tr mtproto.ToRadio
	f, err := DecodeOne(bytes.NewReader(toFrame))
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(f, &tr); err != nil {
		t.Fatal(err)
	}
	if tr.GetWantConfigId() == 0 {
		t.Fatal("no want_config_id sent")
	}

	// node answers
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 0x11}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{NodeInfo: &mtproto.NodeInfo{
		Num:      0x22,
		User:     &mtproto.User{LongName: "LilyGo MVS", ShortName: "MVS"},
		Position: &mtproto.Position{LatitudeI: proto.Int32(420546600), LongitudeI: proto.Int32(-711010200)},
		Snr:      9.5,
	}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_ConfigCompleteId{ConfigCompleteId: 1000}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{Packet: &mtproto.MeshPacket{
		From: 0x22, To: 0x11,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: mtproto.PortNum_TEXT_MESSAGE_APP,
			Payload: []byte("hello tether"),
		}},
	}}})

	deadline := time.After(2 * time.Second)
	for {
		num, ok, _ := c.MyNode()
		if num == 0x11 && ok {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("handshake not processed: num=%x ok=%v", num, ok)
		case <-time.After(5 * time.Millisecond):
		}
	}

	nodes := c.Nodes()
	if len(nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(nodes))
	}
	n := nodes[0]
	if n.LongName != "LilyGo MVS" || n.ShortName != "MVS" {
		t.Fatalf("node identity: %+v", n)
	}
	if n.Lat < 42.05 || n.Lat > 42.06 || n.Lon > -71.10 || n.Lon < -71.11 {
		t.Fatalf("position decode: %+v", n)
	}
	if n.SNR != 9.5 {
		t.Fatalf("snr: %v", n.SNR)
	}

	select {
	case p := <-pkts:
		if p.Portnum != uint32(mtproto.PortNum_TEXT_MESSAGE_APP) || string(p.Payload) != "hello tether" {
			t.Fatalf("packet: %+v", p)
		}
		if p.From != 0x22 {
			t.Fatalf("from: %x", p.From)
		}
	case <-deadline:
		t.Fatal("no packet delivered")
	}
}

func TestClientReconnects(t *testing.T) {
	var opens int

	c := New(Config{
		RetryInterval: 10 * time.Millisecond,
		OpenPort: func() (Port, error) {
			opens++
			fn := newFake()
			if opens == 1 {
				// first session dies immediately after connect
				fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 1}}})
				close(fn.out)
			} else {
				fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 1}}})
				fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_ConfigCompleteId{ConfigCompleteId: 7}})
			}
			return fn, nil
		},
		Now: func() time.Time { return time.Unix(2000, 0) },
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx, nil)
	deadline := time.After(2 * time.Second)
	for {
		_, ok, _ := c.MyNode()
		if ok && opens >= 2 {
			return // survived the dead session
		}
		select {
		case <-deadline:
			t.Fatalf("did not reconnect (opens=%d)", opens)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestClientSendTextDisconnected(t *testing.T) {
	c := New(Config{OpenPort: func() (Port, error) { return nil, io.EOF }})
	if err := c.SendText(1, "hi"); err == nil {
		t.Fatal("expected not-connected error")
	}
	if got := c.NameFor(0x1234); got != "!00001234" {
		t.Fatalf("NameFor fallback: %q", got)
	}
}

func TestClientBatteryAndName(t *testing.T) {
	fn := newFake()
	c := New(Config{OpenPort: func() (Port, error) { return fn, nil }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx, nil)
	<-fn.w // want_config
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{NodeInfo: &mtproto.NodeInfo{
		Num:           9,
		User:          &mtproto.User{ShortName: "BN"},
		DeviceMetrics: &mtproto.DeviceMetrics{BatteryLevel: proto.Uint32(77)},
	}}})
	deadline := time.After(2 * time.Second)
	for {
		if n := c.NameFor(9); n == "BN" {
			break
		}
		select {
		case <-deadline:
			t.Fatal("node info not processed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	for _, n := range c.Nodes() {
		if n.Num == 9 && n.Battery != 77 {
			t.Fatalf("battery: %d", n.Battery)
		}
	}
}

func TestClientPositionAppUpdatesMap(t *testing.T) {
	fn := newFake()
	c := New(Config{OpenPort: func() (Port, error) { return fn, nil }, Now: func() time.Time { return time.Unix(1500, 0) }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx, nil)
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 0x11}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_ConfigCompleteId{ConfigCompleteId: 1}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{NodeInfo: &mtproto.NodeInfo{
		Num: 0x42, User: &mtproto.User{LongName: "Anchor"}}}})
	pos := &mtproto.Position{LatitudeI: proto.Int32(420546590), LongitudeI: proto.Int32(-711010820)}
	blob, err := proto.Marshal(pos)
	if err != nil {
		t.Fatal(err)
	}
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{Packet: &mtproto.MeshPacket{
		From: 0x42, To: 0xFFFFFFFF,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: mtproto.PortNum_POSITION_APP,
			Payload: blob,
		}},
	}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, n := range c.Nodes() {
			if n.Num == 0x42 && n.Lat != 0 {
				if n.Lat < 42.0546 || n.Lat > 42.0547 || n.Lon > -71.1010 || n.Lon < -71.1011 {
					t.Fatalf("position decode: %+v", n)
				}
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("POSITION_APP never updated the nodedb view")
}

func TestSendNodeinfoRequest(t *testing.T) {
	fn := newFake()
	c := New(Config{OpenPort: func() (Port, error) { return fn, nil }, Now: func() time.Time { return time.Unix(1500, 0) }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx, nil)
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 0x11}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_ConfigCompleteId{ConfigCompleteId: 1}})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok, _ := c.MyNode(); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no handshake")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := c.SendNodeinfoRequest(); err != nil {
		t.Fatal(err)
	}
	var tr *mtproto.ToRadio
	deadline = time.Now().Add(2 * time.Second)
	for tr == nil && time.Now().Before(deadline) {
		select {
		case frame := <-fn.w:
			payload, err := DecodeOne(bytes.NewReader(frame))
			if err != nil {
				continue
			}
			var cand mtproto.ToRadio
			if err := proto.Unmarshal(payload, &cand); err != nil {
				continue
			}
			if pk := cand.GetPacket(); pk != nil && pk.GetDecoded().GetPortnum() == mtproto.PortNum_NODEINFO_APP {
				tr = &cand
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if tr == nil {
		t.Fatal("no NODEINFO_APP ToRadio observed")
	}
	pk := tr.GetPacket()
	if pk.GetTo() != 0xFFFFFFFF {
		t.Fatalf("not broadcast: %08x", pk.GetTo())
	}
	if !pk.GetDecoded().GetWantResponse() {
		t.Fatal("want_response must be set — it is the check-in trigger")
	}
	if pk.GetId() == 0 {
		t.Fatal("rollcall packet id must be randomized")
	}
	var u mtproto.User
	if err := proto.Unmarshal(pk.GetDecoded().GetPayload(), &u); err != nil {
		t.Fatal(err)
	}
	if u.GetId() != "!00000011" {
		t.Fatalf("requester id: %q", u.GetId())
	}
}

// Firmware only backfills hop_limit for API packets that set want_ack
// (Router.cpp), so wantAck=false injections with hop 0 never reach the
// air. The client must stamp HopLimit itself (position heartbeats and
// neighbour-info broadcasts were silently grounded by this for weeks).
func TestClientStampsHopLimit(t *testing.T) {
	c := New(Config{})
	if got := c.hopLimit(); got != 3 {
		t.Fatalf("default hopLimit = %d, want 3", got)
	}
	c.cfgLora = &mtproto.Config_LoRaConfig{HopLimit: 7}
	if got := c.hopLimit(); got != 7 {
		t.Fatalf("hopLimit from config = %d, want 7", got)
	}
}

// The periodic want_config re-dump replays the firmware's cached
// position; it must never revert a position learned from an overheard
// POSITION_APP (this is what kept the anchor pinned to its boot-time
// fix on the console map for days).
func TestNodeInfoDumpDoesNotRevertAirPosition(t *testing.T) {
	fn := newFake()
	c := New(Config{OpenPort: func() (Port, error) { return fn, nil }, Now: func() time.Time { return time.Unix(1500, 0) }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx, nil)
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 0x11}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_ConfigCompleteId{ConfigCompleteId: 1}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{NodeInfo: &mtproto.NodeInfo{
		Num: 0x42, User: &mtproto.User{LongName: "Anchor"}}}})
	good, _ := proto.Marshal(&mtproto.Position{LatitudeI: proto.Int32(420548010), LongitudeI: proto.Int32(-711010230)})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{Packet: &mtproto.MeshPacket{
		From: 0x42, To: 0xFFFFFFFF,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: mtproto.PortNum_POSITION_APP, Payload: good,
		}},
	}}})
	// Later, the same node appears in a nodedb dump with a STALE position.
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{NodeInfo: &mtproto.NodeInfo{
		Num: 0x42, Position: &mtproto.Position{LatitudeI: proto.Int32(420610048), LongitudeI: proto.Int32(-711065600)},
	}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, n := range c.Nodes() {
			if n.Num == 0x42 && n.Lat != 0 {
				if n.Lat > 42.05481 || n.Lat < 42.05480 || n.Lon > -71.101022 || n.Lon < -71.101024 {
					t.Fatalf("stale dump clobbered air position: %+v", n)
				}
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("air POSITION_APP never landed")
}

// The history sink must fire with the PACKET's timestamp (so a fork
// module replaying an offline backlog lands on the historical
// timeline), and fall back to arrival time for implausible clocks.
func TestClientPositionSinkUsesPacketTime(t *testing.T) {
	fn := newFake()
	var got []PositionObs
	c := New(Config{
		OpenPort: func() (Port, error) { return fn, nil },
		OnPosition: func(o PositionObs) { got = append(got, o) },
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Start(ctx, nil) }()

	mk := func(t uint32, lat, lon int32) {
		lt, ln, al := lat, lon, int32(30)
		payload, _ := proto.Marshal(&mtproto.Position{
			LatitudeI: &lt, LongitudeI: &ln, Time: t, Altitude: &al,
		})
		fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{
			Packet: &mtproto.MeshPacket{
				From: 0x1111, To: 0xFFFFFFFF,
				PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
					Portnum: mtproto.PortNum_POSITION_APP, Payload: payload,
				}},
			},
		}})
	}
	mk(1700000000, 420548010, -711010230)   // plausible: packet time wins
	mk(0, 420548011, -711010231)            // no time: arrival time

	deadline := time.Now().Add(3 * time.Second)
	for len(got) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 obs got %d", len(got))
	}
	if !got[0].At.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("packet time not honoured: %v", got[0].At)
	}
	if got[0].Lat != 42.0548010 || got[0].Alt != 30 {
		t.Fatalf("decode mismatch: %+v", got[0])
	}
	if time.Since(got[1].At) > time.Minute {
		t.Fatalf("zero packet time must fall back to now: %v", got[1].At)
	}
}

// An idle session must keep the firmware console alive by itself:
// the client sends ToRadio{heartbeat} on HeartbeatInterval even when
// nobody is transmitting.
func TestClientSendsKeepaliveHeartbeats(t *testing.T) {
	fn := newFake()
	c := New(Config{
		OpenPort:          func() (Port, error) { return fn, nil },
		HeartbeatInterval: 80 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Start(ctx, nil) }()
	seen := time.Now().Add(3 * time.Second)
	found := false
	for time.Now().Before(seen) && !found {
		select {
		case b := <-fn.w:
			// frame body starts after the 94 C3 len16 header;
			// 0x3a = ToRadio field 7 (heartbeat), length-delimited
			if len(b) >= 5 && b[0] == 0x94 && b[1] == 0xC3 && b[4] == 0x3a {
				found = true
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !found {
		t.Fatal("no heartbeat ToRadio written")
	}
}

// The stall watchdog must reopen a console that stopped answering our
// keepalives (stock-firmware TinyUSB OUT/IN wedge): prove it by
// observing a SECOND want_config on the wire after total RX silence.
func TestClientWatchdogReopensStalledConsole(t *testing.T) {
	fn := newFake()
	c := New(Config{
		OpenPort: func() (Port, error) {
			return &oneShotClose{fakeNode: fn}, nil
		},
		HeartbeatInterval: 60 * time.Millisecond,
		RetryInterval:     20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Start(ctx, nil) }()
	wantConfigs := 0
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && wantConfigs < 2 {
		select {
		case b := <-fn.w:
			if len(b) >= 5 && b[0] == 0x94 && b[1] == 0xC3 && b[4] == 0x18 {
				wantConfigs++
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	if wantConfigs < 2 {
		t.Fatalf("watchdog never forced a reopen (want_config count=%d)", wantConfigs)
	}
}

// oneShotClose gives every session() attempt its own closeable
// handle over the shared fake, mimicking fresh fds across reopens.
type oneShotClose struct{ *fakeNode }

func (o *oneShotClose) Close() error {
	o.fakeNode.once.Do(func() { close(o.fakeNode.closed) })
	return nil
}

// The history sink re-enters the client (NameFor). Delivering it
// under c.mu self-deadlocks the reader; the sink contract is
// therefore "called without the lock".
func TestPositionSinkMayReenterClient(t *testing.T) {
	fn := handshakedFake()
	done := make(chan PositionObs, 1)
	var c *Client
	c = New(Config{
		OpenPort: func() (Port, error) { return fn, nil },
		OnPosition: func(o PositionObs) {
			_ = c.NameFor(o.Node) // would deadlock pre-fix
			_ = c.LastSeen(o.Node)
			done <- o
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Start(ctx, nil) }()
	lt, ln, tm := int32(420548010), int32(-711010230), uint32(1700000000)
	payload, _ := proto.Marshal(&mtproto.Position{LatitudeI: &lt, LongitudeI: &ln, Time: tm})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{
		Packet: &mtproto.MeshPacket{From: 0xAF90D420, To: 0xFFFFFFFF,
			PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
				Portnum: mtproto.PortNum_POSITION_APP, Payload: payload,
			}}},
	}})
	select {
	case o := <-done:
		if o.Node != 0xAF90D420 {
			t.Fatalf("bad obs %+v", o)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sink deadlocked (never delivered)")
	}
}
