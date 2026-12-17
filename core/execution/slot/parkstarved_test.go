package slot

// CO-63d: the park's holds are policy holds, and INV-queue-7 bounds every
// policy hold by the starvation bound. A job the queue offers as starved
// (wire.Dispatched.Starved) passes them, a P1 park included: the queue's own
// sole-P1 hold (residency_deferred) releases at the same bound.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// offerStarved steps one starved offer and reports whether it was admitted.
func (r *graceRig) offerStarved(job, persona string, prio int) bool {
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: job, Persona: persona, Priority: prio, Starved: true}))
	return r.st.phase == PhaseRunning && r.st.runningJobID == job
}

func TestTheParkYieldsToAStarvedJob(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		parkPrio  int
		offerPrio int
		admitted  bool
	}{
		{"weaker work behind a P2 park", 2, 4, true},
		{"equal priority inside the grace", 2, 2, true},
		{"P1 inside the grace", 1, 1, true},
		{"weaker work behind a P1 park, as the queue's sole-P1 hold", 1, 4, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newGraceRig(t, parkGrace)
			r.run(t, "a1", "pa", tc.parkPrio)
			*r.now = r.now.Add(time.Second)
			if got := r.offerStarved("b1", "pb", tc.offerPrio); got != tc.admitted {
				t.Fatalf("admitted=%t (phase %s), want %t", got, r.st.phase, tc.admitted)
			}
			if !tc.admitted {
				r.mu.Lock()
				last := r.acts[len(r.acts)-1]
				r.mu.Unlock()
				if r.lastAck(t) != wire.OfferOutcomeBusy || last.Phase != PhaseActivityBusyPark {
					t.Fatalf("ack %s evidence %q, want busy busy_park", r.lastAck(t), last.Line())
				}
			}
		})
	}
}
