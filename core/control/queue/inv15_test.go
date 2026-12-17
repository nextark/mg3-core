package queue

// INV-queue-15 internal: persona card-chain chain-eligibility dispatch.
//
// A persona's card chain is ordered eligibility + preference only:
//
//  1. a job runs on the FIRST FREE entry of its chain (declared order);
//     entries it cannot use are skipped silently;
//  2. a job whose whole chain is busy is never failed, never terminally held
//     and never dispatched outside its chain — it stays queued in rank order
//     and becomes dispatchable the moment ANY entry frees;
//  3. no head-of-line blocking: when a card frees, the highest-rank waiting
//     job ELIGIBLE for it dispatches; jobs whose chains lack it are skipped
//     over and stay queued for their own chains;
//  4. the chain is never a scheduling rank (§5b, pairs with
//     purepriority_test.go): priority/aging/starvation/holds/delegate-caps
//     are unchanged;
//  5. remote-slot entries dispatch like any entry (D16): the queue never
//     interprets the id, so tests use fake entries and fake endpoints.
//
// Every negative is paired with a positive per D14; the suite is mutation-
// proven (first-free-in-chain-order and no-head-of-line-blocking each fail
// when broken).

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// chainOffer is one recorded entry-targeted offer.
type chainOffer struct{ entry, jobID string }

// chainSeam is the fake EntryAdmit seam (fakes only; no live endpoints). busy
// is the test-controlled entry-availability map — remote entries are plain
// ids (D16 / INV-config-5), so the queue treats them identically to cards.
// offersBusy forces every OfferEntry to answer Busy (the availability read is
// stale: the entry went busy since EntryFree).
type chainSeam struct {
	busy map[string]bool
	// refusing entries read FREE (EntryFree) but answer Busy at the offer —
	// the live wedge class (a dead remote slot / a wedged actor).
	refusing   map[string]bool
	offersBusy bool
	offers     []chainOffer
	legacy     []string // job ids taken through the plain-CardAdmit path
}

// newChainSeam builds a fake seam with the given entries busy.
func newChainSeam(busy ...string) *chainSeam {
	s := &chainSeam{busy: map[string]bool{}}
	for _, e := range busy {
		s.busy[e] = true
	}
	return s
}

// EntryFree implements EntryAdmit.
func (s *chainSeam) EntryFree(entry string) bool { return !s.busy[entry] }

// OfferEntry implements EntryAdmit.
func (s *chainSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, chainOffer{entry: entry, jobID: d.JobID})
	if s.offersBusy || s.busy[entry] || s.refusing[entry] {
		return OfferBusy
	}
	return OfferAccepted
}

// Offer implements CardAdmit (the legacy single-offer path).
func (s *chainSeam) Offer(d wire.Dispatched) OfferOutcome {
	s.legacy = append(s.legacy, d.JobID)
	return OfferAccepted
}

// Cancel implements CardAdmit.
func (s *chainSeam) Cancel(jobID string) error { return nil }

// newChainHarness composes a queue whose persona chain resolver is injected
// (the config seam is the config worker's surface; these tests pin the queue's
// dispatch semantics on deterministic chains).
func newChainHarness(t *testing.T, clk Clock, chains map[string][]string) *Queue {
	t.Helper()
	reg := fixtureRegistry(t)
	store := newTempStore(t, "harnesschain")
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] }})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// dispatchChain runs one dispatch pass against the fake and returns the picked
// job id ("" when nothing dispatched) and the outcome.
func dispatchChain(t *testing.T, q *Queue, s *chainSeam) (string, OfferOutcome) {
	t.Helper()
	d, out, err := q.Dispatch(s)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out
}

// lastEntry returns the entry of the most recent entry-targeted offer.
func lastEntry(t *testing.T, s *chainSeam) string {
	t.Helper()
	if len(s.offers) == 0 {
		t.Fatalf("no entry-targeted offer was made")
	}
	return s.offers[len(s.offers)-1].entry
}

// TestInv15FirstFreeEntryInChainOrder: a 3-entry chain, all busy -> the job
// stays queued (not failed, not terminally held) and keeps its rank; the 2nd
// entry frees -> it dispatches to the 2nd; a later job with only its 1st entry
// free dispatches to the 1st; with several entries free the FIRST entry in
// chain order wins (preference re-applies at every dispatch).
func TestInv15FirstFreeEntryInChainOrder(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	chain := []string{"GPU-A", "GPU-B", "remote-device-a"}
	q := newChainHarness(t, clk, map[string][]string{"model-coding": chain})
	seam := newChainSeam("GPU-A", "GPU-B", "remote-device-a") // all busy

	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)

	// Negative: all busy -> nothing dispatches.
	if _, out := dispatchChain(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch with an all-busy chain = accepted, want no dispatch")
	}
	// The job stays admitted and queued — never failed, never terminally held.
	if got := status(t, q, j1); got != StatusQueued {
		t.Fatalf("status with an all-busy chain = %v, want queued (never failed/held-forever)", got)
	}
	// It keeps its rank position while it waits.
	if got := q.Ordered(); len(got) != 1 || got[0].JobID != j1 {
		t.Fatalf("Ordered() = %v, want [%s] in rank order", got, j1)
	}

	// Positive: the 2nd entry frees -> dispatched to the 2nd.
	seam.busy["GPU-B"] = false
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j1)
	}
	if got := lastEntry(t, seam); got != "GPU-B" {
		t.Fatalf("dispatched to %q, want GPU-B (2nd chain entry freed)", got)
	}

	// Positive: a later job with only its 1st entry free -> the 1st.
	seam.busy = map[string]bool{"GPU-B": true, "remote-device-a": true} // j1 runs on GPU-B
	j2 := admitLabeled(t, q, "service:b", "model-coding", "chat.interactive", 3)
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j2 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j2)
	}
	if got := lastEntry(t, seam); got != "GPU-A" {
		t.Fatalf("dispatched to %q, want GPU-A (only free entry, and first in chain order)", got)
	}

	// Positive: several entries free -> the FIRST in chain order wins.
	seam.busy = map[string]bool{}
	j3 := admitLabeled(t, q, "service:c", "model-coding", "chat.interactive", 3)
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j3 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j3)
	}
	if got := lastEntry(t, seam); got != "GPU-A" {
		t.Fatalf("dispatched to %q, want GPU-A (preference order, first free entry of the chain)", got)
	}

	// Never dispatched outside its chain.
	for _, o := range seam.offers {
		inChain := false
		for _, e := range chain {
			if o.entry == e {
				inChain = true
			}
		}
		if !inChain {
			t.Fatalf("offer to %q is outside the declared chain %v", o.entry, chain)
		}
	}
}

// TestInv15NoHeadOfLineBlocking: three jobs, three chains. The top-ranked
// job's chain lacks the card that frees — it is skipped over and stays queued
// for its own chain; the highest-rank job ELIGIBLE for the freed card takes
// it; the other eligible job waits its turn; each skipped job dispatches when
// ITS entry frees later.
func TestInv15NoHeadOfLineBlocking(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{
		"bg.bg":     {"GPU-C"},          // chain lacks GPU-S entirely
		"model-coding": {"GPU-A", "GPU-S"}, // shares GPU-S with model-chat
		"model-chat":   {"GPU-B", "GPU-S"}, // shares GPU-S with model-coding
	})
	seam := newChainSeam("GPU-A", "GPU-B", "GPU-C", "GPU-S") // all busy

	// jTop ranks first (admitted oldest) but its chain lacks GPU-S.
	jTop := admitLabeled(t, q, "service:top", "bg.bg", "background.maintenance", 3)
	clk.Advance(5 * time.Second)
	jMid := admitLabeled(t, q, "service:mid", "model-coding", "chat.interactive", 3)
	clk.Advance(5 * time.Second)
	jLow := admitLabeled(t, q, "service:low", "model-chat", "chat.interactive", 3)

	// The shared card frees. The top-ranked job is chain-blocked and must NOT
	// head-of-line-block: the highest-rank job ELIGIBLE for GPU-S goes.
	seam.busy["GPU-S"] = false
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != jMid {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) (chain-blocked top job must be skipped over, not block the slot)", id, out, jMid)
	}
	if got := lastEntry(t, seam); got != "GPU-S" {
		t.Fatalf("dispatched to %q, want GPU-S (the freed shared card)", got)
	}
	// The other eligible job (lower rank) and the chain-lacks job both stay
	// queued for their own chains.
	for _, id := range []string{jTop, jLow} {
		if got := status(t, q, id); got != StatusQueued {
			t.Fatalf("status(%s) = %v, want queued (stays for its own chain)", id, got)
		}
	}

	// GPU-S is now occupied by the running job; nothing dispatches.
	seam.busy["GPU-S"] = true
	if _, out := dispatchChain(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch = accepted, want no dispatch (no job has a free chain entry)")
	}

	// The chain-lacks job dispatches when ITS entry frees later.
	seam.busy["GPU-C"] = false
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != jTop {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) (chain-lacks job goes when its own entry frees)", id, out, jTop)
	}
	if got := lastEntry(t, seam); got != "GPU-C" {
		t.Fatalf("dispatched to %q, want GPU-C", got)
	}

	// And the remaining job dispatches when its entry frees.
	seam.busy["GPU-B"] = false
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != jLow {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, jLow)
	}
	if got := lastEntry(t, seam); got != "GPU-B" {
		t.Fatalf("dispatched to %q, want GPU-B", got)
	}
}

// TestInv15SingleCardPersonaUnchanged: a single-entry chain behaves exactly
// like the pre-chain queue — dispatches when its card is free, stays queued
// when it is not — and a plain CardAdmit seam (no entry awareness) keeps the
// legacy single-offer dispatch (regression guard).
func TestInv15SingleCardPersonaUnchanged(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{"model-coding": {"GPU-A"}})

	// Busy card: stays queued.
	seam := newChainSeam("GPU-A")
	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
	if _, out := dispatchChain(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch with busy single card = accepted, want no dispatch")
	}
	if got := status(t, q, j1); got != StatusQueued {
		t.Fatalf("status = %v, want queued", got)
	}

	// Free card: dispatches to it (unchanged behavior).
	seam.busy = map[string]bool{}
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j1)
	}
	if got := lastEntry(t, seam); got != "GPU-A" {
		t.Fatalf("dispatched to %q, want GPU-A", got)
	}

	// Legacy seam (plain CardAdmit): unchanged single-offer dispatch.
	j2 := admitLabeled(t, q, "service:b", "model-coding", "chat.interactive", 3)
	plain := &countingSeam{accept: true}
	d, out, err := q.Dispatch(plain)
	if err != nil {
		t.Fatalf("Dispatch(plain): %v", err)
	}
	if out != OfferAccepted || d.JobID != j2 {
		t.Fatalf("legacy seam dispatch = (%s,%v), want (%s, OfferAccepted)", d.JobID, out, j2)
	}
}

// TestInv15RemoteEntryDispatch: a chain ending in a remote slot dispatches to
// the remote entry when the local entries are busy — the queue never
// interprets the id (D16: remote entries take no GPU lease at execution; use
// fakes, no live endpoints). Remote entries are also preferred normally when
// they sit first in the chain.
func TestInv15RemoteEntryDispatch(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{
		"model-coding": {"GPU-A", "remote-device-a"},
		"model-chat":   {"remote-device-b", "GPU-A"}, // remote first: preference order
	})
	seam := newChainSeam("GPU-A")

	// Local busy -> the remote chain entry dispatches.
	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j1)
	}
	if got := lastEntry(t, seam); got != "remote-device-a" {
		t.Fatalf("dispatched to %q, want remote-device-a (local entries busy)", got)
	}

	// A remote entry first in the chain takes preference like any entry.
	j2 := admitLabeled(t, q, "service:b", "model-chat", "chat.interactive", 3)
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j2 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j2)
	}
	if got := lastEntry(t, seam); got != "remote-device-b" {
		t.Fatalf("dispatched to %q, want remote-device-b (first free entry of the chain)", got)
	}

	// Remote busy too -> stays queued (never dispatched outside its chain).
	seam.busy = map[string]bool{"GPU-A": true, "remote-device-a": true}
	j3 := admitLabeled(t, q, "service:c", "model-coding", "chat.interactive", 3)
	if _, out := dispatchChain(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch with all-busy chain incl. remote = accepted, want no dispatch")
	}
	if got := status(t, q, j3); got != StatusQueued {
		t.Fatalf("status = %v, want queued", got)
	}
}

// TestInv15ChainOrderCannotReorderRank: the chain is eligibility + preference
// only. Equal-priority jobs with different chains dispatch in FIFO/aging order
// among those eligible, and swapping the chains between the two personas must
// not change the order (pairs with purepriority_test.go: chain order is not a
// scheduling axis). A chain-blocked job is skipped, never reordered past.
func TestInv15ChainOrderCannotReorderRank(t *testing.T) {
	run := func(chainA, chainB []string) (first, second string) {
		clk := NewFakeClock(time.Unix(1_730_000_000, 0))
		q := newChainHarness(t, clk, map[string][]string{
			"model-coding": chainA,
			"model-chat":   chainB,
		})
		seam := newChainSeam()
		first = admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
		clk.Advance(5 * time.Second)
		second = admitLabeled(t, q, "service:b", "model-chat", "background.maintenance", 3)
		clk.Advance(time.Duration(defaultBandWaits[2])*time.Second + time.Second) // both wait W(3) and age +1 band equally

		for i, want := range []string{first, second} {
			if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != want {
				t.Fatalf("dispatch %d = (%s,%v), want (%s, OfferAccepted) (FIFO/aging rank order; chains %v/%v must not reorder)",
					i+1, id, out, want, chainA, chainB)
			}
		}
		return first, second
	}

	// Swapping the chains between the personas must not change the order: both
	// runs assert the same FIFO/aging rank order (service:a first) despite the
	// chains being attached to the opposite personas.
	run([]string{"GPU-X"}, []string{"GPU-Y"})
	run([]string{"GPU-Y"}, []string{"GPU-X"})
}

// TestInv15EmptyChainFailsSafeToLegacyDispatch: a persona with no resolvable
// chain (config gap) reads as unconstrained — it dispatches through the single
// offer even when every named entry is busy. A config gap must never hold a
// job forever.
func TestInv15EmptyChainFailsSafeToLegacyDispatch(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{"model-coding": nil})
	seam := newChainSeam("GPU-A", "GPU-B") // named entries all busy

	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
	id, out := dispatchChain(t, q, seam)
	if out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) (empty chain fails safe to single-offer dispatch)", id, out, j1)
	}
	if len(seam.offers) != 0 {
		t.Fatalf("entry-targeted offers = %v, want none (no chain to walk)", seam.offers)
	}
	if len(seam.legacy) != 1 || seam.legacy[0] != j1 {
		t.Fatalf("legacy offers = %v, want [%s]", seam.legacy, j1)
	}
}

// TestInv15BusyAtOfferKeepsJobQueued: the availability read can be stale — an
// entry that read free answers Busy at the offer. The walk falls through the
// chain and, exhausted, dispatches nothing: the job stays queued (not failed,
// not terminal) and dispatches on a later pass when an entry really accepts.
func TestInv15BusyAtOfferKeepsJobQueued(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{"model-coding": {"GPU-A", "GPU-B"}})
	seam := newChainSeam() // reads free...
	seam.offersBusy = true // ...but every offer answers Busy (stale read)

	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
	id, out := dispatchChain(t, q, seam)
	if out == OfferAccepted {
		t.Fatalf("dispatch = (%s,%v), want no dispatch (whole chain busy at offer)", id, out)
	}
	// The whole chain was walked (each entry tried once), then abandoned.
	if len(seam.offers) != 2 {
		t.Fatalf("entry offers = %v, want both chain entries tried", seam.offers)
	}
	// The job stays admitted and queued — never failed, never terminally held.
	if got := status(t, q, j1); got != StatusQueued {
		t.Fatalf("status = %v, want queued", got)
	}

	// Positive: an entry accepts on a later pass. The retry is paced
	// (INV-queue-8 per-job refusal cooldown): the clock advances past it.
	clk.Advance(2 * time.Second)
	seam.offersBusy = false
	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j1)
	}
	if got := lastEntry(t, seam); got != "GPU-A" {
		t.Fatalf("dispatched to %q, want GPU-A", got)
	}
}

// TestInv15StalePickIsNeverOfferedAgain pins the lanes' one-offer rule at the
// interleaving that broke it (2026-11-12, the chain-dispatch flake): lane B's
// pass scans the job while it is queued; lane A then offers it, sees it
// accepted on the chain's first entry and releases its claim; lane B claims
// it with its stale scan. Lane B must offer nothing: the job is running on
// entry A and an offer to entry B would run it twice.
func TestInv15StalePickIsNeverOfferedAgain(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{"model-coding": {"GPU-A", "GPU-B"}})
	seam := newChainSeam()
	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)

	free := func(_ Job, entry string) bool { return seam.EntryFree(entry) }
	q.termMu.Lock()
	stale, walk, _ := q.order.selectWalk(free, nil) // lane B's scan
	q.termMu.Unlock()
	if stale == nil || stale.JobID != j1 {
		t.Fatalf("lane B scan picked %v, want %s", stale, j1)
	}

	if id, out := dispatchChain(t, q, seam); out != OfferAccepted || id != j1 { // lane A
		t.Fatalf("lane A dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j1)
	}
	seam.busy["GPU-A"] = true // j1 runs there

	d, out, err := q.offerPick(seam, stale, walk) // lane B claims its stale pick
	if err != nil || out == OfferAccepted || d.JobID != "" {
		t.Fatalf("stale pick = (%+v,%v,%v), want no offer", d, out, err)
	}
	if len(seam.offers) != 1 {
		t.Fatalf("entry offers = %v, want only lane A's", seam.offers)
	}
	if got := status(t, q, j1); got != StatusRunning {
		t.Fatalf("status = %v, want running", got)
	}
}
