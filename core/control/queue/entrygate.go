package queue

import "strings"

// The chain walk's per-entry gate (INV-queue-15 walk, INV-queue-23).
//
// The rank reads a job's first chain entry only (INV-queue-15: the chain
// never affects rank). A job whose first entry is busy falls through to a
// later entry, and on that entry the rank never weighed it against the
// loaded runtime's work: live 2026-11-11, a pinned-chain job (card-1 Q5, then
// card-2 Q4) with the card-1 busy took the card-2 from a queued job of its band
// for the runtime the card-2 held, and the card swapped models inside a band
// ("We NEVER wanna have FIFO causing ABABABAB queue processing").
//
// The gate keeps the rule on the entry a job would actually take, as a walk
// filter: for one pass the walk skips an entry where the job would switch
// the runtime while that entry's loaded runtime has queued work of the
// job's aged band or stronger. The job keeps its place and its age, may take
// another entry of its chain, and goes once no such work is left. Escapes,
// the same as the rank's: a stronger aged band than all of that work, its
// band's window on that entry at the batch's own band (QUEUE_PLAN R4, B11: a
// weaker due job waits for the batch), a band-1 coder turn past its window.
// The batch counts only work that could dispatch on the entry this pass
// (QUEUE_PLAN A.2-9, R9: a fall-through job is never deferred for a batch
// that is itself held).

// entryGate is one dispatch pass's gate state, built from the pass's queued
// rows: what each entry reports loaded and the strongest aged band of the
// queued work for that runtime on it.
type entryGate struct {
	o      *priorityOrderer
	now    float64
	loaded map[string]string
	batch  map[string]int         // entry -> strongest aged band of its loaded runtime's queued work
	canary map[string]canaryDefer // the pass's live canary windows (selectWalk sets it; nil holds nothing)
	// capacityRoom is the dispatch pass's capacity predicate (INV-execution-1
	// as amended): true when the entry has spare concurrency for this job —
	// its live load is under the incoming model's max_concurrent_jobs and the
	// occupant runs the SAME model. When it is true the canary follow-up defer
	// must NOT serialize the job down to one: a capacity-2 model keeps both of
	// its generations concurrent instead of waiting the canary window out. nil
	// (a serial seam, or the non-seam selection path) holds nothing extra and
	// the canary defer behaves exactly as before.
	capacityRoom func(j Job, entry string) bool
	// residency is the pass's residency-defer state (selectWalk sets it; nil
	// holds nothing): the hold is the incumbent's entry, so a job with
	// another free entry in its chain takes that one (B11, 2026-11-17).
	residency   map[string]residencySlot
	why         map[string]HoldReason
	p1          map[string]map[string]HoldReason
	renderBatch map[string]map[string]bool
}

// newEntryGate builds the pass's gate. A row counts toward an entry's batch
// when that entry is in its chain, its runtime there is the loaded one and
// the row could take the entry in this pass. A row that cannot dispatch this
// pass keeps nobody waiting (QUEUE_PLAN A.2-9, R9): a correctness hold (named
// model, source breaker), its refusal cooldown (no live-canary exemption
// here), the deploy drain, an entry the pass's own availability test bars to
// it (eligible: held for its band, barred by a P1 demand or an elastic
// entry) or its runtime demoted on that entry by the entry breaker
// (INV-queue-25; 2026-12-01: a demoted batch kept the job that would have
// swapped the dead runtime out off a free card for its whole band window).
// On a busy entry no row passes and the gate is moot: nothing takes a busy
// entry. A row with no runtime of its own (`current`) runs whatever is
// loaded and is nobody's batch.
func (o *priorityOrderer) newEntryGate(queued []Job, now float64, eligible func(j Job, entry string) bool, capacityRoom func(j Job, entry string) bool) *entryGate {
	g := &entryGate{o: o, now: now, loaded: map[string]string{}, batch: map[string]int{}, why: map[string]HoldReason{}, capacityRoom: capacityRoom}
	if o.runtimeOn == nil {
		return g
	}
	for _, k := range queued {
		if o.namedModelHeld(k) || (o.breaker != nil && o.breaker.held(k, o.clock.Now())) ||
			o.refusalHeld(k, now) || o.drained(k, o.clock.Now()) {
			continue
		}
		for _, e := range o.chainsFor(k) {
			l := g.loadedOn(e)
			if l == "" || o.runtimeOn(k, e) != l || !o.fitsOn(k, e) {
				continue // not that runtime's work here, or it cannot run here (fit.go)
			}
			if !eligible(k, e) || o.entryDemoted(k, e) {
				continue
			}
			band := o.ageOn(k, e, now)
			if b, ok := g.batch[e]; !ok || band < b {
				g.batch[e] = band
			}
		}
	}
	return g
}

// loadedOn reads the entry's reported runtime once per pass.
func (g *entryGate) loadedOn(entry string) string {
	l, ok := g.loaded[entry]
	if !ok {
		l = g.o.profiles.EntryProfile(entry)
		g.loaded[entry] = l
	}
	return l
}

// deferred reports whether the walk skips this entry for the job this pass,
// recording the reason for the pass's hold evidence.
func (g *entryGate) deferred(j Job, entry string) bool {
	if !g.o.fitsOn(j, entry) {
		g.why[j.JobID] = ContextFitDeferred // INV-queue-15's fit clause (fit.go)
		return true
	}
	if j.IsRender() && g.o.p1.renderHeldForP1(entry, float64(g.o.clock.Now().UnixNano())/1e9) {
		g.why[j.JobID] = CanaryFollowupDeferred
		return true
	}
	if g.renderBatch[entry][j.JobID] {
		g.why[j.JobID] = RuntimeGroupDeferred
		return true
	}
	if reason, governed := g.p1[entry][j.JobID]; governed {
		if reason != "" {
			g.why[j.JobID] = reason
		}
		return reason != ""
	}
	if g.p1 != nil && j.Priority == 1 && !j.IsRender() &&
		(g.o.p1.local == nil || g.o.p1.local(entry)) {
		// Availability can change between planning and the chain walk.
		// A newly free card must replan before an unranked P1 can use it.
		g.why[j.JobID] = ModelHeld
		return true
	}
	if g.runtimeGroupDeferred(j, entry) {
		g.why[j.JobID] = RuntimeGroupDeferred
		return true
	}
	// The documented same-model free-slot principle (operator 2026-12-05,
	// amended 2026-12-06): when the entry has spare capacity for this
	// same-model job — live load under the model's max_concurrent_jobs, the
	// occupant runs the SAME model, and the KV budget holds (the
	// busy-but-capable branch of queue.go's entryHasRoom) — the serialization
	// defers must not hold it. The bypass covers BOTH gates: the canary
	// follow-up defer AND the residency / sole-P1 KV-hot hold. A same-model
	// joiner runs in its own engine slot and cannot displace the incumbent's
	// KV, so the sole-P1 chain must not starve it (operator 2026-12-06: a P3
	// coder held residency_deferred ~2h behind a live P1 512K coder with two
	// slots free; the bypass fires only INSIDE the P1-present branch — a
	// different-model waiter, a full entry, an over-budget join or no P1 at
	// all keep the holds exactly as before).
	capacityBypass := g.capacityRoom != nil && g.capacityRoom(j, entry)
	canaryHeld := g.o.canaryFollowupHeld(j, entry, g.now, g.canary)
	if canaryHeld && !capacityBypass {
		g.why[j.JobID] = CanaryFollowupDeferred
		return true
	}
	if entry == g.o.slotFor(j) {
		if g.o.residencyDeferred(j, g.now, g.residency, nil, capacityBypass) {
			g.why[j.JobID] = ResidencyDeferred
			return true
		}
	} else if g.o.p1ChainHeldOn(j, entry, g.now, g.residency, capacityBypass) {
		g.why[j.JobID] = ResidencyDeferred
		return true
	}
	return false
}

// runtimeGroupDeferred is the grouping on a fall-through entry. The first
// entry is the rank's (runtimeStickyRank) and is never gated here, so a
// single-entry job is exactly as before.
func (g *entryGate) runtimeGroupDeferred(j Job, entry string) bool {
	o := g.o
	if o.runtimeOn == nil || entry == "" || entry == o.slotFor(j) {
		return false
	}
	l := g.loadedOn(entry)
	if l == "" {
		return false // nothing loaded: nothing to switch away from
	}
	if j.Priority == 1 && j.IsRender() && strings.HasPrefix(l, RenderRuntimePrefix) {
		return false // the render gate counts only eligible warm P1 renders on this card
	}
	if rt := o.runtimeOn(j, entry); rt == "" || rt == l {
		return false // the loaded runtime's work, or runs whatever is loaded
	}
	b, ok := g.batch[entry]
	if !ok || o.ageOn(j, entry, g.now) < b {
		return false // no batch left, or a stronger band than all of it
	}
	if o.dueReleases(j, entry, b, g.now) {
		return false // INV-queue-6/7, B11: the window releases a job of the batch's band
	}
	if j.Priority == 1 && j.CoderTurn() {
		o.rankMu.Lock()
		lapsed := o.loadedRuntime[entry] == l && o.coderWindowLapsedLocked(entry, g.now)
		o.rankMu.Unlock()
		if lapsed {
			return false // "coder p1 can interrupt a batch"
		}
	}
	return true
}
