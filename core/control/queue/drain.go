package queue

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// The deploy drain (INV-queue-24; operator 2026-11-25: "yes" to `mgctl
// deploy` making its own gap). A core restart kills every running job
// (`worker_restarted`), so a deploy waits for a moment when no P1-P4 job
// runs; on a busy host that moment did not come for 10 h. While a drain
// stands, every queued job below band 1 waits in the MaintenanceHold policy
// hold: nothing new starts at P2-P5, the running jobs finish (his rule 1: a
// running job is never interrupted) and band 1 (a person waiting now,
// docs/an internal design note) dispatches as ever.
//
// The drain lives in this process's memory only: the control restart the
// deploy performs ends it. A drain whose deployer died ends at its own
// deadline, which may not pass the shortest window of a held band
// (min W(2..5), P2's 15 min by default; INV-queue-7: a policy hold is bounded
// by its band's window), and the hold gate releases each job at its own
// band's window anyway.

// drainSpareBand is the band a drain never holds: band 1 is real time, a
// person waiting now (docs/an internal design note).
const drainSpareBand = 1

// Drain refusals (the gateway maps each to a 400 with this code).
var (
	ErrDrainReason   = errors.New("drain_reason_missing")
	ErrDrainPast     = errors.New("drain_until_not_future")
	ErrDrainBound    = errors.New("drain_past_starvation_bound")
	ErrDrainConflict = errors.New("drain_freeze_active")
)

// DrainStatus is the standing drain: when it began, when it ends, who asked.
// The zero value is "no drain".
type DrainStatus struct {
	Active    bool
	Since     time.Time
	Until     time.Time
	Reason    string
	FreezeAll bool
}

// drainHold is the orderer's drain state (zero value: none).
type drainHold struct {
	mu     sync.Mutex
	status DrainStatus
}

// standing returns the drain while it stands at now.
func (d *drainHold) standing(now time.Time) (DrainStatus, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.status.Active || !now.Before(d.status.Until) {
		return DrainStatus{}, false
	}
	return d.status, true
}

// Drain holds every queued job below band 1 until `until` (INV-queue-24). A
// drain standing already is replaced (the one deployer holds the deploy lock,
// so a second call is that deployer moving its own deadline). The deadline
// must lie in the future and within the shortest window of the bands it holds
// (min W(2..5), QUEUE_PLAN A.2-10).
func (q *Queue) Drain(until time.Time, reason string) (DrainStatus, error) {
	return q.setDrain(until, reason, false)
}

func (q *Queue) FreezeForDeploy(until time.Time, reason string) (DrainStatus, error) {
	return q.setDrain(until, reason, true)
}

func (q *Queue) setDrain(until time.Time, reason string, freeze bool) (DrainStatus, error) {
	q.deployMu.Lock()
	defer q.deployMu.Unlock()
	if active := q.DrainStatus(); active.FreezeAll && (!freeze || active.Reason != reason) {
		return DrainStatus{}, ErrDrainConflict
	}
	now := q.clock.Now()
	if reason == "" {
		return DrainStatus{}, ErrDrainReason
	}
	if !until.After(now) {
		return DrainStatus{}, fmt.Errorf("%w: until %s is not after now %s", ErrDrainPast,
			until.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if span := until.Sub(now); freeze {
		// Explicit maintenance blocks all dispatch until verification or the
		// deadline. Normal per-job aging must not open it during a restart.
		if span > 31*time.Minute {
			return DrainStatus{}, fmt.Errorf("%w: deploy freeze exceeds 31m", ErrDrainBound)
		}
	} else if band, secs := q.shortestHeldWindow(); span > time.Duration(secs)*time.Second {
		return DrainStatus{}, fmt.Errorf("%w: %s is longer than the P%d window (%ds), the shortest of a held band",
			ErrDrainBound, span.Round(time.Second), band, secs)
	}
	// A deployer moving its own deadline keeps the hold's start: the hold's
	// age, and with it the band-window bound of a held job (INV-queue-7),
	// runs from the first call, not from each replacement.
	since := now
	if active := q.DrainStatus(); active.Active && active.FreezeAll == freeze {
		since = active.Since
	}
	st := DrainStatus{Active: true, Since: since, Until: until, Reason: reason, FreezeAll: freeze}
	if freeze {
		if err := q.persistDeployFreeze(st); err != nil {
			return DrainStatus{}, err
		}
	}
	q.order.drain.mu.Lock()
	q.order.drain.status = st
	q.order.drain.mu.Unlock()
	log.Printf("queue_drain start until=%s reason=%q", until.UTC().Format(time.RFC3339), reason)
	return st, nil
}

// shortestHeldWindow is the shortest band window a drain holds: min W(b) over
// the bands below drainSpareBand's down to elasticBand (the scale's last),
// and the band that has it (P2 with the
// defaults).
func (q *Queue) shortestHeldWindow() (band, secs int) {
	for b := drainSpareBand + 1; b <= elasticBand; b++ {
		if w := q.bw.BandWaitSecs(b); band == 0 || w < secs {
			band, secs = b, w
		}
	}
	return band, secs
}

// ReleaseDrain ends the standing drain and wakes the dispatch pumps so the
// held work starts at once. It reports whether a drain stood.
func (q *Queue) ReleaseDrain() bool {
	had, err := q.ClearDrain("")
	if err != nil {
		log.Printf("queue_drain release error=%v", err)
	}
	return had
}

// ClearDrain removes a durable freeze before opening admission. A named
// deploy clears only its own freeze; an empty reason is an operator release.
func (q *Queue) ClearDrain(reason string) (bool, error) {
	q.deployMu.Lock()
	defer q.deployMu.Unlock()
	q.order.drain.mu.Lock()
	if q.order.drain.status.FreezeAll {
		if reason != "" && q.order.drain.status.Reason != reason {
			q.order.drain.mu.Unlock()
			return false, ErrDrainConflict
		}
		if err := q.removeDeployFreeze(); err != nil {
			q.order.drain.mu.Unlock()
			return false, err
		}
	} else if reason != "" {
		q.order.drain.mu.Unlock()
		return false, nil
	}
	had := q.order.drain.status.Active && q.clock.Now().Before(q.order.drain.status.Until)
	reason = q.order.drain.status.Reason
	q.order.drain.status = DrainStatus{}
	q.order.drain.mu.Unlock()
	if had {
		log.Printf("queue_drain release reason=%q", reason)
		q.notifyWakes()
	}
	return had, nil
}

// DrainStatus reports the standing drain (Active false when none stands).
func (q *Queue) DrainStatus() DrainStatus {
	st, _ := q.order.drain.standing(q.clock.Now())
	return st
}

// drained reports whether the standing drain holds j now: a job below band 1
// while a drain stands, through the policy-hold gate (INV-queue-7), so a
// drain older than the job's band window releases it whatever its deadline
// says.
func (o *priorityOrderer) drained(j Job, now time.Time) bool {
	st, ok := o.drain.standing(now)
	if !ok {
		return false
	}
	if st.FreezeAll {
		return true
	}
	if j.Priority <= drainSpareBand {
		return false
	}
	return newHoldGate(o.bw).Gate(holdState{Reason: MaintenanceHold, Age: now.Sub(st.Since)}, j.Priority, now).Hold
}
