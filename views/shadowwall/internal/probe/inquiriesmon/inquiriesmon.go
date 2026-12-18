// Package inquiriesmon reads the site-b-tours booking-inquiry projection:
// /var/lib/mg3/feeds/site-b/site-b-tours-orders.
// json (override MG3_INQUIRIES_REPORT) — the fixed feed contract
// "brand_inquiries_v1" written minute-updated by the website-orders
// module. It reads only the sanitized report and turns it into a typed
// snapshot: total and per-status counts plus feed freshness.
//
// Mailbox content stays private: the decode structs carry ONLY
// availability, timestamps and inquiry status strings. Customer names,
// emails, phones and request notes are never decoded into memory, so no
// downstream layer (state, panes, the wall) can ever see them.
package inquiriesmon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindUnavailable: the report file is missing or unreadable.
	KindUnavailable ErrorKind = "unavailable"
	// KindMalformed: the file is not the expected contract shape.
	KindMalformed ErrorKind = "malformed"
	// KindTooLarge: the file exceeded maxReportBytes.
	KindTooLarge ErrorKind = "too_large"
)

// Error is a typed inquiriesmon failure. Snapshot.State still carries the
// lane's explicit failure state alongside it (offline / feed_error) so the
// wall renders the true condition instead of zeros.
type Error struct {
	Kind ErrorKind
	Path string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "inquiriesmon: " + e.Path + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "inquiriesmon: " + e.Path + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// State is the inquiry feed's explicit availability state — the order
// feed's ok/stale/offline/feed_error honesty, mirrored.
type State string

const (
	// StateOK: available and generatedAt is fresh.
	StateOK State = "ok"
	// StateUnavailable: the producer explicitly reports available:false.
	StateUnavailable State = "unavailable"
	// StateStale: available but generatedAt is missing or aged out.
	StateStale State = "stale"
	// StateOffline: the report file is missing/unreadable.
	StateOffline State = "offline"
	// StateFeedError: the report is unreadable/malformed.
	StateFeedError State = "feed_error"
)

// Snapshot is one projection read. Counts are measured readings ONLY in
// the parsed states (ok, stale — a real zero included). Parse is atomic:
// every failure path (offline, feed_error) returns a snapshot carrying no
// counts at all, and HasData() is false there — never fabricated zeros.
type Snapshot struct {
	At    time.Time
	State State

	Available   bool
	Complete    bool
	GeneratedAt time.Time // report.generatedAt, falling back to source_generated_at
	Total       int
	Received    int
	InProgress  int
	Completed   int
	Other       int
}

// HasData reports whether the counts are measured readings (ok/stale).
// The failure states — unavailable, offline, feed_error — carry no
// measured counts and must render the explicit absent state instead.
func (s Snapshot) HasData() bool {
	switch s.State {
	case StateOK, StateStale:
		return true
	}
	return false
}

// DefaultStatusPath is the projection path (the fixed feed contract).
const DefaultStatusPath = "/var/lib/mg3/feeds/site-b/orders.json"

// DefaultStaleAfter is the generatedAt age beyond which the feed counts
// stale (the contract is minute-updated: three missed updates).
const DefaultStaleAfter = 180 * time.Second

// minStaleAfter keeps tiny misconfigurations from flapping the lane.
const minStaleAfter = 60 * time.Second

// maxReportBytes bounds the projection file.
const maxReportBytes = 1 << 20

// Collector reads the projection. Zero value is not usable; call New.
type Collector struct {
	// Path; default from MG3_INQUIRIES_REPORT or DefaultStatusPath.
	Path string
	// StaleAfter is the freshness threshold; default 180s, clamped to >=60s.
	// Env MG3_INQUIRIES_STALE_SECONDS seeds it in New.
	StaleAfter time.Duration
	// Now stamps the sample; default time.Now.
	Now func() time.Time
}

// New returns a live collector with env-resolved defaults.
func New() *Collector {
	c := &Collector{
		Path:       os.Getenv("MG3_INQUIRIES_REPORT"),
		StaleAfter: DefaultStaleAfter,
		Now:        time.Now,
	}
	if c.Path == "" {
		c.Path = DefaultStatusPath
	}
	if raw := os.Getenv("MG3_INQUIRIES_STALE_SECONDS"); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			c.StaleAfter = time.Duration(secs) * time.Second
		}
	}
	return c
}

// Fetch reads and parses the projection. On any failure the returned
// snapshot carries the lane's explicit failure state (offline for a
// missing file, feed_error for a broken one) and the error is typed. It
// never panics.
func (c *Collector) Fetch(ctx context.Context) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{State: StateOffline}, &Error{Kind: KindUnavailable, Path: c.Path, Err: err}
	}
	path := c.Path
	if path == "" {
		path = DefaultStatusPath
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}

	f, err := os.Open(path)
	if err != nil {
		return Snapshot{At: now, State: StateOffline}, &Error{Kind: KindUnavailable, Path: path, Err: err}
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxReportBytes+1))
	if err != nil {
		return Snapshot{At: now, State: StateOffline}, &Error{Kind: KindUnavailable, Path: path, Err: err}
	}
	if len(body) > maxReportBytes {
		return Snapshot{At: now, State: StateFeedError}, &Error{Kind: KindTooLarge, Path: path, Err: errors.New("report exceeds cap")}
	}

	snap, err := parse(body, now, c.staleAfter())
	if err != nil {
		return Snapshot{At: now, State: StateFeedError}, &Error{Kind: KindMalformed, Path: path, Err: err}
	}
	return snap, nil
}

func (c *Collector) staleAfter() time.Duration {
	if c.StaleAfter < minStaleAfter {
		return minStaleAfter
	}
	return c.StaleAfter
}

// --- privacy-by-construction decode ---
//
// The structs below carry ONLY what the wall may show: availability,
// timestamps, the complete flag and per-inquiry status strings. Customer
// and request objects are deliberately absent from every struct, so
// encoding/json never materializes them.

type reportRaw struct {
	Available         *bool           `json:"available"` // required by the contract
	SourceGeneratedAt json.RawMessage `json:"source_generated_at"`
	Report            json.RawMessage `json:"report"`
}

type reportBody struct {
	GeneratedAt json.RawMessage `json:"generatedAt"`
	Complete    json.RawMessage `json:"complete"`
	Inquiries   []inqStatus     `json:"inquiries"`
}

// inqStatus decodes ONLY the status field of one inquiry.
type inqStatus struct {
	Status string `json:"status"`
}

func parse(body []byte, now time.Time, staleAfter time.Duration) (Snapshot, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return Snapshot{}, errors.New("report is not a JSON object")
	}
	var raw reportRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return Snapshot{}, err
	}
	if raw.Available == nil {
		return Snapshot{}, errors.New("available: missing (contract requires it)")
	}

	snap := Snapshot{At: now}
	if !*raw.Available {
		// Producer-explicit unavailability: honest state, no counts —
		// never zero-as-data.
		snap.State = StateUnavailable
		return snap, nil
	}
	snap.Available = true

	if isEmpty(raw.Report) {
		return Snapshot{}, errors.New("report: missing while available is true")
	}
	var rep reportBody
	if err := json.Unmarshal(raw.Report, &rep); err != nil {
		return Snapshot{}, fmt.Errorf("report: %w", err)
	}
	snap.Complete = flexBool(rep.Complete)
	snap.GeneratedAt = flexTime(rep.GeneratedAt)
	if snap.GeneratedAt.IsZero() {
		snap.GeneratedAt = flexTime(raw.SourceGeneratedAt)
	}
	for _, inq := range rep.Inquiries {
		snap.Total++
		// Status buckets — the intake's REAL vocabulary (raw passthrough
		// of future values is possible):
		//   RECEIVED    <- received
		//   IN PROGRESS <- contacted, quoted, held
		//   COMPLETED   <- confirmed
		//   OTHER       <- lost and any unknown future value
		switch normStatus(inq.Status) {
		case "received":
			snap.Received++
		case "contacted", "quoted", "held":
			snap.InProgress++
		case "confirmed":
			snap.Completed++
		default:
			snap.Other++
		}
	}

	// Freshness honesty (fulfillmon's ok/stale semantics, mirrored):
	// missing generatedAt reads stale, never fresh.
	age := time.Duration(0)
	if !snap.GeneratedAt.IsZero() {
		if a := now.Sub(snap.GeneratedAt); a > 0 {
			age = a
		}
	}
	if snap.GeneratedAt.IsZero() || age > staleAfter {
		snap.State = StateStale
	} else {
		snap.State = StateOK
	}
	return snap, nil
}

// normStatus canonicalizes a status string for bucketing: lowercase,
// trimmed, spaces folded to underscores ("In Progress" == "in_progress").
func normStatus(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.ReplaceAll(s, " ", "_")
}

func isEmpty(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return len(s) == 0 || s == "null"
}

// flexBool accepts bool / non-empty string / non-zero number truthiness.
func flexBool(raw json.RawMessage) bool {
	if isEmpty(raw) {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	}
	return false
}

// flexTime parses RFC3339 timestamps ("Z" or numeric offset); anything
// else (absent, number, unparsable) is "missing" and never an error.
func flexTime(raw json.RawMessage) time.Time {
	if isEmpty(raw) {
		return time.Time{}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
		return t
	}
	return time.Time{}
}
