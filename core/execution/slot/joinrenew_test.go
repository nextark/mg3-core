package slot

// A job that joins a parked lease asks the arbiter first (CO-60 remainder (a)).
// The park is a courtesy cache whose end the arbiter reports on a renewal
// (INV-execution-20); until 2026-11-13 a join carried its job on the held lease
// with no lease call, so a job offered between a stronger claim's arrival and
// the next heartbeat ran past it (2026-11-10 04:52:00: card-b-q4 started 0.16 s
// after a `lease_end` with a P1 claim standing).

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// arbiterLease answers renewals and acquires as the arbiter would, and records
// the job each renewal names.
type arbiterLease struct {
	mu       sync.Mutex
	renewal  Renewal
	acquire  string
	renewed  []string
	acquires int
	releases int
}

func (l *arbiterLease) Renew(job string) Renewal {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.renewed = append(l.renewed, job)
	return l.renewal
}

func (l *arbiterLease) Release(string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releases++
	return nil
}

func (l *arbiterLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.acquires++
	return LeaseOutcome{Outcome: l.acquire, LeaseID: "lease-j"}, nil
}

// joinRig is the park grace rig over the arbiterLease: one A job run and parked.
func joinRig(t *testing.T) (*graceRig, *arbiterLease) {
	t.Helper()
	r := newGraceRig(t, 0)
	l := &arbiterLease{renewal: Renewal{Held: true}, acquire: wire.OfferOutcomeAccepted}
	r.a.lease = l
	r.run(t, "a1", "pa", 2)
	if !r.parked() || l.acquires != 1 {
		t.Fatalf("parked=%v acquires=%d, want the a1 lease parked", r.parked(), l.acquires)
	}
	l.renewed = nil
	return r, l
}

func TestAJoinThatTheArbiterWouldYieldDoesNotStart(t *testing.T) {
	t.Parallel()
	for name, renewal := range map[string]Renewal{
		"a stronger claim stands": {Held: true, Yield: true, YieldPriority: 1},
		"the lease is gone":       {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, l := joinRig(t)
			l.renewal = renewal
			l.acquire = wire.OfferOutcomeBusy // the arbiter's waiter bar refuses the new job
			if r.offer("a2", "pa", 2, "") {
				t.Fatal("a2 started on the parked lease past the arbiter's answer")
			}
			if r.lastAck(t) != wire.OfferOutcomeBusy {
				t.Fatalf("ack %s, want busy", r.lastAck(t))
			}
			if len(l.renewed) != 1 || l.renewed[0] != "a2" {
				t.Fatalf("renewals %v, want one naming a2 before the join", l.renewed)
			}
			if l.releases != 1 || l.acquires != 2 || r.st.leaseAcquired {
				t.Fatalf("releases=%d acquires=%d held=%v, want the park ended and a fresh acquire asked",
					l.releases, l.acquires, r.st.leaseAcquired)
			}
		})
	}
}

func TestAJoinTheArbiterHoldsStaysAJoin(t *testing.T) {
	t.Parallel()
	r, l := joinRig(t)
	if !r.offer("a2", "pa", 2, "") {
		t.Fatalf("phase %s, want a2 joined", r.st.phase)
	}
	if len(l.renewed) != 1 || l.renewed[0] != "a2" || l.acquires != 1 || l.releases != 0 {
		t.Fatalf("renewals %v acquires=%d releases=%d, want one renewal naming a2 and no new acquire",
			l.renewed, l.acquires, l.releases)
	}
	if _, la, _ := r.c.snapshot(); la != 1 {
		t.Fatalf("loads of A = %d, want the warm runtime kept", la)
	}
}
