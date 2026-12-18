package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// SeenStore tracks which order/payment refs the wall has already shown —
// "new orders I haven't seen yet" (operator's top signal). Refs earn the
// amber NEW badge until the wall has seen them (persisted) or they age
// out. The seen file persists across restarts and is written sparingly
// (debounced + on close). Unwritable locations degrade to in-memory.
type SeenStore struct {
	mu       sync.Mutex
	path     string
	seen     map[string]int64 // ref → unix seconds when marked
	dirty    bool
	lastSave time.Time
}

// NewFor NEW-badge lifecycle (the brief's "until seen/aged").
const (
	seenAfter = 30 * time.Second // displayed this long → mark seen
	newMaxAge = 30 * time.Minute // older than this → not NEW even if unseen
)

// OpenSeen loads (or creates) the seen file at path.
func OpenSeen(path string) *SeenStore {
	s := &SeenStore{path: path, seen: map[string]int64{}, lastSave: time.Now()}
	if b, err := os.ReadFile(path); err == nil {
		var m map[string]int64
		if json.Unmarshal(b, &m) == nil && m != nil {
			s.seen = m
		}
	}
	return s
}

// IsNew reports whether ref should carry the NEW badge right now.
func (s *SeenStore) IsNew(ref string, age time.Duration, now time.Time) bool {
	if age > newMaxAge {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, seen := s.seen[ref]
	return !seen
}

// Observe records display time for a ref; once it has been on screen for
// seenAfterS it is marked seen (and the file is saved, sparingly).
func (s *SeenStore) Observe(ref string, age time.Duration, shownFor time.Duration, now time.Time) {
	if shownFor < seenAfter {
		return
	}
	s.mu.Lock()
	if _, ok := s.seen[ref]; ok {
		s.mu.Unlock()
		return
	}
	s.seen[ref] = now.Unix()
	s.dirty = true
	save := s.lastSave.IsZero() || now.Sub(s.lastSave) > 10*time.Second
	if save {
		s.lastSave = now
	}
	s.mu.Unlock()
	if save {
		s.Save()
	}
}

// Save flushes the seen file when dirty (no-op when unwritable or clean).
func (s *SeenStore) Save() {
	s.mu.Lock()
	if !s.dirty || s.path == "" {
		s.mu.Unlock()
		return
	}
	m := make(map[string]int64, len(s.seen))
	for k, v := range s.seen {
		m[k] = v
	}
	s.dirty = false
	s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return
	}
	b, err := json.Marshal(m)
	if err == nil {
		_ = os.WriteFile(s.path, b, 0o644)
	}
}
