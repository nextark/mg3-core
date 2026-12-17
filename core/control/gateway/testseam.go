package gateway

import "github.com/nextark/mg3-core/core/control/queue"

// Test seam (external test package only).
//
// RegisterGenerationForTest binds a generation row to a queued queue job so the
// external contract tests can drive a generation in a known state (released,
// terminal, interrupted) without performing a full HTTP admit. In production the
// same row is written by admission (admission.go: gen.upsert). It never mints a
// queue job; it only writes the durable generation row.

// RegisterGenerationForTest inserts (upserts) one generation row.
func (s *Server) RegisterGenerationForTest(g Generation, now float64) error {
	return s.gen.upsert(g, now)
}

// SetAdmitSeamForTest replaces the queue's Admit call with fn (failure
// injection; external contract tests only, nil in production). It exists so a
// test can drive the admission decision to a state the real queue will not
// produce and assert the gateway's guard against it — the negative half of
// INV-gateway-3's "a non-idempotent enqueue accepts only the `queued` state"
// clause. The injected result reaches the exact decision branch under test;
// the paired positive half runs against the real queue.
func (s *Server) SetAdmitSeamForTest(fn func(queue.AdmitInput) queue.AdmitResult) {
	s.admitSeam = fn
}

// SetOfferSeamForTest installs fn as the listener's mid-offer window seam
// (REWORK F1's stamp-window regression; external contract tests only, nil in
// production). offer() runs it under the entry's transition lock, AFTER the
// generation stamp read (the count the offer is decided against) and BEFORE
// the pending bookkeeping — the window a terminal landing between the stamp
// read and the re-read used to slip through. The seam never changes the
// offer's own discipline — it only opens the window the terminal would land
// in on its own.
func (s *StreamListener) SetOfferSeamForTest(fn func()) {
	s.offerSeamMu.Lock()
	s.offerSeam = fn
	s.offerSeamMu.Unlock()
}

// runOfferSeam runs the installed mid-offer window seam (nil in production:
// inert). offer() calls it under the entry's transition lock.
func (s *StreamListener) runOfferSeam() {
	s.offerSeamMu.Lock()
	fn := s.offerSeam
	s.offerSeamMu.Unlock()
	if fn != nil {
		fn()
	}
}

// SetSlotIdleSinkForTest installs fn as the listener's slot-idle terminal
// observation seam (review 2026-12-11 blocker 2, CORE_REQUESTS
// 2026-12-11 L322; external contract tests only, nil in production). The
// slot-idle reconcile's attempt-scoped terminalize records each terminalized
// (jobID, entry) here on durable success, so a test can assert the scoped
// terminalize deterministically (the "confirmed zombie fails exactly once"
// acceptance) without polling the durable row. It never changes the terminalize
// itself — the durable row and generation remain the evidence.
func (s *StreamListener) SetSlotIdleSinkForTest(fn func(jobID, entry string)) {
	s.slotIdleSinkMu.Lock()
	s.slotIdleTerminalSink = fn
	s.slotIdleSinkMu.Unlock()
}
