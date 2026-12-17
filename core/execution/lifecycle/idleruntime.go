package lifecycle

import (
	"fmt"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// The idle/demand runtime (INV-execution-17/18): the wiring half that feeds
// the pure ProfilePolicy (IdleReturn / Switch) with
//
//   - the REAL-WORK activity clock (INV-execution-17): only actual backend
//     execution refreshes it — a generation commit, its own end, or a
//     cooperative abort — while a dispatch that died at preflight or refusal
//     (slot.ActivityPhantom) never does (the mg3 phantom-clock fix: doomed
//     spam can no longer starve a model switch); and
//   - the standing named-profile demand (INV-execution-18): queued jobs
//     naming a registered profile different from the loaded one, whose
//     CONTINUOUS unmet wait preempts the idle grace after the configured
//     bounded delay while every no-demand case stays byte-identical to the
//     pure policy.
//
// The wiring is injectable (an injected clock and typed observation seams —
// tests drive it deterministically); the policy values are construction data,
// never compiled behavior. Owner: core/execution/lifecycle.

// DefaultDemandPreemption is the documented default of the named-demand
// preemption bound (INV-execution-18). The registry key is
// `execution.demand_preemption_seconds`: absent = this default, valid range
// 0..3600 seconds, 0 disables preemption (the named demand then waits out the
// idle grace like every switch). The registry reader is landed
// (core/config/executionknobs.go parses the key; Registry.
// DemandPreemptionSeconds reads it) and composed through
// lifecycle.DemandPreemptionFrom into plane.Options.DemandPreemption; this
// constant remains the documented default and the compile-compat fallback for
// a config source with no reader (the DefaultSwitchBackoff precedent).
const DefaultDemandPreemption = 75 * time.Second

// maxDemandPreemptionSeconds is the accepted range's upper bound
// (`execution.demand_preemption_seconds`, 0..3600): it rejects unit errors
// (milliseconds written as seconds) while leaving every realistic delay
// representable.
const maxDemandPreemption = 3600 * time.Second

// DemandPreemptedNotice is the typed log evidence of one fired named-demand
// preemption (INV-execution-18: `demand_preempted naming_wait_s=…`, naming
// the continuous wait that outranked the idle grace). Emitted exactly once per
// continuous unmet demand window — a satisfied or released demand re-arms it.
type DemandPreemptedNotice struct {
	// Profile is the registered profile the unmet demand names.
	Profile string
	// NamingWait is the demand's continuous unmet wait at the firing.
	NamingWait time.Duration
}

// Line renders the structured, greppable evidence line:
// `demand_preempted naming_wait_s=75 profile=model-small`.
func (n DemandPreemptedNotice) Line() string {
	return fmt.Sprintf("demand_preempted naming_wait_s=%g profile=%s",
		n.NamingWait.Seconds(), n.Profile)
}

// demandRow is one standing named-profile demand row (INV-execution-18): the
// wire.ProfileDemand row's life is the job's wait. since is the anchor of its
// CONTINUOUSLY-unmet window (reset whenever an observation sees it satisfied);
// preemptLogged keeps the preemption evidence once per window. id/source carry
// the wire row's identity and provenance: the operator's explicit selection
// (Queue.SelectProfile's source) is HIGHEST INTENT and outranks every queue
// demand regardless of priority band.
type demandRow struct {
	id       string
	profile  string
	source   string
	priority int
	// preempt is the queue's band-window verdict on the row
	// (wire.ProfileDemand.Preempt, docs/QUEUE_PLAN.md A.2-11).
	preempt       bool
	since         time.Time
	preemptLogged bool
}

// IdleRuntime is one entry's idle/demand runtime (INV-execution-17/18). It is
// safe for concurrent use: the actor goroutine feeds observations, the
// demand route feeds rows, and the idle-wait tick reads the decision.
type IdleRuntime struct {
	policy  ProfilePolicy
	preempt time.Duration
	now     func() time.Time
	log     func(string)

	mu     sync.Mutex
	anchor time.Time // last REAL activity (zero = none observed)
	busy   bool      // a real generation is in flight
	demand map[string]*demandRow
}

// NewIdleRuntime builds one entry's runtime. policy is the pure INV-
// execution-12 policy (its Anchor and IdleGrace come from config — the
// registry's slots.<entry>.idle_grace_seconds reader); preempt is the INV-
// execution-18 bound (0 disables preemption; negative is a construction
// error); now is the injected clock (banned idiom 7) and log the typed
// evidence sink — both required, a missing seam is a construction error.
func NewIdleRuntime(policy ProfilePolicy, preempt time.Duration, now func() time.Time, log func(string)) (*IdleRuntime, error) {
	if preempt < 0 {
		return nil, fmt.Errorf("lifecycle: demand preemption delay must not be negative (zero disables), got %s", preempt)
	}
	if preempt > maxDemandPreemption {
		return nil, fmt.Errorf("lifecycle: demand preemption delay must be in the range 0..%s, got %s", maxDemandPreemption, preempt)
	}
	if now == nil {
		return nil, fmt.Errorf("lifecycle: idle runtime clock is required")
	}
	if log == nil {
		return nil, fmt.Errorf("lifecycle: idle runtime evidence sink is required")
	}
	return &IdleRuntime{
		policy:  policy,
		preempt: preempt,
		now:     now,
		log:     log,
		demand:  map[string]*demandRow{},
	}, nil
}

// Observe consumes one typed activity observation (INV-execution-17). REAL
// execution (slot.ActivityReal) refreshes the activity clock at the
// observation's own timestamp — the abort phases are the run's LAST real-
// execution instant (D1: "the grace anchors at the cancellation moment") —
// while a phantom observation (slot.ActivityPhantom) is logged and NEVER
// touches the clock (`idle_clock_refresh=phantom-ignored`).
func (r *IdleRuntime) Observe(n slot.ActivityNotice) {
	r.mu.Lock()
	switch n.Kind {
	case slot.ActivityReal:
		r.anchor = n.At
		r.busy = n.Phase == slot.PhaseActivityRun
	case slot.ActivityPhantom:
		// Logged below; the clock is deliberately untouched.
	}
	r.mu.Unlock()
	r.log(n.Line())
}

// Demand consumes one named-profile demand row or its release
// (wire.ProfileDemand; INV-queue-17's feed — demand data, never authority).
// A redelivery of a standing row is idempotent: its continuous-unmet anchor
// never moves backward.
func (r *IdleRuntime) Demand(d wire.ProfileDemand) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.Profile == nil {
		delete(r.demand, d.DemandID)
		return
	}
	if row, ok := r.demand[d.DemandID]; ok {
		row.priority = d.Priority // the freshest row wins; the anchor stays
		row.preempt = d.Preempt
		return
	}
	r.demand[d.DemandID] = &demandRow{
		id:       d.DemandID,
		profile:  *d.Profile,
		source:   d.Source,
		priority: d.Priority,
		preempt:  d.Preempt,
		since:    r.now(),
	}
}

// betterDemandTarget orders two unmet demand rows by intent: the OPERATOR's
// explicit selection is highest intent (Queue.SelectProfile is the operator's
// standing choice — it outranks every queue demand regardless of priority
// band, the named-profiles-for-explicit-selection precedence), then the
// queue's admitted priority band, band 1 strongest (INV-queue-3/4, carried
// unchanged), then the oldest continuous unmet anchor (the longest-waiting
// demand), then the demand id for total determinism (rows carry no admission
// sequence). The original parity: mg3's `_remote_profile_policy._ordered_pending`
// takes the lowest band first.
func betterDemandTarget(a, b *demandRow) bool {
	if (a.source == wire.ProfileDemandSourceOperator) != (b.source == wire.ProfileDemandSourceOperator) {
		return a.source == wire.ProfileDemandSourceOperator
	}
	if a.priority != b.priority {
		return a.priority < b.priority
	}
	if !a.since.Equal(b.since) {
		return a.since.Before(b.since)
	}
	return a.id < b.id
}

// naming reports the standing named-profile demand that steers the target —
// the highest-intent unmet row (operator selection first, then the queue row
// of the strongest band; ties: oldest unmet anchor) — and its continuous unmet
// wait. A row naming the loaded profile is SATISFIED: its window resets (it
// is met now) and it exerts no UNMET pressure (no preemption window) — but it
// still PINS the loaded profile against idle-return (the row's life is the
// job's wait; Decide's standing clause). nil / 0 when no unmet row stands.
func (r *IdleRuntime) naming(loaded string, now time.Time) (*demandRow, time.Duration) {
	var top *demandRow
	for _, row := range r.demand {
		if row.profile == loaded {
			row.since = now
			row.preemptLogged = false
			continue
		}
		if top == nil || betterDemandTarget(row, top) {
			top = row
		}
	}
	if top == nil {
		return nil, 0
	}
	wait := now.Sub(top.since)
	if wait < 0 {
		wait = 0 // a clock reset cannot manufacture a long unmet window
	}
	return top, wait
}

// LatchView reports the switch-latch clear-condition evidence (INV-
// execution-10's two named conditions) from this runtime's demand view:
// noDemand — no standing named-profile demand row remains (the failed demand
// is moot); loadedSatisfies — every standing row names the loaded profile
// (the request is already satisfied). The same view feeds the transaction's
// SwitchEvidence and the recovery path's latch clear (switchwire.go), so the
// latch clears in exactly one place and a cleared latch re-enables switching.
func (r *IdleRuntime) LatchView(loaded string) (noDemand, loadedSatisfies bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.demand) == 0 {
		return true, false
	}
	for _, row := range r.demand {
		if row.profile != loaded {
			return false, false
		}
	}
	return false, true
}

// Decide is the idle-wait observation (INV-execution-12/18): it reports the
// profile the entry settles to now ("" = stay) through the pure Switch
// decision and logs the typed preemption evidence when a persistent unmet
// named demand fired. The no-demand answer is byte-identical to the pure
// ProfilePolicy.IdleReturn. INV-execution-12 rule 4 fires "with NO demand":
// a standing named row IS demand (the row's life is the job's wait —
// core/wire.ProfileDemand; the queue releases it when the job
// terminates), so a satisfied row pins the loaded profile against the idle
// return and the anchor flip waits for the row's release AND the grace.
func (r *IdleRuntime) Decide(loaded string) string {
	r.mu.Lock()
	now := r.now()
	idleFor := time.Duration(0)
	if !r.anchor.IsZero() {
		idleFor = now.Sub(r.anchor)
	}
	row, unmetFor := r.naming(loaded, now)
	var target string
	var preempted bool
	if row == nil {
		// No UNMET named demand (no row stands, or every standing row is
		// satisfied — satisfied rows all name the loaded profile in this
		// branch): rule 4's idle-return branch. A standing row IS demand and
		// pins the loaded profile (the original's _remote_profile_policy kept
		// the demanded profile while a pending named job stood); live work
		// does too (busy). The pure policy is called unchanged — only its
		// demand input carries the standing fact.
		target = r.policy.IdleReturn(loaded, idleFor, r.busy || len(r.demand) > 0)
	} else {
		// An unmet named demand stands: the preemption / grace-switch branch,
		// demand = busy exactly as before (INV-execution-18's semantics are
		// untouched — a live generation is the only thing that outranks the
		// demand's switch).
		target, preempted = r.policy.Switch(loaded, idleFor, r.busy, row.profile, row.preempt, unmetFor, r.preempt)
	}
	var notice *DemandPreemptedNotice
	if preempted && !row.preemptLogged {
		row.preemptLogged = true
		notice = &DemandPreemptedNotice{Profile: row.profile, NamingWait: unmetFor}
	}
	r.mu.Unlock()
	if notice != nil {
		r.log(notice.Line())
	}
	return target
}
