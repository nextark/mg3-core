// Package motdmon reads Root's message of the day for the shadow wall: the
// one line Root (the operator's Root agent) chooses for each day. Root writes
// it as her account to a handoff file on tmpfs; the wall (mg3) reads it —
// the same shape as the ROSTER roster handoff (rostermon), because Root's
// account and the wall's never share a socket or a store: one file, one
// writer, one reader, nothing else crosses.
//
// The file is Root's choice, not a live feed: a line written yesterday stays
// on the wall until Root writes today's (or removes it). The reader therefore
// has no staleness discipline of its own — it reports what the file holds, and
// an absent or empty file is simply "no MOTD today" (the band falls back to
// the Drift drift), never an error.
package motdmon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The handoff file is the only thing that crosses from Root's account to the
// wall's: one line of text, nothing else (no session ids, no content beyond
// the line itself).
const (
	// DefaultPath sits on tmpfs (/dev/shm), NOT on the btrfs disk: Root
	// rewrites it at most once a day, and a wall reboot must not depend on
	// disk state. MG3_SHADOW_MOTD overrides (tests, other hosts).
	DefaultPath = "/dev/shm/mg3-shadowwall-motd/motd.json"
	// ReadEvery is the wall's MOTD interval: once a minute is far faster
	// than a daily choice needs, and keeps the read off the hot path.
	ReadEvery = time.Minute
	// MaxMOTDBytes bounds one read: a handoff file is one line.
	MaxMOTDBytes = 4096
	// maxTextRunes bounds the line the wall will show: the band fits a
	// short line at the detail tier; anything longer is ellipsized there.
	maxTextRunes = 200

	motdVersion = 1
)

// ErrorKind classifies read failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindUnavailable: the file could not be read (missing, IO). A missing
	// file is NOT an error for MOTD (no MOTD today); IO failures are.
	KindUnavailable ErrorKind = "unavailable"
	// KindProtocol: the file is not a MOTD handoff file.
	KindProtocol ErrorKind = "protocol"
	// KindTooLarge: the file exceeded MaxMOTDBytes.
	KindTooLarge ErrorKind = "too_large"
)

// Error is a typed motdmon failure.
type Error struct {
	Kind ErrorKind
	Op   string
	Err  error
}

func (e *Error) Error() string {
	return fmt.Sprintf("motdmon: %s: %s: %v", e.Op, string(e.Kind), e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Path resolves the handoff file (MG3_SHADOW_MOTD overrides).
func Path() string {
	if p := os.Getenv("MG3_SHADOW_MOTD"); p != "" {
		return p
	}
	return DefaultPath
}

// Snapshot is one read of the handoff file. Text is Root's line (” =
// nothing published today); By names the writer ('root').
type Snapshot struct {
	Text string
	By   string
	At   time.Time
}

// Reader reads the handoff file on the wall's side.
type Reader struct {
	Path string
	Now  func() time.Time
}

// NewReader builds the wall's reader.
func NewReader() *Reader { return &Reader{Path: Path(), Now: time.Now} }

// motdFile is the file's closed shape.
type motdFile struct {
	Version int    `json:"version"`
	Text    string `json:"text"`
	By      string `json:"by"`
}

// Fetch reads the handoff file once. An absent file returns an empty Snapshot
// and no error: no MOTD today is a valid state, and the wall falls back to
// the Drift drift. A malformed or oversized file is a typed protocol error
// (the wall marks the domain stale and keeps the previous line).
func (r *Reader) Fetch() (*Snapshot, error) {
	path := r.Path
	if path == "" {
		path = Path()
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Snapshot{At: r.now()}, nil
		}
		return nil, &Error{Kind: KindUnavailable, Op: "read", Err: err}
	}
	if len(body) > MaxMOTDBytes {
		return nil, &Error{Kind: KindTooLarge, Op: "read", Err: fmt.Errorf("file %d bytes > %d", len(body), MaxMOTDBytes)}
	}
	var f motdFile
	if err := json.Unmarshal(body, &f); err != nil {
		return nil, &Error{Kind: KindProtocol, Op: "decode", Err: err}
	}
	if f.Version != motdVersion {
		return nil, &Error{Kind: KindProtocol, Op: "decode", Err: fmt.Errorf("version %d", f.Version)}
	}
	text := strings.TrimSpace(f.Text)
	if len([]rune(text)) > maxTextRunes {
		text = string([]rune(text)[:maxTextRunes])
	}
	by := strings.TrimSpace(f.By)
	if by == "" {
		by = "root"
	}
	return &Snapshot{Text: text, By: by, At: r.now()}, nil
}

func (r *Reader) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// WriteMOTD publishes one MOTD atomically: a reader sees the old file or the
// new one, never half of either. It is Root's side of the handoff (the writer
// utility and any test fixture use it); the wall never writes.
func WriteMOTD(path string, s *Snapshot) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	body, err := json.Marshal(motdFile{Version: motdVersion, Text: s.Text, By: s.By})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".motd-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
