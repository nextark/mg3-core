package queue

// Test seam (external test packages only).
//
// FailCasOnceForTest injects ONE transient store-write failure on the queue's
// CAS path (review 2026-12-11 blocker 2, CORE_REQUESTS 2026-12-11
// L322). The next cas write fails once with ErrInjectedStore and the flag
// clears, so the write succeeds on retry. It exists so an external contract
// test can prove the slot-idle reconcile treats a transient store error on its
// attempt-scoped terminalize as RETRYABLE — it keeps the busy mark for the next
// report instead of silently losing the mark or the row. The production path
// never sets it.

// FailCasOnceForTest arranges for the queue's next CAS write to fail once with
// a transient error (ErrInjectedStore), then clear.
func (q *Queue) FailCasOnceForTest() {
	q.store.mu.Lock()
	q.store.failCasOnce = true
	q.store.mu.Unlock()
}

// FailRunningCASOnceForTest arranges for the queue's next ATTEMPT-SCOPED running
// terminalize (FailRunning's `status='running' AND executed_entry=?` CAS) to fail
// once with a transient error (ErrInjectedStore), then clear — the TARGETED form
// of FailCasOnceForTest (review 2026-12-11 blocker 2). It injects on
// EXACTLY the slot-idle reconcile's terminalize, never on an unrelated accept's
// markRunning or a queued CAS, so a test proves the reconcile treats the
// transient failure as retryable (keeps the mark) without the injection landing
// on some other write first.
func (q *Queue) FailRunningCASOnceForTest() {
	q.store.mu.Lock()
	q.store.failRunningCASOnce = true
	q.store.mu.Unlock()
}
