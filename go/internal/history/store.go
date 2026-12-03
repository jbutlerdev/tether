// Package history persists observed node positions so the console
// can show where a node has been, not just where it is.
//
// Design notes (docs/MESHTASTIC-PTP.md "History & store-and-forward"):
//   - Points carry the OBSERVATION time from the position packet
//     itself, not the arrival time. A future fork module that queues
//     fixes on-node while out of mesh range can replay its backlog
//     with original timestamps and the track backfills unmodified.
//   - The store is an append-only JSONL file pruned by age at load;
//     fleet-scale volume (a handful of nodes, minutes between
//     fixes) makes anything heavier unnecessary.
//   - Dedupe keeps stationary nodes from writing one row per
//     heartbeat: a point is skipped unless the node moved more than
//     MoveMeters since its last stored point or aged past
//     MaxStillAge since it.
package history

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Entry is one stored position observation.
type Entry struct {
	Node   uint32    `json:"node"`
	Name   string    `json:"name,omitempty"`
	Lat    float64   `json:"lat"`
	Lon    float64   `json:"lon"`
	Alt    int32     `json:"alt,omitempty"`
	At     time.Time `json:"at"`
	SNR    float32   `json:"snr,omitempty"`
	Source string    `json:"src,omitempty"` // "air", "api", "replay"
}

// Store is a concurrency-safe position history with age pruning.
type Store struct {
	mu      sync.Mutex
	path    string
	maxAge  time.Duration
	entries []Entry
	last    map[uint32]Entry // per-node last stored point (dedupe)

	MoveMeters  float64       // default 15
	MaxStillAge time.Duration // default 30m
	writes      int
}

// Open loads path, dropping entries older than maxAge. A missing file
// is an empty store, not an error.
func Open(path string, maxAge time.Duration) (*Store, error) {
	if maxAge <= 0 {
		maxAge = 30 * 24 * time.Hour
	}
	s := &Store{path: path, maxAge: maxAge, last: map[uint32]Entry{}}
	s.MoveMeters = 15
	s.MaxStillAge = 30 * time.Minute
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	defer f.Close()
	cut := time.Now().Add(-maxAge)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Entry
		if json.Unmarshal([]byte(line), &e) != nil || e.At.Before(cut) {
			continue
		}
		s.entries = append(s.entries, e)
		s.last[e.Node] = e
	}
	return s, sc.Err()
}

// Add records one observation, applying the still-point dedupe.
// Returns true when the point was stored.
func (s *Store) Add(e Entry) bool {
	if e.Node == 0 || (e.Lat == 0 && e.Lon == 0) || e.At.IsZero() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.last[e.Node]; ok {
		moved := approxMeters(prev.Lat, prev.Lon, e.Lat, e.Lon)
		if moved < s.MoveMeters && e.At.Sub(prev.At) < s.MaxStillAge {
			return false
		}
	}
	s.entries = append(s.entries, e)
	s.last[e.Node] = e
	s.writes++
	if s.path != "" && s.writes%32 == 1 {
		s.flushLocked() // bounded rewrite; fleet volume is tiny
	}
	return true
}

// Query returns points for node (0 = all) observed since `since`,
// ordered by time.
func (s *Store) Query(node uint32, since time.Time) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Entry{}
	for _, e := range s.entries {
		if (node == 0 || e.Node == node) && !e.At.Before(since) {
			out = append(out, e)
		}
	}
	return out
}

// Nodes lists node numbers with stored history in the window.
func (s *Store) Nodes(since time.Time) []uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[uint32]bool{}
	var out []uint32
	for _, e := range s.entries {
		if !e.At.Before(since) && !seen[e.Node] {
			seen[e.Node] = true
			out = append(out, e.Node)
		}
	}
	return out
}

// Close persists the pruned store.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushLocked()
}

func (s *Store) flushLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, e := range s.entries {
		if err := enc.Encode(e); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// approxMeters is a small-circle approximation good enough for dedupe.
func approxMeters(aLat, aLon, bLat, bLon float64) float64 {
	const mPerDeg = 111320.0
	dx := (bLon - aLon) * math.Cos((aLat+bLat)/2*math.Pi/180)
	dy := bLat - aLat
	return math.Hypot(dx, dy) * mPerDeg
}
