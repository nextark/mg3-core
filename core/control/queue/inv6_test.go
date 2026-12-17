package queue

// INV-queue-6 internal: the band wait windows have exactly one owner and one
// table (docs/QUEUE_PLAN.md R2); dispatch ordering and the hold gate read that
// same registry table. The seam test below pins the single-source wiring; the
// behavioral pair pins the OBSERVABLE effect: both readers flip at exactly the
// registry's window, for two different tables (no reader keeps a private
// constant).

import (
	"fmt"
	"testing"
	"time"
)

// TestInv6OneWindowTableDrivesGateAndOrdering (behavioral): with one registry
// table, BOTH observable effects move to exactly W(4) for band-4 work —
//
//  1. the hold gate's policy-hold release boundary (holds below the window,
//     releases at/above it), and
//  2. the dispatch-ordering due rank (INV-queue-6's ordering half): a queued
//     row that has PROVABLY waited its window ages a band and outranks a
//     same-band row whose wait cannot be proven (a missing queued_ts is never
//     due), while just below the window the unprovable row takes the FIFO
//     order (the flip is observed through the real Dispatch surface).
//
// The pair runs for two W(4) values (100s, 77s): if either reader used any
// other value (e.g. the deployed default 3600) its boundary would miss.
func TestInv6OneWindowTableDrivesGateAndOrdering(t *testing.T) {
	t.Parallel()
	for _, window := range []int{100, 77} {
		window := window
		t.Run(fmt.Sprintf("W4=%ds", window), func(t *testing.T) {
			t.Parallel()
			w := defaultBandWaits
			w[3] = window
			// (1) the hold gate reads exactly the registry window.
			reg := loadRegistryWithBandWaits(t, w)
			clk := NewFakeClock(time.Unix(1_730_000_000, 0))
			q := newHarnessRegistry(t, clk, reg)
			now := clk.Now()
			if d := q.gate.Gate(holdState{Reason: MaintenanceHold, Age: time.Duration(window-1) * time.Second}, 4, now); !d.Hold {
				t.Fatalf("gate at %ds (< W(4) %ds): must Hold", window-1, window)
			}
			if d := q.gate.Gate(holdState{Reason: MaintenanceHold, Age: time.Duration(window) * time.Second}, 4, now); !d.Release {
				t.Fatalf("gate at %ds (>= W(4) %ds): must Release", window, window)
			}

			// (2) the ordering's due flip is at the same registry window.
			// The observable contrast is a legacy row with a missing
			// queued_ts (it cannot prove its wait and is never due). Below
			// the window it takes FIFO; at the window the provably due
			// same-band peer (the original's queue_item_starved rank) ages and
			// outranks it.
			dispatchPick := func(peerWait int) string {
				clk := NewFakeClock(time.Unix(1_730_000_000, 0))
				q := newHarnessRegistry(t, clk, reg)
				ts := float64(clk.Now().Unix())
				if err := q.store.insert(Job{
					JobID: "unprovable-1", Persona: "model-coding", Capability: "llm.coding",
					Priority: 4, Status: StatusQueued, UpdatedAt: ts,
				}, ts); err != nil {
					t.Fatalf("insert legacy row: %v", err)
				}
				due := admitCoding(t, q, "service:a", "model-coding", 4)
				clk.Advance(time.Duration(peerWait) * time.Second)
				got, ok := dispatchFirst(t, q)
				if !ok {
					t.Fatalf("scenario dispatch not accepted")
				}
				if got == due {
					return "due"
				}
				return "unprovable"
			}

			if got := dispatchPick(window - 1); got != "unprovable" {
				t.Fatalf("at wait %ds (< W(4) %ds) dispatch picked %q, want the unprovable row (not yet due: FIFO order)",
					window-1, window, got)
			}
			if got := dispatchPick(window); got != "due" {
				t.Fatalf("at wait %ds (>= W(4) %ds) dispatch picked %q, want the provably due row",
					window, window, got)
			}
		})
	}
}

// TestInv6OrderingAndHoldReadSameRegistry: the orderer and the hold gate are
// composed with the same bandWaitSource (registryBandWait{reg}) in
// newFromStore; every band reads the registry's one table.
func TestInv6OrderingAndHoldReadSameRegistry(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	for band := 1; band <= 5; band++ {
		reg := registryBandWait{reg: q.reg}.BandWaitSecs(band)
		order := q.order.bw.BandWaitSecs(band)
		gate := q.gate.bw.BandWaitSecs(band)
		if reg != order || reg != gate {
			t.Fatalf("band %d: ordering and hold gate must read the one window table; registry=%d ordering=%d gate=%d",
				band, reg, order, gate)
		}
		// Sanity: the fixture declares the R2 table.
		if reg != defaultBandWaits[band-1] {
			t.Fatalf("band %d: W = %d, want the fixture's %d", band, reg, defaultBandWaits[band-1])
		}
	}
}
