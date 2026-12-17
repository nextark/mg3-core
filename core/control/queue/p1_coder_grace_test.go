package queue

// The card-1 coder-lane starvation (operator 2026-12-06, watched live): the P1
// Persona-A QC jobs and the 512K coder conversation share one entry. The QC jobs
// are sessionless P1; the coder is a session-bearing P1 with a 512K ceiling.
// Two defects let the coder starve:
//
//  1. chooseP1 ordered candidates by AGE only, so a QC job that queued in the
//     same instant as the coder's follow-up could win the rotation over it
//     (the coder's own work lost to sessionless work).
//  2. the parallel-admission path (capacityRoom -> budgetRoom) charged only the
//     incoming job, never the protected owner's NEXT generation: a QC job could
//     fill the KV room the coder's follow-up needed while the coder's tool-gap
//     grace was live.
//
// Operator ruling 2026-12-06: "a 512k p1 is always higher prio than 256k p1 and
// coder is always higher p than anything" and "Make the existing P1 grace reserve
// one slot and the turn owner's KV budget between tool calls. On the card-1, a 512K
// coder should leave room for one 256K QC job. A second QC job must wait during
// grace because it would block the coder's next generation."
//
// These tests run through normal dispatch: a 512K coder generation finishes with
// a tool call while one 256K QC job is running; a second QC job and the coder's
// follow-up are queued. The follow-up must start immediately alongside the first
// QC job, and the second QC job must wait.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// coderGraceRegistry: the operator's card-1 shape — one model (model-b: context
// 512000, capacity 3, kv_budget 768000), a 512K coder persona ("big",
// max_context 512000) and a 256K QC persona ("qc", max_context 256000).
func coderGraceRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000}}}`,
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":512000},
			{"persona":"qc","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":256000}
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
	return reg
}

// coderGraceHarness: one entry over the coder/grace registry with P1 turns on.
func coderGraceHarness(t *testing.T, storeName string) (*Queue, *budgetSeam, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := coderGraceRegistry(t)
	store := newTempStore(t, storeName)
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
	return q, seam, clk
}

// setOccupant records a live occupant on the seam (the accept's mark).
func setOccupant(t *testing.T, q *Queue, seam *budgetSeam, id string) {
	t.Helper()
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam.busy[entry] = true
	seam.load[entry]++
	seam.occupant[entry] = id
	seam.occupants[entry] = append(seam.occupants[entry], id)
}

// TestReservationHoldsASecondQCWhileGraceIsLive isolates the reservation: the
// coder's generation ends with a tool call (its tool-gap grace opens, its next
// generation's room reserved), one 256K QC job runs, and NO coder follow-up is
// queued yet. A SECOND QC job is the only queued candidate — it would otherwise
// be picked and admitted (256K live + 256K = 512K <= 768K). The reservation must
// hold it: 256K live + 256K incoming + 512K reserved = 1M > 768K. This is the
// scenario where the reservation is the ONLY thing holding the second QC job
// (the planner has no follow-up to protect, so its tool_gap hold does not apply).
// Non-vacuous: with the reservation removed the second QC job is admitted.
func TestReservationHoldsASecondQCWhileGraceIsLive(t *testing.T) {
	t.Parallel()
	q, seam, _ := coderGraceHarness(t, "coder-grace-reservation")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The coder's generation (512K) ends with a tool call: grace opens, its next
	// generation's room (512K) is reserved.
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)
	if _, err := q.markRunning(coder, entry); err != nil {
		t.Fatalf("markRunning coder: %v", err)
	}
	setOccupant(t, q, seam, coder)
	if _, err := q.CompleteWith(coder, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith coder: %v", err)
	}
	// The done coder is not a live occupant; only its reservation stands.
	seam.load[entry] = 0
	seam.occupant[entry] = ""
	seam.occupants[entry] = nil

	// One 256K QC job runs (sessionless P1).
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A second QC job is the only queued candidate. Without the reservation it
	// would be admitted (512K <= 768K); the reservation holds it.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the second QC job during the coder's grace = accepted, want held (the reservation keeps the coder's next generation's room free)")
	}
	if got := status(t, q, qc2); got != StatusQueued {
		t.Fatalf("the second QC job = %v, want queued", got)
	}
}

// TestCoderFollowupBeatsSessionlessQCInPick is the operator's acceptance case
// for the ORDERING rule: a 512K coder's follow-up and a sessionless 256K QC job
// are both eligible in the same pass. The follow-up (a coder, larger ceiling)
// must be the pick — it outranks the sessionless QC job. (The reservation's
// separate job is pinned by TestReservationHoldsASecondQCWhileGraceIsLive.)
func TestCoderFollowupBeatsSessionlessQCInPick(t *testing.T) {
	t.Parallel()
	q, seam, _ := coderGraceHarness(t, "coder-grace-followup")

	// The coder's generation ends with a tool call (grace opens).
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	if _, err := q.markRunning(coder, entry); err != nil {
		t.Fatalf("markRunning coder: %v", err)
	}
	setOccupant(t, q, seam, coder)
	if _, err := q.CompleteWith(coder, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith coder: %v", err)
	}
	seam.load[entry] = 0
	seam.occupant[entry] = ""
	seam.occupants[entry] = nil

	// One QC job runs, then the coder's follow-up and a QC job queue together.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)
	followup := admitSess(t, q, "svc:coder2", "big", "ses-coder", 1)
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)

	// The follow-up must be the pick (a coder outranks a sessionless QC job).
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != followup {
		t.Fatalf("dispatch = (%q, %v), want the coder's follow-up %q — a 512K coder outranks a sessionless 256K QC job", id, out, followup)
	}
	if got := status(t, q, qc2); got != StatusQueued {
		t.Fatalf("the second QC job = %v, want queued", got)
	}
}

// TestLargerContextCoderOutranksSmallerQCInRotation pins the ordering rule
// directly through dispatch: with the entry free and one 512K coder follow-up and
// one 256K QC job queued in the same second, the coder is picked (a larger
// context ceiling outranks a smaller one; age never breaks a standing tie).
func TestLargerContextCoderOutranksSmallerQCInRotation(t *testing.T) {
	t.Parallel()
	q, seam, _ := coderGraceHarness(t, "coder-grace-order")

	// The QC job queues FIRST (older), then the coder's follow-up. Age alone
	// would pick the QC job; the coder's larger ceiling must win.
	qc := admitQueued(t, q, "svc:qc", "qc", 1)
	followup := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != followup {
		t.Fatalf("dispatch = (%q, %v), want the 512K coder %q over the older 256K QC %q — a larger context ceiling outranks a smaller one", id, out, followup, qc)
	}
}

// TestReservationReleasesWhenGraceLapses: the reservation stands only while the
// owner's grace is live. After the grace lapses without a follow-up, a 2nd QC job
// may take the room (the coder's turn is over; nothing is protected).
func TestReservationReleasesWhenGraceLapses(t *testing.T) {
	t.Parallel()
	q, seam, clk := coderGraceHarness(t, "coder-grace-lapse")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The coder's generation ends with a tool call (grace opens, reserve stamped).
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)
	if _, err := q.markRunning(coder, entry); err != nil {
		t.Fatalf("markRunning coder: %v", err)
	}
	setOccupant(t, q, seam, coder)
	if _, err := q.CompleteWith(coder, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith coder: %v", err)
	}
	seam.load[entry] = 0
	seam.occupant[entry] = ""
	seam.occupants[entry] = nil

	// One QC job runs (256K). The coder's grace is live but its turn ended.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// Let the coder's tool-gap grace lapse (20 s + margin).
	clk.Advance(25 * time.Second)

	// With the grace gone, a 2nd QC job may join: 256K live + 256K = 512K <=
	// 768K, and no reservation stands.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the 2nd QC job after the grace lapsed = %v, want accepted (the reservation is released)", out)
	}
	if got := status(t, q, qc2); got != StatusRunning {
		t.Fatalf("the 2nd QC job = %v, want running", got)
	}
}
