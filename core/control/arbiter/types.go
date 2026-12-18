package arbiter

import (
	"fmt"
	"time"
)

// Lease phase constants. These mirror the wire lease-state vocabulary but are
// the arbiter's own canonical set (INV-arbiter-1).
const (
	LeasePhaseActive   = "active"
	LeasePhaseExpiring = "expiring"
	LeasePhaseYielded  = "yielded"
	LeasePhaseRefused  = "refused"
	LeasePhaseReaped   = "reaped"
)

// Refusal kinds (INV-arbiter-12). Kept local to this package: the arbiter's
// own decision carries these (they are finer than the public taxonomy —
// priority_low vs still_expiring are different decisions), and the lease
// API's wire form maps them onto shared/spec/lease.json's RefusalState enum
// at the wire boundary (refusalstate.go — one vocabulary owner, the spec).
// Every NEW kind must land in refusalStateTable or refusalStateGaps
// (refusalstate.go) and in the kind list refusalstate_test.go enumerates, or
// it leaks onto a caller's wire unmapped.
const (
	refusalKindPriorityLow          = "priority_low"
	refusalKindNoCard               = "no_card"
	refusalKindStillExpiring        = "still_expiring"
	refusalKindNotReady             = "not_ready"
	refusalKindInsufficientVRAM     = "insufficient_vram"
	refusalKindOther                = "other"
	refusalKindHigherPriorityWaiter = "higher_priority_waiter"
	refusalKindHolderUnproven       = "holder_unproven"
	refusalKindOwnerUnproven        = "owner_unproven"
	refusalKindDeferred             = "deferred"
	refusalKindFenced               = "fenced"
	refusalKindQueueBusy            = "queue_busy"
	refusalKindStopFailed           = "stop_failed"
	refusalKindHostLock             = "host_lock"
	// refusalKindCardLocked is the operator card lock's refusal: a request
	// that would switch a card the operator has pinned to a named model. It
	// is distinct from priority_low (a priority refusal) and from the `other`
	// gap bucket — the lock is a standing enforcement state, so the refusal
	// names it. Maps to wire `busy` (refusalstate.go): the requester retries;
	// no spec value is invented.
	refusalKindCardLocked = "card_locked"
)

// yieldReasonIdleFlip is the yield reason the idle-flip rule (decision.go,
// operator 2026-11-01) persists on a parked managed holder's row and reports
// on its renewal (PLAN.md F3): the holder is not in a job, a same-or-stronger
// or starved external waiter stands, and the arbiter has decided the park ends.
const yieldReasonIdleFlip = "idle_flip"

// holder is the in-memory snapshot of one owner's lease row plus its verified
// live identity, recomputed each cycle. It is the arbiter's unit of decision
// (INV-arbiter-2, INV-arbiter-3): everything about a holder — priority, phase,
// liveness, VRAM — is read here.
type holder struct {
	id       string
	role     string
	priority int

	// card is the card this holder currently occupies (empty when unassigned).
	card string

	// phase is the current lease phase.
	phase string

	// Job identity. jobID is the in-flight job the lease backs; jobCap is the
	// capability that job requires (a config-derived value, never a model name
	// or card number — INV-config-5).
	jobID  string
	jobCap string

	// Live identity: the PID and start-ticks the lease granted, and the kernel
	// values read at the last cycle. claimedPID/claimedStartTicks are the
	// recorded identity; livePID/liveStartTicks are the kernel values read this
	// cycle. Liveness (INV-arbiter-1) is an identity match between the two — a
	// heartbeat alone, and a reused PID (different start-ticks), are never
	// liveness evidence.
	claimedPID        int
	claimedStartTicks int64
	livePID           int
	liveStartTicks    int64

	// Times. now is the cycle's anchor.
	start     time.Time // when the lease was granted (or last renewed)
	expiry    time.Time // lease_expiry
	lastHB    time.Time // last successful heartbeat
	createdAt time.Time
	updatedAt time.Time

	// Flip tracking (INV-arbiter-5).
	flipAnchorTS   time.Time // when the current holder/anchor was established
	flipHoldUntil  time.Time // until which a flip is refused (anchor + hold)
	flipAnchorHeld bool      // whether this holder is the anchor holding a slot

	// Yield tracking (INV-arbiter-3).
	yielded    bool
	yieldUntil time.Time

	// vramAvailMB is the arbiter's view of free VRAM on the card at the last
	// cycle, from nvml (injected). 0 is the injected default when unknown.
	vramAvailMB int

	// waitStart is the holder's own wait-start anchor (INV-arbiter-11): when the
	// holder first arrived waiting for the card, so a renew can report demand
	// age without a live holder. Zero when the holder is not waiting.
	waitStart time.Time

	// hostExcluded marks the holder's role as in the configured host-RAM
	// exclusion class (INV-arbiter-12). A holder whose live identity the cycle
	// reconstructed is the only kind that carries this.
	hostExcluded bool

	// withdrawn marks the holder's wait claim as withdrawn (INV-arbiter-11): a
	// live PID alone cannot keep a withdrawn claim alive.
	withdrawn bool

	// released marks the lease released by its holder (INV-arbiter-5: the row
	// persists only as the flip-hold anchor). A released row is no longer a
	// live lease and never holds the host-RAM lock (INV-arbiter-12).
	released bool

	// hostRAMBytes is an external holder's declared host-RAM need, recorded at
	// its grant (INV-arbiter-13); 0 = undeclared (INV-arbiter-12's blanket
	// exclusion). A managed holder's need is its runtime's config figure.
	hostRAMBytes int64
}

// live reports whether this holder is live under INV-arbiter-1 (PID +
// start-tick identity match, active phase). A live holder with a live PID but
// whose start-ticks do not match is not live — a different process.
func (h *holder) live(l *livenessChecker) bool {
	if h.phase != LeasePhaseActive {
		return false
	}
	if h.livePID == 0 {
		return false
	}
	ok, err := l.check(h.claimedPID, h.claimedStartTicks, h.livePID, h.liveStartTicks, h.phase)
	if err != nil {
		return false
	}
	return ok
}

// liveNow reports whether this holder is live under INV-arbiter-1: active phase,
// a recorded owner identity, and a live PID whose start-ticks still match. A
// heartbeat alone, and a reused PID (different start-ticks), are never liveness
// evidence. liveNow needs the recorded identity, not just the live values.
func (h *holder) liveNow(l *livenessChecker) bool {
	if h.phase != LeasePhaseActive {
		return false
	}
	if h.claimedPID == 0 || h.claimedStartTicks == 0 {
		return false
	}
	if h.livePID == 0 {
		return false
	}
	ok, err := l.check(h.claimedPID, h.claimedStartTicks, h.livePID, h.liveStartTicks, h.phase)
	if err != nil {
		return false
	}
	return ok
}

// expired reports whether the lease has passed its expiry at now.
func (h *holder) expired(now time.Time) bool { return !now.Before(h.expiry) }

// holdsNow reports whether the holder HOLDS its lease at now — the ONE rule
// the decision gate and the legacy status projection share (2026-10-29).
// A released row holds only while its flip-hold window is open (INV-arbiter-5:
// the deferred restore keeps the card held; the restore actuation owns that
// row's removal). An active row holds while its owner identity is proven alive
// AND the lease is within its TTL — the TTL is the first-class death criterion
// (the original's reap() _expired branch): a service-owned row whose job ended
// must never outlive it (2026-10-29 regression: an owner-alive-only rule made
// framework-owned rows immortal and starved every render).
func (h *holder) holdsNow(l *livenessChecker, now time.Time) bool {
	if h.released {
		// INV-arbiter-5 (lane-a D1/D6, 2026-11-01): a released row is a
		// restore-debt anchor, never a live lease — it holds ONLY while its
		// flip-hold window is open (the rule this comment always stated).
		// The old fall-through to live&&!expired was a SECOND definition of
		// "live lease" over one row (contradicting leaseLive, which returns
		// false): what it actually encoded is the ROW-LIFETIME rule, now
		// named separately as retained() below.
		return h.holdOpen(now)
	}
	return h.retained(l, now)
}

// retained reports the ROW-LIFETIME rule the classification and sweep loops
// apply — distinct from holdsNow's HOLDING rule: when the row is still present
// on the card rather than a reap candidate (INV-arbiter-8's dead set). A
// released row is retained while its flip-hold window is open OR its owner
// identity verifies live within TTL: it is the flip machinery's restore-debt
// anchor and its owner's resume evidence (handoffRefusal's own-row resume
// rule), and the restore actuation, the flip-hold unlock, or these TTL/identity
// bounds own its removal — never a premature reap. An active row is retained
// while its lease is live within TTL.
func (h *holder) retained(l *livenessChecker, now time.Time) bool {
	if h.released {
		return h.holdOpen(now) || (h.live(l) && !h.expired(now))
	}
	return h.live(l) && !h.expired(now)
}

// overdueHB reports whether a heartbeat was last seen more than timeoutSecs ago.
func overdueHB(lastHB, now time.Time, timeoutSecs int) bool {
	if timeoutSecs <= 0 {
		return false
	}
	return now.Sub(lastHB).Seconds() > float64(timeoutSecs)
}

// overdueByRecordedHB reports whether the holder has not renewed its heartbeat
// within the resident-lane bound (INV-arbiter-8).
func (h *holder) overdueHB(now time.Time, timeoutSecs int) bool {
	if timeoutSecs <= 0 {
		return false
	}
	return overdueHB(h.lastHB, now, timeoutSecs)
}

// expiredYield reports whether the cooperative yield window has closed
// (INV-arbiter-3).
func (h *holder) expiredYield(now time.Time) bool {
	if !h.yielded {
		return true
	}
	if h.yieldUntil.IsZero() {
		return false
	}
	return !now.Before(h.yieldUntil)
}

// String keeps debug output readable without leaking model names or card
// numbers (INV-config-5).
func (h *holder) String() string {
	return fmt.Sprintf("holder{id=%s role=%s priority=%d card=%s phase=%s}",
		h.id, h.role, h.priority, h.card, h.phase)
}

// isDead reports whether the holder is provably dead (INV-arbiter-8): the
// recorded owner identity no longer matches the live process (PID gone or
// reused), or its heartbeat is stale past the configured bound. A live-but-
// wedged holder (fresh heartbeat) is only dead by heartbeat age.
func (h *holder) isDead(l *livenessChecker, now time.Time, timeoutSecs int) bool {
	if h.claimedPID == 0 || h.claimedStartTicks == 0 {
		return true // authority the cycle could not reconstruct is dead.
	}
	if h.livePID == 0 {
		return true
	}
	live, err := l.check(h.claimedPID, h.claimedStartTicks, h.livePID, h.liveStartTicks, h.phase)
	if err != nil {
		return true // unreadable live identity -> dead.
	}
	if !live {
		return true
	}
	// INV-arbiter-8: a live-but-wedged holder (fresh heartbeat) is reaped only
	// by heartbeat age, never before its TTL.
	return h.overdueHB(now, timeoutSecs)
}

// expiredTTL reports whether the lease has passed its expiry at now (INV-arbiter-9).
func (h *holder) expiredTTL(now time.Time) bool { return !now.Before(h.expiry) }

// holdOpen reports whether the flip-hold window is still open at now (INV-arbiter-5).
func (h *holder) holdOpen(now time.Time) bool {
	if h.flipHoldUntil.IsZero() {
		return false
	}
	return now.Before(h.flipHoldUntil)
}

// demandAge returns the wait age (seconds) of this holder's fresh same-card
// demand, if one is recorded (INV-arbiter-3).
func (h *holder) demandAge(now time.Time) int {
	if h.waitStart.IsZero() {
		return 0
	}
	age := int(now.Sub(h.waitStart).Seconds())
	if age < 0 {
		age = 0
	}
	return age
}

// isHostExcluded reports whether this holder is in the configured host-RAM
// exclusion class (INV-arbiter-12).
func (h *holder) isHostExcluded() bool { return h.hostExcluded }

// leaseLive reports whether this holder's LEASE is live (INV-arbiter-1/9/11/12):
// the recorded owner identity verifies live this cycle (INV-arbiter-1), the row
// is not a RELEASED lease kept only as the flip-hold anchor (INV-arbiter-5: a
// live PID alone cannot keep a released lease alive), and the lease is within
// its bounded TTL (INV-arbiter-9: past expiry it is expired, not an open-ended
// grant). A zero expiry (no bound recorded) cannot prove expiry and reads
// in-force — the fail-safe direction for exclusivity.
func (h *holder) leaseLive(l *livenessChecker, now time.Time) bool {
	if h.released {
		return false
	}
	if !h.expiry.IsZero() && !now.Before(h.expiry) {
		return false // INV-arbiter-9: expired, not an open-ended grant.
	}
	return h.liveNow(l)
}
