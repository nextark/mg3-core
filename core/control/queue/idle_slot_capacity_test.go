package queue

// The multi-slot idle stall (operator 2026-12-11: the model-q4 card-1 entry with
// three FREE slots held a ready P1 job behind a silent owner's tool gap —
// "grace is applied per runtime once and is not coded to respect models like
// model-q4 model-b card-1 with multiple slots, meaning it is de facto treating the
// model-q4 on card-1 (ONLY) as 1 single slot").
//
// The cause: the free-slot capacity proof (capacityRoom) returned false on an
// IDLE entry (load <= 0), so the serialization holds — the canary follow-up
// defer and the P1 rotation's tool_gap/ownerLive — had no bypass on an
// idle-but-loaded concurrent entry. The model declares three slots; the holds
// treated the entry as one.
//
// The fix completes capacityRoom with the idle-but-loaded proof: an idle entry
// of a concurrent model whose reported runtime equals the candidate's runtime
// has ALL its slots free; the budget (which charges the owner's reservedFor
// for foreign jobs) stays the ceiling. The one predicate feeds BOTH the
// entrygate bypass and planP1's concurrent flag, so the gates can never
// disagree.
//
// The positive pins are non-vacuous: reverting the idle branch of capacityRoom
// (queue.go) holds the peer again (the canary defer serializes the entry to one
// slot — the incident's 18 s stall returns). The serial floor is mutation-proven
// the other way: neutering the MaxConcurrentJobs() <= 1 guard (the line that
// keeps single-slot models out of the proof entirely) makes
// TestIdleEntrySerialModelUnchanged FAIL — a solo model's peer gets ACCEPTED on
// an idle entry — while the three concurrent tests still pass, so the
// concurrent/single distinction is enforced by that guard, not incidental.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// idleSlotRegistry: one concurrent model (multi: capacity 3, 768K budget), one
// serial model (solo), one DIFFERENT concurrent model (other: capacity 2). All
// on the single card-1 entry. Personas give each a 512K and a 256K lane where the
// budget matters.
func idleSlotRegistry(t *testing.T) *config.Registry {
	t.Helper()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
			"multi":  {"id":"multi","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000},
			"solo":   {"id":"solo","path":"/m","quantization":"Q","context":98304,"kv_type":"K","size_bytes":1},
			"other":  {"id":"other","path":"/m","quantization":"Q","context":98304,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":2}}}`,
		"cards.json": `{"` + entry + `": {"uuid":"GPU-11111111","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"multi","resident_model_key":"multi"},
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"multi","card_chain":["` + entry + `"],"default_priority":1,"max_context":512000},
			{"persona":"small","capabilities":["llm.coding"],"model":"multi","card_chain":["` + entry + `"],"default_priority":1,"max_context":256000},
			{"persona":"soloP","capabilities":["llm.coding"],"model":"solo","card_chain":["` + entry + `"],"default_priority":1,"max_context":98304},
			{"persona":"otherP","capabilities":["llm.coding"],"model":"other","card_chain":["` + entry + `"],"default_priority":1,"max_context":98304}]}`,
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
	return reg
}

// idleSlotRegistryWithBudget builds the idle-slot registry with the concurrent
// model's kv_budget_tokens set to `budget` (the tight-budget variant).
func idleSlotRegistryWithBudget(t *testing.T, budget int) *config.Registry {
	t.Helper()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
			"multi":  {"id":"multi","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":` + itoa(budget) + `},
			"solo":   {"id":"solo","path":"/m","quantization":"Q","context":98304,"kv_type":"K","size_bytes":1},
			"other":  {"id":"other","path":"/m","quantization":"Q","context":98304,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":2}}}`,
		"cards.json": `{"` + entry + `": {"uuid":"GPU-11111111","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"multi","resident_model_key":"multi"},
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"multi","card_chain":["` + entry + `"],"default_priority":1,"max_context":512000},
			{"persona":"small","capabilities":["llm.coding"],"model":"multi","card_chain":["` + entry + `"],"default_priority":1,"max_context":256000},
			{"persona":"soloP","capabilities":["llm.coding"],"model":"solo","card_chain":["` + entry + `"],"default_priority":1,"max_context":98304},
			{"persona":"otherP","capabilities":["llm.coding"],"model":"other","card_chain":["` + entry + `"],"default_priority":1,"max_context":98304}]}`,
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
	return reg
}

// idleSlotHarness: one entry of the concurrent model (multi), its runtime
// reported loaded (fakeProfiles), P1 turns on. The caller drives the seam's
// busy/load/occupant state.
func idleSlotHarness(t *testing.T, storeName, loaded string) (*Queue, *budgetSeam, *fakeClock, string) {
	t.Helper()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := idleSlotRegistry(t)
	profiles := &fakeProfiles{loaded: loaded}
	q := newFromStore(reg, newTempStore(t, storeName), Options{Clock: clk, P1Turns: true,
		Profiles: profiles, ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })
	seam := &budgetSeam{
		busy:      map[string]bool{entry: false},
		load:      map[string]int{entry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	return q, seam, clk, entry
}

// stampOwnerToolGap runs a P1 owner turn on the entry and ends it WITH a tool
// followup (the owner's tool grace and mid-sequence liveness open), then frees
// the entry. The resulting state is the incident's: the entry IDLE (no
// occupants), the model loaded, the owner's sequence live inside its tool gap —
// a silent owner whose follow-up never arrives.
func stampOwnerToolGap(t *testing.T, q *Queue, seam *budgetSeam, clk *fakeClock, entry, persona, session string) {
	t.Helper()
	owner := admitSess(t, q, "svc:owner", persona, session, 1)
	if _, err := q.markRunning(owner, entry); err != nil {
		t.Fatalf("markRunning owner: %v", err)
	}
	seam.busy[entry] = true
	seam.load[entry] = 1
	seam.occupant[entry] = owner
	seam.occupants[entry] = []string{owner}
	if _, err := q.CompleteWith(owner, map[string]any{"ok": true}, true, "multi"); err != nil {
		t.Fatalf("CompleteWith owner: %v", err)
	}
	// The turn ended: the entry goes idle (the seam's marks heal), the model
	// stays loaded. The owner's 20 s tool grace, its 60 s liveness bound and its
	// canary window are all live.
	seam.busy[entry] = false
	seam.load[entry] = 0
	seam.occupant[entry] = ""
	seam.occupants[entry] = nil
	clk.Advance(2 * time.Second)
}

// TestIdleMultiSlotEntryAdmitsSameModelPeer is the operator's incident at the
// dispatch boundary: the entry is IDLE with the concurrent model loaded (three
// free slots), the owner conversation's tool gap is live (a silent owner), and
// a foreign job of the SAME model that FITS the budget arrives. It must
// dispatch into a free slot — never held behind the owner's sequence.
//
// The joiner is a 256K lane: 512K (the owner's live reservation) + 256K = 768K
// = the declared budget, so the budget admits it. A foreign 512K would be
// budget-refused (the owner's reservation is charged), which is the budget
// ceiling working, not the serialization bug. FAILS WITHOUT THE IDLE PROOF: the
// canary defer serializes the idle entry to one slot (the incident's 18 s
// stall) and the peer waits.
func TestIdleMultiSlotEntryAdmitsSameModelPeer(t *testing.T) {
	// The standard logger is shared with the other trace tests.
	buf := withCapturedLog(t)
	q, seam, clk, entry := idleSlotHarness(t, "idle-slot", "multi")
	stampOwnerToolGap(t, q, seam, clk, entry, "big", "ses-owner")

	peer := admitSess(t, q, "svc:peer", "small", "ses-peer", 1)
	id, out := dispatchBudget(t, q, seam)
	if id != peer || out != OfferAccepted {
		t.Fatalf("same-model peer over an idle multi-slot entry = (%s,%v), want (%s, OfferAccepted) — a free slot must not be serialized behind a silent owner's tool gap", id, out, peer)
	}
	if got := lastBudgetEntry(t, seam); got != entry {
		t.Fatalf("dispatched to %q, want %q (the idle multi-slot entry)", got, entry)
	}
	// The serialization hold the incident named must not fire on the idle entry.
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "dispatch_hold") && strings.Contains(line, peer) &&
			strings.Contains(line, "canary_followup_deferred") {
			t.Fatalf("the idle multi-slot entry held the same-model peer by the canary defer (the single-slot serialization): %s", line)
		}
	}
}

// TestIdleEntryBudgetIsTheCeiling pins the budget clause of the idle proof: the
// idle proof admits a parallel join ONLY while the KV budget holds it. With a
// TIGHT budget (400K) and the owner's tool gap live, a 512K joiner is over the
// budget — the idle proof refuses it (no concurrent proof), so the serialization
// hold stands and it stays queued — while a 256K joiner fits and dispatches into
// a free slot. The budget discriminates: it is not a blanket admission, and not
// a blanket refusal.
func TestIdleEntryBudgetIsTheCeiling(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := idleSlotRegistryWithBudget(t, 400000) // tight: 512K over, 256K under
	profiles := &fakeProfiles{loaded: "multi"}
	q := newFromStore(reg, newTempStore(t, "idle-slot-budget2"), Options{Clock: clk, P1Turns: true,
		Profiles: profiles, ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })
	seam := &budgetSeam{
		busy:      map[string]bool{entry: false},
		load:      map[string]int{entry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	// The owner's tool gap, stamped directly (the P1 state): its 20 s tool grace
	// is live, so a NON-concurrent candidate is held (tool_gap) — the hold the
	// concurrent flag bypasses.
	now := float64(clk.Now().Unix())
	owner := Job{JobID: "owner-job", Persona: "big", Priority: 1, ExecutedEntry: entry, SessionID: "ses-owner", QueuedAt: now - 5}
	q.order.p1.accept(owner, now-2, "multi", q.personaContext(owner, entry))
	owner.Status, owner.ToolFollowup = StatusDone, true
	q.order.p1.end(owner, now-1)

	// The 512K joiner: over the 400K budget -> the idle proof refuses it (no
	// concurrent proof) -> the tool_gap hold stands -> it stays queued.
	over := admitSess(t, q, "svc:over", "big", "ses-over", 1)
	if id, out := dispatchBudget(t, q, seam); out == OfferAccepted && id == over {
		t.Fatalf("512K joiner over the 400K budget on the idle entry = (%s,%v), want held (the budget is the ceiling the idle proof respects)", id, out)
	}
	if got := status(t, q, over); got != StatusQueued {
		t.Fatalf("over-budget joiner status = %v, want queued", got)
	}

	// The 256K joiner: fits the 400K budget -> the idle proof admits it into a
	// free slot -> it dispatches.
	fits := admitSess(t, q, "svc:fits", "small", "ses-fits", 1)
	if id, out := dispatchBudget(t, q, seam); id != fits || out != OfferAccepted {
		t.Fatalf("256K joiner that fits the budget = (%s,%v), want (%s, OfferAccepted) — the budget admits what fits, refuses what does not", id, out, fits)
	}
}

// TestIdleEntryDifferentRuntimeIsNotAJoin pins the runtime clause of the idle
// proof: an idle entry loaded with `multi` does NOT admit a job for a DIFFERENT
// model — that is a flip (a reload), never a parallel join. It stays held
// exactly as before.
func TestIdleEntryDifferentRuntimeIsNotAJoin(t *testing.T) {
	t.Parallel()
	q, seam, clk, entry := idleSlotHarness(t, "idle-slot-diffmodel", "multi")
	stampOwnerToolGap(t, q, seam, clk, entry, "big", "ses-owner")

	other := admitSess(t, q, "svc:other", "otherP", "ses-other", 1)
	if id, out := dispatchBudget(t, q, seam); out == OfferAccepted && id == other {
		t.Fatalf("different-runtime job dispatched onto the idle multi entry = (%s,%v), want held (a flip is never a parallel join)", id, out)
	}
	if got := status(t, q, other); got != StatusQueued {
		t.Fatalf("different-runtime status = %v, want queued", got)
	}
}

// TestIdleEntrySerialModelUnchanged pins the serial floor: an idle entry whose
// loaded model declares no concurrency keeps the old behavior — a foreign job
// waits the canary window exactly as before. The idle proof only fires for
// max_concurrent_jobs > 1 models.
func TestIdleEntrySerialModelUnchanged(t *testing.T) {
	t.Parallel()
	q, seam, clk, entry := idleSlotHarness(t, "idle-slot-serial", "solo")

	// The serial canary: a soloP turn ends with a tool followup, the entry goes
	// idle, its window is live.
	canary := admitSess(t, q, "svc:canary", "soloP", "ses-A", 1)
	if _, err := q.markRunning(canary, entry); err != nil {
		t.Fatalf("markRunning canary: %v", err)
	}
	if _, err := q.CompleteWith(canary, map[string]any{"ok": true}, true, "solo"); err != nil {
		t.Fatalf("CompleteWith canary: %v", err)
	}
	seam.busy[entry] = false
	seam.load[entry] = 0
	seam.occupant[entry] = ""
	seam.occupants[entry] = nil
	clk.Advance(2 * time.Second) // inside the canary window

	// A foreign soloP job of the same band: the serial floor holds it exactly as
	// before — no idle proof fires for a serial model.
	b := admitSess(t, q, "svc:b", "soloP", "ses-B", 1)
	if id, out := dispatchBudget(t, q, seam); out == OfferAccepted && id == b {
		t.Fatalf("serial model on an idle entry = (%s,%v), want the canary defer to hold it (serial floor unchanged)", id, out)
	}
	if got := status(t, q, b); got != StatusQueued {
		t.Fatalf("serial status = %v, want queued", got)
	}
}

// lastBudgetEntry returns the entry of the most recent entry-targeted offer on a
// budgetSeam (the loadSeam twin).
func lastBudgetEntry(t *testing.T, s *budgetSeam) string {
	t.Helper()
	if len(s.offers) == 0 {
		t.Fatalf("no entry-targeted offer was made")
	}
	return s.offers[len(s.offers)-1].entry
}
