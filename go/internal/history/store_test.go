package history

import (
	"path/filepath"
	"testing"
	"time"
)

func TestAddDedupeAndQuery(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "pos.jsonl"), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if !s.Add(Entry{Node: 1, Lat: 42.0, Lon: -71.0, At: now}) {
		t.Fatal("first point must store")
	}
	if s.Add(Entry{Node: 1, Lat: 42.0, Lon: -71.0, At: now.Add(time.Minute)}) {
		t.Fatal("stationary point within MaxStillAge must dedupe")
	}
	if !s.Add(Entry{Node: 1, Lat: 42.001, Lon: -71.0, At: now.Add(2 * time.Minute)}) {
		t.Fatal("moved point must store")
	}
	if s.Add(Entry{Node: 0, Lat: 1, Lon: 1, At: now}) {
		t.Fatal("zero node must reject")
	}
	if n := len(s.Query(1, now.Add(-time.Hour))); n != 2 {
		t.Fatalf("query want 2 got %d", n)
	}
	if n := len(s.Query(2, now.Add(-time.Hour))); n != 0 {
		t.Fatalf("other node want 0 got %d", n)
	}
	// Persist + reopen + prune.
	s.Add(Entry{Node: 3, Lat: 1.0, Lon: 1.0, At: now.Add(-48 * time.Hour)})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(s.path, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(s2.Query(0, time.Now().Add(-72*time.Hour))); got != 2 {
		t.Fatalf("reopen prune: want 2 fresh entries got %d", got)
	}
	if got := len(s2.Query(3, time.Now().Add(-72*time.Hour))); got != 0 {
		t.Fatalf("48h-old entry must have been pruned at load, got %d", got)
	}
}
