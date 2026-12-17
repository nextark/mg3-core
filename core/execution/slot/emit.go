package slot

import (
	"strconv"

	"github.com/nextark/mg3-core/core/wire"
)

// emitAck answers a dispatched offer (INV-execution-1, INV-queue-8 taxonomy).
// Acks are observations: their delivery is the adapter's contract (the queue
// re-offers an un-acked job), so the actor never blocks or retries on them.
// This is the documented drop path for an ack the adapter cannot deliver.
func (a *Actor) emitAck(ack wire.OfferAck) {
	a.offerAck(ack)
}

// emitRefusal delivers the typed classified-failure / pending-observation
// evidence (INV-execution-15/16) to the RefusalLog sink: the
// `refusal_class=hard|transient|pending` log line, once per observation. It
// is diagnostic only — the durable job.error and the hold behaviour never
// depend on it (Options.RefusalLog documents the nil-sink choice).
func (a *Actor) emitRefusal(n RefusalNotice) {
	if a.refusalLog != nil {
		a.refusalLog(n)
	}
}

// emitActivity delivers one typed activity observation (INV-execution-17) to
// the Activity seam: the real-work activity clock's feed. Required at
// construction — an observation is policy feed and is never silently dropped.
func (a *Actor) emitActivity(n ActivityNotice) {
	a.activity(n)
}

// dispatchDied records one dispatched offer that died before its generation
// committed (INV-execution-17): a PHANTOM observation — never activity, so
// never a clock refresh. The evidence line (`idle_clock_refresh=phantom-
// ignored job=… phase=…`) keeps doomed dispatch spam one grep away from real
// console activity (the mg3 phantom-clock incident).
func (a *Actor) dispatchDied(st *state, jobID, phase string) {
	a.emitActivity(ActivityNotice{
		JobID: jobID, Kind: ActivityPhantom, Phase: phase, At: a.now(),
	})
}

// emitAbort delivers the typed cooperative-abort evidence (D1/D2) to the
// AbortLog sink: `cancel_abort_accepted` / `deadline_abort`, once per event.
// Required at construction — the abort events are never silently dropped.
func (a *Actor) emitAbort(n AbortNotice) {
	a.abortLog(n)
}

// emit publishes the slot-actor state JSON (INV-execution-1). A serialization
// failure is published as an explicit state_error record, never as a fake
// empty state: a failed observation must be distinguishable from a valid one.
func (a *Actor) emit(st *state) {
	js, err := st.asJSON(a.slotID)
	if err != nil {
		js = `{"state_error":"slot_state_serialize","slot_id":` + strconv.Quote(a.slotID) +
			`,"error":` + strconv.Quote(err.Error()) + `}`
	}
	a.stateOut(js)
	a.emitSlotState(st)
}

// emitSlotState delivers the typed phase snapshot of the same state change
// (the L311 disclosed wire exposure, slot.state): the running job id rides
// the running phase; every other phase carries none (an idle report's
// absence IS the data). The sink is optional — nil never blocks the actor
// (the state JSON stays the floor). The emit cadence is state-change driven
// (the heartbeat never emits), so no dedup is needed at this site.
//
// The snapshot carries the attempt-scoped reconcile's evidence (review
// 2026-12-11 blocker 2, CORE_REQUESTS 2026-12-11 L322): the actor's monotonic
// Revision (the freshness guard — the control ignores a report whose revision
// does not advance), its Epoch (the old-incarnation guard) and the
// DepartedJobID of the attempt that just ended (the departed-attempt identity
// the control terminalizes — an idle report names the ONE attempt whose row it
// releases, so a later accept's row is never touched). The revision advances on
// EVERY emit (the snapshot is the actor's ordered state history); the departed
// id is stamped at the departure and cleared once reported.
func (a *Actor) emitSlotState(st *state) {
	if a.stateSink == nil {
		return
	}
	a.revision++
	var jobID string
	if st.phase == PhaseRunning && st.runningJobID != "" {
		jobID = st.runningJobID
	}
	departed := a.departed
	// The departed id is reported ONCE (the next report after the departure
	// carries it; clearing here keeps a later idle report a no-op, never a
	// second terminalize of an attempt that already landed).
	a.departed = ""
	a.stateSink(wire.SlotState{
		Entry:         a.entry,
		Phase:         string(st.phase),
		JobID:         jobID,
		At:            float64(a.now().UnixNano()) / 1e9,
		Revision:      a.revision,
		Epoch:         a.epoch,
		DepartedJobID: departed,
	})
}
