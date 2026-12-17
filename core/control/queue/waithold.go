package queue

import "sync"

// Why a queued job waits (the display read, docs/contracts/gateway.md "Queue
// rows read").
//
// Every dispatch pass decides, per queued job, whether it may dispatch and,
// when not, which hold keeps it: the dispatch_hold evidence line names them,
// rate-limited. A display needs the same decision without the log: the pass
// records it here, one hold per job, replaced wholesale by the next pass. The
// names are the hold vocabulary already in force (the hold table, the seam's
// entry-hold causes, the evidence line's cooldown key); nothing here invents
// one. A job with no entry is simply next in order: its entries are busy with
// other work, or it is the pass's pick.

// CooldownHeld names the INV-queue-8 per-job refusal cooldown, the
// dispatch_hold line's own key for it.
const CooldownHeld = "cooldown_held"

// WaitHold is the hold the last dispatch pass kept a queued job in.
type WaitHold struct {
	// Reason is the hold: a HoldReason value, an entry hold's cause
	// (EntryHoldCause), or CooldownHeld.
	Reason string
	// Entry is the chain entry an entry hold names; empty for every other
	// hold.
	Entry string
	// Facts carries the refusing gate's scalar facts at the second of the
	// refusal (the capacity gate: entry, live load, ceiling, occupant job
	// ids; operator 2026-12-07: "if it is capacity held you can tell exactly
	// at that exact second in time what was in fact on all three slots").
	// Empty when no gate recorded facts (an entry hold, a cooldown).
	Facts string
	// Detail is the hold's substance in words beside Reason (2026-12-10,
	// docs/FINDINGS-card-a-flip-wedge-20261210.md): an entry hold's cause is a
	// code (lease_held) that says only that something is held; the arbiter
	// knows WHY and the refusal's message rides here so the queue's own view
	// can state it. Empty when the hold carries no words (every gate hold
	// names its reason in Reason itself).
	Detail string
}

// EntryHoldCause is the EntryHold extension that names the cause it holds an
// entry for (the seam's own vocabulary: the busy answer's cause, the remote
// endpoint's unreachable report), "" when the entry is not held for that
// priority. It is read for display only; EntryHeld stays the dispatch answer.
type EntryHoldCause interface {
	EntryHoldCause(entry string, priority int) string
}

// EntryHoldDetail is the optional extension that names the hold's substance
// in words beside its cause code (2026-12-10, FINDINGS-card-a-flip-wedge):
// the arbiter's refusal message for a lease hold, "" when the hold carries
// none. Read for display only — the hold ladder keys on the cause alone.
type EntryHoldDetail interface {
	EntryHoldDetail(entry string, priority int) string
}

// waitHolds is the last pass's per-job decision.
type waitHolds struct {
	mu   sync.Mutex
	last map[string]WaitHold
}

func (w *waitHolds) set(m map[string]WaitHold) {
	w.mu.Lock()
	w.last = m
	w.mu.Unlock()
}

func (w *waitHolds) get() map[string]WaitHold {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]WaitHold, len(w.last))
	for k, v := range w.last {
		out[k] = v
	}
	return out
}

// chainHold names the entry hold a job whose whole chain is unavailable waits
// on: only when every chain entry is held for a named cause (the job waits on
// events, not on work ahead of it), the first entry's cause in chain order.
// An entry that is merely busy or gated by priority names nothing: the job is
// next in order there. detail (optional, nil without the seam's EntryHoldDetail
// extension) names the hold's substance in words beside the cause (2026-12-10,
// FINDINGS-card-a-flip-wedge): the cause is a code, the detail is the WHY.
func (o *priorityOrderer) chainHold(j Job, cause func(entry string, priority int) string, detail func(entry string, priority int) string) WaitHold {
	if cause == nil {
		return WaitHold{}
	}
	var first WaitHold
	for _, e := range o.chainsFor(j) {
		c := cause(e, j.Priority)
		if c == "" {
			return WaitHold{}
		}
		if first.Reason == "" {
			first = WaitHold{Reason: c, Entry: e}
			if detail != nil {
				first.Detail = detail(e, j.Priority)
			}
		}
	}
	return first
}

// WaitHolds returns the hold the last dispatch pass kept each queued job in,
// by job id; a job absent from the map waited on nothing (or no pass has run
// since it was admitted).
func (q *Queue) WaitHolds() map[string]WaitHold { return q.order.waits.get() }
