package gateway

// A5 (2026-11-25): one overview request calls the
// arbiter's residency probe at most once. Before A5, displayFacts.Claimable
// called arb.Claimable per entry, and each per-card claimable read ran the
// excluded-runtime residency probe (a systemctl fork) under the arbiter's
// lock — so a N-card overview paid for N probes of a fact that does not
// depend on the card. Now the request reads the arbiter once (ClaimableAll,
// cached on the facts provider for the request) and the probe is asked at
// most once, outside the lock.
//
// The pin builds a registry with TWO governed cards (and a remote slot the
// arbiter does not govern), admits a job whose persona chain spans all
// three, and counts the residency probe calls of one real GET /v1/queue:
// exactly one. The old per-card code made two (one per governed card). The
// probe is a plain closure (the wiring's excludedResidencyProbe seam), so
// the count is the fork count.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
)

// twoCardGatewayFixture builds the A3 fixture's shape with TWO local cards
// (both governed by the arbiter) plus one remote slot (ungoverned), and a
// persona whose card chain spans all three. The returned probe counter is
// the residency probe's call count for the arbiter this fixture owns.
func twoCardGatewayFixture(t *testing.T) (*queue.Queue, *Server, *fakeClockAt, func() int) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {"chat.t": {"id": "chat.t",
			"path": "/var/lib/mg3/models/chat.t.gguf", "quantization": "Q6_K_M",
			"context": 4096, "kv_type": "Q8_K", "size_bytes": 1000}}}`,
		"cards.json": `{"cards": [
			{"uuid": "GPU-a", "bdf": "00000000:01:00.0", "vram_floor_mb": 3000,
			 "resident_lane": "chat.t", "resident_model_key": "chat.t",
			 "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200},
			{"uuid": "GPU-b", "bdf": "00000000:02:00.0", "vram_floor_mb": 3000,
			 "resident_lane": "chat.t", "resident_model_key": "chat.t",
			 "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200}],
			"slots": {"remote-device-a": {"host": "127.0.0.1", "port": 8081,
			"endpoint": "http://127.0.0.1:8081/v1/chat/completions", "enabled": true,
			"model": "chat.t",
			"advertised": "/data/device-a/models/chat.t.gguf",
			"wake": "http://127.0.0.1:9090/v1/runtime/device-a/wake"}},
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"],
			"model": "chat.t", "card_chain": ["GPU-a", "GPU-b", "remote-device-a"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	arb, err := arbiter.New(reg, reg.Cards(), filepath.Join(dir, "arbiter.sqlite3"), stubVRAM{})
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	probeCalls := 0
	arb.SetExcludedResidencyProbe(func() (string, error) {
		probeCalls++
		return "", nil // nothing excluded is up: the cards read free
	})
	sl, err := NewStreamListener(q, StreamOptions{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Conn:         unboundListener{},
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("NewStreamListener: %v", err)
	}
	t.Cleanup(sl.Stop)
	s, err := New(reg, q, arb, Options{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return q, s, clk, func() int { return probeCalls }
}

// TestOneOverviewRequestCallsTheResidencyProbeAtMostOnce (A5) drives a real
// GET /v1/queue whose job's persona chain spans two governed cards and a
// remote slot, and counts the residency probe: exactly one call. The old
// per-card code called it once per governed card (two here) — and each call
// ran under the arbiter's lock.
func TestOneOverviewRequestCallsTheResidencyProbeAtMostOnce(t *testing.T) {
	t.Parallel()
	q, s, clk, probeCalls := twoCardGatewayFixture(t)

	// A queued job whose chain spans both governed cards and the slot: the
	// overview's card views ask the claimable fact for every one of them.
	adm := q.Admit(queue.AdmitInput{Subject: "service:pin", Persona: "chat.t"})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	_ = clk

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/queue = http %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Cards []struct {
			Entry string `json:"entry"`
		} `json:"cards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("overview body: %v", err)
	}
	if len(body.Cards) != 3 {
		t.Fatalf("the overview reports %d card views, want 3 (both governed cards and the slot): %+v", len(body.Cards), body.Cards)
	}
	if n := probeCalls(); n != 1 {
		t.Fatalf("one overview request made %d residency-probe calls, want 1 (the probe is a card-independent fact, asked once per view; the old per-card code made 2 — one per governed card — each under the arbiter's lock)", n)
	}

	// The second request pays for the fact again (a fresh view) but still
	// once — never per card.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/v1/queue", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("second GET /v1/queue = http %d, want 200", rec2.Code)
	}
	if n := probeCalls(); n != 2 {
		t.Fatalf("two overview requests made %d residency-probe calls, want 2 (one per view, never per card)", n)
	}
}
