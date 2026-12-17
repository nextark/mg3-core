package main

// G4's residency busy-proof at its producer (2026-10-30): the cold gate's
// LocalCards proof read a live lease id ONLY — "card not proven busy" while
// the resident was idle (the resident's own occupancy is busy evidence: in
// the original the resident's queue-ownership lease WAS that proof). An
// idle-resident card must read proven busy so a cold start is not denied in a
// hot loop against it.

import (
	"testing"

	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/wire"
)

func TestResidencyBusyProofFillsUnprovenCards(t *testing.T) {
	f := &profileDemandFeed{
		cards: []string{"card-a", "card-b"},
		leases: func() ([]arbiter.OpenLease, error) {
			return nil, nil // zero live leases: both cards read unproven from the lease source
		},
		liveHolder: ownerAliveProof,
		resident: func(card string) string {
			if card == "card-a" {
				return "resident:model-chat" // the idle resident's positive occupancy proof
			}
			return ""
		},
	}
	var sent []wire.ProfileDemand
	f.setSender(func(batch []wire.ProfileDemand) error {
		sent = batch
		return nil
	})
	if err := f.PublishProfileDemand([]wire.ProfileDemand{{DemandID: "d1", Entry: "remote-device-b"}}); err != nil {
		t.Fatalf("PublishProfileDemand: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent %d rows, want 1", len(sent))
	}
	proofs := sent[0].LocalCardLeases
	if proofs["card-a"] != "resident:model-chat" {
		t.Errorf("idle-resident card-a proof = %q, want the residency proof (the cold_start_denied hot loop)", proofs["card-a"])
	}
	if proofs["card-b"] != "" {
		t.Errorf("card-b proof = %q, want unproven (never a guess)", proofs["card-b"])
	}
}
