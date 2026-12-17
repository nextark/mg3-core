package queue

// A due weaker job does not break a stronger session's live hold
// (HANDOVER §5.2 B11, operator 2026-11-14: "a starved job takes a card at the
// holder's job boundary only at the same priority").
//
// Measured 2026-11-17 12:18:05-12:18:10: the operator pressed ESC in his P1
// coder session on the card-1; a P4 job for another runtime that had passed the
// 1800 s bound (dispatch_hold ... persona=card-a-q6 priority=4 ... starved=true)
// took the card at once and his next messages waited behind it until 12:21.
// The starvation bound released every policy hold whatever the job's band.
// Since 2026-11-25 the bound is each band's window W(band) (QUEUE_PLAN R4):
// a "starved" job here is one that has waited its band's window.

import (
	"testing"
	"time"
)

// starvedHarness is the 12:18 shape: model-coding (the P1 chain) on GPU-A only,
// model-chat (the other runtime's P4) on chat's chain, and the residency feed
// naming ses-A a P1 chain last active at *last.
func starvedHarness(t *testing.T, chatChain []string) (*Queue, *chainSeam, *fakeClock, *float64) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	st := newTempStore(t, "starvedband")
	chains := map[string][]string{"model-coding": {"GPU-A"}, "model-chat": chatChain}
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] }})
	t.Cleanup(func() { _ = q.Close() })
	last := new(float64)
	q.order.residencyFor = func(entry string) ResidencyCost {
		if entry != "GPU-A" {
			return ResidencyCost{}
		}
		return ResidencyCost{Session: "ses-A", Priority: 1, LastActive: *last}
	}
	return q, newChainSeam(), clk, last
}

// TestStarvedWeakerJobHeldByLiveP1Chain: the 12:18 shape. The starved P4 is
// held at the ESC (the canary window), after the window (the live chain), and
// goes once the chain has idled residencyChainIdleWindow.
func TestStarvedWeakerJobHeldByLiveP1Chain(t *testing.T) {
	t.Parallel()
	q, s, clk, last := starvedHarness(t, []string{"GPU-A"})
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	if got := run(t, q, s); got != a1 {
		t.Fatalf("first pick = %q, want %s", got, a1)
	}
	w := admitSess(t, q, "svc:w", "model-chat", "ses-W", 4)
	clk.Advance(time.Duration(defaultBandWaits[3]) * time.Second) // w waits W(4) while a1 runs
	*last = float64(clk.Now().Unix())
	endTurn(t, q, s, a1, "GPU-A") // the ESC / turn end
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick at the P1 turn end = %s, want none (a starved P4 never breaks a live P1 hold; pre-fix it took the card here)", got)
	}
	clk.Advance(31 * time.Second) // the canary window lapsed; the chain is live
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick inside the live P1 chain = %s, want none", got)
	}
	clk.Advance(residencyChainIdleWindow - 31*time.Second) // the chain idled 300 s
	if got := run(t, q, s); got != w {
		t.Fatalf("pick after the chain idled = %q, want the starved %s", got, w)
	}
}

// TestStarvedSameBandJobReleased: a starved P1 of another session is released
// in the canary's window and past the live chain, as before.
func TestStarvedSameBandJobReleased(t *testing.T) {
	t.Parallel()
	q, s, clk, last := starvedHarness(t, []string{"GPU-A"})
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	b1 := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 1)
	clk.Advance(time.Duration(defaultBandWaits[0]) * time.Second) // W(1)
	*last = float64(clk.Now().Unix())
	endTurn(t, q, s, a1, "GPU-A")
	if got := run(t, q, s); got != b1 {
		t.Fatalf("pick = %q, want the starved P1 %s", got, b1)
	}
}

// TestStarvedWeakerJobTakesItsOtherFreeEntry: the live hold is the P1's entry
// only; a job with another free entry in its chain takes it, at the ESC and
// after the canary window (the residency hold is an entry skip in the walk).
func TestStarvedWeakerJobTakesItsOtherFreeEntry(t *testing.T) {
	t.Parallel()
	for _, after := range []time.Duration{0, 31 * time.Second} {
		after := after
		t.Run(after.String(), func(t *testing.T) {
			t.Parallel()
			q, s, clk, last := starvedHarness(t, []string{"GPU-A", "GPU-B"})
			s.busy["GPU-B"] = true
			a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
			run(t, q, s)
			w := admitSess(t, q, "svc:w", "model-chat", "ses-W", 4)
			clk.Advance(time.Duration(defaultBandWaits[3]) * time.Second) // W(4)
			*last = float64(clk.Now().Unix())
			endTurn(t, q, s, a1, "GPU-A")
			clk.Advance(after)
			s.busy["GPU-B"] = false
			if got := run(t, q, s); got != w || lastEntry(t, s) != "GPU-B" {
				t.Fatalf("pick = %q on %s, want %s on GPU-B", got, lastEntry(t, s), w)
			}
		})
	}
}

// TestStarvedWeakerFallerHeldByBatch: the runtime grouping's window escape
// is the batch's band only; a weaker due faller waits for it.
func TestStarvedWeakerFallerHeldByBatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		mind     int
		wantHeld bool
	}{
		{"same band released", 2, false},
		{"weaker band held", 4, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := pinnedShape(t, tc.mind, 2, time.Duration(defaultBandWaits[tc.mind-1])*time.Second) // M waits W(its band)
			rows, err := f.q.store.listQueued()
			if err != nil {
				t.Fatal(err)
			}
			g := f.q.order.newEntryGate(rows, float64(f.clk.Now().Unix()), everyEntry, nil)
			for _, r := range rows {
				if f.label[r.JobID] == "M" {
					if got := g.runtimeGroupDeferred(r, "GPU-B"); got != tc.wantHeld {
						t.Fatalf("starved P%d faller deferred=%v, want %v", tc.mind, got, tc.wantHeld)
					}
					return
				}
			}
			t.Fatal("no M row")
		})
	}
}
