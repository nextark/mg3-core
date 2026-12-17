package gateway

import (
	"log"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Entry holds: offers whose answer is already known are not sent (CO-9).
//
// The queue's refusal ladder (INV-queue-8) paces a busy answer that names no
// cause. Two answers name one that only an event can end, and the listener
// holds the entry until that event instead of letting the ladder re-ask:
//
//   - lease_held: the slot's lease acquire met a live holder of the card (the
//     offer_ack's cause). The answer is per priority, so the entry is held for
//     that job's priority and weaker; a strictly stronger job is still
//     offered. The hold lifts when the arbiter reports a hold on that card
//     ended (HoldEnded: a lease released or reaped, a waiting claim withdrawn
//     or lapsed), or at the arbiter's own retry hint carried on the answer —
//     the earliest moment its answer can change without such an end (an idle
//     holder's flip); an answer with no hint holds nothing. An end that lands
//     between the offer and its answer voids the hold: the cause may already
//     be gone.
//   - unreachable: the execution plane's last profile.state lists the remote
//     entry as not answering its probe. Every offer there is held until a
//     report drops it, or the reporting peer departs.
//
// Both are availability (queue.EntryHold): the job keeps its place, age and
// starvation rank, may take a later entry of its chain, and the pumps are
// woken the moment an event lifts a hold (a lapsed hint is the pump's poll,
// like a lapsed refusal cooldown). The only time here is the arbiter's own.
type entryHolds struct {
	mu sync.Mutex
	// lease maps an entry to its lease hold.
	lease map[string]leaseHold
	// jobs maps an entry's waiting-claim refusals by offered job.
	jobs map[string]map[string]time.Time
	// ended counts the hold ends the arbiter reported per card: an offer
	// records the count it went out under, and its busy answer holds the
	// entry only if no end landed meanwhile.
	ended map[string]uint64
	// dark is the set of entries the last profile.state lists unreachable.
	dark map[string]bool
}

// leaseHold is one entry's lease hold: the strongest (lowest) priority the
// arbiter refused with a named holder, until the arbiter's hint. Reason is
// the refusal's substance in the arbiter's own words (2026-12-10,
// FINDINGS-card-a-flip-wedge): the hold's WHY, carried so the queue's view can
// state it beside the cause code.
type leaseHold struct {
	priority int
	until    time.Time
	reason   string
}

// causeUnreachable is the unreachable hold's cause (the entry_hold line's).
const causeUnreachable = "unreachable"

// EntryHeld implements queue.EntryHold.
func (s *StreamListener) EntryHeld(entry string, priority int) bool {
	return s.EntryHoldCause(entry, priority) != ""
}

// EntryHoldCause implements queue.EntryHoldCause: the cause the entry is held
// for at priority (lease_held, unreachable), "" when it is not held.
func (s *StreamListener) EntryHoldCause(entry string, priority int) string {
	h := &s.holds
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dark[entry] {
		return causeUnreachable
	}
	l, ok := h.lease[entry]
	if !ok {
		return ""
	}
	if !s.clk.Now().Before(l.until) {
		delete(h.lease, entry) // the arbiter's hint lapsed: ask again
		return ""
	}
	if priority >= l.priority {
		return wire.OfferCauseLeaseHeld
	}
	return ""
}

// EntryUnreachable implements the wake receipt's read (Server's
// EntryReachability): whether the plane's last profile.state lists the entry
// unreachable. It is the unreachable hold alone — a lease hold is per
// priority and says nothing about the endpoint.
func (s *StreamListener) EntryUnreachable(entry string) bool {
	h := &s.holds
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dark[entry]
}

// JobEntryHeld reports a waiting-claim refusal scoped to this job and entry.
func (s *StreamListener) JobEntryHeld(entry, jobID string) bool {
	h := &s.holds
	h.mu.Lock()
	defer h.mu.Unlock()
	return s.clk.Now().Before(h.jobs[entry][jobID])
}

// HoldEnded is the arbiter's report that a hold on card ended
// (arbiter.SetHoldEnded): the entry's lease hold lifts and the pumps wake.
func (s *StreamListener) HoldEnded(card string) {
	h := &s.holds
	h.mu.Lock()
	if h.ended == nil {
		h.ended = map[string]uint64{}
	}
	h.ended[card]++
	_, held := h.lease[card]
	delete(h.lease, card)
	jobHeld := len(h.jobs[card]) != 0
	delete(h.jobs, card)
	h.mu.Unlock()
	if held || jobHeld {
		log.Printf("entry_hold_lifted entry=%s cause=%s event=hold_ended", card, wire.OfferCauseLeaseHeld)
		s.q.Wake()
	}
}

// holdEpoch is the count of hold ends on entry's card an offer goes out under.
func (s *StreamListener) holdEpoch(entry string) uint64 {
	h := &s.holds
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ended[entry]
}

// EntryHoldDetail implements queue.EntryHoldDetail (display, 2026-12-10,
// FINDINGS-card-a-flip-wedge): the hold's substance in the arbiter's own words
// beside its cause code, "" when the entry is not held or the hold carried no
// detail. Read for display only — the hold ladder keys on the cause alone.
func (s *StreamListener) EntryHoldDetail(entry string, priority int) string {
	h := &s.holds
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dark[entry] {
		return ""
	}
	l, ok := h.lease[entry]
	if !ok {
		return ""
	}
	if !s.clk.Now().Before(l.until) {
		return ""
	}
	if priority >= l.priority {
		return l.reason
	}
	return ""
}

// noteBusyCause records the hold a busy answer's cause names. epoch is the
// count the offer went out under; a hold end since then voids the hold.
func (s *StreamListener) noteBusyCause(entry, jobID string, priority int, epoch uint64, ack wire.OfferAck) {
	cause := ack.Cause
	if entry == "" || cause != wire.OfferCauseLeaseHeld || ack.RetryAfterSecs <= 0 {
		return
	}
	until := s.clk.Now().Add(time.Duration(ack.RetryAfterSecs) * time.Second)
	h := &s.holds
	h.mu.Lock()
	if h.ended[entry] != epoch {
		h.mu.Unlock()
		log.Printf("entry_hold_void entry=%s cause=%s job=%s event=hold_ended_before_answer", entry, cause, jobID)
		return
	}
	if ack.Reason == wire.LeaseReasonHigherPriorityWaiter {
		// A waiting claim bars this request. An equal-band coder or a job
		// covered by a different arbiter exception may still take the card.
		if h.jobs == nil {
			h.jobs = make(map[string]map[string]time.Time)
		}
		jobs := h.jobs[entry]
		if jobs == nil {
			jobs = make(map[string]time.Time)
			h.jobs[entry] = jobs
		}
		now := s.clk.Now()
		for id, deadline := range jobs {
			if !now.Before(deadline) {
				delete(jobs, id)
			}
		}
		jobs[jobID] = until
		h.mu.Unlock()
		log.Printf("job_entry_hold entry=%s job=%s priority=%d retry_after_secs=%d reason=%q", entry, jobID, priority, ack.RetryAfterSecs, ack.Reason)
		return
	}
	if h.lease == nil {
		h.lease = map[string]leaseHold{}
	}
	l, ok := h.lease[entry]
	if ok && l.priority < priority {
		priority = l.priority // a stronger refusal already stands
	}
	h.lease[entry] = leaseHold{priority: priority, until: until, reason: ack.Reason}
	h.mu.Unlock()
	if !ok || l.priority != priority {
		// The reason rides beside the cause (2026-12-10, FINDINGS-card-1-flip-
		// wedge): a hold readable as WHY, not only as a code. Quoted because
		// the arbiter's own words carry spaces; absent when it named none.
		if ack.Reason != "" {
			log.Printf("entry_hold entry=%s cause=%s priority=%d job=%s retry_after_secs=%d reason=%q", entry, cause, priority, jobID, ack.RetryAfterSecs, ack.Reason)
		} else {
			log.Printf("entry_hold entry=%s cause=%s priority=%d job=%s retry_after_secs=%d", entry, cause, priority, jobID, ack.RetryAfterSecs)
		}
	}
}

// setUnreachable replaces the set of entries held unreachable with the
// plane's report; an entry that left it wakes the pumps.
func (s *StreamListener) setUnreachable(entries []string) {
	next := make(map[string]bool, len(entries))
	for _, e := range entries {
		next[e] = true
	}
	h := &s.holds
	h.mu.Lock()
	prev := h.dark
	h.dark = next
	h.mu.Unlock()
	lifted := false
	for e := range prev {
		if !next[e] {
			lifted = true
			log.Printf("entry_hold_lifted entry=%s cause=%s event=profile_state", e, causeUnreachable)
		}
	}
	for e := range next {
		if !prev[e] {
			log.Printf("entry_hold entry=%s cause=%s event=profile_state", e, causeUnreachable)
		}
	}
	if lifted {
		s.q.Wake()
	}
}
