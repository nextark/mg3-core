package queue

// D42 — the terminal-occupant clear (the 2026-12-10 15:08:09 live wedge): a
// model-q job was capacity_held because a model-q4 job that had just logged
// p1_turn_result (terminal in the queue's durable store) was still in the
// seam's occupant set (occ=[…]) — the seam's marks lag the queue's terminal
// writes by one pass until the listener self-heals. The queue's durable truth
// wins: a terminal occupant (done/error/cancelled in the queue store) reads as
// CLEARED from the capacity/budget gates.
//
// The fix lives in the BUDGET gate: budgetRoom's two occupant loops skip
// terminal occupants (the queue's durable truth wins over the seam mark), and
// liveOccupantCount verifies an entry's occupant count against the store. The
// capacity gate's load read stays the seam's OWN count: the listener's
// EntryLoad already self-heals terminal marks (it reads the same reconciledMarks
// set as EntryJobs), so in production the two reads never disagree and no wrap
// is needed — overriding the seam's load would steal the seam's authority on
// seams whose raw count legitimately differs from the set (the
// TestCapacityRefusalIsNamedAndObservable contract). The serial floor (cap <= 1)
// is UNCHANGED — a busy serial entry still takes nothing; the live wedge was a
// capacity-2 model (the model-q4 lane), which this file's registry carries.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// occSeam is the fake EntryAdmit + EntryLoad + EntryOccupant + EntryOccupants
// seam: busy marks the entry, load reports the entry's raw occupancy (the
// seam's lagging truth), occupant reports the entry's first occupant (the
// model-identity read), jobs reports the occupant SET (a missing key reads
// nil: no set truth, a render-busy entry's shape). capOf resolves the job's
// model capacity for the seam's own capacity-aware accept (the real listener's
// read).
type occSeam struct {
	busy     map[string]bool
	load     map[string]int
	occupant map[string]string
	jobs     map[string][]string
	lives    map[string]int // the self-healed live count (nil = the raw load)
	capOf    func(string) int
}

func (s *occSeam) EntryFree(entry string) bool { return !s.busy[entry] }
func (s *occSeam) EntryLoad(entry string) int  { return s.load[entry] }
func (s *occSeam) EntryJob(entry string) (string, bool) {
	id, ok := s.occupant[entry]
	if !ok || id == "" {
		return "", false
	}
	return id, true
}
func (s *occSeam) EntryJobs(entry string) []string {
	return s.jobs[entry] // a missing key reads nil: no set truth
}
func (s *occSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	if s.busy[entry] {
		// The capacity-aware accept (the real listener's): a busy entry takes
		// another job only while the JOB's model admits more concurrent
		// generations than the entry's LIVE occupant count. The live count is
		// the seam's own self-healed read (a mark whose job is terminal in the
		// queue's store reads as not occupying — reconciledMarks): the fake
		// carries it as liveCount, which the tests set to the same figure the
		// queue's gate reads.
		if s.capOf != nil && s.capOf(d.Persona) > 1 && s.liveCount(entry) < s.capOf(d.Persona) {
			return OfferAccepted
		}
		return OfferBusy
	}
	return OfferAccepted
}

// liveCount is the seam's self-healed live occupant count on an entry: the
// marks whose jobs are NOT terminal in the queue's store. The tests set it;
// the default is the raw load (the seam's lagging truth).
func (s *occSeam) liveCount(entry string) int {
	if s.lives != nil {
		if n, ok := s.lives[entry]; ok {
			return n
		}
	}
	return s.load[entry]
}
func (s *occSeam) Offer(d wire.Dispatched) OfferOutcome { return OfferAccepted }
func (s *occSeam) Cancel(jobID string) error            { return nil }

// TestTerminalOccupantIsClearedFromCapacity: the live wedge. The seam is busy
// with load=1 and its occupant set is [doneJob] — a job the queue's store says
// is DONE (it logged p1_turn_result; the seam's mark lags one pass). On a
// capacity-2 entry the new job's verified live count is 0: the entry has spare
// concurrency and it dispatches. FAILS TODAY (the gate charges load=1 and the
// seam's own accept refuses it).
func TestTerminalOccupantIsClearedFromCapacity(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	q := newFromStore(reg, newTempStore(t, "termocc"), Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })

	// The occupant: admitted, accepted onto the entry, and COMPLETED — its
	// durable status is done while the seam still carries it.
	occ := admitQueued(t, q, "svc:occ", "model-coding", 3)
	if _, err := q.markRunning(occ, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	if _, err := q.Complete(occ, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got := status(t, q, occ); got != StatusDone {
		t.Fatalf("occupant status = %v, want done", got)
	}

	seam := &occSeam{
		busy:     map[string]bool{entry: true}, // the seam's lagging truth
		load:     map[string]int{entry: 1},     // the seam's raw count: 1 (the terminal mark)
		occupant: map[string]string{entry: occ},
		jobs:     map[string][]string{entry: {occ}},
		// The listener's self-heal: the terminal mark reads as NOT occupying
		// (reconciledMarks drops terminal marks), so the seam's own accept
		// reads the entry at 0 live occupants — the same figure the queue's
		// gate reads after the D42 clear.
		lives: map[string]int{entry: 0},
		capOf: func(persona string) int {
			if m, ok := reg.ModelForPersona(persona); ok {
				return m.MaxConcurrentJobs()
			}
			return 1
		},
	}

	// The new P3 job: its chain entry is the seam-busy entry. With the fix the
	// verified live count is 0 (the occupant is terminal in the store): the
	// capacity gate reads load 0 < cap 2 and the job dispatches. FAILS TODAY.
	newJob := admitQueued(t, q, "svc:new", "model-coding", 3)
	d, out, err := q.Dispatch(seam)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if d.JobID != newJob || out != OfferAccepted {
		t.Fatalf("dispatch = (%q, %v), want the new job accepted (the terminal occupant is cleared)", d.JobID, out)
	}
}

// TestTerminalOccupantNegativeTheLiveOneStillHolds: a RUNNING occupant is not
// terminal — the entry's live load stands and the new job is held exactly as
// before. The incoming job is a NON-CODER (model-chat): the within-P1 concurrency
// rank refuses a non-coder join over a live non-coder occupant when coders are
// queued, and the capacity gate's load read charges the live occupant — the
// D42 clear changes nothing for a live mark.
func TestTerminalOccupantNegativeTheLiveOneStillHolds(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	q := newFromStore(reg, newTempStore(t, "termocc-live"), Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })

	// The live occupant: a RUNNING model-chat (non-coder) job.
	occ := admitQueued(t, q, "svc:occ", "model-chat", 3)
	if _, err := q.markRunning(occ, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	seam := &occSeam{
		busy:     map[string]bool{entry: true},
		load:     map[string]int{entry: 1},
		occupant: map[string]string{entry: occ},
		jobs:     map[string][]string{entry: {occ}},
		// The listener's self-heal: a LIVE mark stays (the job is running), so
		// the seam's own accept reads 1 live occupant.
		lives: map[string]int{entry: 1},
		capOf: func(persona string) int {
			if m, ok := reg.ModelForPersona(persona); ok {
				return m.MaxConcurrentJobs()
			}
			return 1
		},
	}
	// A queued coder (the concurrency rank's trigger) and a new non-coder
	// incoming job.
	admitQueued(t, q, "svc:coder", "model-coding", 3)
	newJob := admitQueued(t, q, "svc:new", "model-chat", 3)
	d, out, err := q.Dispatch(seam)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if out == OfferAccepted {
		t.Fatalf("dispatch accepted %q over a LIVE occupant — the live one stands", d.JobID)
	}
	if got := status(t, q, newJob); got != StatusQueued {
		t.Fatalf("status = %v, want queued (the live occupant holds the entry)", got)
	}
}

// TestTerminalOccupantNegativeNoOccupantSetIsUnchanged: a seam WITHOUT the
// occupant set (no EntryJobs truth — a render-busy entry or a plain seam)
// keeps the seam's raw count exactly: the fix changes nothing there.
func TestTerminalOccupantNegativeNoOccupantSetIsUnchanged(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	q := newFromStore(reg, newTempStore(t, "termocc-noset"), Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })

	occ := admitQueued(t, q, "svc:occ", "model-coding", 3)
	if _, err := q.markRunning(occ, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	if _, err := q.Complete(occ, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	// A seam with EntryLoad but NO EntryJobs (the raw load stands): the
	// finished job's stale mark still charges the entry (today's behavior).
	// The loadSeam carries no EntryJobs method, so the queue never wraps its
	// load: raw 1 < cap 2 would admit at the GATE, but the seam's own accept
	// refuses at the raw load — the unchanged behavior.
	seam := &loadSeam{busy: map[string]bool{entry: true}, load: map[string]int{entry: 1}, occupant: map[string]string{}, reg: reg}
	newJob := admitQueued(t, q, "svc:new", "model-coding", 3)
	d, out, err := q.Dispatch(seam)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if out == OfferAccepted {
		t.Fatalf("dispatch accepted %q with no occupant-set truth — the raw load must stand", d.JobID)
	}
	if got := status(t, q, newJob); got != StatusQueued {
		t.Fatalf("status = %v, want queued", got)
	}
}

// TestBudgetRoomSkipsTerminalOccupants: the FIX-C skip itself, exercised
// directly at the budget gate (the dispatch shapes above are decided by the
// capacity gate before the budget gate reads, so the skip needs its own
// harness). One 512K coder runs, a 512K coder queues (the incoming), and the
// occupant set carries a DONE coder whose context charge would blow the budget
// (512 + 512 + 512 = 1536K > 768K). WITHOUT the D42 skip the gate charges the
// terminal occupant and refuses; WITH it the terminal occupant is cleared and
// the budget holds (512 + 512 = 1024K... the 768K budget: 512 running + 512
// incoming = 1024 > 768 — so use the 256K shapes instead: 256 running + 256
// incoming = 512 <= 768, and a terminal 512K occupant would make 1024 > 768).
func TestBudgetRoomSkipsTerminalOccupants(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	q, seam, _ := rankHarness(t, "budget-termocc")

	// The live occupant: a 256K coder running (its charge is in the budget).
	mid := admitSess(t, q, "svc:mid", "mid", "ses-mid", 1)
	if _, err := q.markRunning(mid, entry); err != nil {
		t.Fatalf("markRunning mid: %v", err)
	}
	setOccupant(t, q, seam, mid)

	// The terminal occupant: a 512K coder that COMPLETED — done in the store,
	// still in the seam's set (the lagging mark). Its 512K charge would put
	// committed at 256 + 512 + 256 = 1024K > the 768K budget.
	done := admitSess(t, q, "svc:done", "big", "ses-done", 1)
	if _, err := q.markRunning(done, entry); err != nil {
		t.Fatalf("markRunning done: %v", err)
	}
	if _, err := q.Complete(done, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	seam.occupants[entry] = append(seam.occupants[entry], done)

	// The incoming: a different conversation's 256K coder. Plain budget with
	// the terminal occupant CLEARED: 256 live + 256 incoming = 512K <= 768K —
	// admitted. Without the D42 skip the terminal 512K is charged and the gate
	// refuses (1024K > 768K).
	in := admitSess(t, q, "svc:in", "mid", "ses-in", 1)
	inJ := mustGet(t, q, in)
	if !q.budgetRoom(inJ, entry, seam.EntryJobs) {
		t.Fatal("budgetRoom(incoming) = false (refused), want true — the terminal occupant must be CLEARED from the budget (D42); without the skip its 512K charge blows the 768K budget")
	}
}

// TestBudgetRoomRankSkipsTerminalNonCoderOccupant: the SECOND budgetRoom skip
// (the within-P1 concurrency rank's occupant loop). One non-coder (qc) runs and
// COMPLETES — terminal in the store, still in the seam's set (the lagging
// mark); a coder queues (the cap's trigger); a second non-coder joins. WITHOUT
// the D42 skip the terminal non-coder counts as a live occupant and the cap
// fires (refused); WITH it the occupant is cleared and the join is admitted on
// the plain budget.
func TestBudgetRoomRankSkipsTerminalNonCoderOccupant(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	q, seam, _ := rankHarness(t, "budget-rank-termocc")

	// The terminal occupant: a non-coder that ran and completed.
	qc := admitSess(t, q, "svc:qc1", "qc", "ses-qc1", 1)
	if _, err := q.markRunning(qc, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	if _, err := q.Complete(qc, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	seam.busy[entry] = true
	seam.load[entry] = 1
	seam.occupant[entry] = qc
	seam.occupants[entry] = append(seam.occupants[entry], qc)

	// A queued coder (the cap's trigger).
	_ = admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A second non-coder joins: the terminal non-coder occupant must be
	// CLEARED, so the cap does not fire and the join is admitted on the plain
	// budget.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)
	qc2j := mustGet(t, q, qc2)
	if !q.budgetRoom(qc2j, entry, seam.EntryJobs) {
		t.Fatal("budgetRoom(second non-coder) = false (refused), want true — the terminal non-coder occupant must be CLEARED (D42); without the skip it counts as a live non-coder and the concurrency cap fires")
	}
}

// TestLiveOccupantCountHelper: the helper's own contract — the verified count,
// known=false when the seam carries no set (nil reader, nil set), terminal
// occupants never counted, unreadable ids not counted. The cancelled member of
// Status.terminal() is the predicate's own contract (store.go); the two live
// shapes here cover the running and done arms.
func TestLiveOccupantCountHelper(t *testing.T) {
	t.Parallel()
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "liveocc"), Options{})
	t.Cleanup(func() { _ = q.Close() })

	// nil reader: unknown.
	if _, ok := q.liveOccupantCount(nil, entry); ok {
		t.Fatal("a nil reader must read unknown")
	}
	// nil set: unknown (a render-busy entry's shape).
	if _, ok := q.liveOccupantCount(func(string) []string { return nil }, entry); ok {
		t.Fatal("a nil set must read unknown")
	}
	// A mixed set: one running, one done (terminal), one unreadable id.
	run := admitQueued(t, q, "svc:run", "model-coding", 3)
	if _, err := q.markRunning(run, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	done := admitQueued(t, q, "svc:done", "model-coding", 3)
	if _, err := q.markRunning(done, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	if _, err := q.Complete(done, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	n, ok := q.liveOccupantCount(func(string) []string {
		return []string{run, done, "no-such-job"}
	}, entry)
	if !ok {
		t.Fatal("a present set must read known")
	}
	if n != 1 {
		t.Fatalf("live count = %d, want 1 (only the running occupant; the done one and the unreadable id are cleared)", n)
	}
}
