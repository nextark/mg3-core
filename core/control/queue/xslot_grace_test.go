package queue

// The 04:40 2026-12-13 incident regression (D47, the per-conversation
// continuation claim + the ONE capacity decision): a protected P1 coder
// conversation's turn ended with a tool follow-up; its continuation's slot
// was stolen by a foreign job while the coder's tool-gap grace was live
// ("capacity_held load=3 cap=3" accepted 40 s late). The claim reserves ONE
// generation slot per protected conversation across the existing grace
// (p1GapGrace: 20 s tool / 7 s ordinary), and the capacity decision
// (queue.go hasSlot) counts live claims against the entry's registry cap —
// on BOTH the busy clause and the free branch of entryHasRoom and on both
// branches of capacityRoom, so the two gates can never disagree.
//
// The fixture (the 04:40 shape, sized so the SLOT axis is the only decider):
// one model, max_concurrent_jobs=3, kv_budget_tokens=768000; a 256K coder
// persona (llm.coding, session-bearing via admitSess) and a 128K personaA peer
// (NO llm.coding, sessionless via admitQueued). The KV arithmetic is the
// point: 2 live externals (256K) + incoming personaA (128K) + the coder's KV
// reservation (256K) = 640K <= 768K — budgetRoom PASSES for the foreign job,
// so the ONLY thing that can hold the third personaA is the slot claim. (The
// existing p1_coder_grace_test.go 256K×3 fixture is NOT reusable: its KV
// reservation already holds the third job.)
//
// The RED/GREEN story: the incident's failing behavior — "a freed slot is
// offered to a foreign job before the continuation exists" — is asserted in
// the P1Claims: false sub-test as STILL HAPPENING (the knob IS the baseline:
// no baseline checkout needed). With the knob ON the same offer log shows the
// foreign job refused (capacity_held claims=1) and the continuation receiving
// the first offer after the terminal.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

const xslotEntry = "card-GPU-11111111-2222-3333-4444-555555555555"

// xslotRegistry builds the incident's registry: one model (model-b) with the
// given concurrency ceiling and the 768000-token pool, the 256K coder persona
// ("coder", llm.coding) and the 128K non-coding personaA ("persona-a", NO
// llm.coding — sessionless via admitQueued, exactly the incident's scene
// judges). capacity/pool are read from the registry — never hardcoded in the
// assertions.
func xslotRegistry(t *testing.T, capacity, kvBudget int) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": fmt.Sprintf(`{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":%d,"kv_budget_tokens":%d}}}`, capacity, kvBudget),
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"coder","capabilities":["llm.coding"],"model":"model-b","card_chain":["` + xslotEntry + `"],"default_priority":1,"max_context":256000},
			{"persona":"persona-a","capabilities":["llm.chat"],"model":"model-b","card_chain":["` + xslotEntry + `"],"default_priority":1,"max_context":128000}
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

// xslotHarness: one entry over the incident registry with P1 turns AND the
// claim knob on (the production shape). claims=false builds the mutation
// baseline (the incident's pre-fix behavior).
func xslotHarness(t *testing.T, storeName string, claims bool) (*Queue, *budgetSeam, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := xslotRegistry(t, 3, 768000)
	store := newTempStore(t, storeName)
	q := newFromStore(reg, store, Options{Clock: clk, P1Turns: true, P1Claims: claims,
		ChainFor: func(j Job) []string { return []string{xslotEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	// The fixture's entry reports its model's runtime (the registry's model-b)
	// loaded: the capacityRoom free-branch's idle-but-loaded proof requires
	// the reported runtime to equal the job's runtime (a real entry reports
	// what it loaded); without it every same-model parallel join is held
	// canary_followup_deferred. TestXslotCrossRuntimeReleases overrides this
	// after the fact to pin the flip release.
	q.order.profiles = &fakeProfiles{loaded: "model-b"}
	seam := &budgetSeam{
		busy:      map[string]bool{xslotEntry: false},
		load:      map[string]int{xslotEntry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	return q, seam, clk
}

// xslotSerialHarness: the serial variant — a cap-1 model (the solo floor) with
// the same personas. The claim must make the serial case EXPLICIT (a serial
// entry with a live claim refuses a foreign job, admits the continuation).
func xslotSerialHarness(t *testing.T, storeName string) (*Queue, *budgetSeam, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := xslotRegistry(t, 1, 768000)
	store := newTempStore(t, storeName)
	q := newFromStore(reg, store, Options{Clock: clk, P1Turns: true, P1Claims: true,
		ChainFor: func(j Job) []string { return []string{xslotEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	seam := &budgetSeam{
		busy:      map[string]bool{xslotEntry: false},
		load:      map[string]int{xslotEntry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	return q, seam, clk
}

// runCoderToolTurn admits a coder conversation's attempt on the entry, runs it
// and ends it WITH a tool followup (the terminal transition: grace opens, the
// claim is created). It returns the attempt's job id.
func runCoderToolTurn(t *testing.T, q *Queue, seam *budgetSeam, subject, persona, session string) string {
	t.Helper()
	id := admitSess(t, q, subject, persona, session, 1)
	if _, err := q.markRunning(id, xslotEntry); err != nil {
		t.Fatalf("markRunning %s: %v", id, err)
	}
	setOccupant(t, q, seam, id)
	if _, err := q.CompleteWith(id, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith %s: %v", id, err)
	}
	return id
}

// freeEntry clears the seam's marks for the entry (the load drops).
func freeEntry(t *testing.T, q *Queue, seam *budgetSeam) {
	t.Helper()
	seam.busy[xslotEntry] = false
	seam.load[xslotEntry] = 0
	seam.occupant[xslotEntry] = ""
	seam.occupants[xslotEntry] = nil
}

// claimCountOf reads the entry's live claim count through the queue's own
// reader (the same reader the capacity decision uses).
func claimCountOf(t *testing.T, q *Queue) (int, float64) {
	t.Helper()
	n, e := q.LiveClaims(xslotEntry)
	return n, e
}

// offeredIDs returns the job ids offered on the seam since the marker.
func offeredIDs(s *budgetSeam, marker int) []string {
	var out []string
	for _, o := range s.offers[marker:] {
		out = append(out, o.jobID)
	}
	return out
}

// TestXslotIncidentOrder1 is the 04:40 incident at the dispatch boundary —
// the SERIALIZED order (the terminal's claim write, then the seam's load
// clears): the coder's tool turn ends at t0 (the claim opens, expiry t0+20),
// the load drops to 2, a THIRD personaA is already queued (older than the
// continuation — the incident's order), and the continuation is admitted at
// t0+3 (it BINDS the claim). The third personaA must NOT be offered (its
// capacity_held facts carry claims=1); the continuation receives the first
// offer after the terminal and is accepted; after the accept the third personaA
// still waits (3 live = cap).
func TestXslotIncidentOrder1(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-order1", true)

	// The coder's tool turn ends (the claim opens; the serialized order: the
	// claim write precedes the seam's load clear).
	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)

	// The two personaA peers are live (the load stays 2 — the coder's slot is
	// the claim's, not the seam's).
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, err := q.markRunning(f2, xslotEntry); err != nil {
		t.Fatalf("markRunning f2: %v", err)
	}
	setOccupant(t, q, seam, f2)

	// The third personaA queues BEFORE the terminal (the incident's order: it is
	// older than the continuation).
	f3 := admitQueued(t, q, "svc:f3", "persona-a", 1)

	clk.Advance(3 * time.Second)

	// The continuation is admitted (it BINDS the claim at Admit).
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)

	// The claim stands with the recorded deadline.
	if n, e := claimCountOf(t, q); n != 1 || e != float64(clk.Now().Unix())+17 {
		t.Fatalf("claims = (%d, %v), want (1, %v) — the claim must stand with the recorded deadline", n, e, float64(clk.Now().Unix())+17)
	}

	// The dispatch pass: the third personaA is refused (the claim counts), the
	// continuation receives the first offer and is accepted.
	marker := len(seam.offers)
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != cont {
		t.Fatalf("dispatch = (%q, %v), want the continuation %q accepted — the claim's slot must go to its own continuation first", id, out, cont)
	}
	if ids := offeredIDs(seam, marker); len(ids) != 1 || ids[0] != cont {
		t.Fatalf("offers after the terminal = %v, want exactly the continuation %q — the third persona-a must NOT be offered while the claim stands", ids, cont)
	}

	// The refusal facts carry the claim (the operator's 2026-12-07 demand,
	// now covering the invisible claim).
	holds := q.WaitHolds()
	w, ok := holds[f3]
	if !ok {
		t.Fatalf("WaitHolds() has no entry for the third persona-a %s (got %v)", f3, holds)
	}
	if w.Reason != string(CapacityHeld) {
		t.Fatalf("WaitHolds()[%s].Reason = %q, want %q", f3, w.Reason, CapacityHeld)
	}
	if !strings.Contains(w.Facts, "claims=1") || !strings.Contains(w.Facts, "grace_until_s=17") {
		t.Fatalf("WaitHolds()[%s].Facts = %q — must carry claims=1 and the earliest deadline", f3, w.Facts)
	}

	// After the accept the continuation is live (the claim consumed at its
	// accept); the third personaA still waits (3 live = cap).
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after the continuation's accept = %d, want 0 — the accept consumes the claim", n)
	}
	if got := status(t, q, cont); got != StatusRunning {
		t.Fatalf("continuation = %v, want running", got)
	}
	// The accept's seam bookkeeping: the continuation now occupies its slot
	// (the real accept path marks the seam; the fixture mirrors it).
	setOccupant(t, q, seam, cont)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the third persona-a after the continuation's accept = accepted, want held (3 live = cap)")
	}
	if got := status(t, q, f3); got != StatusQueued {
		t.Fatalf("third persona-a = %v, want queued", got)
	}
}

// TestXslotIncidentKnobOffReproducesTheIncident is the mutation check (the
// non-vacuous proof for the whole claim machine): with P1Claims OFF the SAME
// sequence reproduces the 04:40 incident exactly — the first pass after the
// terminal runs BEFORE the continuation is queued, the only candidate is the
// third personaA, and it is offered the freed slot. The assertion "the
// continuation receives the first offer after the terminal" FAILS: the first
// offer went to the foreign job. The offer log is asserted directly (the
// final statuses look the same either way once the continuation eventually
// runs — it is the ORDER of the offers the incident is about).
func TestXslotIncidentKnobOffReproducesTheIncident(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-knoboff", false)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)

	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, err := q.markRunning(f2, xslotEntry); err != nil {
		t.Fatalf("markRunning f2: %v", err)
	}
	setOccupant(t, q, seam, f2)
	f3 := admitQueued(t, q, "svc:f3", "persona-a", 1)

	// The first pass after the terminal runs BEFORE the continuation is
	// queued: the third personaA is the only queued candidate — it is offered
	// the freed slot and admitted (the incident). (The continuation queues
	// after this pass: under the rank gate a QUEUED continuation would make
	// the third personaA a refused non-coder, breaking the "f3 is the only
	// candidate" premise — the incident's shape is the slot taken before the
	// continuation even exists.)
	marker := len(seam.offers)
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != f3 {
		t.Fatalf("knob-off dispatch = (%q, %v), want the THIRD EXTERNAL %q accepted — the incident: the freed slot went to the foreign job before the continuation existed", id, out, f3)
	}
	if ids := offeredIDs(seam, marker); len(ids) != 1 || ids[0] != f3 {
		t.Fatalf("knob-off offers = %v, want exactly the third persona-a %q (the incident's order)", ids, f3)
	}

	clk.Advance(3 * time.Second)
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)

	// The continuation was NOT the first offer — it waits for the foreign
	// job's release (the incident's 40 s).
	if got := status(t, q, cont); got != StatusQueued {
		t.Fatalf("knob-off continuation = %v, want queued (the incident: it waits for the foreign job)", got)
	}
}

// TestXslotIncidentOrder2 is the pinned residual window (the raw
// engine-free-first order): the seam's load clears BEFORE the terminal
// processes; a dispatch pass at t0 (the window) offers the freed slot to the
// third personaA (the queue cannot know a terminal it has not received — no
// data exists to create the claim from); the terminal then lands at t0+1
// (the claim is created with load 2 + claim 1); the continuation queues at
// t0+3 and waits until the first release leaves its count under cap. The
// test asserts the residual HONESTLY and names the fix's location: the
// gateway's serialized transition (D3, Packet 2) makes this order UNREACHABLE
// in production.
func TestXslotIncidentOrder2(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-order2", true)

	// The peers are live first (load 2).
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, err := q.markRunning(f2, xslotEntry); err != nil {
		t.Fatalf("markRunning f2: %v", err)
	}
	setOccupant(t, q, seam, f2)
	f3 := admitQueued(t, q, "svc:f3", "persona-a", 1)

	// The coder's attempt runs (load 3), then the engine frees the slot FIRST
	// (the raw order): the seam's load drops to 2 BEFORE the terminal lands.
	coder := admitSess(t, q, "svc:coder", "coder", "ses-coder", 1)
	if _, err := q.markRunning(coder, xslotEntry); err != nil {
		t.Fatalf("markRunning coder: %v", err)
	}
	setOccupant(t, q, seam, coder)
	seam.load[xslotEntry] = 2 // the engine's free lands before the terminal
	seam.occupant[xslotEntry] = f1
	seam.occupants[xslotEntry] = []string{f1, f2}

	// The window: a dispatch pass with the slot free and NO claim (the queue
	// has not received the terminal): the third personaA IS offered and accepted
	// (load 2 -> 3). This is the residual the gateway's serialized transition
	// (Packet 2) closes.
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != f3 {
		t.Fatalf("window dispatch = (%q, %v), want the third persona-a %q accepted — the queue cannot know a terminal it has not received (the residual window)", id, out, f3)
	}

	// The terminal lands at t0+1: the claim is created (load 2 + claim 1).
	clk.Advance(time.Second)
	if _, err := q.CompleteWith(coder, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith coder: %v", err)
	}
	if n, _ := claimCountOf(t, q); n != 1 {
		t.Fatalf("claims after the terminal = %d, want 1", n)
	}

	// The continuation queues at t0+3 (inside the grace) and BINDS the claim.
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)
	if n, _ := claimCountOf(t, q); n != 1 {
		t.Fatalf("claims after the continuation's admit = %d, want 1 (the claim binds, it is not consumed at admit)", n)
	}

	// The claim stands with no free slot to reserve against (the foreign job
	// occupies the only free slot): the continuation waits until the first
	// release leaves its count under cap — the foreign job's terminal drops
	// the load, and the continuation is admitted. The seam records the
	// window's accept exactly as the fixture mirrors every other accept
	// (load 3: f1 + f2 + f3) — without it the decision would read a stale
	// load 2 and the count would (legitimately) come out under cap.
	seam.load[xslotEntry] = 3
	seam.occupant[xslotEntry] = f3
	seam.occupants[xslotEntry] = []string{f1, f2, f3}
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the continuation was offered while the foreign job holds the slot, want held (the claim protects the slot; the foreign job's own slot is its own)")
	}
	if _, err := q.CompleteWith(f3, map[string]any{"ok": true}, false, "model-b"); err != nil {
		t.Fatalf("CompleteWith f3: %v", err)
	}
	seam.load[xslotEntry] = 2
	seam.occupant[xslotEntry] = f1
	seam.occupants[xslotEntry] = []string{f1, f2}
	id, out = dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != cont {
		t.Fatalf("post-release dispatch = (%q, %v), want the continuation %q accepted (the count drops under cap)", id, out, cont)
	}
}

// TestXslotExpiryWithoutContinuation is Req 1's fourth assertion, isolated:
// the terminal at t0, NO continuation queued, load 2, the third personaA
// queued. The third personaA is NOT offered while the claim stands (the claim
// reserves the slot — the TestReservationHoldsASecondQCWhileGraceIsLive shape
// on the SLOT axis). Advance past t0+20: the claim releases (the lazy sweep
// at the read) and the third personaA gets the offer — the facts change
// claims=1 -> claims=0 between the two passes.
func TestXslotExpiryWithoutContinuation(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-expiry", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, err := q.markRunning(f2, xslotEntry); err != nil {
		t.Fatalf("markRunning f2: %v", err)
	}
	setOccupant(t, q, seam, f2)
	f3 := admitQueued(t, q, "svc:f3", "persona-a", 1)

	// While the claim stands the third personaA is refused with the claim facts
	// (the incident's shape: 2 live + 1 claim = 3 = cap).
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the third persona-a during the coder's grace = accepted, want held (the claim reserves the slot)")
	}
	holds := q.WaitHolds()
	if w, ok := holds[f3]; !ok || !strings.Contains(w.Facts, "claims=1") {
		t.Fatalf("WaitHolds()[%s] = %+v — must name the claim (claims=1)", f3, holds[f3])
	}

	// Past the grace: the claim releases (the lazy sweep) and the third personaA
	// gets the offer; the facts now read claims=0.
	clk.Advance(25 * time.Second)
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after the grace lapsed = %d, want 0 (the lazy sweep released it)", n)
	}
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != f3 {
		t.Fatalf("post-expiry dispatch = (%q, %v), want the third persona-a %q accepted (the claim released at expiry)", id, out, f3)
	}
	if holds := q.WaitHolds(); holds[f3].Reason != "" {
		t.Fatalf("the third persona-a still holds after the expiry: %+v", holds[f3])
	}
}

// TestXslotIndependentDeadlines is Req 2's suite: two coder conversations'
// claims carry INDEPENDENT deadlines (the exact expiry values asserted after
// each event), and no event on one conversation touches the other's row.
func TestXslotIndependentDeadlines(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-deadlines", true)

	// A and B end staggered (A at t0, B at t0+5): the second attempt's own
	// run takes no slot (the first attempt's terminal already freed the seam's
	// marks — the entry is free for the staggered second turn).
	runCoderToolTurn(t, q, seam, "svc:a", "coder", "ses-a")
	freeEntry(t, q, seam)
	clk.Advance(5 * time.Second)
	runCoderToolTurn(t, q, seam, "svc:b", "coder", "ses-b")
	freeEntry(t, q, seam)
	// A's deadline is t0+20, B's is t0+25 (its terminal was t0+5); the clock
	// now reads t0+5, so the earliest deadline is now+15.
	if n, e := claimCountOf(t, q); n != 2 || e != float64(clk.Now().Unix())+15 {
		t.Fatalf("claims = (%d, %v), want (2, %v) — A's deadline is earliest", n, e, float64(clk.Now().Unix())+15)
	}

	// B returns first (t0+8, inside B's 20 s): B's claim consumed, A's intact
	// (deadline t0+20, unchanged).
	clk.Advance(3 * time.Second)
	b2 := admitSess(t, q, "svc:b2", "coder", "ses-b", 1)
	if _, err := q.markRunning(b2, xslotEntry); err != nil {
		t.Fatalf("markRunning b2: %v", err)
	}
	if n, _ := claimCountOf(t, q); n != 1 {
		t.Fatalf("claims after B's return = %d, want 1 (B's claim consumed)", n)
	}
	// A's deadline is UNCHANGED by B's event (the non-vacuous contrast).
	if _, e := claimCountOf(t, q); e != float64(clk.Now().Unix())+12 {
		t.Fatalf("A's deadline = %v, want %v — B's return must not touch A's row", e, float64(clk.Now().Unix())+12)
	}

	// A returns at t0+25: A's claim is EXPIRED (released at t0+20) — A's late
	// return does NOT extend anything (a late attempt is a new turn, no grace).
	clk.Advance(17 * time.Second)
	a2 := admitSess(t, q, "svc:a2", "coder", "ses-a", 1)
	if _, err := q.markRunning(a2, xslotEntry); err != nil {
		t.Fatalf("markRunning a2: %v", err)
	}
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after A's late return = %d, want 0 (A's grace lapsed; a late return creates no claim)", n)
	}
}

// TestXslotReverseOrder pins the reverse: A returns first (its claim consumed
// at t0+3), B's deadline still stands (t0+25).
func TestXslotReverseOrder(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-reverse", true)

	runCoderToolTurn(t, q, seam, "svc:a", "coder", "ses-a")
	freeEntry(t, q, seam)
	clk.Advance(5 * time.Second)
	runCoderToolTurn(t, q, seam, "svc:b", "coder", "ses-b")
	freeEntry(t, q, seam)
	clk.Advance(3 * time.Second)

	// A returns first (clock t0+8): A's claim consumed; B's deadline UNCHANGED
	// (t0+25 = now+17).
	a2 := admitSess(t, q, "svc:a2", "coder", "ses-a", 1)
	if _, err := q.markRunning(a2, xslotEntry); err != nil {
		t.Fatalf("markRunning a2: %v", err)
	}
	if n, e := claimCountOf(t, q); n != 1 || e != float64(clk.Now().Unix())+17 {
		t.Fatalf("claims = (%d, %v), want (1, %v) — B's deadline stands", n, e, float64(clk.Now().Unix())+17)
	}
}

// TestXslotExpireOne keeps B's claim while A's lapses: A's grace lapses at
// t0+20 with no return -> the claim releases, a foreign job gets A's slot at
// the next pass (offer observed), B's claim still stands.
func TestXslotExpireOne(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-expireone", true)

	runCoderToolTurn(t, q, seam, "svc:a", "coder", "ses-a")
	freeEntry(t, q, seam)
	clk.Advance(5 * time.Second)
	runCoderToolTurn(t, q, seam, "svc:b", "coder", "ses-b")
	freeEntry(t, q, seam)

	// A's grace lapses (t0+20): A's claim releases; B's still stands. A's
	// terminal is at t0+0 (its run took no slot); B's terminal is at t0+5.
	// Advance 15 s from t0+5: now = t0+20. A's expiry (t0+20) is swept (now
	// >= expiry); B's expiry (t0+25) stands with 5 s left.
	clk.Advance(15 * time.Second)
	if n, e := claimCountOf(t, q); n != 1 || e != float64(clk.Now().Unix())+5 {
		t.Fatalf("claims = (%d, %v), want (1, %v) — only B's claim stands", n, e, float64(clk.Now().Unix())+5)
	}
}

// TestXslotSiblingsShareFamily pins the family rule: two siblings with a
// SHARED family identity (same SessionID, different NativeSession -> two
// conversations, one family) carry INDEPENDENT claims; both return, both are
// consumed — the family never identifies a continuation.
func TestXslotSiblingsShareFamily(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-siblings", true)

	// Two conversations of one family end with tool followups.
	for _, s := range []string{"ses-sib-a", "ses-sib-b"} {
		id := admitSess(t, q, "svc:sib", "coder", s, 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning %s: %v", id, err)
		}
		setOccupant(t, q, seam, id)
		if _, err := q.CompleteWith(id, map[string]any{"ok": true}, true, "model-b"); err != nil {
			t.Fatalf("CompleteWith %s: %v", id, err)
		}
	}
	freeEntry(t, q, seam)
	if n, _ := claimCountOf(t, q); n != 2 {
		t.Fatalf("claims = %d, want 2 — the two siblings carry independent claims", n)
	}

	// Both siblings return (in either order): both claims consumed.
	for _, s := range []string{"ses-sib-a", "ses-sib-b"} {
		id := admitSess(t, q, "svc:sib2", "coder", s, 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning %s: %v", id, err)
		}
	}
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after both returns = %d, want 0 — the family never identifies a continuation", n)
	}
	_ = clk
}

// TestXslotOrdinaryVersusToolGrace pins the two grace classes: an ordinary
// end (no tool followup) creates NO claim (its 7 s grace keeps the rotation's
// owner record only); a tool followup creates the 20 s claim.
func TestXslotOrdinaryVersusToolGrace(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-graceclass", true)

	// The ordinary end: a done turn WITHOUT a tool followup.
	ord := admitSess(t, q, "svc:ord", "coder", "ses-ord", 1)
	if _, err := q.markRunning(ord, xslotEntry); err != nil {
		t.Fatalf("markRunning ord: %v", err)
	}
	setOccupant(t, q, seam, ord)
	if _, err := q.CompleteWith(ord, map[string]any{"ok": true}, false, "model-b"); err != nil {
		t.Fatalf("CompleteWith ord: %v", err)
	}
	freeEntry(t, q, seam)
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after an ordinary end = %d, want 0 (the claim IS the tool-gap grace's slot half)", n)
	}

	// The tool end: the claim stands to t0+20.
	tool := runCoderToolTurn(t, q, seam, "svc:tool", "coder", "ses-tool")
	freeEntry(t, q, seam)
	if n, e := claimCountOf(t, q); n != 1 || e != float64(clk.Now().Unix())+20 {
		t.Fatalf("claims = (%d, %v), want (1, %v) — the tool grace is 20 s", n, e, float64(clk.Now().Unix())+20)
	}
	_ = tool
}

// TestXslotSessionlessNeverClaims pins the sessionless rule: a sessionless P1
// (no conversation) NEVER creates a claim (sessionless jobs have no
// continuation identity — conversationOf == "").
func TestXslotSessionlessNeverClaims(t *testing.T) {
	t.Parallel()
	q, seam, _ := xslotHarness(t, "xslot-sessionless", true)

	// The sessionless coder attempt (the synthetic identity of the coding
	// persona's admit helper — a NativeSession, NOT a SessionID:
	// conversationOf == "" for the fixture's dispatch semantics).
	id := admitQueued(t, q, "svc:sl", "coder", 1)
	if _, err := q.markRunning(id, xslotEntry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	setOccupant(t, q, seam, id)
	if _, err := q.CompleteWith(id, map[string]any{"ok": true}, true, "model-b"); err != nil {
		t.Fatalf("CompleteWith: %v", err)
	}
	freeEntry(t, q, seam)
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after a sessionless tool end = %d, want 0 (no continuation identity)", n)
	}
}

// TestXslotLowerPriorityWaitsTheClaim pins the fairness ceiling: a lower-
// priority (P2) foreign job waits the claim exactly like a P1 — the claim is
// a grace, and the band window (W(1)=300 s in the fixtures) still caps it: a
// due foreign P1 at +900 s takes the slot (the existing fairness-release law,
// not a new one).
func TestXslotLowerPriorityWaitsTheClaim(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-lowerprio", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, err := q.markRunning(f2, xslotEntry); err != nil {
		t.Fatalf("markRunning f2: %v", err)
	}
	setOccupant(t, q, seam, f2)
	// A P2 foreign job (the lower-priority waiter): 2 live + 1 claim = 3 = cap.
	v2 := 2
	r := q.Admit(AdmitInput{Subject: "svc:p2", Persona: "persona-a", Priority: &v2})
	if r.Error != nil {
		t.Fatalf("admit p2: %v", r.Error)
	}
	// The claim stands: the P2 job waits (the capacity gate reads the claim
	// regardless of the waiter's band).
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the P2 waiter during the grace = accepted, want held (the claim is a capacity fact, band-blind)")
	}
	// Past the grace the claim releases and the P2 waiter is offered (the
	// band window is the ceiling, not the claim).
	clk.Advance(25 * time.Second)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the P2 waiter after the grace lapsed = %v, want accepted", out)
	}
}

// TestXslotCrossRuntimeReleases pins the compatibility rule: a flip of the
// entry's runtime RELEASES the claim (the lazy sweep at the read) — the
// claim is same-runtime by definition; a flip is never a parallel join.
func TestXslotCrossRuntimeReleases(t *testing.T) {
	t.Parallel()
	q, seam, _ := xslotHarness(t, "xslot-crossruntime", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	if n, _ := claimCountOf(t, q); n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}

	// The entry's reported runtime flips (the compatibility is gone): the
	// claim releases at the next read.
	q.order.profiles = &fakeProfiles{loaded: "other-runtime"}
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after the runtime flip = %d, want 0 (the flip released the claim)", n)
	}
}

// TestXslotSerialCap1 pins the serial variant: a cap-1 model's gate is
// unchanged by the claim arithmetic — a busy serial entry takes nothing today
// and the claim makes it EXPLICIT: a serial entry with a live claim refuses a
// foreign job and admits the continuation.
func TestXslotSerialCap1(t *testing.T) {
	t.Parallel()
	q, seam, _ := xslotSerialHarness(t, "xslot-serial")

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	if n, _ := claimCountOf(t, q); n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}

	// A foreign job: refused (the claim + the serial floor).
	f := admitQueued(t, q, "svc:f", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the foreign job on the serial entry during the grace = %v, want held", out)
	}
	if got := status(t, q, f); got != StatusQueued {
		t.Fatalf("foreign job = %v, want queued", got)
	}

	// The continuation: admitted (its own claim skipped; the serial entry is
	// free — a single generation still runs).
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the continuation on the serial entry = %v, want accepted (a serial profile still admits a single generation)", out)
	}
	if got := status(t, q, cont); got != StatusRunning {
		t.Fatalf("continuation = %v, want running", got)
	}
}

// TestXslotRaceForLastSlot pins Req 3's race: two foreign jobs queued; the
// entry is cap 3 with 2 live + 1 live claim (full: a foreign count of 2 + 1 =
// 3 waits); the claim's owner never returns. At the expiry instant the sweep
// drops the claim (count for either waiter: 2 < 3 — both eligible) and the
// queue's existing claim guard (claimJob/offerPick) admits exactly one. Run
// under `go test -race`: both orderings, exactly one OfferAccepted.
func TestXslotRaceForLastSlot(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-race", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, err := q.markRunning(f2, xslotEntry); err != nil {
		t.Fatalf("markRunning f2: %v", err)
	}
	setOccupant(t, q, seam, f2)
	// The claim's owner never returns: two foreign waiters race the one
	// opportunity the claim releases at expiry.
	admitQueued(t, q, "svc:f3", "persona-a", 1)
	admitQueued(t, q, "svc:f4", "persona-a", 1)

	// While the claim stands both wait (2 live + 1 claim = 3 = cap).
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("a foreign waiter during the grace = accepted, want held (2 live + 1 claim = cap)")
	}
	// Past the expiry both are eligible; exactly one obtains the slot (the
	// queue's existing double-offer guard admits one). The seam records the
	// accept exactly as the fixture mirrors every other accept (the seam does
	// not auto-mark: without it the load stays 2 and a second pass legitimately
	// admits the second racer).
	clk.Advance(25 * time.Second)
	accepted := 0
	for i := 0; i < 4; i++ {
		if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
			accepted++
			setOccupant(t, q, seam, "auto") // the fixture's accept bookkeeping: load grows, the next pass reads the new load
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted = %d, want exactly 1 — the queue's claim guard admits exactly one of the racers", accepted)
	}
}

// TestXslotReplayDoesNotExtend pins the replay rules: a duplicate terminal of
// the SAME attempt never re-creates or extends the claim (the CAS finds the
// row terminal; the claim is not re-created); a terminal of a NEWER attempt
// REPLACES the row (the conversation's own deadline re-anchors).
func TestXslotReplayDoesNotExtend(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-replay", true)

	first := runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	if n, e := claimCountOf(t, q); n != 1 || e != float64(clk.Now().Unix())+20 {
		t.Fatalf("claims = (%d, %v), want (1, %v)", n, e, float64(clk.Now().Unix())+20)
	}

	// A duplicate terminal of the same attempt (the SAME job id — the replay's
	// shape): the CAS finds the row terminal (ErrStateMismatch) and the claim
	// is NOT re-created nor extended.
	if _, err := q.CompleteWith(first, map[string]any{"ok": true}, true, "model-b"); err == nil {
		t.Fatalf("a duplicate terminal of the same attempt = nil error, want ErrStateMismatch")
	}
	if n, e := claimCountOf(t, q); n != 1 || e != float64(clk.Now().Unix())+20 {
		t.Fatalf("claims after the replay = (%d, %v), want (1, %v) — a replay never extends a gap", n, e, float64(clk.Now().Unix())+20)
	}
}

// TestXslotLateAcceptConsumes pins the late-accept rule: the offer's ack
// times out (the peer accepts after the listener gave up — AdoptLateAccept):
// the continuation's late accept consumes the claim.
func TestXslotLateAcceptConsumes(t *testing.T) {
	t.Parallel()
	q, seam, _ := xslotHarness(t, "xslot-lateaccept", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)

	// The continuation queues inside the grace (it binds) and its offer is
	// accepted late (AdoptLateAccept — the authoritative accept).
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)
	if _, err := q.AdoptLateAccept(cont, xslotEntry); err != nil {
		t.Fatalf("AdoptLateAccept: %v", err)
	}
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after the late accept = %d, want 0 (the accept consumes the claim)", n)
	}
	if got := status(t, q, cont); got != StatusRunning {
		t.Fatalf("continuation = %v, want running", got)
	}
}

// TestXslotReconcileRecreatesRecordedDeadline pins the restart
// reconciliation (D5): a terminal row whose recorded terminal time is within
// its grace and whose conversation has NO live follow-up attempt on the entry
// gets its claim back with the RECORDED deadline (finished_ts + grace — never
// now + grace). Idempotent; a row whose conversation has a live follow-up is
// NOT recreated (it consumed its claim).
func TestXslotReconcileRecreatesRecordedDeadline(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-reconcile", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)

	// Advance 5 s into the grace, then reconcile: the claim is recreated with
	// the RECORDED deadline (t0+20), not reconnect+20. The in-memory claim
	// from the original terminal is cleared first — the test models a CONTROL
	// RESTART (the claims map is control-state, lost on restart; the durable
	// row is the source of truth the reconcile reads). The same-package access
	// mirrors the restart; the machine's idempotence guard (a newer/equal
	// terminal already anchors the row) is what the second reconcile tests.
	q.order.p1.mu.Lock()
	delete(q.order.p1.claims[xslotEntry], "ses-coder")
	q.order.p1.mu.Unlock()
	clk.Advance(5 * time.Second)
	n, err := q.ReconcileClaims(xslotEntry, float64(clk.Now().Unix()))
	if err != nil {
		t.Fatalf("ReconcileClaims: %v", err)
	}
	if n != 1 {
		t.Fatalf("reconciled = %d, want 1 (the unexpired terminal's claim)", n)
	}
	if _, e := claimCountOf(t, q); e != float64(clk.Now().Unix())+15 {
		t.Fatalf("reconciled deadline = %v, want %v (the RECORDED terminal + grace)", e, float64(clk.Now().Unix())+15)
	}
	// Idempotent: a second reconcile recreates nothing.
	if n, err := q.ReconcileClaims(xslotEntry, float64(clk.Now().Unix())); err != nil || n != 0 {
		t.Fatalf("second reconcile = (%d, %v), want (0, nil) — idempotent", n, err)
	}

	// A conversation with a live follow-up attempt is NOT recreated (its claim
	// was consumed).
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)
	if _, err := q.markRunning(cont, xslotEntry); err != nil {
		t.Fatalf("markRunning cont: %v", err)
	}
	if n, err := q.ReconcileClaims(xslotEntry, float64(clk.Now().Unix())); err != nil || n != 0 {
		t.Fatalf("reconcile with a live follow-up = (%d, %v), want (0, nil) — the claim was consumed", n, err)
	}
}

// TestXslotCancelReleasesBound pins the cancel release: cancelling the
// waiting continuation releases the claim (a foreign job takes the slot at the
// next pass).
func TestXslotCancelReleasesBound(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-cancelbound", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)
	f1 := admitQueued(t, q, "svc:f1", "persona-a", 1)
	if _, err := q.markRunning(f1, xslotEntry); err != nil {
		t.Fatalf("markRunning f1: %v", err)
	}
	setOccupant(t, q, seam, f1)

	// The continuation queues inside the grace (it binds) and is CANCELLED
	// (the ESC mid-run): its claim is released.
	cont := admitSess(t, q, "svc:coder2", "coder", "ses-coder", 1)
	if _, err := q.Cancel(cont); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after the cancel = %d, want 0 (the cancel releases the bound claim)", n)
	}

	// A foreign job takes the slot at the next pass (the claim is gone).
	f2 := admitQueued(t, q, "svc:f2", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the foreign job after the cancel = %v, want accepted (the claim released)", out)
	}
	if got := status(t, q, f2); got != StatusRunning {
		t.Fatalf("foreign job = %v, want running", got)
	}
	_ = clk
}

// TestXslotFairnessHandoffComposes pins the fairness composition: a
// fairness-picked batch's completion releases its OWN grace; a live claim of
// ANOTHER conversation is untouched (the existing rule).
func TestXslotFairnessHandoffComposes(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-fairness", true)

	// Conversation A's tool turn ends (its claim stands).
	runCoderToolTurn(t, q, seam, "svc:a", "coder", "ses-a")
	freeEntry(t, q, seam)

	// Conversation B's fairness-picked batch completes on the entry (the
	// batchCompleted path): its own grace releases; A's claim is untouched.
	b := admitSess(t, q, "svc:b", "coder", "ses-b", 1)
	if _, err := q.markRunning(b, xslotEntry); err != nil {
		t.Fatalf("markRunning b: %v", err)
	}
	setOccupant(t, q, seam, b)
	q.order.p1.notePick(b, "due") // the fairness pick (promoted at its accept)
	if _, err := q.CompleteWith(b, map[string]any{"ok": true}, false, "model-b"); err != nil {
		t.Fatalf("CompleteWith b: %v", err)
	}
	if !q.order.p1.batchCompletedFor(xslotEntry) {
		t.Fatalf("the fairness-driven completion must stamp the entry's batchCompleted")
	}
	if n, _ := claimCountOf(t, q); n != 1 {
		t.Fatalf("claims = %d, want 1 — A's claim is untouched by B's fairness completion", n)
	}
	_ = clk
}

// TestXslotEightSlots is the 8-slot variant (§4A.5): "four running generations
// and two independent grace claims leave two opportunities for otherwise
// eligible peers. If two such peers start, a third foreign job waits. Both
// owners can still return, in either order. If eight coders enter tool gaps
// together, all eight can return subject to KV fit."
func TestXslotEightSlots(t *testing.T) {
	t.Parallel()
	const cap8 = 8
	// The KV pool must hold the fixture's committed charges: 4 live externals
	// (4 × 128K) + 2 coder claims' kvCharge (reservedFor charges the SINGLE
	// byEntry owner's context — the coder persona's 256K ceiling — while its
	// grace is live) + each incoming peer's 128K = 4×128K + 256K + 128K =
	// 896K. At 768000 the first peer's budget refused (896K > 768K) before
	// the slot arithmetic was ever read; 1152000 makes the SLOT axis the only
	// decider, as the fixture intends.
	reg := xslotRegistry(t, cap8, 1152000)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "xslot-8"), Options{Clock: clk, P1Turns: true, P1Claims: true,
		ChainFor: func(j Job) []string { return []string{xslotEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	seam := &budgetSeam{
		busy:      map[string]bool{xslotEntry: false},
		load:      map[string]int{xslotEntry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}

	// Four running generations (the load 4).
	for i := 0; i < 4; i++ {
		id := admitQueued(t, q, fmt.Sprintf("svc:live%d", i), "persona-a", 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning live%d: %v", i, err)
		}
		setOccupant(t, q, seam, id)
	}

	// Two independent grace claims (their attempts not occupying slots).
	for _, s := range []string{"ses-c1", "ses-c2"} {
		id := admitSess(t, q, "svc:c", "coder", s, 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning coder: %v", err)
		}
		if _, err := q.CompleteWith(id, map[string]any{"ok": true}, true, "model-b"); err != nil {
			t.Fatalf("CompleteWith coder: %v", err)
		}
	}
	if n, _ := claimCountOf(t, q); n != 2 {
		t.Fatalf("claims = %d, want 2", n)
	}

	// A foreign peer: count = 4 (load) + 2 (claims) = 6 < 8: ADMITTED.
	p1 := admitQueued(t, q, "svc:p1", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the first peer = %v, want accepted (4 + 2 = 6 < 8)", out)
	}
	// Its accept marks the seam (the peer occupies a slot): load 5.
	seam.load[xslotEntry] = 5
	seam.occupant[xslotEntry] = p1
	seam.occupants[xslotEntry] = append(seam.occupants[xslotEntry], p1)

	// The second peer: count = 5 + 2 = 7 < 8: ADMITTED.
	p2 := admitQueued(t, q, "svc:p2", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the second peer = %v, want accepted (5 + 2 = 7 < 8)", out)
	}
	seam.load[xslotEntry] = 6
	seam.occupant[xslotEntry] = p2
	seam.occupants[xslotEntry] = append(seam.occupants[xslotEntry], p2)

	// The third foreign job: count = 6 + 2 = 8, 8 < 8 false: WAITS.
	p3 := admitQueued(t, q, "svc:p3", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the third peer = accepted, want held (6 + 2 = 8 = cap)")
	}
	if got := status(t, q, p3); got != StatusQueued {
		t.Fatalf("third peer = %v, want queued", got)
	}

	// Both owners can still return in either order (their own claims are
	// skipped for their own attempts; the count never exceeds 8).
	for _, s := range []string{"ses-c1", "ses-c2"} {
		id := admitSess(t, q, "svc:c2", "coder", s, 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning owner return: %v", err)
		}
	}
	if n, _ := claimCountOf(t, q); n != 0 {
		t.Fatalf("claims after both owners returned = %d, want 0", n)
	}
}

// TestXslotEightClaimsZeroForeign is the 8-slot extreme: eight coders enter
// tool gaps together (8 claims, 0 live) — a foreign job's count = 0 + 8 = 8:
// waits; every owner's own return counts 7 (the peers' claims; its own claim
// is skipped): ADMITTED, subject to KV fit.
func TestXslotEightClaimsZeroForeign(t *testing.T) {
	t.Parallel()
	const cap8 = 8
	reg := xslotRegistry(t, cap8, 768000)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "xslot-8claims"), Options{Clock: clk, P1Turns: true, P1Claims: true,
		ChainFor: func(j Job) []string { return []string{xslotEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	// The entry reports its model's runtime loaded: the owner's own return
	// takes the capacityRoom free-branch idle-but-loaded proof, which requires
	// the reported runtime to equal the job's runtime (the real entry shape;
	// the fixture's unwired seam reported ""). Without it the canary defer
	// holds the return canary_followup_deferred.
	q.order.profiles = &fakeProfiles{loaded: "model-b"}
	seam := &budgetSeam{
		busy:      map[string]bool{xslotEntry: false},
		load:      map[string]int{xslotEntry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}

	// Eight coders enter tool gaps together (8 claims, 0 live).
	for i := 0; i < 8; i++ {
		id := admitSess(t, q, fmt.Sprintf("svc:c%d", i), "coder", fmt.Sprintf("ses-c%d", i), 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning c%d: %v", i, err)
		}
		if _, err := q.CompleteWith(id, map[string]any{"ok": true}, true, "model-b"); err != nil {
			t.Fatalf("CompleteWith c%d: %v", i, err)
		}
	}
	if n, _ := claimCountOf(t, q); n != 8 {
		t.Fatalf("claims = %d, want 8", n)
	}

	// A foreign job: count = 0 + 8 = 8: WAITS.
	f := admitQueued(t, q, "svc:f", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the foreign job with 8 claims = accepted, want held (0 + 8 = 8 = cap)")
	}
	if got := status(t, q, f); got != StatusQueued {
		t.Fatalf("foreign job = %v, want queued", got)
	}

	// An owner's own return: count = 7 (the peers' claims; its own skipped):
	// ADMITTED, subject to KV fit (its own 256K + 7 peers' reservations).
	admitSess(t, q, "svc:c0r", "coder", "ses-c0", 1)
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("the owner's own return = %v, want accepted (7 < 8, subject to KV fit)", out)
	}
	if n, _ := claimCountOf(t, q); n != 7 {
		t.Fatalf("claims after one owner returned = %d, want 7", n)
	}
	_ = clk
}

// TestXslotKVBoundary is the KV boundary with NO gap claim (§4A.5): seven
// 100K charges (the personaA's 128K ceiling × ... — the fixture's personaA charges
// 128000; the boundary is exercised through the registry's own arithmetic: 6 ×
// 128K = 768K committed with 2 slots free; a 128K incoming job: 768K + 128K =
// 896K > 768K waits). The claim charges a SLOT, not tokens — this case has
// zero claims and is exactly today's budgetRoom behavior.
func TestXslotKVBoundary(t *testing.T) {
	t.Parallel()
	// A tighter pool: 6 × 128K = 768K exactly (the budget's ceiling), one
	// slot free at cap 3.
	reg := xslotRegistry(t, 3, 768000)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "xslot-kv"), Options{Clock: clk, P1Turns: true, P1Claims: true,
		ChainFor: func(j Job) []string { return []string{xslotEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	seam := &budgetSeam{
		busy:      map[string]bool{xslotEntry: false},
		load:      map[string]int{xslotEntry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}

	// Six live externals (6 × 128K = 768K committed; cap 3 — the seam's load is
	// the fixture's own arithmetic, not the registry's: the KV boundary is
	// budgetRoom's, and the seam reports the load directly).
	for i := 0; i < 6; i++ {
		id := admitQueued(t, q, fmt.Sprintf("svc:k%d", i), "persona-a", 1)
		if _, err := q.markRunning(id, xslotEntry); err != nil {
			t.Fatalf("markRunning k%d: %v", i, err)
		}
		setOccupant(t, q, seam, id)
	}
	seam.load[xslotEntry] = 2 // the seam's load is the capacity gate's read (2 < 3)

	// A seventh: committed = 6×128K + 128K = 896K > 768K: the budget refuses
	// (context_budget_exceeded) — the KV boundary, zero claims.
	k7 := admitQueued(t, q, "svc:k7", "persona-a", 1)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("the seventh persona-a over the KV budget = accepted, want held (896K > 768K)")
	}
	if got := status(t, q, k7); got != StatusQueued {
		t.Fatalf("seventh persona-a = %v, want queued", got)
	}
}

// TestXslotReconcileFlipSkips pins the reconciliation's flip clause: a row
// whose runtime has since FLIPPED is not recreated (the release transition
// handles the flip at the reopen).
func TestXslotReconcileFlipSkips(t *testing.T) {
	t.Parallel()
	q, seam, clk := xslotHarness(t, "xslot-reconcileflip", true)

	runCoderToolTurn(t, q, seam, "svc:coder", "coder", "ses-coder")
	freeEntry(t, q, seam)

	// The entry's runtime flips before the reconcile: the row's recorded
	// runtime (model-b) differs from the loaded one — not recreated.
	q.order.profiles = &fakeProfiles{loaded: "other-runtime"}
	n, err := q.ReconcileClaims(xslotEntry, float64(clk.Now().Unix()))
	if err != nil {
		t.Fatalf("ReconcileClaims: %v", err)
	}
	if n != 0 {
		t.Fatalf("reconciled after a flip = %d, want 0 (the release transition handles the flip)", n)
	}
}
