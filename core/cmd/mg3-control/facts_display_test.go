package main

// Display-facts wiring (INV-queue-16 display use, D20 §3.2-§3.4): the
// production /v1/queue display path feeds THE estimator real facts built from
// the arbiter's read-only claimable-remainders accessor, the queue's live
// running rows and the live continuation Snapshot (see
// core/control/gateway/receipts.go displayFacts).
//
// The fixture's jobs are `service:` background jobs (scripts), not coder
// sessions: they name a non-coding persona (llm.chat, the production `general`
// shape) and carry NO session identity. The sessionless-coding gate
// (INV-queue-28) refuses a sessionless admit of an llm.coding persona, and a
// sessioned job would make the fixture's own history samples the entry's
// canary conversation — the canary follow-up defer (INV-queue-7) would then
// hold the fixture's next job behind its own seeded history. The
// queue's fixture convention (internal_helpers_test.go fixtureIdentity) is
// the same: sessionless on a non-coding persona.
//
// POS+NEG pair, hand-computed from the SPEC FORMULA (never re-derived by
// calling the estimator under test):
//
//	card_free(entry) = Σ occupant est_duration + Σ reported claimable remainders
//
// POS (with facts): one controlled running job (its duration reads the
// persona's completion history [10, 10]; live progress is unreported) plus a
// real refused Acquire whose durable waiting claim carries the 120 s
// refusal-freshness remainder => frees_in = 130 s bounded on both sides.
// NEG (without facts): a card the arbiter has no reportable state for (no
// configured arbiter bounds — the same condition as the gateway suite's
// fail-open pin) and a held host-RAM mutex (its remainder is unbounded) =>
// latest_secs honestly null, never a fabricated bound.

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
	"github.com/nextark/mg3-core/core/control/gateway"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// factCard is the single governed card of the facts fixture.
const factCard = "GPU-11111111-2222-3333-4444-555555555555"

// factClock is the injected display clock (queue + gateway): the history
// arithmetic needs real started/finished distances. The arbiter keeps its own
// wall clock (NewWithDeps injects no clock), so remainder assertions carry a
// small real-time tolerance.
type factClock struct{ now time.Time }

func newFactClock() *factClock { return &factClock{now: time.Unix(1_730_000_000, 0)} }

func (c *factClock) Now() time.Time                  { return c.now }
func (c *factClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }
func (c *factClock) Advance(d time.Duration)         { c.now = c.now.Add(d) }

// acceptSeam accepts every offer (the display fixture needs jobs running and
// completing, not dispatch semantics).
type acceptSeam struct{}

func (*acceptSeam) Offer(_ wire.Dispatched) queue.OfferOutcome { return queue.OfferAccepted }
func (*acceptSeam) Cancel(_ string) error                      { return nil }

// factLiveness/factVram/factHostram are the arbiter's injected views (the
// production arbiter leaves VRAM unproven and fences every grant; the display
// fixture proves VRAM so the public surface can reach the states it feeds).
type factLiveness struct{}

func (factLiveness) StartTicks(_ int) (int64, error) { return 999, nil }

type factVram struct{}

func (factVram) FreeMB(_ string, _ time.Time) (int, error) { return 50000, nil }

type factHostram struct{ excluded map[string]bool }

func (h factHostram) Excluded(key string) bool { return h.excluded[key] }

// factConfig writes the facts fixture registry. withBounds carries the card's
// arbiter bounds (flip_hold_secs / refusal_fresh_secs / TTLs); without them
// the arbiter refuses to decide for the card (no_card) and reports no
// claimable state for it — the honest "without facts" condition.
func factConfig(t *testing.T, withBounds bool) string {
	t.Helper()
	dir := t.TempDir()
	models := `{
  "models": {
    "model-scripts": {"id": "model-scripts", "path": "/var/lib/mg3/models/model-scripts.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000},
    "model-excluded": {"id": "model-excluded", "path": "/var/lib/mg3/models/model-excluded.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000,
      "host_ram_exclusion": true}
  }
}`
	bounds := ""
	if withBounds {
		bounds = `,
     "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
     "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200`
	}
	cards := `{
  "cards": [
    {"uuid": "` + factCard + `", "bdf": "00000000:01:00.0",
     "vram_floor_mb": 30000, "resident_lane": "model-scripts", "resident_model_key": "model-scripts"` + bounds + `}
  ],
  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}
}`
	personas := `{
  "personas": [
    {"persona": "model-scripts", "capabilities": ["llm.chat"],
     "model": "model-scripts", "card_chain": ["` + factCard + `"], "default_priority": 3}
  ]
}`
	for name, body := range map[string]string{"models.json": models, "cards.json": cards, "personas.json": personas} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// factEnv is one display fixture: the production composition (queue +
// arbiter + gateway) over the facts registry.
type factEnv struct {
	handler http.Handler
	q       *queue.Queue
	arb     *arbiter.Arbiter
	clk     *factClock
}

func newFactEnv(t *testing.T, withBounds bool, hostRAM map[string]bool) *factEnv {
	t.Helper()
	reg, err := config.Load(factConfig(t, withBounds))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	clk := newFactClock()
	state := t.TempDir()
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(state, "queue.sqlite3"),
		Clock: clk})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	arb, err := arbiter.NewWithDeps(reg, []string{factCard}, nil,
		factLiveness{}, factVram{}, factHostram{excluded: hostRAM}, filepath.Join(state, "arbiter"))
	if err != nil {
		t.Fatalf("arbiter.NewWithDeps: %v", err)
	}
	gw, err := gateway.New(reg, q, arb, gateway.Options{
		GenStorePath: filepath.Join(state, "generations.sqlite3"), Clock: clk})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	return &factEnv{handler: gw.Handler(), q: q, arb: arb, clk: clk}
}

// seedHistory runs two real 10 s completions of persona model-scripts: they are
// the estimator's completion-history samples (est_duration [10, 10]) and its
// decode-rate observations (40 t/s). The persona declares no llm.coding and
// the samples carry no session (the fixture's jobs are scripts — see the
// file header).
func (e *factEnv) seedHistory(t *testing.T) {
	t.Helper()
	for i := 0; i < 2; i++ {
		adm := e.q.Admit(queue.AdmitInput{Subject: "service:hist", Persona: "model-scripts"})
		if adm.Error != nil {
			t.Fatalf("admit history sample: %v", adm.Error)
		}
		if _, out, err := e.q.Dispatch(&acceptSeam{}); err != nil || out != queue.OfferAccepted {
			t.Fatalf("dispatch history sample: out=%v err=%v", out, err)
		}
		e.clk.Advance(10 * time.Second)
		if _, err := e.q.CompleteResult(wire.Result{JobID: adm.Job.JobID,
			Payload: json.RawMessage(`{"ok":true}`),
			Timings: &wire.Timings{PromptTokens: 100, CachedTokens: 0, GeneratedTokens: 40,
				DecodeTPS: 40, PrefillTPS: 50, SwitchMs: 2000,
				KVClassAtStart: wire.KVClassCold, Model: "model-scripts", Card: factCard}}); err != nil {
			t.Fatalf("complete history sample: %v", err)
		}
	}
}

// startRunning admits and dispatches the controlled running job — the card's
// occupant.
func (e *factEnv) startRunning(t *testing.T) {
	t.Helper()
	adm := e.q.Admit(queue.AdmitInput{Subject: "service:live", Persona: "model-scripts"})
	if adm.Error != nil {
		t.Fatalf("admit running job: %v", adm.Error)
	}
	if _, out, err := e.q.Dispatch(&acceptSeam{}); err != nil || out != queue.OfferAccepted {
		t.Fatalf("dispatch running job: out=%v err=%v", out, err)
	}
}

// seedCooloff drives the arbiter's REAL refusal path to produce the durable
// cooloff state: a second, no-more-urgent owner is refused while the card is
// held (INV-arbiter-2), and the refusal persists the durable waiting claim
// (INV-arbiter-11) whose remaining freshness window (refusal_fresh_secs =
// 120s in this fixture) IS the claimable cooloff the display reports. No raw
// SQL and no hand-shaped rows: the state under assertion is production-written
// durable state, reached through the arbiter's public surface.
func (e *factEnv) seedCooloff(t *testing.T) {
	t.Helper()
	if res := e.arb.Acquire(arbiter.Request{
		Card: factCard, Owner: "holder", Priority: 2,
		TTLSeconds: 900, OwnerPID: 1000, JobID: "job-holder", Reason: "hold",
	}); res.State != "granted" {
		t.Fatalf("Acquire(holder) = %q, want granted (the card's holder)", res.State)
	}
	if res := e.arb.Acquire(arbiter.Request{
		Card: factCard, Owner: "waiter", Priority: 2,
		TTLSeconds: 900, OwnerPID: 1001, JobID: "job-waiter", Reason: "wait",
	}); res.State == "granted" {
		t.Fatalf("Acquire(waiter) = %q, want a named refusal (equal priority does not evict, INV-arbiter-2)", res.State)
	}
}

// freesIn is the decoded per-card free window from the production overview.
type freesIn struct {
	Cards []struct {
		Entry   string `json:"entry"`
		FreesIn struct {
			EarliestSecs float64  `json:"earliest_secs"`
			LatestSecs   *float64 `json:"latest_secs"`
		} `json:"frees_in"`
	} `json:"cards"`
}

func (e *factEnv) overview(t *testing.T) freesIn {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/queue", nil)
	req.Header.Set("Authorization", "Bearer service:chat")
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/queue = %d, want 200", rec.Code)
	}
	var ov freesIn
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v\nbody: %s", err, rec.Body.String())
	}
	if len(ov.Cards) != 1 || ov.Cards[0].Entry != factCard {
		t.Fatalf("overview cards = %+v, want the one chain entry %q", ov.Cards, factCard)
	}
	return ov
}

// TestDisplayFactsBoundedWithFacts is the POS: with facts the free window is
// bounded and equals the spec formula's hand computation.
func TestDisplayFactsBoundedWithFacts(t *testing.T) {
	env := newFactEnv(t, true, nil)
	env.seedHistory(t)
	env.seedCooloff(t)
	env.startRunning(t)

	// Hand computation (D20 §3.4):
	//   occupant est_duration = persona history [10, 10] (live progress is
	//     unreported, so the estimator widens to completion history)
	//   claimable remainders  = cooloff 120 (refusal_fresh_secs) + 0 + 0 + 0
	//   card_free             = [130, 130]
	// The arbiter stamps the cooloff on its own wall clock, so the observed
	// remainder is 120 minus the test's own elapsed wall time (ms).
	want := 130.0
	got := env.overview(t)
	fr := got.Cards[0].FreesIn
	if fr.LatestSecs == nil {
		t.Fatalf("frees_in.latest_secs = null with facts present, want bounded (≈%.0f)", want)
	}
	if *fr.LatestSecs > want+0.001 || *fr.LatestSecs < want-5 {
		t.Fatalf("frees_in.latest_secs = %v, want ≈%.0f (10 history + 120 cooloff)", *fr.LatestSecs, want)
	}
	if fr.EarliestSecs > want+0.001 || fr.EarliestSecs < want-5 {
		t.Fatalf("frees_in.earliest_secs = %v, want ≈%.0f (fully-observed arithmetic bounds both sides)", fr.EarliestSecs, want)
	}
}

// TestDisplayFactsUnreportedFailsOpenToNull is the NEG: without facts the
// latest bound is honestly null (the fail-open pin) — the lower bound keeps
// only what observations support.
func TestDisplayFactsUnreportedFailsOpenToNull(t *testing.T) {
	t.Run("card with no reportable arbiter state", func(t *testing.T) {
		// No arbiter bounds on the card: the arbiter refuses to decide for it
		// (no_card) and reports no claimable state — unreported, never a
		// fabricated zero remainder.
		env := newFactEnv(t, false, nil)
		env.seedHistory(t)
		env.startRunning(t)

		got := env.overview(t)
		fr := got.Cards[0].FreesIn
		if fr.LatestSecs != nil {
			t.Fatalf("frees_in.latest_secs = %v, want null (unreported claimable remainders)", *fr.LatestSecs)
		}
		if fr.EarliestSecs != 10 {
			t.Fatalf("frees_in.earliest_secs = %v, want 10 (the occupant's history lower bound)", fr.EarliestSecs)
		}
	})

	t.Run("host-RAM mutex held", func(t *testing.T) {
		// The host-RAM lock is released only by its holder (INV-arbiter-12):
		// its remainder is unbounded, so the latest bound must fail open
		// rather than fabricate one. The holder is the fixture's registered
		// exclusion-class runtime (model-excluded): the grant record's runtime must
		// be one the registry can mint (Reviewer blocker 4, 65f5c1b9), so an
		// unregistered name like the retired excluded-runtime-125b is refused before
		// the lock can arm.
		env := newFactEnv(t, true, map[string]bool{"model-excluded": true})
		env.seedHistory(t)
		env.startRunning(t)
		if res := env.arb.Acquire(arbiter.Request{
			Card: factCard, Owner: "excl", Unit: "model-excluded", Priority: 2,
			TTLSeconds: 900, OwnerPID: 1000, JobID: "job-excl", Reason: "resident",
		}); res.State != "granted" {
			t.Fatalf("Acquire(excl) = %q, want granted (arms the host-RAM lock)", res.State)
		}

		got := env.overview(t)
		fr := got.Cards[0].FreesIn
		if fr.LatestSecs != nil {
			t.Fatalf("frees_in.latest_secs = %v, want null while the host-RAM mutex is held", *fr.LatestSecs)
		}
		if fr.EarliestSecs != 10 {
			t.Fatalf("frees_in.earliest_secs = %v, want 10 (the occupant's history lower bound)", fr.EarliestSecs)
		}
	})
}
