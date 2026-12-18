package slot

import (
	"context"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

type refusedStartClient struct {
	batchClient
	attempts, observations int
}

func (c *refusedStartClient) EnsureRuntime(context.Context, string) bool {
	c.attempts++
	return false
}

func (c *refusedStartClient) Readiness(context.Context) bool {
	c.observations++
	return false
}

func TestFailedStartReleasesTheGrantedLeaseWithoutReprobing(t *testing.T) {
	t.Parallel()
	c := &refusedStartClient{}
	l := &batchLease{}
	var ack wire.OfferAck
	a, err := New("slot-b", "card-b", c, Options{
		Lease: l, Heartbeat: time.Second,
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
		Log: func(DeadlineNotice) {}, Activity: func(ActivityNotice) {}, AbortLog: func(AbortNotice) {},
		OfferAck: func(out wire.OfferAck) { ack = out }, CancelAck: func(wire.CancelAck) {}, StateOut: func(string) {},
		Select:     batchSelector{},
		Quiescence: func(string) (QuiescenceProof, error) { return QuiescenceProof{Quiescent: true}, nil },
		Completing: func(string, CompletionSignal) error { return nil },
		Failing:    func(string, string, string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "card-b", phase: PhaseIdle}
	a.step(st, offerOf(wire.Dispatched{JobID: "failed-start", Persona: "batch", Priority: 3}))
	if c.attempts != 1 || c.observations != 0 || ack.Outcome != wire.OfferOutcomeBusy ||
		l.acquires != 1 || l.releases != 1 || st.leaseAcquired || st.runningJobID != "" {
		t.Fatalf("attempts=%d observations=%d ack=%+v acquired=%d released=%d held=%v run=%s", c.attempts, c.observations, ack, l.acquires, l.releases, st.leaseAcquired, st.runningJobID)
	}
}
