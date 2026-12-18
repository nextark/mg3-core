// Package fulfillmon reads the SITE-A fulfillment projection written by the
// manual-shop-ops module: /var/lib/mg3/feeds/shop/
// var/public/wall_status.json (override with MG3_ORDER_FULFILLMENT_WALL_
// STATUS). It never touches the module's SQLite state — only the sanitized
// public projection — and turns it into a typed snapshot: open/blocked
// groups, counters and one of {ok, stale, offline, feed_error}.
package fulfillmon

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
	// KindUnavailable: the status file is missing or unreadable.
	KindUnavailable ErrorKind = "unavailable"
	// KindMalformed: the file is not the expected JSON object shape.
	KindMalformed ErrorKind = "malformed"
	// KindTooLarge: the file exceeded maxStatusBytes.
	KindTooLarge ErrorKind = "too_large"
)

// Error is a typed fulfillmon failure. Snapshot.State still carries
// StateOffline alongside it so the wall can render OFFLINE instead of stale.
type Error struct {
	Kind ErrorKind
	Path string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "fulfillmon: " + e.Path + ": " + string(e.Kind) + ": " + e.Err.Error()
	}
	return "fulfillmon: " + e.Path + ": " + string(e.Kind)
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// State is the fulfillment projection state enum.
type State string

const (
	StateOK        State = "ok"
	StateStale     State = "stale"
	StateOffline   State = "offline"
	StateFeedError State = "feed_error"
)

// Snapshot is one projection read. Timestamp fields are zero when the
// producer omitted them; ages are nil when they cannot be computed.
type Snapshot struct {
	At    time.Time
	State State

	Version   int64
	UpdatedAt time.Time // heartbeat; zero = missing
	// LastFeedSuccess is when the order feed last worked; zero = missing.
	LastFeedSuccess time.Time
	FeedError       bool
	FeedErrorText   string // string form of feed_error when given

	OpenOrders    int64
	OpenGroups    int64
	BlockedGroups int64
	SyncErrors    int64
	OldestOpenAt  time.Time
	NextOrderRef  string

	// Derived freshness bits (the old wall's ok/stale semantics).
	OK           bool
	Stale        bool
	HeartbeatAge *time.Duration // now - updated_at; nil when missing
	FeedAge      *time.Duration // now - last_feed_success; nil when missing
}

// DefaultStatusPath is the public projection path.
const DefaultStatusPath = "/var/lib/mg3/feeds/shop/wall_status.json"

// DefaultStaleAfter is the heartbeat age beyond which the feed counts stale.
const DefaultStaleAfter = 90 * time.Second

// minStaleAfter keeps tiny misconfigurations from flapping the pane.
const minStaleAfter = 30 * time.Second

// maxStatusBytes bounds the projection file.
const maxStatusBytes = 1 << 20

// Collector reads the projection. Zero value is not usable; call New.
type Collector struct {
	// Path; default from MG3_ORDER_FULFILLMENT_WALL_STATUS or
	// DefaultStatusPath.
	Path string
	// StaleAfter is the freshness threshold; default 90s, clamped to >=30s.
	// Env MG3_ORDER_FULFILLMENT_STALE_SECONDS seeds it in New.
	StaleAfter time.Duration
	// Now stamps the sample; default time.Now.
	Now func() time.Time
}

// New returns a live collector with env-resolved defaults.
func New() *Collector {
	c := &Collector{
		Path:       os.Getenv("MG3_ORDER_FULFILLMENT_WALL_STATUS"),
		StaleAfter: DefaultStaleAfter,
		Now:        time.Now,
	}
	if c.Path == "" {
		c.Path = DefaultStatusPath
	}
	if raw := os.Getenv("MG3_ORDER_FULFILLMENT_STALE_SECONDS"); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			c.StaleAfter = time.Duration(secs) * time.Second
		}
	}
	return c
}

// Fetch reads and parses the projection. On any failure the returned
// snapshot has State=StateOffline and the error is typed. It never panics.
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
	body, err := io.ReadAll(io.LimitReader(f, maxStatusBytes+1))
	if err != nil {
		return Snapshot{At: now, State: StateOffline}, &Error{Kind: KindUnavailable, Path: path, Err: err}
	}
	if len(body) > maxStatusBytes {
		return Snapshot{At: now, State: StateOffline}, &Error{Kind: KindTooLarge, Path: path, Err: errors.New("status exceeds cap")}
	}

	snap, err := parse(body, now, c.staleAfter())
	if err != nil {
		return Snapshot{At: now, State: StateOffline}, &Error{Kind: KindMalformed, Path: path, Err: err}
	}
	return snap, nil
}

func (c *Collector) staleAfter() time.Duration {
	if c.StaleAfter < minStaleAfter {
		return minStaleAfter
	}
	return c.StaleAfter
}

// --- lenient field extraction (JSON garbage in a field -> error; absent ->
// zero, matching the old wall's missing-field degradation) ---

type statusRaw struct {
	Version         json.RawMessage `json:"version"`
	UpdatedAt       json.RawMessage `json:"updated_at"`
	LastFeedSuccess json.RawMessage `json:"last_feed_success"`
	FeedError       json.RawMessage `json:"feed_error"`
	OpenOrders      json.RawMessage `json:"open_orders"`
	OpenGroups      json.RawMessage `json:"open_groups"`
	BlockedGroups   json.RawMessage `json:"blocked_groups"`
	SyncErrors      json.RawMessage `json:"sync_errors"`
	OldestOpenAt    json.RawMessage `json:"oldest_open_at"`
	NextOrderRef    json.RawMessage `json:"next_order_ref"`
}

func parse(body []byte, now time.Time, staleAfter time.Duration) (Snapshot, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return Snapshot{}, errors.New("status is not a JSON object")
	}
	var raw statusRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return Snapshot{}, err
	}

	snap := Snapshot{At: now}
	var err error
	if snap.Version, err = flexInt(raw.Version, "version"); err != nil {
		return Snapshot{}, err
	}
	if snap.OpenOrders, err = flexInt(raw.OpenOrders, "open_orders"); err != nil {
		return Snapshot{}, err
	}
	if snap.OpenGroups, err = flexInt(raw.OpenGroups, "open_groups"); err != nil {
		return Snapshot{}, err
	}
	if snap.BlockedGroups, err = flexInt(raw.BlockedGroups, "blocked_groups"); err != nil {
		return Snapshot{}, err
	}
	if snap.SyncErrors, err = flexInt(raw.SyncErrors, "sync_errors"); err != nil {
		return Snapshot{}, err
	}
	if snap.FeedError, snap.FeedErrorText, err = flexBool(raw.FeedError, "feed_error"); err != nil {
		return Snapshot{}, err
	}
	if snap.NextOrderRef, err = flexString(raw.NextOrderRef, "next_order_ref"); err != nil {
		return Snapshot{}, err
	}

	// Timestamps: unparsable/absent degrade to missing (-> stale), exactly
	// like the old wall's age computation.
	snap.UpdatedAt = flexTime(raw.UpdatedAt)
	snap.LastFeedSuccess = flexTime(raw.LastFeedSuccess)
	snap.OldestOpenAt = flexTime(raw.OldestOpenAt)

	if !snap.UpdatedAt.IsZero() {
		age := now.Sub(snap.UpdatedAt)
		if age < 0 {
			age = 0
		}
		snap.HeartbeatAge = &age
	}
	if !snap.LastFeedSuccess.IsZero() {
		age := now.Sub(snap.LastFeedSuccess)
		if age < 0 {
			age = 0
		}
		snap.FeedAge = &age
	}

	// The old wall's ok/stale semantics:
	//   ok    = heartbeat fresh AND no feed_error
	//   stale = heartbeat or feed age missing or beyond the threshold
	fresh := func(age *time.Duration) bool {
		return age != nil && *age <= staleAfter
	}
	snap.Stale = !fresh(snap.HeartbeatAge) || !fresh(snap.FeedAge)
	snap.OK = fresh(snap.HeartbeatAge) && !snap.FeedError

	switch {
	case snap.FeedError:
		snap.State = StateFeedError
	case snap.Stale:
		snap.State = StateStale
	default:
		snap.State = StateOK
	}
	return snap, nil
}

func isEmpty(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return len(s) == 0 || s == "null"
}

// flexInt accepts JSON numbers and numeric strings.
func flexInt(raw json.RawMessage, field string) (int64, error) {
	if isEmpty(raw) {
		return 0, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	switch t := v.(type) {
	case float64:
		return int64(t), nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s: not a number: %q", field, t)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("%s: not a number", field)
	}
}

// flexBool mirrors the old `bool(value)` truthiness: bool, non-empty string,
// non-zero number. Returns the string form when one was given.
func flexBool(raw json.RawMessage, field string) (bool, string, error) {
	if isEmpty(raw) {
		return false, "", nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, "", fmt.Errorf("%s: %w", field, err)
	}
	switch t := v.(type) {
	case bool:
		return t, "", nil
	case string:
		return t != "", t, nil
	case float64:
		return t != 0, "", nil
	default:
		return false, "", fmt.Errorf("%s: not a flag", field)
	}
}

// flexString accepts JSON strings and numbers (rendered without decimals).
func flexString(raw json.RawMessage, field string) (string, error) {
	if isEmpty(raw) {
		return "", nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("%s: not a string", field)
	}
}

// flexTime parses RFC3339 timestamps ("Z" or numeric offset); anything else
// (absent, number, unparsable) is "missing" and never an error.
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
