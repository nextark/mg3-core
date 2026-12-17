package queue

// Named-model hold (INV-queue-14).
//
// INV-queue-14: a job that names a model waits in a correctness hold
// (`named_model_not_loaded`) for exactly that profile and is never
// dispatched-then-failed at preflight. The queue owns the hold; the readiness
// fact — which registered profile is loaded on the slot the job targets — is
// read from the execution/remote-slot side through the injected
// ProfileReadiness seam below (the same local-truth injection style as the
// offer seams CardAdmit/EntryAdmit and the warm/runtime provider). The queue
// imports no execution package (D15); tests fake the seam and no live service
// is involved.
//
// The comparison is exact and opaque: the job's named model and the seam's
// loaded registered-profile identity are opaque keys (INV-config-5),
// compared, never interpreted — no model-name literal appears in this
// package. Unknown is never a match: an unwired seam, an unresolvable slot,
// or an empty loaded profile all read as "not that profile", so a named-model
// job HOLDS (fail-closed). Dispatching it on unknown readiness is exactly the
// banned dispatched-then-failed-at-preflight behavior, and the hold's named
// unblock condition is positively verified readiness (INV-execution-9's
// "positive probe, never 'started'" discipline), never an absence of
// evidence. A job that names no model is unaffected: the predicate
// short-circuits and no hold exists.
//
// Like the delegate-cap hold (INV-queue-11) the enforcement is in selectNext:
// the job is skipped, never refused at admission, stays durable queued, and
// while held it takes no continuation reorder or grace (INV-queue-13: a
// preference that cannot dispatch must not delay peers that can). The hold is
// a pure eligibility filter — it never enters the rank key (pure priority
// §5b), so it cannot reorder peers — and it is a correctness hold: the
// band wait window never releases it (INV-queue-7, INV-queue-6).

// ProfileReadiness is the injected named-model/profile readiness seam
// (INV-queue-14): the execution/remote-slot side's report of which registered
// profile is loaded on the slot a job targets. It is exported because callers
// wire the production provider (and tests fake it); identities are opaque
// data, compared never interpreted.
type ProfileReadiness interface {
	// LoadedProfile returns the opaque identity of the registered profile
	// currently loaded on the slot the given job targets (the exact profile),
	// or "" when none is loaded or the slot is unknown. "" never satisfies a
	// named model (fail-closed hold).
	LoadedProfile(job Job) string
	// EntryProfile returns the opaque identity of the profile reported loaded
	// on exactly this chain entry, or "" when it reports none or is unknown.
	// The runtime grouping (INV-queue-23) reads it per entry; LoadedProfile's
	// chain resolution is the named-model hold's question, not this one.
	EntryProfile(entry string) string
}

// nilProfileReadiness is the unwired seam: every resolution is unknown, so a
// named-model job holds and a job without a named model is unaffected.
type nilProfileReadiness struct{}

func (nilProfileReadiness) LoadedProfile(Job) string   { return "" }
func (nilProfileReadiness) EntryProfile(string) string { return "" }

// namedModelHeld reports whether the job must wait in the
// named_model_not_loaded correctness hold (INV-queue-14). A job that names no
// model is never held; the band wait window is not consulted (correctness
// holds never yield).
//
// AMENDED 2026-10-30 (the cold-card deadlock): the hold releases when the job
// can ACTUALLY RUN its named profile on some chain entry:
//
//   - a registry card entry whose serve set (resident + swappable peers —
//     config.Card.ServeSet, the ONE definition the execution actor's
//     RuntimeSet gate shares) contains the named model dispatches NOW: the
//     actor's EnsureRuntime materializes or swaps to exactly that profile at
//     admission (bounded; a failed ensure answers busy and the job stays
//     queued — the never-dispatched-then-failed promise is the actor's);
//   - every other entry keeps the original loaded-ness rule: the job waits
//     for exactly its registered profile to be reported loaded (a remote
//     device's switch is not admission's to command).
//
// Holding on loaded-ness alone DEADLOCKED cold cards: the only local load
// trigger is admission itself, so a dead or unloaded backend held every named
// job forever (2026-10-30 live incident: all card-b-q4 work wedged behind one
// dead child; the demand/switch machinery covers remote entries only).
//
// The hold is JOB-level: a card's serve set releases it for the whole chain,
// so it never decides which ENTRY may run the named profile. That per-entry
// gate is the execution admission's (INV-execution-8's served-identity
// clause, CORE_REQUESTS 2026-11-24 R5): the offer carries the named model
// (wire.Dispatched.NamedModel) and an entry observed serving another profile
// answers busy, so the walk moves on or the job stays queued — the 2026-11-24
// persona_n job released here by the local card-2's serve set ran on device-b's model-d.
func (o *priorityOrderer) namedModelHeld(j Job) bool {
	if j.NamedModel == "" {
		return false // names no model: unaffected, no hold
	}
	if o.cardServes != nil {
		for _, entry := range o.chainsFor(j) {
			if o.cardServes(entry, j.NamedModel) {
				return false // serveable now: dispatch; the actor ensures the exact profile
			}
		}
	}
	return o.profiles.LoadedProfile(j) != j.NamedModel // exact profile; "" never matches
}
