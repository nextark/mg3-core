package queue

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// The queue: composition of the durable store, admission, ordering, hold gate,
// dispatch seam, and backoff. It owns no GPU and imports only the frozen deps
// plus config (identity + the band wait windows) and wire (the boundary
// vocabulary). It never imports the arbiter or execution package (D15).
//
// Lifecycle:
//
//	Admit -> (optional ReleasePrepared) -> selectNext + Offer -> running
//	running -> Complete | Fail | Cancel (terminal writes through the store)
//	reopen -> Recover (strict re-derivation)

// DefaultStorePath is the default durable store location.
const DefaultStorePath = "/var/lib/mg3/queue.sqlite3"

// Queue is the composed queue. Construct with New.
type Queue struct {
	claimMu sync.Mutex
	claims  map[string]bool
	offers  map[string]string
	store   *store
	reg     *config.Registry
	clock   Clock
	order   *priorityOrderer
	gate    *holdGate
	heap    *liveHeap
	bw      bandWaitSource
	backoff *BoundedBackoff

	personaOffers map[string]personaModel // guarded by claimMu
	// demand is the card's demand-ledger seam (INV-arbiter-12): the queue
	// publishes the host-RAM exclusion class's waiting demand through it as
	// typed rows. nil (the default) publishes nothing.
	demand DemandLedger
	// demandMu guards demandPublished and waitSig (the last published sets).
	demandMu        sync.Mutex
	demandPublished map[string]demandPublished
	// waitSig is the queue-owned waiting-claim signal tracker (the
	// signal_demand port: delta + refresh bookkeeping per (entry, job)).
	waitSig map[waitKey]waitSigState
	// profileDemand is the named-profile demand feed seam (INV-queue-17): the
	// queue publishes each entry's standing named-model hold demand and its
	// release through it as demand-only profile.demand rows. nil (the default)
	// publishes nothing â demand is data, never authority.
	profileDemand ProfileDemandFeed
	// profileDemandMu guards profileDemandPublished and
	// profileDemandOperators (the tracker lock; a seam implementation must not
	// call back into the Queue while it is held).
	profileDemandMu        sync.Mutex
	profileDemandPublished map[profileDemandKey]wire.ProfileDemand
	profileDemandOperators map[string]string
	// breaker is the doomed-source circuit breaker (INV-queue-18): its
	// in-memory streak/trip state and the source_budget_exhausted hold.
	breaker *sourceBreaker
	// launchRetryLimit is queue.launch_retry_limit:
	// the bounded per-job launch re-queue count (INV-queue-30). Read once at
	// construction through the registry's named reader (INV-config-6).
	launchRetryLimit int
	// onTerminal is the composition's job-terminal hook (Options.OnTerminal):
	// fired once per job after a successful terminal transition.
	onTerminal func(jobID string)
	// wakes is the dispatch pumps' event-driven wake fan-out (2026-10-30):
	// every registered pump is notified the moment new work becomes
	// dispatchable, so the pumps sleep on EVENTS instead of hammering the
	// store at a poll cadence (the mg3-control CPU/GC burn root). The pump's
	// bounded fallback poll covers state changes that carry no event.
	wakeMu sync.Mutex
	wakes  []chan struct{}
	// termMu is the DISPATCH CRITICAL SECTION (P0 rework mechanism 2): it
	// serializes TERMINAL ROW WRITES + their grace-anchor updates
	// (recordTurnEnd) and ACCEPT writes + theirs (markRunning's recordAccept)
	// against dispatch PICK OBSERVATIONS (selectNext's scan + compare). A pump
	// pick must never observe a terminal row
	// with its turn-end anchor missing â the 2026-11-01 measured race: the
	// done row (and its slow pruneTerminalRetention) landed before
	// recordTurnEnd, the pump woke on the entry-free signal and decided the
	// contested pick against an unanchored window. Lock order: termMu is
	// always OUTERMOST (rankMu/store/heap are taken inside; nothing takes
	// termMu while holding another lock), and the OnTerminal hook fires OUTSIDE
	// the section so it may dispatch without deadlocking.
	termMu   sync.Mutex
	deployMu sync.RWMutex // freezes new offers and external lease admission
	// idle is the idle-with-work tracker (idlework.go, INV-queue-27): one
	// spell per chain entry free while eligible work waits for it.
	idle *idleTracker
	// liveRate is the per-entry live aggregate decode tracker (liverate.go): the rows read's live_decode_tps source.
	// nil = no tracker wired: every rate reads 0 and the view omits the field.
	liveMu   sync.Mutex
	liveRate *LiveRate
	// metrics holds the metrics read's render seam and the daily line's day
	// (metrics.go).
	metrics metricsState
	// budgetWhy is the pass-local map of budget/concurrency refusals: the last
	// named reason each queued job was refused by the budget gate (queue.go
	// budgetRoom) and the capacity gate (entryHasRoom), with the facts the
	// refusing gate read at that second (entry, live load, ceiling, occupant
	// job ids — operator 2026-12-07: "if it is capacity held you can tell
	// exactly at that exact second in time what was in fact on all three
	// slots"). Cleared at the start of every dispatch pass. Surfaced in
	// dispatch_hold and WaitHolds() so the operator can see WHY a job is held
	// (operator 2026-12-06: the gate held jobs without logging why). Facts
	// ride the SAME first-wins decision as the reason (eligibility's kept
	// map): a reason and its facts always describe the same entry.
	budgetWhy   map[string]HoldReason
	budgetFacts map[string]string
	budgetWhyMu sync.Mutex
	// shadow is the measured-context shadow budget gate
	// (budget_shadow.go): it computes what the measured-context budget would
	// decide beside the live ceiling gate and RECORDS disagreements only —
	// it changes no admission decision. nil (the default) observes nothing.
	shadow *budgetShadow
	// budgetMeasured makes the measured-context budget charge the admission
	// authority (the elastic go-live, MG3_BUDGET_MEASURED=1): budgetRoom charges
	// each occupant its conversation's newest MEASURED prompt size and the
	// incoming job its admission-time estimate, falling back to the persona
	// ceiling when unmeasured. The growth guard is unchanged (the P1 reservation
	// and the fit gate keep charging ceilings). false (default) = budgetRoom
	// charges ceilings as before and the shadow observes.
	budgetMeasured bool
}

// RegisterWake returns one pump's wake channel (buffered, coalescing): it is
// signaled whenever a row becomes dispatchable. The channel is process-lifetime
// (one per listener pump); sends never block.
func (q *Queue) RegisterWake() <-chan struct{} {
	q.wakeMu.Lock()
	defer q.wakeMu.Unlock()
	ch := make(chan struct{}, 1)
	q.wakes = append(q.wakes, ch)
	return ch
}

// notifyWakes fans the wake out to every registered pump (non-blocking â a
// pending wake already coalesces).
// Wake signals every pump that a row may have become dispatchable for a
// reason the queue itself did not see: an entry freed on the stream (a
// completion, a failure, the peer's quiescent). The pump's poll is only the
// fallback for deadline-driven state (a refusal cooldown lapsing).
func (q *Queue) Wake() { q.notifyWakes() }

// AdoptLateAccept converges a job whose offer was ACCEPTED by the actor after
// the listener's bounded ack wait had already given up: the job is running
// there, so the row must say so — a row left queued is re-offered and the
// actor runs the same job a second time (live 2026-11-02: the coder's turn and
// three probes each ran twice while the queue called them busy). The CAS is
// the dispatch accept path's own; a row no longer queued is left alone. entry
// is the chain entry whose actor accepted ("" when the answer named none).
func (q *Queue) AdoptLateAccept(jobID, entry string) (bool, error) {
	changed, err := q.markRunning(jobID, entry)
	if err != nil || !changed {
		return false, err
	}
	q.backoff.reset()
	q.order.clearRefused(jobID)
	return true, nil
}

// markRunning is every accept path's running write (Dispatch, retryOffer,
// AdoptLateAccept): the queued->running CAS and the accepted session's
// canary activity (recordAccept) land in the dispatch critical section, the
// accept's half of mechanism 2. The canary is the session whose job an entry
// ACCEPTED, never one whose offer was only picked (lane-b F1, CO-7).
// entry is the chain entry that accepted (the offer named it): the row's
// executed_entry from the accept on, so a running row says where it runs
// whether or not it holds a lease (a remote slot holds none). The terminal's
// job.result confirms it; "" (a plain CardAdmit seam names no entry) records
// none.
//
// started_ts is the accept's own time, read here with sub-second precision.
// The restart rule compares it with the start of the execution process
// (gateway recovery.go startedBefore): a whole-second stamp taken before the
// offer was sent made a job the current process accepted read as its
// predecessor's — in the second the process started, and for any offer in
// flight across an execution restart — and the next stream handshake failed
// the running job worker_restarted (2026-12-01).
func (q *Queue) markRunning(jobID string, entry string) (bool, error) {
	q.termMu.Lock()
	defer q.termMu.Unlock()
	startedAt := float64(q.clock.Now().UnixNano()) / 1e9
	j, changed, err := q.store.cas(jobID,
		`UPDATE jobs SET status='running', started_ts=?, executed_entry=?, updated_at=? WHERE job_id=? AND status='queued'`,
		startedAt, nullStringArg(entry), startedAt, jobID)
	if err == nil && changed {
		now := float64(q.clock.Now().Unix())
		q.order.recordAccept(j, entry, now)
		if q.order.p1 != nil {
			runtime := ""
			if q.order.runtimeOn != nil {
				runtime = q.order.runtimeOn(j, entry)
			}
			// The owner's context charge reserved for its next generation while
			// the turn's grace is live (operator 2026-12-06: the 512K coder's
			// follow-up must keep KV room against a parallel join). personaContext
			// is the same figure the fit and budget gates charge.
			q.order.p1.accept(j, now, runtime, q.personaContext(j, entry))
		}
		// The switch log's accept (switchlog.go): the first job the entry
		// takes for a runtime times that runtime's switch.
		if q.order.switches != nil && q.order.runtimeOn != nil {
			q.order.switches.accept(entry, q.order.runtimeOn(j, entry), j.QueuedAt, now)
		}
	}
	return changed, err
}

func (q *Queue) notifyWakes() {
	q.wakeMu.Lock()
	defer q.wakeMu.Unlock()
	for _, ch := range q.wakes {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Options configures a Queue.
type Options struct {
	P1Turns         bool // enable bounded per-entry P1 conversations and runtime grouping
	P1TurnTelemetry bool // collect the same timing fields in the legacy baseline
	// P1Claims enables the per-conversation continuation claims (D47, the
	// 04:40 2026-12-13 incident): a protected P1 coder turn ending with a tool
	// follow-up reserves ONE generation slot for its continuation across the
	// existing grace, and the capacity decision (hasSlot) counts live claims
	// against the entry's registry cap. The zero value keeps the OLD behavior
	// (the claims map stays empty; hasSlot reduces to today's load < cap
	// arithmetic) — the production wiring sets it true under the same
	// MG3_P1_TURNS env gate as P1Turns; the new regression harness sets it
	// true, its mutation sub-test sets it false.
	P1Claims bool
	// Path is the store path (default DefaultStorePath).
	Path string
	// Clock is the injected clock (default: wall clock).
	Clock Clock
	// Backoff is the reservation backoff (default: a 0.25s->5s exponential).
	Backoff *BoundedBackoff
	// ChainFor resolves a job's persona card chain (INV-queue-15) â the
	// ordered eligible target ids (local cards and remote slots), preference
	// first. nil (the default) reads it from the registry through the config
	// seam (Persona.CardChain()). Tests inject deterministic chains.
	ChainFor func(Job) []string
	// Profiles injects the named-model/profile readiness the INV-queue-14 hold
	// reads (namedmodel.go): which registered profile is loaded on the slot a
	// job targets. nil (the default) fails CLOSED for named-model jobs â a job
	// that names a model holds (`named_model_not_loaded`) until a wired provider
	// positively reports exactly that profile, so it is never dispatched-then-
	// failed at preflight; a job without a named model is unaffected.
	Profiles ProfileReadiness
	// Demand injects the card's demand-ledger seam (INV-arbiter-12): the queue
	// publishes the host-RAM exclusion class's waiting demand through it as
	// typed rows (resident unit + job id + live owner proof) and withdraws a row
	// when its job stops waiting. nil (the default) publishes nothing â unknown
	// or unproven demand is never authority.
	Demand DemandLedger
	// ProfileDemand injects the named-profile demand feed seam (INV-queue-17):
	// the queue publishes each entry's standing named-model hold demand (and
	// its release) through it as demand-only profile.demand rows, in priority
	// order, and the operator's explicit selection rides the same feed
	// (SelectProfile). nil (the default) publishes nothing â demand is data,
	// never authority.
	ProfileDemand ProfileDemandFeed
	// SourceBreakerLog delivers the typed doomed-source trip evidence
	// (INV-queue-18, SourceBreakerNotice â exactly one line per trip). nil
	// (the default) falls back to the standard library logger: the evidence
	// line exists in every deployment.
	SourceBreakerLog func(SourceBreakerNotice)
	// OnTerminal, when set, fires once per job after its successful terminal
	// transition (done/cancelled/error). The composition feeds the arbiter's
	// ReleaseJob seam through it â the old arbiter's _clear_card_demand at
	// request end, ported as the queue's job-lifecycle hook. Lease-lifetime
	// ownership (docs/contracts/arbiter.md;): a
	// job-terminal event never releases a lease the actor still holds; the
	// ReleaseJob seam reaps provably-dead rows only.
	OnTerminal func(jobID string)
	// BudgetShadow enables the measured-context shadow budget gate
	// (budget_shadow.go): the queue computes the measured-context budget
	// verdict beside the live ceiling gate (budgetRoom) and emits one
	// `budget_shadow` evidence line per (job, disagreement) per 30s. It
	// changes NO admission decision — the live gate stays the authority.
	// false (the default) observes nothing; the composition reads it from
	// MG3_BUDGET_SHADOW=1.
	BudgetShadow bool
	// BudgetMeasured makes the measured-context budget charge the admission
	// authority in budgetRoom (the elastic go-live, D39): occupants charge
	// their conversation's newest measured prompt size (ceiling fallback when
	// unmeasured), the incoming job charges its admission-time estimate +
	// declared output (ceiling when unmeasured). The growth guard is
	// unchanged: the P1 reservation and the fit gate keep charging ceilings.
	// false (the default) keeps the ceiling charge; the composition reads it
	// from MG3_BUDGET_MEASURED=1.
	BudgetMeasured bool
}

// New opens (or connects to) the store and composes the queue. The registry is
// the single identity + band-window owner (INV-queue-6, INV-config-6).
func New(reg *config.Registry, opts Options) (*Queue, error) {
	path := opts.Path
	if path == "" {
		path = DefaultStorePath
	}
	st, err := Open(path)
	if err != nil {
		return nil, err
	}
	q := newFromStore(reg, st, opts)
	if err := q.loadDeployFreeze(); err != nil {
		_ = q.Close()
		return nil, err
	}
	return q, nil
}

// newFromStore composes a Queue around an already-open store (tests inject a
// temp-path store). It is not exported so the store is always migrated first.
func newFromStore(reg *config.Registry, st *store, opts Options) *Queue {
	clock := opts.Clock
	if clock == nil {
		clock = newClock()
	}
	backoff := opts.Backoff
	if backoff == nil {
		backoff = NewBoundedBackoff(0.25, 5.0)
	}
	bw := registryBandWait{reg: reg}
	// chainFor resolves the persona's declared card chain (INV-queue-15): the
	// ordered eligible target ids from config (local cards AND remote slots),
	// preference first. It drives chain-eligibility dispatch and, via the
	// orderer's slotFor, the demand ledger's chain entry (INV-arbiter-12).
	personaChainFor := opts.ChainFor
	if personaChainFor == nil {
		personaChainFor = func(j Job) []string { return personaChain(reg, j.Persona) }
	}
	// A render job's chain is the cards it declared, in its order:
	// it has no persona chain.
	chainFor := func(j Job) []string {
		if j.IsRender() {
			return j.Chain
		}
		return personaChainFor(j)
	}
	// cardServes is INV-queue-14's serve-set release seam: a chain entry that
	// is a registry card answers from its ServeSet (config truth shared with
	// the actor gate); a non-card entry (remote slot) is not this seam's.
	cardServes := func(entry, model string) bool {
		c, ok := reg.Card(entry)
		return ok && c.Serves(model)
	}
	// The doomed-source circuit breaker (INV-queue-18): config values from the
	// registry's named readers (INV-config-6), evidence at the injected sink.
	breaker := newSourceBreaker(reg, opts.SourceBreakerLog)
	// The runtime grouping's identity axis (INV-queue-23): the job's runtime
	// key on one chain entry is its explicit named demand, else what its
	// persona runs on that entry (the entry's `card@model` pin, else the
	// persona's binding, INV-config-10/12).
	runtimeOn := func(j Job, entry string) string {
		if j.IsRender() {
			// A render job's runtime is its model on every entry:
			// render batches group like LLM batches.
			return RenderRuntimePrefix + j.RenderModel
		}
		if j.NamedModel != "" {
			return j.NamedModel
		}
		if m, ok := reg.ModelForPersonaOn(j.Persona, entry); ok {
			return m.ID()
		}
		return ""
	}
	// G6's KV-class rank (the estimator's own inference â never a duplicated
	// policy): warm < parked < cold. The estimator binds the Queue, which
	// does not exist until below, so the seam resolves it lazily (it is
	// first called from a dispatch pass, long after construction).
	var qref *Queue
	// ONE estimator per ranking pass (2026-11-02): the inference reads the
	// card telemetry, and a fresh estimator per job re-read it per job.
	kvRanker := func() func(j Job, entry string) int {
		if qref == nil {
			return func(Job, string) int { return 1 }
		}
		est := NewEstimator(qref, nil, DefaultEstimatorParams())
		return func(j Job, entry string) int {
			if j.IsRender() {
				// A render job has no KV cache (kvRank
				// neutral): it reads the default class every uninferred job
				// reads, so the tier neither lifts nor sinks it against LLM
				// work and the runtime grouping below decides.
				return 2
			}
			class, _ := est.inferKV(j, entry)
			switch class {
			case wire.KVClassWarm:
				return 0
			case wire.KVClassParked:
				return 1
			default:
				return 2 // cold or unknown: the default (U1 — always inferred)
			}
		}
	}
	orderer := newOrderer(clock, bw, st, chainFor, cardServes, opts.Profiles, breaker, runtimeOn, kvRanker, func(entry string) ResidencyCost {
		// P1's measured-residency cost seam (plan §P1; estimator_stats.go's
		// measured feed — a FACT from the telemetry ledger, never a
		// prediction window): the entry's incumbent RESIDENCY and expected
		// re-prefill cost drive ordering.go's below-affinity residency tier
		// and the bounded residency_defer hold. OWNED-PATH DEVIATION
		// (approved 2026-11-01): queue.go wiring mirrors kvRankOf's.
		//
		// The fairness-driven batch release:
		// an entry whose last completed P1 job was a fairness-driven admit
		// reads NO residency evidence — the batch is done, nothing is
		// expected to return, so the residency defer does not stand on the
		// completed batch's tail for the next candidate (same OR different
		// runtime). A live generation still holds (the live-mark cross-hold
		// is untouched), and a natural turn end (no fairness pick) keeps its
		// defer exactly as before. The reader resolves lazily through qref
		// (the same pattern as kvRankOf: the orderer is built before the
		// queue's closures exist; the seam is first called in a dispatch
		// pass, long after construction): nil p1 = no release, exactly as
		// before.
		if qref != nil && qref.order.p1 != nil && qref.order.p1.batchCompletedFor(entry) {
			return ResidencyCost{} // no residency evidence: the defer fails open
		}
		return st.residencyForEntry(entry)
	})
	// The P1 context-ceiling ranker (operator 2026-12-06: "a 512k p1 is always
	// higher prio than 256k p1"): the rotation ranks a larger effective context
	// above a smaller one so a 512K coder's follow-up is never starved by 256K
	// work that queued in the same instant. personaContext is the queue's own
	// reader (the persona's max_context, else the route's default), so the rank
	// reads exactly the figures the fit and KV-budget gates charge.
	orderer.setContextOf(func(j Job, entry string) int { return qref.personaContext(j, entry) })
	// The accept-then-fail entry breaker (INV-queue-25): registry values
	// through their named readers; the walk and the terminal writes share it.
	orderer.entries = newEntryBreaker(reg)
	// INV-queue-15's fit clause (fit.go): the walk offers a job only to an
	// entry whose context holds its prompt estimate plus output reserve.
	orderer.fit = newFitGate(st, registryContexts(reg, runtimeOn))
	if opts.P1Turns || opts.P1TurnTelemetry {
		orderer.p1 = newP1TurnsSinceClaims(opts.P1Turns, float64(clock.Now().Unix()), opts.P1Claims)
		orderer.p1.local = func(entry string) bool { _, ok := reg.Card(entry); return ok }
		// D47: the entry's currently reported runtime for a claim created from
		// a row whose own runtime key is empty (a cancel terminal carries
		// none): the runtimeOn reader is the queue's own resolution (the same
		// one every gate reads) — the claim's stored runtime is the entry's
		// reported one, never empty (an empty stored runtime fail-closes
		// against ANY loaded runtime at the next read).
		orderer.p1.runtimeFor = func(entry string) string {
			return runtimeOn(Job{ExecutedEntry: entry}, entry)
		}
		// The cross-runtime reload-cost grace (operator 2026-12-09: chooseP1's
		// rotate path "needs to differentiate what is same model different slot
		// and what is different model/runtime"; the grace "needs to be long
		// enough to justify a full model reload"): a local card pays a full
		// model reload for a cross-runtime flip, so the P1 rotation holds a
		// different-runtime job over a recent incumbent for that cost. The cost
		// is the LARGER of the entry's MEASURED median switch time (the switch
		// log, R7 — the stop+load the flip actually pays) and the
		// p1CrossRuntimeReloadSecs absent-cost floor (a card with no measured
		// switch yet is not "cheap"). The card's flip cool-off is NO LONGER a
		// term (: the measured per-card median is the deciding term; the floor is the absent-cost case; the arbiter's own per-card 120 s flip cool-off still protects the actual flip in the absent case — that is the arbiter's knob, not this grace's). A
		// non-card entry (a remote slot, whose profiles switch per job) reads 0:
		// no grace. A hand-built orderer never wires this reader (nil = the
		// rotate path is exactly as before).
		orderer.p1.crossReady = func(entry string) float64 {
			if _, isCard := reg.Card(entry); !isCard {
				return 0
			}
			median := 0.0
			if s, _ := orderer.switches.stats(float64(clock.Now().Unix())); s != nil {
				median = s[entry].switchSecsMedian24h
			}
			return reloadCostGrace(median)
		}
		// The mid-sequence liveness bound (D41, operator 2026-12-10: "a
		// conversation is live while its turns/tool-rounds keep arriving
		// within a bounded window; other same-runtime conversations can't take
		// the card mid-sequence"): a card reads its abandoned_idle_secs (the
		// arbiter's G2 fence, 420 on both live cards) or the
		// p1SeqLiveFallbackSecs fallback; a non-card entry (a remote slot,
		// whose profiles switch per job) reads 0 — the guard is off there. A
		// hand-built orderer never wires this reader (nil = the guard is off).
		orderer.p1.liveBound = func(entry string) float64 {
			c, isCard := reg.Card(entry)
			if !isCard {
				return 0 // a remote slot: profiles switch per job, no mid-sequence cost
			}
			if secs, ok := c.AbandonedIdleSecs(); ok && secs > 0 {
				return float64(secs)
			}
			return p1SeqLiveFallbackSecs
		}
	}
	// The switch log (switchlog.go): the metrics' record of every loaded-
	// runtime change since this start, over every entry the registry
	// declares.
	orderer.switches = newSwitchLog(float64(clock.Now().Unix()))
	orderer.registryEntries = registryEntries(reg)
	q := &Queue{
		store:           st,
		reg:             reg,
		clock:           clock,
		order:           orderer,
		gate:            newHoldGate(bw),
		heap:            newLiveHeap(),
		bw:              bw,
		backoff:         backoff,
		demand:          opts.Demand,
		demandPublished: map[string]demandPublished{},

		profileDemand:          opts.ProfileDemand,
		profileDemandPublished: map[profileDemandKey]wire.ProfileDemand{},
		profileDemandOperators: map[string]string{},

		breaker:          breaker,
		launchRetryLimit: reg.LaunchRetryLimit(),
		onTerminal:       opts.OnTerminal,
		idle:             newIdleTracker(),
		liveRate:         NewLiveRate(),
		budgetWhy:        map[string]HoldReason{},
		budgetFacts:      map[string]string{},
		shadow:           newBudgetShadow(opts.BudgetShadow, nil),

		budgetMeasured: opts.BudgetMeasured,
	}
	qref = q // the G6 KV seam resolves the queue lazily (first use is a dispatch pass)
	return q
}

// Close closes the durable store.
func (q *Queue) Close() error { return q.store.Close() }

// Admit admits work and returns a receipt (INV-queue-1, INV-queue-3). It
// rules the priority from the declaration and the persona default alone (the
// amended ladder: declared 1-5 honored exactly, absent -> the persona's
// `priority.default`), derives the deterministic job-id from the uid alone,
// and inserts (or adopts, on retry) the durable row. A request with a uid
// starts prepared and must be ReleasePrepared before it is runnable
// (INV-queue-2); a request without a uid starts queued.
func (q *Queue) Admit(in AdmitInput) AdmitResult {
	defer q.syncDemand()
	if _, ok := q.reg.Persona(in.Persona); !ok {
		return AdmitResult{Error: newAdmissionError("persona", "unknown persona "+in.Persona)}
	}
	if in.Priority != nil && (*in.Priority < 0 || *in.Priority > 5) {
		return AdmitResult{Error: newAdmissionError("priority", "declared priority must be 0-5")}
	}
	// THE P0 ROOT LANE (operator 2026-12-14; INV-queue-3 as amended): declared
	// priority 0 is the operator's root lane — admitted ONLY from a root-lane
	// persona (queue.root_lane_personas). The refusal is named and terminal: an
	// unlisted persona's declared 0 is NEVER silently downgraded to 1 and NEVER
	// a persona default. The queue is the single gate owner (gateway passes the
	// declaration through as-is; the registry is the queue's own allowlist).
	if in.Priority != nil && *in.Priority == 0 && !q.reg.IsRootLanePersona(in.Persona) {
		return AdmitResult{Error: newAdmissionError("priority",
			"declared priority 0 is the operator's root lane and is admitted only from a root-lane persona (queue.root_lane_personas); never a persona default")}
	}
	// INV-queue-28 (the sessionless-coding gate, operator 2026-12-07): a
	// persona that declares llm.coding serves OpenCode coder sessions, and its
	// context budget is the coders' (the 512K route's kv_budget is sized for
	// three coders). A job that names such a persona but carries NO session
	// identity (no SessionID and no NativeSession) is not a coder job: it is a
	// script or a subagent riding the coder persona, and admitting it charges
	// the coder budget for non-coder work (the 2026-12-07 persona_a incident:
	// sessionless P5 kube-research jobs under the 512K coder persona pushed
	// committed context past the budget and refused the operator's coders).
	// The refusal is terminal and named: scripts must name the `general`
	// persona (registered on the same route without llm.coding). A uid'd
	// admit of a coding persona without a session is the same job — the
	// idempotent identity never changes — so the gate rules BEFORE the adopt
	// path. Prepared rows are a separate path (Prepare/PreparedFacts) and are
	// not gated here: their session fact is payload-derived and mutable.
	if in.SessionID == "" && in.NativeSession == "" && q.isCodingPersona(in.Persona) {
		return AdmitResult{Error: newAdmissionError("session",
			"persona "+in.Persona+" serves llm.coding coder sessions and requires a session identity (SessionID or NativeSession); "+
				"sessionless jobs must name the `general` persona")}
	}
	jobID, err := deriveJobID(in.UID, in.Persona)
	if err != nil {
		return AdmitResult{Error: &AdmissionError{Field: "job_id", Message: err.Error()}}
	}

	// Idempotent identity: an existing row is adopted, never re-minted (INV-queue-1).
	// An adopt is never capacity-refused, even when the queue is full.
	if in.UID != "" {
		if j, ok, gerr := q.store.findByID(jobID); gerr == nil && ok {
			return AdmitResult{Job: &j, Prepared: j.Status == StatusPrepared, Adopted: true}
		} else if gerr != nil {
			// A busy store is the canonical RETRYABLE condition (2026-10-29
			// wiring-audit decision): contention is transient and every
			// correct client must retry it.
			return AdmitResult{Error: &AdmissionError{Field: "get", Message: gerr.Error()}, Retryable: isBusyErr(gerr)}
		}
	}

	prio := rulePriority(in.Priority, q.personaDefault(in.Persona))
	// Capacity (queue Capacity bullet): a full queue refuses a NEW admit with a
	// retryable refusal, never blocks the caller, never drops a durable row.
	// Running/in-flight rows reserve headroom and are not counted. Only work at
	// this job's priority or stronger counts against it: weaker work never
	// keeps a stronger job out (2026-11-25 23:30, the operator's P1 coder turns
	// were refused while P4/P5 background rows held all 100 places).
	if held, cerr := q.store.countHoldableAtOrAbove(prio); cerr != nil {
		return AdmitResult{Error: &AdmissionError{Field: "capacity", Message: cerr.Error()}, Retryable: isBusyErr(cerr)}
	} else if held >= Capacity {
		return AdmitResult{Error: newCapacityError(), Retryable: true}
	}

	now := float64(q.clock.Now().Unix())
	j := Job{
		JobID:         jobID,
		Subject:       in.Subject,
		Persona:       in.Persona,
		Capability:    q.capabilityFor(in.Persona),
		Priority:      prio,
		Status:        StatusQueued,
		QueuedAt:      now,
		SessionID:     in.SessionID,
		JobClass:      in.Purpose,
		NativeSession: in.NativeSession,
		Repository:    in.Repository,
		NamedModel:    in.NamedModel,
		// The R1 classification: the gateway
		// computes it at admission; the queue only carries it onto the durable
		// row so recovery and the arbiter's holder view read the same fact.
		Interactive: in.Interactive,
		Payload:     in.Payload,
		UpdatedAt:   now,
		// INV-queue-15's fit facts, measured once at admission (fit.go): the
		// core's one prompt estimator and the request's declared budget.
		PromptEstimate:  wire.EstimatePromptTokens(in.Payload),
		MaxOutputTokens: wire.DeclaredOutputTokens(in.Payload),
	}
	if in.UID != "" {
		j.Status = StatusPrepared
	}
	if err := q.store.insert(j, now); err != nil {
		// A busy store is the canonical RETRYABLE condition (2026-10-29
		// wiring-audit decision): the envelope's `retryable` must read true so
		// every correct client retries the admission instead of dropping it.
		return AdmitResult{Error: &AdmissionError{Field: "persist", Message: err.Error()}, Retryable: isBusyErr(err)}
	}
	q.notifyWakes() // new work: the dispatch pumps wake instead of polling
	// D47: the admit funnel's BIND step — a timely eligible waiter for a live
	// continuation claim is bound ONCE here (the one site where queued_ts is
	// minted and the queue is in scope). The claim's boundTo is set at this
	// point; the release transitions (cancelled/rerouted/declined) act only on
	// boundTo. No-op with the knob off or no matching claim.
	if q.order.p1 != nil {
		q.order.p1.bind(j, q.order.chainsFor(j), now)
	}
	j.UpdatedAt = now
	return AdmitResult{Job: &j, Prepared: j.Status == StatusPrepared}
}

// ReleasePrepared / AbandonPrepared / ReplacePrepared / Prepare live in
// prepared.go: the prepared-reply state machine (INV-queue-2) whose verbs
// answer typed decisions (the release publishes exactly once, the abandon
// marks `prepared_abandoned:<reason>` and never deletes).

// Complete writes a terminal done row with the retained result envelope. The
// result is strict-JSON-encoded BEFORE the row changes (INV-queue-2): a
// completion without a retained, encodable result is rejected.
func (q *Queue) Complete(jobID string, result any) (*Job, error) {
	defer q.syncDemand()
	return q.CompleteWith(jobID, result, false, "")
}

// CompleteWith is the completion path that records the completion signal:
// toolFollowup (an accepted, error-free, quiescent tool_calls completion) and
// executedRuntime (the model_key of the backend that served the job). The
// columns are an AUDIT record on the durable row (the continuation state
// machine that once read them was deleted by the 2026-10-28 operator ruling;
// the signal columns survive as row data and nothing keys on them).
func (q *Queue) CompleteWith(jobID string, result any, toolFollowup bool, executedRuntime string) (*Job, error) {
	return q.completeWith(jobID, result, toolFollowup, executedRuntime, "")
}

// completeWith is CompleteWith plus the device that ran the job
// (executedEntry, the D15 job.result's executed_entry): the job.result handler
// (CompleteResult) records it beside the runtime key (SE-9).
func (q *Queue) completeWith(jobID string, result any, toolFollowup bool, executedRuntime, executedEntry string) (*Job, error) {
	defer q.syncDemand()
	enc, err := strictResult(result)
	if err != nil {
		return nil, err
	}
	now := float64(q.clock.Now().Unix())
	// P0 rework mechanism 2: the terminal row write and its turn-end anchor
	// land in ONE dispatch critical section (termMu), BEFORE the entry-free
	// wake (notifyTerminal) and before the retention prune returns to any
	// observer. The pump's deciding pass used to run in the gap between the
	// done row (and its slow pruneTerminalRetention) and recordTurnEnd and
	// pick the older foreign job against a window that was not yet anchored
	// (the measured 2026-11-01 lost-follow-up race). The anchor is recorded
	// atomically WITH the terminal write (+ its prune) so no pump pick can
	// observe the window missing.
	q.termMu.Lock()
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='done', result=?, tool_followup=?, executed_runtime=?, executed_entry=COALESCE(?, executed_entry), payload=NULL, finished_ts=?, updated_at=?
		 WHERE job_id=? AND status IN `+readyStates,
		string(enc), boolZero(toolFollowup), nullStringArg(executedRuntime), nullStringArg(executedEntry), now, now, jobID)
	if err == nil && ok {
		// The terminal write's durable receipt carries the result the
		// transition JUST wrote (resultView / the completed-turn read it
		// back from the row): mirror the value in memory — the rowcount
		// proved the write, a second read of the blob is not needed.
		j.Result = enc
		// A finished turn keeps its grace (operator 2026-10-30): the turn-end
		// anchor gives the session's follow-up the warm-model window. Every
		// done terminal anchors, whatever its tool_followup flag (lane-b F3,
		// CO-7): the flag is lossy (a live follow-up row carried 0) and stays
		// an audit column; the done result is itself the proof the job ran
		// (it reaches the queue only as the actor's job.result, a late-accepted
		// row included). A session-less row anchors nothing (recordTurnEnd).
		q.order.recordTurnEnd(j, now)
	}
	q.termMu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		current, _, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return nil, cerr
		}
		return &current, ErrStateMismatch
	}
	q.heap.remove(jobID)
	q.notifyTerminal(jobID)
	// D47: the terminal's release transition — a job that WAS a continuation
	// candidate (bound to a claim) leaves no claim behind (the reason names it
	// for the trace line). A job that is not any claim's boundTo is a no-op.
	q.ReleaseContinuation(jobID, "done")
	// INV-queue-18: a done completion is a non-hard run outcome â it breaks
	// the source's consecutive hard-refusal streak.
	q.breaker.recordBenign(j)
	// INV-queue-25: the entry that ran it served.
	q.noteEntryOutcome(j, "", "")
	return &j, nil
}

// Fail writes a terminal error row carrying the error string. INV-queue-18:
// the run outcome feeds the doomed-source circuit breaker â a terminal error
// whose code is exactly the typed hard-refusal code (wire.CodeContextLength)
// extends the source's consecutive streak; any other code breaks it. The
// breaker observes only SUCCESSFUL terminal writes (a write that loses the
// terminal race is not a new run outcome).
//
// The variadic incidentID is the terminal's interruption identity (CORE_
// REQUESTS 2026-12-11 L337): the execution owner's stop-grant ID carried on
// the job.error (wire.Err.IncidentID), fed to the entry breaker so one common
// identified incident counts ONCE independent of timestamps. Omitted (the
// overwhelming majority of terminals) reads the unknown-cause shape:
// per-attempt counting, unchanged.
func (q *Queue) Fail(jobID, code, message string, incidentID ...string) (*Job, error) {
	defer q.syncDemand()
	now := float64(q.clock.Now().Unix())
	reason := code
	if message != "" {
		reason = code + ":" + message
	}
	// P0 rework mechanism 2 (see CompleteWith): the terminal write and the
	// turn-end anchor land in one dispatch critical section. EVERY terminal
	// ends the run's turn and clears the entry's P1 live mark — an error
	// terminal that left the mark (the 2026-12-10 17:15 incident: a P1 run's
	// empty-body result_invalid through Fail) held the entry's cross-runtime
	// P1 hold on a job that had already terminalized, for the full 1 h prune.
	q.termMu.Lock()
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='error', error=?, payload=NULL, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		reason, now, now, jobID)
	if err == nil && ok {
		// the error receipt carries the reason the transition just wrote
		// (the breaker and the error surface read it): mirror it into the
		// light receipt — the rowcount proved the write, no second read.
		j.Error = reason
		// The run ended: its turn-end anchor clears the entry's P1 live mark
		// and stamps the conversation's turn end exactly like every other
		// terminal (markCancel/cancelWithResult). recordTurnEnd no-ops for a
		// job that never ran (no executed entry / no session).
		q.order.recordTurnEnd(j, now)
	}
	q.termMu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		current, _, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return nil, cerr
		}
		return &current, ErrStateMismatch
	}
	q.heap.remove(jobID)
	q.notifyTerminal(jobID)
	// D47: the terminal's release transition (Fail's error terminal — the
	// bound continuation is gone; its claim is released).
	q.ReleaseContinuation(jobID, "failed")
	if code == wire.CodeContextLength {
		// INV-queue-18: one hard measured-capacity refusal for this source.
		if notice, tripped := q.breaker.recordHard(j, q.clock.Now()); tripped {
			q.breaker.log(notice) // exactly one evidence line per trip
		}
	} else {
		q.breaker.recordBenign(j) // any other run outcome breaks the streak
	}
	// INV-queue-25: an accept-then-fail run counts on the entry that took it.
	q.noteEntryOutcome(j, code, firstIncident(incidentID))
	return &j, nil
}

// firstIncident reads the variadic incident identity: "" when the terminal
// carries none (the unknown-cause shape — per-attempt counting, unchanged).
func firstIncident(incidentID []string) string {
	if len(incidentID) > 0 {
		return incidentID[0]
	}
	return ""
}

// FailRunning writes the named terminal error ONLY for a row that is STILL
// RUNNING on exactly `entry` (the attempt-scoped terminalize — review 2026-12-11 blocker 2). The slot-idle reconcile
// must terminalize the ONE attempt that departed, never the entry's whole current
// set: Fail's CAS accepts queued/running/prepared (`readyStates`), so a report
// with no departed-attempt identity could terminalize a job a later accept had
// just started. FailRunning's CAS is scoped `status='running' AND
// executed_entry=?`, so a row that is queued, prepared, terminal, or running on
// ANOTHER entry is left untouched and reported as ErrStateMismatch (the caller
// keeps its mark for a retryable reconcile — never a silent loss).
//
// The terminal bookkeeping mirrors Fail exactly (the turn-end anchor, the
// breaker, the entry-outcome count): this is a terminal error like any other,
// scoped to the one still-running row of the one entry.
func (q *Queue) FailRunning(jobID, entry, code, message string, incidentID ...string) (*Job, error) {
	defer q.syncDemand()
	now := float64(q.clock.Now().Unix())
	reason := code
	if message != "" {
		reason = code + ":" + message
	}
	// The scoped CAS: ONLY a still-running row on exactly this entry terminalizes.
	// The turn-end anchor lands in the same dispatch critical section (mechanism 2,
	// see Fail): a terminal error clears the entry's P1 live mark.
	q.termMu.Lock()
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='error', error=?, payload=NULL, finished_ts=?, updated_at=? WHERE job_id=? AND status='running' AND executed_entry=?`,
		reason, now, now, jobID, entry)
	if err == nil && ok {
		j.Error = reason
		q.order.recordTurnEnd(j, now)
	}
	q.termMu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		// Not a still-running row on this entry: queued, prepared, terminal, or
		// running elsewhere. Reported as ErrStateMismatch — the caller keeps its
		// mark (a retryable reconcile, never a silent loss).
		current, _, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return nil, cerr
		}
		return &current, ErrStateMismatch
	}
	q.heap.remove(jobID)
	q.notifyTerminal(jobID)
	// D47: the terminal's release transition (the attempt-scoped terminal —
	// the bound continuation is gone; its claim is released).
	q.ReleaseContinuation(jobID, "failed")
	if code == wire.CodeContextLength {
		if notice, tripped := q.breaker.recordHard(j, q.clock.Now()); tripped {
			q.breaker.log(notice)
		}
	} else {
		q.breaker.recordBenign(j)
	}
	q.noteEntryOutcome(j, code, firstIncident(incidentID))
	return &j, nil
}

// LaunchRetryLimit is the bounded per-job launch re-queue count
// (queue.launch_retry_limit, INV-queue-30): the
// number of CONSECUTIVE launch budget expiries a job is re-queued for before
// its bounded retry expires and the job terminalizes. One reader of the
// registry's named reader (INV-config-6).
func (q *Queue) LaunchRetryLimit() int { return q.launchRetryLimit }

// RequeueLaunch is the launch-phase re-queue: an
// admitted job whose backend was LAUNCHED by its own grant and is not ready
// by the readiness ceiling (the typed launch_budget_exceeded) is RE-QUEUED —
// it stays a queue row, keeps its place, and is re-offered — instead of
// terminalizing on the first expiry. The CAS is scoped to a row that is
// STILL RUNNING on exactly `entry` (the attempt that just expired, like
// FailRunning's running-only CAS): a queued/prepared/terminal/other-entry
// row is left untouched and reported ErrStateMismatch (the caller terminalizes
// or retries, never a silent loss).
//
// The row's place is its queued_ts (INV-queue-5's age source) — re-queue
// preserves it exactly, so the job does not lose its queue position. started_ts
// and executed_entry clear (the run is over; the next accept re-stamps them
// via markRunning). The turn-end anchor is cleared the way every terminal
// does (recordTurnEnd — the P1 live mark and the canary), because the run
// genuinely ended — but the row is NOT a terminal: it is re-offered, so the
// P1 accept bookkeeping is re-established at the next accept (markRunning's
// recordAccept/p1.accept), not here. The job's entry is freed by the caller
// (the gateway's freeEntryJob) BEFORE this runs.
//
// The bounded retry's expiry (attempts+1 > q.launchRetryLimit) is the ONE
// terminal: the caller terminalizes with wire.CodeLaunchBudgetExceeded
// (FailRunning). Every launch expiry — requeued or terminal — counts on the
// entry breaker (noteEntryOutcome below, INV-queue-25): a genuinely broken
// entry is still demoted. A mid-run death (wire.CodeRunFailed) is NOT
// re-queued — it terminalizes run_failed (the contrast).
func (q *Queue) RequeueLaunch(jobID, entry string) (*Job, error) {
	defer q.syncDemand()
	now := float64(q.clock.Now().Unix())
	q.termMu.Lock()
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='queued', started_ts=NULL, executed_entry=NULL, updated_at=? WHERE job_id=? AND status='running' AND executed_entry=?`,
		now, jobID, entry)
	if err == nil && ok {
		// The run ended (the launch expired): clear its P1 live mark + canary
		// exactly as a terminal does — keyed on the ATTEMPT'S ORIGINAL entry,
		// because the CAS above just cleared the row's executed_entry (the
		// re-read row reads empty: recordTurnEnd would early-return p1.end and
		// never retire the attempt's live mark, and its session half would fall
		// back to slotFor — the wrong entry; INV-queue-30, release blocker B3).
		// The row is re-offered, not terminal — the next accept re-establishes
		// the P1 bookkeeping.
		q.order.recordTurnEndOn(j, entry, now)
	}
	q.termMu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		current, _, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return nil, cerr
		}
		return &current, ErrStateMismatch
	}
	q.heap.remove(jobID) // it is no longer live; the store row is queued again
	// INV-queue-25: this launch expiry counts on the entry that launched it.
	// The row's executed_entry was just cleared by the re-queue CAS, so the
	// count keys on the `entry` the attempt ran on (the caller's executing
	// entry), not the (now-empty) row field — a re-queued row must still count
	// on the entry whose launch expired.
	q.noteEntryOutcomeOn(j, entry, wire.CodeLaunchBudgetExceeded, "")
	// D47: the reroute's release transition — a re-queued attempt is no longer
	// an occupying continuation candidate on the entry it launched on (the
	// claim was bound to THIS job: on the next accept on any entry the
	// enqueue-time test decides the consume; the release here is the
	// definitive reroute's — a job that moved entries cannot hold a claim's
	// slot on the OLD one). A job that is not any claim's boundTo is a no-op.
	q.ReleaseContinuation(jobID, "rerouted")
	q.notifyWakes() // a row is dispatchable again: the pumps re-offer it
	return &j, nil
}

// noteEntryOutcomeOn counts one launch expiry on the GIVEN entry (the re-queue path's executed_entry is already cleared, so it cannot read the row's field —, INV-queue-25). It mirrors noteEntryOutcome's
// breaker feed for the launch_budget_exceeded code only.
func (q *Queue) noteEntryOutcomeOn(j Job, entry, code, incidentID string) {
	if entry == "" {
		return
	}
	k := q.order.entryKeyOf(j, entry)
	if notice, demoted := q.order.entries.recordRunFailed(k, q.clock.Now(), incidentID); demoted {
		log.Print(notice.Line())
	}
}

// Cancel writes a terminal cancelled row. INV-queue-18: a cancellation is a
// non-hard run outcome â it breaks the source's hard-refusal streak.
func (q *Queue) Cancel(jobID string) (*Job, error) {
	return q.markCancel(jobID)
}

func (q *Queue) markCancel(jobID string) (*Job, error) {
	defer q.syncDemand()
	now := float64(q.clock.Now().Unix())
	// P0 rework mechanism 2 (see CompleteWith): the terminal write and the
	// turn-end anchor land in one dispatch critical section.
	q.termMu.Lock()
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='cancelled', payload=NULL, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, jobID)
	if err == nil && ok {
		// An ESC lands here (stream_client_disconnected): the turn ended at the
		// user's interrupt and keeps its grace exactly like a finished tool call
		// (operator 2026-10-30) â the session's next message ranks ahead and the
		// loaded model holds through the follow-up window.
		q.order.recordTurnEnd(j, now)
	}
	q.termMu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		current, _, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return nil, cerr
		}
		return &current, ErrStateMismatch
	}
	q.heap.remove(jobID)
	q.breaker.recordBenign(j)
	// D47: the cancel's release transition — a cancelled continuation (an ESC
	// mid-run) is no longer a candidate: its claim is released.
	q.ReleaseContinuation(jobID, "cancelled")
	return &j, nil
}

// cancelWithResult writes the cancelled terminal for a job.result carrying the
// typed cancelled status (INV-queue-20): the terminal lands as `cancelled` â
// never `done` â exactly once (the readyStates CAS; a re-delivery or any late
// terminal write answers the adopt signal ErrStateMismatch and never rewrites
// the row). The cancelled-payload rule (D1's INV-execution-2/3 amendment) is
// honored: a cancelled result MAY carry no retained payload (row result NULL)
// and one that carries one retains it strict-JSON-encoded, like a done result.
// A cancellation is a non-hard run outcome for the INV-queue-18 breaker.
func (q *Queue) cancelWithResult(jobID string, payload json.RawMessage, toolFollowup bool, executedRuntime, executedEntry string) (*Job, error) {
	defer q.syncDemand()
	now := float64(q.clock.Now().Unix())
	var resultArg any
	var enc json.RawMessage
	if len(payload) > 0 && string(payload) != "null" {
		var serr error
		enc, serr = strictResult(payload)
		if serr != nil {
			return nil, serr
		}
		resultArg = string(enc)
	}
	// Mechanism 2, as in completeWith and markCancel: the terminal write and
	// its turn-end anchor land in one dispatch critical section. A typed
	// cancelled result is the actor's own report of a run it stopped (an ESC
	// mid-run), so its session keeps the follow-up grace like any turn end.
	q.termMu.Lock()
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='cancelled', result=?, tool_followup=?, executed_runtime=?, executed_entry=COALESCE(?, executed_entry), payload=NULL, finished_ts=?, updated_at=?
		 WHERE job_id=? AND status IN `+readyStates,
		resultArg, boolZero(toolFollowup), nullStringArg(executedRuntime), nullStringArg(executedEntry), now, now, jobID)
	if err == nil && ok {
		// the cancelled receipt carries the retained payload the transition
		// just wrote (the contract's cancelled-payload rule): mirror it into
		// the light receipt — the rowcount proved the write, no second read.
		j.Result = enc
		q.order.recordTurnEnd(j, now)
	}
	q.termMu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		current, _, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return nil, cerr
		}
		return &current, ErrStateMismatch
	}
	q.heap.remove(jobID)
	q.notifyTerminal(jobID)
	q.breaker.recordBenign(j)
	// D47: the cancel's release transition (the typed cancelled result — the
	// bound continuation is gone; its claim is released).
	q.ReleaseContinuation(jobID, "cancelled")
	return &j, nil
}

// notifyTerminal fires the composition's job-terminal hook (nil-safe) after a
// job's successful terminal transition — the arbiter's ReleaseJob reaper
// seam lands there (O21: a terminal event never releases a lease the actor
// still holds).
func (q *Queue) notifyTerminal(jobID string) {
	if q.onTerminal != nil {
		q.onTerminal(jobID)
	}
}

// ReleaseSource is the doomed-source hold's explicit release path
// (INV-queue-18's named unblock condition): it clears one source's trip and
// streak and reports whether a hold was cleared. The other unblock condition
// is the safety-net cooldown (queue.source_breaker_hold_seconds; <= 0 =
// explicit-release-only).
func (q *Queue) ReleaseSource(id SourceIdentity) bool { return q.breaker.release(id) }

// ReleaseAllSources is the explicit release-all path (the ops escape); it
// returns the number of holds cleared.
func (q *Queue) ReleaseAllSources() int { return q.breaker.releaseAll() }

// LiveClaims is the entry's live continuation-claim read for the listener's
// generation stamp (Packet 2, D47): the count of the entry's live claims at
// now and the EARLIEST claim's absolute expiry (-1 when no claim stands).
// The read sweeps the expired and runtime-flipped rows (the claim machine's
// lazy sweep — the same reader the capacity decision uses) against the
// entry's currently reported runtime. Nil p1 / the knob off: (0, -1).
func (q *Queue) LiveClaims(entry string) (int, float64) {
	if q.order == nil || q.order.p1 == nil || !q.order.p1.claimsOn {
		return 0, -1
	}
	now := float64(q.clock.Now().Unix())
	loaded := q.entryRuntimeFor(entry)
	n, earliest := q.order.p1.claimCount(entry, now, loaded)
	return n, earliest
}

// entryRuntimeFor is the entry's CURRENTLY REPORTED runtime — the ONE reader
// every claim transition and reader shares (the P1 rotation's cross-runtime
// hold reads the same seam: profiles.EntryProfile). The claim's stored runtime
// is this figure at its terminal; a flip of it releases the claim (the lazy
// sweep). A nil profiles seam (hand-built orderers) reports "": every claim
// with a non-empty stored runtime stands and an empty one fail-closes (the
// machine's own rule).
func (q *Queue) entryRuntimeFor(entry string) string {
	if q.order == nil || q.order.profiles == nil {
		return ""
	}
	return q.order.profiles.EntryProfile(entry)
}

// claimsLive reports whether the entry carries any live continuation claim at
// now (the free-branch pre-check: a free entry with a claim must run the full
// decision). The runtime read mirrors hasSlot's (the entry's currently
// reported runtime — the compatibility fact).
func (q *Queue) claimsLive(entry string, now float64) bool {
	if q.order == nil || q.order.p1 == nil || !q.order.p1.claimsOn {
		return false
	}
	return len(q.order.p1.claimsFor(entry, now, q.entryRuntimeFor(entry))) > 0
}

// ReleaseContinuation releases the continuation claim of a job that is no
// longer a continuation candidate (the definitive-decline / cancel / reroute
// paths — Packet 2's listener-side seam; the queue's own terminal writers
// call it too). The reason names the release for the trace line: cancelled,
// rerouted, declined, expired. A release of a job that is not any claim's
// boundTo is a no-op.
func (q *Queue) ReleaseContinuation(jobID, reason string) {
	if q.order == nil || q.order.p1 == nil {
		return
	}
	q.order.p1.releaseContinuation(jobID, reason)
}

// ReconcileClaims recreates the continuation claims of an entry's durable
// terminal rows whose grace is still open (D5, the restart / reconnection
// reconciliation — Packet 2 calls it on the reopen gate, before the entry
// reopens): every terminal row on the entry whose recorded terminal time is
// within its grace (the stored tool_followup classification picks the gap
// length) AND whose conversation has NO non-terminal follow-up attempt on the
// entry gets its claim back with the RECORDED deadline (finished_ts + grace —
// never now + grace). A row whose conversation already has a live follow-up
// has CONSUMED its claim — not recreated. Idempotent (keyed entry→conv, the
// same CAS shape): a replay never extends a gap. The runtime is the row's
// executed_runtime; a row without one recreates with the entry's currently
// reported runtime. Rows whose runtime has since FLIPPED are not recreated
// (the release transition handles the flip at the reopen).
func (q *Queue) ReconcileClaims(entry string, now float64) (int, error) {
	if q.order == nil || q.order.p1 == nil || !q.order.p1.claimsOn || entry == "" {
		return 0, nil
	}
	rows, err := q.store.listAll()
	if err != nil {
		return 0, err
	}
	loaded := q.entryRuntimeFor(entry)
	n := 0
	for _, r := range rows {
		if !r.Status.terminal() || r.ExecutedEntry != entry {
			continue
		}
		if !r.ToolFollowup {
			continue // the claim IS the tool-gap grace's slot half; an ordinary end keeps the rotation record only
		}
		if r.FinishedAt <= 0 {
			continue
		}
		grace := p1GapGrace(true) // a reconciled row is by construction a tool-followup terminal
		if now-r.FinishedAt >= grace {
			continue // the grace lapsed: nothing to recreate
		}
		conv := conversationOf(r)
		if conv == "" {
			continue // sessionless: no continuation identity
		}
		if r.Priority != 1 || r.IsRender() {
			continue // the claim protects a P1 coder conversation only
		}
		rt := q.reconcileRowRuntime(r, loaded)
		if loaded != "" && rt != loaded {
			continue // the entry's runtime has since flipped: the release transition handles the flip
		}
		if q.conversationHasLiveAttemptOn(entry, conv) {
			continue // a live follow-up consumed the claim: never recreate
		}
		if q.recreateClaim(entry, contClaim{conv: conv, family: r.SessionID, openedBy: r.JobID,
			terminal: r.FinishedAt, expiry: r.FinishedAt + grace, tool: true,
			runtime: rt, kvCharge: q.personaContext(r, entry)}) {
			n++
		}
	}
	return n, nil
}

// reconcileRowRuntime is the row's runtime read for the reconciliation: the
// row's OWN recorded runtime, falling back to the entry's currently reported
// one when the row lacks it. The entry reporting NONE (a hand-built orderer
// with no profiles seam) does not flip a recorded runtime — the row's own
// figure stands.
func (q *Queue) reconcileRowRuntime(r Job, loaded string) string {
	if r.ExecutedRuntime != "" {
		return r.ExecutedRuntime
	}
	return loaded
}

// conversationHasLiveAttemptOn reports whether the conversation has a
// non-terminal (queued/running/prepared) row on the entry — a live follow-up
// attempt whose accept consumes (or has consumed) the claim.
func (q *Queue) conversationHasLiveAttemptOn(entry, conv string) bool {
	rows, err := q.store.listAll()
	if err != nil {
		return false // unreadable: fail open (the recreation is best-effort)
	}
	for _, r := range rows {
		if r.Status == StatusDone || r.Status == StatusError || r.Status == StatusCancelled {
			continue
		}
		if r.ExecutedEntry == entry && conversationOf(r) == conv {
			return true
		}
	}
	return false
}

// recreateClaim writes one claim row (the reconciliation's write — idempotent:
// a row that already exists with a LATER terminal is kept, the recorded
// deadline wins; a row with an EARLIER terminal is replaced — the newest
// recorded terminal anchors the conversation's deadline).
func (q *Queue) recreateClaim(entry string, c contClaim) bool {
	if q.order == nil || q.order.p1 == nil || !q.order.p1.claimsOn {
		return false
	}
	q.order.p1.mu.Lock()
	defer q.order.p1.mu.Unlock()
	m := q.order.p1.claims[entry]
	if m == nil {
		m = make(map[string]contClaim)
		q.order.p1.claims[entry] = m
	}
	if old, ok := m[c.conv]; ok && old.terminal >= c.terminal {
		return false // a newer (or equal) terminal already anchors the row
	}
	m[c.conv] = c
	return true
}

// Get returns the durable receipt for a job (INV-queue-1: exactly one queryable
// receipt per identity).
func (q *Queue) Get(jobID string) (*Job, error) {
	j, ok, err := q.store.findByID(jobID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	return &j, nil
}

// GetLight answers a job without its blobs (payload, result, error stay nil):
// the read for a caller that needs the row's facts only. The arbiter's
// coder-turn reporter asks it per claim under the arbiter's lock, where the
// full row of an image job cost a megabyte read each time.
func (q *Queue) GetLight(jobID string) (*Job, error) {
	j, ok, err := q.store.findLightByID(jobID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	return &j, nil
}

// FullRowReads is the store's FULL-row read count (findByID, the row with
// its blobs): the display route's pins count it (A3: an overview must make
// no full-row read; a read pays for the blobs only when it needs them).
func (q *Queue) FullRowReads() int64 {
	return q.store.fullRowReads.Load()
}

// EntryCount is the number of chain entries the registry declares: every
// local card plus every remote slot (the targets a persona's card_chain may
// name, INV-queue-15). The dispatch side runs one lane per entry.
func (q *Queue) EntryCount() int { return len(q.reg.Cards()) + len(q.reg.Slots()) }

// Ordered returns the queued jobs in dispatch order (aged priority, then
// queued time). It is a projection for tests and diagnostics.
func (q *Queue) Ordered() []Job { return q.order.sortedAged() }

// LiveRows is the display reader (queue_rows): every live row, running first,
// then the queued rows in dispatch order, then the prepared rows waiting on
// their release. Ordered alone is the queued rows only.
func (q *Queue) LiveRows() ([]Job, error) {
	all, err := q.store.listAllCached()
	if err != nil {
		return nil, err
	}
	var running, prepared []Job
	for _, j := range all {
		switch j.Status {
		case StatusRunning:
			running = append(running, j)
		case StatusPrepared:
			prepared = append(prepared, j)
		}
	}
	return append(append(running, q.Ordered()...), prepared...), nil
}

// Receipts returns every durable receipt in store order (diagnostics): the
// complete set of durable rows whatever their state â the projection the
// restart-recovery tests assert exact row counts and duplicate-free identities
// with (INV-queue-9: "no duplicate or lost receipts"). Read-only; it mutates
// nothing.
func (q *Queue) Receipts() ([]Job, error) { return q.store.listAll() }

// Dispatch selects the next queued job, ages it for ordering, and offers it to
// a card through the seam. On OfferBusy it backs off (INV-queue-8) and retries,
// sleeping only after the refused offer's claim is returned. INV-queue-4: the
// Dispatched event carries the stored admitted priority unchanged.
//
// INV-queue-15 (persona card chains): with an EntryAdmit seam a queued job runs
// on the FIRST FREE entry of its persona's card chain (declared order); entries
// it cannot use are skipped silently, and a job whose whole chain is busy keeps
// waiting (never failed, never terminally held, never dispatched outside its
// chain) until any entry frees. The chain is eligibility + preference only â
// never a scheduling axis. A plain CardAdmit seam (or an empty chain) keeps the
// legacy single-offer dispatch below.
// claimJob marks a job's offer in flight across lanes (per-lane concurrency
// guard: N pumps run over ONE queue, a job is offered by exactly one lane).
func (q *Queue) claimJob(jobID string) bool {
	q.claimMu.Lock()
	defer q.claimMu.Unlock()
	if q.claims[jobID] {
		return false
	}
	if q.claims == nil {
		q.claims = map[string]bool{}
	}
	q.claims[jobID] = true
	return true
}

// releaseClaim clears the in-flight offer mark (the outcome booked).
func (q *Queue) releaseClaim(jobID string) {
	q.claimMu.Lock()
	delete(q.claims, jobID)
	delete(q.personaOffers, jobID)
	q.claimMu.Unlock()
}

// LeaseOffer reports whether a local card is receiving this job's current
// queue offer. The concrete entry is bound only for the duration of the call.
func (q *Queue) LeaseOffer(jobID, entry string) bool {
	q.claimMu.Lock()
	defer q.claimMu.Unlock()
	offered, ok := q.offers[jobID]
	return ok && offered == entry
}

func (q *Queue) offerLease(offer func(string, wire.Dispatched) OfferOutcome, entry string, d wire.Dispatched) OfferOutcome {
	q.claimMu.Lock()
	if q.offers == nil {
		q.offers = make(map[string]string)
	}
	q.offers[d.JobID] = entry
	q.claimMu.Unlock()
	defer func() {
		q.claimMu.Lock()
		delete(q.offers, d.JobID)
		q.claimMu.Unlock()
	}()
	return offer(entry, d)
}

// personaContext is the context a job commits on an entry: its persona's hard
// ceiling (max_context, the worst case a session can grow to) when declared,
// else the runtime's default route ceiling (default_route_context, operator
// 2026-12-06) when the runtime declares one, else the model's own context. It
// is the figure the context budget charges (operator 2026-12-05) — the same
// figures the fit gate admits against, so the budget and the admission never
// disagree about what a session costs. A runtime that reserves its top ceiling
// for one canonical coder (the 512K Model-Q4 lane) declares default_route_context,
// so every other route is capped at it instead of inheriting the full context.
func (q *Queue) personaContext(j Job, entry string) int {
	if p, ok := q.reg.Persona(j.Persona); ok {
		if cap := p.MaxContext(); cap > 0 {
			return cap
		}
	}
	if m, ok := q.reg.ModelForPersonaOn(j.Persona, entry); ok {
		if cap := m.DefaultRouteContext(); cap > 0 && (m.Context() == 0 || cap < m.Context()) {
			return cap
		}
		return m.Context()
	}
	return 0
}

// hasQueuedCoders reports whether any QUEUED coder job (llm.coding capability)
// targets this entry, EXCLUDING the incoming job's own conversation. It is the
// trigger for the within-P1 concurrency rank (operator 2026-12-06): when coders
// are queued, a non-coder may take at most one slot. False when no queued coder
// targets this entry, when the store is unreadable (fail open: a store failure
// must not block dispatch), or when the incoming job IS a coder (a coder is the
// protected room, never gated by the cap). Scoped to concurrent entries by the
// caller: only a concurrent model declares kv_budget + capacity > 1, so a serial
// card never reaches this.
func (q *Queue) hasQueuedCoders(j Job, entry string) bool {
	if q.demandClass(j) == wire.ProfileDemandClassCoding {
		return false // a coder is the protected room, never gated by the cap
	}
	rows, err := q.store.listQueued()
	if err != nil {
		return false // fail open: an unreadable store is not a reason to block a join
	}
	selfConv := conversationOf(j)
	for i := range rows {
		r := rows[i]
		if r.Status != StatusQueued || r.JobID == j.JobID {
			continue
		}
		if q.demandClass(r) != wire.ProfileDemandClassCoding {
			continue
		}
		if selfConv != "" && conversationOf(r) == selfConv {
			continue // the incoming conversation's own queued coder is not counted
		}
		// Only a coder whose chain reaches THIS entry triggers the cap on it.
		for _, e := range q.order.chainsFor(r) {
			if e == entry {
				return true
			}
		}
	}
	return false
}

// budgetRoom is the entry's KV budget gate (operator 2026-12-05, amended
// 2026-12-06): a busy-but-capable entry takes another job only while the
// committed context of ALL live occupants + the incoming job stays within the
// entry's budget. Each occupant is charged its persona's hard ceiling
// (max_context, the worst case a session can grow to) — a 512K lane + a 256K
// lane = 768K, a 4th job would exceed it and is refused. The budget is the
// entry's model's declared kv_budget_tokens (the engine's own slot budget),
// read through the registry.
//
// occupantJobs is the seam's live occupant SET (EntryOccupants); nil turns the
// budget check off (the capacity gate is the whole gate, the old behavior).
//
// Two reservations stand on top of the plain sum:
//
//   - the protected owner's KV reservation (operator 2026-12-06): while a coder
//     conversation's turn gap is live, its NEXT generation's context charge is
//     reserved so a parallel join cannot fill the room the follow-up needs. The
//     reservation is the owner's own context (stamped at its accept); a job from
//     the SAME conversation is the follow-up itself and is never charged against
//     its own reservation.
//   - the within-P1 concurrency rank (operator 2026-12-06): on a CONCURRENT
//     entry (model-q4 only — a serial entry never reaches this busy path), a
//     non-coder (no llm.coding capability: Persona-A QC, chat, batch) may not take
//     budget room a QUEUED coder needs. Internal ranks 1.1 coder-512K >
//     1.2 coder-256K > 1.3 non-coder. The reservation is the largest queued
//     coder's context charge on this entry; a coder itself is never charged
//     against it (a coder is the room being protected), and a coder already
//     running on this entry is not counted twice (its live charge is in
//     committed via the occupant loop). Structural scope: only concurrent models
//     declare kv_budget + capacity > 1, so this never fires on a serial card.
func (q *Queue) budgetRoom(j Job, entry string, occupantJobs func(string) []string) bool {
	if occupantJobs == nil {
		return true // no occupant set: the budget check is off (old gate)
	}
	m, ok := q.reg.ModelForPersonaOn(j.Persona, entry)
	if !ok {
		return true // no model resolution: the capacity gate already refused
	}
	// The entry's DECLARED total-context budget (operator 2026-12-05):
	// the sum of every live session's committed context the gate admits.
	// Absent (0) = no budget: the capacity gate is the whole gate.
	budget := m.KVBudgetTokens()
	if budget <= 0 {
		return true
	}
	// The incoming job's charge: its persona's hard ceiling, else its
	// model's context (the same figures the fit gate charges). Under the
	// measured gate (MG3_BUDGET_MEASURED=1) the incoming job charges its
	// admission-time prompt estimate + declared output when known, else the
	// ceiling (the same figures the shadow charges — D33).
	incoming := q.personaContext(j, entry)
	if q.budgetMeasured && j.PromptEstimate > 0 {
		incoming = j.PromptEstimate + j.MaxOutputTokens
	}
	if incoming <= 0 {
		return true // unknown context: never budget-gated (the fit rule)
	}
	// The incoming job's own conversation: a conversation's OWN running
	// turn must not be charged against its own queued turn (the
	// self-block: a 512K persona's own occupant + its own incoming turn
	// = 1024K > the 768K budget, so the conversation froze against
	// itself — operator 2026-12-06). Other conversations still count.
	selfConv := conversationOf(j)
	committed := incoming
	for _, id := range occupantJobs(entry) {
		oj, err := q.Get(id)
		if err != nil || oj == nil {
			return false // an unreadable occupant fails closed
		}
		if oj.Status.terminal() {
			continue // D42: a terminal occupant is cleared — the queue's durable truth wins over the lagging seam mark
		}
		if selfConv != "" && conversationOf(*oj) == selfConv {
			continue // the same conversation: never self-blocking
		}
		c := q.personaContext(*oj, entry)
		// The measured substitution (D33, go-live under the flag): an
		// occupant's charge is its conversation's newest MEASURED prompt
		// size, falling back to the persona ceiling when unmeasured (the
		// fail-safe direction: unknown never under-charges). Unmeasured
		// sessions keep the ceiling — the conservative fallback D1 ruled.
		if q.budgetMeasured {
			if mp, ok := q.store.measuredPromptOf(oj.SessionID); ok && mp > 0 {
				c = int(mp)
			}
		}
		committed += c
	}
	// The protected owner's KV reservation (operator 2026-12-06): while a
	// coder conversation's turn gap is live, its NEXT generation's context
	// charge is reserved so a parallel join cannot fill the room the
	// follow-up needs. The reservation is the owner's own context (stamped
	// at its accept); a job from the SAME conversation is the follow-up
	// itself and is never charged against its own reservation.
	if selfConv == "" && q.order.p1 != nil {
		committed += q.order.p1.reservedFor(entry, float64(q.clock.Now().Unix()))
	}
	// The within-P1 concurrency rank (operator 2026-12-06): a non-coder may
	// not take more than one slot when coders are queued (see the method's doc).
	if q.demandClass(j) != wire.ProfileDemandClassCoding && q.hasQueuedCoders(j, entry) {
		nonCoders := 0
		for _, id := range occupantJobs(entry) {
			oj, err := q.Get(id)
			if err != nil || oj == nil {
				continue
			}
			if oj.Status.terminal() {
				continue // D42: a terminal occupant is cleared — the queue's durable truth wins over the lagging seam mark
			}
			if q.demandClass(*oj) != wire.ProfileDemandClassCoding {
				nonCoders++
			}
		}
		if nonCoders >= 1 {
			q.recordBudgetWhy(j.JobID, ConcurrencyRankDeferred, fmt.Sprintf("entry=%s noncoders=%d", entry, nonCoders))
			return false // non-coders can occupy at most 1 slot when coders are queued
		}
	}
	// D47: the capacity decision is ONE (queue.go hasSlot): the same load +
	// claims < cap arithmetic the entry gate reads, so the budget gate can
	// never offer a job the capacity gate refuses (the two gates read the
	// SAME decision — the 2026-12-07 "the gate held jobs without logging
	// why" class, the invisible-claim half). A claim's slot is the
	// conversation's OWN slot: its owner's return skips its own claim
	// (hasSlot's skip clauses) and is never held by the claim count.
	cap := 1
	if m, ok := q.reg.ModelForPersonaOn(j.Persona, entry); ok {
		cap = m.MaxConcurrentJobs()
	}
	if !q.hasSlot(j, entry, nil, func(e string) int { return len(occupantJobs(e)) }, float64(q.clock.Now().Unix())) {
		q.recordBudgetWhy(j.JobID, CapacityHeld, fmt.Sprintf("entry=%s load=%d cap=%d %s occ=[%s]", entry, len(occupantJobs(entry)), cap, q.claimFactsFor(entry, float64(q.clock.Now().Unix())), strings.Join(occupantJobs(entry), ",")))
		return false
	}
	if committed > budget {
		q.recordBudgetWhy(j.JobID, ContextBudgetExceeded, fmt.Sprintf("entry=%s committed=%d budget=%d incoming=%d", entry, committed, budget, incoming))
		q.budgetShadowObserve(j, entry, occupantJobs, false)
		return false
	}
	q.budgetShadowObserve(j, entry, occupantJobs, true)
	return true
}

// recordBudgetWhy names the last budget/concurrency refusal for a job — the
// reason AND the facts the refusing gate read at that second — so the
// dispatch_hold evidence line and the on-demand WaitHolds() read can show WHY
// the job is held and WHAT was on the entry when it was refused (operator
// 2026-12-06: the gate held jobs without logging why; 2026-12-07: "if it is
// capacity held you can tell exactly at that exact second in time what was in
// fact on all three slots"). The map is pass-local: it is cleared at the start
// of every dispatch pass (Dispatch), so a refusal from a previous pass never
// leaks. A job that is admitted has no entry here (its refusal from a prior
// pass is cleared). Facts are scalar only — job ids, counts, entry names —
// never a prompt, payload or conversation id.
func (q *Queue) recordBudgetWhy(jobID string, reason HoldReason, facts string) {
	q.budgetWhyMu.Lock()
	defer q.budgetWhyMu.Unlock()
	q.budgetWhy[jobID] = reason
	q.budgetFacts[jobID] = facts
}

// occupantIDs joins the seam's live occupant set on one entry into a scalar
// "id1,id2" list for the capacity gate's refusal facts ("" when the seam
// carries no occupant set). It reads EntryJobs only — never a payload, never
// a conversation id: the list is job ids, the same scalar vocabulary the rest
// of the evidence lines carry.
func (q *Queue) occupantIDs(occupantJobs func(string) []string, entry string) string {
	if occupantJobs == nil {
		return ""
	}
	return strings.Join(occupantJobs(entry), ",")
}

// liveOccupantCount is the entry's occupant count verified against the queue's
// durable terminal status (D42): the seam's marks lag the queue's own terminal
// writes by one pass (a job that logged p1_turn_result is still in the seam's
// occupant set until the listener self-heals), so the capacity gate's load read
// charges a job the queue store already says is done/error/cancelled. Each
// occupant is read through the queue's own store; a terminal one reads as
// CLEARED — the queue's durable truth wins over the lagging seam mark.
// known=false when the seam carries no occupant set (the caller keeps the
// seam's raw count): nil occupantJobs, or a nil set answer (a render-busy
// entry reports NO set —, the caller's fallback stands).
func (q *Queue) liveOccupantCount(occupantJobs func(string) []string, entry string) (int, bool) {
	if occupantJobs == nil {
		return 0, false
	}
	ids := occupantJobs(entry)
	if ids == nil {
		return 0, false // nil = no occupant-set truth (render-busy)
	}
	n := 0
	for _, id := range ids {
		oj, err := q.Get(id)
		if err != nil || oj == nil {
			continue // unreadable: not counted as live
		}
		if !oj.Status.terminal() {
			n++
		}
	}
	return n, true
}

// hasSlot is the ONE capacity decision (D47, the 04:40 2026-12-13 incident):
// whether J may take a generation slot on entry at now. The entry's live load
// plus each unexpired continuation claim that is not already held by its own
// attempt (D1's no-double-count rule) — J must find room for ITSELF, so J's
// own attempt is never in the count.
//
//	n := load(entry)                       // the seam's live count — pending
//	                                       // offers and running attempts alike
//	                                       // (D42's terminal-occupant clear stays
//	                                       // in the reads)
//	for each unexpired claim c on the entry:
//	    if c.boundTo != "" and c.boundTo occupies the entry (verified against
//	        the store): skip               // the slot is held by the attempt
//	                                       // itself
//	    else if c.conv == conversationOf(J) and (c.boundTo == "" or
//	                                          c.boundTo == J.JobID): skip
//	                                       // J is the claim's own owner — the
//	                                       // bound-to-this-attempt or the
//	                                       // unbound return
//	    else n += 1
//	admit iff n < registry cap (MaxConcurrentJobs — never hardcoded).
//
// The two skip clauses are the same rule: "the claim's slot is already
// accounted for by J itself" — by J's bound-to identity (the claim was bound
// AT this very attempt) or by J's conv-ownership while unbound. A claim bound
// to ANOTHER attempt of the same conversation counts (its bound attempt
// occupies its own slot only when it is on this entry — the occupant check
// decides).
//
// The load read: the SEAM's live count — pending offers and running attempts
// alike (the capacity gate reads the seam's own count exactly as before;
// D42's terminal-occupant clear stays in the budget's reads). `free` is
// consulted FIRST: a free entry with no claims is unconditionally free (today's
// true); a free entry with claims runs the full decision (a physically idle
// entry with eight claims has zero capacity for a foreign ninth session).
//
// The knob: with P1Claims off the claims map is empty, claimsFor returns
// nothing and this reduces to today's load < cap arithmetic — every existing
// test builds queues without the knob and stays byte-identical (D7).
func (q *Queue) hasSlot(j Job, entry string, free func(string) bool, load func(string) int, now float64) bool {
	if free != nil && free(entry) && !q.claimsLive(entry, now) {
		return true // the entry is free and no claim stands: any job may take it
	}
	// The load: the SEAM's live count — pending offers and running attempts
	// alike (D42's terminal-occupant clear stays in the budget's reads, not
	// here: the capacity gate reads the seam's own count exactly as before;
	// the verified count is the claim-skip read's job, below). A nil load
	// answer is never read as free: the caller's gate never calls hasSlot
	// without load evidence (entryHasRoom's load==nil branch and
	// capacityRoom's guard stay).
	n := 0
	if load != nil {
		n = load(entry)
	}
	if n < 0 {
		return false // exclusive or unknown occupant: no slot accounting
	}
	cap := 1
	if m, ok := q.reg.ModelForPersonaOn(j.Persona, entry); ok {
		cap = m.MaxConcurrentJobs()
	}
	if n >= cap {
		return false // the load alone is already at (or over) the ceiling
	}
	// The claims: the entry's live claims at now (the lazy sweep drops the
	// expired and the runtime-flipped rows — the reader is the claim machine's
	// own). Each unoccupied claim adds one; the claim's own attempt is never
	// counted twice (the two skip clauses). The runtime read is the ONE
	// entryRuntimeFor reader (the entry's currently reported runtime — the
	// same figure the claim's stored runtime was measured against at its
	// terminal).
	for _, c := range q.claimsFor(entry, now, q.entryRuntimeFor(entry)) {
		if c.boundTo != "" && q.occupantOnEntry(entry, c.boundTo) {
			continue // the claim's slot is held by its own bound attempt on this entry
		}
		if c.conv == conversationOf(j) && (c.boundTo == "" || c.boundTo == j.JobID) {
			continue // J is the claim's own owner: bound-to-this-attempt, or its
			// own unbound return — the claim is J's slot, never counted against it
		}
		n++
	}
	return n < cap
}

// occupantOnEntry reports whether the job currently occupies the entry,
// verified against the queue's durable store (D42: a terminal occupant is
// cleared — the queue's durable truth wins over the lagging seam mark).
func (q *Queue) occupantOnEntry(entry, jobID string) bool {
	if jobID == "" {
		return false
	}
	oj, err := q.Get(jobID)
	if err != nil || oj == nil {
		return false // unreadable: not counted as occupying (the claim's skip fails open to a count)
	}
	if oj.Status.terminal() {
		return false
	}
	return oj.ExecutedEntry == entry
}

// claimsFor is the entry's live continuation claims at now (the claim
// machine's reader — package-private; the queue's gates and the facts string
// read it). Nil with the knob off.
func (q *Queue) claimsFor(entry string, now float64, loadedRuntime string) []contClaim {
	if q.order == nil || q.order.p1 == nil {
		return nil
	}
	return q.order.p1.claimsFor(entry, now, loadedRuntime)
}

// claimFactsFor renders the claim facts for a capacity refusal's facts
// string: `claims=%d grace_until_s=%.0f` (the earliest remaining -1 when no
// claim stands). One claimsFor read per refusal (the same reader the decision
// used — the count and the facts can never disagree).
func (q *Queue) claimFactsFor(entry string, now float64) string {
	if q.order == nil || q.order.p1 == nil || !q.order.p1.claimsOn {
		return "claims=0 grace_until_s=-1"
	}
	return claimFacts(q.claimsFor(entry, now, q.entryRuntimeFor(entry)), now)
}

// entryHasRoom is the dispatch capacity gate (INV-execution-1 as amended). A
// job may take a chain entry when the entry is free (a serial model's only
// room), or when the entry already carries work but the job's model admits
// more concurrent generations than the entry's live load. The model's capacity
// is read from the registry through the job's persona+entry resolution
// (ModelForPersonaOn): absent or 0 reads 1 (the serial floor), so a model that
// declares none keeps exactly the old any-occupant gate. This is a general
// config-driven property any model can declare, never a per-model constant.
//
// load is nil when the seam carries NO load evidence (it does not implement
// queue.EntryLoad): a busy entry then takes NOTHING — the any-occupant gate is
// the whole gate and the capacity check never fires (2026-12-05 review, finding
// 6: the old default load of 0 read a busy entry as free-for-a-capacity-two
// model). A non-nil load answers the entry's live SHAREABLE load; a negative
// answer (the seam reports the occupant exclusive or unknown — a render-busy
// entry) takes nothing either.
//
// occupantModel resolves the occupying entry's model identity (2026-12-05
// review, finding 6): a busy-but-capable entry takes another job ONLY when the
// occupant runs the SAME model as the incoming job. A different-model offer
// onto a busy entry is refused BEFORE dispatch — the entry's loaded model must
// not be swapped under a running generation (exactly one runtime is loaded at a
// time; the lifecycle's swap transaction is a first admission's decision, never
// a join's), so sending a different-model offer would only incur busy backoff
// at execution. occupantModel is nil when the seam carries no occupant identity
// (it does not implement EntryOccupant) or the occupant's model cannot be
// resolved: a busy entry then takes NOTHING (fail closed — an unresolved
// occupant identity is never a reason to offer a different model onto it).
func (q *Queue) entryHasRoom(j Job, entry string, free func(string) bool, load func(string) int, occupantModel func(string) (string, bool), budgetRoom func(j Job, entry string) bool, occupantJobs func(string) []string) bool {
	now := float64(q.clock.Now().Unix())
	if free(entry) {
		// The entry is free: any job may take it — UNLESS a continuation claim
		// stands on it (D47: a physically idle entry with eight claims has zero
		// capacity for a foreign ninth session). A free entry with NO claims is
		// exactly today's unconditional true; a free entry WITH claims runs the
		// full decision (the claim's own continuation counts 0 < cap — admitted;
		// a foreign job's count adds the unoccupied claims).
		return q.hasSlot(j, entry, free, load, now)
	}
	// The entry is busy. A job takes it anyway only when its model declares a
	// concurrency above the entry's live load AND the seam carries load evidence.
	// Every refusal below names itself AND records the facts it read at that
	// second (live load, ceiling, occupant identities, the claim count and the
	// earliest deadline) so the evidence line and WaitHolds() say what was on
	// the entry when the gate refused (operator 2026-12-07: "if it is capacity
	// held you can tell exactly at that exact second in time what was in fact
	// on all three slots" — now including the invisible claim).
	if load == nil {
		// No load evidence: the any-occupant gate is the whole gate and the
		// refusal is UNNAMED — the job is behind work (the rows contract: a
		// row behind an unnamed entry carries no hold; the entry's own
		// EntryHoldCause, when the seam has one, is the name). Naming it
		// capacity_held with cap=unknown would mask the specific holds the
		// display read exists to carry (lease_held, elastic_deferred):
		// capacity is a name only where the seam measured it. The claim
		// decision is not read without load evidence (claims never create
		// room where the seam reports nothing).
		return false
	}
	cap := 1
	var incomingModel string
	if m, ok := q.reg.ModelForPersonaOn(j.Persona, entry); ok {
		cap = m.MaxConcurrentJobs()
		incomingModel = m.ID()
	}
	occ := q.occupantIDs(occupantJobs, entry)
	// The ONE capacity decision (D47): the live load PLUS each unoccupied
	// continuation claim must stay under the registry cap. The two skip
	// clauses (the claim's own attempt: bound-and-occupying, or the
	// candidate's own unbound return) keep the claim from double-counting
	// the job it protects. The facts carry the claim count and the earliest
	// deadline so the hold says the invisible claim was there (the
	// operator's 2026-12-07 demand, now covering the claim). A serial model
	// (cap 1) never reaches the claim read: a busy serial entry takes
	// nothing today and the claim changes that not.
	if cap <= 1 {
		q.recordBudgetWhy(j.JobID, CapacityHeld, fmt.Sprintf("entry=%s load=%d cap=%d occ=[%s]", entry, load(entry), cap, occ))
		return false // serial floor: a busy entry takes nothing
	}
	live := load(entry)
	if live < 0 {
		q.recordBudgetWhy(j.JobID, CapacityHeld, fmt.Sprintf("entry=%s load=%d cap=%d occ=[%s]", entry, live, cap, occ))
		return false // exclusive or unknown occupant (e.g. a render-busy entry): no LLM offer
	}
	if !q.hasSlot(j, entry, free, load, now) {
		q.recordBudgetWhy(j.JobID, CapacityHeld, fmt.Sprintf("entry=%s load=%d cap=%d %s occ=[%s]", entry, live, cap, q.claimFactsFor(entry, now), occ))
		return false // at capacity (load + claims): the entry takes nothing
	}
	// The entry is busy but capable. It takes ANOTHER job only when the occupant
	// runs the SAME model (finding 6): a different-model offer would need a swap
	// under a running generation, which the lifecycle forbids — refuse it here so
	// it never incurs busy backoff at execution. An occupant identity the queue
	// cannot resolve fails closed (no offer).
	if occupantModel == nil {
		q.recordBudgetWhy(j.JobID, ModelHeld, fmt.Sprintf("entry=%s load=%d cap=%d occ=[%s] occmodel=unresolved", entry, live, cap, occ))
		return false // no occupant identity: fail closed, never offer a different model
	}
	occModel, ok := occupantModel(entry)
	if !ok {
		q.recordBudgetWhy(j.JobID, ModelHeld, fmt.Sprintf("entry=%s load=%d cap=%d occ=[%s] occmodel=unresolved", entry, live, cap, occ))
		return false // the occupant's model is unresolved: fail closed
	}
	if occModel != incomingModel {
		q.recordBudgetWhy(j.JobID, ModelHeld, fmt.Sprintf("entry=%s load=%d cap=%d occ=[%s] occmodel=%s incoming=%s", entry, live, cap, occ, occModel, incomingModel))
		return false // finding 6: no swap under a running generation
	}
	// The context budget (operator 2026-12-05): same model, spare concurrency,
	// but the entry's KV is a shared physical budget. The job joins only while
	// the committed context of ALL live occupants + this job stays within the
	// entry's budget (model context × concurrency ceiling). A 512K lane + a
	// 256K lane = 768K; a 4th job would exceed it and is refused. budgetRoom is
	// nil when the seam carries no occupant set: the budget check is off and the
	// capacity gate is the whole gate (the old behavior).
	if budgetRoom != nil && !budgetRoom(j, entry) {
		return false // over the entry's context budget: the entry takes nothing
	}
	return true
}

func (q *Queue) Dispatch(seam CardAdmit) (wire.Dispatched, OfferOutcome, error) {
	q.deployMu.RLock()
	defer q.deployMu.RUnlock()
	defer q.syncDemand()
	// Clear the pass-local budget refusal maps (operator 2026-12-06: the gate
	// held jobs without logging why; 2026-12-07: the facts beside the reason).
	// Each pass starts fresh; the reasons and facts recorded below are surfaced
	// in dispatch_hold and WaitHolds() for THIS pass.
	q.budgetWhyMu.Lock()
	q.budgetWhy = map[string]HoldReason{}
	q.budgetFacts = map[string]string{}
	q.budgetWhyMu.Unlock()
	// INV-queue-15: chain availability comes from the seam. A plain CardAdmit
	// seam answers none (nil): the chain filter is off and dispatch is the
	// legacy single offer. The eligibility test carries the INV-queue-19
	// fallback gate: a sub-P1 job never takes an entry busy executing or
	// carrying queued P1 demand (the demand half is peeked from the durable
	// heap ONCE per pass; the busy half is the seam's EntryFree).
	var eligible func(j Job, entry string) bool
	var kept map[string]HoldReason
	var keptFacts map[string]string
	var cause func(entry string, priority int) string
	var detail func(entry string, priority int) string
	var capacityRoom func(j Job, entry string) bool
	if c, ok := seam.(EntryHoldCause); ok {
		cause = c.EntryHoldCause
	}
	// The hold's substance in words beside the cause (2026-12-10,
	// FINDINGS-card-a-flip-wedge): optional, nil without the seam's extension.
	if d, ok := seam.(EntryHoldDetail); ok {
		detail = d.EntryHoldDetail
	}
	rs := renderSeamFor(seam)
	if ea, ok := seam.(EntryAdmit); ok {
		free := ea.EntryFree
		held := func(string, int) bool { return false }
		if eh, ok := seam.(EntryHold); ok {
			held = eh.EntryHeld
		}
		jobHolds, _ := seam.(JobEntryHold)
		kept = map[string]HoldReason{}
		keptFacts = map[string]string{}
		snap := &laneSnapshot{demand: q.p1LaneDemand(), starved: q.order.isDue,
			band: q.occupantBand(seam), bands: map[string]int{}, kept: kept}
		// The capacity gate (INV-execution-1 as amended): a model whose backend
		// declares max_concurrent_jobs > 1 admits that many concurrent
		// generations on one card, so the entry takes another job while
		// liveCount < capacity instead of waiting for the entry to be fully
		// free. The seam answers EntryLoad only when it tracks concurrent
		// occupancy; a serial seam (no EntryLoad) keeps the any-occupant gate
		// and the capacity check NEVER fires (load stays nil, 2026-12-05 review
		// finding 6 — the old default of 0 read a busy entry as free).
		var load func(string) int
		if el, ok := seam.(EntryLoad); ok {
			// D42: the capacity gate's load read stays the seam's own count.
			// The listener's EntryLoad already self-heals terminal marks (it
			// reads the same reconciledMarks set as EntryJobs), so in
			// production the two never disagree and no wrap is needed; the
			// terminal-occupant clear lives in the budget gate (budgetRoom
			// skips terminal occupants) and the liveOccupantCount helper.
			load = el.EntryLoad
		}
		// The occupant's model identity (2026-12-05 review, finding 6): a
		// busy-but-capable entry takes another job ONLY when the occupant runs
		// the SAME model. The occupant job's model is resolved from the queue's
		// own store (the occupant jobID via EntryJob, its persona binding via
		// ModelForPersonaOn — the entry+pin-aware resolver), mirroring
		// occupantBand's read of the occupant's priority. nil when the seam
		// carries no occupant identity (entryHasRoom then fails closed).
		var occupantModel func(string) (string, bool)
		if occ, ok := seam.(EntryOccupant); ok {
			occupantModel = func(entry string) (string, bool) {
				id, ok := occ.EntryJob(entry)
				if !ok || id == "" {
					return "", false
				}
				j, err := q.Get(id)
				if err != nil || j == nil {
					return "", false
				}
				if m, ok := q.reg.ModelForPersonaOn(j.Persona, entry); ok {
					return m.ID(), true
				}
				return "", false
			}
		}
		// The context budget (operator 2026-12-05): a lane's KV is a shared
		// physical budget, so a busy-but-capable entry takes another job only
		// while the committed context of ALL live occupants + the incoming job
		// stays within the entry's budget. Each occupant is charged its persona's
		// hard ceiling (max_context, the worst case a session can grow to) — a
		// 512K lane + a 256K lane = 768K, a 4th job would exceed it and is
		// refused. The budget is the entry's model context × its concurrency
		// ceiling (the engine's own slot budget), read through the registry.
		// Nil when the seam carries no occupant SET: the budget check fails
		// closed (the entry takes nothing beyond the any-occupant gate).
		var occupantJobs func(string) []string
		if occs, ok := seam.(EntryOccupants); ok {
			occupantJobs = occs.EntryJobs
		}
		budgetRoom := func(j Job, entry string) bool {
			return q.budgetRoom(j, entry, occupantJobs)
		}
		// The capacity predicate for the entry gate (entrygate.go) and the P1
		// rotation's concurrent flag (planP1): true when the entry has room for
		// this same-model job IN PARALLEL — the free-slot proof. It covers BOTH
		// shapes of the entry:
		//
		//   - BUSY but capable: the busy-but-capable branch of entryHasRoom —
		//     live load under max_concurrent_jobs and the occupant runs the
		//     SAME model. It lets a capacity-N model keep its generations
		//     concurrent instead of the canary follow-up defer serializing them.
		//   - IDLE but loaded with the job's OWN runtime (the multi-slot stall
		//     fix, operator 2026-12-11: the model-q4 card-1 entry with three free
		//     slots held a ready P1 job behind a silent owner's tool gap): a
		//     loaded concurrent model with zero live occupants has ALL its
		//     slots free, and the serialization holds (the canary defer, the
		//     residency holds, the P1 rotation's tool_gap/ownerLive) must not
		//     treat the entry as single-slot. The proof requires the entry's
		//     reported runtime to equal the job's runtime on this entry
		//     EXACTLY (the 512K-vs-256K and same-model distinctions: a
		//     candidate for a different model/pin is a flip, never a parallel
		//     join), and there is no occupant to compare against, so the
		//     occupantModel read does not apply.
		//
		// The budget is the ceiling in both shapes: budgetRoom charges the
		// owner's reservedFor for foreign jobs, so the owner's KV reservation
		// is never filled by a parallel join. Mirrors entryHasRoom's reads
		// (same load, same registry capacity), so the two gates can never
		// disagree: if this says there is room, eligible's entryHasRoom admits
		// the job to the entry too. A serial model, a full entry, an over-budget
		// join, a different model or an unresolved load keeps the old behavior
		// exactly.
		capacityRoom = func(j Job, entry string) bool {
			if j.IsRender() || load == nil {
				return false
			}
			m, ok := q.reg.ModelForPersonaOn(j.Persona, entry)
			if !ok || m.MaxConcurrentJobs() <= 1 {
				return false
			}
			now := float64(q.clock.Now().Unix())
			if free(entry) {
				if load(entry) != 0 {
					return false // contested seam (free but carrying load): fail closed
				}
				// The idle-but-loaded proof: every slot of a loaded concurrent
				// model is free — the ONE capacity decision (D47) counts the
				// entry's live claims against the cap too (a physically idle
				// entry with claims refuses a foreign job; the claim's own
				// continuation skips its claim and counts under cap). The
				// budget still is the ceiling (the owner's reservation protects
				// the follow-up), and the entry must report THIS job's runtime
				// loaded — a parallel join on its own model, never a flip.
				if !q.hasSlot(j, entry, free, load, now) {
					return false
				}
				if budgetRoom != nil && !budgetRoom(j, entry) {
					return false
				}
				o := q.order
				if o == nil || o.runtimeOn == nil {
					return false // no runtime reader: no proof (hand-built orderer)
				}
				rt := o.runtimeOn(j, entry)
				return rt != "" && rt == o.profiles.EntryProfile(entry)
			}
			live := load(entry)
			if live <= 0 {
				return false
			}
			// The busy-but-capable branch: the SAME one decision (D47) — the
			// live load plus each unoccupied claim must stay under the cap, so
			// the two gates can never disagree (the mirroring comment above).
			if !q.hasSlot(j, entry, free, load, now) {
				return false
			}
			if occupantModel == nil {
				return false
			}
			occ, ok := occupantModel(entry)
			if !ok || occ != m.ID() {
				return false
			}
			// The budget mirrors entryHasRoom exactly: the canary bypass must
			// not admit a job the budget would refuse, or the two gates disagree.
			if budgetRoom != nil && !budgetRoom(j, entry) {
				return false
			}
			return true
		}
		eligible = func(j Job, entry string) bool {
			if j.IsRender() {
				// the render channel's own availability,
				// with the same fallback and elastic gates.
				rfree := func(e string) bool { return rs.free(e, j.Executor, j.Priority) }
				return rs.ok && rfree(entry) && snap.admit(j, entry, q.order.chainsFor(j), rfree)
			}
			if jobHolds != nil && jobHolds.JobEntryHeld(entry, j.JobID) {
				if _, named := kept[j.JobID]; !named {
					kept[j.JobID] = HoldReason(wire.OfferCauseLeaseHeld)
					keptFacts[j.JobID] = "entry=" + entry + " reason=" + wire.LeaseReasonHigherPriorityWaiter
				}
				return false
			}
			if scope, limit := q.personaModelLimit(j, entry); limit > 0 && !q.personaModelRoom(j.JobID, scope, limit, false) {
				if _, named := kept[j.JobID]; !named {
					kept[j.JobID] = CapacityHeld
					keptFacts[j.JobID] = fmt.Sprintf("entry=%s persona=%s model=%s persona_model_cap=%d", entry, scope.persona, scope.model, limit)
				}
				return false
			}
			// The capacity decision: a job may take a busy-but-capable entry
			// when the entry's live load is under the model's concurrency AND
			// the entry's context budget holds the incoming job. A serial model
			// (capacity 1) reads exactly the old gate: free(entry) is true only
			// with zero occupants.
			if !q.entryHasRoom(j, entry, free, load, occupantModel, budgetRoom, occupantJobs) {
				// Name the budget/concurrency refusal so it surfaces in
				// dispatch_hold and WaitHolds() (the operator 2026-12-06:
				// the gate held jobs without logging why). The gate writes
				// the reason AND the facts into the pass-local budgetWhy/
				// budgetFacts maps when it refuses; read them here under the
				// SAME first-wins decision (kept), so the reason and its
				// facts always describe the same entry.
				q.budgetWhyMu.Lock()
				if reason, ok := q.budgetWhy[j.JobID]; ok {
					if _, named := kept[j.JobID]; !named {
						kept[j.JobID] = reason
						if f, ok := q.budgetFacts[j.JobID]; ok {
							keptFacts[j.JobID] = f
						}
					}
				}
				q.budgetWhyMu.Unlock()
				return false
			}
			return !held(entry, j.Priority) && snap.admit(j, entry, q.order.chainsFor(j), free)
		}
	}
	// P0 rework mechanism 2: the pick observation (scan + compare + the
	// winner's anchor recording) runs inside the dispatch critical section so
	// it can never straddle a terminal write's anchor update (termMu).
	q.termMu.Lock()
	// The facts reader: the refusal facts for this pass's jobs — the facts
	// each job's FIRST refusal recorded (keptFacts), the same first-wins
	// decision the reason (kept) makes, so the reason and its facts always
	// describe the same entry (operator 2026-12-07: a capacity refusal must
	// say what was on the slots at the refusal second). nil when the pass
	// has no facts (a plain seam: the capacity gate never fired).
	var facts func(jobID string) string
	facts = func(jobID string) string {
		if keptFacts == nil {
			return ""
		}
		return keptFacts[jobID]
	}
	pick, walk, pass := q.order.selectWalkSeam(eligible, cause, detail, rs, kept, capacityRoom, facts)
	q.termMu.Unlock()
	// Name the walk's unnamed holds with the budget gate's refusals (the
	// 2026-12-07 live shape, operator: "held on a coder job and a persona_a-qc
	// at p2 running" on the card-1, same runtime): a job the chain hold names
	// nothing for — a merely BUSY entry, the concurrency rank having refused
	// its join — still carries the WHY in the on-demand WaitHolds() read. The
	// evidence line was already written inside the walk, so this fills the
	// display read; an unnamed refusal stays unnamed (never invent a name for
	// a hold no gate recorded, D5).
	q.budgetWhyMu.Lock()
	for jobID, w := range pass.waits {
		if w.Reason != "" {
			continue
		}
		if reason, ok := q.budgetWhy[jobID]; ok {
			pass.waits[jobID] = WaitHold{Reason: string(reason), Facts: facts(jobID)}
		}
	}
	q.budgetWhyMu.Unlock()
	d, out, err := q.offerPick(seam, pick, walk)
	// INV-queue-15's fit clause: a job that fits no entry fails now.
	q.failUnfit(pass.unfit)
	// INV-queue-27: the end of the pass, whichever lane ran it, is where an
	// entry is read idle with work (after the offer, so an accept has made
	// its entry busy); the daily evidence line rides the same pass.
	q.observeIdle(seam, pass)
	q.dailyTick()
	return d, out, err
}

// registryEntries is every chain entry the registry declares: its cards and
// remote slots, sorted.
func registryEntries(reg *config.Registry) []string {
	out := reg.Cards()
	for name := range reg.Slots() {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// offerPick claims the pass's pick and offers it. The pick is a scan row read
// before the claim, and a peer lane may have offered it, seen it accepted and
// released its claim in between (the 2026-11-12 double offer: a lane offered a
// job already running on chain entry 1 to entry 2). So the row is re-read only
// once the claim is held: under the claim the queued->running write is this
// lane's own, and a row that is no longer queued is offered nowhere.
func (q *Queue) offerPick(seam CardAdmit, pick *Job, walk func(j Job, entry string) bool) (wire.Dispatched, OfferOutcome, error) {
	if pick == nil {
		// Nothing dispatchable this pass (empty queue, or every queued job is
		// held by a chain/named-model/source-breaker hold).
		return wire.Dispatched{}, OfferRefused, nil
	}
	if !q.claimJob(pick.JobID) {
		// Another lane is offering this job right now: this pass offers
		// nothing (the lanes are peers; the next pass finds other work).
		return wire.Dispatched{}, OfferRefused, nil
	}
	defer q.releaseClaim(pick.JobID)
	job := q.order.selectFull(pick)
	if job == nil || job.Status != StatusQueued {
		// A peer lane's offer of this job ended (accepted, or the row went
		// terminal) between this pass's scan and its claim.
		return wire.Dispatched{}, OfferRefused, nil
	}
	if job.IsRender() {
		return q.offerRender(seam, job, walk)
	}
	d := wire.Dispatched{
		JobID:      job.JobID,
		Subject:    job.Subject,
		Persona:    job.Persona,
		Capability: job.Capability,
		Priority:   job.Priority, // carried unchanged (INV-queue-4)
		SessionID:  job.SessionID,
		Payload:    job.Payload,
		// The due fact rides the offer (wire name `starved`) so the slot's
		// park, a policy hold, yields at the same window (INV-queue-7,
		// CO-63d).
		Starved: q.order.isDue(*job),
		// The named model rides the offer: the entry holds the run to exactly
		// that identity (INV-execution-8's served-identity clause, R5).
		NamedModel: job.NamedModel,
	}
	var out OfferOutcome
	var offered []string
	var accepted string
	if ea, ok := seam.(EntryAdmit); ok {
		if entries := q.order.chainsFor(*job); len(entries) > 0 {
			// INV-queue-15: the first FREE (INV-queue-19: ELIGIBLE) chain
			// entry runs the job. An exhausted chain dispatches nothing this
			// pass â the job stays queued (a no-dispatch pass, not a busy
			// retry loop).
			out, accepted, offered = offerChain(func(entry string, d wire.Dispatched) OfferOutcome {
				return q.offerPersona(ea.OfferEntry, *job, entry, d)
			}, walk, *job, entries, d)
		} else {
			// Empty chain (config gap): fail-safe to the legacy single offer â
			// a missing chain must never hold a job forever.
			out = ea.Offer(d)
			if out == OfferBusy {
				return q.retryOffer(seam, job, d)
			}
		}
	} else {
		out = seam.Offer(d)
		if out == OfferBusy {
			// Back off (INV-queue-8) and retry, paced.
			return q.retryOffer(seam, job, d)
		}
	}
	if out == OfferAccepted {
		// The lease was granted; the job is running. Mark it in the store.
		if _, err := q.markRunning(job.JobID, accepted); err != nil {
			return d, out, err
		}
		q.backoff.reset()
		q.order.clearRefused(job.JobID)
		return d, out, nil
	}
	// CO-9: an answer whose cause holds every entry it came from paces the job
	// by that hold, which lifts at the event that ends the cause; a ladder
	// armed on top would keep the job out past that event (a stronger job
	// refused last would lose the freed card to a weaker one refused first).
	if heldAt(seam, *job, offered) {
		return d, out, nil
	}
	// INV-queue-8 per-job pacing: a refused/busy offer cools down before it may
	// be selected again â peers on other chains dispatch meanwhile (per-lane
	// advance; a queued card-2 turn never freezes the Device-A lane).
	q.order.noteRefused(job.JobID, float64(q.clock.Now().Unix())+q.order.refusalPark(*job))
	return d, out, nil
}

// heldAt reports whether every entry the walk offered the job to now holds it
// (queue.EntryHold): each answer named a cause only an event can end. An
// entry not offered (skipped as busy, held or gated) frees by its own event,
// so the job leaves the selection line without the ladder; a walk that
// offered nothing, or one entry that answered with no named cause, keeps the
// ladder (INV-queue-8).
func heldAt(seam CardAdmit, j Job, offered []string) bool {
	eh, _ := seam.(EntryHold)
	jh, _ := seam.(JobEntryHold)
	if len(offered) == 0 {
		return false
	}
	for _, e := range offered {
		if (eh == nil || !eh.EntryHeld(e, j.Priority)) && (jh == nil || !jh.JobEntryHeld(e, j.JobID)) {
			return false
		}
	}
	return true
}

// offerChain runs the INV-queue-15 chain walk: the job runs on the FIRST
// ELIGIBLE entry of its declared chain (preference order â eligible = free and,
// for a sub-P1 job, past the INV-queue-19 fallback gate). Entries that read
// not-eligible are skipped silently; an entry that answers Busy went busy
// since the availability read, and one that answers Refused cannot take the
// job at all â both are skipped silently too. An exhausted chain dispatches
// nothing: the caller keeps the job queued (never failed, never terminally
// held) until any entry frees. It returns the entry that accepted, and the
// entries offered that did not.
func offerChain(offer func(entry string, d wire.Dispatched) OfferOutcome, eligible func(j Job, entry string) bool, job Job, entries []string, d wire.Dispatched) (OfferOutcome, string, []string) {
	skipped := 0
	var offered []string
	for _, entry := range entries {
		if !eligible(job, entry) {
			skipped++ // not free / gate-blocked
			continue
		}
		out := offer(entry, d)
		if out == OfferAccepted {
			return OfferAccepted, entry, nil
		}
		offered = append(offered, entry)
		// TYPED WALK EVIDENCE (2026-10-30, the silent-dispatch class): an
		// offer that reached an entry and did not accept is named.
		log.Printf("dispatch_walk job=%s entry=%s outcome=%s skipped_before=%d", job.JobID, entry, out, skipped)
	}
	if skipped == len(entries) {
		// Every entry was skipped without an offer (entry busy / gate-blocked):
		// named here once per pass so a silently skipped chain is observable.
		log.Printf("dispatch_walk job=%s outcome=all_entries_skipped entries=%d", job.JobID, len(entries))
	}
	return OfferRefused, "", offered
}

// paceRetry sleeps the INV-queue-8 bounded backoff before the next dispatch
// attempt (at most one attempt per cap seconds; exponential toward the cap).
// It is the pacing the busy paths' retryOffer shares: a re-offer loop is never
// hot. The backoff resets on the accepted offer (Dispatch's accept path).
func (q *Queue) paceRetry() {
	now := float64(q.clock.Now().Unix())
	if sleep := q.backoff.sleepFor(now); sleep > 0 {
		time.Sleep(sleep)
	}
	q.backoff.record(float64(q.clock.Now().Unix()))
}

// retryOffer backs off on OfferBusy and retries, sleeping only after the refused
// offer's claim is returned. A refused (OfferRefused) offer is not retried.
func (q *Queue) retryOffer(seam CardAdmit, job *Job, d wire.Dispatched) (wire.Dispatched, OfferOutcome, error) {
	// ONE attempt per offer, always (INV-queue-8's per-lane advance): a busy
	// or refused offer paces its RE-OFFER through the bounded backoff and the
	// pump advances to peers immediately. Nothing ever sleeps in the single
	// dispatch pump â the pre-fix bounded sleep loop here froze every other
	// lane behind one busy card for up to deadlineÃcap seconds (the
	// 2026-10-29 both-cards-idle freeze).
	now := float64(q.clock.Now().Unix())
	out := seam.Offer(d)
	if out == OfferAccepted {
		if _, err := q.markRunning(job.JobID, ""); err != nil {
			return d, out, err
		}
		q.backoff.reset()
		q.order.clearRefused(job.JobID)
		return d, out, nil
	}
	q.order.noteRefused(job.JobID, now+q.order.refusalPark(*job))
	if out == OfferBusy {
		q.backoff.record(now)
	}
	return d, out, nil
}

// Recover re-derives state from the persisted rows (INV-queue-9) and CAS-expires
// prepared rows past the prepared-lease window (INV-queue-2).
func (q *Queue) Recover() (recoverResult, error) {
	defer q.syncDemand()
	return q.store.Recover(q.heap, q.clock.Now(), preparedWindow)
}

// capabilityFor resolves a persona's first capability (config data, never a
// hardcoded label). INV-config-5: identity is read from the registry.
func (q *Queue) capabilityFor(persona string) string {
	r, ok := q.reg.Persona(persona)
	if !ok {
		return ""
	}
	caps := r.Capabilities()
	if len(caps) == 0 {
		return ""
	}
	return caps[0]
}

// isCodingPersona reports whether the persona declares llm.coding among its
// capabilities (config data, never a name interpretation). The sessionless
// gate (INV-queue-28) reads it: a coding persona's admission identity is the
// coder session, so a sessionless job on it is refused by name.
func (q *Queue) isCodingPersona(persona string) bool {
	r, ok := q.reg.Persona(persona)
	if !ok {
		return false
	}
	for _, c := range r.Capabilities() {
		if c == "llm.coding" {
			return true
		}
	}
	return false
}

// personaDefault reads the selected persona's configured default priority (the
// priority ladder's no-declaration row, operator ruling 2026-10-28). An unknown
// persona or an unset default reads 0 and the ladder falls back to
// DefaultPriority.
func (q *Queue) personaDefault(persona string) int {
	p, ok := q.reg.Persona(persona)
	if !ok {
		// INV-queue-3: an unknown persona declares no default; the ladder
		// falls back to DefaultPriority (3). The wire's >= 1 echo is kept at
		// the response projection, not here.
		return 0
	}
	if d := p.Priority().Default(); d >= 1 && d <= 5 {
		return d
	}
	return 0
}

// personaChain reads the persona's declared card chain through the config
// seam (INV-queue-15): Persona.CardChain() â the ordered eligible target ids
// from cards.json (local GPU cards AND remote slots), preference first. A
// single-entry chain is a single-card persona; a missing persona reads as no
// chain (the caller fail-safes to legacy dispatch).
func personaChain(reg *config.Registry, persona string) []string {
	p, ok := reg.Persona(persona)
	if !ok {
		return nil
	}
	return p.CardChain()
}

// PreparedLeaseWindow exposes the prepared-lease window for tests.
func (q *Queue) PreparedLeaseWindow() time.Duration { return preparedWindow }
