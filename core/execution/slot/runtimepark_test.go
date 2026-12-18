package slot

// A runtime lease (one the lease API discloses: the host-RAM-excluded an excluded runtime
// class) is idle-held between jobs exactly like a resident hold: the boundary
// parks it for the persona's idle_hold window, same-runtime work joins it with
// no acquire and no reload, and it ends — with its drain first — only when the
// window lapses or a renewal reports the arbiter's yield. Operator 2026-11-11:
// an excluded runtime work is batched, "I dont want to have it reload a lot".

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// batchClient is a card entry serving its resident and one runtime that needs
// its own lease; it counts loads and drains.
type batchClient struct {
	mu     sync.Mutex
	loaded string
	loads  int
	drains int
}

func (c *batchClient) Key() string                    { return "resident" }
func (c *batchClient) Card() string                   { return "card-b" }
func (c *batchClient) Readiness(context.Context) bool { return true }
func (c *batchClient) Release() (DrainProof, error)   { return DrainProof{Proven: true}, nil }
func (c *batchClient) Serves(k string) bool           { return k == "resident" || k == "runtime" }

func (c *batchClient) Complete(context.Context, string, json.RawMessage, string) (ClientResult, error) {
	return ClientResult{Payload: json.RawMessage(`{"ok":true}`)}, nil
}

func (c *batchClient) EnsureRuntime(_ context.Context, k string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded != k {
		c.loads++
		c.loaded = k
	}
	return true
}

func (c *batchClient) DrainRuntime(_ context.Context, k string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded == k {
		c.drains++
		c.loaded = ""
	}
	return nil
}

func (c *batchClient) counts() (loads, drains int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loads, c.drains
}

// batchLease discloses "runtime", grants every acquire and answers renewals
// with renewal.
type batchLease struct {
	acquires, releases int
	renewal            Renewal
}

func (l *batchLease) DisclosesRuntime(k string) bool { return k == "runtime" }
func (l *batchLease) Renew(string) Renewal           { return l.renewal }
func (l *batchLease) Release(string) error           { l.releases++; return nil }

func (l *batchLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	l.acquires++
	return LeaseOutcome{Outcome: wire.OfferOutcomeAccepted, LeaseID: "lease-b"}, nil
}

func (l *batchLease) AcquireRuntime(job string, p int, _ string, payload json.RawMessage) (LeaseOutcome, error) {
	return l.Acquire(job, p, payload)
}

type batchSelector struct{}

func (batchSelector) Select(string, string) (string, bool) { return "runtime", true }

// batchActor builds the actor on a manual clock and returns a step driver that
// runs one job through admission, run and boundary.
func batchActor(t *testing.T, c *batchClient, l *batchLease, now *time.Time) (*Actor, *state, func(job string)) {
	t.Helper()
	a, err := New("slot-b", "card-b", c, Options{
		Lease:       l,
		IdleHoldFor: func(string) time.Duration { return 300 * time.Second },
		Heartbeat:   time.Second,
		Now:         func() time.Time { return *now },
		Log:         func(DeadlineNotice) {},
		Activity:    func(ActivityNotice) {},
		AbortLog:    func(AbortNotice) {},
		OfferAck:    func(wire.OfferAck) {},
		CancelAck:   func(wire.CancelAck) {},
		StateOut:    func(string) {},
		Select:      batchSelector{},
		Quiescence: func(string) (QuiescenceProof, error) {
			return QuiescenceProof{Quiescent: true, IdleSlots: []string{"slot-b"}}, nil
		},
		Completing: func(string, CompletionSignal) error { return nil },
		Failing:    func(string, string, string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "card-b", phase: PhaseIdle}
	start := func(job string) {
		t.Helper()
		a.step(st, offerOf(wire.Dispatched{JobID: job, Persona: "batch", Priority: 3}))
		if st.phase != PhaseRunning || st.runningJobID != job {
			t.Fatalf("%s: phase %s running %q, want it admitted", job, st.phase, st.runningJobID)
		}
	}
	finish := func(job string) {
		t.Helper()
		select {
		case ev := <-a.events:
			a.step(st, ev)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: the run posted no completion", job)
		}
		if st.phase != PhaseIdle {
			t.Fatalf("%s: phase %s after the boundary, want idle", job, st.phase)
		}
	}
	return a, st, func(job string) { start(job); finish(job) }
}

func TestARuntimeLeaseIsIdleHeldLikeAResidentHold(t *testing.T) {
	t.Parallel()

	t.Run("a batch rides one acquire and one load; the lapse drains", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_800_000_000, 0)
		c, l := &batchClient{}, &batchLease{renewal: Renewal{Held: true}}
		a, st, run := batchActor(t, c, l, &now)

		run("job-1")
		run("job-2")
		if loads, drains := c.counts(); l.acquires != 1 || loads != 1 || drains != 0 || l.releases != 0 {
			t.Fatalf("two jobs: acquires=%d loads=%d drains=%d releases=%d, want one acquire, one load, the lease held",
				l.acquires, loads, drains, l.releases)
		}
		if !st.leaseAcquired || st.parkUntil.IsZero() {
			t.Fatal("the boundary must park the runtime lease, not end it")
		}

		now = now.Add(301 * time.Second)
		a.step(st, heartbeatEvent{})
		if _, drains := c.counts(); drains != 1 || l.releases != 1 || st.leaseAcquired {
			t.Fatalf("lapsed park: drains=%d releases=%d held=%v, want the drain then the release",
				drains, l.releases, st.leaseAcquired)
		}
	})

	t.Run("a yield ends it at the job boundary, drain first", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_800_000_000, 0)
		c, l := &batchClient{}, &batchLease{renewal: Renewal{Held: true, Yield: true}}
		a, st, _ := batchActor(t, c, l, &now)

		a.step(st, offerOf(wire.Dispatched{JobID: "job-1", Persona: "batch", Priority: 3}))
		a.step(st, heartbeatEvent{}) // the renewal during the run reports the yield
		select {
		case ev := <-a.events:
			a.step(st, ev)
		case <-time.After(2 * time.Second):
			t.Fatal("the run posted no completion")
		}
		if _, drains := c.counts(); drains != 1 || l.releases != 1 || st.leaseAcquired {
			t.Fatalf("yield: drains=%d releases=%d held=%v, want the boundary to drain then release",
				drains, l.releases, st.leaseAcquired)
		}
	})
}
