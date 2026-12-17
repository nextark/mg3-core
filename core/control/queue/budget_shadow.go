package queue

// The measured-context shadow budget gate (operator 2026-12-09: 3× concurrent
// card-1-model-q4 coders). The live budget gate (budgetRoom) charges every occupant
// its persona's hard ceiling (max_context — the worst case a session can grow
// to), so a 512K lane + a 256K lane + a 256K lane commits 1024K against the
// 768K KV budget and the third coder is refused even though the sessions'
// ACTUAL prompt sizes are a fraction of their ceilings.
//
// This file computes the same decision against MEASURED context instead of
// ceilings and RECORDS what it would decide — it changes no admission
// decision. The live gate stays the authority (the shadow is observability
// until the operator rules it live).
//
// The charge rule mirrors budgetRoom exactly (self-skip, the P1 reservation,
// the concurrency rank, the ceiling fallback) with one substitution: an
// occupant's charge is its conversation's newest MEASURED prompt size
// (measuredPromptOf), falling back to the persona ceiling when unmeasured —
// the fail-safe direction the fit gate uses (unknown never gates). The
// incoming job charges its admission-time prompt estimate + declared output
// when known, else the persona ceiling.
//
// Growth guard (the open design decision, answered here): a measured charge
// UNDER-CHARGES a session whose context grows after its last measurement —
// the incoming estimate has the same blind spot at dispatch time. The
// ceiling stays the per-job FIT cap (the fit gate, unchanged) and the P1
// reservation keeps charging the OWNER's ceiling during its grace, so the
// growth case is bounded exactly where the live gate bounds it. The shadow
// exists to MEASURE that gap: `would_refuse=false` beside a live refusal
// (shadow_admits=1) is the evidence that the measured gate would have run
// the job the ceiling gate refused.
//
// Logging discipline: one line per (job, decision) per 30s (the dispatch_hold
// cadence), only when the shadow's verdict DIFFERS from the live gate's —
// the disagreement is the observation the operator asked for. Facts are
// scalar only (counts, token sums, entry names): never a prompt, payload or
// conversation id (the recordBudgetWhy rule).

import (
	"log"
	"sync"

	"github.com/nextark/mg3-core/core/wire"
)

// budgetShadowLog emits the shadow evidence line (tests inject a recorder).
type budgetShadowLog func(line string)

// budgetShadow is the queue's measured-context shadow gate state (Options.
// BudgetShadow). mu guards the rate-limit map only; every other read is the
// store's (telemetry revisions gate its caches).
type budgetShadow struct {
	enabled bool
	log     budgetShadowLog
	mu      sync.Mutex
	seen    map[string]float64 // "jobID|verdict" -> last line's unix second
}

func newBudgetShadow(enabled bool, emit budgetShadowLog) *budgetShadow {
	if emit == nil {
		emit = func(line string) { log.Print(line) }
	}
	return &budgetShadow{enabled: enabled, log: emit, seen: map[string]float64{}}
}

// shadowDue rate-limits the shadow evidence to one line per (job, verdict)
// per 30s — the dispatch_hold cadence: a held job re-evaluated every pass
// must not emit a line every pass. The clock is the queue's injected clock
// (the same one the dispatch_hold evidence uses), never the wall clock.
func (b *budgetShadow) shadowDue(jobID, verdict string, now float64) bool {
	if !b.enabled {
		return false
	}
	key := jobID + "|" + verdict
	b.mu.Lock()
	defer b.mu.Unlock()
	if at, ok := b.seen[key]; ok && now-at < 30 {
		return false
	}
	b.seen[key] = now
	return true
}

// budgetShadowRoom computes the measured-context verdict for one (job, entry)
// under the entry's occupants and RETURNS it without recording anything. It
// mirrors budgetRoom's reads exactly (same model resolution, same budget, same
// self-skip, same P1 reservation, same ceiling fallback) with the measured
// substitution. unknown=true marks a read the shadow could not complete (an
// unreadable occupant row): the verdict then mirrors the live gate's
// fail-closed answer, so the disagreement count stays honest.
func (q *Queue) budgetShadowRoom(j Job, entry string, occupantJobs func(string) []string) (admits bool, unknown bool, facts string) {
	m, ok := q.reg.ModelForPersonaOn(j.Persona, entry)
	if !ok {
		return true, false, "unknown=no-model-resolution"
	}
	budget := m.KVBudgetTokens()
	if budget <= 0 {
		return true, false, "unknown=no-budget-declared"
	}
	// The incoming charge: the admission-time prompt estimate + the declared
	// output when known (the same figures the fit gate reads), else the
	// persona ceiling — the fail-safe direction (unknown never gates).
	incomingMeasured := false
	incoming := q.personaContext(j, entry)
	if j.PromptEstimate > 0 {
		incoming = j.PromptEstimate + j.MaxOutputTokens
		incomingMeasured = true
	}
	if incoming <= 0 {
		return true, false, "unknown=unknown-context"
	}
	selfConv := conversationOf(j)
	committed := incoming
	measured, ceiling := 0, 0
	occupants := 0
	for _, id := range occupantJobs(entry) {
		oj, err := q.Get(id)
		if err != nil || oj == nil {
			return false, true, "" // an unreadable occupant fails closed (the live gate's rule)
		}
		if selfConv != "" && conversationOf(*oj) == selfConv {
			continue // the same conversation: never self-blocking (the live gate's rule)
		}
		c := q.personaContext(*oj, entry)
		occMeasured := false
		// The occupant's measured prompt size, keyed on its SESSION ID — the
		// same column telemetryForSession joins on (the resident join). An
		// identified session never joins the no-identity group (the inferKV
		// rule); a session-less occupant reads unknown and keeps its ceiling
		// (the fail-safe direction).
		if mp, ok := q.store.measuredPromptOf(oj.SessionID); ok && mp > 0 {
			c = int(mp)
			occMeasured = true
		}
		committed += c
		if occMeasured {
			measured++
		} else {
			ceiling++
		}
		occupants++
	}
	// The P1 reservation: the OWNER's next-generation charge, stamped at its
	// accept at the persona ceiling. The live gate keeps charging the ceiling
	// here; so does the shadow (the growth guard: the reservation is the one
	// figure that must stay a ceiling while the grace is live).
	if selfConv == "" && q.order.p1 != nil {
		committed += q.order.p1.reservedFor(entry, float64(q.clock.Now().Unix()))
	}
	// The within-P1 concurrency rank: the live gate's refusal stands as a
	// refusal in the shadow (the rank is not a context charge; the shadow
	// never argues with it).
	if q.demandClass(j) != wire.ProfileDemandClassCoding && q.hasQueuedCoders(j, entry) {
		nonCoders := 0
		for _, id := range occupantJobs(entry) {
			oj, err := q.Get(id)
			if err != nil || oj == nil {
				continue
			}
			if q.demandClass(*oj) != wire.ProfileDemandClassCoding {
				nonCoders++
			}
		}
		if nonCoders >= 1 {
			return false, false, "refusal=concurrency_rank"
		}
	}
	if committed > budget {
		return false, false, factsFor(entry, budget, committed, incoming, incomingMeasured, measured, ceiling, occupants)
	}
	return true, false, factsFor(entry, budget, committed, incoming, incomingMeasured, measured, ceiling, occupants)
}

// factsFor is the shadow line's scalar facts: entry, budget, the measured
// committed sum, the incoming charge and whether it was measured, and the
// occupant charge split (measured vs ceiling fallback). Never a prompt,
// payload or conversation id.
func factsFor(entry string, budget, committed, incoming int, incomingMeasured bool, measured, ceiling, occupants int) string {
	inc := "ceiling"
	if incomingMeasured {
		inc = "measured"
	}
	return "entry=" + entry + " budget=" + shadowFacts(budget) +
		" committed=" + shadowFacts(committed) + " incoming=" + shadowFacts(incoming) + "(" + inc + ")" +
		" occ_measured=" + shadowFacts(measured) + " occ_ceiling=" + shadowFacts(ceiling) + " occupants=" + shadowFacts(occupants)
}

// budgetShadowObserve records the shadow's verdict beside the live gate's for
// one (job, entry) evaluation. It is called from budgetRoom — the ONE method
// both budget call sites (entryHasRoom and the canary's capacityRoom) run —
// so the observation covers every decision the live gate makes. The live
// gate's answer is the authority; this only emits when the two DISAGREE.
func (q *Queue) budgetShadowObserve(j Job, entry string, occupantJobs func(string) []string, liveAdmits bool) {
	if q.shadow == nil || !q.shadow.enabled {
		return
	}
	// Under the measured gate (BudgetMeasured) the live charge IS the measured
	// charge: the two verdicts are identical by construction and a disagreement
	// is impossible, so the witness computes nothing (it observed the ceiling
	// gate's over-charge before the flip; after the flip there is nothing to
	// witness). The shadow stays enabled for the ceiling mode's own observation.
	if q.budgetMeasured {
		return
	}
	admits, unknown, facts := q.budgetShadowRoom(j, entry, occupantJobs)
	if unknown {
		// The shadow could not read what the live gate read; no verdict to
		// compare. Never a guess.
		return
	}
	liveVerdict := "refuse"
	if liveAdmits {
		liveVerdict = "admit"
	}
	shadowVerdict := "refuse"
	if admits {
		shadowVerdict = "admit"
	}
	if liveVerdict == shadowVerdict {
		return // the two gates agree: nothing to observe
	}
	if !q.shadow.shadowDue(j.JobID, shadowVerdict, float64(q.clock.Now().Unix())) {
		return
	}
	q.shadow.log("budget_shadow job=" + j.JobID + " persona=" + j.Persona +
		" live=" + liveVerdict + " shadow=" + shadowVerdict + " " + facts)
}

// shadowFacts is the package's integer formatter (recovery.go's itoa): the
// shadow runs on every budget evaluation and formats its facts with it,
// keeping the hot path allocation-light.
func shadowFacts(n int) string { return itoa(n) }
