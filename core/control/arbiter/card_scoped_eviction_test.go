package arbiter

import (
	"slices"
	"testing"
	"time"
)

// Only the services on the requested card are evicted; a live render on the
// unrelated card cannot make that unleased service immune to eviction.
func TestFablePeerLeaseDoesNotBarCardScopedEviction(t *testing.T) {
	f := newLedgerArb(t, reserve4)
	f.avail, f.extUp, f.extAnon = 55*gib, true, 2*gib
	other := render(thirdCard, "gpu-persona-a-peer", "picture", 2, 8*gib)
	if got := f.a.Acquire(other); got.State != "granted" {
		t.Fatalf("peer render: %+v", got)
	}
	comfy := &cardComfy{on: map[string]bool{fixtureCard: true, thirdCard: true}}
	f.a.SetCardEviction(comfy.computesOn, comfy.stopOn)
	f.a.SetBlockingProcsProbe(func(card string) (int, error) {
		if up, _ := comfy.computesOn([]string{card}); up {
			return 1, nil
		}
		return 0, nil
	})
	excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 1, 1000)
	got := f.a.Acquire(excluded_runtime)
	if got.State != refusalKindHostLock {
		t.Fatalf("an excluded runtime waits for exact-card drain: %+v", got)
	}
	deadline := time.Now().Add(time.Second)
	for {
		f.a.mu.Lock()
		active := f.a.evicting
		f.a.mu.Unlock()
		if !active || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	comfy.mu.Lock()
	stops := slices.Clone(comfy.stopped)
	peerUp := comfy.on[thirdCard]
	comfy.mu.Unlock()
	if len(stops) != 1 || !slices.Equal(stops[0], []string{fixtureCard}) {
		t.Fatalf("unleased needed-card Comfy must be stopped despite unrelated peer lease; stops=%v outcome=%s", stops, f.a.managedOutcome[excluded_runtime.Card+"|"+excluded_runtime.Owner+"|"+excluded_runtime.JobID])
	}
	if !peerUp {
		t.Fatal("peer render service was interrupted")
	}
}

func TestFableCardScopedEvictionProtectsNeededLeaseAndUnknownAuthority(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(sprintf("unknown-%v", unknown), func(t *testing.T) {
			f := newLedgerArb(t, reserve4)
			f.avail, f.extUp = 55*gib, true
			held := render(fixtureCard, "gpu-persona-a-owned", "picture", 2, 8*gib)
			if got := f.a.Acquire(held); got.State != "granted" {
				t.Fatalf("grant: %+v", got)
			}
			comfy := &cardComfy{on: map[string]bool{fixtureCard: true}}
			f.a.SetCardEviction(comfy.computesOn, comfy.stopOn)
			if unknown {
				if err := f.a.store.db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if f.a.evictsUnleasedOn([]string{fixtureCard}) {
				t.Fatal("needed card protected by a live lease or unknown authority must not evict")
			}
			comfy.mu.Lock()
			defer comfy.mu.Unlock()
			if len(comfy.stopped) != 0 {
				t.Fatalf("unexpected stops: %v", comfy.stopped)
			}
		})
	}
}
