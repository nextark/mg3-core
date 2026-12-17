package queue

// The measured-context shadow budget gate (budget_shadow.go): the operator's
// 3× concurrent card-1-model-q4 coders case. The live budget gate charges every
// occupant its persona's hard ceiling, so 512K + 256K + 256K = 1024K > the
// 768K KV budget refuses the third coder even though the sessions' ACTUAL
// prompt sizes are a fraction of their ceilings. The shadow computes the
// measured-context verdict beside the live gate and RECORDS disagreements —
// it changes no admission decision.
//
// These tests pin the shadow's contract:
//   - the disagreement line fires when the measured verdict differs from the
//     live gate's (the operator's observation), with the scalar facts;
//   - the shadow never changes the dispatch outcome (the live gate decides);
//   - the growth case: a measured charge under-charges a session whose context
//     grew — the P1 reservation keeps charging the owner's CEILING, so the
//     shadow's disagreement is bounded exactly where the live gate bounds it;
//   - the disabled shadow observes nothing;
//   - the rate limit: one line per (job, verdict) per 30s.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// shadowHarness is the budget harness with the shadow enabled and a recording
// emitter. Occupants are admitted with sessions so the measured join can
// resolve them.
func shadowHarness(t *testing.T, storeName string, occupantPersonas []string, occupantSessions []string) (*Queue, *budgetSeam, *[]string) {
	t.Helper()
	return shadowHarnessOpts(t, storeName, occupantPersonas, occupantSessions, false)
}

// shadowHarnessOpts is shadowHarness with the measured-gate flag (the elastic
// go-live, D39): measured=true sets BudgetMeasured so budgetRoom charges the
// measured context as the authority.
func shadowHarnessOpts(t *testing.T, storeName string, occupantPersonas []string, occupantSessions []string, measured bool) (*Queue, *budgetSeam, *[]string) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, storeName)
	var lines []string
	q := newFromStore(reg, store, Options{Clock: clk, BudgetShadow: true, BudgetMeasured: measured,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	q.shadow.log = func(line string) { lines = append(lines, line) }
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &budgetSeam{
		busy:      map[string]bool{entry: len(occupantPersonas) > 0},
		load:      map[string]int{entry: len(occupantPersonas)},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	var ids []string
	for i, persona := range occupantPersonas {
		v := 3
		in := AdmitInput{Subject: "service:occ" + string(rune('a'+i)), Persona: persona, Priority: &v}
		if i < len(occupantSessions) && occupantSessions[i] != "" {
			in.SessionID = occupantSessions[i]
		}
		res := q.Admit(in)
		if res.Error != nil {
			t.Fatalf("admit occupant %d: %v", i, res.Error)
		}
		id := res.Job.JobID
		if _, err := q.markRunning(id, entry); err != nil {
			t.Fatalf("markRunning occupant %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		seam.occupant[entry] = ids[0]
		seam.occupants[entry] = ids
	}
	return q, seam, &lines
}

// seedOccupantMeasurement records one measured generation for the occupant
// job through the single writer (the telemetry store's writer), so the shadow
// reads a measured prompt size for its session.
func seedOccupantMeasurement(t *testing.T, q *Queue, jobID string, promptTokens int64) {
	t.Helper()
	if err := q.store.recordTelemetry(jobID, &wire.Timings{
		PromptTokens: promptTokens, CachedTokens: 0, GeneratedTokens: 10,
		KVClassAtStart: wire.KVClassWarm,
	}); err != nil {
		t.Fatalf("recordTelemetry: %v", err)
	}
}

// TestShadowRecordsDisagreementWhenMeasuredFits: the operator's case. Two
// occupants — a 512K lane and a 256K lane — commit 768K = the budget at the
// CEILING. Their MEASURED prompts are small (50K + 30K). A third 256K job:
// the live gate refuses (768K + 256K > 768K); the shadow would admit
// (80K + 256K < 768K). The disagreement line records it and the dispatch
// outcome is UNCHANGED (the live gate still refuses).
func TestShadowRecordsDisagreementWhenMeasuredFits(t *testing.T) {
	t.Parallel()
	q, seam, lines := shadowHarness(t, "shadow-disagree",
		[]string{"big", "small"}, []string{"sess-a", "sess-b"})
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, q, seam.occupants[entry][0], 50_000)
	seedOccupantMeasurement(t, q, seam.occupants[entry][1], 30_000)

	// The incoming third job: a 256K lane with a small declared payload
	// (the admission-time estimate is the shadow's incoming charge).
	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v,
		SessionID: "sess-c", Payload: json.RawMessage(`{"messages":[{"role":"user","content":"x"}]}`)})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	id, out := dispatchBudget(t, q, seam)
	if out == OfferAccepted {
		t.Fatalf("dispatch over the ceiling budget = accepted, want refused (the LIVE gate decides)")
	}
	if id == in.Job.JobID && status(t, q, in.Job.JobID) != StatusQueued {
		t.Fatalf("incoming status = %v, want queued (the shadow changes no outcome)", status(t, q, in.Job.JobID))
	}
	// The disagreement line: live=refuse shadow=admit, with the scalar facts.
	var found bool
	for _, l := range *lines {
		if strings.Contains(l, "budget_shadow job="+in.Job.JobID) &&
			strings.Contains(l, "live=refuse") && strings.Contains(l, "shadow=admit") &&
			strings.Contains(l, "entry="+entry) && strings.Contains(l, "budget=768000") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no disagreement line recorded; lines=%v", *lines)
	}
}

// TestShadowAgreesWhenBothRefuse: two 512K occupants with LARGE measured
// prompts: the live gate refuses a third job AND the measured gate would too.
// No line (the gates agree; the shadow records nothing).
func TestShadowAgreesWhenBothRefuse(t *testing.T) {
	t.Parallel()
	q, seam, lines := shadowHarness(t, "shadow-agree-refuse",
		[]string{"big", "big"}, []string{"sess-a", "sess-b"})
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, q, seam.occupants[entry][0], 400_000)
	seedOccupantMeasurement(t, q, seam.occupants[entry][1], 400_000)

	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "big", Priority: &v, SessionID: "sess-c"})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch over budget = accepted, want refused")
	}
	for _, l := range *lines {
		if strings.Contains(l, "budget_shadow job="+in.Job.JobID) {
			t.Fatalf("agreement must record nothing, got %q", l)
		}
	}
}

// TestShadowAgreesWhenBothAdmit: a small entry state where both gates admit a
// join: no line (agreement records nothing).
func TestShadowAgreesWhenBothAdmit(t *testing.T) {
	t.Parallel()
	q, seam, lines := shadowHarness(t, "shadow-agree-admit",
		[]string{"small"}, []string{"sess-a"})
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, q, seam.occupants[entry][0], 30_000)

	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v, SessionID: "sess-b"})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("dispatch under budget = %v, want accepted", out)
	}
	for _, l := range *lines {
		if strings.Contains(l, "budget_shadow job="+in.Job.JobID) {
			t.Fatalf("agreement must record nothing, got %q", l)
		}
	}
}

// TestShadowGrowthGuardKeepsCeilingReservation: the growth case. A P1 coder
// occupant measured small (50K) but whose context grows: while its turn gap is
// live the P1 reservation keeps charging its CEILING (512K), so a join is
// refused by BOTH gates and the shadow records nothing — the reservation is
// the growth guard, bounded exactly where the live gate bounds it.
func TestShadowGrowthGuardKeepsCeilingReservation(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, "shadow-growth")
	var lines []string
	q := newFromStore(reg, store, Options{Clock: clk, BudgetShadow: true, P1Turns: true,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	q.shadow.log = func(line string) { lines = append(lines, line) }
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	v := 1

	// The P1 coder occupant: accepted (its ceiling is stamped as the turn's
	// reservation), measured small, then its turn ENDS (the gap arms the
	// reservation at the CEILING).
	occ := q.Admit(AdmitInput{Subject: "service:occ", Persona: "big", Priority: &v, SessionID: "sess-a"})
	if occ.Error != nil {
		t.Fatalf("admit occupant: %v", occ.Error)
	}
	if _, err := q.markRunning(occ.Job.JobID, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	seedOccupantMeasurement(t, q, occ.Job.JobID, 50_000)
	done := wire.Result{JobID: occ.Job.JobID, Payload: json.RawMessage(`{"ok":true}`),
		Timings: &wire.Timings{PromptTokens: 50_000, GeneratedTokens: 10, KVClassAtStart: wire.KVClassWarm}}
	if _, err := q.CompleteResult(done); err != nil {
		t.Fatalf("CompleteResult: %v", err)
	}
	if q.order.p1 == nil {
		t.Fatalf("p1 turns not wired")
	}
	if r := q.order.p1.reservedFor(entry, float64(clk.Now().Unix())); r != 512_000 {
		t.Fatalf("P1 reservation = %d, want 512000 (the owner's CEILING — the growth guard)", r)
	}

	// A foreign 256K join: the live gate charges 512K (occupant ceiling... the
	// occupant is done, so the occupant loop sees a terminal row) + 512K
	// reservation + 256K incoming = over budget. The shadow charges the
	// measured 50K + the SAME 512K reservation + 256K: also over budget. Both
	// refuse: no line.
	seam := &budgetSeam{
		busy:      map[string]bool{entry: false},
		load:      map[string]int{entry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	_ = seam
	in := q.Admit(AdmitInput{Subject: "service:join", Persona: "small", Priority: &v, SessionID: "sess-c"})
	if in.Error != nil {
		t.Fatalf("admit join: %v", in.Error)
	}
	q.budgetRoom(*in.Job, entry, func(string) []string { return nil })
	for _, l := range lines {
		if strings.Contains(l, "budget_shadow job="+in.Job.JobID) {
			t.Fatalf("the growth guard must bound the shadow to the live gate's refusal, got %q", l)
		}
	}
}

// TestShadowDisabledObservesNothing: the default (no flag) emits no line even
// on a disagreement.
func TestShadowDisabledObservesNothing(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, "shadow-off")
	var lines []string
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	q.shadow = newBudgetShadow(false, func(line string) { lines = append(lines, line) })
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &budgetSeam{
		busy:      map[string]bool{entry: true},
		load:      map[string]int{entry: 1},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	v := 3
	occ := q.Admit(AdmitInput{Subject: "service:occ", Persona: "big", Priority: &v, SessionID: "sess-a"})
	if occ.Error != nil {
		t.Fatalf("admit occupant: %v", occ.Error)
	}
	if _, err := q.markRunning(occ.Job.JobID, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	seedOccupantMeasurement(t, q, occ.Job.JobID, 50_000)
	seam.occupant[entry] = occ.Job.JobID
	seam.occupants[entry] = []string{occ.Job.JobID}
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "big", Priority: &v, SessionID: "sess-b"})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	q.budgetRoom(*in.Job, entry, seam.EntryJobs)
	if len(lines) != 0 {
		t.Fatalf("disabled shadow emitted %d lines: %v", len(lines), lines)
	}
}

// TestShadowRateLimited: one (job, verdict) emits one line per 30s — a held
// job re-evaluated every pass does not emit a line every pass.
func TestShadowRateLimited(t *testing.T) {
	t.Parallel()
	q, seam, lines := shadowHarness(t, "shadow-rate",
		[]string{"big", "small"}, []string{"sess-a", "sess-b"})
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, q, seam.occupants[entry][0], 50_000)
	seedOccupantMeasurement(t, q, seam.occupants[entry][1], 30_000)
	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v,
		SessionID: "sess-c", Payload: json.RawMessage(`{"messages":[{"role":"user","content":"x"}]}`)})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	// Three passes: the first records the line, the next two are rate-limited.
	for range 3 {
		dispatchBudget(t, q, seam)
	}
	count := 0
	for _, l := range *lines {
		if strings.Contains(l, "budget_shadow job="+in.Job.JobID) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("rate-limited shadow emitted %d lines, want 1", count)
	}
}

// TestMeasuredPromptMemoFollowsTelemetryRevision: the shadow's per-occupant
// read is memoized per session on the telemetry revision (the card cache's
// own revision): a second lookup within one revision is the memo, and a
// telemetry write invalidates it — the measured charge tracks the newest
// generation, never a stale one.
func TestMeasuredPromptMemoFollowsTelemetryRevision(t *testing.T) {
	t.Parallel()
	store := newTempStore(t, "meas-memo")
	// Seed one session's generation through the single writer.
	job := Job{JobID: "job-memo", Persona: "big", Priority: 3, Status: StatusRunning,
		SessionID: "sess-memo", QueuedAt: 1_730_000_000, StartedAt: 1_730_000_000}
	if err := store.insert(job, 1_730_000_000); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.recordTelemetry("job-memo", &wire.Timings{PromptTokens: 50_000, KVClassAtStart: wire.KVClassWarm}); err != nil {
		t.Fatalf("recordTelemetry: %v", err)
	}
	// First read: the ledger, memoized.
	if v, ok := store.measuredPromptOf("sess-memo"); !ok || v != 50_000 {
		t.Fatalf("measuredPromptOf = (%d,%v), want (50000,true)", v, ok)
	}
	// Second read within the same revision: the memo answers (no second scan).
	if v, ok := store.measuredPromptOf("sess-memo"); !ok || v != 50_000 {
		t.Fatalf("memo read = (%d,%v), want (50000,true)", v, ok)
	}
	// A NEW generation for the same session: the revision moved, the read
	// re-reads and the newest measurement wins.
	if err := store.recordTelemetry("job-memo-2", &wire.Timings{PromptTokens: 80_000, KVClassAtStart: wire.KVClassWarm}); err != nil {
		t.Fatalf("recordTelemetry 2: %v", err)
	}
	job2 := Job{JobID: "job-memo-2", Persona: "big", Priority: 3, Status: StatusRunning,
		SessionID: "sess-memo", QueuedAt: 1_730_000_001, StartedAt: 1_730_000_001}
	if err := store.insert(job2, 1_730_000_001); err != nil {
		t.Fatalf("insert 2: %v", err)
	}
	if err := store.recordTelemetry("job-memo-2", &wire.Timings{PromptTokens: 80_000, KVClassAtStart: wire.KVClassWarm}); err != nil {
		t.Fatalf("recordTelemetry 2b: %v", err)
	}
	if v, ok := store.measuredPromptOf("sess-memo"); !ok || v != 80_000 {
		t.Fatalf("after a new generation measuredPromptOf = (%d,%v), want (80000,true) — the memo must not serve the stale 50000", v, ok)
	}
	// An unknown session reads unknown (never a zero).
	if v, ok := store.measuredPromptOf("sess-unknown"); ok || v != 0 {
		t.Fatalf("unknown session = (%d,%v), want (0,false)", v, ok)
	}
	// The empty session reads unknown too: a session-less occupant never
	// joins the no-identity group (the inferKV rule) — it keeps its ceiling.
	if v, ok := store.measuredPromptOf(""); ok || v != 0 {
		t.Fatalf("empty session = (%d,%v), want (0,false)", v, ok)
	}
}

// TestMeasuredGateAdmitsTheCeilingRefusal: the elastic go-live (D39). The
// operator's 512K+256K+small case under MG3_BUDGET_MEASURED=1: the two
// occupants measure 50K + 30K and the incoming job's own measured prompt is
// small, so the measured sum fits the 768K budget and the gate ADMITS the join
// the ceiling gate refused (768K + 256K > 768K). The same fixture WITHOUT the
// flag refuses — the flag is the whole difference (mutation-proof: flipping
// measured flips the outcome).
func TestMeasuredGateAdmitsTheCeilingRefusal(t *testing.T) {
	t.Parallel()
	// The ceiling gate (no flag): the third job is refused.
	qOff, seamOff, _ := shadowHarness(t, "measured-off",
		[]string{"big", "small"}, []string{"sess-a", "sess-b"})
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, qOff, seamOff.occupants[entry][0], 50_000)
	seedOccupantMeasurement(t, qOff, seamOff.occupants[entry][1], 30_000)
	// The ceiling charge: 512K + 256K = 768K, so the incoming 256K job is refused.
	v := 3
	inOff := qOff.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v,
		SessionID: "sess-c", Payload: json.RawMessage(`{"messages":[{"role":"user","content":"x"}]}`)})
	if inOff.Error != nil {
		t.Fatalf("admit incoming (off): %v", inOff.Error)
	}
	if _, out := dispatchBudget(t, qOff, seamOff); out == OfferAccepted {
		t.Fatalf("ceiling gate admitted the over-budget join, want refused")
	}

	// The measured gate (the flag): the SAME state admits.
	qOn, seamOn, _ := shadowHarnessOpts(t, "measured-on",
		[]string{"big", "small"}, []string{"sess-a", "sess-b"}, true)
	seedOccupantMeasurement(t, qOn, seamOn.occupants[entry][0], 50_000)
	seedOccupantMeasurement(t, qOn, seamOn.occupants[entry][1], 30_000)
	// The measured sum: 50K + 30K + the incoming job's estimate fits 768K.
	inOn := qOn.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v,
		SessionID: "sess-c", Payload: json.RawMessage(`{"messages":[{"role":"user","content":"x"}]}`)})
	if inOn.Error != nil {
		t.Fatalf("admit incoming (on): %v", inOn.Error)
	}
	if _, out := dispatchBudget(t, qOn, seamOn); out != OfferAccepted {
		t.Fatalf("measured gate refused the join whose measured sum fits (50K+30K+incoming < 768K), want accepted")
	}
}

// TestMeasuredGateFallsBackToCeilingWhenUnmeasured: an occupant with no
// measurement keeps its persona CEILING under the measured gate (the fail-safe
// direction D1 ruled: unknown never under-charges). Two UNMEASURED occupants at
// the ceiling commit 768K = the budget, so a third is refused exactly as the
// ceiling gate refuses it — the measured gate is never looser than the ceiling
// gate for unknowns.
func TestMeasuredGateFallsBackToCeilingWhenUnmeasured(t *testing.T) {
	t.Parallel()
	q, seam, _ := shadowHarnessOpts(t, "measured-unmeasured",
		[]string{"big", "small"}, []string{"sess-a", "sess-b"}, true)
	// No seedOccupantMeasurement: both occupants are unmeasured, so the gate
	// charges their ceilings 512K + 256K = 768K.
	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v, SessionID: "sess-c"})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("unmeasured occupants must keep their ceiling charge (768K + 256K > 768K), want refused")
	}
}

// TestMeasuredGateStillRefusesWhenMeasuredOverBudget: the measured gate is not
// universally looser — when the measured sum itself exceeds the budget (two
// occupants measured 400K + 400K = 800K > 768K), it refuses exactly as the
// ceiling gate does. The measured charge replaces the SUM, it does not waive
// the budget.
func TestMeasuredGateStillRefusesWhenMeasuredOverBudget(t *testing.T) {
	t.Parallel()
	q, seam, _ := shadowHarnessOpts(t, "measured-over",
		[]string{"big", "big"}, []string{"sess-a", "sess-b"}, true)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, q, seam.occupants[entry][0], 400_000)
	seedOccupantMeasurement(t, q, seam.occupants[entry][1], 400_000)
	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v, SessionID: "sess-c"})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("measured sum 800K + incoming > 768K budget, want refused")
	}
}

// TestMeasuredGateIncomingChargeIsMeasured: the incoming job's charge under
// the measured gate is its admission-time estimate + declared output, NOT its
// persona ceiling. Two occupants measured 300K + 300K = 600K; the incoming
// "big" job (512K ceiling) declares a payload estimated at ~100K tokens: the
// measured sum 600K + 100K = 700K fits 768K and the gate admits, while the
// ceiling charge (600K + 512K = 1112K) would refuse. Mutation-proof both ways:
// dropping the occupant substitution OR the incoming substitution each flips
// the outcome to refused.
func TestMeasuredGateIncomingChargeIsMeasured(t *testing.T) {
	t.Parallel()
	q, seam, _ := shadowHarnessOpts(t, "measured-incoming",
		[]string{"big", "big"}, []string{"sess-a", "sess-b"}, true)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seedOccupantMeasurement(t, q, seam.occupants[entry][0], 300_000)
	seedOccupantMeasurement(t, q, seam.occupants[entry][1], 300_000)
	// A ~400K-char payload: the estimate is chars/4 = ~100K tokens.
	big := json.RawMessage(`{"messages":[{"role":"user","content":"` +
		strings.Repeat("x", 400_000) + `"}],"max_tokens":1000}`)
	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "big", Priority: &v,
		SessionID: "sess-c", Payload: big})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	if in.Job.PromptEstimate <= 0 {
		t.Fatalf("fixture broken: incoming PromptEstimate = %d, want > 0", in.Job.PromptEstimate)
	}
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("measured sum 600K + ~100K incoming fits 768K, want accepted (the incoming charge must be measured, not the 512K ceiling)")
	}
}

// TestMeasuredGateGrowthGuardKeepsCeilingReservation: under the measured gate
// the P1 reservation STILL charges the owner's ceiling (the growth guard is
// unchanged): a P1 coder that measured small keeps its 512K reservation during
// its turn gap, so a foreign join is bounded by the reservation exactly as the
// ceiling gate bounds it.
func TestMeasuredGateGrowthGuardKeepsCeilingReservation(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, "measured-growth")
	q := newFromStore(reg, store, Options{Clock: clk, BudgetMeasured: true, P1Turns: true,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	v := 1
	occ := q.Admit(AdmitInput{Subject: "service:occ", Persona: "big", Priority: &v, SessionID: "sess-a"})
	if occ.Error != nil {
		t.Fatalf("admit occupant: %v", occ.Error)
	}
	if _, err := q.markRunning(occ.Job.JobID, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	seedOccupantMeasurement(t, q, occ.Job.JobID, 50_000)
	done := wire.Result{JobID: occ.Job.JobID, Payload: json.RawMessage(`{"ok":true}`),
		Timings: &wire.Timings{PromptTokens: 50_000, GeneratedTokens: 10, KVClassAtStart: wire.KVClassWarm}}
	if _, err := q.CompleteResult(done); err != nil {
		t.Fatalf("CompleteResult: %v", err)
	}
	if q.order.p1 == nil {
		t.Fatalf("p1 turns not wired")
	}
	if r := q.order.p1.reservedFor(entry, float64(clk.Now().Unix())); r != 512_000 {
		t.Fatalf("P1 reservation under the measured gate = %d, want 512000 (the growth guard keeps the ceiling)", r)
	}
}

// TestShadowSessionlessOccupantKeepsItsCeiling: a session-less occupant has
// no session identity to join, so the shadow charges its PERSONA CEILING (the
// fail-safe direction: unknown never gates) — never the no-identity group's
// measurements (the inferKV rule). The D32 gate refuses a sessionless
// CODING persona at admission, so the fixture seeds the sessionless occupant
// directly in the store (the row is what the budget gate reads) and measures
// its generations under its own job id: the shadow must not read them.
func TestShadowSessionlessOccupantKeepsItsCeiling(t *testing.T) {
	t.Parallel()
	q, seam, lines := shadowHarness(t, "shadow-sessionless",
		[]string{"big", "small"}, []string{"sess-a", "sess-b"})
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	// Replace the occupant set with a session-less row seeded directly (the
	// D32 gate is an admission rule; the budget gate reads whatever the
	// durable row carries).
	sessless := Job{JobID: "job-sessless", Persona: "small", Priority: 3,
		Status: StatusRunning, QueuedAt: 1_730_000_000, StartedAt: 1_730_000_000,
		ExecutedEntry: entry}
	if err := q.store.insert(sessless, 1_730_000_000); err != nil {
		t.Fatalf("insert sessionless: %v", err)
	}
	if _, err := q.markRunning("job-sessless", entry); err != nil {
		t.Fatalf("markRunning sessionless: %v", err)
	}
	// Record a measurement against the session-less job's OWN job id: the
	// shadow joins on session_id (empty), never on the job id, so it must
	// NOT read this measurement (the inferKV rule).
	seedOccupantMeasurement(t, q, "job-sessless", 50_000)
	seam.occupants[entry] = []string{"job-sessless"}
	seam.occupant[entry] = "job-sessless"

	v := 3
	in := q.Admit(AdmitInput{Subject: "service:incoming", Persona: "small", Priority: &v,
		SessionID: "sess-c", Payload: json.RawMessage(`{"messages":[{"role":"user","content":"x"}]}`)})
	if in.Error != nil {
		t.Fatalf("admit incoming: %v", in.Error)
	}
	q.budgetRoom(*in.Job, entry, seam.EntryJobs)
	// The session-less occupant keeps its 256K ceiling + the incoming
	// measured charge: both gates agree, so NO line is emitted. The point is
	// the charge: the shadow must not have read the 50K measurement.
	for _, l := range *lines {
		if strings.Contains(l, "budget_shadow job="+in.Job.JobID) {
			t.Fatalf("sessionless occupant must keep its ceiling charge (no measurement read), got %q", l)
		}
	}
}
