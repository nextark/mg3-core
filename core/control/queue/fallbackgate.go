package queue

import "log"

// Fallback/overflow gate (INV-queue-19).
//
// INV-queue-19: a sub-P1 job (admitted priority != 1, INV-queue-4: the
// ADMITTED value, never a client body field) never FALLS BACK onto a chain
// entry that is busy executing or carries queued P1 demand — the INV-queue-15
// chain walk takes the next chain entry, or the job waits (never failed, never
// terminally held). P1 candidates are exempt: P1 fallback demand is itself the
// demand. When an entry is idle with no P1 demand, background work may use it.
// This is the ported operator rule ("nothing falls back to the device-a if it is
// busy … those should all be lower than p1 while h2o is p1"): background work
// is lower than P1 and must never consume dispatch capacity a P1 job is
// waiting for.
//
// Queued P1 demand for an entry = a QUEUED job with admitted priority 1 whose
// declared card chain includes the entry (it may run there). A P1 job held
// for its named model is demand too: its lane is kept for the moment the
// profile loads (the hold is exactly what once let a sub-P1 job steal the
// lane). Two P1 jobs are no demand, because they cannot come to run
// (2026-12-01: a P1 naming a model nothing served kept a P3 job off an idle
// card for its 30-minute window): one held by its source's breaker
// (INV-queue-18: until release), and one held for a named model on an entry
// the registry says can never serve it — a card without the model in its
// serve set, a remote slot without that profile. An entry the registry does
// not describe is unknown and keeps its demand. A prepared P1 is not queued
// demand (its release publishes it); a running P1 is the entry's busy state,
// not demand.
//
// The busy half is the seam's EntryFree (INV-queue-15: the offer-level local
// truth of an entry executing a job); the queue owns the demand half and peeks
// its durable heap once per dispatch pass. Dispatch order still runs P1 first —
// the ordering guarantee the fallbackgate_test.go behavioral proof pins: a
// queued P1 job always dispatches before any queued sub-P1 job onto a shared
// entry.
//
// The gate extends the INV-queue-15 walk only: the legacy single-offer path
// (a plain CardAdmit seam, or a job with no chain) has no lane model and is
// unchanged. Owner: core/control/queue.

// elasticBand is the lowest band of the 1-5 scale (docs/an internal design note: "batch and
// overnight ... it fills idle cards"). Work at this band is elastic: it uses an
// entry nobody else wants, and it never changes where higher-band work runs.
const elasticBand = 5

// EntryOccupant is an optional extension of EntryAdmit (INV-queue-19
// amendment 2026-11-10, band 5 is elastic): the job occupying a chain entry,
// read from the same local truth as EntryFree. A seam without it reports no
// occupant, and the walk is the plain INV-queue-15/19 walk.
type EntryOccupant interface {
	EntryJob(entry string) (jobID string, ok bool)
}

// EntryOccupants is the optional extension of EntryAdmit for a CONTEXT BUDGET
// (operator 2026-12-05): every job the seam's local truth holds on an entry,
// self-healed of stale marks exactly like EntryLoad. The capacity gate reads it
// to charge the entry's committed context across ALL live occupants — a lane
// running 512K + 256K + 256K (768K total) must refuse a 4th job, which a
// single-occupant read (EntryJob) cannot see. A seam without it reports no
// occupant SET and the budget check fails closed (the entry takes nothing
// beyond the any-occupant gate), exactly like the pre-budget capacity gate.
type EntryOccupants interface {
	// EntryJobs returns the jobIDs of every job currently occupying the entry.
	// It is a cheap, non-blocking read of the seam's local truth.
	EntryJobs(entry string) []string
}

// laneSnapshot is one dispatch pass's fallback-gate state (INV-queue-19): the
// queued-P1 lane demand peeked from the durable heap once per pass.
type laneSnapshot struct {
	demand map[string]bool
	// starved reports the INV-queue-6 starvation yield (policy holds are
	// bounded — INV-queue-7). nil = never starved.
	starved func(Job) bool
	// band reads the admitted band of the job occupying an entry (0 when
	// none or unknown). nil = no occupant seam. Memoized per pass.
	band  func(entry string) int
	bands map[string]int
	// kept is the gate's reason for each job it kept off an entry that was
	// free for it this pass (admit), for the pass's record of why the job
	// waits (waithold.go).
	kept map[string]HoldReason
}

// admit is the gate's answer for an entry that is free for the job: allow,
// then behindElastic. The reason of a no is kept under the job; the first one
// the walk meets stands.
func (s *laneSnapshot) admit(j Job, entry string, chain []string, free func(string) bool) bool {
	var reason HoldReason
	switch {
	case !s.allow(j, entry):
		reason = P1DemandDeferred
	case s.behindElastic(j, entry, chain, free):
		reason = ElasticDeferred
	default:
		return true
	}
	if _, named := s.kept[j.JobID]; !named {
		s.kept[j.JobID] = reason
	}
	return false
}

// behindElastic reports whether entry comes, in the job's chain, after an
// entry that is busy with band-5 work (INV-queue-19 amendment, 2026-11-10).
// Such an entry is about to free and the job outranks whatever waits behind
// it, so a job below band 5 waits for it instead of falling down its chain:
// band-5 filler never pushes higher work onto a worse entry: with the Device-A kept
// busy at band 5, a chain running the Device-A then device-b would otherwise land on device-b's
// 4B. Bounded like every policy hold by the band wait window;
// an unknown occupant holds nothing.
func (s *laneSnapshot) behindElastic(j Job, entry string, chain []string, free func(string) bool) bool {
	if s.band == nil || j.Priority >= elasticBand || (s.starved != nil && s.starved(j)) {
		return false
	}
	for _, earlier := range chain {
		if earlier == entry {
			return false
		}
		if free(earlier) {
			continue
		}
		b, seen := s.bands[earlier]
		if !seen {
			b = s.band(earlier)
			s.bands[earlier] = b
		}
		if b == elasticBand {
			return true
		}
	}
	return false
}

// occupantBand is the band reader behindElastic uses: the occupant's
// admitted priority from this queue's own store (the queue owns priorities).
func (q *Queue) occupantBand(seam CardAdmit) func(entry string) int {
	occ, ok := seam.(EntryOccupant)
	if !ok {
		return nil
	}
	return func(entry string) int {
		id, ok := occ.EntryJob(entry)
		if !ok {
			return 0
		}
		j, err := q.Get(id)
		if err != nil || j == nil || j.Status != StatusRunning {
			return 0
		}
		return j.Priority
	}
}

// fallbackGateDemandUnavailable is the one typed, content-free evidence line
// for an unreadable durable-heap peek (INV-queue-19): exactly one line per
// failed peek so "no P1 demand" is distinguishable from a store failure. The
// reason token is typed vocabulary; the line never carries row content.
const fallbackGateDemandUnavailable = "fallback_gate_demand_unavailable reason=store_unreadable"

// p1LaneDemand peeks the queued P1 lane demand once per dispatch pass (the
// durable-heap read, mg3's `_p1_lane_demand_now`): entry -> true when a
// queued P1 job's declared chain includes the entry. An unreadable store reads
// as no demand (fail-open, INV-queue-19): dispatch order still runs P1 first
// — and emits the one typed evidence line below, so "no P1 demand" is
// distinguishable from a store failure.
func (q *Queue) p1LaneDemand() map[string]bool {
	demand := map[string]bool{}
	rows, err := q.store.listQueued()
	if err != nil {
		log.Print(fallbackGateDemandUnavailable)
		return demand
	}
	now := q.clock.Now()
	nowF := float64(now.Unix())
	for _, j := range rows {
		if j.Status != StatusQueued || j.Priority != 1 {
			continue
		}
		if q.order.breaker != nil && q.order.breaker.held(j, now) {
			continue // cannot run until its source is released: no demand
		}
		named := q.order.namedModelHeld(j)
		for _, entry := range q.order.chainsFor(j) {
			if entry == "" || (named && q.neverServes(entry, j.NamedModel)) {
				continue
			}
			// D40: an unrunnable (named-held) P1's lane reservation stops at
			// its band window. The demand exists to reserve the lane for the
			// moment the named model loads; once the P1 has waited its full
			// W(1) window without running, the reservation is worth less than
			// the sub-P1 work it starves (the same starvation bound the gate's
			// own valve honors). A runnable P1 is never bounded here — it
			// dispatches promptly and its demand is short-lived by design.
			if named && q.order.due(j, entry, nowF) {
				continue
			}
			demand[entry] = true
		}
	}
	return demand
}

// neverServes reports whether the registry says entry can never run model:
// a card whose serve set lacks it (INV-queue-14's cardServes), or a remote
// slot that neither declares it nor registers it as a profile (INV-config-8).
// An entry the registry does not describe answers false: unknown is not
// never.
func (q *Queue) neverServes(entry, model string) bool {
	if c, ok := q.reg.Card(entry); ok {
		return !c.Serves(model)
	}
	if slot, ok := q.reg.Slot(entry); ok {
		_, registered := slot.Profiles()[model]
		return !registered && slot.Model() != model
	}
	return false
}

// allow reports whether the job may dispatch to the chain entry now
// (INV-queue-19). P1 candidates are exempt (P1 fallback demand is itself the
// demand). A sub-P1 job is refused an entry that carries queued P1 demand (the
// busy half is EntryFree, read beside this in Dispatch's eligibility).
func (s *laneSnapshot) allow(j Job, entry string) bool {
	if j.Priority == 1 {
		return true // P1 candidates are exempt
	}
	// INV-queue-6/7 (the 2026-10-30 starvation-valve fix): this gate is a
	// POLICY hold and policy holds are BOUNDED by the band wait window — a
	// sub-P1 job whose wait has reached the bound dispatches despite standing
	// P1 demand. Without the yield, constant P1 traffic starved every sub-P1
	// job indefinitely (live: 52-minute P2 waits behind one queued P1's
	// chain-wide demand) and the bound "was meaningless".
	if s.starved != nil && s.starved(j) {
		return true
	}
	return !s.demand[entry]
}
