package queue

import (
	"log"
	"sort"
	"sync"
)

// Idle with work (INV-queue-27, §7 Packet E).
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
// FLIP-AWARENESS: a spell PAUSES — it neither accumulates nor alarms — while
// the entry is mid-flip (a runtime change in flight: the loaded profile
// reports nothing, or the entry's loaded runtime changed since the previous
// pass). The flip is the queue's own model swap, not work the scheduler owes
// the entry; counting it as idle-with-work produced false-positive
// incidents. The spell RESUMES once the entry is free with no flip in flight
// (its accumulated total keeps its original start — the paused span simply
// does not count). The flip state is read through the same loaded-runtime
// observation the switch log already reads (`q.order.switches.observe`'s feed,
// observeRank).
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
	// Since is when the spell's accumulated span started (unix seconds):
	// the spell's first pass. A pause never moves it.
	Since float64
	// JobID and Priority name the best waiting job by the dispatch order.
	JobID    string
	Priority int
	// Hold is that job's hold in the last pass (WaitHold.Reason), or
	// IdleHoldNone.
	Hold string
}

// idleDue is one entry's crossed alarm line: the spell that crossed the
// alarm, and the ACCUMULATED flip-excluded seconds that crossed it (the
// alarm line's own figure — the wall-clock span since the spell's start
// would count the paused (mid-flip) span back in.
type idleDue struct {
	spell IdleSpell
	secs  float64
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
	spells map[string]*idleSpellState
	logged map[string]float64 // entry -> when its alarm line was last written
	ended  []idleSpan         // the spells that ended in the last day, oldest first
}

// idleSpellState is one entry's spell accumulation state: the spell's
// fields plus the flip pause's bookkeeping . `paused` says the entry is
// mid-flip right now: while it stands the spell accumulates nothing and no
// alarm line is due; `acc` is the seconds accumulated up to the spell's last
// counting pass, and `spell.Since` the stamp the accumulated span runs from.
// `lastAt` is the clock of the last pass that folded this spell. The
// accumulated span is [Since, last counting pass]; a paused spell's end is
// its last counting pass, never the read or the spell-end instant.
type idleSpellState struct {
	spell  IdleSpell
	acc    float64 // seconds accumulated up to the last counting pass
	lastAt float64 // the clock of the last pass that folded this spell
	paused bool    // mid-flip right now (the entry is not counting)
}

func newIdleTracker() *idleTracker {
	return &idleTracker{spells: map[string]*idleSpellState{}, logged: map[string]float64{}}
}

// observe folds one pass's candidates (entry -> the best waiting job's spell
// fields, Since unset) into the spells, and answers the spells whose alarm
// line is due now. alarm is the alarm in seconds. `flip` names the entries
// mid-flip this pass read (the entry's loaded runtime changed since the
// previous pass, or reports nothing loaded): a candidate on a flipping entry
// PAUSES — it neither accumulates nor alarms; the spell resumes (its
// accumulated total kept)
// once the entry is free with no flip in flight. `now` is the pass's clock;
// a paused pass's accumulation anchor is the last counting pass, so the
// paused span is never counted.
func (t *idleTracker) observe(cands map[string]IdleSpell, flip map[string]bool, now, alarm float64) []idleDue {
	t.mu.Lock()
	defer t.mu.Unlock()
	for e, s := range t.spells {
		if _, still := cands[e]; still {
			continue
		}
		// The candidate is gone: end the spell, keeping the span it
		// accumulated (a paused spell ends at its last counting pass — the
		// paused span never counts).
		t.ended = append(t.ended, idleSpan{entry: e, start: s.spell.Since, end: s.endLocked(now)})
		delete(t.spells, e)
		delete(t.logged, e)
	}
	var due []idleDue
	for e, c := range cands {
		s, ok := t.spells[e]
		if !ok {
			s = &idleSpellState{spell: IdleSpell{Entry: e, Since: now}, lastAt: now}
			t.spells[e] = s
		}
		s.spell.JobID, s.spell.Priority, s.spell.Hold = c.JobID, c.Priority, c.Hold
		paused := flip[e]
		if !paused {
			// Counting: fold the span since the last counting pass into the
			// accumulated total (a brand-new spell's anchor is its start:
			// the spell's own first span counts from the pass it is seen).
			if now > s.lastAt {
				s.acc += now - s.lastAt
			}
		}
		s.paused = paused
		s.lastAt = now
		if paused {
			continue // no accumulation, no alarm line while the flip is in flight
		}
		if s.acc >= alarm && now-t.logged[e] >= idleLogEvery {
			t.logged[e] = now
			// The alarm line's figure is the ACCUMULATED flip-excluded
			// total : the spell crossed the alarm on this count, so
			// the line reports this count — never the wall-clock span
			// since the spell's start, which would count the paused
			// (mid-flip) span back in.
			due = append(due, idleDue{spell: s.spell, secs: s.acc})
		}
	}
	cut := 0
	for cut < len(t.ended) && now-t.ended[cut].end > metricsDaySecs {
		cut++
	}
	if cut > 0 {
		t.ended = append([]idleSpan(nil), t.ended[cut:]...)
	}
	sort.Slice(due, func(i, k int) bool { return due[i].spell.Entry < due[k].spell.Entry })
	return due
}

// endLocked answers the spell's accumulated end for its ended span: a paused
// spell ends at its last counting pass (the paused span never counts); a
// standing one ends at `now`. The caller holds t.mu.
func (s *idleSpellState) endLocked(now float64) float64 {
	if s.paused {
		return s.lastAt
	}
	return now
}

// current answers the standing spells, by entry.
func (t *idleTracker) current() []IdleSpell {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]IdleSpell, 0, len(t.spells))
	for _, s := range t.spells {
		out = append(out, s.spell)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Entry < out[k].Entry })
	return out
}

// secs24h answers, per entry, the seconds it spent idle with work in the
// last day: the ended spells' overlap with the day plus the standing spell's
// accumulated span (a paused entry contributes its accumulated total only —
// the flip's time never counts.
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
		span := s.acc
		if !s.paused && now > s.lastAt {
			span += now - s.lastAt
		}
		if span > 0 {
			out[e] += span
		}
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
				// (core/control/queue/PLAN.md §7: RenderEntryFree).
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
	// Flip awareness: an entry mid-flip — its loaded runtime changed or
	// was first observed since the previous pass, or reports nothing loaded —
	// pauses its spell instead of counting the flip's time as
	// idle-with-work. The read is the queue's own loaded-runtime observation
	// (the ProfileReadiness seam observeRank feeds through
	// `q.order.switches.observe`), refreshed once per dispatch pass before
	// this read.
	flip := q.order.flipInFlight()
	for _, d := range q.idle.observe(cands, flip, now, float64(q.reg.IdleWithWorkAlarmSecs())) {
		// secs is the spell's ACCUMULATED flip-excluded total: the
		// figure the alarm crossed on. The wall-clock span since the spell's
		// start would count the paused (mid-flip) span back in — the row's
		// own words ("the alarm lines stop counting flip time as idle").
		log.Printf("entry_idle_with_work entry=%s secs=%d job=%s priority=%d hold=%s",
			d.spell.Entry, int64(d.secs), d.spell.JobID, d.spell.Priority, d.spell.Hold)
	}
}
