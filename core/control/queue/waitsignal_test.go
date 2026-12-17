package queue

import (
	"sync"
	"testing"
	"time"
)

// THE signal_demand PORT's behavioral pins (the original: _lease_wait.py
// publish_demand -> arbiter.signal_demand -> _write_card_demand/waiters.updated
// — the queue's own demand is CONTINUOUS and independent of any acquire
// attempt). Live failure 2026-10-31: a queued job whose entry busy-acked
// before acquiring never became demand, wait_claims sat empty, and a weaker
// external actor stole the freed card over a queued stronger job at a render
// boundary.

// recordLedger records the general waiting-claim signals (the seam's new half).
type recordLedger struct {
	mu        sync.Mutex
	signals   map[string]int
	withdrawn map[string]int
}

func (l *recordLedger) LiveOwnerProof(j Job) string                        { return "" }
func (l *recordLedger) PublishDemand(entry string, rows []DemandRow) error { return nil }
func (l *recordLedger) WithdrawDemand(entry string, jobIDs []string) error { return nil }
func (l *recordLedger) SignalWait(entry, jobID string, p int, u string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.signals[entry+"|"+jobID]++
	return nil
}
func (l *recordLedger) WithdrawWait(entry string, jobIDs []string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range jobIDs {
		l.withdrawn[entry+"|"+id]++
	}
	return nil
}

func TestSignalWaitPublishesEveryQueuedJobsDemand(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{
		"model-coding": {"GPU-A", "GPU-B"},
		"bg.bg":     {"GPU-B"},
	})
	l := &recordLedger{signals: map[string]int{}, withdrawn: map[string]int{}}
	q.demand = l

	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 1)
	j2 := admitLabeled(t, q, "service:b", "bg.bg", "chat.interactive", 3)
	q.syncDemand()

	// Every queued job's demand lands on EVERY entry of its chain (the job
	// will occupy one of them) — without any offer or acquire attempt.
	if l.signals["GPU-A|"+j1] != 1 || l.signals["GPU-B|"+j1] != 1 {
		t.Fatalf("job1 demand must land on every chain entry, got %+v", l.signals)
	}
	if l.signals["GPU-B|"+j2] != 1 {
		t.Fatalf("job2 demand must land on its chain entry, got %+v", l.signals)
	}
	// Delta: a re-sync inside the refresh window does not re-signal.
	q.syncDemand()
	if l.signals["GPU-A|"+j1] != 1 {
		t.Fatalf("re-sync within the refresh window must not re-signal, got %d", l.signals["GPU-A|"+j1])
	}
	// THE RENEWABLE CLAIM: past the refresh window the signal RENEWS (the
	// the original's ts renewal — the claim's freshness clock extends while the
	// work waits, so the handoff fence never lapses).
	clk.Advance(waitSignalRefresh + time.Second)
	q.syncDemand()
	if l.signals["GPU-A|"+j1] != 2 {
		t.Fatalf("a stale signal must renew, got %d", l.signals["GPU-A|"+j1])
	}
	// A dispatched job stops waiting: its demand withdraws (on EVERY chain
	// entry) and never renews. The pick is the rank's (j1: P1 first).
	seam := newChainSeam()
	id, out := dispatchChain(t, q, seam)
	if out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, accepted)", id, out, j1)
	}
	q.syncDemand()
	clk.Advance(2 * waitSignalRefresh)
	q.syncDemand()
	if l.withdrawn["GPU-A|"+j1] == 0 || l.withdrawn["GPU-B|"+j1] == 0 {
		t.Fatalf("a dispatched job's demand must withdraw on every entry, got %+v", l.withdrawn)
	}
	if l.signals["GPU-A|"+j1] != 2 {
		t.Fatalf("a dispatched job must never re-signal, got %d", l.signals["GPU-A|"+j1])
	}
	// j2 still waits: its demand keeps renewing (the fence outlives parks).
	if l.signals["GPU-B|"+j2] < 2 {
		t.Fatalf("a waiting job's demand must keep renewing, got %d", l.signals["GPU-B|"+j2])
	}
	// A job cancelled while queued stops waiting at the cancel itself (the
	// cancel route's Queue.Cancel; CO-66c: the arbiter withdraws every claim
	// for it there, the slot's included).
	if _, err := q.Cancel(j2); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if l.withdrawn["GPU-B|"+j2] != 1 {
		t.Fatalf("a cancelled queued job's demand must withdraw at the cancel, got %+v", l.withdrawn)
	}
}
