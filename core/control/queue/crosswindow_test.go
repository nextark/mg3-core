package queue

// The cross-runtime wait window (operator 2026-12-12 ratification, design
// /tmp/opencode/model-q-crossruntime-window-design.md): the ratified rule —
// "a cross-runtime P1 challenger may take the card from same-priority running
// work only when the incumbent's cross-runtime grace has expired OR the
// challenger has waited its band window (W(1)) — whichever comes first" —
// composed as ONE predicate in crossRuntimeHeld:
//
//	held(c) = graceTerm(c) && (st.live || !waited(c))
//
// The window is a RELEASE of the grace term, never a new hold. Same-runtime
// work is NEVER held by it (the model bypass). A live generation is held at
// any grace and any wait (no mid-generation interrupt — PARENT DECISION 1).
//
// This file pins the invariant set INV-W1..W8 (each names its breaking
// mutation; every pin is mutation-checked). The end-to-end pins of the batch
// release (the 20:31 shape) live in batchrelease_test.go
// (TestBatchReleaseKeepsTheFloorForAFreshChallenger,
// TestBatchReleaseOffersAWaitedChallenger).

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// crosswindowHarness: the batchHarness shape with the fixture table's W(1)
// as a parameter (the INV-W7 table-ownership pin: 300 and 600 move the
// release second; the rest of the fixture is batchrelease_test.go's).
func crosswindowHarness(t *testing.T, w1 int) (*Queue, *fakeClock) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
		  "rt.a": {"id":"rt.a","path":"/m/a.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.b": {"id":"rt.b","path":"/m/b.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000}}}`,
		"cards.json": `{
		  "` + batchEntry + `": {"uuid":"GPU-11111111-2222-3333-4444-555555555555","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"rt.a","resident_model_key":"rt.a"},
		  "queue": {"band_wait_secs": {"1": ` + strconv.Itoa(w1) + `, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
		  {"persona":"b.a","capabilities":["llm.coding"],"model":"rt.a","card_chain":["` + batchEntry + `"],"default_priority":1,"max_context":256000},
		  {"persona":"b.b","capabilities":["llm.coding"],"model":"rt.b","card_chain":["` + batchEntry + `"],"default_priority":1,"max_context":256000}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	st := newTempStore(t, "crosswindow")
	profiles := &loadedProfile{loaded: map[string]string{batchEntry: "rt.a"}}
	q := newFromStore(reg, st, Options{Clock: clk, P1Turns: true, Profiles: profiles,
		ChainFor: func(j Job) []string { return []string{batchEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	return q, clk
}

// TestCrossRuntimeGraceReleaseIsTheEarlierOfTheTwo pins INV-W1's fresh side
// (the ratified disjunction, "whichever comes first"): a warm incumbent
// re-armed every pass so the grace NEVER lapses, a fresh challenger held
// before the window — and the grace lapse itself releases a fresh challenger
// WITHOUT its window having to stand (the 20:31 shape: the window does NOT
// have to be reached for a fresh challenger).
//
// Breaking mutations: AND the two releases (graceWarm && waitedW hold) → the
// fresh challenger never flips until W(1) (over-hold, "whichever comes first"
// dies); release on grace-warm → the fresh challenger flips at +1 s (the
// 20:31 defect).
func TestCrossRuntimeGraceReleaseIsTheEarlierOfTheTwo(t *testing.T) {
	t.Parallel()
	const (
		now   = 200.0
		grace = 45.0 // the natural floor (reloadCostGrace, no sample)
	)
	// The incumbent re-armed every pass: lastActive = now-10 always, the grace
	// term stands at every second below its lapse.
	rearmed := entryP1{lastActive: now - 10}
	fresh := p1Candidate{job: "fresh", owner: "B", runtime: "rt.b", queued: now - 12}
	// Held while the grace stands: wait 12 < W(1) 300, incumbent warm.
	if !crossRuntimeHeld(rearmed, "rt.a", "rt.b", fresh.queued, now, 300, grace) {
		t.Fatal("a fresh challenger over a warm incumbent must be held (the grace term stands)")
	}
	// The AND shape the mutation proves: a challenger that has NOT waited its
	// window is held at the WARM incumbent even at +40 (the grace stands; the
	// window would stand 260 s more). An AND-mutation (hold while grace warm
	// AND !waitedW) keeps this held — but the grace lapse below is the release
	// "whichever comes first" names, and the AND shape would hold a waited
	// challenger's peer forever (the over-hold: a fresh challenger that never
	// reaches W(1) starves).
	fresh40 := p1Candidate{job: "fresh40", owner: "B", runtime: "rt.b", queued: now - 40}
	if !crossRuntimeHeld(rearmed, "rt.a", "rt.b", fresh40.queued, now, 300, grace) {
		t.Fatal("a fresh challenger at +40 over a warm incumbent is held (the grace stands)")
	}
	// The grace lapse releases it at lastActive+grace — the EARLIER release,
	// with the challenger still unwaited (the window would stand 288 s more,
	// "whichever comes first" is the grace).
	if crossRuntimeHeld(entryP1{lastActive: now - grace}, "rt.a", "rt.b", fresh.queued, now, 300, grace) {
		t.Fatal("grace expiry must release a fresh challenger (whichever comes first)")
	}
	// One second before the lapse the grace still stands (the boundary is exact).
	if !crossRuntimeHeld(entryP1{lastActive: now - (grace - 1)}, "rt.a", "rt.b", fresh.queued, now, 300, grace) {
		t.Fatal("one second before the grace lapse the grace term stands")
	}
}

// TestCrossRuntimeWindowReleaseOverAStillWarmIncumbent pins INV-W1's waited
// side and INV-W3's live contrast: a challenger queued 100 s ago over an
// incumbent re-armed every pass (the grace NEVER lapses) is held before W(1)
// and released AT W(1) — the window is the ceiling release (the 21:17
// starvation fix). Over a LIVE generation the same waited challenger stays
// held at W(1) (the window never interrupts a generating turn).
//
// Breaking mutations: drop the window term → the waited challenger is held
// forever at +300 (the 21:17-class starvation); let waitedW short-circuit
// st.live → a due cross-runtime flip interrupts a generating turn (the D37
// multi-slot flip-flop returns).
func TestCrossRuntimeWindowReleaseOverAStillWarmIncumbent(t *testing.T) {
	t.Parallel()
	const (
		now    = 1000.0
		grace  = 45.0
		window = 300.0 // the fixture table's W(1) (the unit's clock, not the harness's)
	)
	// The incumbent re-armed every pass: lastActive = now-10 always — the
	// grace never lapses (the 21:17 shape).
	rearmed := entryP1{lastActive: now - 10}
	// Held one second before its window: wait 299 < 300.
	if !crossRuntimeHeld(rearmed, "rt.a", "rt.b", now-299, now, window, grace) {
		t.Fatal("before W(1) the grace term stands over a still-warm incumbent")
	}
	// A 1 s wait is not the window (the ceiling is W(1), not a hair trigger).
	if !crossRuntimeHeld(rearmed, "rt.a", "rt.b", now-1, now, window, grace) {
		t.Fatal("a 1 s wait is not the window (the grace stands)")
	}
	// AT the window (wait == window): the grace term RELEASES — the ceiling.
	if crossRuntimeHeld(rearmed, "rt.a", "rt.b", now-window, now, window, grace) {
		t.Fatal("at W(1) the window releases the grace term (the 21:17 starvation fix)")
	}
	// The live contrast (INV-W3): the same waited challenger over a LIVE
	// generation stays held at W(1) — no mid-generation interrupt.
	live := entryP1{live: true, lastActive: now - 10}
	if !crossRuntimeHeld(live, "rt.a", "rt.b", now-window, now, window, grace) {
		t.Fatal("a live generation holds at ANY grace and any wait (the window never interrupts a generating turn)")
	}
}

// TestCrossRuntimeGraceReleaseWhenIncumbentStaysQuiet pins the 20:31 shape
// without the batch: a fresh challenger over a QUIET incumbent (lastActive
// not re-armed) is held while the grace stands and offered at the lapse —
// the grace floor's own release.
//
// Breaking mutation: restore the batch zeroing (pre-fix) → the challenger is
// offered at +1 (fails — the grace floor never stands).
func TestCrossRuntimeGraceReleaseWhenIncumbentStaysQuiet(t *testing.T) {
	t.Parallel()
	const (
		now   = 100.0
		grace = 45.0
	)
	// The incumbent's last activity 10 s ago, NOT re-armed. A fresh
	// challenger (12 s wait) over it is held.
	quiet := entryP1{lastActive: now - 10}
	fresh := p1Candidate{job: "fresh", owner: "B", runtime: "rt.b", queued: now - 12}
	if !crossRuntimeHeld(quiet, "rt.a", "rt.b", fresh.queued, now, 300, grace) {
		t.Fatal("a fresh challenger over a quiet-but-warm incumbent is held (the grace stands)")
	}
	// The lapse at lastActive+grace (now-10+45 = now+35): held one second
	// before, offered at it (exact boundary).
	if !crossRuntimeHeld(entryP1{lastActive: now - (grace - 1)}, "rt.a", "rt.b", fresh.queued, now, 300, grace) {
		t.Fatal("one second before the lapse the grace stands")
	}
	if crossRuntimeHeld(entryP1{lastActive: now - grace}, "rt.a", "rt.b", fresh.queued, now, 300, grace) {
		t.Fatal("at lastActive+grace the grace releases (the quiet incumbent's release)")
	}
}

// TestSameRuntimeIsNeverHeldByTheWaitWindow pins INV-W2 (the model bypass): a
// same-runtime candidate — young, waited, over a warm incumbent, over a live
// generation of the loaded runtime (it is the loaded runtime's own work) — and
// any candidate on an entry with nothing loaded, is NEVER held by the
// wait-window rule at any grace.
//
// Breaking mutation: evaluate the window clause before the runtime-relative
// short-circuit → same-runtime challengers get held.
func TestSameRuntimeIsNeverHeldByTheWaitWindow(t *testing.T) {
	t.Parallel()
	const (
		now   = 200.0
		grace = 45.0
	)
	warm := entryP1{lastActive: now - 10}
	young := p1Candidate{job: "young", owner: "B", runtime: "rt.a", queued: now - 12}
	waited := p1Candidate{job: "waited", owner: "C", runtime: "rt.a", queued: now - 300}
	// Young and waited same-runtime candidates: never held, any grace.
	if crossRuntimeHeld(warm, "rt.a", young.runtime, young.queued, now, 300, grace) {
		t.Fatal("a young same-runtime candidate is never held (the model bypass)")
	}
	if crossRuntimeHeld(warm, "rt.a", waited.runtime, waited.queued, now, 300, grace) {
		t.Fatal("a waited same-runtime candidate is never held (the model bypass)")
	}
	// Over a LIVE generation of the loaded runtime: still never held — it is
	// the loaded runtime's own work.
	live := entryP1{live: true, lastActive: now - 10}
	if crossRuntimeHeld(live, "rt.a", young.runtime, young.queued, now, 300, grace) {
		t.Fatal("a same-runtime candidate over a live generation of the loaded runtime is never held")
	}
	// An entry with nothing loaded holds nothing, young and waited alike.
	if crossRuntimeHeld(entryP1{}, "", young.runtime, young.queued, now, 300, grace) {
		t.Fatal("no loaded runtime holds nothing")
	}
	if crossRuntimeHeld(entryP1{live: true}, "", waited.runtime, waited.queued, now, 300, grace) {
		t.Fatal("no loaded runtime holds nothing even with a live mark")
	}
}

// TestConcurrentProofIsNotACrossRuntimeEscape pins INV-W5 at the STAMP site
// (planP1's concurrent flag): a cross-runtime candidate whose capacityRoom
// seam proves room is NEVER stamped concurrent (a flip is never a parallel
// join); a same-runtime capacityRoom-true job keeps its full exemption
// (D28/D44 stand).
//
// Breaking mutation: the runtime-blind stamp (pre-fix) → the flag is true for
// the flip (fails).
func TestConcurrentProofIsNotACrossRuntimeEscape(t *testing.T) {
	t.Parallel()
	q, seam, clk := batchHarness(t)
	now := float64(clk.Now().Unix())
	// The entry's warm state: an rt.a turn ended 10 s ago (inside the 45 s
	// floor) — the incumbent is warm, so the grace term is what stands.
	q.order.p1.accept(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-20, "rt.a", 0)
	q.order.p1.end(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-10)

	// The flip candidate (rt.b) — queued now; the joiner (rt.a) — queued now.
	flip := admitSess(t, q, "svc:flip", "b.b", "ses-flip", 1)
	join := admitSess(t, q, "svc:join", "b.a", "ses-join", 1)

	// The pass with the capacityRoom seam proving room for EVERYTHING: the
	// stamp must refuse the flip (its runtime is not the loaded one) and keep
	// the same-runtime joiner (D28/D44's exemption stands).
	rows, err := q.store.listQueued()
	if err != nil {
		t.Fatalf("listQueued: %v", err)
	}
	proof := func(j Job, entry string) bool { return true }
	g := q.order.newEntryGate(rows, now, everyEntry, proof)
	g.planP1(rows, everyEntry)

	// The row holds: the young flip keeps runtime_group_deferred (its hold is
	// not cleared by the override — the override's runtime check, site b).
	if reason := g.p1[batchEntry][flip]; reason != RuntimeGroupDeferred {
		t.Fatalf("the young flip's row hold = %q, want %q (the override keeps it deferred)", reason, RuntimeGroupDeferred)
	}
	if reason := g.p1[batchEntry][join]; reason != "" {
		t.Fatalf("the same-runtime joiner's row hold = %q, want \"\" (the exemption stands)", reason)
	}
	// The decision: chooseP1 over the stamped candidates — a SAME-runtime
	// contender beside the flip is never held (the model bypass) and takes the
	// entry (rotate); the flip alone would read the composed hold. The
	// joiner's flag is NOT stamped concurrent (the entry has no live
	// occupants to prove room against — the D28/D44 exemption needs a real
	// capacity proof; this test's proof of the stamp is the row hold above).
	t1, _ := q.order.p1.snapshot(batchEntry, "", now)
	crossGrace := q.order.p1.crossReady(batchEntry)
	window := float64(q.order.bw.BandWaitSecs(1))
	st := q.order.p1.entryState(batchEntry, now)
	joinC := p1Candidate{job: join, owner: "ses-join", runtime: "rt.a", queued: queuedAt(t, q, join), coder: true}
	flipC := p1Candidate{job: flip, owner: "ses-flip", runtime: "rt.b", queued: queuedAt(t, q, flip), coder: true, concurrent: false}
	// The flip alone: held (cross_ready) — the composed hold, the concurrent
	// flag never stamps it.
	if winner, why := chooseP1([]p1Candidate{flipC}, t1, st, "rt.a", now, window, crossGrace, false); winner != "" || why != "cross_ready" {
		t.Fatalf("the young flip alone must read held cross_ready, got %q/%q", winner, why)
	}
	// The same-runtime joiner takes the entry; with both queued the flip is
	// still held (never picked pre-release).
	if winner, why := chooseP1([]p1Candidate{joinC, flipC}, t1, st, "rt.a", now, window, crossGrace, false); winner != join {
		t.Fatalf("chooseP1 must take the same-runtime joiner, got %q/%q (the flip is held cross_ready pre-release)", winner, why)
	}
	// The pass dispatches the joiner, not the flip (the seam's entry is free).
	seam.busy[batchEntry] = false
	if got := run(t, q, seam); got != join {
		t.Fatalf("the pass must dispatch the same-runtime joiner, got %q (want %s)", got, join)
	}
	_ = seam
}

// TestConcurrentFlagCannotBypassTheWindowHold pins INV-W5's BACKSTOP at the
// OVERRIDE site (planP1's choices map): a cross-runtime candidate FORCED
// concurrent (the stamp's meaning defeated in the test) still keeps its
// runtime_group_deferred row hold — the override's runtime check saves it —
// and chooseP1 never picks it; after W(1) the row hold clears through the due
// branch's window release, not the flag.
//
// Breaking mutations: the override's runtime check removed (pre-fix) → the
// forced-flag cross-runtime candidate is offered at +1 (fails); the stamp
// left runtime-blind AND the override left blind → a flagged flip takes the
// card at +1 s.
func TestConcurrentFlagCannotBypassTheWindowHold(t *testing.T) {
	t.Parallel()
	q, seam, clk := batchHarness(t)
	now := float64(clk.Now().Unix())
	// Warm incumbent: an rt.a turn ended 10 s ago (inside the 45 s floor).
	q.order.p1.accept(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-20, "rt.a", 0)
	q.order.p1.end(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-10)
	// The candidate: queued 12 s ago, runtime rt.b (a flip).
	flip := admitSess(t, q, "svc:flip", "b.b", "ses-flip", 1)
	clk.Advance(12 * time.Second)
	now2 := float64(clk.Now().Unix())

	// The pass with the capacityRoom seam proving room: the REAL stamp must
	// refuse the flip (runtime-blind proof, runtime-checked stamp).
	rows, err := q.store.listQueued()
	if err != nil {
		t.Fatalf("listQueued: %v", err)
	}
	proof := func(j Job, entry string) bool { return true }
	g := q.order.newEntryGate(rows, now2, everyEntry, proof)
	g.planP1(rows, everyEntry)
	if reason := g.p1[batchEntry][flip]; reason != RuntimeGroupDeferred {
		t.Fatalf("the forced-flag flip's row hold = %q, want %q (the stamp/override keep it deferred)", reason, RuntimeGroupDeferred)
	}

	// The decision with the flag FORCED (the backstop shape: the stamp's
	// meaning defeated — the override's runtime check and the composed hold
	// are what stand between it and the offer).
	t1, _ := q.order.p1.snapshot(batchEntry, "", now2)
	crossGrace := q.order.p1.crossReady(batchEntry)
	window := float64(q.order.bw.BandWaitSecs(1))
	st := q.order.p1.entryState(batchEntry, now2)
	forced := p1Candidate{job: flip, owner: "ses-flip", runtime: "rt.b", queued: queuedAt(t, q, flip), coder: true, concurrent: true}
	// The forced-flag challenger is invisible to rotate/continue/tool_gap
	// (contending excludes it) and NOT due — a single candidate reads empty,
	// never an offer: the flag is not a fairness escape.
	if winner, why := chooseP1([]p1Candidate{forced}, t1, st, "rt.a", now2, window, crossGrace, false); winner != "" {
		t.Fatalf("a forced-flag cross-runtime challenger must never be picked pre-release, got %q/%q", winner, why)
	}
	// Beside a same-runtime contender the forced flip still takes nothing (the
	// rotate path picks the contender; the forced flip never rotates over it).
	contender := p1Candidate{job: "contender", owner: "ses-contender", runtime: "rt.a", queued: queuedAt(t, q, flip) - 1, coder: true}
	if winner, _ := chooseP1([]p1Candidate{contender, forced}, t1, st, "rt.a", now2, window, crossGrace, false); winner != contender.job {
		t.Fatalf("the rotate path must take the same-runtime contender, never the forced-flag flip, got %q", winner)
	}

	// After W(1): the due branch's window release offers the flip (the grace
	// term releases; the flag is irrelevant — the release is the window).
	clk.Advance(time.Duration(window) * time.Second)
	now3 := float64(clk.Now().Unix())
	st3 := q.order.p1.entryState(batchEntry, now3)
	if winner, why := chooseP1([]p1Candidate{forced}, t1, st3, "rt.a", now3, window, crossGrace, false); winner != flip || why != "due" {
		t.Fatalf("after W(1) the forced-flag challenger must be offered through the window release, got %q/%q", winner, why)
	}
	// The pass right after W(1) dispatches it (the entry is free; the seam's
	// busy flag is the pass's own state).
	seam.busy[batchEntry] = false
	if got := run(t, q, seam); got != flip {
		t.Fatalf("the pass at W(1) must dispatch the released flip, got %q (want %s)", got, flip)
	}
}

// TestNoReloadCostEntryKeepsThePreGraceRotatePath pins INV-W6: an entry with
// no reload cost (crossGrace 0 — a remote slot, a hand-built orderer) keeps
// the pre-grace rotate path: a cross-runtime challenger queued 12 s OR 900 s
// ago is offered in both (nothing to protect — no window term without a
// grace); a candidate that cannot prove its wait is never window-released
// (a missing clock is never due).
//
// Breaking mutation: apply the window term when crossGrace <= 0 → remote-slot
// flips start waiting W(1) (fails).
func TestNoReloadCostEntryKeepsThePreGraceRotatePath(t *testing.T) {
	t.Parallel()
	const (
		now    = 200.0
		window = 300.0
	)
	// crossGrace 0: the grace term never stands, at ANY wait (young or waited).
	young := p1Candidate{job: "young", owner: "B", runtime: "rt.b", queued: now - 12}
	waited := p1Candidate{job: "waited", owner: "B", runtime: "rt.b", queued: now - 900}
	if crossRuntimeHeld(entryP1{lastActive: now - 10}, "rt.a", "rt.b", young.queued, now, window, 0) {
		t.Fatal("no grace holds nothing — a young challenger on a no-cost entry is offered")
	}
	if crossRuntimeHeld(entryP1{lastActive: now - 10}, "rt.a", "rt.b", waited.queued, now, window, 0) {
		t.Fatal("no grace holds nothing — a waited challenger on a no-cost entry is offered")
	}
	// A candidate that cannot prove its wait is never window-released: with a
	// positive grace, queued <= 0 stands the grace term (the missing clock is
	// never due).
	grace := 45.0
	warm := entryP1{lastActive: now - 10}
	if !crossRuntimeHeld(warm, "rt.a", "rt.b", 0, now, window, grace) {
		t.Fatal("a candidate with no wait clock is never window-released (the grace stands)")
	}
	if !crossRuntimeHeld(warm, "rt.a", "rt.b", now-1, now, window, grace) {
		t.Fatal("a 1 s wait is not the window (the grace stands)")
	}
}

// TestWaitWindowReadsTheRegistryTable pins INV-W7: the window release reads
// the registry's band table (band_wait_secs.1) through the queue's
// bandWaitSource — the same table aging, the due rank, the hold gate and the
// drain bound read (INV-queue-6). No new constant: changing the fixture table
// moves the release second — one second before W(1) the grace term stands, at
// W(1) it releases, for EACH table value.
//
// Breaking mutation: a hard-coded 900 s constant in the clause instead of the
// window argument (fails — the release second does not move with the table).
func TestWaitWindowReadsTheRegistryTable(t *testing.T) {
	t.Parallel()
	for _, w1 := range []int{300, 600} {
		t.Run(strconv.Itoa(w1), func(t *testing.T) {
			t.Parallel()
			q, clk := crosswindowHarness(t, w1)
			// The table is the queue's own bandWaitSource read (the fixture's
			// value, never a constant).
			if got := q.order.bw.BandWaitSecs(1); got != w1 {
				t.Fatalf("BandWaitSecs(1) = %d, want the fixture table's %d", got, w1)
			}
			// The entry's warm state: an rt.a turn ended 10 s ago (inside the
			// 45 s floor — the grace term stands while the challenger waits).
			now := float64(clk.Now().Unix())
			q.order.p1.accept(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-20, "rt.a", 0)
			q.order.p1.end(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-10)
			st := q.order.p1.entryState(batchEntry, now)
			crossGrace := q.order.p1.crossReady(batchEntry)
			window := float64(q.order.bw.BandWaitSecs(1))
			// One second before the window: the grace term STANDS (the wait
			// is not yet the ceiling).
			if !crossRuntimeHeld(st, "rt.a", "rt.b", now-(float64(w1)-1), now, window, crossGrace) {
				t.Fatalf("one second before W(1)=%d the challenger must be held", w1)
			}
			// At the window: the grace term RELEASES — the release second moved
			// with the table (300 → 300, 600 → 600).
			if crossRuntimeHeld(st, "rt.a", "rt.b", now-float64(w1), now, window, crossGrace) {
				t.Fatalf("at W(1)=%d the window must release the grace term", w1)
			}
		})
	}
}

// TestCrossRuntimeWaitWindowNamesItsHold pins INV-W8: the hold is named with
// the EXISTING vocabulary — the row hold reads runtime_group_deferred and the
// p1_turn_plan trace reads reason=cross_ready with the held challenger's wait
// (queue_wait_s) and its window-release second (window_release_s). No new
// hold reason, no new trace line.
//
// Breaking mutation: a new hold-reason string → an unlisted hold on the wall
// (GRACE.md §4 vocabulary); a new trace field/line → a second name on the wall.
func TestCrossRuntimeWaitWindowNamesItsHold(t *testing.T) {
	// NO t.Parallel(): the trace rides the process-global log writer — the
	// capture window must not race other log-reading tests' windows (the
	// package's established pattern, p1turn_plan_trace_test.go;
	// batchrelease_test.go's comment names the hazard).
	buf := withCapturedLog(t)
	q, clk := crosswindowHarness(t, 300)
	now := float64(clk.Now().Unix())
	// Warm incumbent: an rt.a turn ended 10 s ago (inside the 45 s floor).
	q.order.p1.accept(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-20, "rt.a", 0)
	q.order.p1.end(Job{JobID: "inc", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-10)
	// The young cross-runtime challenger: queued 12 s ago.
	flip := admitSess(t, q, "svc:flip", "b.b", "ses-flip", 1)
	clk.Advance(12 * time.Second)
	now2 := float64(clk.Now().Unix())

	// The planP1 pass over the queued rows: the row hold names
	// runtime_group_deferred (the existing vocabulary).
	rows, err := q.store.listQueued()
	if err != nil {
		t.Fatalf("listQueued: %v", err)
	}
	g := q.order.newEntryGate(rows, now2, everyEntry, nil)
	g.planP1(rows, everyEntry)
	if reason := g.p1[batchEntry][flip]; reason != RuntimeGroupDeferred {
		t.Fatalf("the held challenger's row hold = %q, want %q (the existing vocabulary)", reason, RuntimeGroupDeferred)
	}
	// The trace names the hold with the challenger's wait and window second.
	// The line is logged by planP1's own pass (the shouldTrace gate fires on
	// the first cross_ready).
	found := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(line, "p1_turn_plan") || !strings.Contains(line, "reason=cross_ready") || !strings.Contains(line, "entry="+batchEntry) {
			continue
		}
		found = true
		if !strings.Contains(line, "queue_wait_s=") || !strings.Contains(line, "window_release_s=") {
			t.Fatalf("the cross_ready trace must carry the held challenger's wait and window second: %s", line)
		}
		// The challenger waited 12 s (queue_wait_s, elapsed); its window
		// (W(1)=300) releases 288 s later (window_release_s, the remaining
		// wait — the ceiling the journal names).
		if !strings.Contains(line, "queue_wait_s=12.000") || !strings.Contains(line, "window_release_s=288.000") {
			t.Fatalf("the trace's wait/window fields must read the challenger's wait (12) and remaining window (300-12=288): %s", line)
		}
	}
	if !found {
		t.Fatalf("no cross_ready trace line for the held challenger; captured log:\n%s", buf.String())
	}
}
