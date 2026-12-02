// Tests for the console HTTP server: route dispatch, snapshot shape,
// the STT health probe (+ caching), and construction validation.

package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestServer builds a Server + Bus for handler tests.
func newTestServer(t *testing.T, sttURL string) (*Server, *Bus) {
	t.Helper()
	bus := NewBus(0, 0)
	srv, err := NewServer(Config{Addr: "127.0.0.1:0", STTHealthURL: sttURL}, bus)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, bus
}

// TestNewServer_Validation verifies the constructor rejects missing
// addr / bus.
func TestNewServer_Validation(t *testing.T) {
	if _, err := NewServer(Config{Addr: ""}, NewBus(0, 0)); err == nil {
		t.Error("empty addr: want error")
	}
	if _, err := NewServer(Config{Addr: ":0"}, nil); err == nil {
		t.Error("nil bus: want error")
	}
}

// TestServer_Index verifies GET / serves the embedded page and
// unknown paths 404.
func TestServer_Index(t *testing.T) {
	srv, _ := newTestServer(t, "")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content type: %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "TETHER") {
		t.Error("page does not look like the console")
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /nope: want 404, got %d", rec.Code)
	}
}

// TestServer_State verifies /api/state surfaces bus contents (bridge,
// M5, traffic, transcripts) with the expected JSON shape.
func TestServer_State(t *testing.T) {
	srv, bus := newTestServer(t, "")
	bus.SetBridgeConnected("/dev/ttyACM0", true)
	bus.RecordBridgeSend(nil)
	bus.RecordM5Envelope("MSG_TYPE_DATA", 1)
	bus.RecordTraffic(TrafficEntry{Dir: "rx", MsgType: "MSG_TYPE_DATA", Bytes: 100, OK: true})
	bus.RecordTranscript(TranscriptEntry{Text: "hello tether", DurationMs: 42, MessageID: 7})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state: %d", rec.Code)
	}
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	if !snap.Bridge.Connected || snap.Bridge.Port != "/dev/ttyACM0" {
		t.Errorf("bridge: %+v", snap.Bridge)
	}
	if snap.M5.EnvelopesRecv != 1 {
		t.Errorf("m5: %+v", snap.M5)
	}
	if len(snap.Traffic) != 1 || snap.Traffic[0].Bytes != 100 {
		t.Errorf("traffic: %+v", snap.Traffic)
	}
	if len(snap.Transcripts) != 1 || snap.Transcripts[0].Text != "hello tether" {
		t.Errorf("transcripts: %+v", snap.Transcripts)
	}
	if snap.StartedAt.IsZero() || snap.Now.IsZero() {
		t.Error("timestamps missing")
	}
}

// TestServer_STTProbe verifies the health probe marks the service
// healthy on 200 and unhealthy on 500, and caches between probes.
func TestServer_STTProbe(t *testing.T) {
	var hits atomic.Int32
	status := atomic.Int32{}
	status.Store(http.StatusOK)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t, upstream.URL)

	get := func() STTState {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
		var snap Snapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return snap.STT
	}

	st := get()
	if !st.Healthy || hits.Load() != 1 {
		t.Fatalf("first probe: %+v hits=%d", st, hits.Load())
	}

	// Second request within the cache window must not re-probe.
	if st = get(); hits.Load() != 1 {
		t.Errorf("probe not cached: hits=%d", hits.Load())
	}

	// Force unhealthy and bypass the cache with a fresh server.
	status.Store(http.StatusInternalServerError)
	srv2, _ := newTestServer(t, upstream.URL)
	rec := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	var snap Snapshot
	_ = json.Unmarshal(rec.Body.Bytes(), &snap)
	if snap.STT.Healthy {
		t.Errorf("want unhealthy, got %+v", snap.STT)
	}
}

// TestServer_STTProbe_Unreachable verifies a dead voice service
// reports unhealthy with a detail string instead of hanging.
func TestServer_STTProbe_Unreachable(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1") // nothing listening
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil).WithContext(ctx))
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.STT.Healthy || snap.STT.Detail == "" {
		t.Errorf("want unhealthy + detail, got %+v", snap.STT)
	}
}

// TestServer_StartStop verifies Start serves requests and shuts down
// cleanly when the context is canceled.
func TestServer_StartStop(t *testing.T) {
	bus := NewBus(0, 0)
	srv, err := NewServer(Config{Addr: "127.0.0.1:18430"}, bus)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	var ok bool
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://127.0.0.1:18430/api/state") //nolint:noctx
		if err == nil {
			resp.Body.Close()
			ok = resp.StatusCode == http.StatusOK
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ok {
		t.Fatal("server never came up")
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not return")
	}
}

// The map tab reads declared nodes from /api/state; NewServer must
// seed the bus from Config.Nodes.
func TestServer_NodesInState(t *testing.T) {
	bus := NewBus(4, 4)
	srv, err := NewServer(Config{
		Addr: "127.0.0.1:0",
		Nodes: []Node{{Name: "RAK bridge", Kind: "base", Lat: 41.87, Lon: -87.64},
			{Name: "LilyGo", Kind: "handheld", Lat: 41.88, Lon: -87.63}},
	}, bus)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(snap.Nodes) != 2 || snap.Nodes[0].Name != "RAK bridge" ||
		snap.Nodes[1].Kind != "handheld" {
		t.Errorf("nodes: %+v", snap.Nodes)
	}
}

// Offline map: /tiles/ serves the on-disk cache (whitelisted paths
// only), /vendor/ serves embedded Leaflet, and /api/state advertises
// the tile URL so the client stops depending on any CDN.
func TestServer_OfflineTilesAndVendor(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "18", "43214"), 0o755); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	if err := os.WriteFile(filepath.Join(dir, "18", "43214", "99999.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Config{Addr: "127.0.0.1:0", TilesDir: dir}, NewBus(4, 4))
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	rec := get("/tiles/18/43214/99999.png")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), png) {
		t.Errorf("tile: %d %q", rec.Code, rec.Body.Bytes())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("tile ct: %s", ct)
	}
	if rec := get("/tiles/18/../../etc/passwd"); rec.Code == http.StatusOK {
		t.Errorf("traversal not blocked: %d", rec.Code)
	}
	if rec := get("/tiles/18/x/9.png"); rec.Code != http.StatusNotFound {
		t.Errorf("non-numeric not blocked: %d", rec.Code)
	}
	if rec := get("/vendor/leaflet.js"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Errorf("vendor js: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := get("/vendor/leaflet.css"); rec.Code != http.StatusOK {
		t.Errorf("vendor css: %d", rec.Code)
	}
	if rec := get("/vendor/../x"); rec.Code == http.StatusOK {
		t.Error("vendor traversal allowed")
	}
	rec = get("/api/state")
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.TilesURL != "/tiles/{z}/{x}/{y}.png" {
		t.Errorf("tiles_url: %q", snap.TilesURL)
	}
}

func TestRollcallEndpoint(t *testing.T) {
	called := 0
	srv, err := NewServer(Config{Addr: "127.0.0.1:0", SendRollcall: func() error { called++; return nil }}, NewBus(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/api/rollcall", nil))
	if rr.Code != 200 || called != 1 {
		t.Fatalf("rollcall: code=%d called=%d", rr.Code, called)
	}
	srv2, err := NewServer(Config{Addr: "127.0.0.1:0"}, NewBus(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	srv2.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/api/rollcall", nil))
	if rr.Code != 501 {
		t.Fatalf("disabled rollcall: want 501 got %d", rr.Code)
	}
}
