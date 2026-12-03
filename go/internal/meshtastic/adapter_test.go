package meshtastic

import (
	"bytes"
	"context"
	"testing"
	"time"

	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	mtradio "github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/internal/webui"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
	"google.golang.org/protobuf/proto"
)

// handshakedFake returns a fakeNode that immediately completes the
// want_config handshake.
func handshakedFake() *fakeNode {
	fn := newFake()
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 0xAA}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_ConfigCompleteId{ConfigCompleteId: 1}})
	return fn
}

func TestBridgeInitSendReceive(t *testing.T) {
	fn := handshakedFake()
	b := &Bridge{
		cfg:    BridgeCfg{Port: "x", Now: func() time.Time { return time.Unix(5000, 0) }},
		pkts:   make(chan Packet, 8),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatal(err)
	}

	// Send an envelope -> frame on the wire with portnum 260.
	// (Regression: packet id must be randomized; id=0 gets eaten by
	// the receiver's duplicate cache after the first packet.)
	go func() {
		env := &protocolpb.Envelope{
			SenderId: &protocolpb.NodeId{Value: 2},
			Payload:  []byte("payload-bytes"),
		}
		if err := b.Send(ctx, env); err != nil {
			t.Errorf("send: %v", err)
		}
	}()
	// drain until a MeshPacket frame shows up (Init sent want_config first)
	var pk *mtproto.MeshPacket
	for deadline := time.Now().Add(2 * time.Second); pk == nil && time.Now().Before(deadline); {
		wire := <-fn.w
		f, err := DecodeOne(bytes.NewReader(wire))
		if err != nil {
			t.Fatal(err)
		}
		var tr mtproto.ToRadio
		if err := proto.Unmarshal(f, &tr); err != nil {
			t.Fatal(err)
		}
		pk = tr.GetPacket()
	}
	if pk == nil {
		t.Fatal("not a packet frame")
	}
	d := pk.GetDecoded()
	if d == nil || uint32(d.GetPortnum()) != uint32(TetherPortnum) {
		t.Fatalf("portnum: %+v", d)
	}
	var env protocolpb.Envelope
	if err := proto.Unmarshal(d.GetPayload(), &env); err != nil {
		t.Fatal(err)
	}
	if string(env.Payload) != "payload-bytes" {
		t.Fatalf("payload roundtrip: %q", env.Payload)
	}

	// Inbound tether packet -> Receive decodes the envelope.
	blob, _ := proto.Marshal(&protocolpb.Envelope{Payload: []byte("up")})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{Packet: &mtproto.MeshPacket{
		From: 0xBB,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: TetherPortnum, Payload: blob,
		}},
	}}})
	got, err := b.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Payload) != "up" {
		t.Fatalf("receive: %q", got.Payload)
	}

	if err := b.SetChannel(ctx, mtradio.Channel{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBridgeRadioNodes(t *testing.T) {
	now := time.Unix(100000, 0)
	b := &Bridge{cfg: BridgeCfg{Now: func() time.Time { return now }}}
	b.client = New(Config{OpenPort: func() (Port, error) { return nil, context.Canceled }, Now: func() time.Time { return now }})
	b.client.upsertNodeInfo(&mtproto.NodeInfo{
		Num:       7,
		User:      &mtproto.User{LongName: "LilyGo MVS", ShortName: "MVS"},
		LastHeard: uint32(now.Unix()),
	})
	b.client.upsertNodeInfo(&mtproto.NodeInfo{
		Num: 8, User: &mtproto.User{LongName: "old node"},
		LastHeard: uint32(now.Add(-time.Hour).Unix()),
	})
	nodes := b.RadioNodes(10 * time.Minute)
	if len(nodes) != 2 {
		t.Fatalf("nodes: %d", len(nodes))
	}
	var alive, dead int
	for _, n := range nodes {
		if n.Alive {
			alive++
			if n.Name != "LilyGo MVS" {
				t.Fatalf("wrong alive node: %+v", n)
			}
		} else {
			dead++
		}
	}
	if alive != 1 || dead != 1 {
		t.Fatalf("alive=%d dead=%d", alive, dead)
	}
}

func TestBridgeTextCallbackAndOverflow(t *testing.T) {
	seen := make(chan string, 2)
	fn := handshakedFake()
	b := &Bridge{
		cfg:    BridgeCfg{Now: time.Now, OnText: func(from uint32, name, text string) { seen <- name + ":" + text }},
		pkts:   make(chan Packet, 1),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatal(err)
	}
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{NodeInfo: &mtproto.NodeInfo{
		Num: 0xBB, User: &mtproto.User{LongName: "Handheld"},
	}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{Packet: &mtproto.MeshPacket{
		From: 0xBB,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: mtproto.PortNum_TEXT_MESSAGE_APP, Payload: []byte("mic check"),
		}},
	}}})
	select {
	case got := <-seen:
		if got != "Handheld:mic check" {
			t.Fatalf("text sink: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnText not called")
	}

	// a well-formed tether envelope still flows after the text packet
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{Packet: &mtproto.MeshPacket{
		From: 0xBB,
		PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
			Portnum: TetherPortnum,
			Payload: mustMarshalEnv(t),
		}},
	}}})
	if got, err := b.Receive(ctx); err != nil || string(got.Payload) != "good" {
		t.Fatalf("receive: %v %v", got, err)
	}
}

func mustMarshalEnv(t *testing.T) []byte {
	t.Helper()
	b, err := proto.Marshal(&protocolpb.Envelope{Payload: []byte("good")})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBridgeLivenessHeartbeats(t *testing.T) {
	now := time.Unix(7000, 0)
	fn := handshakedFake() // my_info(0xAA) + config_complete
	b := &Bridge{
		cfg:    BridgeCfg{Port: "x", Now: func() time.Time { return now }},
		pkts:   make(chan Packet, 8),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }, Now: func() time.Time { return now }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatal(err)
	}
	// Nodedb dump WITHOUT last_heard (as modern firmware sends), plus
	// an encrypted (undecodable) packet from the peer: the liveness
	// signal must come from observing the packet, not the DB.
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{
		NodeInfo: &mtproto.NodeInfo{Num: 0xAA, User: &mtproto.User{LongName: "Tether Bridge"}}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_NodeInfo{
		NodeInfo: &mtproto.NodeInfo{Num: 0x42, User: &mtproto.User{LongName: "Tether MVS"}}}})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{
		Packet: &mtproto.MeshPacket{From: 0x42, To: 0xFFFFFFFF}}})

	deadline := time.Now().Add(2 * time.Second)
	for b.client.LastSeen(0x42).IsZero() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if b.client.LastSeen(0x42).IsZero() {
		t.Fatal("encrypted packet did not register as liveness")
	}
	if b.LastRx().IsZero() {
		t.Fatal("LastRx zero after session traffic")
	}

	nodes := map[uint32]webui.RadioNode{}
	for _, n := range b.RadioNodes(10 * time.Minute) {
		nodes[n.Num] = n
	}
	mvs, ok := nodes[0x42]
	if !ok || !mvs.Alive {
		t.Fatalf("peer not alive from observed packets: %+v", nodes[0x42])
	}
	if !mvs.LastHeard.Equal(now) {
		t.Fatalf("peer last_heard = %v, want %v", mvs.LastHeard, now)
	}
	bridge, ok := nodes[0xAA]
	if !ok || !bridge.Alive {
		t.Fatalf("attached node not alive while session connected: %+v", nodes[0xAA])
	}
}

func TestSendPacketIDsAreRandomized(t *testing.T) {
	fn := handshakedFake()
	b := &Bridge{
		cfg:    BridgeCfg{Port: "x", Now: func() time.Time { return time.Unix(6000, 0) }},
		pkts:   make(chan Packet, 8),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatal(err)
	}
	if err := b.client.SendText(0x99, "one"); err != nil {
		t.Fatal(err)
	}
	if err := b.client.SendText(0x99, "two"); err != nil {
		t.Fatal(err)
	}
	var ids []uint32
	for deadline := time.Now().Add(2 * time.Second); len(ids) < 2 && time.Now().Before(deadline); {
		wire := <-fn.w
		f, err := DecodeOne(bytes.NewReader(wire))
		if err != nil {
			continue
		}
		var tr mtproto.ToRadio
		if err := proto.Unmarshal(f, &tr); err != nil {
			continue
		}
		if p := tr.GetPacket(); p != nil && p.GetDecoded() != nil {
			ids = append(ids, p.GetId())
		}
	}
	if len(ids) != 2 {
		t.Fatalf("saw %d wire packets", len(ids))
	}
	for _, id := range ids {
		if id == 0 {
			t.Fatal("packet id 0 — duplicate-cache food")
		}
	}
	if ids[0] == ids[1] {
		t.Fatalf("packet ids repeat: %x", ids[0])
	}
}

func TestPresencePacket(t *testing.T) {
	mk := func(lat, lon float64) *Bridge {
		b, err := NewBridge(BridgeCfg{Port: "/dev/null", Now: func() time.Time { return time.Unix(1796167228, 0) }})
		if err != nil {
			t.Fatal(err)
		}
		b.cfg.Lat, b.cfg.Lon = lat, lon
		return b
	}
	// Fixed station: full position, LOC_MANUAL so peers trust it.
	blob, err := mk(42.0546, -71.1010).presencePacket()
	if err != nil {
		t.Fatal(err)
	}
	var p mtproto.Position
	if err := proto.Unmarshal(blob, &p); err != nil {
		t.Fatal(err)
	}
	if p.GetLatitudeI() != 420546000 || p.GetLongitudeI() != -711010000 || p.GetTime() != 1796167228 {
		t.Fatalf("fixed presence: %+v", &p)
	}
	if p.GetLocationSource() != mtproto.Position_LOC_MANUAL {
		t.Fatalf("location source: %v", p.GetLocationSource())
	}
	// Unconfigured: time-only presence, zero coords (never fake a spot).
	blob, err = mk(0, 0).presencePacket()
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(blob, &p); err != nil {
		t.Fatal(err)
	}
	if p.GetLatitudeI() != 0 || p.GetLongitudeI() != 0 || p.GetTime() == 0 {
		t.Fatalf("time-only presence: %+v", &p)
	}
}

// TestBridgeInitStaleSessionTolerance reproduces the ESP32-S3
// USB-Serial-JTAG trap: a killed client leaves the node's PhoneAPI
// "connected" for ~15 min, during which the node streams my_info but
// never config_complete. The session is fully usable, so Init must
// attach after the grace period instead of failing.
func TestBridgeInitStaleSessionTolerance(t *testing.T) {
	fn := newFake()
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_MyInfo{MyInfo: &mtproto.MyNodeInfo{MyNodeNum: 0xAC}}})
	// deliberately no ConfigCompleteId
	b := &Bridge{
		cfg:    BridgeCfg{Port: "x", InitGrace: 200 * time.Millisecond, Now: time.Now},
		pkts:   make(chan Packet, 8),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatalf("Init should tolerate missing config_complete: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Init waited too long: %v", d)
	}
	if num, _, _ := b.Client().MyNode(); num != 0xAC {
		t.Fatalf("my_info not registered: %x", num)
	}
	_ = b.Close()
}

// Every 15th heartbeat beat must broadcast set_time_only: ESP32 nodes
// without a battery-backed RTC otherwise sit at epoch 0 after a power
// cycle, stamping every last_heard near-1970 — which is exactly why
// the MVS screen showed "0 online" while happily hearing the bridge
// every minute. Nothing else in the firmware heals the clock.
func TestHeartbeatBroadcastsTimeSync(t *testing.T) {
	fn := handshakedFake()
	b := &Bridge{
		cfg:    BridgeCfg{Port: "x"},
		pkts:   make(chan Packet, 8),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatal(err)
	}
	go b.heartbeatLoop(2 * time.Millisecond)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		wire := <-fn.w
		f, err := DecodeOne(bytes.NewReader(wire))
		if err != nil {
			continue
		}
		var tr mtproto.ToRadio
		if err := proto.Unmarshal(f, &tr); err != nil {
			continue
		}
		pk := tr.GetPacket()
		d := pk.GetDecoded()
		if d == nil || d.GetPortnum() != mtproto.PortNum_ADMIN_APP {
			continue
		}
		var am mtproto.AdminMessage
		if err := proto.Unmarshal(d.GetPayload(), &am); err != nil {
			continue
		}
		if am.GetSetTimeOnly() > 1700000000 && pk.GetTo() == 0xFFFFFFFF {
			return // broadcast set_time_only with a sane epoch
		}
	}
	t.Fatal("heartbeat never broadcast set_time_only")
}

// drain discards any pending wire frames without blocking much.
func drain() {
	for {
		select {
		case <-time.After(50 * time.Millisecond):
			return
		default:
		}
	}
}

// CH9102 UART-bridge consoles (ttyUSB*) wire DTR/RTS to GPIO0/EN:
// the wake toggle there is a hardware reset, so attaches to the
// oracle must never touch the modem lines.
func TestWakeConsoleSkipsUartBridges(t *testing.T) {
	if shouldToggleDTR("/dev/ttyUSB0") {
		t.Error("ttyUSB (CH9102 auto-program circuit) must not be toggled")
	}
	if shouldToggleDTR("tcp://10.10.199.144:4403") {
		t.Error("tcp must not toggle")
	}
	if !shouldToggleDTR("/dev/ttyACM1") {
		t.Error("ttyACM (native USB-Serial-JTAG) needs the DTR edge")
	}
}

// The history sink must fire for packets observed AFTER Init (the
// daemon attaches the sink once the bus/store exist, i.e. post-Init).
func TestPositionSinkAfterInit(t *testing.T) {
	fn := handshakedFake()
	b := &Bridge{
		cfg:    BridgeCfg{Port: "x"},
		pkts:   make(chan Packet, 8),
		client: New(Config{OpenPort: func() (Port, error) { return fn, nil }}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Init(ctx, mtradio.Preset{}); err != nil {
		t.Fatal(err)
	}
	obs := make(chan PositionObs, 4)
	b.Client().SetPositionSink(func(o PositionObs) { obs <- o })
	lt, ln, al, tm := int32(420548010), int32(-711010230), int32(30), uint32(1700000000)
	payload, _ := proto.Marshal(&mtproto.Position{
		LatitudeI: &lt, LongitudeI: &ln, Altitude: &al, Time: tm,
	})
	fn.out <- fromRadio(&mtproto.FromRadio{PayloadVariant: &mtproto.FromRadio_Packet{
		Packet: &mtproto.MeshPacket{From: 0xAF90D420, To: 0xFFFFFFFF,
			PayloadVariant: &mtproto.MeshPacket_Decoded{Decoded: &mtproto.Data{
				Portnum: mtproto.PortNum_POSITION_APP, Payload: payload,
			}}},
	}})
	select {
	case o := <-obs:
		if o.Node != 0xAF90D420 || o.Lat != 42.0548010 {
			t.Fatalf("bad obs %+v", o)
		}
		if !o.At.Equal(time.Unix(1700000000, 0)) {
			t.Fatalf("packet time lost: %v", o.At)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sink never fired")
	}
}
