package arbiter

// A warm, unleased Comfy in the way of an excluded grant is stopped only on
// the cards the grant needs (system/excluded_runtime/TODO.md, HANDOVER §5.6 "Per-card
// Comfy eviction"): until 2026-11-17 the arbiter stopped both Comfy services,
// so the card-2's image Comfy went down whenever the card-1's was in the way.

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// cardComfy is the fake external runtime: a service per card, the cards each
// stop was asked for, and whether the whole-runtime stop ran.
type cardComfy struct {
	mu      sync.Mutex
	on      map[string]bool
	stopped [][]string
	whole   bool
}

func (c *cardComfy) computesOn(cards []string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, card := range cards {
		if c.on[card] {
			return true, nil
		}
	}
	return false, nil
}

func (c *cardComfy) stopOn(cards []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = append(c.stopped, slices.Clone(cards))
	for _, card := range cards {
		c.on[card] = false
	}
}

func TestComfyInTheWayIsStoppedOnlyOnTheCardsTheGrantNeeds(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.avail, f.extUp, f.extAnon = 55*gib, true, 2*gib
	comfy := &cardComfy{on: map[string]bool{fixtureCard: true, thirdCard: true}}
	f.a.SetExternalEviction(func() (bool, error) { return true, nil }, func() {
		comfy.mu.Lock()
		comfy.whole = true
		comfy.mu.Unlock()
	})
	f.a.SetCardEviction(comfy.computesOn, comfy.stopOn)
	f.a.SetBlockingProcsProbe(func(card string) (int, error) {
		if up, _ := comfy.computesOn([]string{card}); up {
			return 1, nil
		}
		return 0, nil
	})
	excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 1, 1000)
	if res := f.a.Acquire(excluded_runtime); res.State != refusalKindHostLock {
		t.Fatalf("an excluded runtime with Comfy on its card = %q, want refused while it goes", res.State)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.a.mu.Lock()
		done := !f.a.evicting
		f.a.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the eviction never finished")
		}
		time.Sleep(time.Millisecond)
	}
	comfy.mu.Lock()
	if comfy.whole {
		t.Error("the whole external runtime was stopped; only the an excluded runtime card's Comfy is in the way")
	}
	if len(comfy.stopped) != 1 || !slices.Equal(comfy.stopped[0], []string{fixtureCard}) {
		t.Errorf("stops = %v, want one, for the an excluded runtime card alone", comfy.stopped)
	}
	if !comfy.on[thirdCard] {
		t.Error("the other card's Comfy went down")
	}
	comfy.mu.Unlock()
	if res := f.a.Acquire(excluded_runtime); res.State != "granted" {
		t.Fatalf("an excluded runtime once its card is clear, the other card's Comfy warm = %q (%+v), want granted", res.State, res.Refusal)
	}
}

// Work on the needed card that is not the external runtime's is no eviction:
// nothing is stopped and the grant waits on that work.
func TestForeignWorkOnTheNeededCardStopsNoComfy(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.avail, f.extUp, f.extAnon = 55*gib, true, 2*gib
	comfy := &cardComfy{on: map[string]bool{thirdCard: true}}
	f.a.SetExternalEviction(func() (bool, error) { return true, nil }, func() {
		comfy.mu.Lock()
		comfy.whole = true
		comfy.mu.Unlock()
	})
	f.a.SetCardEviction(comfy.computesOn, comfy.stopOn)
	f.a.SetBlockingProcsProbe(func(card string) (int, error) { return 1, nil }) // something computes on both cards
	if res := f.a.Acquire(reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 1, 1000)); res.State != refusalKindHostLock {
		t.Fatalf("an excluded runtime beside foreign work = %q, want refused", res.State)
	}
	f.a.mu.Lock()
	evicting := f.a.evicting
	f.a.mu.Unlock()
	comfy.mu.Lock()
	defer comfy.mu.Unlock()
	if evicting || comfy.whole || len(comfy.stopped) != 0 {
		t.Fatalf("a Comfy not on the needed card was stopped (evicting=%v whole=%v stops=%v)", evicting, comfy.whole, comfy.stopped)
	}
}
