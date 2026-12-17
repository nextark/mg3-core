package arbiter

// The coder's grace belongs to the coder. Operator 2026-11-01: "persona_a ...
// finishes job and yields to same prio. But coder keeps grace"; 2026-10-31:
// "Coder P1 vs Persona-A P1 — coder always wins, but the current persona_a job
// finishes". A coder turn is a job that carries a conversation session. Until
// 2026-11-09 the privilege was keyed on "managed runtime", so persona_a's own
// sessionless persona-i-vision tagger lane held the card-2 against persona_a's
// equal-priority scene-frame render for as long as its jobs kept coming.
// A sessionless managed job finishes and yields to an equal-priority external
// waiter at its boundary, exactly like an external holder does.

// SetCoderTurnReporter installs the queue's "is this job a coder turn" lookup.
// nil keeps every managed job's grace (the composition decides; an unwired
// plane never strips the coder's grace).
func (a *Arbiter) SetCoderTurnReporter(fn func(jobID string) bool) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	a.coderTurn = fn
}

// managedGrace reports whether a managed lease working jobID keeps the coder's
// same-priority grace. Only the coder's own turns do: a lease whose job is
// unknown (the reporter says so) or names no job at all (a park) is BATCH, not
// coder (docs/BATCH_RELEASE_PLAN.md item 2, R2): batch work earns no warm hold,
// so an unattributed job's activity must not keep the card hot like his coding
// session.
//
// The two unknowns are handled separately (the 2026-11-26 ruling):
//   - an empty job id (a park names no job) is BATCH — the R2 suspect. Until the
//     fix an empty id read as coder, and a park's activity held the card against
//     the next job. This is the case the ruling fixes.
//   - an UNWIRED plane (the reporter is nil) is a test/composition default and
//     keeps the grace ("an unwired plane never strips the coder's grace"). It is
//     unreachable in production: wiring.go always installs the reporter, so the
//     nil path exists only for the arbiter's own un-wired test planes. Keeping it
//     grace means the ten existing nil-reporter tests (boundary_yield,
//     jobbookkeeping, resident_flip, externalhold, perscope, queuedemand,
//     excludedpeer) stay unmodified (R5).
func (a *Arbiter) managedGrace(jobID string) bool {
	if a.coderTurn == nil {
		return true // unwired plane: the composition decides; never strip the grace
	}
	if jobID == "" {
		return false // unattributed (a park): unknown is batch (the 2026-11-26 ruling), not coder
	}
	return a.coderTurn(jobID)
}
