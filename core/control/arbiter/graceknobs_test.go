package arbiter

// The moved grace knobs (operator 2026-11-01): the three grace windows are
// config/cards.json data (flip_cooloff_secs / managed_idle_flip_secs /
// abandoned_idle_secs) whose values moved unchanged (120/15/420) with
// compiled arbiter defaults — an absent or non-positive field must behave
// exactly as before and never silently zero a grace. The whole existing suite
// runs on knob-less fixtures (regdir) and pins the behavior these defaults
// produce; these tests pin the defaulting contract itself. Hermetic: each
// test builds an in-process arbiter over a temp-dir registry (regdir's
// models/personas copied, cards.json rendered per test) with the shared fakes.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// graceCardsJSON renders a regdir-shape cards.json whose fixture card carries
// the classic arbiter bounds plus the given extra knob fields (raw JSON
// fragments like `,"flip_cooloff_secs": 300`, or "" for none).
func graceCardsJSON(knobs string) string {
	return `{"cards": [
  {"uuid": "` + fixtureCard + `", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200` + knobs + `}
]}`
}

// newArbAt builds an Arbiter over a temp-dir registry whose cards.json is
// graceCardsJSON(knobs), with the shared fakes and a clock pinned at at.
func newArbAt(t *testing.T, knobs string, at time.Time) (*Arbiter, *fakeClock) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"models.json", "personas.json"} {
		raw, err := os.ReadFile(filepath.Join("regdir", name))
		if err != nil {
			t.Fatalf("read regdir/%s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cards.json"), []byte(graceCardsJSON(knobs)), 0o644); err != nil {
		t.Fatalf("write cards.json: %v", err)
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	a, err := NewWithDeps(reg, []string{fixtureCard}, nil, newFakeLiveness(), newFakeVram(), newFakeHostram(), "")
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	clk := &fakeClock{t: at}
	a.clockOver = clk.now
	return a, clk
}

// TestGraceKnobReadersDefaultToTheCompiledValues pins the moved graces'
// defaulting contract: absent fields read as today's compiled values
// 120/30/420 (behavior-identical), configured values win verbatim, and a
// wrong (0 / negative) field falls back to the default — it never silently
// zeroes a grace. The batch more-gap (docs/BATCH_RELEASE_PLAN.md R3) is a
// fourth such knob: absent or non-positive `batch_gap_secs` reads the
// compiled 540 s (the journal's p90 507 s rounded).
func TestGraceKnobReadersDefaultToTheCompiledValues(t *testing.T) {
	t.Parallel()

	// POS (absent): the defaults are exactly the historical values.
	a, _ := newArbAt(t, "", newClock().now())
	if got := a.cardFlipCooloff(fixtureCard); got != 120*time.Second {
		t.Errorf("absent flip_cooloff_secs: reader = %v, want the compiled 120s", got)
	}
	if got := a.cardManagedIdleFlip(fixtureCard); got != 30*time.Second {
		t.Errorf("absent managed_idle_flip_secs: reader = %v, want the compiled 30s", got)
	}
	if got := a.cardAbandonedIdle(fixtureCard); got != 420*time.Second {
		t.Errorf("absent abandoned_idle_secs: reader = %v, want the compiled 420s", got)
	}
	if got := a.cardBatchGap(fixtureCard); got != 540*time.Second {
		t.Errorf("absent batch_gap_secs: reader = %v, want the compiled 540s (the journal's p90 507s rounded)", got)
	}

	// POS (configured): the data wins verbatim (values changed here only to
	// prove they are read; the deployed file carries 120/30/420/540).
	a2, _ := newArbAt(t, `, "flip_cooloff_secs": 300, "managed_idle_flip_secs": 25, "abandoned_idle_secs": 600, "batch_gap_secs": 120`, newClock().now())
	if got := a2.cardFlipCooloff(fixtureCard); got != 300*time.Second {
		t.Errorf("configured flip_cooloff_secs: reader = %v, want 300s", got)
	}
	if got := a2.cardManagedIdleFlip(fixtureCard); got != 25*time.Second {
		t.Errorf("configured managed_idle_flip_secs: reader = %v, want 25s", got)
	}
	if got := a2.cardAbandonedIdle(fixtureCard); got != 600*time.Second {
		t.Errorf("configured abandoned_idle_secs: reader = %v, want 600s", got)
	}
	if got := a2.cardBatchGap(fixtureCard); got != 120*time.Second {
		t.Errorf("configured batch_gap_secs: reader = %v, want 120s", got)
	}

	// NEG (wrong values): 0 and negatives never zero a grace — the compiled
	// default applies, so a typo'd config degrades to today's behavior.
	a3, _ := newArbAt(t, `, "flip_cooloff_secs": 0, "managed_idle_flip_secs": -5, "abandoned_idle_secs": 0, "batch_gap_secs": 0`, newClock().now())
	if got := a3.cardFlipCooloff(fixtureCard); got != 120*time.Second {
		t.Errorf("zero flip_cooloff_secs: reader = %v, want the compiled 120s (never a silent zero)", got)
	}
	if got := a3.cardManagedIdleFlip(fixtureCard); got != 30*time.Second {
		t.Errorf("negative managed_idle_flip_secs: reader = %v, want the compiled 30s (never a silent zero)", got)
	}
	if got := a3.cardAbandonedIdle(fixtureCard); got != 420*time.Second {
		t.Errorf("zero abandoned_idle_secs: reader = %v, want the compiled 420s (never a silent zero)", got)
	}
	if got := a3.cardBatchGap(fixtureCard); got != 540*time.Second {
		t.Errorf("zero batch_gap_secs: reader = %v, want the compiled 540s (never a silent zero)", got)
	}
}
