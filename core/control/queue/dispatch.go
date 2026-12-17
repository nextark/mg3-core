package queue

import (
	"github.com/nextark/mg3-core/core/wire"
)

// Dispatch seam (D15, INV-queue-4).
//
// The queue emits dispatch decisions through a caller-injected seam so it never
// imports the arbiter or execution packages (D15): a wedged execution cannot
// wedge admission. INV-queue-4: the Dispatched event carries the admitted
// priority unchanged — the queue hands the stored priority to the seam, and the
// seam (execution) must carry it to the lease without reclassifying it.

// CardAdmit is the caller-injected seam for offering an admitted job to a card.
// The queue owns the priority; execution owns the lease.
type CardAdmit interface {
	// Offer offers the dispatched job to a card and reports the outcome.
	Offer(d wire.Dispatched) OfferOutcome
	// Cancel asks execution to cancel the job.
	Cancel(jobID string) error
}

// EntryAdmit is the chain-targeted extension of CardAdmit (INV-queue-15,
// persona card chains). A seam that implements it answers chain-entry
// availability and accepts entry-targeted offers, so the queue can run a job
// on the FIRST FREE entry of its persona's card chain (declared order), skip
// entries it cannot use silently, and keep a job queued (never failed, never
// terminally held) while its whole chain is busy. A plain CardAdmit seam keeps
// the legacy single-offer dispatch: the chain filter is off and the entry
// choice belongs to the execution side.
//
// Entry ids are opaque config data (INV-config-5): local GPU cards and remote
// slots (D16) are indistinguishable here — a remote entry answers for itself
// and takes no GPU lease at the execution layer. The chain is eligibility +
// preference only; it is never a scheduling axis (priority/aging/band-window/
// holds/delegate-caps are unchanged, pure priority per §5b).
type EntryAdmit interface {
	CardAdmit
	// EntryFree reports whether a chain entry can take work now. It is a
	// cheap, non-blocking read of local truth: the queue calls it during its
	// dispatch-selection pass, never in a loop.
	EntryFree(entry string) bool
	// OfferEntry offers one dispatched job to one chain entry. Accepted runs
	// there; Busy means the entry went busy since the availability read (the
	// queue falls through to the next entry); Refused means the entry cannot
	// take the job at all (skipped silently).
	OfferEntry(entry string, d wire.Dispatched) OfferOutcome
}

// EntryLoad is the optional EntryAdmit extension for a concurrent model
// (INV-execution-1 as amended): the number of jobs the seam's local truth holds
// on an entry. The queue compares it against the resident model's
// max_concurrent_jobs to decide whether the entry can take ANOTHER job while
// one is already running. A seam without it is serial: EntryFree's
// any-occupant answer is the whole gate and the capacity check is off.
type EntryLoad interface {
	// EntryLoad reports how many jobs the entry currently occupies. It is a
	// cheap, non-blocking read of the seam's local truth, self-healed of stale
	// marks exactly like EntryFree.
	EntryLoad(entry string) int
}

// EntryHold is the optional EntryAdmit extension for an entry whose answer is
// already known (CO-9): its last busy answer named a cause only an event can
// end (the arbiter named a holder of the card; the remote endpoint does not
// answer), and that event has not happened. Like EntryFree it is availability
// read from the seam's local truth, never a scheduling axis: a held entry is
// skipped in the walk exactly like a busy one, the job keeps its place, age
// and due rank and may take a later entry of its chain, nothing is
// refused, and the seam wakes the queue at the event (Queue.Wake). priority
// is the job's admitted priority: an answer the arbiter gave one priority
// says nothing about a strictly stronger one.
type EntryHold interface {
	EntryHeld(entry string, priority int) bool
}

// JobEntryHold reports an offer refusal scoped to the offered job on one entry.
type JobEntryHold interface {
	JobEntryHeld(entry, jobID string) bool
}

// RenderAdmit is the render executors' offer channel (docs/QUEUE_PLAN.md R8). A
// seam without it never sees a render job: render rows stay queued, held
// executor_absent.
//
// RenderEntryFree reports whether entry can take a render job of executor at
// priority now (an executor slot waits for that entry, no render job runs
// there and no managed lease runs a job there); OfferRender offers one render
// job to one entry: Accepted runs it there (the executor's slot has it),
// Busy keeps it queued (the card is held or the slot left), Refused means it
// cannot fit there (the walk tries its next card). Render and LLM jobs are
// ranked by one ordering and offered through two channels; the render channel
// is read only through an EntryAdmit seam (a plain CardAdmit seam offers no
// render job).
type RenderAdmit interface {
	RenderEntryFree(entry, executor string, priority int) bool
	OfferRender(entry string, d wire.Dispatched) OfferOutcome
}

// RenderHoldCause is the optional RenderAdmit extension that names why an
// entry is not free for an executor's render job (display only, like
// EntryHoldCause): ExecutorAbsent when no slot of the executor waits for the
// entry, the last refusal's cause otherwise, "" for none.
type RenderHoldCause interface {
	RenderHoldCause(entry, executor string, priority int) string
}

// RenderHoldDetail is the optional extension that names the hold's substance
// in words beside its cause code (2026-12-10, FINDINGS-card-a-flip-wedge): the
// arbiter's refusal message for a lease hold, "" when the hold carries none.
// Read for display only — like EntryHoldDetail, the hold ladder keys on the
// cause alone.
type RenderHoldDetail interface {
	RenderHoldDetail(entry, executor string, priority int) string
}

// ExecutorAbsent is the hold of a render job no executor slot waits for (no
// slot of its executor lists the entry, or the seam has no render channel):
// the job waits for the executor's next poll (QUEUE_PLAN C.4).
const ExecutorAbsent = "executor_absent"

// OfferOutcome is the card's response to an Offer (drives INV-queue-8 backoff).
type OfferOutcome int

const (
	// OfferAccepted: the lease was granted; the job is running.
	OfferAccepted OfferOutcome = iota
	// OfferBusy: the card is busy; retry after bounded backoff (INV-queue-8).
	OfferBusy
	// OfferRefused: the card refused; do not retry the same offer.
	OfferRefused
)

// String renders the typed offer outcome for the dispatch evidence lines
// (2026-10-31: the walk logged %!s(queue.OfferOutcome=1) debris instead of
// names — the operator's diagnostic lines must be readable).
func (o OfferOutcome) String() string {
	switch o {
	case OfferAccepted:
		return "accepted"
	case OfferBusy:
		return "busy"
	case OfferRefused:
		return "refused"
	default:
		return "unknown"
	}
}
