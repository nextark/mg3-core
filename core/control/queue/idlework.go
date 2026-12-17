package queue

import (
	"log"
	"sort"
	"sync"
)

// Idle with work (INV-queue-27, docs/QUEUE_PLAN.md R9 and §7 Packet E).
//
// Operator 2026-11-25, ruling 5: "I never want to see something get stuck
// that could run because it is idle". The queue measures every second a chain
// entry spends free while eligible work waits for it, names the job and the
// hold that keeps it, and says so loudly once the spell passes the alarm.
//
// At the end of every Dispatch pass, whichever lane ran it, each entry e is
// IDLE WITH WORK while its offer channel is free for some queued job j whose
// chain contains e (LLM: EntryFree(e) and not EntryHeld(e, j.Priority);
// render: RenderEntryFree(e, j.Executor, j.Priority)) and j is in no
// correctness hold. A spell starts at the first pass where that holds
// and ends at the first pass where it no longer does (an accept makes e busy,
// so it ends the spell). The spell names the best such job by preferredOver
// and that job's hold from the same pass (WaitHold's reason), or `none`: a
// free entry whose best waiting job no hold names is a scheduler defect.
//
// A (chain entry, runtime) the accept-then-fail breaker demoted (INV-queue-25)
// is not free for that job: the walk reads it exactly like a busy entry, and
// its own evidence line names it.
//
// Policy holds are bounded (INV-queue-7). The short ones (the turn gap, the
// residency deferral, the refusal cooldown) end below the alarm
// (queue.idle_with_work_alarm_secs, default 120 s). The ones bounded by the
// job's band window (runtime_group_deferred, p1_demand_deferred,
// elastic_deferred) can outlast it: their spell reaches the alarm and its
// line names the hold, which is the queue working as ruled. Only `none` over
// the alarm is a defect. A P1 cool-off lease holds the card (the entry is
// held, not free) and never counts.

// IdleSpell is one entry's standing idle-with-work spell.
type IdleSpell struct {
	// Entry is the chain entry that is free with work.
	Entry string
	// Since is when the spell started (unix seconds).
	Since float64
	// JobID and Priority name the best waiting job by the dispatch order.
	JobID    string
	Priority int
	// Hold is that job's hold in the last pass (WaitHold.Reason), or
	// IdleHoldNone.
	Hold string
}

// IdleHoldNone is the hold of a spell whose best job no hold names: nothing
// in the queue's own vocabulary explains why it does not run (a scheduler
// defect).
const IdleHoldNone = "none"

// idleLogEvery is the cadence of the entry_idle_with_work line while a spell
// is over the alarm (the plan's "once per minute").
const idleLogEvery = 60.0

// idleSpan is one ended spell, kept a day for the metrics' 24 h sum.
type idleSpan struct {
	entry      string
	start, end float64
}

// idleTracker is the per-entry spell state. Its mutex is a leaf: nothing is
// called while it is held.
type idleTracker struct {
	mu     sync.Mutex
	spells map[string]*IdleSpell
	logged map[string]float64 // entry -> when its alarm line was last written
	ended  []idleSpan         // the spells that ended in the last day, oldest first
}

func newIdleTracker() *idleTracker {
	return &idleTracker{spells: map[string]*IdleSpell{}, logged: map[string]float64{}}
}

// observe folds one pass's candidates (entry -> the best waiting job's spell
// fields, Since unset) into the spells, and answers the spells whose alarm
// line is due now. alarm is the alarm in seconds.
func (t *idleTracker) observe(cands map[string]IdleSpell, now, alarm float64) []IdleSpell {
	t.mu.Lock()
	defer t.mu.Unlock()
	for e, s := range t.spells {
		if _, still := cands[e]; still {
			continue
		}
		t.ended = append(t.ended, idleSpan{entry: e, start: s.Since, end: now})
		delete(t.spells, e)
		delete(t.logged, e)
	}
	var due []IdleSpell
	for e, c := range cands {
		s, ok := t.spells[e]
		if !ok {
			s = &IdleSpell{Entry: e, Since: now}
			t.spells[e] = s
		}
		s.JobID, s.Priority, s.Hold = c.JobID, c.Priority, c.Hold
		if now-s.Since >= alarm && now-t.logged[e] >= idleLogEvery {
			t.logged[e] = now
			due = append(due, *s)
		}
	}
	cut := 0
	for cut < len(t.ended) && now-t.ended[cut].end > metricsDaySecs {
		cut++
	}
	if cut > 0 {
		t.ended = append([]idleSpan(nil), t.ended[cut:]...)
	}
	sort.Slice(due, func(i, k int) bool { return due[i].Entry < due[k].Entry })
	return due
}

// current answers the standing spells, by entry.
func (t *idleTracker) current() []IdleSpell {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]IdleSpell, 0, len(t.spells))
	for _, s := range t.spells {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Entry < out[k].Entry })
	return out
}

// secs24h answers, per entry, the seconds it spent idle with work in the
// last day: the ended spells' overlap with the day plus the standing spell's.
func (t *idleTracker) secs24h(now float64) map[string]float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := now - metricsDaySecs
	out := map[string]float64{}
	for _, sp := range t.ended {
		if d := sp.end - max(sp.start, from); d > 0 {
			out[sp.entry] += d
		}
	}
	for e, s := range t.spells {
		out[e] += now - max(s.Since, from)
	}
	return out
}

// IdleWithWork answers the standing idle-with-work spells, one per entry,
// sorted by entry (INV-queue-27). Empty: no entry is free with eligible work.
func (q *Queue) IdleWithWork() []IdleSpell { return q.idle.current() }

// observeIdle is the end of a Dispatch pass: it reads each entry's offer
// channel now (after the pass's own offer, so an accept has made its entry
// busy) against the pass's queued jobs, and folds the result into the spells.
// A seam that answers no entry availability (a plain CardAdmit) observes
// nothing.
func (q *Queue) observeIdle(seam CardAdmit, pass passView) {
	ea, ok := seam.(EntryAdmit)
	if !ok {
		return
	}
	held := func(string, int) bool { return false }
	if eh, ok := seam.(EntryHold); ok {
		held = eh.EntryHeld
	}
	now := float64(q.clock.Now().Unix())
	rs := renderSeamFor(seam)
	free := map[string]bool{}
	best := map[string]Job{}
	for _, j := range pass.queued {
		// A job in a correctness hold cannot run anywhere; a job the deploy
		// drain holds (maintenance_hold, INV-queue-24) waits on purpose for a
		// bounded, announced window (operator 2026-11-25: "it should be able to
		// see a drain ... this was a false positive"). Neither makes an entry
		// idle with work.
		if pass.correctness[j.JobID] || pass.waits[j.JobID].Reason == string(MaintenanceHold) {
			continue
		}
		for _, e := range q.order.chainsFor(j) {
			if e == "" {
				continue
			}
			if j.IsRender() {
				// A render job's offer channel is the render lane's
				// (QUEUE_PLAN §7: RenderEntryFree).
				if !rs.free(e, j.Executor, j.Priority) || q.order.entryDemoted(j, e) {
					continue
				}
			} else {
				f, read := free[e]
				if !read {
					f = ea.EntryFree(e)
					free[e] = f
				}
				// An entry the job does not fit (INV-queue-15's fit
				// clause, fit.go) cannot serve it: not idle for it.
				if !f || held(e, j.Priority) || q.order.entryDemoted(j, e) || !q.order.fitsOn(j, e) {
					continue
				}
			}
			if b, ok := best[e]; !ok || q.order.preferredOver(j, b, now) {
				best[e] = j
			}
		}
	}
	cands := make(map[string]IdleSpell, len(best))
	for e, j := range best {
		hold := pass.waits[j.JobID].Reason
		if hold == "" {
			hold = IdleHoldNone
		}
		cands[e] = IdleSpell{Entry: e, JobID: j.JobID, Priority: j.Priority, Hold: hold}
	}
	for _, s := range q.idle.observe(cands, now, float64(q.reg.IdleWithWorkAlarmSecs())) {
		log.Printf("entry_idle_with_work entry=%s secs=%d job=%s priority=%d hold=%s",
			s.Entry, int64(now-s.Since), s.JobID, s.Priority, s.Hold)
	}
}
