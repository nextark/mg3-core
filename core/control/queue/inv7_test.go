package queue

// INV-queue-7 internal: holds split into correctness holds (unbounded, each with
// a named unblock condition) and policy holds (bounded by the held job's band
// window W(band); release once it is out). Only correctness holds are
// never-yield.

import (
	"testing"
	"time"
)

// smallBandWaits is a real, small window per band (each distinct, so a gate
// reading the wrong band misses).
var smallBandWaits = [5]int{60, 100, 140, 180, 220}

// TestInv7CorrectnessHoldsNeverYield: correctness holds never yield while their
// named unblock condition is unmet (holdState.Unblock == false), regardless of
// age or band window. When the condition IS met, they dispatch (no hold).
func TestInv7CorrectnessHoldsNeverYield(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, smallBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, reg)

	correctness := []HoldReason{NamedModelHold, SourceBudgetExhausted}
	now := time.Unix(1_730_000_000, 0)

	// Unmet condition: never yield, whatever the age (even far past the window).
	for _, reason := range correctness {
		d := q.gate.Gate(holdState{Reason: reason, Unblock: false, Age: 100000 * time.Second}, 3, now)
		if !d.Hold {
			t.Errorf("%s (unblock=false): gate must Hold (never yield)", reason)
		}
		if d.Release {
			t.Errorf("%s (unblock=false): policy release must not fire", reason)
		}
		if d.Reason != reason {
			t.Errorf("%s: reason = %q, want %q", reason, d.Reason, reason)
		}
	}

	// Met condition: dispatchable, no hold.
	for _, reason := range correctness {
		d := q.gate.Gate(holdState{Reason: reason, Unblock: true, Age: 0}, 3, now)
		if d.Hold || d.Release {
			t.Errorf("%s (unblock=true): gate must be dispatchable, got %+v", reason, d)
		}
	}
}

// TestInv7PolicyHoldsBoundedByTheBandWindow: a policy hold releases once its
// age reaches the held job's band window W(band) and never before.
func TestInv7PolicyHoldsBoundedByTheBandWindow(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, smallBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, reg)
	now := time.Unix(1_730_000_000, 0)

	for _, reason := range []HoldReason{MaintenanceHold, P1DemandDeferred, ElasticDeferred} {
		for band := 1; band <= 5; band++ {
			w := time.Duration(smallBandWaits[band-1]) * time.Second
			d := q.gate.Gate(holdState{Reason: reason, Age: w - time.Second}, band, now)
			if !d.Hold || d.Release {
				t.Errorf("%s band %d at W-1s: must Hold, got %+v", reason, band, d)
			}
			if d := q.gate.Gate(holdState{Reason: reason, Age: w}, band, now); !d.Release {
				t.Errorf("%s band %d at W(%d)=%v: must Release, got %+v", reason, band, band, w, d)
			}
		}
	}
}

// TestInv7MaximumWindowHoldsADay: there is no disabled window (QUEUE_PLAN
// A.1); the longest window the config accepts holds a policy hold for a day
// and releases it then.
func TestInv7MaximumWindowHoldsADay(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, maxBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, reg)
	now := time.Unix(1_730_000_000, 0)

	if d := q.gate.Gate(holdState{Reason: MaintenanceHold, Age: 86399 * time.Second}, 3, now); !d.Hold || d.Release {
		t.Fatalf("maximum window at 86399s: policy hold must still Hold, got %+v", d)
	}
	if d := q.gate.Gate(holdState{Reason: MaintenanceHold, Age: 86400 * time.Second}, 3, now); !d.Release {
		t.Fatalf("maximum window at 86400s: policy hold must Release, got %+v", d)
	}
}
