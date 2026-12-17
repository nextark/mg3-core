package queue

// PURE PRIORITY (an internal design note §5b, docs/contracts/queue.md):
// dispatch order is priority 1-5 plus bounded aging (INV-queue-5) and the
// starvation bound (INV-queue-6) ONLY. The job_class/Purpose label is a
// routing + display label: it may select the model/lane and show in
// queue_admin, but it may never decide dispatch order, the admitted priority,
// or a priority floor. There is no job_class axis and no per-class priority
// floor (operator ruling 2026-10-28).
//
// These tests pin that invariant behaviorally:
//
//   - two jobs identical except for the label, equal priority, dispatch in
//     FIFO/aging order, and flipping the labels must not change the order
//     (class cannot reorder), including at an exact timestamp tie;
//   - a label must not re-floor or cap a declared priority: the stored and
//     dispatched (INV-queue-4, carried unchanged) priority equals the declared
//     clamped value for every label;
//   - a label must not create a hold or change hold behavior (the INV-queue-11
//     delegate-cap predicate was deleted with its class axis).
//
// Every negative is paired with a positive per D14.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// recordingSeam accepts every offer and records the wire.Dispatched values so
// the tests can assert the carried priority (INV-queue-4) and the pick order.
type recordingSeam struct{ offers []wire.Dispatched }

func (s *recordingSeam) Offer(d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, d)
	return OfferAccepted
}

func (s *recordingSeam) Cancel(jobID string) error { return nil }

// dispatchN dispatches n jobs against an always-accepting seam and returns the
// dispatched events in pick order.
func dispatchN(t *testing.T, q *Queue, n int) []wire.Dispatched {
	t.Helper()
	out := make([]wire.Dispatched, 0, n)
	for i := 0; i < n; i++ {
		d, o, err := q.Dispatch(&recordingSeam{})
		if err != nil {
			t.Fatalf("Dispatch %d: %v", i+1, err)
		}
		if o != OfferAccepted {
			t.Fatalf("dispatch %d = %v, want OfferAccepted", i+1, o)
		}
		out = append(out, d)
	}
	return out
}

// admitLabeled admits a uid-less (starts queued) job whose ONLY varying
// property across these tests is the Purpose/job_class label.
func admitLabeled(t *testing.T, q *Queue, subject, role, purpose string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: role, Priority: &v, Purpose: purpose,
		NativeSession: fixtureIdentity(q, role)})
	if r.Error != nil {
		t.Fatalf("admit %s purpose=%q: %v", subject, purpose, r.Error)
	}
	return r.Job.JobID
}

// admitUID admits an idempotent job (starts prepared) so the derived job id is
// deterministic across harnesses; release it before dispatch.
func admitUID(t *testing.T, q *Queue, subject, uid, purpose string) string {
	t.Helper()
	v := 3
	r := q.Admit(AdmitInput{Subject: subject, UID: uid, Persona: "model-coding", Priority: &v, Purpose: purpose,
		NativeSession: fixtureIdentity(q, "model-coding")})
	if r.Error != nil {
		t.Fatalf("admit %s/%s purpose=%q: %v", subject, uid, purpose, r.Error)
	}
	if res := q.ReleasePrepared(r.Job.JobID); res.Err != nil {
		t.Fatalf("ReleasePrepared(%s): %v", r.Job.JobID, res.Err)
	}
	return r.Job.JobID
}

// TestPurePriorityClassLabelCannotReorder: two jobs identical except for the
// job_class label, equal priority, dispatch in FIFO order (older first) — and
// that order survives every label permutation, including a "coding" label on
// the YOUNGER job. The clock is advanced past the P3 window W(3) before
// dispatch so both age equally (INV-queue-5) and FIFO still decides: the label
// is not a term in the ordering chain.
func TestPurePriorityClassLabelCannotReorder(t *testing.T) {
	cases := []struct{ name, older, newer string }{
		{"older coding", "coding", "background.maintenance"},
		{"older background", "background.maintenance", "coding"},
		{"older chat", "chat.interactive", "coding"},
		{"older coding over chat", "coding", "chat.interactive"},
		{"both background", "background.maintenance", "bg.maintenance"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1_730_000_000, 0))
			q := newHarness(t, clk)

			older := admitLabeled(t, q, "service:a", "model-coding", tc.older, 3)
			clk.Advance(5 * time.Second)
			newer := admitLabeled(t, q, "service:b", "model-coding", tc.newer, 3)

			clk.Advance(time.Duration(defaultBandWaits[2])*time.Second + time.Second) // both wait W(3) and age +1 band equally

			got := dispatchN(t, q, 2)
			if got[0].JobID != older || got[1].JobID != newer {
				t.Fatalf("dispatch order = [%s %s], want [%s %s] (FIFO by queued_ts at equal aged priority; the class label must not reorder)",
					got[0].JobID, got[1].JobID, older, newer)
			}
		})
	}
}

// TestPurePriorityClassLabelCannotBreakTie: at an exact queued_ts tie the
// class-free total order is (aged priority, starvation rank, queued_ts,
// admission seq) — the same key selectBase and sortedAged share. The tie is
// broken by ADMISSION ORDER (seq FIFO, deterministic), so two harness runs
// whose ONLY difference is the label assignment must produce the same
// dispatch sequence: flipping labels cannot break the tie.
//
// Discrimination (P0 rework blocker 2): the uid pair is CRAFTED so the
// derived-id order REVERSES admission order (premise asserted in
// uidPairWithIDOrder) — a job-id tiebreak therefore picks the second-admitted
// row and the want assertion fails on EVERY run with the old tiebreak
// re-enabled. (The previous fixture uids "tie-a"/"tie-b" hashed in admission
// order, so the test could not discriminate a tiebreak regression at all.)
func TestPurePriorityClassLabelCannotBreakTie(t *testing.T) {
	uidA, uidB := uidPairWithIDOrder(t, false) // id(second) < id(first)
	run := func(labelA, labelB string) (a, b string, order []string) {
		clk := NewFakeClock(time.Unix(1_730_000_000, 0))
		q := newHarness(t, clk)
		a = admitUID(t, q, "service:a", uidA, labelA)
		b = admitUID(t, q, "service:b", uidB, labelB)
		for _, d := range dispatchN(t, q, 2) {
			order = append(order, d.JobID)
		}
		return a, b, order
	}

	a1, b1, got1 := run("coding", "background.maintenance")
	a2, b2, got2 := run("background.maintenance", "coding")
	if a1 != a2 || b1 != b2 {
		t.Fatalf("uid-derived ids must be deterministic across runs: (%s,%s) vs (%s,%s)", a1, b1, a2, b2)
	}
	// Admission order: tie-a is admitted (and released) before tie-b.
	want := []string{a1, b1}
	for i, got := range [][]string{got1, got2} {
		if got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("run %d dispatch order = %v, want %v (class-free tie order (queued_ts, admission seq); labels must not break the tie)", i+1, got, want)
		}
	}
}

// TestPurePriorityClassLabelDoesNotFloorPriority: a declared priority stays
// what it is. The stored priority and the dispatched (INV-queue-4, carried
// unchanged) priority equal the declared clamped value for EVERY label — a
// "background-looking" label stays P4, a "coding" label stays P4. Positive
// contrast: the amended INV-queue-3 ladder (operator ruling 2026-10-28 —
// declared 1-5 honored exactly; absent -> the persona default; pinned by
// tests/contracts/queue/queue3_test.go) is IDENTICAL across labels: a declared
// P1 is honored as P1 under every label. There is no cap and no floor left to
// derive from the label at all.
func TestPurePriorityClassLabelDoesNotFloorPriority(t *testing.T) {
	labels := []string{"coding", "chat.interactive", "background.maintenance", "bg.maintenance", ""}

	// Declared P4 under every label: stored and dispatched priority is 4.
	for _, label := range labels {
		t.Run("declared P4 stays P4 for label "+label, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1_730_000_000, 0))
			q := newHarness(t, clk)
			id := admitLabeled(t, q, "service:a", "model-coding", label, 4)

			j, err := q.Get(id)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if j.Priority != 4 {
				t.Fatalf("stored priority = %d, want 4 (declared value; no floor derived from the class label)", j.Priority)
			}
			got := dispatchN(t, q, 1)
			if got[0].Priority != 4 {
				t.Fatalf("dispatched priority = %d, want 4 (INV-queue-4 carries the admitted priority unchanged)", got[0].Priority)
			}
		})
	}

	// Positive contrast: the amended ladder is label-blind — declared P1 is
	// honored exactly under every label (no P1 mint restriction, no P2 cap).
	for _, label := range labels {
		t.Run("declared P1 stays P1 for label "+label, func(t *testing.T) {
			clk := NewFakeClock(time.Unix(1_730_000_000, 0))
			q := newHarness(t, clk)
			id := admitLabeled(t, q, "service:a", "model-coding", label, 1)
			j, err := q.Get(id)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if j.Priority != 1 {
				t.Fatalf("stored priority = %d, want 1 (INV-queue-3 amended: declared 1-5 honored exactly; ruling identical for every label)", j.Priority)
			}
		})
	}
}

// TestPurePriorityClassLabelNoStarvationBypassOrHoldChange:
//
// Part A — no starvation bypass by label: the starvation flip at the bound is
// the ordering half of INV-queue-6 and is identical for every label
// permutation. The observable contrast (the original's queue_item_starved
// semantics): a provably starved same-band row outranks a same-band row whose
// wait cannot be proven (a missing queued_ts reads age 0 and is never
// starved) exactly at the bound, while just below the bound the unprovable row
// takes the FIFO order. The label never changes the winner.
//
// Part B — no hold by label: the INV-queue-11 delegate-cap predicate died with
// its class axis (operator ruling 2026-10-28) — three "coding"-labeled jobs
// (the former cap population, which used to hold the third) all dispatch, and
// a background label changes nothing about that.
func TestPurePriorityClassLabelNoStarvationBypassOrHoldChange(t *testing.T) {
	// insertUnprovableRow mints a legacy queued row with a missing queued_ts
	// (age 0: it cannot prove its wait and is never starved) at P3.
	insertUnprovableRow := func(t *testing.T, q *Queue, id, label string) {
		t.Helper()
		now := float64(q.clock.Now().Unix())
		if err := q.store.insert(Job{
			JobID: id, Persona: "model-coding", Capability: "llm.coding",
			Priority: 3, Status: StatusQueued, JobClass: label, UpdatedAt: now,
		}, now); err != nil {
			t.Fatalf("insert legacy row %s: %v", id, err)
		}
	}

	t.Run("the due flip at the band window is identical for every label pairing", func(t *testing.T) {
		type pairing struct{ unprovable, starved string }
		pairings := []pairing{
			{"coding", "background.maintenance"},
			{"background.maintenance", "coding"},
			{"chat.interactive", "bg.maintenance"},
		}
		// The fixture's W(4) is 3600s. At the window the rows land in the
		// SAME aged band (the unprovable row declares P3 and is never due;
		// the other declares P4, is due and ages exactly one band) and the
		// due rank decides; just below the window the P4 row has not aged
		// and the P3 row goes on its band.
		for _, p := range pairings {
			winnerAt := func(at time.Duration) (winner, starvedID string) {
				clk := NewFakeClock(time.Unix(1_730_000_000, 0))
				q := newHarness(t, clk)
				insertUnprovableRow(t, q, "unprovable-1", p.unprovable)
				starvedID = admitLabeled(t, q, "service:a", "model-coding", p.starved, 4)
				clk.Advance(at)
				return dispatchN(t, q, 1)[0].JobID, starvedID
			}
			w4 := time.Duration(defaultBandWaits[3]) * time.Second
			if got, _ := winnerAt(w4 - time.Second); got != "unprovable-1" {
				t.Fatalf("pairing %v at W(4)-1s: dispatch = %s, want unprovable-1 (the P4 row is not yet due)",
					p, got)
			}
			if got, starvedID := winnerAt(w4); got != starvedID {
				t.Fatalf("pairing %v at W(4): dispatch = %s, want the provably due row %s (due rank; label %q must not unlock a bypass)",
					p, got, starvedID, p.starved)
			}
		}
	})

	t.Run("no label creates a hold: the former delegate-cap population dispatches", func(t *testing.T) {
		clk := NewFakeClock(time.Unix(1_730_000_000, 0))
		q := newHarness(t, clk)

		// The clock advances 1s per admit so FIFO order is observable at
		// second-granularity timestamps.
		d1 := admitCoding(t, q, "service:agent-1", "model-coding", 3)
		clk.Advance(time.Second)
		d2 := admitCoding(t, q, "service:agent-2", "model-coding", 3)
		clk.Advance(time.Second)
		d3 := admitCoding(t, q, "service:agent-3", "model-coding", 3)
		clk.Advance(time.Second)

		for i, want := range []string{d1, d2, d3} {
			if id, out := dispatchAccept(t, q); out != OfferAccepted || id != want {
				t.Fatalf("dispatch %d = (%s,%v), want (%s, OfferAccepted) (no delegate cap exists; pure priority dispatches all three in FIFO order)",
					i+1, id, out, want)
			}
		}

		// Positive contrast: a background label behaves identically (the label
		// creates no hold either way).
		bg := admitLabeled(t, q, "service:bg", "bg.bg", "background.maintenance", 3)
		if id, out := dispatchAccept(t, q); out != OfferAccepted || id != bg {
			t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) (label creates no hold)", id, out, bg)
		}
	})
}
