package slot

import (
	"context"

	"github.com/nextark/mg3-core/core/wire"
)

// The served-identity clause of INV-execution-8 (CORE_REQUESTS 2026-11-24 R5
// and R4, the persona_n incident: a persona pinned to `card-b-q4` was served by
// model-d on remote-device-b and its result was labeled `card-b-q4`).
//
// On an entry whose served runtime is an OBSERVED fact rather than the
// offer's choice — a remote slot: the device holds what it holds, and for a
// profiled slot that is one of its registered profiles at a time — the
// identity that serves a job is what the admission probe positively observed,
// never the entry's declared anchor. So:
//
//   - the job runs there only when the observed identity is the one the job
//     states for that entry (identityWant): its named model (INV-queue-14),
//     else its `card@model` pin (INV-config-12), else its persona binding
//     when the binding is an identity of that entry. A job that states none
//     (a `current` persona, or a binding the entry cannot serve — Device-A
//     carryover rule 6) runs on whatever the entry serves;
//   - a stated identity the entry can never serve is refused by name (no
//     switch can fix it); a servable one that is not the one serving now is
//     answered busy (phase busy_identity): the queue walks on or keeps the
//     job queued, and the entry's switch machinery may load it — a job is
//     never run on the wrong model and never failed for it;
//   - the run's identity (executed_runtime, the telemetry record's model) is
//     the observed identity (R4), so a model-d-served run reads model-d;
//   - an observation that names no identity admits nothing (busy): an
//     unknown identity is never a match and never a label.
//
// The queue's named-model hold (INV-queue-14) stays the job-level wait; this
// clause is the per-entry gate the hold cannot be (a card's serve set releases
// the hold for the whole chain).

// ServedIdentity is the optional ExecutionClient capability of an entry whose
// served runtime is observed, not chosen (lifecycle.RemoteSlot).
type ServedIdentity interface {
	// ServesIdentity reports whether name is an identity this entry can
	// serve at all: a profiled slot's registered profile names, a
	// profile-free slot's declared runtime key.
	ServesIdentity(name string) bool
	// ObserveIdentity is the typed readiness observation (INV-execution-16)
	// together with the identity serving now: the registered profile NAME
	// the endpoint positively serves, or a profile-free slot's declared key.
	// "" when the observation names none.
	ObserveIdentity(ctx context.Context) (ReadinessState, string)
}

// identityWant resolves the identity a job states for a ServedIdentity entry
// (see the clause above). runtimeKey is the offer's selected runtime (the pin
// when pinned, else the persona binding). refuse is true when the statements
// contradict each other or name an identity the entry can never serve.
func identityWant(si ServedIdentity, named, runtimeKey string, pinned bool) (want string, refuse bool) {
	want = named
	if pinned {
		if want != "" && want != runtimeKey {
			return "", true // the job and the persona's pin name two identities
		}
		want = runtimeKey
	}
	if want == "" && si.ServesIdentity(runtimeKey) {
		want = runtimeKey // the persona binding is a statement about this entry
	}
	if want != "" && !si.ServesIdentity(want) {
		return "", true
	}
	return want, false
}

// admitServedIdentity runs the admission observation of a ServedIdentity
// entry: the typed readiness observation and the identity it names, the gate
// on the job's stated identity, and the run under the observed identity. A
// not-ready observation, an observation naming no identity, or another
// identity than the job states answers busy (never a run on an unverified or
// wrong model); a pending observation that names the identity keeps the
// offer-terminus rule (accepted, the run's own wait rides the rest).
func (a *Actor) admitServedIdentity(st *state, ev *offerEvent, si ServedIdentity) {
	probeCtx, cancel := context.WithTimeout(context.Background(), readinessProbeTimeout)
	observed, identity := si.ObserveIdentity(probeCtx)
	cancel()
	phase := ""
	switch {
	case observed == ReadinessNotReady || identity == "":
		phase = PhaseActivityPreflight
	case ev.wantIdentity != "" && identity != ev.wantIdentity:
		phase = PhaseActivityBusyIdentity
	}
	if phase != "" {
		a.dispatchDied(st, ev.jobID, phase)
		a.emitAck(ev.ack(wire.OfferOutcomeBusy))
		a.releaseAfterFailedAdmission(st, ev.jobID)
		st.phase = PhaseIdle
		a.emit(st)
		return
	}
	ev.runtime = identity
	st.jobRuntime = identity
	if observed == ReadinessPending {
		a.emitRefusal(RefusalNotice{
			JobID: ev.jobID, Class: ClassPending,
			Code: CodeObservationPending, Phase: PhaseObservationHold,
		})
	}
	a.startRun(st, ev)
}
