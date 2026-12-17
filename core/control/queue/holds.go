package queue

import "time"

// Hold classification (INV-queue-7).
//
// INV-queue-7: holds split into correctness holds (unbounded, each with a named
// unblock condition) and policy holds (bounded by the held job's band wait
// window, W(band)). Only correctness holds are never-yield.
//
// The queue reads each correctness hold's named-condition state through an
// injected provider and applies the hold taxonomy + band windows itself.
// INV-queue-6: the hold gate and dispatch ordering read the same window
// table (QUEUE_PLAN R2). A reason exists here only while code produces it: a vocabulary entry
// with no producer is a contract with no owner (2026-11-12, CO-16 deleted four
// that no code ever set).

// HoldReason is the hold vocabulary. Values are stable; add new ones only as new
// named conditions are contracted.
type HoldReason string

const (
	// Correctness holds (unbounded; each has a named unblock condition).
	// NamedModelHold (INV-queue-14) is a correctness hold with the readable
	// reason `named_model_not_loaded`: a job that names a model waits for
	// exactly that profile and is never dispatched-then-failed at preflight.
	// Its named unblock condition is "the named model's registered profile is
	// the loaded profile on the slot (exact profile)"; the queue reads that
	// fact through the injected ProfileReadiness seam (namedmodel.go). It is
	// enforced in selectNext (the job is skipped, never refused at admission)
	// and, being a correctness hold, it never yields to the band window.
	NamedModelHold HoldReason = "named_model_not_loaded"
	// SourceBudgetExhausted (INV-queue-18) is a correctness hold with the
	// readable reason `source_budget_exhausted`: a submitter source that
	// produced the configured consecutive run of hard context refusals has
	// its queued and newly admitted jobs held (doomed-source circuit breaker,
	// sourcebreaker.go). Its named unblock condition is "the source is
	// explicitly released (ReleaseSource / ReleaseAllSources) or the safety-
	// net cooldown lapses (queue.source_breaker_hold_seconds; <= 0 =
	// explicit-release-only)". Like NamedModelHold it is enforced in
	// selectNext (skipped, never refused at admission) and never yields to
	// the band window.
	SourceBudgetExhausted HoldReason = "source_budget_exhausted"
	// ContextFitDeferred (INV-queue-15's fit clause, fit.go; operator
	// 2026-12-01 "skip if doesn't fit") is the chain walk's fit filter: every
	// free entry left to the job is one whose context cannot hold its prompt
	// estimate plus output reserve. Named unblock condition: an entry the job
	// fits frees (or a slot reports a profile it fits). Never-yield — serving
	// a job that does not fit is the failure the gate prevents — and a walk
	// filter, not a refusal: the job keeps its place and its age. A job that
	// fits no entry at its largest registered context never waits here: it
	// fails at once with `context_length_exceeded`.
	ContextFitDeferred HoldReason = "context_fit_deferred"
	// Policy holds (bounded by the band window; release once it is out).
	// MaintenanceHold is the deploy drain's hold (drain.go, INV-queue-24):
	// while a drain stands, a job below band 1 waits. Named unblock
	// conditions: the drain is released, its deadline passes, the control
	// process restarts (the drain lives in memory), or the hold's age reaches
	// the job's band window.
	MaintenanceHold HoldReason = "maintenance_hold"
	// CanaryFollowupDeferred (P0 rework mechanism 3, lane-b F4; the turn gap
	// 2026-11-17) is the bounded keep-ahead deferral: while an entry's canary
	// window is live, a job of another conversation of no-better aged
	// priority than the canary's band waits, whether or not the continuation
	// is queued yet (two coder sessions otherwise take strict turns, a KV
	// swap each). A job with no session waits only behind queued canary work.
	// Named unblock conditions: the window lapses, the job STRICTLY outranks
	// the canary's band in aged priority, it is the canary's own work, it
	// is due at the canary's band (policy hold — INV-queue-6/7, B11), or,
	// inside
	// the canary's family, its conversation is not in a tool loop on the
	// entry (new there, or its last turn ended without a tool follow-up) or
	// it is the family's root conversation. Enforced in
	// selectNext and, per entry, in the chain walk's gate (entrygate.go).
	CanaryFollowupDeferred HoldReason = "canary_followup_deferred"
	// ResidencyDeferred (P1, plan §P1) is the bounded residency deferral: a
	// FOREIGN waiter does not displace a measurable multi-10K-token incumbent
	// RESIDENCY (the expected re-prefill a displacement would trigger) for
	// its own cheap dispatch. Named unblock conditions (ordering.go
	// residencyDeferred): the waiter's aged priority STRICTLY outweighs the
	// cost's band (residencyCostBand), the incumbent's residency becomes
	// unmeasurable or cheap, the waiter turns out to run on another entry,
	// the job is due at the incumbent's band or stronger
	// (policy hold — INV-queue-6/7, B11), or the hold's TOTAL span reaches min(the protected cost, the plan's ~30s
	// p95 bound) — the cost-based hold expires at the bound and never
	// re-arms. Enforced in selectNext and, per entry, in the chain walk's
	// gate (entrygate.go): the job may take another free entry.
	ResidencyDeferred HoldReason = "residency_deferred"
	// RuntimeGroupDeferred (INV-queue-23, entrygate.go) is the chain walk's
	// grouping on a fall-through entry: every free entry left to the job is
	// one where it would switch the runtime while that runtime still has
	// queued work of the job's aged band or stronger. Named unblock
	// conditions: that work is gone, the job's aged band is stronger than
	// all of it, it is due on that entry at that work's band (policy hold —
	// INV-queue-6/7, B11), or it is a band-1 coder turn past its window. It is a
	// walk filter for one pass (the job keeps its place and its age and may
	// take another entry); its evidence is `runtime_group_deferred=true` on
	// the `dispatch_hold` line.
	RuntimeGroupDeferred HoldReason = "runtime_group_deferred"
	// P1DemandDeferred is the fallback gate (INV-queue-19, fallbackgate.go)
	// by name: a chain entry is free for the job and carries queued band-1
	// work, so a job below band 1 does not take it. Named unblock conditions:
	// that band-1 work is dispatched or gone, or the job is due (policy hold,
	// INV-queue-6/7). A walk filter for one pass, like RuntimeGroupDeferred.
	P1DemandDeferred HoldReason = "p1_demand_deferred"
	// ElasticDeferred is the same gate's band-5 clause by name (2026-11-10):
	// a chain entry is free for the job, but an earlier entry of its chain is
	// busy with band-5 work, and a job above band 5 waits for that one
	// instead of falling down its chain. Named unblock conditions: the
	// earlier entry frees or takes work above band 5, or the job is due.
	ElasticDeferred HoldReason = "elastic_deferred"
	// ConcurrencyRankDeferred is the within-P1 concurrency rank by name
	// (operator 2026-12-06): on a concurrent entry, a non-coder (no llm.coding
	// capability) may take at most one slot when coders are queued. Named
	// unblock conditions: a queued coder is dispatched or gone, or the
	// non-coder's slot frees. A walk filter for one pass (the job keeps its
	// place and its age).
	ConcurrencyRankDeferred HoldReason = "concurrency_rank_deferred"
	// ContextBudgetExceeded names the budget gate's plain refusal
	// (operator 2026-12-05, amended 2026-12-06): the committed context of all
	// live occupants plus the incoming job would exceed the entry's kv_budget_tokens.
	// Named unblock conditions: an occupant's turn ends (freeing its committed
	// context), or the incoming job's charge drops. A walk filter for one pass
	// (the job keeps its place and its age).
	ContextBudgetExceeded HoldReason = "context_budget_exceeded"
	// CapacityHeld names the capacity gate's plain refusal (operator
	// 2026-12-07: a held job logged reason= empty while every named flag was
	// false): every entry of the job's chain is busy past the model's
	// max_concurrent_jobs (the entry is at capacity), or the seam carries no
	// load evidence at all. Named unblock conditions: an occupant's turn ends
	// (the entry drops under capacity) or the job's model declares a larger
	// concurrency. A walk filter for one pass (the job keeps its place and its
	// age) — observability only, never a new gate.
	CapacityHeld HoldReason = "capacity_held"
	// ModelHeld names the capacity gate's same-model refusal (finding 6,
	// 2026-12-05 review): the entry is busy, has spare concurrency, and the
	// budget holds — but its occupant runs a DIFFERENT model, and the lifecycle
	// forbids swapping a runtime under a running generation. The evidence facts
	// carry the occupant and incoming model (`occmodel=… incoming=…`), so the
	// name stays short next to CapacityHeld (operator 2026-12-09: rename
	// entry_model_mismatch -> model_held). Named unblock conditions: the
	// occupant's turn ends, or a same-model occupant is the entry's live load.
	// A walk filter for one pass, like CapacityHeld.
	ModelHeld HoldReason = "model_held"
	// EntryBreakerHeld (CORE_REQUESTS 2026-12-06 L140) is the hold the row
	// sees while the accept-then-fail breaker's demotion stands (INV-queue-25):
	// the job's entry for its runtime is demoted by the accept-then-fail
	// breaker — the hold the row sees while the demotion stands. The hold ends
	// at the served terminal or the hold lapse, both existing; the demotion is
	// never a job outcome (the job keeps its place, age and due rank), so the
	// reason only names what the walk already filters.
	EntryBreakerHeld HoldReason = "entry_breaker_held"
)

// HoldCategory classifies a hold.
type HoldCategory int

const (
	// CorrectnessHold is unbounded and never-yield.
	CorrectnessHold HoldCategory = iota
	// PolicyHold is bounded by the held job's band window; it releases once
	// the window is out.
	PolicyHold
)

// category returns the hold's category (INV-queue-7).
func (r HoldReason) category() HoldCategory {
	switch r {
	case NamedModelHold, SourceBudgetExhausted, ContextFitDeferred, EntryBreakerHeld:
		return CorrectnessHold
	case MaintenanceHold, CanaryFollowupDeferred, ResidencyDeferred, RuntimeGroupDeferred, P1DemandDeferred, ElasticDeferred, ConcurrencyRankDeferred, ContextBudgetExceeded, CapacityHeld, ModelHeld:
		return PolicyHold
	default:
		// Unknown reasons are treated as policy holds: they cannot block
		// dispatch forever by failing to classify.
		return PolicyHold
	}
}

// holdState is the injected named-condition state for a correctness hold. The
// queue asks it whether the hold's named unblock condition is met.
type holdState struct {
	Reason HoldReason
	// Unblock reports the named unblock condition has been met (the named
	// model loaded / the source released). It is authoritative for the
	// correctness hold's release.
	Unblock bool
	// Age is the time the hold has been active (for policy-bound checks).
	Age time.Duration
}

// holdGate decides whether a held job may dispatch now.
type holdGate struct {
	bw bandWaitSource
}

// newHoldGate builds a hold gate reading the same window table the orderer
// reads (INV-queue-6).
func newHoldGate(bw bandWaitSource) *holdGate {
	return &holdGate{bw: bw}
}

// Decision is the hold gate's verdict for one job.
type Decision struct {
	// Hold reports the job must not dispatch on this pass.
	Hold bool
	// Release reports a policy hold has reached the job's band window and the
	// job may dispatch now.
	Release bool
	// Reason names why the job is held, if held.
	Reason HoldReason
}

// Gate evaluates a held job of the given band against its category and the
// band's wait window W(band).
//
//   - correctness hold: never yield. Dispatch only when its named unblock
//     condition is met (holdState.Unblock). While the condition is unmet the
//     job holds and never yields, whatever the window.
//   - policy hold: yield (defer) until the hold's age reaches W(band); then
//     release. There is no disabled window (QUEUE_PLAN A.1).
func (g *holdGate) Gate(h holdState, band int, now time.Time) Decision {
	switch h.Reason.category() {
	case CorrectnessHold:
		if h.Unblock {
			return Decision{} // condition met -> dispatchable (no hold)
		}
		return Decision{Hold: true, Reason: h.Reason} // never yield
	default: // PolicyHold
		if h.Age >= time.Duration(g.bw.BandWaitSecs(band))*time.Second {
			return Decision{Release: true}
		}
		return Decision{Hold: true, Reason: h.Reason}
	}
}
