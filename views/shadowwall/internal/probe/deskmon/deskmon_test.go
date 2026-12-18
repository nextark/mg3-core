package deskmon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixNow = time.Date(2026, 11, 3, 1, 0, 0, 0, time.UTC)

// healthOK is the desk's answer as it reads live (2026-11-25), extra fields included.
const healthOK = `{"status": "ok", "tape_age_seconds": 2.0, "tape_reason": null,
	"paper_updated": "2026-11-25T11:20:19.342000+00:00", "live_gate": {"hard_disabled": true, "order_routes": "none"}}`

// answer serves one health body with a status code.
func answer(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

// fixture writes a mirror tree shaped like the live one (2026-11-25) and points a
// collector at it and at a health server running h.
func fixture(t *testing.T, files map[string]string, h http.Handler) *Collector {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Collector{Root: root, HealthURL: srv.URL + "/healthz", Client: srv.Client(), Now: func() time.Time { return fixNow }}
}

const secretMarker = "98880.81"

func liveTree() map[string]string {
	return map[string]string{
		regimeFile: `{"generated_from": "2026-11-03 00:15:00+00:00", "phase": "HARVEST", "rolling_hit": 0.75,
			"last_episode_t": "2026-10-31 23:45:00+00:00", "last_episode_side": -1.0}`,
		paperFile: `{"updated": "2026-11-03T00:45:18.027000+00:00", "open_positions": 2,
			"money_proof": {"equity": ` + secretMarker + `}, "journal": {"note": "long the spring"}}`,
		"development/paper/paper_state.json":                 `{"equity": ` + secretMarker + `}`,
		researchDir + "/a.json":                              `{"hypothesis": "secret"}`,
		researchDir + "/b.json":                              `{}`,
		deepReadsDir + "/20261103-001416-session_extreme.md": "read",
		deepReadsDir + "/20261102-200905-price_move.md":      "read",
		deepReadsDir + "/20261001-000000-old.md":             "read",
		deepReadsDir + "/events.jsonl":                       "{}",
	}
}

func TestFetchTheLiveShape(t *testing.T) {
	t.Parallel()
	snap, err := fixture(t, liveTree(), answer(200, healthOK)).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Health != HealthOK || !snap.HealthAt.Equal(fixNow) {
		t.Errorf("health = %q at %v", snap.Health, snap.HealthAt)
	}
	if snap.MirrorAt.IsZero() {
		t.Error("mirror age unread")
	}
	if !snap.RegimeKnown || snap.RegimePhase != "HARVEST" || snap.RollingHit != 0.75 ||
		!snap.LastEpisode.Equal(time.Date(2026, 10, 31, 23, 45, 0, 0, time.UTC)) {
		t.Errorf("regime = %+v", snap)
	}
	if !snap.PaperKnown || snap.PaperOpen != 2 || snap.PaperUpdatedAt.IsZero() {
		t.Errorf("paper = %+v", snap)
	}
	if snap.ResearchQueue != 2 {
		t.Errorf("research queue = %d", snap.ResearchQueue)
	}
	if snap.DeepReads24h != 2 || !snap.LastDeepRead.Equal(time.Date(2026, 11, 3, 0, 14, 16, 0, time.UTC)) {
		t.Errorf("deep reads = %d, last %v", snap.DeepReads24h, snap.LastDeepRead)
	}
}

// The files of Desk 2 (under phone/) are not read any more: a tree laid out the old
// way reads as absent, not as data.
func TestOldLayoutIsNotRead(t *testing.T) {
	t.Parallel()
	old := map[string]string{}
	for name, body := range liveTree() {
		old["phone/"+name] = body
	}
	snap, err := fixture(t, old, answer(200, healthOK)).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.RegimeKnown || snap.PaperKnown || snap.ResearchQueue != 0 || snap.DeepReads24h != 0 || !snap.LastDeepRead.IsZero() {
		t.Errorf("old layout read as data: %+v", snap)
	}
}

// Only counts, ages, the phase and reachability cross this package.
func TestNoMarketTextCrosses(t *testing.T) {
	t.Parallel()
	snap, err := fixture(t, liveTree(), answer(200, healthOK)).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{secretMarker, "long the spring", "secret", "session_extreme", "hard_disabled", "order_routes"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("%q crossed: %s", leak, raw)
		}
	}
}

func TestHealthStatuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want Health
	}{
		{"ok with the live extras", healthOK, HealthOK},
		{"degraded", `{"status": "degraded", "tape_reason": "stale"}`, HealthDegraded},
		{"unknown fields tolerated", `{"status": "ok", "future": {"a": [1, 2]}}`, HealthOK},
	} {
		snap, err := fixture(t, liveTree(), answer(200, tc.body)).Fetch(context.Background())
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if snap.Health != tc.want || !snap.HealthAt.Equal(fixNow) {
			t.Errorf("%s: health = %q at %v, want %q at %v", tc.name, snap.Health, snap.HealthAt, tc.want, fixNow)
		}
	}
}

// An answer that is not a usable status is a typed error: the wall goes stale, it
// never shows an "ok" nobody said.
func TestMalformedHealthIsTyped(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"not json":        "<html>bad gateway</html>",
		"empty":           "",
		"not an object":   `["ok"]`,
		"no status":       `{"tape_age_seconds": 2.0}`,
		"null status":     `{"status": null}`,
		"status a number": `{"status": 1}`,
		"unknown status":  `{"status": "starting"}`,
		"empty status":    `{"status": ""}`,
	} {
		snap, err := fixture(t, liveTree(), answer(200, body)).Fetch(context.Background())
		if snap != nil || !IsKind(err, KindMalformed) {
			t.Errorf("%s: got (%v, %v), want nil + malformed", name, snap, err)
		}
	}
}

// No answer is a fact, not an error, and its clock runs from the last answer (from
// the collector's first read until there has been one).
func TestNoAnswerKeepsTheLastAnswersInstant(t *testing.T) {
	t.Parallel()
	up := true
	now := fixNow
	c := fixture(t, liveTree(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if up {
			answer(200, healthOK)(w, r)
			return
		}
		answer(503, `{"status": "ok"}`)(w, r) // a refusal is no answer, whatever it says
	}))
	c.Now = func() time.Time { return now }

	snap, err := c.Fetch(context.Background())
	if err != nil || snap.Health != HealthOK || !snap.HealthAt.Equal(fixNow) {
		t.Fatalf("up: %+v, %v", snap, err)
	}
	up, now = false, fixNow.Add(11*time.Minute)
	snap, err = c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Health != HealthNone || !snap.HealthAt.Equal(fixNow) || !snap.At.Equal(now) {
		t.Errorf("down: health %q last answered %v (read at %v)", snap.Health, snap.HealthAt, snap.At)
	}
	if !snap.RegimeKnown || snap.MirrorAt.IsZero() {
		t.Errorf("the mirror is still read while host-a is silent: %+v", snap)
	}
	up, now = true, fixNow.Add(12*time.Minute)
	if snap, err = c.Fetch(context.Background()); err != nil || snap.Health != HealthOK || !snap.HealthAt.Equal(now) {
		t.Errorf("back: %+v, %v", snap, err)
	}
}

func TestNeverAnsweredStartsItsClockAtTheFirstRead(t *testing.T) {
	t.Parallel()
	c := fixture(t, liveTree(), answer(500, ""))
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Health != HealthNone || !snap.HealthAt.Equal(fixNow) {
		t.Errorf("first read: health %q since %v", snap.Health, snap.HealthAt)
	}
}

func TestUnreachableAndSlowPagesAreNoAnswer(t *testing.T) {
	t.Parallel()
	closed := fixture(t, liveTree(), answer(200, healthOK))
	closed.HealthURL = "http://127.0.0.1:1/healthz" // nothing listens
	slow := fixture(t, liveTree(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	slow.Client = &http.Client{Timeout: 50 * time.Millisecond}
	for name, c := range map[string]*Collector{"refused": closed, "timeout": slow} {
		snap, err := c.Fetch(context.Background())
		if err != nil || snap.Health != HealthNone {
			t.Errorf("%s: got (%+v, %v), want no answer and no error", name, snap, err)
		}
	}
}

func TestCancelledReadIsUnavailable(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fixture(t, liveTree(), answer(200, healthOK)).Fetch(ctx); !IsKind(err, KindUnavailable) {
		t.Errorf("err = %v", err)
	}
}

// The mirror's age is the newest mtime of any file under the root, at any depth.
func TestMirrorAgeIsTheNewestFile(t *testing.T) {
	t.Parallel()
	c := fixture(t, liveTree(), answer(200, healthOK))
	old := fixNow.Add(-5 * time.Hour)
	newest := fixNow.Add(-2*time.Hour - 30*time.Minute)
	err := filepath.WalkDir(c.Root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = os.Chtimes(p, old, old)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(c.Root, deepReadsDir, "events.jsonl")
	if err := os.Chtimes(deep, newest, newest); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.MirrorAt.Equal(newest) {
		t.Errorf("mirror at %v, want %v", snap.MirrorAt, newest)
	}
}

// An empty mirror is read as "no file", not as a fresh one; a missing root is an
// error, the pane goes stale.
func TestMirrorAbsentOrEmpty(t *testing.T) {
	t.Parallel()
	snap, err := fixture(t, nil, answer(200, healthOK)).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.MirrorAt.IsZero() || snap.RegimeKnown || snap.PaperKnown || !snap.LastDeepRead.IsZero() || snap.DeepReads24h != 0 || snap.ResearchQueue != 0 {
		t.Errorf("empty mirror read as data: %+v", snap)
	}
	c := fixture(t, nil, answer(200, healthOK))
	c.Root = filepath.Join(c.Root, "gone")
	if snap, err := c.Fetch(context.Background()); snap != nil || !IsKind(err, KindUnavailable) {
		t.Errorf("no mirror: got (%v, %v), want nil + unavailable", snap, err)
	}
}

func TestMalformedFileIsTyped(t *testing.T) {
	t.Parallel()
	for _, file := range []string{regimeFile, paperFile} {
		tree := liveTree()
		tree[file] = "{"
		if snap, err := fixture(t, tree, answer(200, healthOK)).Fetch(context.Background()); snap != nil || !IsKind(err, KindMalformed) {
			t.Errorf("%s: got (%v, %v), want nil + malformed", file, snap, err)
		}
	}
}
