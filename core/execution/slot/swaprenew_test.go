package slot

// F7 (CO-10): the admission swap — a unit load that can outlast the arbiter's
// 30 s idle flip — runs on the actor goroutine, so the heartbeat loop cannot
// renew. The lease is renewed in the admitted job's name while the swap runs;
// a swap that ends inside one heartbeat sends none.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// swapClient is batchClient whose load blocks until its swap func returns.
type swapClient struct {
	batchClient
	swap func()
}

func (c *swapClient) EnsureRuntime(ctx context.Context, k string) bool {
	c.swap()
	return c.batchClient.EnsureRuntime(ctx, k)
}

// renewLog grants every acquire, records each renewal's job id and signals it
// on seen.
type renewLog struct {
	mu   sync.Mutex
	jobs []string
	seen chan struct{}
}

func (l *renewLog) Release(string) error { return nil }

func (l *renewLog) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	return LeaseOutcome{Outcome: wire.OfferOutcomeAccepted, LeaseID: "lease-s"}, nil
}

func (l *renewLog) Renew(job string) Renewal {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.jobs = append(l.jobs, job)
	select {
	case l.seen <- struct{}{}:
	default:
	}
	return Renewal{Held: true}
}

func (l *renewLog) renewals() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.jobs...)
}

// admitThroughSwap offers job-1 to an actor whose runtime load runs swap and
// returns the renewals the lease saw.
func admitThroughSwap(t *testing.T, heartbeat time.Duration, swap func(*renewLog)) []string {
	t.Helper()
	l := &renewLog{seen: make(chan struct{}, 2)}
	c := &swapClient{swap: func() { swap(l) }}
	now := time.Unix(1_800_000_000, 0)
	a, err := New("slot-s", "card-b", c, Options{
		Lease:     l,
		Heartbeat: heartbeat,
		Now:       func() time.Time { return now },
		Log:       func(DeadlineNotice) {},
		Activity:  func(ActivityNotice) {},
		AbortLog:  func(AbortNotice) {},
		OfferAck:  func(wire.OfferAck) {},
		CancelAck: func(wire.CancelAck) {},
		StateOut:  func(string) {},
		Select:    batchSelector{},
		Quiescence: func(string) (QuiescenceProof, error) {
			return QuiescenceProof{Quiescent: true, IdleSlots: []string{"slot-s"}}, nil
		},
		Completing: func(string, CompletionSignal) error { return nil },
		Failing:    func(string, string, string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "card-b", phase: PhaseIdle}
	a.step(st, offerOf(wire.Dispatched{JobID: "job-1", Persona: "batch", Priority: 3}))
	if st.phase != PhaseRunning || st.runningJobID != "job-1" {
		t.Fatalf("phase %s running %q, want job-1 admitted", st.phase, st.runningJobID)
	}
	return l.renewals()
}

func TestAdmissionSwapRenewsTheLeaseInTheJobsName(t *testing.T) {
	t.Parallel()

	t.Run("a load spanning heartbeats renews naming the offered job", func(t *testing.T) {
		t.Parallel()
		const hb = 10 * time.Millisecond
		got := admitThroughSwap(t, hb, func(l *renewLog) {
			// The load lasts until two renewals land, bounded far past them.
			bound := time.After(100 * hb)
			for i := 0; i < 2; i++ {
				select {
				case <-l.seen:
				case <-bound:
					return
				}
			}
		})
		if len(got) < 2 {
			t.Fatalf("renewals during the load = %v, want at least two", got)
		}
		for _, job := range got {
			if job != "job-1" {
				t.Fatalf("renewals during the load = %v, want each to name job-1", got)
			}
		}
	})

	t.Run("a swap inside one heartbeat renews nothing", func(t *testing.T) {
		t.Parallel()
		if got := admitThroughSwap(t, time.Hour, func(*renewLog) {}); len(got) != 0 {
			t.Fatalf("renewals = %v, want none", got)
		}
	})
}
