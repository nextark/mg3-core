package gateway

// The render lane (docs/QUEUE_PLAN.md R8, §5 Packet C; INV-queue-26): the
// render executors' offer channel. The queue ranks render jobs with the LLM
// work (one ordering) and offers a render job here (queue.RenderAdmit, through
// the StreamListener the dispatch pumps pass — no new pump); the lane hands it
// to a waiting executor slot (POST /v1/render/next) after claiming the card
// for it from the arbiter under the job's own stable owner `render:<job_id>`
// (one claim per job, its arrival kept across retries). The slot reports
// progress (each report renews the lease) and the end; a job that stops
// reporting for the card's heartbeat timeout is failed render_stalled and its
// card freed. Between two render jobs of one executor on one card the lease
// parks for the card's managed idle-flip window instead of being released, so
// the LLM resident is not reloaded between them.
//
// State, one mutex: the waiting slots (a slot is waiting, claimed by an offer
// in flight, or done), the running jobs, the parked entries and the entries
// with an offer in flight. Nothing is called under the mutex except map work:
// the arbiter and the queue are read and written outside it.

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// renderOwnerPrefix is the prefix of a render job's claim owner: the claim
// is `render:<job_id>`, stable per job (QUEUE_PLAN C.4).
const renderOwnerPrefix = "render:"

// renderHeartbeatsPerTimeout is how many progress beats the lane asks for per
// heartbeat timeout (QUEUE_PLAN C.5: six, so one late beat never kills a job).
const renderHeartbeatsPerTimeout = 6

// slotState is a waiting slot's lifecycle.
type slotState int

const (
	slotWaiting slotState = iota // listed; an offer may claim it
	slotClaimed                  // an offer is in flight for it: it resolves the slot
	slotDone                     // answered (assigned, timed out, replaced)
)

// renderSlot is one executor slot's long poll.
type renderSlot struct {
	executor, id string
	cards        []string
	ctx          context.Context
	state        slotState
	// ch carries the slot's one answer: an assignment, or nil when a claim
	// in flight came to nothing (the poll then answers as if it timed out).
	ch       chan *renderAssignment
	replaced chan struct{} // closed when a newer poll of the same slot replaces this one
	// answered: an offer resolved the slot and its answer is (being) sent on
	// ch; a poll that times out after this must still read it, or the
	// assignment is lost while the job is marked running (review 2026-11-25).
	answered bool
}

// renderAssignment is the 200 answer of POST /v1/render/next (Appendix A).
type renderAssignment struct {
	JobID         string `json:"job_id"`
	ExternalRef   string `json:"external_ref"`
	Card          string `json:"card"`
	LeaseID       string `json:"lease_id"`
	HeartbeatSecs int    `json:"heartbeat_secs"`
	Model         string `json:"model"`
	Media         string `json:"media"`
	Workflow      string `json:"workflow"`
}

// renderRun is one running render job.
type renderRun struct {
	jobID, entry, leaseID string
	executor, slot        string
	model                 string
	started, lastBeat     time.Time
	cancel                bool
	// adopt: a run rebuilt at control start whose lease the arbiter no
	// longer lists: the first progress post names it.
	adopt bool
}

// renderPark is one entry held between two render jobs of one executor.
type renderPark struct {
	leaseID, executor, runtime string
	deadline                   time.Time
	// claimed: an offer is renewing this park's lease for its job. The
	// sweeper leaves a claimed park alone: lapsed and released in that
	// window, the lease was taken from under the job the renewal had just
	// been granted for (2026-12-01).
	claimed bool
}

type slotKey struct{ executor, id string }

// RenderLane is the render executors' offer channel and the state behind the
// render routes. Construct with newRenderLane (the gateway Server does).
type RenderLane struct {
	reg  *config.Registry
	q    *queue.Queue
	arb  *arbiter.Arbiter
	clk  Clock
	call func(leaseAction, arbiter.Request) arbiter.Result
	pid  int

	mu       sync.Mutex
	waiting  []*renderSlot
	running  map[string]*renderRun
	bySlot   map[slotKey]string // a slot's running job
	parked   map[string]*renderPark
	offering map[string]bool   // entries with an offer in flight
	refused  map[string]string // entry -> the last refusal's cause (display)
	refusedW map[string]string // entry -> the last refusal's substance in words (display)
	rebuilt  bool              // Rebuild has succeeded once since this process started
}

// newRenderLane builds the lane. call is the gateway's one arbiter
// result->decision-sink seam (Server.callArbiter), so a render grant's runtime
// decision (the resident's stop) reaches the execution plane like any lease's.
func newRenderLane(reg *config.Registry, q *queue.Queue, arb *arbiter.Arbiter, clk Clock, call func(leaseAction, arbiter.Request) arbiter.Result) *RenderLane {
	return &RenderLane{
		reg: reg, q: q, arb: arb, clk: clk, call: call,
		// The claims are this process's: the lane holds them on the
		// executor's behalf and its heartbeats keep them (INV-arbiter-1's
		// live owner).
		pid:      os.Getpid(),
		running:  map[string]*renderRun{},
		bySlot:   map[slotKey]string{},
		parked:   map[string]*renderPark{},
		offering: map[string]bool{},
		refused:  map[string]string{},
		refusedW: map[string]string{},
	}
}

// heartbeatTimeout is the card's lease heartbeat timeout (the stall bound and
// the claim's ttl), validated positive for every render card at load.
func (l *RenderLane) heartbeatTimeout(entry string) time.Duration {
	if b, ok := l.reg.CardArbiterBounds(entry); ok {
		return time.Duration(b.HeartbeatTimeout) * time.Second
	}
	return 0
}

// heartbeatSecs is the beat cadence a slot is told (QUEUE_PLAN C.5).
func (l *RenderLane) heartbeatSecs(entry string) int {
	timeout := int(l.heartbeatTimeout(entry) / time.Second)
	if secs := timeout / renderHeartbeatsPerTimeout; secs > 0 || timeout <= 0 {
		return secs
	}
	// A timeout shorter than the beats asked per timeout: one beat a second,
	// the wire's unit. Rounded to 0 it told the executor no interval and the
	// sweeper never ran.
	return 1
}

// --- the offer channel (queue.RenderAdmit) ---------------------------------

// waitingSlotLocked returns the oldest waiting slot of executor that lists
// entry and whose poll still stands (a poll past its deadline, or whose
// caller left, takes no job). l.mu held.
func (l *RenderLane) waitingSlotLocked(entry, executor string) *renderSlot {
	for _, s := range l.waiting {
		if s.state == slotWaiting && s.ctx.Err() == nil && s.executor == executor && slices.Contains(s.cards, entry) {
			return s
		}
	}
	return nil
}

// entryRunningLocked reports whether a render job runs on entry. l.mu held.
func (l *RenderLane) entryRunningLocked(entry string) *renderRun {
	for _, r := range l.running {
		if r.entry == entry {
			return r
		}
	}
	return nil
}

// RenderEntryFree implements queue.RenderAdmit: a waiting slot of executor
// lists entry, no render job runs on entry (or is being offered there), and
// the arbiter's status projection shows no managed lease on entry in phase
// active with a running job (a parked or idle managed lease is free: the
// arbiter flips it on acquire by its own rules or answers busy).
func (l *RenderLane) RenderEntryFree(entry, executor string, _ int) bool {
	l.mu.Lock()
	ok := l.waitingSlotLocked(entry, executor) != nil && l.entryRunningLocked(entry) == nil && !l.offering[entry]
	l.mu.Unlock()
	return ok && !l.managedJobOn(entry)
}

// managedJobOn reads the arbiter's status projection (GET /api/gpu/status's
// leases[].phase and active_job_id): a managed lease on entry, active, backing
// a running job. An unreadable lease state reads busy (never a guessed free
// card).
func (l *RenderLane) managedJobOn(entry string) bool {
	if l.arb == nil {
		return true
	}
	leases, err := l.arb.OpenLeases()
	if err != nil {
		return true
	}
	for _, ls := range leases {
		if ls.Card != entry || ls.Role == "" || !ls.IdleSince.IsZero() || ls.ActiveJobID == "" {
			continue
		}
		j, err := l.q.Get(ls.ActiveJobID)
		if err != nil || j.Status == queue.StatusRunning {
			return true // a running job, or one the queue cannot place: busy
		}
	}
	return false
}

// OfferRender implements queue.RenderAdmit (QUEUE_PLAN C.4): the oldest
// waiting slot of the executor that lists entry takes the job once the card is
// claimed for it — the parked lease renewed for the job, or a fresh claim
// under the job's stable owner. Granted -> the slot gets its assignment
// (Accepted). insufficient_vram / resource_mismatch -> Refused (it cannot fit
// there; the walk tries its next card). Every other answer -> Busy, and the
// arbiter keeps the claim as waiting demand.
func (l *RenderLane) OfferRender(entry string, d wire.Dispatched) queue.OfferOutcome {
	l.mu.Lock()
	slot := l.waitingSlotLocked(entry, d.Executor)
	if slot == nil || l.entryRunningLocked(entry) != nil || l.offering[entry] {
		l.mu.Unlock()
		return queue.OfferBusy
	}
	slot.state = slotClaimed
	l.offering[entry] = true
	park := l.parked[entry]
	if park != nil && park.executor != d.Executor {
		park = nil
	}
	if park != nil {
		park.claimed = true
	}
	l.mu.Unlock()

	out, leaseID, cause, why := l.claim(entry, d, park)
	l.mu.Lock()
	delete(l.offering, entry)
	if out != queue.OfferAccepted {
		l.refused[entry] = cause
		l.refusedW[entry] = why
		if slot.ctx.Err() != nil {
			// The poll ended while its card was being claimed, and its
			// handler waits for this offer to resolve the slot (leave):
			// answer it. Put back in line, the handler never returned and
			// the dead slot kept the entry "free" for claims nobody would run
			// (2026-12-01).
			slot.state, slot.answered = slotDone, true
			l.removeSlotLocked(slot)
			l.mu.Unlock()
			slot.ch <- nil
			return out
		}
		slot.state = slotWaiting // back in line for the next pass
		l.mu.Unlock()
		return out
	}
	delete(l.refused, entry)
	delete(l.refusedW, entry)
	if park != nil {
		delete(l.parked, entry)
	}
	// renewedPark: the job took the executor's parked lease itself. A refused
	// renewal released the park and granted a new lease under the job's own
	// owner (claim), so the park is gone whatever park still points to.
	renewedPark := park != nil && leaseID == park.leaseID
	if slot.ctx.Err() != nil {
		// The slot's poll ended in between: nobody runs the job. The claim
		// goes back (kept parked when it was the executor's park).
		slot.state, slot.answered = slotDone, true
		l.removeSlotLocked(slot)
		if renewedPark {
			park.claimed = false
			l.parked[entry] = park
		}
		l.mu.Unlock()
		slot.ch <- nil
		if renewedPark {
			l.endAtDeadline(park)
		} else {
			l.release(entry, leaseID)
		}
		return queue.OfferBusy
	}
	now := l.clk.Now()
	l.running[d.JobID] = &renderRun{jobID: d.JobID, entry: entry, leaseID: leaseID,
		executor: d.Executor, slot: slot.id, model: d.RenderModel, started: now, lastBeat: now}
	l.bySlot[slotKey{d.Executor, slot.id}] = d.JobID
	slot.state, slot.answered = slotDone, true
	l.removeSlotLocked(slot)
	l.mu.Unlock()

	a := &renderAssignment{JobID: d.JobID, ExternalRef: d.ExternalRef, Card: entry, LeaseID: leaseID,
		HeartbeatSecs: l.heartbeatSecs(entry), Model: d.RenderModel}
	if j, err := l.q.Get(d.JobID); err == nil {
		a.Media, a.Workflow = j.Media, j.Workflow
		l.withdrawClaims(j.JobID, j.Chain, entry)
	}
	slot.ch <- a
	log.Printf("render_dispatched job=%s ref=%s entry=%s lease=%s slot=%s priority=%d model=%s reused_lease=%t", d.JobID, d.ExternalRef, entry, leaseID, slot.id, d.Priority, d.RenderModel, renewedPark)
	return queue.OfferAccepted
}

// claim takes the card for the job: a renewal of the executor's parked lease
// naming the job, else an acquire under the job's stable owner. It answers
// the outcome, the lease id, and when not granted the hold cause and the
// arbiter's refusal message in words (2026-12-10, FINDINGS-card-a-flip-wedge:
// the hold's WHY beside its cause code).
func (l *RenderLane) claim(entry string, d wire.Dispatched, park *renderPark) (queue.OfferOutcome, string, string, string) {
	ttl := int(l.heartbeatTimeout(entry) / time.Second)
	if park != nil {
		res := l.call(leaseRenew, arbiter.Request{Card: entry, Owner: park.leaseID, Priority: d.Priority,
			TTLSeconds: ttl, JobID: d.JobID, LeasePhase: arbiter.LeasePhaseActive,
			OwnerPID: l.pid, Reason: "render " + d.Executor})
		if res.State == "renewed" && !res.Yielded {
			return queue.OfferAccepted, park.leaseID, "", ""
		}
		// A refused or yielded renewal ends the park: the card goes back to
		// the arbiter and the job claims it under its own owner below.
		l.mu.Lock()
		delete(l.parked, entry)
		l.mu.Unlock()
		l.release(entry, park.leaseID)
	}
	owner := renderOwnerPrefix + d.JobID
	res := l.call(leaseAcquire, arbiter.Request{
		Card: entry, Owner: owner, Priority: d.Priority, TTLSeconds: ttl,
		MinVRAMMB: d.MinVRAMMB, HostRAMBytes: d.HostRAMBytes, JobID: d.JobID,
		OwnerPID: l.pid, Reason: "render " + d.Executor,
	})
	if res.State == "granted" {
		return queue.OfferAccepted, owner, "", ""
	}
	// The arbiter's own words, when it named any: the hold's substance
	// beside its cause code.
	why := ""
	if res.Refusal != nil {
		why = res.Refusal.Message
	}
	switch state := arbiter.WireState(res.State); state {
	case "insufficient_vram", "resource_mismatch":
		return queue.OfferRefused, "", state, why
	case "host_ram_busy":
		return queue.OfferBusy, "", causeHostRAMBusy, why
	default:
		return queue.OfferBusy, "", causeLeaseHeld, why
	}
}

// The render hold causes beyond executor_absent (QUEUE_PLAN C.4): the card's
// lease is held, or the host-RAM ledger refuses the job's need now.
const (
	causeLeaseHeld   = "lease_held"
	causeHostRAMBusy = "host_ram_busy"
)

// RenderHoldCause implements queue.RenderHoldCause (display): executor_absent
// when no slot of the executor waits for the entry, else the entry's last
// refusal's cause, else none.
func (l *RenderLane) RenderHoldCause(entry, executor string, _ int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waitingSlotLocked(entry, executor) == nil {
		if r := l.entryRunningLocked(entry); r != nil {
			return "" // the entry runs a render job: next in order there
		}
		return queue.ExecutorAbsent
	}
	return l.refused[entry]
}

// RenderHoldDetail implements queue.RenderHoldDetail (display, 2026-12-10,
// FINDINGS-card-a-flip-wedge): the last refusal's substance in the arbiter's
// own words, "" when the entry runs or the refusal named no detail. Read for
// display only.
func (l *RenderLane) RenderHoldDetail(entry, executor string, _ int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waitingSlotLocked(entry, executor) == nil {
		return "" // the entry runs a render job: no hold
	}
	return l.refusedW[entry]
}

// release gives a claim back to the arbiter.
func (l *RenderLane) release(entry, leaseID string) {
	if leaseID == "" {
		return
	}
	res := l.call(leaseRelease, arbiter.Request{Card: entry, Owner: leaseID})
	if res.State != "released" {
		log.Printf("render_release entry=%s lease=%s state=%s", entry, leaseID, res.State)
	}
}

// removeSlotLocked drops a slot from the waiting list. l.mu held.
func (l *RenderLane) removeSlotLocked(s *renderSlot) {
	l.waiting = slices.DeleteFunc(l.waiting, func(x *renderSlot) bool { return x == s })
}

// --- the slots (POST /v1/render/next) --------------------------------------

// Slot registration refusals (Appendix A).
const (
	renderSlotBusy     = "render_slot_busy"
	renderSlotReplaced = "render_slot_replaced"
)

// register lists one slot's poll. A slot with a running job is refused
// render_slot_busy; a waiting poll of the same slot is replaced (it answers
// render_slot_replaced).
func (l *RenderLane) register(ctx context.Context, executor, id string, cards []string) (*renderSlot, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, busy := l.bySlot[slotKey{executor, id}]; busy {
		return nil, renderSlotBusy
	}
	for _, old := range l.waiting {
		if old.executor == executor && old.id == id && old.state == slotWaiting {
			old.state = slotDone
			close(old.replaced)
			l.removeSlotLocked(old)
			break
		}
	}
	s := &renderSlot{executor: executor, id: id, cards: append([]string(nil), cards...), ctx: ctx,
		ch: make(chan *renderAssignment, 1), replaced: make(chan struct{})}
	l.waiting = append(l.waiting, s)
	return s, ""
}

// leave ends a poll that has no answer yet (deadline or a gone caller). A
// slot an offer has claimed is resolved by that offer: leave reports false
// and the poll waits for the answer on its channel.
func (l *RenderLane) leave(s *renderSlot) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s.state == slotClaimed || s.answered {
		return false
	}
	if s.state == slotWaiting {
		s.state = slotDone
		l.removeSlotLocked(s)
	}
	return true
}

// --- progress, finish, cancel, stall ---------------------------------------

// runFor answers the lane's record of a running render job (nil when none).
func (l *RenderLane) runFor(jobID string) *renderRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.running[jobID]; r != nil {
		c := *r
		return &c
	}
	return nil
}

// leaseMatches checks a report's lease id against the run, adopting it for a
// rebuilt run whose lease the arbiter no longer listed.
func (l *RenderLane) leaseMatches(jobID, leaseID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.running[jobID]
	if r == nil || leaseID == "" {
		return false
	}
	if r.adopt && strings.HasPrefix(leaseID, renderOwnerPrefix) {
		r.leaseID, r.adopt = leaseID, false
	}
	return r.leaseID == leaseID
}

// beat records one progress report: the run's last beat and the lease's
// renewal (ttl = the card's heartbeat timeout, phase active, the job named).
// A renewal refused because the claim's owner is gone (a control restart
// changed the process) re-acquires the claim under the same owner. It answers
// whether a cancel was requested.
func (l *RenderLane) beat(r *renderRun, priority int) bool {
	l.mu.Lock()
	if cur := l.running[r.jobID]; cur != nil {
		cur.lastBeat = l.clk.Now()
	}
	cancel := l.running[r.jobID] != nil && l.running[r.jobID].cancel
	l.mu.Unlock()
	l.keep(r, priority)
	return cancel
}

// keep renews the run's lease for its job (ttl = the card's heartbeat
// timeout, phase active, the job named) under this process. A renewal
// refused because the claim's owner is gone (a control restart changed the
// process) re-acquires the claim under the same owner.
func (l *RenderLane) keep(r *renderRun, priority int) {
	ttl := int(l.heartbeatTimeout(r.entry) / time.Second)
	req := arbiter.Request{Card: r.entry, Owner: r.leaseID, Priority: priority, TTLSeconds: ttl,
		JobID: r.jobID, LeasePhase: arbiter.LeasePhaseActive, OwnerPID: l.pid, Reason: "render " + r.executor}
	res := l.call(leaseRenew, req)
	if res.State != "renewed" {
		if again := l.call(leaseAcquire, req); again.State != "granted" {
			log.Printf("render_lease_renew job=%s entry=%s lease=%s state=%s reacquire=%s", r.jobID, r.entry, r.leaseID, res.State, again.State)
		}
	}
}

// finished keeps the ending assignment visible until the handoff is settled.
// A successful run is the best available render model evidence; a queued
// candidate is never residency evidence. Failed/cancelled runs release.
func (l *RenderLane) finished(r *renderRun) {
	var park *renderPark
	var next *queue.Job
	if j, err := l.q.Get(r.jobID); err == nil {
		l.withdrawClaims(j.JobID, j.Chain, "")
		if j.Status == queue.StatusDone && r.leaseID != "" {
			resident := queue.RenderRuntimePrefix + r.model
			var err error
			next, err = l.q.NextFor(r.entry, resident)
			if err == nil && next != nil && next.IsRender() && next.Executor == r.executor {
				window := config.DefaultManagedIdleFlip
				if b, ok := l.reg.CardArbiterBounds(r.entry); ok {
					window = b.ManagedIdleFlip()
				}
				park = &renderPark{leaseID: r.leaseID, executor: r.executor,
					runtime: resident, deadline: l.clk.Now().Add(window)}
			}
		}
	}
	// Publish the park in the same critical section that frees this run's
	// slot. A duplicate finish must not overwrite or release a successor.
	l.mu.Lock()
	if cur := l.running[r.jobID]; cur == nil || cur.leaseID != r.leaseID {
		l.mu.Unlock()
		return
	}
	delete(l.running, r.jobID)
	delete(l.bySlot, slotKey{r.executor, r.slot})
	if park != nil {
		l.parked[r.entry] = park
	} else {
		l.offering[r.entry] = true
	}
	l.mu.Unlock()
	if park != nil {
		log.Printf("render_handover entry=%s lease=%s resident=%s next=%s next_model=%s outcome=parked", r.entry, r.leaseID, park.runtime, next.JobID, next.RenderModel)
		l.endAtDeadline(park)
	} else {
		l.release(r.entry, r.leaseID)
		l.mu.Lock()
		delete(l.offering, r.entry)
		l.mu.Unlock()
	}
	l.q.Wake()
}

// endAtDeadline has a park nobody takes released at its deadline: one sweep
// then. Left to the sweeper's own cadence it stood up to a heartbeat longer
// (30 s on a 30 s park) with the card idle.
func (l *RenderLane) endAtDeadline(p *renderPark) {
	time.AfterFunc(p.deadline.Sub(l.clk.Now()), l.Sweep)
}

// RequestCancel asks a running render job's executor to stop it (QUEUE_PLAN
// C.5): its next progress answer is {"state": "cancel"}. The job ends when the
// executor finishes it cancelled, or at the stall bound. It reports whether
// the lane runs the job.
func (l *RenderLane) RequestCancel(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.running[jobID]
	if r == nil {
		return false
	}
	r.cancel = true
	return true
}

// Sweep is one stall-sweeper pass (QUEUE_PLAN C.5): a running render job whose
// last beat is older than its card's heartbeat timeout fails render_stalled
// and frees its card; a park past its deadline is released.
func (l *RenderLane) Sweep() {
	now := l.clk.Now()
	var stalled []*renderRun
	var lapsed []struct{ entry, lease string }
	l.mu.Lock()
	for _, r := range l.running {
		if hb := l.heartbeatTimeout(r.entry); hb > 0 && now.Sub(r.lastBeat) >= hb {
			c := *r
			stalled = append(stalled, &c)
		}
	}
	for entry, p := range l.parked {
		if !p.claimed && !now.Before(p.deadline) {
			lapsed = append(lapsed, struct{ entry, lease string }{entry, p.leaseID})
			delete(l.parked, entry)
		}
	}
	l.mu.Unlock()
	for _, r := range stalled {
		secs := int(now.Sub(r.lastBeat) / time.Second)
		if _, err := l.q.Fail(r.jobID, queue.RenderStalledCode, "no progress for "+strconv.Itoa(secs)+" s on "+r.entry); err != nil && !errors.Is(err, queue.ErrStateMismatch) {
			// The row could not be terminalized: keep the run (and its lease)
			// so the next sweep tries again. Forgetting it left the row running
			// forever with no lane record to end it (review 2026-11-25).
			log.Printf("render_stall_fail_failed job=%s entry=%s err=%v (kept; retried next sweep)", r.jobID, r.entry, err)
			continue
		}
		// Only a run the lane still records is ended here. A finish that won
		// the race settled the run itself and may have parked its lease for
		// the executor's next job: released here, that park lost its lease.
		l.mu.Lock()
		cur := l.running[r.jobID]
		own := cur != nil && cur.leaseID == r.leaseID
		if own {
			delete(l.running, r.jobID)
			delete(l.bySlot, slotKey{r.executor, r.slot})
		}
		l.mu.Unlock()
		if !own {
			continue
		}
		l.release(r.entry, r.leaseID)
		log.Printf("render_stalled job=%s entry=%s secs=%d", r.jobID, r.entry, secs)
	}
	for _, p := range lapsed {
		l.release(p.entry, p.lease)
		log.Printf("render_handover entry=%s lease=%s outcome=park_lapsed", p.entry, p.lease)
	}
	if len(stalled) > 0 || len(lapsed) > 0 {
		l.q.Wake()
	}
}

// SweepInterval is the sweeper's cadence: the shortest heartbeat_secs of the
// executors' cards (QUEUE_PLAN C.5). 0 when no executor is registered.
func (l *RenderLane) SweepInterval() time.Duration {
	var out time.Duration
	for _, name := range l.reg.RenderExecutorNames() {
		e, _ := l.reg.RenderExecutor(name)
		for _, c := range e.Cards() {
			if hb := time.Duration(l.heartbeatSecs(c)) * time.Second; hb > 0 && (out == 0 || hb < out) {
				out = hb
			}
		}
	}
	return out
}

// Run sweeps every SweepInterval until stop closes. No executor registered:
// nothing to sweep, it returns at once.
func (l *RenderLane) Run(stop <-chan struct{}) {
	every := l.SweepInterval()
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			l.mu.Lock()
			rebuilt := l.rebuilt
			l.mu.Unlock()
			if !rebuilt {
				if err := l.Rebuild(); err != nil {
					log.Printf("render_rebuild failed: %v (retried at the next sweep)", err)
				}
			}
			l.Sweep()
		}
	}
}

// Rebuild restores the lane after a control start (QUEUE_PLAN C.5): every
// running render row becomes a run again, with the lease the arbiter lists for
// it (owner render:<job_id>, or the parked lease that took it) and its last
// beat at this start, so a job whose executor never reports again fails
// render_stalled one heartbeat timeout from now. Each adopted lease is
// renewed under this process at once: it still names the control process
// that died, and until the job's next beat the arbiter read its owner as gone
// and could reap it with the render running on the card. A render lease no
// running row explains (a park of the process that died, an orphan) is
// released. Waiting slots are not rebuilt: the executor's next poll registers
// them.
//
// It is safe to run again: a row the lane already tracks is left alone and a
// lease the lane holds (a run's, a park's) is never released. The sweeper
// repeats it until it has succeeded once (Run): a row no rebuild tracked had
// no lane record to end it and its executor's reports were refused, so it
// stayed running until the next control start.
func (l *RenderLane) Rebuild() error {
	rows, err := l.q.RunningRender()
	if err != nil {
		return err
	}
	leases := []arbiter.OpenLease{}
	if l.arb != nil {
		if leases, err = l.arb.OpenLeases(); err != nil {
			// The rows are still tracked (adopted, no lease): each one then
			// ends at the stall bound if its executor never reports. Untracked,
			// a running render row stayed running forever (review 2026-11-25).
			// With the lease set unknown nothing is released.
			log.Printf("render_rebuild leases unreadable: %v (running rows adopted without their lease)", err)
			leases = nil
		}
	}
	now := l.clk.Now()
	held := map[string]bool{} // the leases the lane holds after this pass
	type adopted struct {
		run      renderRun
		priority int
	}
	var keep []adopted
	l.mu.Lock()
	for _, r := range l.running {
		held[r.leaseID] = true
	}
	for _, p := range l.parked {
		held[p.leaseID] = true
	}
	for _, j := range rows {
		if l.running[j.JobID] != nil {
			continue
		}
		r := &renderRun{jobID: j.JobID, entry: j.ExecutedEntry, executor: j.Executor, model: j.RenderModel,
			started: time.Unix(int64(j.StartedAt), 0), lastBeat: now, adopt: true}
		for _, ls := range leases {
			if ls.Card == j.ExecutedEntry && (ls.LeaseID == renderOwnerPrefix+j.JobID || ls.ActiveJobID == j.JobID) &&
				strings.HasPrefix(ls.LeaseID, renderOwnerPrefix) {
				r.leaseID, r.adopt = ls.LeaseID, false
				held[ls.LeaseID] = true
				keep = append(keep, adopted{*r, j.Priority})
				break
			}
		}
		l.running[j.JobID] = r
	}
	l.rebuilt = true
	l.mu.Unlock()
	for _, a := range keep {
		l.keep(&a.run, a.priority)
	}
	for _, ls := range leases {
		if strings.HasPrefix(ls.LeaseID, renderOwnerPrefix) && !held[ls.LeaseID] {
			l.release(ls.Card, ls.LeaseID)
		}
	}
	if len(rows) > 0 {
		log.Printf("render_rebuild running=%d", len(rows))
	}
	return nil
}

// --- reads ------------------------------------------------------------------

// RenderMetrics implements queue.RenderMetricsSource (QUEUE_PLAN §7): the
// slots waiting, the render jobs running, and the jobs failed render_stalled
// in the last day.
func (l *RenderLane) RenderMetrics() queue.RenderMetrics {
	l.mu.Lock()
	m := queue.RenderMetrics{Running: len(l.running)}
	for _, s := range l.waiting {
		if s.state == slotWaiting {
			m.SlotsWaiting++
		}
	}
	l.mu.Unlock()
	since := float64(l.clk.Now().Add(-24 * time.Hour).Unix())
	if n, err := l.q.RenderStalledSince(since); err == nil {
		m.Stalled24h = n
	}
	return m
}

// RenderRuntime is the runtime the lane holds on entry (QUEUE_PLAN C.5):
// "render:<model>" while a render job runs or parks there, "" otherwise.
func (l *RenderLane) RenderRuntime(entry string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.entryRunningLocked(entry); r != nil {
		return queue.RenderRuntimePrefix + r.model
	}
	if p := l.parked[entry]; p != nil {
		return p.runtime
	}
	return ""
}

// LeaseExecutor names the executor whose render job (running, or parked
// between two of its jobs) holds leaseID on entry, or "" when the lane holds
// no such lease. The legacy status read names a lane lease's holder by it:
// the executor's own clock-band watcher proves its lease that way (Persona-A's
// tools/gpu_clock_watch.sh reads `client`), and a lane claim's row records no
// role (QUEUE_PLAN Packet D, 2026-11-25).
func (l *RenderLane) LeaseExecutor(entry, leaseID string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.running {
		if r.entry == entry && r.leaseID == leaseID {
			return r.executor
		}
	}
	if p := l.parked[entry]; p != nil && p.leaseID == leaseID {
		return p.executor
	}
	return ""
}

// RenderBusy reports whether a render job runs on entry (or is being offered
// there): the LLM channel's EntryFree and occupant reads honor it.
func (l *RenderLane) RenderBusy(entry string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.entryRunningLocked(entry); r != nil {
		return r.jobID, true
	}
	return "", l.offering[entry]
}

// withdrawClaims withdraws the job's waiting claims on every chain card but
// keep (QUEUE_PLAN C.4's render:<job_id> claims). An offer that was answered
// busy leaves a claim standing on that card; once the job runs elsewhere, or
// ends, nothing else withdraws it (the queue's demand sync skips render rows),
// and a stale claim kept every weaker job off an emptied card for the claim's
// freshness window (review 2026-11-25).
func (l *RenderLane) withdrawClaims(jobID string, chain []string, keep string) {
	if l.arb == nil {
		return
	}
	for _, card := range chain {
		if card == keep {
			continue
		}
		if err := l.arb.WithdrawQueueDemand(card, jobID); err != nil {
			log.Printf("render_claim_withdraw_failed job=%s card=%s err=%v", jobID, card, err)
		}
	}
}
