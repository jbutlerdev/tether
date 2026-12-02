// Package webui implements the tetherd operator web console: a small
// HTTP server that exposes the live connection state of both radios
// (the RAK4631 bridge on the base station and the handheld M5/T3-S3),
// a rolling traffic log of every LoRa envelope in each direction, and
// the STT transcription log (what the voice service heard).
//
// The package is deliberately dependency-free (stdlib + the project's
// own protocol/radio types). State flows in through a Bus (fed by
// TelemetryRadio and the forge pipeline's OnTranscript hook) and
// flows out through /api/state as a JSON snapshot; the single-page
// UI polls that endpoint.
package webui

import (
	"sync"
	"time"
)

// TrafficEntry is one row of the rolling envelope log.
type TrafficEntry struct {
	Time           time.Time `json:"time"`
	Dir            string    `json:"dir"` // "tx" (base→LoRa) or "rx" (LoRa→base)
	MsgType        string    `json:"msg_type"`
	AudioKind      string    `json:"audio_kind,omitempty"`
	SenderID       uint32    `json:"sender_id"`
	TargetID       uint32    `json:"target_id"`
	MessageID      uint32    `json:"message_id"`
	Seq            uint32    `json:"seq"`
	TotalSeqs      uint32    `json:"total_seqs"`
	Bytes          int       `json:"bytes"`
	OK             bool      `json:"ok"`
	Err            string    `json:"err,omitempty"`
	ConversationID string    `json:"conv,omitempty"`
}

// TranscriptEntry is one row of the STT transcription log: an
// uplink mic clip that was decoded and sent to the voice service.
type TranscriptEntry struct {
	Time           time.Time `json:"time"`
	ConversationID string    `json:"conv"`
	MessageID      uint32    `json:"message_id"`
	Text           string    `json:"text"`
	DurationMs     int64     `json:"duration_ms"`
	Error          string    `json:"err,omitempty"`
}

// RadioNode is one live node as seen by the attached Meshtastic
// bridge (the PTP-over-Meshtastic architecture, docs/MESHTASTIC-PTP.md):
// the handheld shows up here the moment its firmware speaks
// Meshtastic; neighbour mesh nodes appear too (useful RF weather).
type RadioNode struct {
	Num       uint32    `json:"num"`
	Name      string    `json:"name"`
	Short     string    `json:"short"`
	SNR       float64   `json:"snr"`
	Battery   int32     `json:"battery"`
	Lat       float64   `json:"lat,omitempty"`
	Lon       float64   `json:"lon,omitempty"`
	LastHeard time.Time `json:"last_heard,omitzero"`
	Alive     bool      `json:"alive"`
}

// BridgeState is the connection state of the base-station radio
// (the RAK4631 bridge behind USB-serial).
type BridgeState struct {
	Connected bool   `json:"connected"`
	Port      string `json:"port"`
	// Error carries why the bridge is offline (e.g. the serial
	// port failed to open at daemon start). Empty while healthy.
	// Sticky: once faulted, synthetic activity never re-asserts
	// liveness — tetherd re-opens the port only on restart.
	Error         string    `json:"error,omitempty"`
	LastFrameAt   time.Time `json:"last_frame_at,omitzero"`
	FramesSent    uint64    `json:"frames_sent"`
	FramesRecv    uint64    `json:"frames_recv"`
	SendErrors    uint64    `json:"send_errors"`
	ReceiveErrors uint64    `json:"receive_errors"`
	LastError     string    `json:"last_error,omitempty"`
}

// M5State is the connection state of the handheld radio as observed
// from the base station (last time we heard anything from it).
type M5State struct {
	LastHeardAt   time.Time `json:"last_heard_at,omitzero"`
	EnvelopesRecv uint64    `json:"envelopes_recv"`
	LastMsgType   string    `json:"last_msg_type,omitempty"`
	LastSenderID  uint32    `json:"last_sender_id,omitempty"`
	// Online is the SERVER's verdict (heard within the link-stale
	// window). The browser must never re-judge liveness with its
	// own clock/threshold — that split-brain made the M5 pill
	// disagree with the node list (pill: 120 s window, list: 10
	// min), so an idle-but-fine handheld showed "no link".
	Online bool `json:"online"`
}

// STTState is the health of the network STT service (the lab voice
// container), as last probed by the server.
type STTState struct {
	URL       string    `json:"url"`
	Healthy   bool      `json:"healthy"`
	Detail    string    `json:"detail,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
}

// Node is a declared map participant (base station or handheld) for
// the console's map view. Positions are declared in tetherd config
// ([[map.node]]) until position packets exist in the wire protocol;
// the live overlay (online/offline, last transcript) rides the same
// bus signals the console cards use.
type Node struct {
	Name string  `json:"name"`
	Kind string  `json:"kind"` // "base" | "handheld"
	Lat  float64 `json:"lat"`
	Lon  float64 `json:"lon"`
}

// Snapshot is the full JSON payload served by GET /api/state.
type Snapshot struct {
	Now        time.Time   `json:"now"`
	StartedAt  time.Time   `json:"started_at"`
	Bridge     BridgeState `json:"bridge"`
	M5         M5State     `json:"m5"`
	STT        STTState    `json:"stt"`
	Nodes      []Node      `json:"nodes"`
	RadioNodes []RadioNode `json:"radio_nodes,omitempty"`
	// TilesURL is the Leaflet tile template the map should use:
	// "/tiles/{z}/{x}/{y}.png" when an on-disk OSM cache is
	// configured, else the public CDN (requires internet).
	TilesURL    string            `json:"tiles_url,omitempty"`
	Traffic     []TrafficEntry    `json:"traffic"`
	Transcripts []TranscriptEntry `json:"transcripts"`
}

// Bus is the concurrency-safe event sink the daemon writes telemetry
// into and the HTTP handler reads snapshots from. It keeps bounded
// ring buffers of traffic and transcript rows (newest last).
//
// A zero Bus is not usable; construct with NewBus.
type Bus struct {
	mu          sync.Mutex
	bridge      BridgeState
	bridgeFault bool // sticky: port open/init failed at startup
	nodes       []Node
	radioNodes  []RadioNode
	m5          M5State
	traffic     []TrafficEntry
	transcripts []TranscriptEntry
	maxTraffic  int
	maxTrans    int
	// linkStale is the single liveness window shared by the node
	// list and the M5 pill (Meshtastic is the only liveness oracle).
	linkStale time.Duration
}

// NewBus creates an empty Bus. maxTraffic and maxTrans bound the
// rolling logs; values <= 0 select sensible defaults (200 / 100).
func NewBus(maxTraffic, maxTrans int) *Bus {
	if maxTraffic <= 0 {
		maxTraffic = 200
	}
	if maxTrans <= 0 {
		maxTrans = 100
	}
	return &Bus{maxTraffic: maxTraffic, maxTrans: maxTrans}
}

// SetBridgeConnected records the bridge's serial port and liveness.
// A faulted bridge (see SetBridgeError) is never re-marked live: the
// daemon has no auto-reopen, so activity on a fallback transport must
// not resurrect a dead "connected" claim.
func (b *Bus) SetBridgeConnected(port string, connected bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bridge.Port = port
	if !b.bridgeFault {
		b.bridge.Connected = connected
	}
}

// SetBridgeError marks the bridge offline with a human-readable
// reason (serial port missing, transport init failed). Sticky for
// the process lifetime; the operator restarts tetherd after fixing
// the wiring.
func (b *Bus) SetBridgeError(port, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bridgeFault = true
	b.bridge.Port = port
	b.bridge.Connected = false
	b.bridge.Error = msg
}

// SetNodes replaces the declared map-node list (see Node). Called
// once at startup from config; the console renders one marker per
// node and decorates it with live bus state.
func (b *Bus) SetNodes(nodes []Node) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nodes = append([]Node(nil), nodes...)
}

// SetBridgeHeartbeat records serial-API liveness from the Meshtastic
// client: in [meshtastic] mode there is no legacy frame protocol, so
// without this the console would report a perfectly healthy bridge as
// idle forever. Never rewinds, never resurrects a faulted bridge.
func (b *Bus) SetBridgeHeartbeat(at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.bridgeFault && at.After(b.bridge.LastFrameAt) {
		b.bridge.LastFrameAt = at
	}
}

// SetRadioNodes replaces the live Meshtastic node view.
func (b *Bus) SetRadioNodes(nodes []RadioNode) {
	b.mu.Lock()
	b.radioNodes = nodes
	b.mu.Unlock()
}

// RecordBridgeSend records one outbound frame handed to the bridge.
func (b *Bus) RecordBridgeSend(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bridge.LastFrameAt = time.Now()
	b.bridge.FramesSent++
	if err != nil {
		b.bridge.SendErrors++
		b.bridge.LastError = err.Error()
	}
}

// RecordBridgeReceive records one inbound frame from the bridge.
func (b *Bus) RecordBridgeReceive(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.bridge.LastFrameAt = time.Now()
		b.bridge.FramesRecv++
	} else {
		b.bridge.ReceiveErrors++
		b.bridge.LastError = err.Error()
	}
}

// RecordTraffic appends one envelope row to the traffic ring.
func (b *Bus) RecordTraffic(e TrafficEntry) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.traffic = append(b.traffic, e)
	if len(b.traffic) > b.maxTraffic {
		b.traffic = append(b.traffic[:0], b.traffic[len(b.traffic)-b.maxTraffic:]...)
	}
}

// RecordM5Envelope records that an envelope from the handheld was
// observed (drives the "M5 last heard" connection indicator). Legacy
// frame-protocol path; stamps "now" because the frame just arrived.
func (b *Bus) RecordM5Envelope(msgType string, senderID uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m5.LastHeardAt = time.Now()
	b.m5.EnvelopesRecv++
	b.m5.LastMsgType = msgType
	b.m5.LastSenderID = senderID
}

// RecordM5RadioHeard records a Meshtastic-derived observation of the
// handheld: at is the node's REAL last-heard time (nodedb/overheard
// merge), not the ticker's now — otherwise the pill's clock drifts
// from the node cards by up to a tick and they contradict each other.
func (b *Bus) RecordM5RadioHeard(at time.Time, msgType string, senderID uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// The radio path is a gauge (the client re-reads the node's
	// last-heard every tick), so the source value always wins —
	// including backwards, e.g. after a node reboot rewrites nodedb.
	// Counters only advance on genuinely newer observations.
	if at.After(b.m5.LastHeardAt) {
		b.m5.EnvelopesRecv++
	}
	b.m5.LastHeardAt = at
	b.m5.LastMsgType = msgType
	b.m5.LastSenderID = senderID
}

// SetLinkStale sets the shared online/offline window (<= 0 keeps the
// default). Call before serving.
func (b *Bus) SetLinkStale(d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.linkStale = d
}

// RecordTranscript appends one STT result to the transcript ring.
func (b *Bus) RecordTranscript(e TranscriptEntry) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.transcripts = append(b.transcripts, e)
	if len(b.transcripts) > b.maxTrans {
		b.transcripts = append(b.transcripts[:0], b.transcripts[len(b.transcripts)-b.maxTrans:]...)
	}
}

// Snapshot returns a consistent copy of all state for /api/state.
func (b *Bus) Snapshot() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	snap := Snapshot{
		Now:    time.Now(),
		Bridge: b.bridge,
		M5:     b.m5,
	}
	stale := b.linkStale
	if stale <= 0 {
		stale = 10 * time.Minute
	}
	snap.M5.Online = !snap.M5.LastHeardAt.IsZero() && snap.Now.Sub(snap.M5.LastHeardAt) <= stale
	snap.Nodes = append([]Node(nil), b.nodes...)
	snap.RadioNodes = append([]RadioNode(nil), b.radioNodes...)
	snap.Traffic = append([]TrafficEntry(nil), b.traffic...)
	snap.Transcripts = append([]TranscriptEntry(nil), b.transcripts...)
	return snap
}
