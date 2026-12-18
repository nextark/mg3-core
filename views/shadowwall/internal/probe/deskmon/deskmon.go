// Package deskmon reads Desk for the wall. Desk runs on host-a; host-c holds a
// mirror of what it learned (refreshed hourly) and forwards its page on
// 127.0.0.1:8000. The wall reads two things and nothing else: the answer of
// GET /healthz (is host-a up, and is it well) and the files of the mirror under
// /var/lib/mg3/desk/mirror. Read-only: one bounded GET, never a POST.
//
// This package is the one place that knows where Desk's facts come from.
//
// Only counts, ages, the regime phase and reachability leave this package. No
// trade, signal, hypothesis, equity or market text is ever projected.
package deskmon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindUnavailable: the mirror is missing or unreadable.
	KindUnavailable ErrorKind = "unavailable"
	// KindMalformed: the health answer or a file is not the expected shape.
	KindMalformed ErrorKind = "malformed"
)

// Error is a typed deskmon failure. Path names the file or the URL.
type Error struct {
	Kind ErrorKind
	Path string
	Err  error
}

func (e *Error) Error() string {
	return "deskmon: " + e.Path + ": " + string(e.Kind) + ": " + e.Err.Error()
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is (or joins) a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Health is the status word of Desk's /healthz answer.
type Health string

const (
	// HealthNone: nothing answered on this read (never an "ok").
	HealthNone Health = ""
	// HealthOK and HealthDegraded are the two words Desk's page speaks.
	HealthOK       Health = "ok"
	HealthDegraded Health = "degraded"
)

// Snapshot is one read of Desk. A *Known false means the producer has not
// written that file: absent, not zero.
type Snapshot struct {
	At time.Time

	// Health is the status of this read's answer, HealthNone when the desk's page did
	// not answer (down, unreachable, timed out or not a 200). HealthAt is the last
	// instant it did answer; before the first answer it is the instant this
	// collector started, so "down for a while" has a clock from the wall's start.
	Health   Health
	HealthAt time.Time
	// MirrorAt is the newest mtime of any file under the mirror root (the hourly
	// copy); zero when the mirror holds no file.
	MirrorAt time.Time

	RegimeKnown bool
	RegimePhase string
	RollingHit  float64
	LastEpisode time.Time // zero = no episode recorded

	PaperKnown     bool
	PaperOpen      int
	PaperUpdatedAt time.Time

	ResearchQueue int

	DeepReads24h int
	LastDeepRead time.Time // zero = none
}

// Mirror layout under the root.
const (
	regimeFile   = "development/live_regime.json"
	paperFile    = "development/paper/scoreboard.json"
	researchDir  = "development/research/queue"
	deepReadsDir = "evidence/live-deepreads"

	// deepReadStamp is the leading stamp of a deep read's file name.
	deepReadStamp = "20060102-150405"
	// regimeStamp is the producer's timestamp form.
	regimeStamp = "2006-01-02 15:04:05-07:00"
)

// The sources. DefaultRoot is host-c's mirror of host-a (DESK_MIRROR overrides, the
// variable of Desk's own desk-watch, the desk's own watcher script -- renamed from
// deadman 2026-12-08, unrelated to the sentinel's dead_man class); DefaultHealthURL
// is the desk on host-c, which forwards to host-a.
const (
	DefaultRoot      = "/var/lib/mg3/desk/mirror"
	DefaultHealthURL = "http://127.0.0.1:8000/healthz"

	// healthTimeout bounds the one local GET; a page that does not answer in
	// this time has not answered.
	healthTimeout = 3 * time.Second
	// healthBodyMax bounds the answer read (desk-watch reads 64 KiB).
	healthBodyMax = 64 << 10
)

// Collector reads Desk. Zero value is not usable; call New. Fetch is called by
// one probe goroutine; the collector holds the last answer's instant between
// reads.
type Collector struct {
	Root      string
	HealthURL string
	Client    *http.Client
	Now       func() time.Time

	lastAnswer time.Time
}

// New returns a live collector.
func New() *Collector {
	root := os.Getenv("DESK_MIRROR")
	if root == "" {
		root = DefaultRoot
	}
	return &Collector{Root: root, HealthURL: DefaultHealthURL, Client: &http.Client{Timeout: healthTimeout}, Now: time.Now}
}

// Fetch reads Desk. No answer from the health page is a fact of the snapshot
// (Health is HealthNone), not an error: the wall decides how long is too long. An
// answer without a usable status, a mirror that cannot be read, or a malformed
// file is a typed error, so the pane goes stale rather than show a guess. The
// regime, paper, queue and deep-read files may each be absent (their Known flag
// says so).
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindUnavailable, Path: c.Root, Err: err}
	}
	now := c.Now()
	if c.lastAnswer.IsZero() {
		c.lastAnswer = now
	}
	snap := &Snapshot{At: now}
	health, err := c.readHealth(ctx)
	if err != nil {
		return nil, err
	}
	if health != HealthNone {
		c.lastAnswer = now
	}
	snap.Health, snap.HealthAt = health, c.lastAnswer
	mirrorAt, err := newestMTime(c.Root)
	if err != nil {
		return nil, err
	}
	snap.MirrorAt = mirrorAt
	if err := errors.Join(c.readRegime(snap), c.readPaper(snap), c.readDeepReads(snap, now)); err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(filepath.Join(c.Root, researchDir)); err == nil {
		snap.ResearchQueue = len(entries)
	}
	return snap, nil
}

// readHealth asks the desk's page how it is. Anything short of a 200 is no answer;
// a 200 must carry a JSON object with a known "status", other fields are ignored.
func (c *Collector) readHealth(ctx context.Context) (Health, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.HealthURL, nil)
	if err != nil {
		return HealthNone, &Error{Kind: KindUnavailable, Path: c.HealthURL, Err: err}
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return HealthNone, &Error{Kind: KindUnavailable, Path: c.HealthURL, Err: ctx.Err()}
		}
		return HealthNone, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HealthNone, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, healthBodyMax))
	if err != nil {
		return HealthNone, nil // cut mid-answer: no answer
	}
	var raw struct {
		Status *string `json:"status"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return HealthNone, &Error{Kind: KindMalformed, Path: c.HealthURL, Err: fmt.Errorf("decode: %w", err)}
	}
	if raw.Status == nil {
		return HealthNone, &Error{Kind: KindMalformed, Path: c.HealthURL, Err: errors.New(`no "status" key`)}
	}
	switch h := Health(*raw.Status); h {
	case HealthOK, HealthDegraded:
		return h, nil
	}
	return HealthNone, &Error{Kind: KindMalformed, Path: c.HealthURL, Err: fmt.Errorf("unknown status %q", *raw.Status)}
}

// newestMTime is the newest mtime of any file under root, the mirror's age (the
// desk-watch rule). A file that vanishes mid-copy is skipped; a root that cannot be
// read is an error.
func newestMTime(root string) (time.Time, error) {
	if _, err := os.Stat(root); err != nil {
		return time.Time{}, &Error{Kind: KindUnavailable, Path: root, Err: err}
	}
	var newest time.Time
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest, nil
}

func (c *Collector) readRegime(snap *Snapshot) error {
	path := filepath.Join(c.Root, regimeFile)
	var raw struct {
		Phase       string  `json:"phase"`
		RollingHit  float64 `json:"rolling_hit"`
		LastEpisode string  `json:"last_episode_t"`
	}
	present, err := readJSON(path, &raw)
	if err != nil || !present {
		return err
	}
	snap.RegimeKnown = true
	snap.RegimePhase = strings.ToUpper(strings.TrimSpace(raw.Phase))
	snap.RollingHit = raw.RollingHit
	if t, err := time.Parse(regimeStamp, raw.LastEpisode); err == nil {
		snap.LastEpisode = t
	}
	return nil
}

func (c *Collector) readPaper(snap *Snapshot) error {
	path := filepath.Join(c.Root, paperFile)
	var raw struct {
		Updated string `json:"updated"`
		Open    int    `json:"open_positions"`
	}
	present, err := readJSON(path, &raw)
	if err != nil || !present {
		return err
	}
	snap.PaperKnown = true
	snap.PaperOpen = raw.Open
	if t, err := time.Parse(time.RFC3339Nano, raw.Updated); err == nil {
		snap.PaperUpdatedAt = t
	}
	return nil
}

// readDeepReads takes ages from the file names' stamps (UTC, the producer's), so
// the mirror's copy time never reads as a new deep read.
func (c *Collector) readDeepReads(snap *Snapshot, now time.Time) error {
	entries, err := os.ReadDir(filepath.Join(c.Root, deepReadsDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &Error{Kind: KindUnavailable, Path: deepReadsDir, Err: err}
	}
	for _, e := range entries {
		if len(e.Name()) < len(deepReadStamp) || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		t, err := time.Parse(deepReadStamp, e.Name()[:len(deepReadStamp)])
		if err != nil {
			continue
		}
		if t.After(snap.LastDeepRead) {
			snap.LastDeepRead = t
		}
		if now.Sub(t) < 24*time.Hour {
			snap.DeepReads24h++
		}
	}
	return nil
}

// readJSON decodes path into dst. A missing file is (false, nil).
func readJSON(path string, dst any) (bool, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, &Error{Kind: KindUnavailable, Path: path, Err: err}
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return false, &Error{Kind: KindMalformed, Path: path, Err: fmt.Errorf("decode: %w", err)}
	}
	return true, nil
}
