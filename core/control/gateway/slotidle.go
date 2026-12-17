package gateway

import (
	"github.com/nextark/mg3-core/core/wire"
)

// The slot-idle sink (CORE_REQUESTS 2026-12-09 L311): the control-side
// consumer of the disclosed slot.state wire exposure. The slot actor's phase
// reports arrive at the listener's routeFrame as wire.SlotState; the sink
// keeps the LAST report per entry (the snapshot-replaces-previous idiom of
// profile.state — the stream's at-least-once delivery stays idempotent) and
// triggers the reconcile half (recovery.go's reconcileSlotIdle) on an idle
// report.
//
// The reconcile is TRIGGERED, never swept: the idle report itself is the
// trigger (the row's "within one slot report" — not a periodic sweep), and
// the boot/reconnect reconcileRunning stays untouched. A report for an entry
// with no running mark is a no-op (nothing to reconcile — never an error:
// the report is at-least-once and replays).

// slotIdleCode/slotIdleMsg are the named terminal reason the reconcile
// writes (INV-queue-9's strict recovery naming: the row is retained, never
// deleted, never laundered into done).
const (
	slotIdleCode = "slot_idle_no_terminal"
	slotIdleMsg  = "entry %s reported idle with no running job"
)

// noteSlotState routes one slot.state frame into the sink: the report
// replaces the entry's last one, and an idle report triggers the reconcile.
func (s *StreamListener) noteSlotState(st wire.SlotState) {
	s.slotIdleMu.Lock()
	s.lastSlot[st.Entry] = st
	s.slotIdleMu.Unlock()
	if st.Phase == "idle" {
		s.reconcileSlotIdle(st)
	}
}
