package arbiter

// flipstop_test.go: the flip's stop grant names the runtime that HOLDS the
// card, never the configured resident by reflex (docs/FINDINGS-card-a-flip-wedge-
// 20261210.md). 2026-12-10 12:49-22:39: the card-1 had a swappable peer loaded
// with no lease row and a P1 request for the resident arrived; every ask was
// answered `busy` "flip: the card's resident is being stopped" with a stop
// record naming the RESIDENT — a runtime that was already stopped — so the
// loaded peer was never stopped, the card never emptied, and the flip re-fired
// every 5 s for ten hours. The decision (`flipWarrants`'s stopUnit) already
// knew the loaded runtime was the unit to stop; only the record it minted
// disagreed.

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

func TestFlipStopRecordNamesTheLoadedRuntimeNotTheResident(t *testing.T) {
	t.Parallel()
	a, _, vr, loaded := flipBackCard(t)
	// flipBackCard: the fixture card's resident (model-coding) is swapped out —
	// "peer-x" is loaded, below the VRAM floor, no lease row, the flip hold
	// armed. A P1 request for the resident's own lane is the flip back.
	slot := req("slot", 1, 1000) // Unit = model-coding (the card's resident)
	slot.JobID = "job-flipback"
	res := a.Acquire(slot)
	if res.State != "busy" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the flip back = %q refusal=%+v grant=%+v, want the flip's stop", res.State, res.Refusal, res.Grant)
	}
	// The record names what actually holds the VRAM — the loaded peer — so the
	// plane stops THAT unit and the card empties. On the old behavior the
	// record named the configured resident (model-coding): a runtime already
	// stopped, so the peer stayed loaded and the flip re-fired forever.
	if res.Grant.Runtime != "peer-x" {
		t.Fatalf("the flip's stop record names runtime %q, want the loaded peer %q (the resident is a reflex, not the holder)",
			res.Grant.Runtime, "peer-x")
	}
	// The stop lands: the peer empties and the retry is the flip's grant.
	*loaded, vr.free[fixtureCard] = "", 50000
	if res := a.Acquire(slot); res.State != "granted" {
		t.Fatalf("the flip back's retry = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
}
