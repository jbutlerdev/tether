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
	"context"
	"embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var staticFS embed.FS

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
	mux.HandleFunc("GET /", s.handleIndex)
	return mux
}

// handleState serves the JSON snapshot: bus state + started_at + a
// (cached) STT health probe.
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	snap := s.bus.Snapshot()
	snap.StartedAt = s.startedAt
	snap.STT = s.sttState(r.Context())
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
