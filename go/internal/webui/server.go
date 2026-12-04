// server.go — the tetherd operator web console HTTP server.
//
// Routes:
//
//	GET /            single-page dark UI (embedded index.html)
//	GET /api/state   JSON Snapshot (bridge + M5 + STT + traffic + transcripts)
//
// The STT health indicator probes <STTHealthURL>/health at most every
// sttProbeInterval and caches the result, so a flaky voice service
// cannot slow the UI down.

package webui

import (
	"strconv"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var staticFS embed.FS

// Vendored Leaflet (1.9.4, BSD-3): the console must render the map
// with no CDN and no internet — the lab LAN is the only guarantee.
//
//go:embed vendor/leaflet.css vendor/leaflet.js
var vendorFS embed.FS

// sttProbeInterval bounds how often the server probes the voice
// service's /health endpoint.
const sttProbeInterval = 10 * time.Second

// Config configures a Server.
type Config struct {
	// Addr is the TCP listen address, e.g. "0.0.0.0:8430". Required.
	Addr string

	// STTHealthURL is the base URL of the network STT service
	// (e.g. "http://10.10.199.51:5093"). The server probes
	// <URL>/health for the STT card. Empty disables the probe
	// (the card reports unknown).
	STTHealthURL string

	// BridgeError, when non-empty, marks the bridge card offline
	// with this reason at startup (set by the wiring layer when
	// the serial port failed to open and a fallback transport is
	// keeping the pipeline alive). The card must never show a
	// fallback-driven "connected".
	BridgeError string

	// Nodes are the declared map-view participants (console map
	// tab); see Node. Copied into the bus at construction so the
	// /api/state snapshot carries them.
	Nodes []Node

	// SendCommand, when set, enables POST /api/cmd: the body
	// (<= 24 bytes) is dispatched verbatim over the radio as a
	// raw-payload UI_UPDATE. The M5 treats payloads beginning
	// "CMD:" as over-the-air console commands (e.g. "CMD:PTT" =
	// press + auto-release) — a reliable remote trigger that does
	// not depend on the physically slow USB-CDC console input.
	SendCommand func(text string) error
	// History, when set, enables GET /api/history?hours=N&node=HEX
	// (node optional). Returns stored position observations so the
	// map can draw tracks (docs/MESHTASTIC-PTP.md "History").
	History func(node uint32, hours float64) any

	// SendRollcall, when set, enables POST /api/rollcall (Meshtastic
	// fleet check-in: NODEINFO_APP + want_response broadcast).
	SendRollcall func() error

	// TilesDir is an on-disk OSM tile cache (z/x/y.png layout) served
	// at /tiles/ for fully-offline map rendering. The tiles are
	// deliberately NOT embedded in the binary or committed: the
	// gitops daemon clones this repo on every node, and a multi-MB
	// PNG tree in git history is unacceptable. Empty = the UI falls
	// back to the public OSM tile CDN (needs internet).
	TilesDir string

	// Logger is the structured logger. Defaults to slog.Default().
	Logger *slog.Logger
}

// Server is the console HTTP server. Construct with NewServer and run
// with Start (which blocks until the context is canceled and the
// listener has drained).
type Server struct {
	cfg    Config
	bus    *Bus
	logger *slog.Logger

	startedAt time.Time

	mu       sync.Mutex
	sttCache STTState
}

// NewServer creates a console server bound to the given bus. Both
// cfg.Addr and bus are required.
func NewServer(cfg Config, bus *Bus) (*Server, error) {
	if cfg.Addr == "" {
		return nil, errors.New("webui: empty listen addr")
	}
	if bus == nil {
		return nil, errors.New("webui: nil bus")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.BridgeError != "" {
		bus.SetBridgeError("", cfg.BridgeError)
	}
	if len(cfg.Nodes) > 0 {
		bus.SetNodes(cfg.Nodes)
	}
	return &Server{cfg: cfg, bus: bus, logger: logger, startedAt: time.Now()}, nil
}

// Start serves until ctx is canceled, then shuts down with a 5 s
// grace period. Returns nil on clean shutdown.
func (s *Server) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.cfg.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("webui: console listening", "addr", s.cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// Handler returns the server's HTTP handler (exported so tests can
// drive it via httptest without a real listener).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/cmd", s.handleCmd)
	mux.HandleFunc("POST /api/rollcall", s.handleRollcall)
	mux.HandleFunc("GET /api/history", s.handleHistory)
	mux.HandleFunc("GET /vendor/", s.handleVendor)
	if s.cfg.TilesDir != "" {
		mux.HandleFunc("GET /tiles/", s.handleTile)
	}
	mux.HandleFunc("GET /", s.handleIndex)
	return mux
}

// handleVendor serves the embedded Leaflet css/js (offline console).
func (s *Server) handleVendor(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/vendor/")
	if name != "leaflet.css" && name != "leaflet.js" {
		http.NotFound(w, r)
		return
	}
	b, err := vendorFS.ReadFile("vendor/" + name)
	if err != nil {
		http.Error(w, "vendor missing", http.StatusInternalServerError)
		return
	}
	if name == "leaflet.css" {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}

// tilePathRE hard-whitelists z/x/y.png — the tile dir is operator
// config, but we still refuse anything that isn't a plain tile path
// (no .., no hidden files) before touching the filesystem.
// 1x1 fully-transparent PNG (the canonical 67-byte minimal file).
var transparentTilePNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89, 0x00, 0x00, 0x00,
	0x0A, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
}

var tilePathRE = regexp.MustCompile(`^/tiles/([0-9]{1,2})/([0-9]{1,9})/([0-9]{1,9})\.png$`)

// handleTile serves one OSM tile from the on-disk cache.
func (s *Server) handleTile(w http.ResponseWriter, r *http.Request) {
	m := tilePathRE.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	f := filepath.Join(s.cfg.TilesDir, m[1], m[2], m[3]+".png")
	b, err := os.ReadFile(f)
	if err != nil {
		// Missing tile: a TRANSPARENT square, not a 404. A 404 makes
		// the whole viewport go black the moment the user zooms past
		// the cached range (and floods the console with errors); a
		// transparent PNG keeps pan/zoom alive and reads as "water /
		// not yet cached" against the map background. The cache
		// fills in behind the user via scripts/fetch-tiles.sh.
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(transparentTilePNG)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=604800")
	_, _ = w.Write(b)
}

// handleState serves the JSON snapshot: bus state + started_at + a
// (cached) STT health probe.
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	snap := s.bus.Snapshot()
	snap.StartedAt = s.startedAt
	snap.STT = s.sttState(r.Context())
	if s.cfg.TilesDir != "" {
		snap.TilesURL = "/tiles/{z}/{x}/{y}.png"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(snap); err != nil {
		s.logger.Warn("webui: encode snapshot", "err", err)
	}
}

// handleIndex serves the embedded single-page UI.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	page, err := staticFS.ReadFile("index.html")
	if err != nil {
		http.Error(w, "ui missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}

// sttState returns the cached STT health, re-probing if the cache is
// older than sttProbeInterval and a health URL is configured.
func (s *Server) sttState(ctx context.Context) STTState {
	if s.cfg.STTHealthURL == "" {
		return STTState{URL: "", Detail: "not configured"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sttCache.CheckedAt.IsZero() && time.Since(s.sttCache.CheckedAt) < sttProbeInterval {
		return s.sttCache
	}
	st := STTState{URL: s.cfg.STTHealthURL, CheckedAt: time.Now()}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet,
		strings.TrimRight(s.cfg.STTHealthURL, "/")+"/health", nil)
	if err == nil {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			st.Detail = err.Error()
		} else {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				st.Healthy = true
				st.Detail = "ok"
			} else {
				st.Detail = resp.Status
			}
		}
	} else {
		st.Detail = err.Error()
	}
	s.sttCache = st
	return st
}

// handleRollcall triggers the Meshtastic "everybody check in now"
// handleHistory serves stored position tracks:
//
//	GET /api/history?hours=24[&node=62d92240]
//
// hours defaults to 24 and is capped at 90 days.
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if s.cfg.History == nil {
		http.Error(w, "history disabled", http.StatusNotFound)
		return
	}
	hours := 24.0
	if v := r.URL.Query().Get("hours"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			hours = f
		}
	}
	if hours > 24*90 {
		hours = 24 * 90
	}
	var node uint32
	if v := r.URL.Query().Get("node"); v != "" {
		if u, err := strconv.ParseUint(v, 16, 32); err == nil {
			node = uint32(u)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.cfg.History(node, hours))
}

// broadcast (NODEINFO_APP + want_response). Config.SendRollcall is
// wired by tetherd to the attached node; unset (legacy/serial modes)
// answers 501 exactly like handleCmd does without SendCommand.
func (s *Server) handleRollcall(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SendRollcall == nil {
		http.Error(w, "rollcall disabled", http.StatusNotImplemented)
		return
	}
	if err := s.cfg.SendRollcall(); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// handleCmd dispatches a raw CMD: downlink (see Config.SendCommand).
func (s *Server) handleCmd(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SendCommand == nil {
		http.Error(w, "cmd disabled", http.StatusNotImplemented)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		http.Error(w, "empty command", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SendCommand(text); err != nil {
		http.Error(w, "send: "+err.Error(), http.StatusBadGateway)
		return
	}
	s.logger.Info("webui: cmd dispatched", "cmd", text)
	fmt.Fprintf(w, "ok: %s\n", text)
}
