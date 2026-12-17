package lifecycle

// INV-queue-10 — the consumer-wait guard (docs/contracts/queue.md):
//
//	"A consumer must not block on its own queue; the guard runs before
//	submitting or polling and prevents a lease renewal from waiting on a
//	queued prerequisite. Owner: core/execution/lifecycle."
//
//	"Consumer-wait guard: a worker/actor holding a card lease may not join
//	behind a queued prerequisite of its own; dependency workflows use the
//	durable nonblocking child-admission path."
//
// The deadlock the guard closes (the original,
// an internal design note "A consumer must not wait on its own
// queue"): a live worker blocked on a queued prerequisite keeps renewing its
// GPU lease, so the prerequisite — which needs that same worker/card — can
// never run and the card is held hostage indefinitely. Cross-card calls form
// the same cycle, so "another card" is no exception.
//
// Mechanism (the contract's own wording):
//
//   - The guard runs BEFORE submitting or polling (BeforeQueueWait): a
//     blocking queue wait initiated while the worker/actor holds a card lease
//     is refused with the typed ErrConsumerWait and the submit/poll is never
//     touched. The refusal is never a successful judgment — the caller gets
//     the typed error, not a silently-wedged wait — and every refusal counts
//     in Blocked (the consumer_queue_waits_blocked health counter).
//   - The lease-held window is marked by GuardedLease: entered at a granted
//     lease (acquire), restored at the proven release at the job boundary.
//     A lease renewal (Renew) runs on the actor's heartbeat path and never
//     joins the queue, so it can never wait on a queued prerequisite.
//   - The sanctioned dependency path is the durable NONBLOCKING child
//     admission: submit the follow-up work durably (a queue admit returns its
//     receipt; nothing waits) without joining behind the parent's lease. The
//     guard gates waits only — a nonblocking admit is never refused.
//
// Scope (the conservative reading of the contract's role sentence, which
// names the prohibition "a worker/actor holding a card lease"): the refusal
// window is the lease-held window. Outside it — an external consumer that
// submits once and awaits its exact receipt — the guard allows the wait; the
// gateway owns the external caller's receipt, not this guard. (A stricter,
// process-wide reading — "the worker never waits on its own queue, lease or
// not" — would refuse every wait through this guard; the lease-held reading
// is implemented because the contract's role sentence scopes it to the lease
// holder and the stated failure mode is the hostage lease renewal.)

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// CodeConsumerWait is the typed refusal code of the consumer-wait guard
// (INV-queue-10) in the execution plane's closed vocabulary.
const CodeConsumerWait = "consumer_wait_rejected"

// ErrConsumerWait is the typed refusal of a blocking queue wait attempted
// while the worker/actor holds a card lease (INV-queue-10). It is never a
// successful judgment: the wait is refused BEFORE submitting or polling and
// the caller receives this error (wrapped with the refused operation).
var ErrConsumerWait = &Refusal{
	Code: CodeConsumerWait,
	Msg: "a worker/actor holding a card lease must not block on its own queue " +
		"(no joining behind a queued prerequisite of its own); dependency " +
		"workflows use the durable nonblocking child-admission path (INV-queue-10)",
}

// ConsumerWaitGuard is the INV-queue-10 consumer-wait guard. Its zero value
// is not usable; construct with NewConsumerWaitGuard. The execution
// composition installs ONE guard before stores or actors start and wraps the
// lease lifecycle with GuardedLease; the queue-wait client calls
// BeforeQueueWait (or Wait) before submitting or polling.
type ConsumerWaitGuard struct {
	mu sync.Mutex
	// leaseHeld is the depth of open lease-held windows (nested acquires).
	leaseHeld int
	// blocked counts refused waits (the consumer_queue_waits_blocked health
	// counter, for installed-pickup checks).
	blocked uint64
}

// NewConsumerWaitGuard installs a fresh guard.
func NewConsumerWaitGuard() *ConsumerWaitGuard { return &ConsumerWaitGuard{} }

// EnterLease marks one lease-held window (INV-queue-10: "a worker/actor
// holding a card lease"): the window a granted card lease opens and its
// proven release closes. The returned restore closes exactly the window this
// call opened; calling it more than once is a no-op.
func (g *ConsumerWaitGuard) EnterLease() (restore func()) {
	g.mu.Lock()
	g.leaseHeld++
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			if g.leaseHeld > 0 {
				g.leaseHeld--
			}
			g.mu.Unlock()
		})
	}
}

// BeforeQueueWait is the guard: it runs BEFORE submitting or polling
// (INV-queue-10). While a card lease is held it refuses with a
// ErrConsumerWait-wrapped error and counts the refusal in Blocked — the
// caller must not submit or poll. Outside the lease-held window it allows the
// wait. op names the refused operation ("submit" / "poll") in the error.
func (g *ConsumerWaitGuard) BeforeQueueWait(op string) error {
	g.mu.Lock()
	held := g.leaseHeld > 0
	if held {
		g.blocked++
	}
	g.mu.Unlock()
	if !held {
		return nil
	}
	return &consumerWaitRefusal{op: op}
}

// Wait runs one consumer-side blocking wait through the guard: the guard runs
// BEFORE the wait body touches the queue (submitting or polling), so a
// refused wait never joins behind the caller's own queued prerequisite. The
// wait body receives the caller's context and returns the wait outcome; the
// guard never alters a wait it allows.
func (g *ConsumerWaitGuard) Wait(ctx context.Context, op string, wait func(context.Context) error) error {
	if err := g.BeforeQueueWait(op); err != nil {
		return err
	}
	return wait(ctx)
}

// Blocked reports the refused-wait count (the consumer_queue_waits_blocked
// health counter). A guard with a non-zero count has refused a wait that
// would have wedged a lease behind its own queued prerequisite.
func (g *ConsumerWaitGuard) Blocked() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.blocked
}

// consumerWaitRefusal is one typed refusal; it wraps ErrConsumerWait so
// errors.Is reports the sentinel (the refusal names the operation).
type consumerWaitRefusal struct{ op string }

func (r *consumerWaitRefusal) Error() string {
	return ErrConsumerWait.Error() + " (refused before " + r.op + ")"
}

func (r *consumerWaitRefusal) Unwrap() error { return ErrConsumerWait }

// guardedLease wraps a lease lifecycle so the guard marks the lease-held
// window (INV-queue-10).
type guardedLease struct {
	g     *ConsumerWaitGuard
	inner slot.LeaseAPI

	mu      sync.Mutex
	restore func()
}

// GuardedLease wraps the local card's lease lifecycle so the INV-queue-10
// consumer-wait guard marks the lease-held window: the window opens on a
// GRANTED lease (an accepted acquire with its lease id) and closes on the
// proven release at the job boundary. A refused/busy acquire holds no lease
// and opens no window; a retried (idempotent) release restores exactly once.
// Renew is passed through untouched — a lease renewal never waits on a queued
// prerequisite (it runs on the actor's heartbeat path and never joins the
// queue, INV-queue-10).
func GuardedLease(g *ConsumerWaitGuard, inner slot.LeaseAPI) slot.LeaseAPI {
	if g == nil {
		panic("lifecycle: GuardedLease requires a consumer-wait guard")
	}
	if inner == nil {
		panic("lifecycle: GuardedLease requires a lease lifecycle")
	}
	return &guardedLease{g: g, inner: inner}
}

func (l *guardedLease) Acquire(jobID string, priority int, payload json.RawMessage) (slot.LeaseOutcome, error) {
	out, err := l.inner.Acquire(jobID, priority, payload)
	if err == nil && out.Outcome == wire.OfferOutcomeAccepted && out.LeaseID != "" {
		restore := l.g.EnterLease()
		l.mu.Lock()
		if l.restore == nil {
			l.restore = restore
		} else {
			// A second granted acquire without an intervening release: the
			// window depth already covers it; drop the extra enter.
			restore()
		}
		l.mu.Unlock()
	}
	return out, err
}

func (l *guardedLease) Renew(jobID string) slot.Renewal { return l.inner.Renew(jobID) }

func (l *guardedLease) Release(jobID string) error {
	err := l.inner.Release(jobID)
	if err == nil {
		l.mu.Lock()
		restore := l.restore
		l.restore = nil
		l.mu.Unlock()
		if restore != nil {
			restore()
		}
	}
	return err
}
