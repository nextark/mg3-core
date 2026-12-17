package queue

// INV-queue-16 internal: the estimator's window math and KV class inference
// (D20 §6 T3/T4/T6). Every expected number below is computed from the SPEC
// FORMULA by hand — the tests never re-derive expectations by calling the
// estimator under test (failures.md: tests that validate their own
// assumptions). Fakes supply only the read-only facts seams (arbiter
// remainders, live generation progress, continuation grace); all rates and
// costs come from real telemetry rows written through the single writer
// (CompleteResult).
//
// Coverage:
//   - T3 window math: a running job with known tps -> the card window is
//     generated_so_far/decode_tps + the reported cooloff remainder; the jobs
//     ranked ahead add est_duration + startup each (top-K); the claimable
//     remainder is included as reported.
//   - T4 KV classes: warm (grace fact + same model) / parked (cached_tokens>0
//     restore evidence, no eviction pressure, card still hosting) / cold cost
//     application (switch_ms + (prompt-cached)/prefill_tps exactly), default
//     cold, and the grace read as a FACT (zero grace does not infer warm).
//   - T6 horizon honesty: beyond top-K the latest bound is unknown, never a
//     point.
//   - rate EWMA, the max_tokens clamp, and the fail-open unknowns (no
//     history, no rates, unknown progress).

import (
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// testCard is the chain-entry id the fixture generations record as their
// telemetry card identity and the estimator joins on (RF4's join convention:
// the deployed `card-GPU-…` registry key — never the raw GPU UUID).
const testCard = "card-GPU-11111111-2222-3333-4444-555555555555"

// fakeFacts is the read-only facts seam (arbiter/execution/grace) with every
// report explicit. Nothing else is faked: rows and rates are real.
type fakeFacts struct {
	claim    map[string]ClaimableFacts
	progress map[string]ProgressFacts
	grace    GraceFacts
}

func (f fakeFacts) Claimable(entry string) ClaimableFacts {
	if c, ok := f.claim[entry]; ok {
		return c
	}
	return ClaimableFacts{}
}

func (f fakeFacts) Progress(jobID string) ProgressFacts { return f.progress[jobID] }

func (f fakeFacts) ContinuationGrace() GraceFacts { return f.grace }

// seedRecord writes one telemetry row through the single writer WITHOUT
// dispatching the job: a queued job completed without a start carries no
// duration, so a seed never pollutes the persona completion history.
func seedRecord(t *testing.T, q *Queue, tim *wire.Timings) {
	t.Helper()
	adm := q.Admit(AdmitInput{Subject: "service:seed", Persona: "model-coding", NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error != nil {
		t.Fatalf("admit seed: %v", adm.Error)
	}
	ev := wire.Result{JobID: adm.Job.JobID, Payload: json.RawMessage(`{"ok":true}`), Timings: tim}
	if _, err := q.CompleteResult(ev); err != nil {
		t.Fatalf("CompleteResult seed: %v", err)
	}
}

// seedCompletion runs a job to a real completion of dur seconds and records
// its telemetry row: it becomes one persona completion-history sample AND one
// rate/cost observation.
func seedCompletion(t *testing.T, q *Queue, clk *fakeClock, dur time.Duration, tim *wire.Timings) {
	t.Helper()
	adm := q.Admit(AdmitInput{Subject: "service:hist", Persona: "model-coding", NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error != nil {
		t.Fatalf("admit history sample: %v", adm.Error)
	}
	if _, out, err := q.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch history sample: out=%v err=%v", out, err)
	}
	clk.Advance(dur)
	ev := wire.Result{JobID: adm.Job.JobID, Payload: json.RawMessage(`{"ok":true}`), Timings: tim}
	if _, err := q.CompleteResult(ev); err != nil {
		t.Fatalf("CompleteResult history sample: %v", err)
	}
}

// costTimings is the observed cost row the T3/T4 arithmetic is pinned to:
// decode 40 t/s, model switch 2 s, uncached prefill (100-0)/50 = 2 s.
func costTimings(kv string, cached int64) *wire.Timings {
	return &wire.Timings{
		PromptTokens: 100, CachedTokens: cached, GeneratedTokens: 40,
		TTFTMs: 100, PrefillMs: 2000, DecodeMs: 1000,
		DecodeTPS: 40, PrefillTPS: 50, SwitchMs: 2000,
		KVClassAtStart: kv, Model: "model-coding", Card: testCard,
		StartedAt: 1730000000, FinishedAt: 1730000010,
	}
}

// TestEstimatorT3WindowMath is the T3 formula check. Setup: two real 10 s
// completions of persona model-coding (history [10, 10]; rate/cost observations
// decode 40 t/s, switch 2 s, prefill 2 s), one RUNNING job with 200 tokens
// generated so far, two P1 jobs ranked ahead of the P5 subject, and an
// arbiter seam reporting a 5 s cooloff remainder. Hand computation:
//
//	card_free   = 200/40 + 5                  = 10
//	startup(*)  = switch 2 + prefill 2        = 4   (cold: the seeded rows
//	                                                carry cached_tokens 0)
//	est(queued) = history [10, 10]            = 10
//	start(J)    = 10 + 4 + 2*(10 + 4)         = 42
func TestEstimatorT3WindowMath(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))

	// One running job (live progress 200 tokens) and three queued jobs: A1,
	// A2 ranked ahead of J at P1, J at P5.
	admR := q.Admit(AdmitInput{Subject: "service:running", Persona: "model-coding", Priority: ptrP(1), NativeSession: fixtureIdentity(q, "model-coding")})
	if admR.Error != nil {
		t.Fatalf("admit running: %v", admR.Error)
	}
	if _, out, err := q.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch running: out=%v err=%v", out, err)
	}
	admitQueued(t, q, "service:a1", "model-coding", 1)
	admitQueued(t, q, "service:a2", "model-coding", 1)
	j := admitQueued(t, q, "service:j", "model-coding", 5)

	facts := fakeFacts{
		claim:    map[string]ClaimableFacts{testCard: {CooloffRemainderSecs: 5, Known: true}},
		progress: map[string]ProgressFacts{admR.Job.JobID: {GeneratedTokens: 200, Known: true}},
	}
	est := NewEstimator(q, facts, DefaultEstimatorParams())

	// Card window: the running job's live duration + the reported cooloff.
	free := est.CardFreeWindow(testCard)
	if !free.LatestKnown || free.Earliest != 10 || free.Latest != 10 {
		t.Fatalf("card_free_window = %+v, want [10, 10] (200/40 + 5 cooloff)", free)
	}

	// Start window: claimable + J's startup + both ranked-ahead jobs' duration
	// and startup each.
	start, err := est.EffectiveStartWindow(j)
	if err != nil {
		t.Fatalf("EffectiveStartWindow: %v", err)
	}
	if !start.LatestKnown || start.Earliest != 42 || start.Latest != 42 {
		t.Fatalf("effective_start_window = %+v, want [42, 42] (10 + 4 + 2*(10+4))", start)
	}

	// NEG: the ranked-ahead jobs must both be counted — a window computed
	// without one of them is 28 (or 14) and must NOT be produced.
	if start.Earliest == 28 || start.Earliest == 14 {
		t.Fatalf("start window %v looks like only one ahead job was summed", start.Earliest)
	}
	// The ranked-ahead set is exactly {a1, a2}: a third ranked-ahead job
	// changes the sum, proving the top-K membership (not just the arithmetic).
	adm3 := q.Admit(AdmitInput{Subject: "service:a3", Persona: "model-coding", Priority: ptrP(1), NativeSession: fixtureIdentity(q, "model-coding")})
	if adm3.Error != nil {
		t.Fatalf("admit a3: %v", adm3.Error)
	}
	start3, err := est.EffectiveStartWindow(j)
	if err != nil {
		t.Fatalf("EffectiveStartWindow after a3: %v", err)
	}
	if start3.Earliest != 56 || !start3.LatestKnown {
		t.Fatalf("start window with 3 ahead = %+v, want [56, 56] (42 + 10 + 4)", start3)
	}
}

// TestEstimatorT4KVClassCostApplication is the T4 KV class matrix: each
// class's startup cost applied, the inference defaulting to cold, and the
// grace read as a fact. All classes are labeled inference.
func TestEstimatorT4KVClassCostApplication(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	j := Job{JobID: "waiting", Persona: "model-coding", Status: StatusQueued}

	// NEG/default: an empty telemetry store infers COLD (default cold).
	est := NewEstimator(q, fakeFacts{}, DefaultEstimatorParams())
	if class, source := est.inferKV(j, testCard); class != wire.KVClassCold || source != KVClassSourceInferred {
		t.Fatalf("empty store inferKV = (%q, %q), want (cold, inferred)", class, source)
	}

	// warm: an active continuation grace + the entry's last generation served
	// the same model. Startup cost 0-3 s.
	seedRecord(t, q, costTimings(wire.KVClassWarm, 5))
	estWarm := NewEstimator(q, fakeFacts{grace: GraceFacts{
		ToolFollowupExpected: true, GraceRemainingSecs: 2, Known: true}}, DefaultEstimatorParams())
	if class, _ := estWarm.inferKV(j, testCard); class != wire.KVClassWarm {
		t.Fatalf("grace active + same model inferKV = %q, want warm", class)
	}
	if w := estWarm.startup(j, testCard); w != KnownWindow(0, 3) {
		t.Fatalf("warm startup = %+v, want [0, 3] (D20 §3.5, pinned)", w)
	}

	// The grace is a FACT: an expired/zero grace infers nothing warm. The same
	// row (cached_tokens > 0, no pressure) is parked -> 1-5 s.
	estParked := NewEstimator(q, fakeFacts{grace: GraceFacts{
		ToolFollowupExpected: true, GraceRemainingSecs: 0, Known: true}}, DefaultEstimatorParams())
	if class, _ := estParked.inferKV(j, testCard); class != wire.KVClassParked {
		t.Fatalf("zero grace inferKV = %q, want parked (grace must be read as a fact)", class)
	}
	if w := estParked.startup(j, testCard); w != KnownWindow(1, 5) {
		t.Fatalf("parked startup = %+v, want [1, 5] (D20 §3.5, pinned)", w)
	}

	// Eviction pressure since the restore evidence: a NEWER cold start makes
	// the parked inference cold.
	seedRecord(t, q, costTimings(wire.KVClassCold, 0))
	if class, _ := estParked.inferKV(j, testCard); class != wire.KVClassCold {
		t.Fatalf("cold start after a cached restore inferKV = %q, want cold (eviction pressure)", class)
	}

	// cold cost application: switch_ms + (prompt - cached)/prefill_tps from
	// the observations. Fresh rows: the seeded ones carry cached_tokens 0, so
	// nothing reads parked. Hand computation: switch 2 s + (100-0)/50 = 2 s.
	clk2 := NewFakeClock(time.Unix(1_730_000_000, 0))
	q2 := newHarness(t, clk2)
	seedRecord(t, q2, costTimings(wire.KVClassCold, 0))
	estCold := NewEstimator(q2, fakeFacts{}, DefaultEstimatorParams())
	if class, _ := estCold.inferKV(j, testCard); class != wire.KVClassCold {
		t.Fatalf("cold rows inferKV = %q, want cold", class)
	}
	w := estCold.startup(j, testCard)
	if w != KnownWindow(4, 4) {
		t.Fatalf("cold startup = %+v, want [4, 4] = switch 2 + (100-0)/50", w)
	}

	// NEG: a cross-model job on an entry serving another model is cold even
	// with a cached restore on the card (the card is not hosting its model),
	// and its startup pays the unobserved-cost rule: the measured priors seed
	// the EARLIEST side only, the latest side stays unknown (no observation
	// bounds it).
	other := Job{JobID: "cross", Persona: "model-chat", Status: StatusQueued}
	estX := NewEstimator(q2, fakeFacts{}, DefaultEstimatorParams())
	if class, _ := estX.inferKV(other, testCard); class != wire.KVClassCold {
		t.Fatalf("cross-model inferKV = %q, want cold", class)
	}
	wx := estX.startup(other, testCard)
	if wx.LatestKnown {
		t.Fatalf("cross-model startup with no observations claimed a latest bound: %+v", wx)
	}
	// Earliest seeds the measured priors: 19 s load + 171000/1150 s re-prefill.
	if math.Abs(wx.Earliest-(19+171000.0/1150.0)) > 0.01 {
		t.Fatalf("cross-model startup earliest = %v, want the measured prior %v",
			wx.Earliest, 19+171000.0/1150.0)
	}
}

// TestEstimatorT6HorizonHonesty: beyond the top-K horizon the latest bound is
// UNKNOWN, never a point (T6), while the earliest bound keeps exactly the
// horizon's contribution. Within the horizon the window stays bounded.
func TestEstimatorT6HorizonHonesty(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))

	est := NewEstimator(q, fakeFacts{claim: map[string]ClaimableFacts{testCard: {Known: true}}},
		DefaultEstimatorParams())

	// Within horizon (2 ahead): bounded. Hand computation: 4 + 2*(10+4) = 32.
	admitQueued(t, q, "service:a1", "model-coding", 1)
	admitQueued(t, q, "service:a2", "model-coding", 1)
	j := admitQueued(t, q, "service:j", "model-coding", 5)
	start, err := est.EffectiveStartWindow(j)
	if err != nil {
		t.Fatalf("EffectiveStartWindow: %v", err)
	}
	if !start.LatestKnown || start.Earliest != 32 || start.Latest != 32 {
		t.Fatalf("start within horizon = %+v, want [32, 32]", start)
	}

	// Beyond horizon (4 eligible ranked ahead, K=3): the earliest bound keeps
	// the top-3 sum (4 + 3*(10+4) = 46) and the latest bound is UNKNOWN.
	admitQueued(t, q, "service:a3", "model-coding", 1)
	admitQueued(t, q, "service:a4", "model-coding", 1)
	start2, err := est.EffectiveStartWindow(j)
	if err != nil {
		t.Fatalf("EffectiveStartWindow beyond horizon: %v", err)
	}
	if start2.LatestKnown {
		t.Fatalf("start beyond the horizon claimed a latest bound: %+v (T6: never a point)", start2)
	}
	if start2.Earliest != 46 {
		t.Fatalf("start beyond horizon earliest = %v, want 46 (claimable + startup + top-3)", start2.Earliest)
	}
}

// TestEstimatorRateEWMAAndClamp: the rate estimate is the rolling EWMA of the
// group's reported decode rates (zeros skipped as unreported), and the queued
// duration window is the persona's completion-history window clamped to
// max_tokens / decode_tps.
func TestEstimatorRateEWMAAndClamp(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// Two observations: 20 t/s (older), then 60 t/s (newer).
	slow := costTimings(wire.KVClassCold, 0)
	slow.DecodeTPS = 20
	seedRecord(t, q, slow)
	fast := costTimings(wire.KVClassCold, 0)
	fast.DecodeTPS = 60
	seedRecord(t, q, fast)

	est := NewEstimator(q, fakeFacts{}, DefaultEstimatorParams())
	st := est.groupStat("model-coding", testCard)
	// Hand-computed from the DEFINED weighting (0.3*60 + 0.7*20 = 32), pinned
	// numerically so a silent change of RateEWMAAlpha cannot pass this test.
	if RateEWMAAlpha != 0.3 {
		t.Fatalf("RateEWMAAlpha = %v, want 0.3 (named, documented, tested)", RateEWMAAlpha)
	}
	wantEWMA := 32.0
	if math.Abs(st.decodeEWMA-wantEWMA) > 1e-9 {
		t.Fatalf("decode EWMA = %v, want %v (alpha=%v on the newest sample)", st.decodeEWMA, wantEWMA, RateEWMAAlpha)
	}
	// NEG: an unreported zero rate is never a sample — a group whose rows
	// report no rate reads unobserved, not zero.
	qZero := newHarness(t, clk)
	zero := costTimings(wire.KVClassCold, 0)
	zero.DecodeTPS = 0
	zero.SwitchMs = 0
	zero.PrefillTPS = 0
	seedRecord(t, qZero, zero)
	if st0 := NewEstimator(qZero, fakeFacts{}, DefaultEstimatorParams()).groupStat("model-coding", testCard); st0.rows != 0 || st0.decodeEWMA != 0 {
		t.Fatalf("unreported zeros became samples: %+v", st0)
	}

	// History clamp: durations 10 s and 1000 s at 40 t/s, cap 32768 tokens ->
	// window [10, min(1000, 819.2)] = [10, 819.2]. A fresh harness keeps the
	// rate EWMA exactly 40 so the expected clamp is hand-computable.
	clkC := NewFakeClock(time.Unix(1_730_000_000, 0))
	qClamp := newHarness(t, clkC)
	seedCompletion(t, qClamp, clkC, 10*time.Second, costTimings(wire.KVClassCold, 0))
	seedCompletion(t, qClamp, clkC, 1000*time.Second, costTimings(wire.KVClassCold, 0))
	estC := NewEstimator(qClamp, fakeFacts{}, DefaultEstimatorParams())
	w := estC.personaDuration(Job{Persona: "model-coding"}, testCard)
	clamp := 819.2 // 32768 max_tokens / 40 tps, pinned numerically
	if DefaultMaxOutputTokens != 32768 {
		t.Fatalf("DefaultMaxOutputTokens = %d, want 32768 (named, documented, tested)", DefaultMaxOutputTokens)
	}
	if w.Earliest != 10 || !w.LatestKnown || math.Abs(w.Latest-clamp) > 0.01 {
		t.Fatalf("persona duration = %+v, want [10, %v] (history clamped to max_tokens/tps)", w, clamp)
	}

	// NEG: a persona with no completion history and a running job with no
	// progress report reads UNKNOWN — never a guessed average.
	empty := estC.personaDuration(Job{Persona: "model-chat"}, testCard)
	if empty.LatestKnown || empty.Earliest != 0 {
		t.Fatalf("no-history duration = %+v, want unknown", empty)
	}
}

// TestEstimatorFailOpenUnknowns: every missing basis widens or reports
// unknown. The fail-open direction is asserted on each seam: unknown arbiter
// remainders, unknown live progress, and an unjoined card identity (a
// mismatched opaque identity never joins — compared, never interpreted).
func TestEstimatorFailOpenUnknowns(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))

	admR := q.Admit(AdmitInput{Subject: "service:running", Persona: "model-coding", Priority: ptrP(1), NativeSession: fixtureIdentity(q, "model-coding")})
	if admR.Error != nil {
		t.Fatalf("admit running: %v", admR.Error)
	}
	if _, out, err := q.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch running: out=%v err=%v", out, err)
	}

	// Nil facts (production default): unreported arbiter remainders leave the
	// latest bound unknown. The running job has no progress report, so its
	// duration widens to the persona's completion history (the seeded 10 s
	// sample) — fail open, never a fabricated zero.
	est := NewEstimator(q, nil, DefaultEstimatorParams())
	free := est.CardFreeWindow(testCard)
	if free.LatestKnown {
		t.Fatalf("card window with unreported arbiter remainders claimed a bound: %+v", free)
	}
	if free.Earliest != 10 {
		t.Fatalf("card window earliest = %v, want 10 (the history fallback window)", free.Earliest)
	}

	// A mismatched card identity joins nothing: no observations, unknown.
	if w := est.CardFreeWindow("card-NOT-RECORDED"); w.LatestKnown || w.Earliest != 0 {
		t.Fatalf("unjoined card window = %+v, want unknown", w)
	}

	// With progress reported but NO rate observations anywhere, the earliest
	// side gets the measured-rate range (fastest measured rate) and the
	// latest side stays unknown (an unobserved rate bounds nothing).
	clkP := NewFakeClock(time.Unix(1_730_000_000, 0))
	qP := newHarness(t, clkP)
	admP := qP.Admit(AdmitInput{Subject: "service:running2", Persona: "model-coding", Priority: ptrP(1), NativeSession: fixtureIdentity(qP, "model-coding")})
	if admP.Error != nil {
		t.Fatalf("admit running2: %v", admP.Error)
	}
	if _, out, err := qP.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch running2: out=%v err=%v", out, err)
	}
	estP := NewEstimator(qP, fakeFacts{
		progress: map[string]ProgressFacts{admP.Job.JobID: {GeneratedTokens: 122, Known: true}},
		claim:    map[string]ClaimableFacts{testCard: {Known: true}},
	}, DefaultEstimatorParams())
	freeP := estP.CardFreeWindow(testCard)
	if freeP.LatestKnown {
		t.Fatalf("unobserved rate claimed a latest bound: %+v", freeP)
	}
	if math.Abs(freeP.Earliest-122.0/DecodeTPSMeasuredMax) > 1e-9 {
		t.Fatalf("unobserved-rate earliest = %v, want %v (fastest measured rate)",
			freeP.Earliest, 122.0/DecodeTPSMeasuredMax)
	}
}

// TestEstimatorAdvisoryOnlyPolicyHints: the named read-only accessors expose
// the windows and the labeled inference to the policy owners (INV-queue-14
// hold visibility, INV-execution-12 idle-return) without wiring any decision.
func TestEstimatorAdvisoryOnlyPolicyHints(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	seedRecord(t, q, costTimings(wire.KVClassWarm, 5))

	j := admitQueued(t, q, "service:j", "model-coding", 3)
	est := NewEstimator(q, fakeFacts{grace: GraceFacts{
		ToolFollowupExpected: true, GraceRemainingSecs: 2, Known: true},
		claim: map[string]ClaimableFacts{testCard: {Known: true}}}, DefaultEstimatorParams())

	hint, err := est.PolicyHints(j)
	if err != nil {
		t.Fatalf("PolicyHints: %v", err)
	}
	if len(hint.Entries) != 1 || hint.Entries[0].Entry != testCard {
		t.Fatalf("hint entries = %+v, want the one declared chain entry", hint.Entries)
	}
	if hint.KVClassSource != KVClassSourceInferred || hint.KVClass != wire.KVClassWarm {
		t.Fatalf("hint class = (%q, %q), want (warm, inferred)", hint.KVClass, hint.KVClassSource)
	}
	// The display projection carries the same honest label.
	wins := est.QueueWindows()
	if len(wins.Jobs) != 1 || wins.Jobs[0].KVClassSource != KVClassSourceInferred {
		t.Fatalf("QueueWindows jobs = %+v, want one job labeled inferred", wins.Jobs)
	}
	if len(wins.Cards) != 1 || wins.Cards[0].Entry != testCard {
		t.Fatalf("QueueWindows cards = %+v, want the one chain entry", wins.Cards)
	}
}

// ptrP pins a declared priority for the internal tests.
func ptrP(p int) *int { return &p }

// One estimator reads each store fact ONCE however many (job, entry) windows
// it renders: the rank projection once, each card's telemetry once, each
// (model, card) group once. Before this pin (2026-11-02) an overview of 48
// queued jobs re-read the rank and the telemetry per job per entry — the
// control plane's 1.4-core burn.
func TestEstimatorReadsEachStoreFactOncePerView(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))
	for i := 0; i < 12; i++ {
		if adm := q.Admit(AdmitInput{Subject: "service:many", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")}); adm.Error != nil {
			t.Fatalf("admit %d: %v", i, adm.Error)
		}
	}
	est := NewEstimator(q, nil, DefaultEstimatorParams())
	wins := est.QueueWindows()
	if len(wins.Jobs) != 12 {
		t.Fatalf("windows for %d jobs, want 12", len(wins.Jobs))
	}
	// rank once + telemetry per distinct card + one (model, card) group per
	// distinct pair: far below one read per job, never proportional to jobs.
	if est.storeReads > 1+2*len(wins.Cards)+2 {
		t.Fatalf("estimator made %d store reads for 12 jobs over %d cards; a view reads each fact once", est.storeReads, len(wins.Cards))
	}
}

// churnFacts reports every card claimable-unknown and moves the store revision
// on each read, as a busy queue's concurrent writes do mid-view.
type churnFacts struct {
	fakeFacts
	q     *Queue
	reads map[string]int
}

func (f *churnFacts) Claimable(entry string) ClaimableFacts {
	f.reads[entry]++
	f.q.store.rowsRev.Add(1)
	return f.fakeFacts.Claimable(entry)
}

// Progress is asked per job: the job rows move between reads, as live.
func (f *churnFacts) Progress(jobID string) ProgressFacts {
	f.q.store.rowsRev.Add(1)
	return f.fakeFacts.Progress(jobID)
}

// One view reads each card's arbiter claimable facts once even while the queue
// store churns: each read takes the arbiter's lock (2026-11-25: per-row
// re-reads under a churning store queued ~270 overviews on it and starved
// every grant).
func TestEstimatorReadsClaimableOncePerEntryWhileTheStoreChurns(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	for i := 0; i < 12; i++ {
		if adm := q.Admit(AdmitInput{Subject: "service:many", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")}); adm.Error != nil {
			t.Fatalf("admit %d: %v", i, adm.Error)
		}
	}
	facts := &churnFacts{q: q, reads: map[string]int{}}
	q.clock = &tickingClock{now: clk.Now()} // every read of the clock is a new second, as on a slow live view
	est := NewEstimator(q, facts, DefaultEstimatorParams())
	wins := est.QueueWindows()
	if est.storeReads > 1+2*len(wins.Cards)+2 {
		t.Fatalf("estimator made %d store reads for 12 jobs over %d cards while the store churned; a view is one snapshot", est.storeReads, len(wins.Cards))
	}
	if len(wins.Jobs) != 12 {
		t.Fatalf("windows for %d jobs, want 12", len(wins.Jobs))
	}
	for entry, n := range facts.reads {
		if n != 1 {
			t.Fatalf("entry %s claimable read %d times in one view, want 1", entry, n)
		}
	}
	if len(facts.reads) == 0 {
		t.Fatal("the view read no claimable facts; the test proves nothing")
	}
}

// tickingClock moves one second forward on every read.
type tickingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *tickingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(time.Second)
	return c.now
}

func (c *tickingClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// countingFacts counts the per-job progress reads (each is a store read in
// production: displayFacts.Progress).
type countingFacts struct {
	fakeFacts
	progress map[string]int
}

func (f *countingFacts) Progress(jobID string) ProgressFacts {
	f.progress[jobID]++
	return f.fakeFacts.Progress(jobID)
}

// One overview asks each running job's progress once, however many queued
// jobs and entries it windows (mg3-8e's measure, 2026-11-25: 412 progress
// reads, each two SQLite queries, per overview of ~120 rows with 2 running).
// TestOneViewReadsRankAndRowsOncePerOverviewRequest (the savings review
// A2): one overview request's estimator view reads the dispatch order (the
// rank) once and the store's rows once. The overview's own facts — the
// queued count, the longest-running row, the observed average — come from
// that same snapshot (QueueWindows now carries them), so the request never
// re-runs the rank or re-reads the rows for them (before A2 the handler
// ranked the queue twice and read the rows a third time for the average).
func TestOneViewReadsRankAndRowsOncePerOverviewRequest(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	// Two real 10 s completions: the observed average is a known fact (10 s),
	// so the overview's average field has a value the pin can assert.
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))
	seedCompletion(t, q, clk, 10*time.Second, costTimings(wire.KVClassCold, 0))
	admR := q.Admit(AdmitInput{Subject: "service:running", Persona: "model-coding", Priority: ptrP(1), NativeSession: fixtureIdentity(q, "model-coding")})
	if admR.Error != nil {
		t.Fatalf("admit running: %v", admR.Error)
	}
	if _, out, err := q.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch running: out=%v err=%v", out, err)
	}
	queued := admitQueued(t, q, "service:queued", "model-coding", 3)

	est := NewEstimator(q, fakeFacts{}, DefaultEstimatorParams())
	wins := est.QueueWindows()

	if est.rankCalls != 1 {
		t.Fatalf("the overview view re-ran the dispatch order %d times, want 1", est.rankCalls)
	}
	if est.rowsReads != 1 {
		t.Fatalf("the overview view read the store's rows %d times, want 1", est.rowsReads)
	}
	// The overview's own facts are carried by the same snapshot:
	// queued + prepared count, the longest-running row, the observed average.
	if wins.QueuedCount != 1 {
		t.Errorf("QueuedCount = %d, want 1 (the queued row; the running row does not count)", wins.QueuedCount)
	}
	if wins.RunningJobID != admR.Job.JobID || wins.RunningPriority != 1 {
		t.Errorf("running row = %q prio %d, want %q prio 1", wins.RunningJobID, wins.RunningPriority, admR.Job.JobID)
	}
	if !wins.AvgJobSecsKnown || wins.AvgJobSecs != 10 {
		t.Errorf("observed average = %d known=%v, want 10 s known (the two 10 s completions)", wins.AvgJobSecs, wins.AvgJobSecsKnown)
	}
	if len(wins.Jobs) != 1 || wins.Jobs[0].JobID != queued {
		t.Fatalf("windows = %+v, want the one queued job %q", wins.Jobs, queued)
	}
}

// TestOverviewViewAnUnreadableStoreIsUnreadable (A2's keep): an unreadable
// store stays an error through the view — the overview renders its 503,
// never an empty queue. The verdict holds for the view's memo: a second
// call in the same (revision, second) reads the same error, not a retry.
func TestOverviewViewAnUnreadableStoreIsUnreadable(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	_ = q.store.db.Close()

	est := NewEstimator(q, fakeFacts{}, DefaultEstimatorParams())
	wins := est.QueueWindows()
	if !wins.RowsUnreadable {
		t.Fatal("an unreadable store rendered as an empty overview, want the named error (503)")
	}
	if len(wins.Jobs) != 0 || len(wins.Cards) != 0 || wins.QueuedCount != 0 || wins.AvgJobSecsKnown {
		t.Fatalf("the unreadable view carries data %+v, want none (the error, not a claim)", wins)
	}
	if est.rowsReads != 1 {
		t.Fatalf("the unreadable verdict cost %d rows reads, want 1 (remembered, never retried in the view)", est.rowsReads)
	}
}

func TestOneViewReadsEachRunningJobsProgressOnce(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	if adm := q.Admit(AdmitInput{Subject: "service:run", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")}); adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	if _, out, err := q.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch = %v, %v", out, err)
	}
	for i := 0; i < 12; i++ {
		if adm := q.Admit(AdmitInput{Subject: "service:many", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")}); adm.Error != nil {
			t.Fatalf("admit %d: %v", i, adm.Error)
		}
	}
	facts := &countingFacts{progress: map[string]int{}}
	wins := NewEstimator(q, facts, DefaultEstimatorParams()).QueueWindows()
	if len(wins.Jobs) != 12 {
		t.Fatalf("windows for %d jobs, want 12", len(wins.Jobs))
	}
	if len(facts.progress) == 0 {
		t.Fatal("no running job's progress was read: the test proves nothing")
	}
	for job, n := range facts.progress {
		if n != 1 {
			t.Fatalf("progress of running job %s read %d times in one view, want 1", job, n)
		}
	}
}
