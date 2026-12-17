package queue

// The 2026-12-07 empty-reason class (operator: "I saw held on a coder job and
// a persona-a-qc at p2 running" on the card-1, same runtime — the coder's hold line
// logged `reason=` empty with every named flag false, and the queue read had no
// hold at all): a P1 job whose whole chain is BUSY read "next in order" with no
// WHY in the `dispatch_hold` evidence line AND no `WaitHolds()` record, because
// the chain hold names nothing for a merely-busy entry and no gate recorded a
// reason.
//
// The owning layer is the capacity gate (queue.go entryHasRoom): its capacity /
// model-mismatch refusals returned false WITHOUT naming themselves (the budget
// gate already named its own refusals, 2026-12-06). The fix names those two
// refusal classes with the pass-local budgetWhy map — the SAME named-reason
// channel D27 built — so `dispatch_hold` and the on-demand `WaitHolds()` read
// say WHY the job waits. Observability only: the gate's answers are unchanged.
//
// These tests are non-vacuous: without the naming the held job's WaitHold is
// absent and the evidence line reads `reason=` empty (the old behavior).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// TestCapacityRefusalIsNamedAndObservable is the operator's watched shape: the
// entry is BUSY at or over its concurrency capacity, a same-model P1 coder
// queues, and the capacity gate refuses its join. The refusal must NAME itself:
// the dispatch_hold evidence line carries `reason=capacity_held` and the
// on-demand WaitHolds() read returns the same. Before the fix the gate held the
// job with no recorded reason (every flag false, no WHY).
func TestCapacityRefusalIsNamedAndObservable(t *testing.T) {
	buf := withCapturedLog(t)
	q, seam, _ := rankHarness(t, "cap-named")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The entry is busy at capacity: the occupant is a same-model coder whose
	// live load already equals the model's concurrency ceiling. A second
	// same-model job is refused by entryHasRoom's capacity branch.
	occ := admitSess(t, q, "svc:occ", "big", "ses-occ", 1)
	if _, err := q.markRunning(occ, entry); err != nil {
		t.Fatalf("markRunning occ: %v", err)
	}
	setOccupant(t, q, seam, occ)
	seam.load[entry] = 3 // the model's max_concurrent_jobs ceiling

	// A P1 256K coder queues — the held job.
	small := admitSess(t, q, "svc:small", "mid", "ses-small", 1)

	// One dispatch pass: the entry is at capacity, the job is held.
	id, out := dispatchBudget(t, q, seam)
	if out != OfferRefused && out != OfferBusy && id != small {
		// The pass may refuse or busy the pick; the job itself must stay queued.
		t.Logf("dispatch = (%q, %v)", id, out)
	}
	if got := status(t, q, small); got != StatusQueued {
		t.Fatalf("the held coder = %v, want queued (the entry is at capacity)", got)
	}

	// ON-DEMAND read: the refusal must NAME itself AND carry the facts the
	// gate read at that second — the live load, the ceiling, the occupant
	// job ids (operator 2026-12-07: "if it is capacity held you can tell
	// exactly at that exact second in time what was in fact on all three
	// slots").
	holds := q.WaitHolds()
	w, ok := holds[small]
	if !ok {
		t.Fatalf("WaitHolds() has no entry for the held coder %s (got %v) — the capacity refusal must name WHY the job waits", small, holds)
	}
	if w.Reason != string(CapacityHeld) {
		t.Fatalf("WaitHolds()[%s].Reason = %q, want %q — the capacity refusal must name WHY the job waits", small, w.Reason, CapacityHeld)
	}
	if w.Facts == "" {
		t.Fatalf("WaitHolds()[%s].Facts is empty — a capacity_held hold must carry the facts the gate read at the refusal second (live load, ceiling, occupant ids)", small)
	}
	if !strings.Contains(w.Facts, "cap=3") || !strings.Contains(w.Facts, "load=3") {
		t.Fatalf("WaitHolds()[%s].Facts = %q — must carry the load and ceiling the gate read (live 3 of cap 3)", small, w.Facts)
	}
	if !strings.Contains(w.Facts, "occ=[") || !strings.Contains(w.Facts, occ) {
		t.Fatalf("WaitHolds()[%s].Facts = %q — must name the occupant job id the gate read", small, w.Facts)
	}

	// LOG read: the dispatch_hold evidence line must carry the named reason
	// AND the facts.
	found := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "dispatch_hold job="+small+" ") {
			if !strings.Contains(line, "reason=capacity_held") {
				t.Fatalf("dispatch_hold line does not name the refusal: %s", line)
			}
			if !strings.Contains(line, "facts=") || strings.Contains(line, "facts= ") {
				t.Fatalf("dispatch_hold line does not carry the refusal facts: %s", line)
			}
			if !strings.Contains(line, "cap=3") || !strings.Contains(line, "occ=[") {
				t.Fatalf("dispatch_hold line does not carry the load/ceiling/occupant facts: %s", line)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no dispatch_hold line for the held coder %s in:\n%s", small, buf.String())
	}
}

// TestModelHeldIsNamedAndObservable pins the second unnamed refusal class: the
// entry is busy, has spare concurrency, and the budget holds — but its occupant
// runs a DIFFERENT model, and the lifecycle forbids swapping a runtime under a
// running generation. The refusal names itself `model_held` on the evidence
// line and the WaitHolds() read. Non-vacuous: without the naming the held
// job's WaitHold is absent.
func TestModelHeldIsNamedAndObservable(t *testing.T) {
	buf := withCapturedLog(t)
	// A registry where the occupant's persona resolves to a DIFFERENT model key
	// than the incoming coder's (the qc persona is bound to "other", the coder
	// to "model-b"), so entryHasRoom's same-model branch refuses the join.
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
			"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"vision":true,"max_concurrent_jobs":3,"kv_budget_tokens":768000,"default_route_context":256000},
			"other":{"id":"other","path":"/m2","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"vision":true,"max_concurrent_jobs":3,"kv_budget_tokens":768000,"default_route_context":256000}}}`,
		"cards.json": budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":1,"max_context":512000},
			{"persona":"otherguy","capabilities":["llm.chat","llm.vision"],"model":"other","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":1}
		]}`,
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
	store := newTempStore(t, "mismatch-named")
	q := newFromStore(reg, store, Options{Clock: clk, P1Turns: true,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &budgetSeam{
		busy:      map[string]bool{entry: false},
		load:      map[string]int{entry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}

	// An occupant on a DIFFERENT model runs (otherguy → "other").
	occ := admitQueued(t, q, "svc:occ", "otherguy", 1)
	if _, err := q.markRunning(occ, entry); err != nil {
		t.Fatalf("markRunning occ: %v", err)
	}
	setOccupant(t, q, seam, occ)

	// A model-b P1 coder queues. The entry has spare concurrency (load 1 < cap
	// 3) but the occupant's model differs: entryHasRoom refuses the join
	// (finding 6: no swap under a running generation).
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	_, _ = dispatchBudget(t, q, seam)

	// ON-DEMAND read: the refusal must NAME itself AND carry the facts the
	// gate read at that second — the occupant job id, its model, the incoming
	// model (the mismatch facts; operator 2026-12-07: the operator asked to
	// know what was on the slots at the refusal second).
	holds := q.WaitHolds()
	w, ok := holds[coder]
	if !ok {
		t.Fatalf("WaitHolds() has no entry for the held coder %s (got %v) — the model-mismatch refusal must name WHY the job waits", coder, holds)
	}
	if w.Reason != string(ModelHeld) {
		t.Fatalf("WaitHolds()[%s].Reason = %q, want %q — the model-mismatch refusal must name WHY the job waits", coder, w.Reason, ModelHeld)
	}
	if w.Facts == "" {
		t.Fatalf("WaitHolds()[%s].Facts is empty — a model-mismatch hold must carry the occupant model and the incoming model the gate read", coder)
	}
	if !strings.Contains(w.Facts, "occmodel=other") || !strings.Contains(w.Facts, "incoming=model-b") {
		t.Fatalf("WaitHolds()[%s].Facts = %q — must name the occupant's model and the incoming model (the mismatch)", coder, w.Facts)
	}

	// LOG read: the dispatch_hold evidence line must carry the named reason
	// AND the facts.
	found := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "dispatch_hold job="+coder+" ") {
			if !strings.Contains(line, "reason=model_held") {
				t.Fatalf("dispatch_hold line does not name the refusal: %s", line)
			}
			if !strings.Contains(line, "occmodel=other") || !strings.Contains(line, "incoming=model-b") {
				t.Fatalf("dispatch_hold line does not carry the model-mismatch facts: %s", line)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no dispatch_hold line for the held coder %s in:\n%s", coder, buf.String())
	}
}

// TestPlannerToolGapHoldNamesItself is the planner half of the 2026-12-07 class:
// the entry is FREE, a P1 coder conversation holds it with a live tool-gap grace
// (p1_turn_plan reason=tool_gap winner= empty), and a second P1 coder queues.
// The planner refuses the joiner's rotation; the refusal must NAME itself
// `canary_followup_deferred` on the evidence line and the WaitHolds() read —
// before the fix the planner's refusal never reached the hold record at all.
func TestPlannerToolGapHoldNamesItself(t *testing.T) {
	buf := withCapturedLog(t)
	q, seam, _ := coderGraceHarness(t, "planner-toolgap-named")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The 512K coder conversation accepts, then its turn ends with a tool call
	// (the tool-gap grace opens; its next generation's room is reserved).
	big := admitSess(t, q, "svc:big", "big", "ses-big", 1)
	if _, err := q.markRunning(big, entry); err != nil {
		t.Fatalf("markRunning big: %v", err)
	}
	if _, err := q.CompleteWith(big, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith big: %v", err)
	}
	seam.load[entry] = 0
	seam.occupant[entry] = ""
	seam.occupants[entry] = nil

	// A P1 256K coder queues — the planner-refused joiner (the entry is FREE,
	// so the planner runs and refuses it for the tool gap).
	small := admitSess(t, q, "svc:small", "qc", "ses-small", 1)

	// One dispatch pass: the planner holds the entry for the tool gap.
	id, out := dispatchBudget(t, q, seam)
	if out == OfferAccepted && id == small {
		t.Fatalf("the planner-refused coder %s dispatched — it must wait for the tool gap", small)
	}
	if got := status(t, q, small); got != StatusQueued {
		t.Fatalf("the planner-refused coder = %v, want queued", got)
	}

	// ON-DEMAND read: the planner's refusal must NAME itself.
	holds := q.WaitHolds()
	w, ok := holds[small]
	if !ok {
		t.Fatalf("WaitHolds() has no entry for the planner-refused coder %s (got %v) — the planner's refusal must name WHY the job waits", small, holds)
	}
	if w.Reason != string(CanaryFollowupDeferred) {
		t.Fatalf("WaitHolds()[%s].Reason = %q, want %q — the planner's tool-gap refusal must name WHY the job waits", small, w.Reason, CanaryFollowupDeferred)
	}

	// LOG read: the dispatch_hold evidence line must carry the named reason.
	found := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "dispatch_hold job="+small+" ") {
			if !strings.Contains(line, "reason=canary_followup_deferred") {
				t.Fatalf("dispatch_hold line does not name the refusal: %s", line)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no dispatch_hold line for the planner-refused coder %s in:\n%s", small, buf.String())
	}
}
