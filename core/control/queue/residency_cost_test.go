package queue

// P1 measured-residency cost feed (plan §P1): the per-session EWMA of the
// measured prefill rate and the resident prompt size — the expected re-prefill
// cost a displacement would trigger. Every expected number below is computed
// from the SPEC FORMULA by hand (failures.md root 2: the tests never re-derive
// expectations by calling the code under test); rows are written through the
// store's single telemetry writer, oldest-first insertion = oldest-first
// rowid.

import (
	"math"
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// feedCard is the chain-entry id the feed fixtures record as the telemetry
// card identity (RF4's join convention — the estimator_test testCard shape).
const feedCard = "entry-a"

// feedTim builds one measured generation's timings on feedCard.
func feedTim(prompt int64, prefillTPS float64) *wire.Timings {
	return &wire.Timings{
		PromptTokens: prompt, CachedTokens: 0, GeneratedTokens: 10,
		DecodeTPS: 40, PrefillTPS: prefillTPS,
		KVClassAtStart: wire.KVClassCold, Model: "model-coding", Card: feedCard,
	}
}

// seedMeasuredGeneration writes one job row (carrying the session identity)
// and its measured telemetry row (carrying the measurement) — the two halves
// the residency feed joins.
func seedMeasuredGeneration(t *testing.T, st *store, jobID, session string, tim *wire.Timings) {
	t.Helper()
	j := Job{JobID: jobID, Persona: "model-coding", SessionID: session, Priority: 3,
		Status: StatusDone, QueuedAt: 1, StartedAt: 2, FinishedAt: 3}
	if err := st.insert(j, 3); err != nil {
		t.Fatalf("insert %s: %v", jobID, err)
	}
	if err := st.recordTelemetry(jobID, tim); err != nil {
		t.Fatalf("recordTelemetry %s: %v", jobID, err)
	}
}

// TestResidencyCostEWMAFoldsOldestToNewest pins the EWMA feed itself. Three
// measured generations of one session, oldest first:
//
//	prompt 24000 @ 800 tps -> EWMA 800
//	prompt 25000 @ 1000    -> 0.3*1000 + 0.7*800  = 860
//	prompt 25500 @ 700     -> 0.3*700  + 0.7*860  = 812
//
// The resident size is the NEWEST prompt (25500) and the expected re-prefill
// is 25500/812*1000 = 31403.94 ms.
func TestResidencyCostEWMAFoldsOldestToNewest(t *testing.T) {
	t.Parallel()
	st := newTempStore(t, "rescost")
	seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(24000, 800))
	seedMeasuredGeneration(t, st, "gen-2", "ses-x", feedTim(25000, 1000))
	seedMeasuredGeneration(t, st, "gen-3", "ses-x", feedTim(25500, 700))

	got := st.residencyForEntry(feedCard)
	if !got.Known {
		t.Fatalf("residency cost unknown despite three measured generations: %+v", got)
	}
	if got.Session != "ses-x" {
		t.Fatalf("incumbent session = %q, want ses-x", got.Session)
	}
	if got.PromptTokens != 25500 {
		t.Fatalf("resident prompt tokens = %d, want 25500 (the newest measured size)", got.PromptTokens)
	}
	if math.Abs(got.PrefillTPSEWMA-812) > 1e-6 {
		t.Fatalf("prefill EWMA = %v, want 812 (0.3*700 + 0.7*(0.3*1000 + 0.7*800), oldest->newest)", got.PrefillTPSEWMA)
	}
	if math.Abs(got.CostMs-31403.94) > 0.05 {
		t.Fatalf("residency cost = %v ms, want 31403.94 (25500/812*1000)", got.CostMs)
	}
}

// TestResidencyCostSingleSampleAndFoldDirection pins the single-sample case
// (the first observation seeds the EWMA exactly) and the FOLD DIRECTION: rows
// (1000 then 2000) fold to 0.3*2000+0.7*1000 = 1300 while the reversed
// insertion (2000 then 1000) folds to 0.3*1000+0.7*2000 = 1700 — a reversed
// fold flips the pair and fails the pin.
func TestResidencyCostSingleSampleAndFoldDirection(t *testing.T) {
	t.Parallel()
	t.Run("single sample seeds the EWMA", func(t *testing.T) {
		t.Parallel()
		st := newTempStore(t, "rescost1")
		seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(25000, 925))
		got := st.residencyForEntry(feedCard)
		if !got.Known || got.PrefillTPSEWMA != 925 {
			t.Fatalf("single-sample residency = %+v, want EWMA 925 known", got)
		}
		if math.Abs(got.CostMs-27027.03) > 0.05 {
			t.Fatalf("single-sample cost = %v ms, want 27027.03 (25000/925*1000 — the measured 27s class)", got.CostMs)
		}
	})
	t.Run("fold direction 1000 then 2000 -> 1300", func(t *testing.T) {
		t.Parallel()
		st := newTempStore(t, "rescost2")
		seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(100, 1000))
		seedMeasuredGeneration(t, st, "gen-2", "ses-x", feedTim(100, 2000))
		rows, err := st.telemetryForSession("ses-x")
		if err != nil {
			t.Fatalf("telemetryForSession: %v", err)
		}
		got := sessionResidency(rows)
		if math.Abs(got.PrefillTPSEWMA-1300) > 1e-6 {
			t.Fatalf("EWMA(1000,2000) = %v, want 1300 (newest carries RateEWMAAlpha)", got.PrefillTPSEWMA)
		}
	})
	t.Run("fold direction 2000 then 1000 -> 1700", func(t *testing.T) {
		t.Parallel()
		st := newTempStore(t, "rescost3")
		seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(100, 2000))
		seedMeasuredGeneration(t, st, "gen-2", "ses-x", feedTim(100, 1000))
		rows, err := st.telemetryForSession("ses-x")
		if err != nil {
			t.Fatalf("telemetryForSession: %v", err)
		}
		got := sessionResidency(rows)
		if math.Abs(got.PrefillTPSEWMA-1700) > 1e-6 {
			t.Fatalf("EWMA(2000,1000) = %v, want 1700 (oldest->newest fold; a reversed fold would yield 1300)", got.PrefillTPSEWMA)
		}
	})
}

// TestResidencyCostUnknownNeverInvents pins the fail-open side (failures.md
// root 4: a default cost would silently invent displacement economics): every
// missing input reads UNKNOWN — never a zero, never a prior.
func TestResidencyCostUnknownNeverInvents(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		seed  func(t *testing.T, st *store)
		check func(t *testing.T, got ResidencyCost)
	}{
		{"no generations at all", func(t *testing.T, st *store) {}, nil},
		{"unreported prefill rate", func(t *testing.T, st *store) {
			seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(25000, 0))
		}, nil},
		{"unreported prompt size", func(t *testing.T, st *store) {
			seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(0, 925))
		}, nil},
		{"unknown record only", func(t *testing.T, st *store) {
			j := Job{JobID: "gen-1", Persona: "model-coding", SessionID: "ses-x", Priority: 3, Status: StatusDone}
			if err := st.insert(j, 3); err != nil {
				t.Fatalf("insert: %v", err)
			}
			if err := st.recordTelemetry("gen-1", nil); err != nil {
				t.Fatalf("recordTelemetry(nil): %v", err)
			}
		}, nil},
		{"incumbent job row pruned", func(t *testing.T, st *store) {
			seedMeasuredGeneration(t, st, "gen-1", "ses-x", feedTim(25000, 925))
			if _, err := st.db.Exec(`DELETE FROM jobs WHERE job_id=?`, "gen-1"); err != nil {
				t.Fatalf("prune job row: %v", err)
			}
		}, nil},
		{"session-less incumbent never joins", func(t *testing.T, st *store) {
			seedMeasuredGeneration(t, st, "gen-1", "", feedTim(25000, 925))
		}, nil},
		{"identified session, no measurements", func(t *testing.T, st *store) {
			// A card-tagged generation whose rate/size are UNREPORTED: the
			// identity chain resolves (entry -> newest row -> job -> ses-x)
			// but there is no measurement to fold. (A nil record carries no
			// card tag and cannot attribute residency to the entry at all —
			// that is the "no generations" case above.)
			j := Job{JobID: "gen-1", Persona: "model-coding", SessionID: "ses-x", Priority: 3, Status: StatusDone}
			if err := st.insert(j, 3); err != nil {
				t.Fatalf("insert: %v", err)
			}
			if err := st.recordTelemetry("gen-1", feedTim(0, 0)); err != nil {
				t.Fatalf("recordTelemetry(unreported): %v", err)
			}
		}, func(t *testing.T, got ResidencyCost) {
			if got.Session != "ses-x" {
				t.Fatalf("session = %q, want ses-x (identified, but unmeasured)", got.Session)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newTempStore(t, "resunknown")
			tc.seed(t, st)
			got := st.residencyForEntry(feedCard)
			if got.Known {
				t.Fatalf("residency cost claimed known on missing evidence: %+v", got)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}

// TestResidencyIncumbentIsNewestMeasuredGeneration pins the incumbent
// identity: the RESIDENCY is the session of the entry's newest recorded
// generation, and the cost is THAT session's EWMA — never a blend across
// sessions (ses-old's 30000 @ 600 = 50000 ms must not leak into ses-new's
// 400 @ 800 = 500 ms).
func TestResidencyIncumbentIsNewestMeasuredGeneration(t *testing.T) {
	t.Parallel()
	st := newTempStore(t, "resincumbent")
	seedMeasuredGeneration(t, st, "gen-old", "ses-old", feedTim(30000, 600))
	seedMeasuredGeneration(t, st, "gen-new", "ses-new", feedTim(400, 800))

	got := st.residencyForEntry(feedCard)
	if !got.Known {
		t.Fatalf("residency unknown: %+v", got)
	}
	if got.Session != "ses-new" {
		t.Fatalf("incumbent = %q, want ses-new (the entry's newest generation's session)", got.Session)
	}
	if got.PromptTokens != 400 {
		t.Fatalf("resident prompt = %d, want 400 (ses-new's size — no cross-session blend)", got.PromptTokens)
	}
	if math.Abs(got.CostMs-500) > 0.05 {
		t.Fatalf("residency cost = %v ms, want 500 (400/800*1000)", got.CostMs)
	}
}
