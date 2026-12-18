package queue

import (
	"log"
	"sort"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// Dispatch ordering (INV-queue-5, INV-queue-6).
//
// INV-queue-4: the lease carries the admitted priority unchanged. Ordering
// selects which queued job is dispatched next, but it does not itself promote
// or demote the carried priority: the Dispatched event carries the stored
// admitted priority. INV-queue-5 is the queue's own bounded aging, applied to
// the ordering key (a due lower-priority job climbs at most one band of
// lifetime promotion — +1 total, capped) so it is not a promotion/demotion of
// the carried value — it only reorders dispatch.
//
// INV-queue-6: the per-band wait windows W(band) have exactly one owner (the
// registry's BandWaitSecs, config queue.band_wait_secs) and one table; aging,
// the due rank, the hold gate and the drain bound all read that same table
// through the queue's one bandWaitSource. A job's wait clock on an entry
// (waitStart) is its queued_ts, or, when it is foreign there (its runtime is
// not the loaded one), the later moment the entry last switched away from its
// runtime (lostAt): after a switch the new runtime's batch gets up to W(band)
// before the losing runtime's work is due again — batches alternate, they
// never ping-pong job by job (R5).

// bandWaitSource is the single owner of the per-band wait windows
// (INV-queue-6). Dispatch ordering, the hold gate and
// the drain bound read through it. The registry implements it.
type bandWaitSource interface {
	// BandWaitSecs returns W(band) in seconds (band clamped to 1..5).
	BandWaitSecs(band int) int
}

// priorityOrderer selects and ages queued work.
type priorityOrderer struct {
	clock Clock
	bw    bandWaitSource
	store *store
	// refusalMu guards refused: the per-job refusal cooldown (INV-queue-8's
	// pacing made per-job). A job whose last offer was refused/busy waits out
	// its cooldown before selection may pick it again — meanwhile peers on
	// other chains dispatch (per-lane advance; a queued card-2 turn must never
	// freeze the Device-A lane).
	refusalMu sync.Mutex
	refused   map[string]float64
	// refusedAt records WHEN each cooldown was armed (INV-queue-6/7's stale residue rule: a due job never sits out a cooldown armed before it became due — but a FRESH refusal parks it, the operator's 2026-10-30 anti-livelock ruling).
	refusedAt map[string]float64
	// refStreak counts consecutive refusals per job (the escalating
	// leave-the-line park; cleared on accept like the cooldown).
	refStreak map[string]int
	// holdEv rate-limits dispatch_hold evidence (one line per job per 30s).
	holdEv map[string]float64
	// waits is the last pass's hold per queued job (waithold.go, the display
	// read).
	waits waitHolds
	// drain is the deploy drain (drain.go, INV-queue-24): while it stands,
	// every queued job below band 1 waits in the MaintenanceHold policy hold.
	drain drainHold
	// chainFor resolves the persona card chain (INV-queue-15) from config
	// data: the ordered eligible target ids (local cards and remote slots),
	// preference first. It drives chain-eligibility dispatch (the first FREE
	// entry runs the job) and, via slotFor, the demand ledger's chain entry
	// (INV-arbiter-12). Chain order is eligibility + preference only — never a
	// scheduling axis.
	chainFor func(Job) []string
	// cardServes reports whether a chain entry (a registry card id) can run
	// the given runtime key — serve-set membership (config.Card.ServeSet, the
	// actor gate's ONE definition). INV-queue-14's serve-set release reads it.
	cardServes func(entry, model string) bool
	// profiles is the injected named-model/profile readiness seam
	// (INV-queue-14, namedmodel.go): which registered profile is loaded on the
	// slot a job targets. An unwired seam reads unknown, so a named-model job
	// holds (fail-closed).
	profiles ProfileReadiness
	// breaker is the doomed-source circuit breaker (INV-queue-18,
	// sourcebreaker.go): its hold is enforced here exactly like the named-
	// model hold (skipped in selectNext, never refused at admission). nil
	// (tests) reads as never-held.
	breaker *sourceBreaker
	// entries is the accept-then-fail entry breaker (INV-queue-25,
	// entrybreaker.go): the walk skips a demoted (entry, runtime). nil
	// (tests) demotes nothing.
	entries *entryBreaker
	p1      *p1Turns
	// fit is INV-queue-15's context-fit gate (fit.go); nil = no gate.
	fit *fitGate

	// runtimeOn resolves the job's runtime key on one chain entry (the model
	// it will run there: its explicit named demand, else the entry's
	// `card@model` pin, else its persona's model binding; "" for a `current`
	// binding) — the runtime grouping's identity axis (INV-queue-23). nil =
	// the tier is off.
	runtimeOn func(j Job, entry string) string
	// contextOf resolves the effective context ceiling a job commits on an
	// entry (the queue's personaContext: the persona's max_context, else the
	// route's default). The P1 rotation ranks a larger ceiling above a smaller
	// one (operator 2026-12-06: "a 512k p1 is always higher prio than 256k p1").
	// nil = no ranking (every candidate reads 0, the old age-only order).
	contextOf func(j Job, entry string) int
	// kvRankOf is G6's KV-cache affinity rank (the original's locality_rank, — warm-affine: warm < parked < cold). nil = the
	// tier is off (all equal).
	// kvRanker builds the pass-scoped rank reader (one estimator per pass).
	kvRanker func() func(Job, string) int
	// residencyFor is P1's measured-residency cost seam (plan §P1; the
	// measured feed in estimator_stats.go — a FACT from the telemetry
	// ledger, never a prediction window): one entry's incumbent RESIDENCY
	// (decision O21: the warm/KV state that survives lease end) and its
	// expected re-prefill cost. It feeds the below-affinity residency tier
	// (displacement cost) and the bounded `residency_defer` policy hold.
	// nil = the tier is off (rank neutral, no hold).
	residencyFor func(entry string) ResidencyCost

	// rankMu guards the G5/G6 ranking anchors (the observed switch and the
	// canary's own activity, per chain entry).
	rankMu        sync.Mutex
	kvMemo        map[string]int     // job -> the pass's KV rank (the seam is per-pass memoized)
	loadedRuntime map[string]string  // entry -> the last observed loaded runtime
	switchedAt    map[string]float64 // entry -> when the loaded runtime changed
	// lostAt is entry -> runtime -> when the entry last switched away from
	// that runtime (unix seconds): a foreign job's wait clock starts there
	// (waitStart). In memory only: after a control restart
	// every clock starts at queued_ts.
	lostAt        map[string]map[string]float64
	canarySession map[string]string  // entry -> the canary CONVERSATION (conversationOf)
	canaryFamily  map[string]string  // entry -> the canary's family (its session_id)
	canaryAt      map[string]float64 // entry -> when that session's job was picked
	canaryPrio    map[string]int     // entry -> the canary's last accepted job's admitted priority (its band in a gap)
	turnEndAt     map[string]float64 // entry -> the canary's last TURN END (tool call finished or ESC)
	// convAccept is entry -> conversation -> its last accept there, kept
	// residencyChainIdleWindow; convLoop is entry -> conversation -> whether
	// its last turn there ended in a tool follow-up (a done terminal with
	// tool_followup; a cancelled one never). Together they are the
	// family-internal hold's "in a tool loop on the entry".
	convAccept map[string]map[string]float64
	convLoop   map[string]map[string]bool
	// Per-conversation GRACE anchors (operator 2026-12-05: "make the kv grace
	// (canary) treat each slot as its own device"). Each engine slot's occupant
	// is its own device: its grace window advances ONLY on its own accept /
	// turn-end, and a peer conversation's events never extend, erase or steal
	// it. These are keyed entry -> conversation, so two conversations of one
	// entry hold independent windows. The entry-level canary maps above remain
	// the entry's PRIMARY follow-up owner (the family hand-off's one owner of
	// the entry's window); these are the per-device grace clocks.
	convAcceptAt  map[string]map[string]float64 // entry -> conv -> its last accept (grace anchor)
	convTurnEndAt map[string]map[string]float64 // entry -> conv -> its last turn end (grace anchor)
	convPrio      map[string]map[string]int     // entry -> conv -> its last accepted priority
	// runtimeSwitchedAt is entry -> when the entry's loaded runtime ACTUALLY
	// CHANGED (prev != "" && prev != loaded). switchedAt (above) is set on the
	// FIRST observation of a runtime too (observeRank's "CHANGED or was first
	// observed"), which must NOT clear a conversation's warm-KV evidence — only
	// a real switch away from a runtime it was serving does (the addendum: "a
	// model switch clears stale affinity"). nil = no switch recorded.
	runtimeSwitchedAt map[string]float64
	// idleProfile is entry -> the loaded profile observed at the PREVIOUS
	// idle-with-work fold: the flip pause's own per-pass bookkeeping, separate
	// from observeRank's switch anchors (coderWindowLapsedLocked and the
	// warm-KV grace own those). nil = no fold yet.
	idleProfile map[string]string
	// residencyMemo is the P1 per-entry measured-residency memo (entry ->
	// incumbent cost), rebuilt from the store's CURRENT state only when the
	// store moves (residencyMemoRev); the pass's rank comparisons and holds
	// read it. Missing = unknown = neutral.
	residencyMemo map[string]ResidencyCost
	// residencyMemoRev is the store state (the jobs and telemetry revisions)
	// residencyMemo was built from. One dispatch pass used to call
	// refreshResidency twice (the decide pass's defer state at selectWalkSeam
	// and the rank's observeRank) and the estimator's projection ranked a
	// third (sortedAged -> observeRank): every call rebuilt the whole memo,
	// and the store-backed feed does three sqlite reads per chain entry
	// (residencyForEntry: telemetry-for-card, telemetry-for-session,
	// session-activity), so a busy pass ran the feed twice as often as its
	// result changed. A measured residency is a function of those revisions
	// and nothing else — the liveness the sole-P1 hold reads uses the
	// pass's now, never the memo — so a rebuild is skipped while the
	// revisions stand, and a job-row or telemetry write rebuilds fresh,
	// exactly as the old per-call rebuild did.
	residencyMemoRev residencyMemoRev
	// chainMemo is the pass's resolved chains (job id -> the chain chainFor
	// resolves for it), rebuilt only when the store's jobs revision moves: a
	// job's chain (its persona's declared card chain — invariant after the
	// registry load — or a render job's own declared cards, written once at
	// admission) is a function of the job row and nothing else. The rank
	// used to re-resolve a job's chain on every comparison term (the rank's
	// six slot terms, per side of every comparison pair — O(n^2) resolutions
	// per pass: 480 chainFor calls on a 40-queued-job pass, each a registry
	// read) and on every entry-gate and hold check; now a pass resolves each
	// queued job's chain once (refreshChainMemo, alongside the residency
	// memo's refresh) and the comparisons read the memo. The map is replaced
	// whole at a rebuild (never mutated after publish, bounded by the
	// queued set); a read takes chainMemoMu for pointer consistency only,
	// and a job not in the memo (a running job, a row admitted after the
	// memo's revision, a hand-built row, an orderer with no pass) resolves
	// fresh and is not stored. rankMu is never held across the read or the
	// rebuild (the resolution's config read must not run under the ranking
	// lock — the same rule the residency memo obeys).
	chainMemoMu      sync.Mutex
	chainMemo        map[string][]string
	chainMemoRowsRev uint64
	// switches is the switch log (switchlog.go): the metrics' record of every
	// loaded-runtime change, fed by observeRank and the accept path. nil
	// (hand-built orderers in tests) records nothing.
	switches *switchLog
	// registryEntries is every chain entry the registry declares (cards and
	// remote slots), sorted: the switch log and the metrics read them all.
	registryEntries []string
	// residencyArmed stamps each job's FIRST residency-defer arm (job ->
	// unix seconds): the P1 bound is TOTAL per job, never per-pass — the
	// cost-based hold expires at min(the protected cost, the plan's ~30s
	// bound) and never re-arms (ordering.go residencyDeferred).
	residencyArmed map[string]float64
}

// The coder's windows (the scheduling study's recommendation table rows 1-2;
// the operator's floor: same-model canary 10-15s). Each is anchored at the
// observed runtime switch or the canary's own activity (foreign sessions never extend it —). Row 3, the 30s window after which
// any cross-runtime job fell back to FIFO, is gone (operator 2026-11-11: "We
// NEVER wanna have FIFO causing ABABABAB queue processing"): outside a band-1
// coder turn nothing here is a clock (runtimeStickyRank).
const (
	// sameModelCanaryGrace is the canary's keep-ahead window. Ruling
	// 2026-11-24: 7s (supersedes rec. row 1's 12s — the operator's 10-15s
	// floor: the turn-end follow-up window is the hold that matters, and the
	// in-loop keep-ahead only needs to cover a missed tool turn without
	// parking an idle card).
	sameModelCanaryGrace = 7 * time.Second
	// turnEndGrace is the follow-up window after a TURN END — a finished tool
	// call or an ESC (operator law 2026-10-30: "pressing esc still needs to
	// keep a grace just like a finished tool call would"; "15s or so maybe 30
	// to allow for subsequent message without losing the model"). Ruling
	// 2026-11-24: 7s from the turn end (supersedes the 30s — the long hold
	// made the operator wait for the other session's handoff; 7s still keeps
	// the model warm for the continuation). For its duration the session's
	// next message ranks ahead (the canary leg). The turn end also re-anchors
	// crossModelP1Grace, the one clock left on the loaded model's side. The
	// ESC grace is exactly this: the interrupt keeps the model warm for the
	// continuation, and only the generation stops.
	turnEndGrace = 7 * time.Second
	// crossModelP1Grace is how long a band-1 coder turn for another runtime
	// waits behind the loaded runtime's band-1 work, counted from the runtime
	// switch or the last turn end (rec. row 2: KEEP 15s — above the operator
	// floor; a wrong flip wastes 30-170s). Operator 2026-11-11: "same prio
	// e.g. P1 to p1 just has a smaller grace"; "coder p1 can interrupt a
	// batch".
	crossModelP1Grace = 15 * time.Second
)

// The P1 residency-defer cost ladder (plan §P1, the one deliberate behavior
// change): how much MEASURED expected re-prefill cost justifies holding a
// foreign waiter to protect an incumbent session's residency. Every number is
// the measured audit's or the plan's own (2026-11-01,
// /tmp/opencode/audits/PLAN-kv-residency-grace.md); nothing here is a tuned
// magic constant:
//
//   - residencyCheapClassMs bounds the MEASURED cheap-resume class (0.5-1.6s
//     for a 40-759-token resume): a residency at or below it is never
//     protected — displacing it costs less than any imposed wait.
//   - residencyMulti10KMs is the plan's "multi-10K-token resident" class at
//     the measured swap cost (1.3 ms per displaced prompt token → 10K tokens
//     ≈ 13s; the measured 21-29K-token resumes ran 27-30s).
//   - residencyDeferBound is the plan's p95 fairness bound ("bounded
//     deferral so the small session's p95 wait stays ≤ ~30s"): the hard
//     expiry of the cost-based hold. It is P1's OWN window — it does not
//     read, extend or reinterpret the coder's windows above.
//
// The pump's 250ms fallback poll (core/cmd/mg3-control/wiring.go streamPoll)
// re-evaluates the expiry without an event; the hold itself enforces the cap
// on every pass regardless.
const (
	residencyCheapClassMs = 1600.0
	residencyMulti10KMs   = 13000.0
	residencyDeferBound   = 30 * time.Second
	// residencyChainIdleWindow is the sole-P1 chain's liveness gap (operator
	// rule 2026-11-01: "a SOLE p1 — it should keep its KV hot the entire
	// time", tuned 2026-11-01 from 900s: "300s is better"): the chain is LIVE
	// while its latest job activity is within this window. Measured inter-turn
	// gaps reached ~100s during tool loops and decode; 300s is mg3's own
	// P1 warm-hold grace (300s P1 vs 30s ordinary,
	// MG3_CARD_50_CHAT_HOLD_SECS). Foreign lower-priority waiters hold while
	// the chain is live; their band window caps their total defer. This is
	// a deliberate extension of P1's residency policy hold and does not touch
	// the coder's windows.
	residencyChainIdleWindow = 300 * time.Second
)

// residencyCostBand maps a measured expected re-prefill cost to the strongest
// AGED PRIORITY BAND the cost may defer — the cost's band equivalent (the
// incumbent's virtual standing). A waiter whose aged priority is STRICTLY
// stronger than the band always displaces ("displace only when the waiter's
// priority genuinely outweighs the incumbent's re-prefill cost"); a no-better
// waiter defers, bounded below. Band 6 exceeds every aged band (1-5): a cheap
// or unknown residency defers nobody.
func residencyCostBand(costMs float64) int {
	switch {
	case costMs >= residencyMulti10KMs:
		return 2 // the multi-10K class: only P1 displaces it
	case costMs > residencyCheapClassMs:
		return 3 // mid cost: P1/P2 displace it
	default:
		return 6 // the measured cheap class (or below): never protected
	}
}

// slotFor resolves the slot (card) a job targets: the first entry of its
// persona chain (config data, never a hardcoded label). It is the demand
// ledger's chain entry (INV-arbiter-12); the chain itself may target later
// entries at dispatch (INV-queue-15).
func (o *priorityOrderer) slotFor(j Job) string {
	if c := o.chainsFor(j); len(c) > 0 {
		return c[0]
	}
	return ""
}

// chainsFor is the job's chain through the pass's memo (see the chainMemo
// field's note): the resolution is a config read (a persona's declared card
// chain — invariant after the registry load — or a render job's own
// declared cards) that the rank used to re-run on every comparison term
// (its six slot terms, per side of every comparison pair — O(n^2) per pass:
// 480 resolutions on a 40-queued-job pass) and on every entry-gate and
// hold check. A pass resolves each queued job's chain once
// (refreshChainMemo) and the comparisons read the memo; a job not in the
// memo (a running job, a row admitted after the memo's revision, a
// hand-built row, a nil-chainFor tier) resolves fresh.
func (o *priorityOrderer) chainsFor(j Job) []string {
	if o.chainFor == nil {
		return nil
	}
	o.chainMemoMu.Lock()
	c, ok := o.chainMemo[j.JobID]
	o.chainMemoMu.Unlock()
	if ok {
		return c
	}
	return o.chainFor(j)
}

// refreshChainMemo rebuilds the pass's chain memo (see the chainMemo
// field's note) when the store's jobs revision moved since it was built.
// The rebuild runs with no lock held (the resolution's config read must
// not run under the ranking lock); only the map-pointer swap takes
// chainMemoMu. Callers hold no lock.
func (o *priorityOrderer) refreshChainMemo() {
	if o.store == nil || o.chainFor == nil {
		return
	}
	key := o.store.rowsRev.Load()
	o.chainMemoMu.Lock()
	if o.chainMemo != nil && o.chainMemoRowsRev == key {
		o.chainMemoMu.Unlock()
		return // the store did not move: the memo's contents still hold
	}
	o.chainMemoMu.Unlock()
	// The memo is built from rows read for it and stamped with the revision
	// those rows are at least as new as, never from the caller's earlier
	// read under a later revision. An unreadable store keeps the old memo
	// and its old stamp: the next pass rebuilds.
	rows, rev, err := o.store.listQueuedAt()
	if err != nil {
		return
	}
	m := map[string][]string{}
	for i := range rows {
		if rows[i].Status != StatusQueued {
			continue
		}
		m[rows[i].JobID] = o.chainFor(rows[i])
	}
	o.chainMemoMu.Lock()
	o.chainMemo = m
	o.chainMemoRowsRev = rev
	o.chainMemoMu.Unlock()
}

// runtimeFor is the job's runtime on its slot (its first chain entry), the
// rank's identity; "" when the tier is off or the job runs whatever is loaded.
func (o *priorityOrderer) runtimeFor(j Job) string {
	if o.runtimeOn == nil {
		return ""
	}
	return o.runtimeOn(j, o.slotFor(j))
}

// newOrderer builds an orderer. The band wait windows come from the same
// source the hold gate reads (INV-queue-5/6, bw); the
// chain resolver (INV-queue-15) is read-only config, injected so the orderer
// never owns the registry; profiles is the named-model/profile readiness seam
// (INV-queue-14), nil-safe; breaker is the doomed-source state (INV-queue-18),
// nil-safe; kvRankOf is G6's KV-class seam (nil = off); residencyFor is P1's
// measured-residency cost seam (estimator_stats.go's measured feed; nil =
// off), consumed only by the below-affinity residency tier and the bounded
// residency_defer hold.
func newOrderer(cl Clock, bw bandWaitSource, st *store, chainFor func(Job) []string, cardServes func(entry, model string) bool, profiles ProfileReadiness, breaker *sourceBreaker, runtimeOn func(j Job, entry string) string, kvRanker func() func(Job, string) int, residencyFor func(string) ResidencyCost) *priorityOrderer {
	if profiles == nil {
		profiles = nilProfileReadiness{}
	}
	return &priorityOrderer{clock: cl, bw: bw, store: st, chainFor: chainFor, cardServes: cardServes, profiles: profiles, breaker: breaker, runtimeOn: runtimeOn, kvRanker: kvRanker, residencyFor: residencyFor}
}

// setContextOf injects the P1 context-ceiling ranker (the queue's
// personaContext). It is a setter, not a constructor argument: the orderer is
// built before the queue's closures exist, and a nil ranker leaves the P1
// rotation on its age-only order (every candidate reads 0).
func (o *priorityOrderer) setContextOf(fn func(j Job, entry string) int) {
	o.contextOf = fn
}

// foreignLocked reports the job's runtime on entry and whether the job is
// FOREIGN there: its runtime is non-empty, the entry's loaded
// runtime is non-empty and they differ. P1 is never foreign (its clock is
// always queued_ts, R3). rankMu must be held.
func (o *priorityOrderer) foreignLocked(j Job, entry string) (rt string, foreign bool) {
	if o.runtimeOn != nil {
		rt = o.runtimeOn(j, entry)
	}
	loaded := o.loadedRuntime[entry]
	return rt, j.Priority != 1 && rt != "" && loaded != "" && rt != loaded
}

// waitStartLocked is the job's wait clock anchor on entry: 0
// for a row with no queued timestamp (it cannot prove its wait), queued_ts
// when the job is not foreign there, else the later of queued_ts and the
// moment the entry last switched away from the job's runtime. rankMu must be
// held.
func (o *priorityOrderer) waitStartLocked(j Job, entry string) float64 {
	if j.QueuedAt <= 0 {
		return 0
	}
	rt, foreign := o.foreignLocked(j, entry)
	if !foreign {
		return j.QueuedAt
	}
	return max(j.QueuedAt, o.lostAt[entry][rt])
}

// dueLocked reports whether the job has waited its band's window on entry:
// now − waitStart ≥ W(band). A job that cannot prove its
// wait is never due. rankMu must be held. P0 is NEVER due (INV-queue-3 as
// amended 2026-12-14): a zero window would make every P0 "due" by arithmetic;
// P0 dispatches at once, it never needs the due path.
func (o *priorityOrderer) dueLocked(j Job, entry string, now float64) bool {
	if j.Priority == 0 {
		return false
	}
	ws := o.waitStartLocked(j, entry)
	return ws > 0 && now-ws >= float64(o.bw.BandWaitSecs(j.Priority))
}

// due is dueLocked taking rankMu.
func (o *priorityOrderer) due(j Job, entry string, now float64) bool {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	return o.dueLocked(j, entry, now)
}

// ageOnLocked is the job's aged priority on entry (INV-queue-5, R4a): P1
// never ages (aging must never mint P1) and P0 never ages (INV-queue-3 as
// amended 2026-12-14: the root lane's band is already the strongest — "never
// ages into 0 or 1" reads P0/P1 never age); a job due on the entry climbs one
// band, floor P2 (+1 total, capped); every other job keeps its band. rankMu
// must be held.
func (o *priorityOrderer) ageOnLocked(j Job, entry string, now float64) int {
	if j.Priority == 0 {
		return 0
	}
	if j.Priority == 1 {
		return 1
	}
	if o.dueLocked(j, entry, now) {
		return max(2, j.Priority-1)
	}
	return j.Priority
}

// ageOn is ageOnLocked taking rankMu.
func (o *priorityOrderer) ageOn(j Job, entry string, now float64) int {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	return o.ageOnLocked(j, entry, now)
}

// age is the job's aged priority on its slot (its first chain entry, the
// rank's entry).
func (o *priorityOrderer) age(j Job, now float64) int {
	return o.ageOn(j, o.slotFor(j), now)
}

// isDue reports whether the job is due on its slot now (R4b): the fact every
// starvation reader keys on (the refusal cooldown's stale-residue rule, the
// dispatch_hold evidence, the fallback gate and the elastic band, the offer's
// `starved` flag).
func (o *priorityOrderer) isDue(j Job) bool {
	return o.due(j, o.slotFor(j), float64(o.clock.Now().Unix()))
}

// dueReleases reports whether the job's window releases a policy hold on
// entry whose holder stands at band holder (operator
// 2026-11-14: "a starved job takes a card at the holder's job boundary only
// at the same priority, and without back and forth"; if weaker automated jobs
// still starve, "the priorities change instead"). The job must be due on the
// entry AND its aged band no weaker than the holder's: a weaker job stays
// held while the stronger hold is live and goes when that hold ends by its
// own rule. Live 2026-11-17 12:18:10: a starved P4 for card-a-q6 took the card-1
// at the ESC of the operator's live P1 chain. holder <= 0 is an unknown band
// (the residency feed's unknown priority): the window releases as before.
func (o *priorityOrderer) dueReleases(j Job, entry string, holder int, now float64) bool {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	if !o.dueLocked(j, entry, now) {
		return false
	}
	return holder <= 0 || o.ageOnLocked(j, entry, now) <= holder
}

// holdEvidenceDue rate-limits the typed hold evidence to one line per job per
// 30s (the silent-dispatch class's durable observability).
func (o *priorityOrderer) holdEvidenceDue(jobID string) bool {
	o.refusalMu.Lock()
	defer o.refusalMu.Unlock()
	if o.holdEv == nil {
		o.holdEv = map[string]float64{}
	}
	now := float64(o.clock.Now().Unix())
	if at, ok := o.holdEv[jobID]; ok && now-at < 30 {
		return false
	}
	o.holdEv[jobID] = now
	return true
}

// noteRefused records the per-job refusal cooldown (INV-queue-8 pacing made
// per-job): selection skips the job until `until` (unix seconds).
func (o *priorityOrderer) noteRefused(jobID string, until float64) {
	o.refusalMu.Lock()
	defer o.refusalMu.Unlock()
	if o.refused == nil {
		o.refused = map[string]float64{}
		o.refusedAt = map[string]float64{}
		o.refStreak = map[string]int{}
	}
	if u, ok := o.refused[jobID]; !ok || until > u {
		o.refused[jobID] = until
		o.refusedAt[jobID] = float64(o.clock.Now().Unix())
	}
}

// refusalParkStartSecs / refusalParkCapSecs are the ORIGINAL reservation
// backoff, ported verbatim: a single bounded per-job
// exponential — the first refusal costs 0.25s, each consecutive refusal
// doubles to the 5s cap, and progress resets it. The original's own words:
// "a single refusal must not slow a loop that will make progress on its next
// attempt" and "while fully backed off a loop makes at most one attempt per
// cap seconds".
const (
	refusalParkStartSecs = 0.25
	refusalParkCapSecs   = 5.0
)

// refusalPark renders ONE refused job's leave-the-line park: the original
// system's reservation backoff verbatim: start at 0.25s, double per consecutive refusal,
// cap at 5s, reset on progress (clearRefused). "A single refusal must not
// slow a loop that will make progress on its next attempt; while fully
// backed off a loop makes at most one attempt per cap seconds."
func (o *priorityOrderer) refusalPark(j Job) float64 {
	o.refusalMu.Lock()
	defer o.refusalMu.Unlock()
	if o.refStreak == nil {
		o.refStreak = map[string]int{}
	}
	n := o.refStreak[j.JobID]
	o.refStreak[j.JobID] = n + 1
	park := refusalParkStartSecs
	for i := 0; i < n && park < refusalParkCapSecs; i++ {
		park *= 2
	}
	if park > refusalParkCapSecs {
		park = refusalParkCapSecs
	}
	return park
}

// pruneRefusals drops the pacing and evidence stamps of jobs that left the
// queue without an accept (cancelled, failed or expired while waiting), so
// the maps stay bounded by the queue's depth, as the residency arm stamps
// are (residencyDefers). Nothing is scanned while every map fits the depth.
func (o *priorityOrderer) pruneRefusals(queued []Job) {
	o.refusalMu.Lock()
	defer o.refusalMu.Unlock()
	if len(o.refused) <= len(queued) && len(o.refStreak) <= len(queued) && len(o.holdEv) <= len(queued) {
		return
	}
	live := make(map[string]bool, len(queued))
	for i := range queued {
		live[queued[i].JobID] = true
	}
	for id := range o.refused {
		if !live[id] {
			delete(o.refused, id)
			delete(o.refusedAt, id)
		}
	}
	for id := range o.refStreak {
		if !live[id] {
			delete(o.refStreak, id)
		}
	}
	for id := range o.holdEv {
		if !live[id] {
			delete(o.holdEv, id)
		}
	}
}

// clearRefused drops a job's refusal cooldown on progress (INV-queue-8:
// backoff resets on progress).
func (o *priorityOrderer) clearRefused(jobID string) {
	o.refusalMu.Lock()
	defer o.refusalMu.Unlock()
	delete(o.refused, jobID)
	delete(o.refusedAt, jobID)
	delete(o.refStreak, jobID)
}

// refusalHeld reports whether the job is inside its refusal cooldown, clearing
// the entry once it lapses (the job becomes selectable again).
func (o *priorityOrderer) refusalHeld(j Job, now float64) bool {
	// INV-queue-6/7 + the operator's 2026-10-30 anti-livelock ruling
	// (: "A refused job must leave the selection line so other jobs and the other lane keep flowing; a fast hint here re-eligibilizes the top-priority loser and it monopolizes the claim loop (livelock observed 00:32-00:35)"). Two rules, one seam:
	//
	//   - BEFORE the job is due the cooldown holds as designed (INV-queue-8
	//     pacing): a refused job cools and peers dispatch.
	// - ONCE DUE (its band's window) the job never sits out
	//     STALE residue (a cooldown armed before it became due — the
	//     2026-10-30 exponential-bounce class:
	//     3-hour-old P2/P3s behind max-kept cooldowns with both GPUs idle),
	//     but a FRESH refusal still parks it for the paced window. Without
	//     the fresh park a past-bound loser re-competes EVERY pass, wins
	//     every global pick and starves every other lane indefinitely (live
	//     2026-10-31: one 6704s-old unplaceable job won 132/132 picks while
	//     a fresh P1 got zero offers in 20 minutes).
	// The lapse is read and cleared in one hold: cleared in a second one, it
	// could delete a fresh cooldown another lane's offer armed in between.
	o.refusalMu.Lock()
	until, ok := o.refused[j.JobID]
	armedAt := o.refusedAt[j.JobID]
	if ok && now >= until {
		delete(o.refused, j.JobID)
		delete(o.refusedAt, j.JobID)
		ok = false
	}
	o.refusalMu.Unlock()
	if !ok {
		return false
	}
	// Stale residue rule: a cooldown armed BEFORE the job became due is the
	// exponential-bounce residue — it never holds a due job.
	entry := o.slotFor(j)
	o.rankMu.Lock()
	stale := o.dueLocked(j, entry, now) &&
		armedAt < o.waitStartLocked(j, entry)+float64(o.bw.BandWaitSecs(j.Priority))
	o.rankMu.Unlock()
	return !stale
}

// selectNext returns the job the queue should dispatch next, or nil when
// nothing is dispatchable (empty queue, or every queued job is held). Inside
// a band the loaded runtime's work goes first; oldest-queued-first decides
// only among work for the same runtime (preferredOver).
//
// eligible reports whether the job may dispatch to the chain entry NOW: chain
// availability (the seam's EntryFree) AND the INV-queue-19 fallback gate (a
// sub-P1 job never takes an entry busy executing or carrying queued P1
// demand). It may be nil (a seam that answers no availability: the chain
// filter is off and dispatch is the legacy single offer). A job with no
// ELIGIBLE entry in its declared chain cannot dispatch now: it is skipped
// like a held job — never failed, never terminally held, never dispatched
// outside its chain — so it never head-of-line-blocks a peer, and it becomes
// dispatchable the moment any chain entry frees. Chain eligibility filters
// WHO may dispatch now; it never enters the rank key.
func (o *priorityOrderer) selectNext(eligible func(j Job, entry string) bool) *Job {
	j, _, _ := o.selectWalk(eligible, nil)
	return o.selectFull(j)
}

// passView is what one selection pass saw, for the idle-with-work tracker at
// the end of the pass (idlework.go): the queued rows it ranked, the jobs in a
// correctness hold, and the hold it kept each waiting job in.
type passView struct {
	queued      []Job
	correctness map[string]bool
	waits       map[string]WaitHold
	// unfit are the jobs the pass proved fit no entry of their chain
	// (INV-queue-15's fit clause, fit.go): Dispatch fails them.
	unfit []unfitJob
}

// selectWalk is selectNext that also returns the pass's walk predicate: the
// caller's eligibility narrowed by the pass's entry gate (entrygate.go), the
// one predicate both the selection and the chain walk that offers the pick
// must read. nil when eligible is nil (no chain walk). The pick is the scan
// row (no payload): Dispatch fetches the full row once it holds the job's
// claim (offerPick), so the status it offers on is never a pre-claim read.
// cause names an entry's hold for the pass's record of why each job waits
// (waithold.go); nil names none. The pass's view is returned for the
// idle-with-work tracker.
func (o *priorityOrderer) selectWalk(eligible func(j Job, entry string) bool, cause func(entry string, priority int) string) (*Job, func(j Job, entry string) bool, passView) {
	return o.selectWalkSeam(eligible, cause, nil, renderSeam{}, nil, nil, nil)
}

// selectWalkSeam is selectWalk with the pass's render channel (render.go's
// renderSeam): without one every render job waits, held executor_absent
// ; with one a render job whose cards are all unavailable is
// named by the channel's cause. detail names the hold's substance in words
// beside the cause (2026-12-10, FINDINGS-card-a-flip-wedge); nil names none.
// kept is the fallback gate's reason for each job the caller's eligibility kept
// off an entry that was free for it (fallbackgate.go admit); nil names none.
// facts names the capacity gate's scalar refusal facts per job (queue.go
// capacityFacts): the hold record and the dispatch_hold evidence line carry
// them, so a capacity refusal shows WHAT was on the entry at that second
// (operator 2026-12-07). nil names none.
func (o *priorityOrderer) selectWalkSeam(eligible func(j Job, entry string) bool, cause func(entry string, priority int) string, detail func(entry string, priority int) string, rs renderSeam, kept map[string]HoldReason, capacityRoom func(j Job, entry string) bool, facts func(jobID string) string) (*Job, func(j Job, entry string) bool, passView) {
	rows, err := o.store.listQueued()
	if err != nil {
		return nil, eligible, passView{}
	}
	now := float64(o.clock.Now().Unix())

	var queued []Job
	for i := range rows {
		if rows[i].Status == StatusQueued {
			queued = append(queued, rows[i])
		}
	}
	o.pruneRefusals(queued)
	// P0 rework mechanism 3 (lane-b F4): one pass's bounded-defer state, the
	// live canary window of every entry (the walk's gate reads it per entry).
	defers := o.canaryDefers(now, queued)
	// P1 (plan §P1): one pass's measured-residency state (rebuilt when the
	// store moved since the memo was built — the decide path must observe the
	// current store, never a stale cost; the revision gate, D18) and the
	// per-job bounded residency_defer predicate below.
	resDefs := o.residencyDefers(queued)
	walk := eligible
	var gate *entryGate
	if eligible != nil {
		gate = o.newEntryGate(queued, now, eligible, capacityRoom)
		gate.canary = defers
		gate.residency = resDefs
		gate.planP1(queued, eligible)
		gate.planP1Render(queued, eligible)
		// INV-queue-25: a demoted (entry, runtime) reads not eligible, like
		// a busy entry — the job takes its next chain entry or waits.
		walk = func(j Job, entry string) bool {
			return eligible(j, entry) && !o.entryDemoted(j, entry) && !gate.deferred(j, entry)
		}
	}
	held := map[string]bool{}
	waits := map[string]WaitHold{}
	correctness := map[string]bool{}
	var unfit []unfitJob
	defer func() { o.waits.set(waits) }()
	for _, j := range queued {
		// INV-queue-15's fit clause (fit.go): a job that fits no entry of its
		// chain at any context it could be served at can never run — it is
		// failed by the caller, never left waiting.
		if gate != nil {
			if u, never := o.neverFits(j); never {
				held[j.JobID] = true
				unfit = append(unfit, u)
				continue
			}
		}
		// INV-queue-15: a job whose whole chain is busy cannot dispatch now;
		// the base selection skips it (no head-of-line blocking). The entry
		// test carries the INV-queue-19 fallback gate and the pass's entry
		// gate; a job the entry gate alone keeps off every free entry is
		// named by the gate's reason.
		chainOK := o.chainDispatchable(j, walk)
		// a render job reaches no entry without the render
		// channel (and never through the legacy single offer).
		absent := j.IsRender() && (!rs.ok || walk == nil)
		if absent {
			chainOK = false
		}
		var gated, laned HoldReason
		if !chainOK {
			held[j.JobID] = true
			if gate != nil && o.chainDispatchable(j, eligible) {
				gated = gate.why[j.JobID]
			} else {
				// No entry passed the caller's own test: the fallback gate's
				// reason, when it kept the job off one that was free for it.
				laned = kept[j.JobID]
			}
		}
		// INV-queue-25's hold made visible:
		// the demotion gate lives INSIDE the walk closure, so the gate's why
		// never knows about it and a job whose whole chain is demoted read an
		// empty hold. When the job could not dispatch AND every entry it
		// could take is demoted for its runtime, name the breaker hold with
		// the release condition beside it — the row reads WHY it waits.
		breakerHeld := !chainOK && !j.IsRender() && o.chainAllDemoted(j, eligible)
		// INV-queue-14: a job that names a model waits for exactly its
		// registered profile (correctness hold named_model_not_loaded) — never
		// dispatched-then-failed at preflight. The base selection skips it
		// without reordering peers.
		named := o.namedModelHeld(j)
		if named {
			held[j.JobID] = true
		}
		// INV-queue-18: a job whose submitter source is tripped waits in the
		// source_budget_exhausted correctness hold until explicit release or
		// the cooldown lapses — skipped here, never refused at admission.
		brk := o.breaker != nil && o.breaker.held(j, o.clock.Now())
		if brk {
			held[j.JobID] = true
		}
		// The two correctness holds (INV-queue-7): a job in one is not
		// eligible work for the idle-with-work tracker (INV-queue-27).
		if named || brk {
			correctness[j.JobID] = true
		}
		// INV-queue-8 per-job refusal cooldown: a recently refused/busy offer
		// backs off instead of being re-picked every pass (the churn that
		// head-of-line starved every other lane behind it). The LIVE CANARY's
		// own queued work is exempt (lane-b F4): one boundary busy-ack must
		// never park the continuation.
		coolOK := o.refusalHeld(j, now) && !o.liveCanaryOwn(j, now)
		if coolOK {
			held[j.JobID] = true
		}
		// INV-queue-7 policy hold (P0 rework mechanism 3, lane-b F4;
		// 2026-11-17 the turn gap): while an entry's canary window is live, a
		// job of ANOTHER session of no-better aged priority waits, whether or
		// not the canary's follow-up is queued yet. With a chain walk the
		// gate skips the held entry and the job may take another one of its
		// chain; without one (or with no chain) it reads its own slot.
		// Bounded: the hold dies with the window (≤30s per turn end), and it
		// releases immediately for a strictly stronger aged priority or a
		// due job (INV-queue-6/7).
		deferOK := gated == CanaryFollowupDeferred
		if gate == nil || len(o.chainsFor(j)) == 0 {
			deferOK = o.canaryFollowupHeld(j, o.slotFor(j), now, defers)
		}
		if deferOK {
			held[j.JobID] = true
		}
		// INV-queue-7 policy hold (P1, plan §P1 — `residency_deferred`): a
		// FOREIGN waiter does not displace a measurable multi-10K-token
		// incumbent residency for its own cheap dispatch; it defers (bounded
		// — see residencyDeferred) unless its priority/age genuinely
		// outweighs the incumbent's expected re-prefill cost.
		// With a chain walk the hold is the incumbent's entry in the walk's
		// gate (entrygate.go), so the job may take another free entry.
		resOK := gated == ResidencyDeferred
		if gate == nil || len(o.chainsFor(j)) == 0 {
			// The non-seam path: no capacity predicate is threaded here (the
			// production Dispatch always builds the gate with one), so the
			// same-model bypass never fires — fail closed.
			resOK = o.residencyDeferred(j, now, resDefs, walk, false)
		}
		if resOK {
			held[j.JobID] = true
		}
		// INV-queue-24 the deploy drain (drain.go): below band 1 nothing new
		// starts while a drain stands, so a deploy gets its gap.
		drained := o.drained(j, o.clock.Now())
		if drained {
			held[j.JobID] = true
		}
		// TYPED HOLD EVIDENCE (2026-10-30, the silent-dispatch class): every
		// hold reason is named, rate-limited to one line per job per 30s.
		// The walk used to skip held jobs with no trace and the operator saw
		// only "idle GPUs with work queued".
		if !held[j.JobID] {
			continue
		}
		// The pass's one hold per job, for the display read (waithold.go):
		// correctness holds first, then the policy holds, then the entry
		// holds that keep the job's whole chain.
		var w WaitHold
		switch {
		case named:
			w.Reason = string(NamedModelHold)
		case brk:
			w.Reason = string(SourceBudgetExhausted)
		case drained:
			w.Reason = string(MaintenanceHold)
		case gated != "":
			w.Reason = string(gated)
		case laned != "":
			w.Reason = string(laned)
		case deferOK:
			w.Reason = string(CanaryFollowupDeferred)
		case resOK:
			w.Reason = string(ResidencyDeferred)
		case coolOK:
			w.Reason = CooldownHeld
		case absent:
			w.Reason = ExecutorAbsent
		case !chainOK && j.IsRender():
			w = o.chainHold(j, rs.causeFor(j), rs.detailFor(j))
		case breakerHeld:
			// INV-queue-25's demotion made visible: the hold names the
			// demoted entry, the runtime and the release condition (the
			// notice's own vocabulary: served terminal or hold lapse).
			w.Reason = string(EntryBreakerHeld)
			w.Detail = o.breakerHoldDetail(j)
		case !chainOK:
			w = o.chainHold(j, cause, detail)
		}
		if w.Reason != "" {
			if facts != nil {
				w.Facts = facts(j.JobID)
			}
			waits[j.JobID] = w
		}
		if o.holdEvidenceDue(j.JobID) {
			f := ""
			if facts != nil {
				f = facts(j.JobID)
			}
			log.Printf("dispatch_hold job=%s persona=%s priority=%d chain_ok=%v named_held=%v breaker_held=%v cooldown_held=%v canary_deferred=%v residency_deferred=%v runtime_group_deferred=%v context_fit_deferred=%v p1_demand_deferred=%v elastic_deferred=%v drained=%v due=%v reason=%s facts=%s",
				j.JobID, j.Persona, j.Priority, chainOK, named, brk, coolOK, deferOK, resOK, gated == RuntimeGroupDeferred, gated == ContextFitDeferred, laned == P1DemandDeferred, laned == ElasticDeferred, drained, o.isDue(j), w.Reason, f)
		}
	}
	return o.selectBase(rows, now, held), walk, passView{queued: queued, correctness: correctness, waits: waits, unfit: unfit}
}

// selectFull fetches the picked job's FULL row (the blobs — the offer's
// payload rides wire.Dispatched): one small read per pick, never per scan
// (scanColumns rows carry no payload). A row that vanished between scan and
// fetch picks nothing this pass (a phantom pick with a nil payload would
// dispatch a payload-less job) — the next pass re-picks.
func (o *priorityOrderer) selectFull(picked *Job) *Job {
	if picked == nil {
		return nil
	}
	full, ok, err := o.store.findByID(picked.JobID)
	if err != nil || !ok {
		return nil
	}
	return &full
}

// chainDispatchable reports whether the job has a dispatchable chain entry
// (INV-queue-15): at least one entry of its declared chain reads eligible, so
// the first eligible entry in chain order is its run target. An empty chain
// (config gap) or a nil eligibility answer (plain CardAdmit seam) reads as
// unconstrained — legacy single-offer dispatch: a config gap must never hold a
// job forever.
func (o *priorityOrderer) chainDispatchable(j Job, eligible func(j Job, entry string) bool) bool {
	if eligible == nil {
		return true
	}
	entries := o.chainsFor(j)
	if len(entries) == 0 {
		return true
	}
	for _, e := range entries {
		if eligible(j, e) {
			return true
		}
	}
	return false
}

// selectBase returns the most-urgent queued job not in held (INV-queue-14
// named-model holds and INV-queue-15 chain-blocked jobs are folded into held).
// The comparison chain is preferredOver's (INV-queue-23):
//
//	aged band (INV-queue-5) → due rank (INV-queue-6: a job that has waited
//	its band's window outranks same-band peers) → foreign-due rank (a due
//	job for another runtime goes before the loaded runtime's work) → KV
//	class → canary keep-ahead → the loaded runtime's work → displacement
//	cost → queued time (FIFO) → seq (admission order)
//
// and nothing else: pure priority (§5b) — the job_class/Purpose label and the
// chain order are routing + display / eligibility + preference only and never
// a term in this chain. The due term is the ordering half of INV-queue-6
// ("dispatch ordering and the hold gate read that same table" — the hold
// gate's half is holds.go): an item whose wait cannot be proven (missing
// queued_ts) is never due.
func (o *priorityOrderer) selectBase(rows []Job, now float64, held map[string]bool) *Job {
	// G5/G6's ranking anchors refresh once per pass: a loaded-runtime change
	// is the switch (crossModelP1Grace's anchor), and the pick below records
	// the canary's own activity.
	o.observeRank(rows, now)
	var best *Job
	for i := range rows {
		j := rows[i]
		if j.Status != StatusQueued || held[j.JobID] {
			continue
		}
		if best == nil || o.preferredOver(j, *best, now) {
			best = &rows[i]
		}
	}
	return best
}

// preferredOver reports whether a dispatches before b under the selectBase
// comparison chain (aged band → due rank → foreign-due rank → the G6/G5
// ranking tiers (the original's locality → affinity → runtime order) → FIFO →
// seq).
// The final tiebreak is the ADMISSION SEQUENCE (Job.Seq, the store rowid) —
// deterministic FIFO for same-second rows. The job id is NOT a tiebreak: a
// uid-derived hash is a coin flip and a contested pick must never be decided
// by one (2026-11-01 P0: the lost-follow-up row pair fell through to exactly
// that flip).
func (o *priorityOrderer) preferredOver(a, b Job, now float64) bool {
	return o.preferredOverWithRuntime(a, b, now, func(j Job) int { return o.runtimeStickyRank(j, now) })
}

// The handoff supplies the entry's last actual runtime in place of the
// dispatch pass's cached first-entry runtime. All other terms are shared.
func (o *priorityOrderer) preferredOverWithRuntime(a, b Job, now float64, runtimeRank func(Job) int) bool {
	pa := o.age(a, now)
	pb := o.age(b, now)
	if pa != pb {
		return pa < pb
	}
	// P1 LLM always beats Persona-A (operator 2026-11-25): at an
	// aged band of 1 every LLM job goes before a render job; below P1 the
	// kind never matters.
	if ra, rb := o.renderP1Rank(a, now), o.renderP1Rank(b, now); ra != rb {
		return ra < rb
	}
	if sa, sb := o.dueRank(a, now), o.dueRank(b, now); sa != sb {
		return sa < sb
	}
	// A job that has waited its window for another runtime takes the card
	// at the next boundary even against a warm KV or a live canary of its
	// own band (; P1 is never foreign, so P1 rules are
	// untouched).
	if fa, fb := o.foreignDueRank(a, now), o.foreignDueRank(b, now); fa != fb {
		return fa < fb
	}
	// G6's KV-class tiebreak (the original's locality_rank slot): the warm
	// cache ranks first (warm-affine; the class is always inferred — U1).
	if ka, kb := o.kvRank(a), o.kvRank(b); ka != kb {
		return ka < kb
	}
	// The canary keep-ahead window (the original's affinity_rank slot).
	if ra, rb := o.canaryRank(a, now), o.canaryRank(b, now); ra != rb {
		return ra < rb
	}
	// The loaded runtime's work goes first (INV-queue-23; the original's
	// runtime_rank slot): FIFO below decides only among work for the same
	// runtime.
	if ta, tb := runtimeRank(a), runtimeRank(b); ta != tb {
		return ta < tb
	}
	// P1's residency displacement tier (plan §P1 — below affinity, so it can
	// never beat a live grace/canary window and never reorders aged
	// priority): prefer the pick that DESTROYS the cheaper measured
	// residency. Dispatching the incumbent session's own job destroys
	// nothing (it restores its own KV): cost 0. A foreign pick displaces the
	// incumbent's residency at its expected re-prefill cost, so cheap
	// destruction goes first — a multi-10K-token resident's slot is left
	// intact while the 200-token context's slot churns (the measured
	// 27s-vs-1.4s asymmetry). Unknown cost reads 0 (fail open: an unmeasured
	// pick never ranks late).
	if da, db := o.displacementCostMs(a), o.displacementCostMs(b); da != db {
		return da < db
	}
	if a.QueuedAt != b.QueuedAt {
		return a.QueuedAt < b.QueuedAt
	}
	// Same-second tie: admission sequence (seq FIFO). Unsequenced rows
	// (hand-built test rows never scanned from the store) tie and the caller's
	// stable iteration order decides — never a job-id coin flip.
	return a.Seq < b.Seq
}

// initRankMapsLocked lazily creates each ranking-anchor map exactly once. It
// NEVER re-creates a populated map: the canary/grace anchors are written by
// recordAccept/recordTurnEnd — possibly before the first dispatch pass — and
// the first observeRank must not wipe them (2026-11-01 P0 forensic: the lazy
// init here used to re-create the canary maps wholesale on the first pass,
// destroying a live turn-end grace before it could win a contested pick).
// rankMu must be held (or the caller must be single-threaded at construction).
func (o *priorityOrderer) initRankMapsLocked() {
	if o.loadedRuntime == nil {
		o.loadedRuntime = map[string]string{}
	}
	if o.switchedAt == nil {
		o.switchedAt = map[string]float64{}
	}
	if o.lostAt == nil {
		o.lostAt = map[string]map[string]float64{}
	}
	if o.canarySession == nil {
		o.canarySession = map[string]string{}
	}
	if o.canaryAt == nil {
		o.canaryAt = map[string]float64{}
	}
	if o.canaryPrio == nil {
		o.canaryPrio = map[string]int{}
	}
	if o.canaryFamily == nil {
		o.canaryFamily = map[string]string{}
	}
	if o.convAccept == nil {
		o.convAccept = map[string]map[string]float64{}
	}
	if o.convLoop == nil {
		o.convLoop = map[string]map[string]bool{}
	}
	if o.turnEndAt == nil {
		o.turnEndAt = map[string]float64{}
	}
	if o.convAcceptAt == nil {
		o.convAcceptAt = map[string]map[string]float64{}
	}
	if o.convTurnEndAt == nil {
		o.convTurnEndAt = map[string]map[string]float64{}
	}
	if o.convPrio == nil {
		o.convPrio = map[string]map[string]int{}
	}
	if o.runtimeSwitchedAt == nil {
		o.runtimeSwitchedAt = map[string]float64{}
	}
	if o.residencyArmed == nil {
		o.residencyArmed = map[string]float64{}
	}
}

// observeRank records the G5/G6 anchors once per dispatch pass: a change in a
// chain entry's loaded runtime is the runtime SWITCH (crossModelP1Grace's
// anchor, and the losing runtime's lostAt — its jobs' wait clock restarts
// there); the canary's own activity is recorded at its accept
// (recordAccept).
func (o *priorityOrderer) observeRank(rows []Job, now float64) {
	if o.profiles == nil {
		return
	}
	// The residency snapshot runs BEFORE rankMu (2026-11-02 deadlock fix —
	// see refreshResidency): store I/O never under the ranking lock.
	o.refreshResidency()
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	o.initRankMapsLocked()
	o.kvMemo = map[string]int{}
	var kvRank func(Job, string) int
	if o.kvRanker != nil {
		kvRank = o.kvRanker()
	}
	seen := map[string]bool{}
	for i := range rows {
		if rows[i].Status != StatusQueued {
			continue
		}
		if kvRank != nil {
			o.kvMemo[rows[i].JobID] = kvRank(rows[i], o.slotFor(rows[i]))
		}
		// Each entry of the chain is read for itself (INV-queue-23): the
		// first entry is the rank's slot, a later one the entry a job falls
		// through to. An entry that reports nothing reads nothing loaded,
		// never another entry's runtime (live 2026-11-11 18:41-18:46: an
		// empty card-2 read device-b's `card-b-q4` through the chain resolution).
		for _, entry := range o.chainsFor(rows[i]) {
			if entry == "" || seen[entry] {
				continue
			}
			seen[entry] = true
			loaded := o.profiles.EntryProfile(entry)
			prev, ok := o.loadedRuntime[entry]
			if ok && prev == loaded {
				continue
			}
			// The loaded runtime CHANGED (or was first observed): the
			// switch anchor is this moment — crossModelP1Grace starts here.
			// Foreign activity never moves it. The
			// runtime it changed away from lost the entry now (R3).
			if prev != "" {
				if o.lostAt[entry] == nil {
					o.lostAt[entry] = map[string]float64{}
				}
				o.lostAt[entry][prev] = now
			}
			// A REAL switch (changing away from a runtime the entry was
			// actually serving) clears the per-conversation warm-KV evidence:
			// the addendum's "a model switch clears stale affinity". The FIRST
			// observation of a runtime (prev == "") is NOT a switch — it must
			// not wipe a conversation's live grace (observeRank's switchedAt is
			// set on first observation too, which the per-device gate must not
			// read).
			if prev != "" && prev != loaded {
				if o.runtimeSwitchedAt == nil {
					o.runtimeSwitchedAt = map[string]float64{}
				}
				o.runtimeSwitchedAt[entry] = now
			}
			o.loadedRuntime[entry] = loaded
			o.switchedAt[entry] = now
		}
	}
	// The switch log (switchlog.go) reads every entry the
	// queue knows once per pass, whether or not work is queued for it, so a
	// switch is timed when it happens, not when work next names the entry.
	// It is evidence only: nothing above reads it.
	if o.switches != nil {
		for _, entry := range o.registryEntries {
			seen[entry] = true
		}
		for entry := range seen {
			o.switches.observe(entry, o.profiles.EntryProfile(entry), now)
		}
	}
}

// knownEntries is every chain entry the registry declares (its cards and
// remote slots), sorted.
func (o *priorityOrderer) knownEntries() []string { return o.registryEntries }

// flipInFlight answers the entries mid-flip for the idle-with-work tracker's
// pause: an entry whose reported loaded profile CHANGED since the previous
// fold or was never folded before (the first observation), or that reports
// nothing loaded. The read is the queue's own loaded-runtime observation — the
// same ProfileReadiness seam observeRank feeds through `q.order.switches.observe`
// — but the pause keeps its OWN per-entry bookkeeping (`idleProfile`):
// observeRank's `switchedAt` is a SHARED anchor (coderWindowLapsedLocked reads
// it) and this read must not consume it. A pause holds while the profile
// differs from the previous fold; it resumes on the first fold the entry
// reports its runtime stable — "free with no flip in flight" read as one
// settled observation, not the change instant itself. An entry that reports its
// profile stable is NOT flipping: its spell counts. An entry whose profile
// reports nothing (never observed, or emptied) is mid-flip by the ruling's
// reading: its spell pauses.
func (o *priorityOrderer) flipInFlight() map[string]bool {
	out := map[string]bool{}
	if o.profiles == nil {
		return out
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	o.initRankMapsLocked()
	if o.idleProfile == nil {
		o.idleProfile = map[string]string{}
	}
	for _, entry := range o.registryEntries {
		loaded := o.profiles.EntryProfile(entry)
		prev, folded := o.idleProfile[entry]
		if folded && loaded == prev {
			continue // settled: the same profile was folded at the previous pass
		}
		out[entry] = true // changed or never folded: the flip is in flight
		o.idleProfile[entry] = loaded
	}
	return out
}

// canaryExpiryLocked renders the entry's canary expiry — the moment the
// session's keep-ahead lapses (0 when no anchor exists). TWO INDEPENDENT
// anchors feed it (P0 rework mechanism 1 — lane-b F2 "window = max of both
// anchors, never demoted"):
//
//	expiry = max(canaryAt + sameModelCanaryGrace, turnEndAt + turnEndGrace)
//
// The in-loop keep-ahead (12s) is anchored at the canary's OWN accept
// activity; the turn-end follow-up window (30s) is anchored at the canary's
// OWN turn end. An own accept may EXTEND the keep-ahead but must NEVER shorten
// or disarm the follow-up window: the 2026-11-01 measured destroyer was
// exactly a turn-START pick rewriting canaryAt while turnEndAt held the
// previous turn end — the old `turnEndAt == canaryAt` equality broke, the
// live 30s follow-up window demoted to a 12s window from the stale pick
// anchor, dead (074.0) before the follow-up was even queued (083.0), and the
// contested pick fell through to the FIFO tiebreak where the 062.0 foreign
// row beat the 083.0 continuation (lane-b rank chain, tier 4 → tier 6).
//
// The follow-up window closes on the session's next REAL turn end
// (recordTurnEnd re-anchors both anchors) or on LAPSE. Per lane-b F2 it is
// deliberately NOT terminated by service of a mid-window job — "the previous
// turn's +30s now covers a follow-up queued during the next turn"; closing it
// at service would re-open the measured loss in the terminal-race direction
// (the fresh anchor is not yet visible when the pump wakes on the entry-free
// signal). rankMu must be held.
func (o *priorityOrderer) canaryExpiryLocked(slot string) float64 {
	expiry := o.canaryAt[slot] + sameModelCanaryGrace.Seconds()
	if te := o.turnEndAt[slot]; te > 0 {
		if x := te + turnEndGrace.Seconds(); x > expiry {
			expiry = x
		}
	}
	return expiry
}

// canaryLiveLocked reports whether the entry's canary window is live at now
// (the canary is mid-tool-loop and its own follow-up is still expected inside
// the operator's floor). rankMu must be held.
func (o *priorityOrderer) canaryLiveLocked(slot string, now float64) bool {
	if o.canaryAt[slot] <= 0 && o.turnEndAt[slot] <= 0 {
		return false
	}
	return now < o.canaryExpiryLocked(slot)
}

// liveCanaryOwn reports whether the job is the live canary's own queued work
// (P0 rework mechanism 3, lane-b F4): one boundary busy-ack must never park
// the continuation — a refusal cooldown never holds a job inside its own live
// follow-up window.
func (o *priorityOrderer) liveCanaryOwn(j Job, now float64) bool {
	if j.SessionID == "" {
		return false
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	return o.canaryEntryLocked(j, now) != ""
}

// canaryEntryLocked is the entry of the job's chain whose live canary is the
// job's own conversation, "" when there is none. A canary lives on the entry
// that accepted its conversation's turn (INV-queue-22 CO-7), which for a job
// that fell through its chain is not the job's first entry.
//
// Per-device grace (operator 2026-12-05: "make the kv grace (canary) treat each
// slot as its own device"): a conversation's OWN window is recognized by its own
// per-device anchors, not only by the entry's primary canary. A conversation
// whose own grace window is live on an entry is protected there even when a peer
// conversation holds the entry's primary canary — each engine slot's occupant is
// its own device, and a peer's events neither extend nor erase its window. rankMu
// must be held.
func (o *priorityOrderer) canaryEntryLocked(j Job, now float64) string {
	conv := conversationOf(j)
	if conv == "" {
		return ""
	}
	for _, e := range o.chainsFor(j) {
		if o.canarySession[e] == conv && o.canaryLiveLocked(e, now) {
			return e
		}
		// The conversation's OWN per-device window (each slot its own device):
		// live on its own anchors regardless of who holds the entry's primary
		// canary. A peer's turn end / accept never touches it.
		if o.convWindowLiveLocked(e, conv, now) {
			return e
		}
	}
	return ""
}

// conversationOf is the job's conversation, the canary's identity: its
// native_session when present, else its session_id; "" for a job with no
// session (it never becomes a canary). A family is a session_id: opencode
// sends the fork ROOT there, shared by a parent and all its subagents, and
// the actual conversation as native_session (gateway native_session.go); the
// root conversation's native_session is the session_id itself.
func conversationOf(j Job) string {
	if j.SessionID == "" {
		return ""
	}
	if j.NativeSession != "" {
		return j.NativeSession
	}
	return j.SessionID
}

// canaryDefer is one entry's bounded-defer state (lane-b F4): the live canary
// session and its band — the best (numerically lowest) AGED priority among
// its queued rows, or, with none queued (the turn gap), the admitted priority
// of its last accepted job. queued says which.
type canaryDefer struct {
	session  string // the canary conversation
	family   string // its session_id
	bestAged int
	queued   bool
	// looping is the conversations in a tool loop on the entry (an accept
	// there inside residencyChainIdleWindow and a last turn that ended in a
	// tool follow-up): inside the family only these wait.
	looping map[string]bool
}

// canaryDefers computes the F4 bounded-defer state for one dispatch pass:
// every entry whose canary window is live qualifies, whether or not the
// canary's follow-up is queued yet (operator 2026-11-17: two P1 coder
// sessions took strict turns because in a tool gap the canary had nothing
// queued and the other session's job went at the entry-free signal).
func (o *priorityOrderer) canaryDefers(now float64, queued []Job) map[string]canaryDefer {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	out := map[string]canaryDefer{}
	for slot, sess := range o.canarySession {
		if sess == "" || !o.canaryLiveLocked(slot, now) {
			continue
		}
		looping := map[string]bool{}
		for conv, at := range o.convAccept[slot] {
			if now-at < residencyChainIdleWindow.Seconds() && o.convLoop[slot][conv] {
				looping[conv] = true
			}
		}
		out[slot] = canaryDefer{session: sess, family: o.canaryFamily[slot], bestAged: o.canaryPrio[slot], looping: looping}
	}
	if len(out) == 0 {
		return out
	}
	for i := range queued {
		conv := conversationOf(queued[i])
		if conv == "" {
			continue
		}
		for _, slot := range o.chainsFor(queued[i]) {
			d, ok := out[slot]
			if !ok || conv != d.session {
				continue
			}
			if aged := o.ageOnLocked(queued[i], slot, now); !d.queued || aged < d.bestAged {
				d.bestAged, d.queued = aged, true
				out[slot] = d
			}
		}
	}
	return out
}

// canaryFollowupHeld applies the F4 bounded defer to ONE job on ONE entry
// (INV-queue-7 policy hold `canary_followup_deferred`): while the entry's
// canary window is live, a job of another conversation of NO-BETTER aged
// priority than the canary's band waits. Releases: the window lapses, the job
// is the canary conversation's own, its aged priority is STRICTLY stronger,
// or it is due at the canary's band (INV-queue-6/7, B11: a weaker due job
// waits the window out). Inside the canary's
// family two more release it (operator 2026-11-17, a parent and its
// subagent took turns): a conversation that is not in a tool loop on the
// entry — no accept there inside residencyChainIdleWindow, or its last turn
// there ended without a tool follow-up (a new subagent, or one that returned
// or was cancelled and is started again, goes at once) — and the family's
// root conversation (a parent never waits for its own subagents). A job with no
// session is foreign to every conversation (only the coder sends one: minds,
// background work and producers do not). In the turn gap it waits when its
// aged priority is STRICTLY weaker than the canary's band (2026-11-17: ten
// times in one afternoon a weaker job without a session started on the card-1
// 0.1-1.4 s after a P1 coder turn ended and the coder's next turn waited
// 36-234 s for it); at the canary's own band it keeps the rule it had before
// the gap hold and waits only behind the canary's queued work.
func (o *priorityOrderer) canaryFollowupHeld(j Job, entry string, now float64, defers map[string]canaryDefer) bool {
	d, ok := defers[entry]
	conv := conversationOf(j)
	if !ok {
		// Decision-time recheck (terminal-race direction, ruling 2026-11-24):
		// the pass's canaryDefers snapshot is bounded-defer state taken at the
		// pass's start (selectWalk). A dispatch pass in flight when a turn
		// ends — or one woken by the entry-free signal before the just-ended
		// turn's anchor is visible to its own pass — decided against a stale
		// snapshot: for a long turn the accept-anchored keep-ahead (now 7s)
		// has lapsed mid-turn, the snapshot says "no live window," and the
		// foreign P1 dispatched at the turn end's +0s instead of holding for
		// the just-ended turn's follow-up window. A fresh single-entry live
		// read of the entry's anchors (canaryAt / turnEndAt, written under
		// termMu in completeWith's terminal section) sees an anchor the
		// snapshot missed. This fires only when the snapshot named no window
		// (the common in-window path keeps using the pass's own state — its
		// band / looping facts the fresh read does not carry).
		if o.canaryFreshlyLive(entry, now) {
			d = o.freshCanaryDefer(entry)
		} else {
			return false
		}
	}
	if conv == d.session {
		return false
	}
	// The job's aged band and its due state are read on the entry being
	// decided (INV-queue-6: a job for the runtime an entry just switched
	// away from counts its wait there from that switch). Until 2026-12-02
	// both were read on the job's first chain entry, so a job due there took
	// a later entry inside the gap.
	aged := o.ageOn(j, entry, now)
	if j.SessionID == "" && !d.queued && aged <= d.bestAged {
		return false
	}
	if j.SessionID != "" && j.SessionID == d.family && (conv == j.SessionID || !d.looping[conv]) {
		return false
	}
	if o.dueReleases(j, entry, d.bestAged, now) {
		return false // INV-queue-6/7, B11: only a due job of the canary's band
	}
	return aged >= d.bestAged
}

// canaryFreshlyLive reports whether the entry's canary window is live at now
// by a fresh read of the entry's own anchors (not a pass's canaryDefers
// snapshot): either anchor set and the max-of-both-anchors expiry (canaryAt +
// sameModelCanaryGrace, turnEndAt + turnEndGrace) un-lapsed. It is the
// decision-time recheck's gate — a turn end that landed between a pass's
// snapshot and its decision re-arms the hold the snapshot missed. rankMu must
// NOT be held (it locks).
func (o *priorityOrderer) canaryFreshlyLive(entry string, now float64) bool {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	if entry == "" || o.canarySession[entry] == "" {
		return false
	}
	return o.canaryLiveLocked(entry, now)
}

// freshCanaryDefer builds a one-shot canaryDefer from the entry's current
// anchors for the recheck's band test only: the admitted priority of the
// canary's last accepted job (canaryPrio — no queued re-scan: the recheck's
// job is the one being decided and the band is the anchor's, not a queued
// row's). The family / looping facts the in-window path uses are left empty
// (the recheck's job is foreign, and an empty looping set never releases a
// non-root foreign job). rankMu must NOT be held.
func (o *priorityOrderer) freshCanaryDefer(entry string) canaryDefer {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	return canaryDefer{
		session:  o.canarySession[entry],
		family:   o.canaryFamily[entry],
		bestAged: o.canaryPrio[entry],
		looping:  map[string]bool{},
	}
}

// --- P1 residency tier + bounded residency_defer (plan §P1) ---
//
// The one deliberate behavior change: dispatch stops treating a 29K-token and
// a 200-token incumbent context as equal. The measured 2026-11-01 asymmetry
// (the audit's baseline): a displaced prompt re-prefills at ≈1.3 ms per token
// — 27-30s for the measured 21-29K-token resumes against 0.5-1.6s for the
// 40-759-token ones. The incumbent protected here is the RESIDENCY (decision
// O21: system-owned warm/KV state that survives lease end — see
// estimator_stats.go's measured feed), never a lease row.
//
// Two mechanisms, both BELOW affinity (they can never beat a live grace/canary
// window — P0's contested-pick acceptance is sacred — and never reorder aged
// priority):
//
//   - the RANK tier (preferredOver's residency term): among otherwise-equal
//     jobs, dispatch the pick that DESTROYS the cheaper measured residency
//     first; the incumbent session's own queued work destroys nothing and
//     goes first.
//   - the bounded DEFER (residency_deferred, INV-queue-7 policy hold): a
//     foreign waiter does not displace a multi-10K-token resident for its own
//     cheap dispatch; it defers unless its priority/age genuinely outweighs
//     the incumbent's expected re-prefill cost. The hold is total-bounded per
//     job: min(the protected cost, residencyDeferBound), never re-armed.

// residencySlot is one entry's P1 defer state for a pass: the incumbent
// session's identity, its measured expected re-prefill cost, the aged band
// that cost can defer (residencyCostBand), and the chain-liveness facts
// (priority + last activity) the sole-P1 KV-hot hold reads.
type residencySlot struct {
	session    string
	costMs     float64
	band       int
	priority   int
	lastActive float64
}

// residencyMemoRev is the store state a residency memo was built from (both
// revisions: a job-row write changes the residency's session facts, a
// telemetry write changes its measured rates and prompt sizes).
type residencyMemoRev struct {
	rowsRev  uint64
	telemRev uint64
}

// refreshResidency makes the per-entry measured-residency memo reflect the
// CURRENT store, rebuilding it only when the store moved since it was built
// (residencyMemoRev — see the field's note: a dispatch pass used to rebuild
// it twice, the estimator a third time, for a set that changes only with a
// store write). It snapshots the measured residency OUTSIDE rankMu and swaps
// the memo under it: the store reads behind residencyFor must never run
// while rankMu is held — the terminal path takes termMu -> store write ->
// rankMu, and a pump holding rankMu across a store read closes the ABBA
// cycle (the pump spins in the store's busy retry while the writer waits on
// rankMu, freezing dispatch, the queue overview and the wire handshake
// together — the 2026-11-02 04:2x–04:4x "nothing moves" outage).
// Callers hold no lock.
func (o *priorityOrderer) refreshResidency() {
	o.refreshChainMemo() // the pass's chain memo, independent of the residency tier
	if o.residencyFor == nil {
		o.rankMu.Lock()
		if o.residencyMemo != nil {
			o.residencyMemo = nil
		}
		o.rankMu.Unlock()
		return
	}
	key := residencyMemoRev{rowsRev: o.store.rowsRev.Load(), telemRev: o.store.telemRev.Load()}
	o.rankMu.Lock()
	if o.residencyMemo != nil && o.residencyMemoRev == key {
		o.rankMu.Unlock()
		return // the store did not move: the memo's contents still hold
	}
	o.rankMu.Unlock()
	// Rows read for the memo, and the revision they are at least as new as
	// for its stamp (refreshChainMemo's rule): a job admitted between a
	// pass's own read and this rebuild is in the memo, or the stamp is old
	// and the next pass rebuilds. The telemetry revision was read before the
	// costs below are, so they are at least as new as it.
	rows, rev, err := o.store.listQueuedAt()
	if err != nil {
		return
	}
	key.rowsRev = rev
	m := map[string]ResidencyCost{}
	for i := range rows {
		if rows[i].Status != StatusQueued {
			continue
		}
		// Every entry of the chain: the walk's gate reads a fall-through
		// entry's incumbent too (p1ChainHeldOn). The chain reads from the
		// pass's memo (refreshed above from the same store revision) — the
		// rebuild resolves nothing twice.
		for _, slot := range o.chainsFor(rows[i]) {
			if _, ok := m[slot]; slot == "" || ok {
				continue
			}
			m[slot] = o.residencyFor(slot)
		}
	}
	o.rankMu.Lock()
	o.residencyMemo = m
	o.residencyMemoRev = key
	o.rankMu.Unlock()
}

// displacementCostMs is P1's rank term input: the measured expected re-prefill
// cost ONE pick would destroy (lower ranks first — cheap destruction goes
// first). The incumbent session's own job destroys nothing (its dispatch
// restores its own residency): 0. Unknown identity or unknown cost reads 0
// (fail open: an unmeasured pick never ranks late).
func (o *priorityOrderer) displacementCostMs(j Job) float64 {
	if j.SessionID == "" {
		return 0 // an unattributable pick is no measured displacement
	}
	slot := o.slotFor(j)
	if slot == "" {
		return 0
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	r, ok := o.residencyMemo[slot]
	if !ok || !r.Known || r.Session == "" || r.Session == j.SessionID {
		return 0
	}
	return r.CostMs
}

// residencyDefers computes one pass's residency-defer state per entry: a slot
// qualifies only with a MEASURABLE, IDENTIFIED incumbent residency (fail
// open — unknown never defers). It also prunes the per-job arm stamps to the
// queued set: a job that left the queue takes its stamp with it, so the map
// stays bounded by queue depth.
func (o *priorityOrderer) residencyDefers(queued []Job) map[string]residencySlot {
	if o.residencyFor == nil {
		return nil
	}
	// Snapshot BEFORE rankMu (2026-11-02 deadlock fix — see
	// refreshResidency); the lock then covers only the memo reads and
	// the arm-stamp prune.
	o.refreshResidency()
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	seen := map[string]bool{}
	out := map[string]residencySlot{}
	for i := range queued {
		seen[queued[i].JobID] = true
		for _, slot := range o.chainsFor(queued[i]) {
			if _, ok := out[slot]; slot == "" || ok {
				continue
			}
			r, ok := o.residencyMemo[slot]
			if !ok || r.Session == "" {
				continue
			}
			// Cost may be unknown (fail open: residencyCostBand(0) = band 6,
			// the cost rule then protects nothing) — but an IDENTIFIED incumbent
			// still carries its chain liveness for the sole-P1 KV-hot hold.
			out[slot] = residencySlot{session: r.Session, costMs: r.CostMs, band: residencyCostBand(r.CostMs), priority: r.Priority, lastActive: r.LastActive}
		}
	}
	for id := range o.residencyArmed {
		if !seen[id] {
			delete(o.residencyArmed, id)
		}
	}
	return out
}

// residencyDeferred applies the P1 bounded residency deferral to ONE waiter
// (INV-queue-7 policy hold `residency_deferred`) — "do NOT displace a
// multi-10K-token resident for a cheap job; displace only when the waiter's
// priority/age genuinely outweighs the incumbent's re-prefill cost":
//
//   - the incumbent's RESIDENCY must be measurable and identified (fail open:
//     unknown never defers), and the waiter must be a FOREIGN session with an
//     identity of its own — the incumbent's own queued work never waits behind
//     its own residency, and neither does the live canary's queued work (P0's
//     contested-pick acceptance is sacred: the cost component must never beat
//     a live grace/canary window);
//   - the pick must actually take the incumbent's entry (the demand slot must
//     be eligible for this job — INV-queue-15's first-free entry would run it
//     there): a job that would run on another chain entry displaces nothing;
//   - pure priority: a waiter whose AGED priority is STRICTLY stronger than
//     the cost's band (residencyCostBand) displaces immediately — the cost
//     never outranks aged priority — and the band window releases a due
//     waiter of the incumbent's band or stronger (INV-queue-6/7, B11; an
//     unknown incumbent priority releases every due waiter);
//   - bounded: the hold's TOTAL per-job span never exceeds min(the protected
//     cost, residencyDeferBound) — "the cost-based hold expires at the bound",
//     and you never spend more wait than the GPU time protected (the waiter's
//     accumulated defer age genuinely outweighs the cost at parity). The arm
//     stamps at the first held pass and never re-arms (armResidency).
//
// bypass is the pass's same-model free-slot capacity predicate (the
// busy-but-capable branch of entryHasRoom, wired from entrygate.go): it releases
// the SOLE-P1 KV-HOLD ONLY — a same-model job with a free engine slot and budget
// room runs in its own slot and cannot displace the P1 chain's KV, so the chain
// must not starve it (operator 2026-12-06). The predicate is true only while a
// P1 chain IS live on the entry (the hold's own condition), so the bypass can
// never fire where no P1 is present; the cost rule, the band releases and every
// other clause are untouched. nil-capacity paths pass false (fail closed).
func (o *priorityOrderer) residencyDeferred(j Job, now float64, defs map[string]residencySlot, eligible func(j Job, entry string) bool, bypass bool) bool {
	slot := o.slotFor(j)
	d, ok := defs[slot]
	if !ok {
		return false // no measurable incumbent residency: fail open
	}
	if j.SessionID == d.session {
		return false // the incumbent's own work (an identified incumbent is never "")
	}
	if o.liveCanaryOwn(j, now) {
		return false // the live canary's queued work never waits behind cost
	}
	if o.dueReleases(j, slot, d.priority, now) {
		return false // INV-queue-6/7, B11: the window releases a job of the incumbent's band
	}
	if eligible != nil && !eligible(j, slot) {
		return false // the pick would run elsewhere: it displaces nothing
	}
	// THE SOLE-P1 KV-HOT RULE (operator 2026-11-01): "as long as a P1 coder
	// single session ... is running, a SOLE p1 — it should keep its KV hot
	// the entire time". While the incumbent chain is a LIVE P1 (its latest
	// job activity within residencyChainIdleWindow), a FOREIGN
	// lower-priority waiter never displaces its residency — regardless of
	// measured cost (measured tonight: P3 persona-p jobs slipped into a sole
	// P1's 12-100s turn gaps and forced per-turn KV re-reads). The hold
	// expires when the chain goes idle; the band window (checked above)
	// releases only a waiter of the chain's band (B11), so a weaker
	// waiter goes when the chain idles. P1 waiters contest normally —
	// pure priority preserved. A waiter with no session is foreign to the
	// chain like any other (2026-11-17: the rule read it as "unknown
	// identity" and let it through, and in mg3 that is every mind,
	// background and producer job).
	if p1ChainLive(d, j, now) {
		// The same-model free-slot bypass (operator 2026-12-06): this branch
		// fires ONLY while a P1 chain is live (d.priority == 1 inside
		// p1ChainLive), and bypass is true only when the joiner runs the SAME
		// model with a free engine slot and budget room — its own slot, never
		// displacing the chain's KV. The hold releases for it; every other
		// waiter (different model, full entry, over budget) stays held.
		return !bypass
	}
	if j.SessionID == "" {
		return false // the cost rule below weighs an identified waiter only (fail open)
	}
	if o.age(j, now) < d.band {
		return false // the waiter's priority genuinely outweighs the cost
	}
	armed := o.armResidency(j.JobID, now)
	limit := d.costMs / 1000.0
	if b := residencyDeferBound.Seconds(); limit > b {
		limit = b
	}
	return now-armed < limit
}

// p1ChainLive is the sole-P1 KV-hot condition: the entry's identified
// incumbent is a P1 chain with job activity inside residencyChainIdleWindow
// and the job is weaker than P1.
func p1ChainLive(d residencySlot, j Job, now float64) bool {
	return d.priority == 1 && j.Priority > 1 && d.lastActive > 0 && now-d.lastActive < residencyChainIdleWindow.Seconds()
}

// p1ChainHeldOn is the sole-P1 KV-hot rule on a FALL-THROUGH entry of the
// chain walk (an entry that is not the job's first): weaker work of another
// conversation does not take a live P1 chain's entry there either (operator
// 2026-11-01: "it should keep its KV hot the entire time"; most persona
// chains reach the coder's card as their second entry, and their first is
// busy with band-5 work most of the day). The job keeps walking its chain.
// The cost rule stays on the job's own slot. No window release: a job
// weaker than P1 never reaches the chain's band (B11). bypass is the same
// same-model free-slot predicate residencyDeferred takes (operator 2026-12-06):
// a same-model joiner with a free slot and budget room does not displace the
// chain's KV, so it may take the fall-through entry while the P1 chain is live.
func (o *priorityOrderer) p1ChainHeldOn(j Job, entry string, now float64, defs map[string]residencySlot, bypass bool) bool {
	d, ok := defs[entry]
	return ok && j.SessionID != d.session && p1ChainLive(d, j, now) && !bypass
}

// armResidency stamps a job's FIRST residency-defer arm and returns it. The
// P1 bound is TOTAL per job (never per-pass): a hold that expired never
// re-arms for the same queued row.
func (o *priorityOrderer) armResidency(jobID string, now float64) float64 {
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	o.initRankMapsLocked()
	if at, ok := o.residencyArmed[jobID]; ok {
		return at
	}
	o.residencyArmed[jobID] = now
	return now
}

// foreignToLiveCanaryLocked is the canary-affinity gate (P0 0c, lane B-D5):
// FOREIGN activity never touches a live canary window — it neither extends
// the grace nor steals or kills it. The grace extends only by the canary's
// OWN activity ("the window is extended ONLY by the canary's own activity"). Foreign is another FAMILY (session_id): an
// event of another conversation of the canary's own family hands the window
// to that conversation (one owner of the entry's follow-up window, the
// family-internal hand-off, 2026-11-17). A foreign event with NO live window
// (the window lapsed, or none was set) is not foreign: it ESTABLISHES the
// canary (the finishing/picked session's own follow-up is now the expected
// one). rankMu must be held.
func (o *priorityOrderer) foreignToLiveCanaryLocked(slot, family string, now float64) bool {
	if o.canarySession[slot] == "" || o.canaryFamily[slot] == family {
		return false
	}
	return o.canaryLiveLocked(slot, now)
}

// setCanaryLocked makes the job's conversation the entry's canary at now
// (its own activity: the keep-ahead anchor and the band). rankMu must be
// held.
func (o *priorityOrderer) setCanaryLocked(slot string, j Job, now float64) {
	o.canarySession[slot] = conversationOf(j)
	o.canaryFamily[slot] = j.SessionID
	o.canaryAt[slot] = now
	o.canaryPrio[slot] = j.Priority
}

// recordAccept records the accepted job's session as the entry's canary (the
// canary's OWN activity extends its keep-ahead window; a foreign accept never
// touches a LIVE window — it must not steal the grace from a tool loop whose
// follow-up is still inside its window; an accept after the window lapsed
// establishes the new canary). It runs at the ACCEPT (Queue.markRunning), not
// at the pick (lane-b F1, CO-7): a pick whose offer was refused or answered
// busy never ran, yet once no window was live it could still make its session
// the canary.
func (o *priorityOrderer) recordAccept(j Job, entry string, now float64) {
	if j.SessionID == "" {
		return
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	o.initRankMapsLocked()
	// The canary is the conversation the ENTRY accepted (INV-queue-22 CO-7):
	// the entry that took the job, which is not its first chain entry when
	// the job fell through (2026-12-01: the window stood on the first entry
	// and left the card holding the conversation's KV unprotected). The
	// legacy single offer names no entry: the job's first one.
	slot := entry
	if slot == "" {
		slot = o.slotFor(j)
	}
	// Every accept stamps its conversation on the entry (the family-internal
	// hold's "recent"), pruned to residencyChainIdleWindow so the map stays
	// bounded by the conversations live on the entry.
	seen := o.convAccept[slot]
	if seen == nil {
		seen = map[string]float64{}
		o.convAccept[slot] = seen
	}
	for c, at := range seen {
		if now-at >= residencyChainIdleWindow.Seconds() {
			delete(seen, c)
			delete(o.convLoop[slot], c)
		}
	}
	seen[conversationOf(j)] = now
	// The per-device GRACE anchor (operator 2026-12-05: each slot its own
	// device): this conversation's accept time, stamped REGARDLESS of who holds
	// the entry's primary canary window. A peer's accept never touches it.
	acc := o.convAcceptAt[slot]
	if acc == nil {
		acc = map[string]float64{}
		o.convAcceptAt[slot] = acc
	}
	acc[conversationOf(j)] = now
	pr := o.convPrio[slot]
	if pr == nil {
		pr = map[string]int{}
		o.convPrio[slot] = pr
	}
	pr[conversationOf(j)] = j.Priority
	if o.foreignToLiveCanaryLocked(slot, j.SessionID, now) {
		return
	}
	o.setCanaryLocked(slot, j, now)
}

// recordTurnEnd records the canary's TURN END (a finished tool call or an ESC
// — operator law 2026-10-30: "pressing esc still needs to keep a grace just
// like a finished tool call would"). It anchors BOTH grace legs: the session's
// follow-up keep-ahead (canaryRank reads canaryAt, extended here so the window
// starts at turn end, not at the pick that began the turn) and the loaded
// model's hold against another runtime's band-1 coder turn
// (runtimeStickyRank reads turnEndAt). "15s or so maybe 30 to allow for
// subsequent message without losing the model" — sameModelCanaryGrace is that
// window.
//
// Canary affinity (P0 0c, lane B-D5): a FOREIGN turn end must not re-anchor
// either leg while the canary's window is live — not the sticky hold
// ("must NOT extend the hold") and not the canary itself (a foreign tool
// completion used to flip the canary to the foreign session and hand its
// OLDER queued job the 30s window, beating the within-grace continuation of
// the session that actually just turned end — the lost-follow-up row pair).
func (o *priorityOrderer) recordTurnEnd(j Job, now float64) {
	if o.p1 != nil {
		// D47: the turn-end funnel passes the claim's charge (the job's
		// accept-time context figure — the same figure budgetRoom charges) so
		// the continuation claim's kvCharge is stamped. The funnel reads the
		// charge on the EXECUTED entry (the row's executed_entry, the slot
		// that ran the turn); slotFor is the fallback for a job that never ran
		// (no executed entry — the claim is created on that entry too).
		slot := j.ExecutedEntry
		if slot == "" {
			slot = o.slotFor(j)
		}
		o.p1.endTurn(j, now, o.contextFor(j, slot))
	}
	if j.SessionID == "" {
		return
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	o.initRankMapsLocked()
	// The entry that ran the turn (the row's executed_entry, written at the
	// accept), as recordAccept: a job that never ran has none.
	slot := j.ExecutedEntry
	if slot == "" {
		slot = o.slotFor(j)
	}
	// The conversation's own fact, whoever holds the window: did this turn
	// end in a tool follow-up (the terminal row in hand, written in the same
	// critical section)? Only a conversation stamped by an accept on the
	// entry is tracked (pruned with it in recordAccept).
	if _, ok := o.convAccept[slot][conversationOf(j)]; ok {
		if o.convLoop[slot] == nil {
			o.convLoop[slot] = map[string]bool{}
		}
		o.convLoop[slot][conversationOf(j)] = j.Status == StatusDone && j.ToolFollowup
	}
	// The per-device GRACE anchor (operator 2026-12-05: each slot its own
	// device): this conversation's turn-end time, stamped REGARDLESS of who
	// holds the entry's primary canary window. A peer's turn end never extends,
	// erases or steals this conversation's window — it anchors its OWN.
	te := o.convTurnEndAt[slot]
	if te == nil {
		te = map[string]float64{}
		o.convTurnEndAt[slot] = te
	}
	te[conversationOf(j)] = now
	if o.foreignToLiveCanaryLocked(slot, j.SessionID, now) {
		return
	}
	o.setCanaryLocked(slot, j, now)
	o.turnEndAt[slot] = now
}

// recordTurnEndOn is recordTurnEnd keyed on the NAMED entry (the attempt's
// original entry) instead of the row's executed_entry field: the re-queue CAS
// clears executed_entry, so the re-read row reads empty and recordTurnEnd
// would fall back to slotFor (the job's first chain entry) and p1.end would
// early-return on the empty entry (never retiring the attempt's live P1
// mark). The re-queued attempt retires the mark on the entry it actually ran
// (INV-queue-30, release blocker B3). recordTurnEnd (the terminal callers,
// whose CASs preserve executed_entry) is unchanged.
func (o *priorityOrderer) recordTurnEndOn(j Job, entry string, now float64) {
	if o.p1 != nil && entry != "" {
		on := j
		on.ExecutedEntry = entry
		// D47: the charge is read on the ORIGINAL entry (the named entry the
		// attempt ran on — the row's executed_entry was just cleared by the
		// re-queue CAS).
		o.p1.endTurn(on, now, o.contextFor(on, entry)) // retires p.live[entry][jobID] on the ORIGINAL entry
	}
	if j.SessionID == "" {
		return
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	o.initRankMapsLocked()
	// The attempt's ORIGINAL entry (RequeueLaunch's named entry): the row's
	// executed_entry was just cleared by the re-queue CAS, so the row field
	// reads empty and the slotFor fallback would key the WRONG entry (the
	// job's first chain entry).
	slot := entry
	// The conversation's own fact, whoever holds the window: did this turn
	// end in a tool follow-up (the terminal row in hand, written in the same
	// critical section)? Only a conversation stamped by an accept on the
	// entry is tracked (pruned with it in recordAccept).
	if _, ok := o.convAccept[slot][conversationOf(j)]; ok {
		if o.convLoop[slot] == nil {
			o.convLoop[slot] = map[string]bool{}
		}
		o.convLoop[slot][conversationOf(j)] = j.Status == StatusDone && j.ToolFollowup
	}
	// The per-device GRACE anchor (operator 2026-12-05: each slot its own
	// device): this conversation's turn-end time, stamped REGARDLESS of who
	// holds the entry's primary canary window. A peer's turn end never extends,
	// erases or steals this conversation's window — it anchors its OWN.
	te := o.convTurnEndAt[slot]
	if te == nil {
		te = map[string]float64{}
		o.convTurnEndAt[slot] = te
	}
	te[conversationOf(j)] = now
	if o.foreignToLiveCanaryLocked(slot, j.SessionID, now) {
		return
	}
	o.setCanaryLocked(slot, j, now)
	o.turnEndAt[slot] = now
}

// convWindowLiveLocked reports whether a conversation's OWN grace window on an
// entry is live at now: its per-device anchors (its last accept, its last turn
// end) give a max-of-both expiry (accept + sameModelCanaryGrace, turnEnd +
// turnEndGrace), and the entry has not switched runtime since the anchor. Each
// engine slot's occupant is its own device: this predicate advances ONLY on the
// conversation's own accept / turn-end, so a peer conversation's events never
// extend, erase or steal it. rankMu must be held.
func (o *priorityOrderer) convWindowLiveLocked(entry, conv string, now float64) bool {
	if entry == "" || conv == "" {
		return false
	}
	// A REAL model switch after the anchor clears stale warm-KV affinity: the
	// conversation's evidence does not survive a switch it did not cause. Only
	// an actual runtime change (observeRank's runtimeSwitchedAt, set when the
	// entry changed AWAY from a runtime it was serving) clears it — the FIRST
	// observation of a runtime (switchedAt) is not a switch and must not wipe a
	// live grace.
	if sw := o.runtimeSwitchedAt[entry]; sw > 0 {
		if a := o.convAcceptAt[entry][conv]; a < sw {
			if t := o.convTurnEndAt[entry][conv]; t < sw {
				return false
			}
		}
	}
	expiry := o.convAcceptAt[entry][conv] + sameModelCanaryGrace.Seconds()
	if te := o.convTurnEndAt[entry][conv]; te > 0 {
		if x := te + turnEndGrace.Seconds(); x > expiry {
			expiry = x
		}
	}
	if o.convAcceptAt[entry][conv] <= 0 && o.convTurnEndAt[entry][conv] <= 0 {
		return false
	}
	return now < expiry
}

// kvRank is G6's KV-cache tiebreak rank (lower ranks first): the warm cache
// ranks first. The seam runs ONCE per job per pass (observeRank memoizes it —
// the inference reads telemetry), and a nil seam reads all-equal (off).
func (o *priorityOrderer) kvRank(j Job) int {
	if o.kvRanker == nil {
		return 1
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	if r, ok := o.kvMemo[j.JobID]; ok {
		return r
	}
	// A job the pass's memo does not know (admitted after observeRank) reads
	// the class every uninferred job reads, cold: read as parked it outranked
	// its band's cold peers until the next pass.
	return 2
}

// canaryRank is the same-session canary keep-ahead window (rec. row 1's
// sameModelCanaryGrace): the canary's own queued jobs rank ahead of other
// same-model work while its tool loop is live — and the window expires
// quickly so an idle canary never holds the card.
func (o *priorityOrderer) canaryRank(j Job, now float64) int {
	if j.SessionID == "" {
		return 1
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	// One owner for the window shape: the max-of-both-anchors expiry
	// (canaryLiveLocked over canaryExpiryLocked — lane-b F2, never demoted by
	// an own accept), read on the entry that holds the conversation.
	if o.canaryEntryLocked(j, now) == "" {
		return 1
	}
	return 0
}

// runtimeStickyRank groups a band by the loaded runtime (INV-queue-23; lower
// ranks first): a job that runs on the runtime its slot holds ranks 0, a job
// that would switch it ranks 1 for as long as it waits. Operator 2026-11-11:
// "STILL NO FIFO - always group the loaded model of same prio"; with two
// runtimes' work in one band the old 30s lapse allowed a model swap every
// 30s, each a model load and a cold prefill. What still gets a waiting job
// through sits above this tier: a stronger band, aging, its band's window
// (dueRank, foreignDueRank).
//
// The one clock left is the coder's: a band-1 coder turn for another runtime
// ranks 0 once crossModelP1Grace has passed since the runtime switch or the
// last turn end ("coder p1 can interrupt a batch"). A band-1 job that is not
// a coder turn waits like any other band.
func (o *priorityOrderer) runtimeStickyRank(j Job, now float64) int {
	if o.runtimeOn == nil {
		return 1 // no identity axis: no group to keep (neutral)
	}
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	slot := o.slotFor(j)
	return o.runtimeStickyRankOnLocked(j, slot, o.loadedRuntime[slot], now)
}

// runtimeStickyRankOnLocked applies the same ranking at dispatch and handoff.
func (o *priorityOrderer) runtimeStickyRankOnLocked(j Job, slot, loaded string, now float64) int {
	if loaded == "" {
		return 1 // nothing loaded: no group to keep
	}
	if rt := o.runtimeOn(j, slot); rt == "" || rt == loaded {
		// Bound to the loaded runtime, or to whatever the slot holds
		// (config.ModelCurrent: no runtime of its own, never a switch).
		return 0
	}
	if j.Priority != 1 || !j.CoderTurn() {
		return 1
	}
	if o.coderWindowLapsedLocked(slot, now) {
		return 0 // the coder's window lapsed: FIFO decides against the batch
	}
	return 1
}

// coderWindowLapsedLocked reports whether a band-1 coder turn for another
// runtime may cut into the entry's batch: crossModelP1Grace has passed since
// the anchor, the runtime switch OR the canary's last turn end (whichever is
// later): a finished tool call or an ESC re-anchors the window so another
// coder cannot take the model away inside the follow-up grace ("15s or so
// maybe 30 to allow for subsequent message without losing the model",
// operator 2026-10-30). rankMu must be held.
func (o *priorityOrderer) coderWindowLapsedLocked(entry string, now float64) bool {
	anchor := o.switchedAt[entry]
	if o.turnEndAt[entry] > anchor {
		anchor = o.turnEndAt[entry]
	}
	return anchor <= 0 || now-anchor >= crossModelP1Grace.Seconds()
}

// dueRank is the due rank in the dispatch order (INV-queue-6, R4b): 0 for a
// job that has waited its band's window on its slot, 1 otherwise. The window
// has one owner (the registry, bandWaitSource) — this and the hold gate read
// the same table. A missing queued_ts is never due (the original's
// queue_item_starved semantics).
func (o *priorityOrderer) dueRank(j Job, now float64) int {
	if o.due(j, o.slotFor(j), now) {
		return 0
	}
	return 1
}

// foreignDueRank is the foreign-due rank (R4c): 0 for a
// job that is foreign on its slot and due there, 1 otherwise — a due job for
// another runtime goes before the loaded runtime's due work.
func (o *priorityOrderer) foreignDueRank(j Job, now float64) int {
	slot := o.slotFor(j)
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	if _, f := o.foreignLocked(j, slot); f && o.dueLocked(j, slot, now) {
		return 0
	}
	return 1
}

// sortedAged returns the queued jobs in dispatch order (the same chain
// selectBase uses: aged band → due rank → … → FIFO), for tests and
// projections. It does not mutate stored rows. SCAN projection (no blobs —
// every consumer is a ranking/status view; fetch a row by id for its payload).
func (o *priorityOrderer) sortedAged() []Job {
	rows, err := o.store.listQueued()
	if err != nil {
		return nil
	}
	now := float64(o.clock.Now().Unix())
	out := make([]Job, 0, len(rows))
	for i := range rows {
		if rows[i].Status != StatusQueued {
			continue
		}
		out = append(out, rows[i])
	}
	o.observeRank(out, now) // the G5/G6 anchors: the projection ranks like dispatch
	sort.SliceStable(out, func(a, b int) bool {
		return o.preferredOver(out[a], out[b], now)
	})
	return out
}

// registryBandWait is the bandWaitSource the queue uses in production: it
// reads the single owner's table (INV-queue-6).
type registryBandWait struct {
	reg *config.Registry
}

// BandWaitSecs implements bandWaitSource.
func (r registryBandWait) BandWaitSecs(band int) int { return r.reg.BandWaitSecs(band) }
