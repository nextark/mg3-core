package slot

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// ErrStopped reports that the actor's Run loop has returned and a driver call
// could not be delivered. It is never silent: a send helper that cannot
// deliver reports this error (INV-execution-1: an offer is never silently
// dropped).
var ErrStopped = errors.New("slot actor stopped")

// ErrWakeUnauthorized reports that a wake was refused at delivery: the token
// did not match the configured wake token (INV-execution-10: on-demand
// recovery is an authenticated wake). The refusal is typed and the wake is
// never published to the wait boundary.
var ErrWakeUnauthorized = errors.New("slot: wake token not authorized")

// ErrWakeBusy reports that a wake could not be published to the actor without
// blocking and was dropped instead: the events queue is full, or a relaunch
// attempt for this actor is already in flight (INV-execution-10's single
// flight — a second wake during an in-flight recover is dropped and counted,
// never queued behind the attempt). A wake is FIRE-AND-FORGET demand
// (plane/router.go's wake): the router counts this drop like any undeliverable
// observation and the caller's bounded retry (the device-a client's 2s poll)
// re-drives it. Offers never take this path — their sends stay blocking
// (INV-execution-1, send() below).
var ErrWakeBusy = errors.New("slot: wake dropped (actor busy)")

// readinessProbeTimeout bounds every positive readiness probe the actor makes
// (the offer-admission gate, INV-execution-5/9, and the remote wake boundary,
// INV-execution-10): a hung endpoint must not stall the actor's heartbeats.
const readinessProbeTimeout = 5 * time.Second

// runtimeSwapBound bounds the serve-set swap at admission (RuntimeSet.
// EnsureRuntime — a loaded peer's SIGTERM→drain→SIGKILL stop plus the target
// spawn): the stop's internal watchdog is the lifecycle's stop grace (10s),
// so 30s is the honest outer bound, never an open-ended actor stall.
const runtimeSwapBound = 30 * time.Second

// runtimeDrainBound bounds a managed unit's start or stop: its own timeouts
// (TimeoutStartSec and TimeoutStopSec, both 180 s) plus a confirmation margin.
const runtimeDrainBound = 200 * time.Second

// wakeRecoverBound bounds one spawned relaunch attempt (INV-execution-10's
// wake-recover seam, Options.Recover): the device pack's 300s ready timeout
// plus probe margin. The executor (lifecycle.NewWakeRecover) applies the same
// bound internally; this is the actor's own backstop so a foreign seam can
// never park the single-flight flag forever.
const wakeRecoverBound = 320 * time.Second

// LeaseAPI is the lease lifecycle the actor owns for its own card (INV-
// execution-1/2/4). A remote slot holds no local lease and passes a nil
// LeaseAPI (INV-execution-9). It is exported because the lifecycle package's
// local backend implements it.
type LeaseAPI interface {
	// Acquire offers the job to the local card and reports the card's
	// decision plus the granted lease id. priority is the job's ADMITTED
	// priority (wire.Dispatched.Priority), carried unchanged onto the lease
	// (INV-queue-4: the lease boundary validates it 1-5 and never re-clamps,
	// defaults or re-ranks it). Outcome uses the closed
	// wire.OfferAck vocabulary (accepted | busy | refused): the decision and
	// the ack share one owner (core/wire), so the two cannot drift.
	Acquire(jobID string, priority int, payload json.RawMessage) (LeaseOutcome, error)
	// Renew renews the actor's live lease and reports whether it still holds
	// it (INV-execution-2) and whether the arbiter asks it to yield the card
	// at its next job boundary (INV-execution-20).
	Renew(jobID string) Renewal
	// Release returns the actor's own lease at the job boundary (INV-
	// execution-4). Release is idempotent: releasing a lease that is not held
	// is a successful no-op, so the actor may retry a failed release.
	Release(jobID string) error
}

// Renewal is one lease renewal's answer (INV-execution-2/20). Held false means
// the lease is gone (the boundary observes the expiry). Yield true is the
// arbiter's cooperative-yield request — stronger (or, past an idle holder's
// grace, same-or-stronger external) same-card work waits — and the actor
// honours it at its next job boundary: a parked lease releases at once, a
// running job finishes first (INV-execution-2) and its boundary skips the
// warm park. YieldPriority is the waiter's priority when reported.
type Renewal struct {
	Held          bool
	Yield         bool
	YieldPriority int
}

// LeaseOutcome is the local card's decision on one offer (INV-execution-1).
type LeaseOutcome struct {
	// Outcome is the wire.OfferAck outcome vocabulary (accepted | busy |
	// refused). Anything else admits nothing (fail closed).
	Outcome string
	// LeaseID is the granted lease id. Admission requires it: a generation
	// runs only with its lease identity (the slot state reports it).
	LeaseID string
	// Held reports that a busy answer named a live holder of the card (the
	// arbiter's `busy` refusal or its `yielded` outcome): the offer's busy
	// ack carries wire.OfferCauseLeaseHeld (CO-9) and RetryAfterSecs, the
	// arbiter's own hint of when its answer can next change.
	Held           bool
	RetryAfterSecs int
	// Reason names the refusal's substance in the arbiter's own words
	// (2026-12-10, FINDINGS-card-a-flip-wedge): the busy ack's `reason`, so
	// the queue's hold is readable as WHY, not only as a cause code. Empty
	// when the arbiter named no detail.
	Reason string
}

// event is one inbound transition the actor processes (INV-execution-1). Each
// carries exactly one concrete kind, marked by the event() method so the
// switch in step can discriminate it.
type event interface{ event() }

// offerEvent admits a dispatched job (INV-execution-1): the slot targets its
// own entry, resolves the runtime per INV-execution-8 (the chain-entry clause
// for a chain-targeted dispatch to a runtime-declaring entry; the persona
// binding otherwise), proves readiness before use (INV-execution-5/9),
// acquires its own lease and runs the job through its client; the result flows
// back as a completeEvent. It is the wire.Dispatched offer verbatim — the wire
// is the vocabulary.
type offerEvent struct {
	jobID string
	// offerSeq names the frame that carried the offer (wire.Dispatched.
	// OfferSeq); every answer echoes it (N-4b).
	offerSeq int64
	// offerEpoch names the control process that sent the frame
	// (wire.Dispatched.OfferEpoch); every answer echoes it (N-4c).
	offerEpoch string
	persona    string
	capability string
	entry      string
	// priority is the job's admitted priority (wire.Dispatched.Priority,
	// INV-queue-4): the lease acquires with it unchanged.
	priority int
	payload  json.RawMessage
	// subject and session are the admitted identity (wire.Dispatched), carried
	// on the run's context for the runtimes that bind their cache to it.
	subject string
	session string
	// starved: the queue offered the job past its band's wait window
	// (wire.Dispatched.Starved): the park's policy holds yield to it.
	starved bool
	// runtime is the registered runtime that must SERVE the job — the INV-
	// execution-8 decision (a chain-targeted offer's declared entry runtime,
	// else the persona binding's model key). It is the completion identity's
	// source (INV-queue-13 executed_runtime) and the swap target on a serve-
	// set entry (RuntimeSet). Never a caller model name. On a ServedIdentity
	// entry admission replaces it with the identity the probe observed.
	runtime string
	// namedModel is the job's named model (wire.Dispatched.NamedModel,
	// INV-queue-14): "" when the job names none.
	namedModel string
	// wantIdentity is the identity a ServedIdentity entry must be serving
	// for the job to run there (identityWant): "" = whatever it serves.
	wantIdentity string
}

func (offerEvent) event() {}

// ack is the answer to this offer, naming its frame (N-4b, N-4c).
func (ev offerEvent) ack(outcome string) wire.OfferAck {
	return wire.OfferAck{JobID: ev.jobID, OfferSeq: ev.offerSeq, OfferEpoch: ev.offerEpoch, Outcome: outcome}
}

// offerOf builds the actor's offer event from the wire dispatch (Persona +
// Entry targeting, INV-execution-8 / INV-queue-15; the admitted priority
// unchanged per INV-queue-4).
func offerOf(d wire.Dispatched) offerEvent {
	return offerEvent{
		jobID:      d.JobID,
		offerSeq:   d.OfferSeq,
		offerEpoch: d.OfferEpoch,
		starved:    d.Starved,
		persona:    d.Persona,
		capability: d.Capability,
		entry:      d.Entry,
		priority:   d.Priority,
		payload:    d.Payload,
		subject:    d.Subject,
		session:    d.SessionID,
		namedModel: d.NamedModel,
	}
}

// completeEvent delivers the run's result for the running job (INV-execution-11
// builds the signal at the boundary). runtime is the runtime that SERVED the
// run (offerEvent.runtime); empty falls back to the client's Key() at the
// boundary (an external completion has no dispatch identity).
type completeEvent struct {
	jobID   string
	res     ClientResult
	runtime string
}

func (completeEvent) event() {}

// cancelEvent is a peer-EOF observation of the exact job (INV-execution-3): it
// does not interrupt the run, it marks the job so the completion boundary
// reports no continuation opportunity and the terminal outcome "cancelled".
type cancelEvent struct {
	jobID string
}

func (cancelEvent) event() {}

// wakeEvent is an on-demand wake/recover of a remote slot's serial actor
// (INV-execution-10's seam), published at the wait boundary.
type wakeEvent struct{}

func (wakeEvent) event() {}

// recoverDoneEvent reports one spawned relaunch attempt's end (INV-
// execution-10, Options.Recover): the actor then does one bounded readiness
// re-probe at the wait boundary and applies the ordinary wake phase rules. It
// never carries the attempt's error — the attempt's typed outcome is its own
// evidence (the composition's `wake_recover …` line). It never re-spawns:
// re-arming the demand is the caller's next wake (paced by the executor's
// attempt cooldown).
type recoverDoneEvent struct{}

func (recoverDoneEvent) event() {}

// heartbeatEvent renews the lease throughout inference (INV-execution-2) and
// retries an open job boundary (INV-execution-4).
type heartbeatEvent struct{}

func (heartbeatEvent) event() {}

// DefaultCancelAbortBudget is the documented default of the cooperative-
// cancel confirmation budget (D2, Options.CancelAbortBudget). The registry
// key is `execution.cancel_abort_budget_seconds`: absent = this default,
// valid range 0..3600 seconds, 0 disables the abort acceptance (a cancelled
// attempt then keeps the conservative quiescence proof requirement). The
// absent-key default is applied ONCE at the config parse boundary
// (core/config/executionknobs.go — the key's one named reader,
// Registry.CancelAbortBudgetSeconds, landed with the config packet); the
// composition wires the reader's value verbatim (a present 0 passes through
// as DISABLED, never folded back into this default).
const DefaultCancelAbortBudget = 30 * time.Second

// Options are the actor's construction seams. Every seam is mandatory: no
// observation is silently dropped at construction.
// DeltaSink is the optional live-token-delta seam of an execution client
// (the retired queue_stream's live chunks). The actor installs a per-run sink;
// nil clears it. A client that serves ONE run at a time implements this.
type DeltaSink interface {
	SetDeltaSink(func(delta string))
}

// JobDeltaSink is the optional live-token-delta seam of an execution client
// that serves CONCURRENT generations (INV-execution-1 as amended): the sink is
// keyed by job id, so each concurrent run's deltas route to its own job and
// none overwrites another. The actor prefers this over DeltaSink when the
// client implements it AND a concurrent slot may admit more than one run. A
// client that implements only DeltaSink keeps its single sink (correct for a
// capacity-1 slot, the serial floor); a concurrent slot whose client lacks
// JobDeltaSink would route every run's deltas to the last-installed sink, so
// the plane wires JobDeltaSink for any entry that can serve a concurrent model.
type JobDeltaSink interface {
	SetJobDeltaSink(jobID string, sink func(delta string))
}

type Options struct {
	// Lease is the local card's lease lifecycle. Nil for a remote slot (no
	// local GPU lease — INV-execution-9). Pass an untyped nil, never a typed
	// nil interface value: a non-nil interface holding a nil pointer is
	// treated as a real lease by the actor.
	Lease LeaseAPI
	// IdleHoldFor resolves one persona's idle_hold_secs (G3's warm-window
	// park — config personas.go's IdleHoldSecs, long parsed and never read):
	// the job boundary holds the lease for this window ("long enough to
	// absorb a real burst, short enough that a quiet card returns to elastic
	// P5 work"; canaries 30s, render 0 — never parks). nil reads 0 (no park —
	// the render policy).
	IdleHoldFor func(persona string) time.Duration
	// IdleGrace resolves the card's managed_idle_flip_secs (config/cards.json:
	// "the idle holder's grace against a same-or-higher external request") —
	// the same value the arbiter's idle-flip reads. A parked lease answers an
	// equal-priority offer for ANOTHER runtime busy until the park has been
	// idle this long (admitOffer). nil or 0 reads no grace: such an offer
	// joins at once.
	IdleGrace func() time.Duration
	// Heartbeat is the lease renewal / boundary-retry period. Must be > 0.
	Heartbeat time.Duration
	// JobWallClock is the configured job wall-clock bound (INV-execution-14,
	// the queue.job_wall_clock_seconds value of INV-config-13): a run that
	// exceeds it is terminal-typed at the job boundary. 0 disables the bound;
	// a negative value is a construction error, never a silent disable.
	JobWallClock time.Duration
	// Now is the actor's injected time source (banned idiom 7: this package
	// never calls time.Now). Required: a missing clock is a construction
	// error, never a silent wall-clock default.
	Now func() time.Time
	// Log delivers the typed DeadlineNotice when a run's wall-clock expiry is
	// observed (INV-execution-14: typed error + log). Required: the
	// observation is never silently dropped at construction.
	Log func(DeadlineNotice)
	// RefusalLog delivers the typed RefusalNotice evidence of one classified
	// failure or pending observation (INV-execution-15/16:
	// `refusal_class=hard|transient|pending` in the logs). Optional
	// diagnostic sink: nil records no line (the durable job.error and the
	// hold behaviour are independent of it).
	RefusalLog func(RefusalNotice)
	// Activity delivers the typed activity observations of every dispatched
	// offer and every real-execution end (INV-execution-17: the real-work
	// activity clock's feed — real vs phantom-ignored). Required: an
	// observation is policy feed and is never silently dropped at
	// construction. The wiring is injectable (tests record it; the
	// composition feeds the idle runtime).
	Activity func(ActivityNotice)
	// AbortLog delivers the typed cooperative-abort evidence (D1/D2:
	// `cancel_abort_accepted` / `deadline_abort`, each with its phase).
	// Required: the abort events are never silently dropped at construction.
	AbortLog func(AbortNotice)
	// CancelAbortBudget is the bounded confirmation budget of a cooperative
	// client cancel (D2, INV-execution-4's cancel-abort acceptance): when the
	// cancelled run's abort confirmation (its completion) arrives within this
	// window of the cancel observation, and the positive quiescence proof
	// cannot be obtained, the cancel's own socket abort IS accepted as the
	// job's quiescence resolution (`cancel_abort_accepted`) and the boundary
	// continues with the warm state preserved. A late or absent confirmation
	// is an UNKNOWN attempt: it keeps the conservative fail-closed proof
	// requirement and the acceptance never applies. 0 disables the acceptance
	// (conservative only); negative is a construction error, never a silent
	// disable. The value is config-driven (the documented registry key is
	// `execution.cancel_abort_budget_seconds`, default 30, range 0..3600 —
	// its one named reader, Registry.CancelAbortBudgetSeconds, wires through
	// the plane's knob resolution, core/execution/plane/knobs.go).
	CancelAbortBudget time.Duration
	// Quiescence proves the card quiescent for the job (INV-execution-4): the
	// lease releases and the completion signal emits only after a positive
	// proof — or, for a cooperatively cancelled job whose abort confirmation
	// landed inside CancelAbortBudget, after the documented cancel-abort
	// acceptance (D2). Called at the job boundary and retried at heartbeat
	// ticks until resolved (fail closed).
	Quiescence func(jobID string) (QuiescenceProof, error)
	// Completing delivers the job's completion receipt (INV-execution-11).
	// Called once the quiescence proof for the job is positive; retried at
	// heartbeat ticks until it succeeds (the receipt is the durable truth).
	Completing func(jobID string, signal CompletionSignal) error
	// Failing delivers the job's terminal error as a job.error (INV-
	// execution-5: a failed run maps to job.error, never a fake done
	// receipt). Called on the same boundary as Completing — after the
	// quiescence proof — and retried at heartbeat ticks until it succeeds.
	// code is the error code (RunFailedCode), msg names the failure, and
	// incidentID is the run's interruption identity (the queue-fixes design
	// note): the arbiter stop-grant ID when the failure's
	// RunError carried one (the lifecycle's racing-completion path),
	// EMPTY for every other failure. It is additive, opaque data
	// (INV-config-5): passed through to the plane's router untouched,
	// never interpreted or logged here.
	Failing func(jobID string, code, msg, incidentID string) error
	// Select resolves the model a job's persona binding requires (INV-
	// execution-8's persona-binding clause). Required: a job is never
	// admitted without a resolvable binding, and the binding never comes from
	// a caller model name. A chain-targeted dispatch to a runtime-declaring
	// entry additionally consults the optional ChainEntrySelector capability
	// (the chain-entry clause).
	Select Selector
	// Capacity resolves how many independent generations the job's RUNTIME
	// admits CONCURRENTLY on this card (INV-execution-1 as amended): the
	// resident model's max_concurrent_jobs (models.json), read through the
	// config registry. It is a general config-driven property any model can
	// declare, never a per-model constant in code. nil (the default) and any
	// answer <= 1 read the SERIAL FLOOR: the actor admits exactly one
	// generation, the existing behavior, unchanged. A runtime answering > 1
	// opts that entry into concurrent sessions — the actor then admits up to
	// that many generations on one card, sharing one lease and one loaded
	// model, each with its own run/boundary. The plane wires this to the
	// registry (lifecycle.RegistrySelector's ModelForPersonaOn ->
	// Model.MaxConcurrentJobs); the engine-side proof is the Model-B dual-256K
	// verdict (a model-benchmark verdict).
	Capacity func(runtimeKey string) int
	// Entry is the opaque config entry id this actor serves (the chain entry
	// the queue targets, INV-queue-15 — a local card or a remote slot,
	// indistinguishable, INV-config-5). A targeted offer for another entry is
	// refused (this actor cannot run that entry's job). Empty means the actor
	// serves no named entry and accepts only un-targeted (legacy) offers.
	Entry string
	// WakeAuth is the token that authorizes an on-demand wake/recover of this
	// actor's backend (INV-execution-10). Empty means no wake is ever
	// authorized (fail closed): every Wake is refused with
	// ErrWakeUnauthorized.
	WakeAuth string
	// Recover is the optional relaunch seam of a REMOTE slot's backend
	// (INV-execution-10's recovery executor — the composition binds
	// lifecycle.NewWakeRecover over the entry's device control channel). When
	// the wake's readiness probe fails at the wait boundary, the actor spawns
	// ONE bounded attempt in its own goroutine (single-flight per actor: a
	// second wake during an in-flight recover is dropped and counted at
	// delivery, ErrWakeBusy — never queued behind the attempt). nil =
	// probe-only (today's behavior): local cards pass nil and stay unchanged.
	// The actor goroutine never blocks on it (offers keep flowing); the
	// attempt's own typed evidence is its outcome line (the composition's
	// `wake_recover …`), and its end re-probes at the wait boundary.
	Recover func(ctx context.Context) error
	// OfferAck answers a dispatched offer (INV-execution-1, the wire.OfferAck
	// taxonomy the queue's INV-queue-8 backoff reads).
	OfferAck func(wire.OfferAck)
	// Chunk is the live token delta seam (the retired queue_stream's live
	// chunks): deltas flow to the caller while the generation runs.
	Chunk func(jobID, delta string)
	// CancelAck answers a peer-EOF cancellation observation (INV-execution-3:
	// the contract's {"state":"cancelling"} — wire.CancelAck, the wire owns
	// the vocabulary).
	CancelAck func(wire.CancelAck)
	// StateOut receives the slot-actor state JSON on every state change
	// (INV-execution-1).
	StateOut func(string)
	// StateSink delivers the typed phase snapshot on every state change, the
	// L311 disclosed wire exposure (slot.state): the plane wires it to its
	// sender so the control's slot-idle sink can reconcile zombie running
	// rows. nil = no sink (the actor never blocks on a missing sink). The
	// snapshot carries the attempt-scoped reconcile's evidence (review
	// 2026-12-11 blocker 2): the actor's monotonic Revision, its Epoch
	// (Options.ControlEpoch) and the DepartedJobID of the attempt that just
	// ended.
	StateSink func(wire.SlotState)
	// ControlEpoch is the execution process's identity (its incarnation), carried
	// on every slot.state report as the old-incarnation guard (review
	// 2026-12-11 blocker 2): a report whose epoch differs from the current peer's
	// names another process and never reconciles the live one. The plane wires
	// its own process identity; empty (the default) reports no epoch (the
	// control's epoch guard is inert — the legacy behavior).
	ControlEpoch string
	// LifecycleResult reports one lifecycle verb's (runtime.stop /
	// runtime.start) CORRELATED result (review 2026-12-11 blocker 1): the device drain proof on success or the
	// named refusal (switch_not_idle / transition_failed) on failure. The plane
	// wires it to its sender so the control side reads the transition's outcome
	// instead of only a submission receipt. Optional: nil reports nothing (the
	// result is the actor's own evidence); the actor never blocks on it.
	LifecycleResult func(wire.LifecycleResult)
}

// Actor is one serial slot actor (INV-execution-1): a card (or remote slot)
// that admits exactly one generation at a time. It owns the local lease
// lifecycle — acquire, heartbeats throughout inference, expiry checked only at
// the job boundary (INV-execution-2), peer-EOF cancellation of the exact job
// (INV-execution-3) — releases only after its quiescence proof (INV-
// execution-4), and builds the INV-execution-11 completion signal on that same
// proof. The actor never touches a card other than its own (INV-execution-7):
// it only offers, heartbeats and releases its own lease, and it refuses
// construction against a client that reports another card.
//
// Its state machine is a synchronous method (step) so it is testable without
// timing; Run() pumps the inbound channels into step. Between an offer and its
// completion the slot is RUNNING; heartbeats fire throughout that window. A
// peer-EOF cancel of the exact job is the cooperative abort (D1's INV-
// execution-2/3 amendment): it drops the in-flight generation REQUEST at the
// backend transport boundary and the typed cancelled outcome lands at the
// completion boundary — the model process is never signalled, killed or
// restarted, and the idle/warm grace anchors at the abort and is never reset
// after it.
type Actor struct {
	slotID string
	card   string
	entry  string
	client ExecutionClient
	lease  LeaseAPI // nil for a remote slot (no local GPU lease, INV-execution-9)

	quiescence func(jobID string) (QuiescenceProof, error)
	completing func(jobID string, signal CompletionSignal) error
	failing    func(jobID string, code, msg, incidentID string) error
	offerAck   func(wire.OfferAck)
	chunkFn    func(jobID, delta string)
	cancelAck  func(wire.CancelAck)
	stateOut   func(string)
	stateSink  func(wire.SlotState)
	activity   func(ActivityNotice)
	abortLog   func(AbortNotice)
	selector   Selector
	wakeAuth   string
	// recover is the optional relaunch seam (Options.Recover; nil = probe-only)
	// and recovering is its per-actor single-flight flag: set at spawn on the
	// actor goroutine (CAS), cleared when the attempt's goroutine ends. Wake
	// reads it to drop-and-count demand while an attempt is in flight.
	recover    func(context.Context) error
	recovering atomic.Bool
	// lifecycleBusy is the lifecycle verbs' single-flight flag: a second
	// stop/start during an in-flight transition is refused busy (never queued
	// behind it, never a second device call) — the same discipline as the wake
	// seam's recovering flag (review 2026-12-11 blocker 1). Set on the
	// actor goroutine at spawn, cleared when the bounded device verb lands.
	lifecycleBusy atomic.Bool
	// lifecycleResult reports one lifecycle verb's CORRELATED result (the
	// device drain proof or the named refusal) — the Options.LifecycleResult
	// seam. Optional: nil reports nothing (the result is the actor's own
	// evidence); the composition wires it to the sender so the control side
	// reads the transition's outcome.
	lifecycleResult func(wire.LifecycleResult)

	heartbeat time.Duration
	// wallClock is the job wall-clock bound (INV-execution-14); 0 disables.
	wallClock time.Duration
	// cancelAbortBudget is the cooperative-cancel confirmation budget (D2,
	// Options.CancelAbortBudget); 0 disables the abort acceptance.
	cancelAbortBudget time.Duration
	// idleHoldFor is the G3 warm-window park's per-persona idle hold (the
	// Options.IdleHoldFor seam).
	idleHoldFor func(string) time.Duration
	// idleGrace is the Options.IdleGrace seam (nil reads 0).
	idleGrace func() time.Duration
	// nowFn is the injected time source (banned idiom 7) and logFn the typed
	// deadline-notice sink; refusalLog is the optional classified-failure/
	// hold evidence sink (INV-execution-15/16).
	nowFn      func() time.Time
	logFn      func(DeadlineNotice)
	refusalLog func(RefusalNotice)
	// capacity resolves the job's runtime concurrent-generation capacity
	// (INV-execution-1 as amended, Options.Capacity). nil reads the serial
	// floor (capacity 1): the actor admits exactly one generation.
	capacity func(runtimeKey string) int

	// events carries every inbound transition to the single actor goroutine,
	// in send order: a driver's sends are processed exactly in the order it
	// made them. The buffer bounds the in-flight queue; a send blocks (and can
	// report ErrStopped) when it is full or the actor has stopped.
	events chan event
	quit   chan struct{}
	done   chan struct{}

	// ctx is the Run context: the lifetime bound for the runs this actor
	// spawns. Set once at Run start, before any run goroutine exists.
	ctx context.Context

	// wasCancelled records whether the running job was cancelled by peer-EOF
	// (INV-execution-3). Touched only on the actor goroutine.
	wasCancelled bool

	// epoch is the execution process's identity (Options.ControlEpoch), carried
	// on every slot.state report as the old-incarnation guard (review
	// 2026-12-11 blocker 2). Touched only on the actor goroutine (read at emit).
	epoch string
	// revision is the actor's monotonically ordered state revision, incremented
	// on every emit (the freshness guard the control's slot-idle sink reads: a
	// stale or duplicate report never re-reconciles — review 2026-12-11
	// blocker 2). Touched only on the actor goroutine.
	revision uint64
	// departed records the attempt that JUST ended (the job id the actor was
	// running at the last running->idle transition), carried on the NEXT idle
	// report's DepartedJobID (the departed-attempt identity the control's
	// attempt-scoped reconcile terminalizes — review 2026-12-11 blocker 2).
	// It is stamped at the departure and cleared once reported; a pure idle with
	// no departure reports none (the reconcile is then a no-op). Touched only on
	// the actor goroutine.
	departed string
}

// New builds a serial slot actor for one card (or remote slot). lease is nil
// for a remote slot (no local GPU lease — INV-execution-9). Every seam is
// required; a missing seam, a non-positive heartbeat, or a client that reports
// a different card is a construction error, never a silent default.
func New(slotID, card string, client ExecutionClient, opts Options) (*Actor, error) {
	if slotID == "" {
		return nil, errors.New("slot: slotID is required")
	}
	if client == nil {
		return nil, errors.New("slot: client is required")
	}
	if client.Card() != "" && client.Card() != card {
		return nil, fmt.Errorf("slot: client runs on card %q, not %q (INV-execution-7)", client.Card(), card)
	}
	if opts.Heartbeat <= 0 {
		return nil, fmt.Errorf("slot: heartbeat must be positive, got %s", opts.Heartbeat)
	}
	if opts.JobWallClock < 0 {
		return nil, fmt.Errorf("slot: JobWallClock must not be negative (zero disables), got %s", opts.JobWallClock)
	}
	if opts.CancelAbortBudget < 0 {
		return nil, fmt.Errorf("slot: CancelAbortBudget must not be negative (zero disables the abort acceptance), got %s", opts.CancelAbortBudget)
	}
	// The G3 warm-window park's per-persona idle hold is OPTIONAL (nil reads
	// 0 = no park, the render policy). The seam is normalized here so every
	// call site is total: 2026-10-30's live dispatch freeze — the job
	// boundary called the nil seam directly and panicked the actor on every
	// completion boundary (no terminal ever landed; the queue froze).
	idleGrace := opts.IdleGrace
	if idleGrace == nil {
		idleGrace = func() time.Duration { return 0 }
	}
	idleHoldFor := opts.IdleHoldFor
	if idleHoldFor == nil {
		idleHoldFor = func(string) time.Duration { return 0 }
	}
	for name, ok := range map[string]bool{
		"Quiescence": opts.Quiescence != nil,
		"Completing": opts.Completing != nil,
		"Failing":    opts.Failing != nil,
		"OfferAck":   opts.OfferAck != nil,
		"CancelAck":  opts.CancelAck != nil,
		"StateOut":   opts.StateOut != nil,
		"Select":     opts.Select != nil,
		"Now":        opts.Now != nil,
		"Log":        opts.Log != nil,
		"Activity":   opts.Activity != nil,
		"AbortLog":   opts.AbortLog != nil,
	} {
		if !ok {
			return nil, fmt.Errorf("slot: Options.%s seam is required", name)
		}
	}
	return &Actor{
		slotID:            slotID,
		card:              card,
		entry:             opts.Entry,
		client:            client,
		lease:             opts.Lease,
		heartbeat:         opts.Heartbeat,
		idleHoldFor:       idleHoldFor,
		idleGrace:         idleGrace,
		wallClock:         opts.JobWallClock,
		cancelAbortBudget: opts.CancelAbortBudget,
		nowFn:             opts.Now,
		logFn:             opts.Log,
		refusalLog:        opts.RefusalLog,
		activity:          opts.Activity,
		abortLog:          opts.AbortLog,
		quiescence:        opts.Quiescence,
		completing:        opts.Completing,
		failing:           opts.Failing,
		offerAck:          opts.OfferAck,
		chunkFn:           opts.Chunk,
		cancelAck:         opts.CancelAck,
		stateOut:          opts.StateOut,
		stateSink:         opts.StateSink,
		selector:          opts.Select,
		capacity:          opts.Capacity,
		wakeAuth:          opts.WakeAuth,
		recover:           opts.Recover,
		lifecycleResult:   opts.LifecycleResult,
		epoch:             opts.ControlEpoch,
		events:            make(chan event, 8),
		quit:              make(chan struct{}, 1),
		done:              make(chan struct{}),
	}, nil
}

// Offer delivers a dispatched job to the actor (INV-execution-1). The offer
// carries the job's persona binding and target entry (INV-execution-8 /
// INV-queue-15); the actor runs it on this entry or answers busy/refused.
func (a *Actor) Offer(d wire.Dispatched) error {
	return send(a, offerOf(d))
}

// Complete delivers a run result to the actor. The actor's own runner posts
// the results of the jobs it runs; adapters and tests may also report results
// through this helper.
func (a *Actor) Complete(jobID string, res ClientResult) error {
	return send(a, completeEvent{jobID: jobID, res: res})
}

// Cancel delivers a peer-EOF observation of the exact job (INV-execution-3).
func (a *Actor) Cancel(jobID string) error {
	return send(a, cancelEvent{jobID: jobID})
}

// Wake delivers an authenticated on-demand wake/recover to the actor's wait
// boundary (INV-execution-10). The token must match Options.WakeAuth; a wrong
// or missing token is refused with the typed ErrWakeUnauthorized and the wake
// is never published to the actor (an unauthenticated recovery request never
// reaches the backend). A wake never disturbs a running or quiescing slot.
//
// Delivery is NON-BLOCKING fire-and-forget demand: the device-a client polls the
// wake route every 2s, so a full events queue — or a relaunch attempt already
// in flight — drops the wake with the typed ErrWakeBusy (the router counts
// the drop like any undeliverable observation and the caller's next poll
// re-drives it). Offers keep the blocking send (send(), INV-execution-1: an
// offer is never silently dropped) — this path is wake-only.
func (a *Actor) Wake(auth string) error {
	if a.wakeAuth == "" ||
		subtle.ConstantTimeCompare([]byte(auth), []byte(a.wakeAuth)) != 1 {
		return ErrWakeUnauthorized
	}
	select {
	case <-a.done:
		return ErrStopped
	default:
	}
	if a.recovering.Load() {
		// Single flight (INV-execution-10): a second wake during an in-flight
		// recover is dropped and counted, never queued behind the attempt.
		return ErrWakeBusy
	}
	select {
	case a.events <- wakeEvent{}:
		return nil
	case <-a.done:
		return ErrStopped
	default:
		return ErrWakeBusy
	}
}

// Heartbeat drives one lease renewal / boundary retry (INV-execution-2/4).
// Run's ticker drives the same transition; this helper lets a driver step it
// deterministically.
func (a *Actor) Heartbeat() error {
	return send(a, heartbeatEvent{})
}

// Stop asks the Run loop to return. It never blocks and is safe to call more
// than once.
func (a *Actor) Stop() {
	select {
	case a.quit <- struct{}{}:
	default:
	}
}

// now reads the actor's injected time source (banned idiom 7: this package
// never calls time.Now — the clock is injected at construction).
func (a *Actor) now() time.Time { return a.nowFn() }

// send delivers one event to a running actor and reports whether it could be
// delivered. A stopped actor is checked first: a send must not silently land
// in a buffer nobody drains (INV-execution-1: an offer is never silently
// dropped). Delivery into the channel is not processing: the ack seams report
// what the actor actually processed (the queue re-offers an un-acked job,
// INV-queue-8).
func send(a *Actor, v event) error {
	select {
	case <-a.done:
		return ErrStopped
	default:
	}
	select {
	case a.events <- v:
		return nil
	case <-a.done:
		return ErrStopped
	}
}

// Run drives the actor's state machine until Stop or ctx is done. It returns
// promptly on either: cancellation never self-deadlocks the actor goroutine
// and never blocks on its own channels.
func (a *Actor) Run(ctx context.Context) {
	defer close(a.done)
	a.ctx = ctx

	st := &state{card: a.card, phase: PhaseIdle}
	a.emit(st)

	ticker := time.NewTicker(a.heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.quit:
			return
		case ev := <-a.events:
			a.step(st, ev)
		case <-ticker.C:
			a.step(st, heartbeatEvent{})
		}
	}
}

// step processes one event against the serial state (INV-execution-1). It is
// the pure state-machine transition: tests drive it directly.
func (a *Actor) step(st *state, e event) {
	switch ev := e.(type) {
	case offerEvent:
		a.stepOffer(st, ev)
	case completeEvent:
		a.stepComplete(st, ev)
	case cancelEvent:
		a.stepCancel(st, ev)
	case wakeEvent:
		a.stepWake(st)
	case recoverDoneEvent:
		a.stepRecoverDone(st)
	case lifecycleEvent:
		a.stepLifecycle(st, ev)
	case heartbeatEvent:
		a.stepHeartbeat(st)
	}
}
