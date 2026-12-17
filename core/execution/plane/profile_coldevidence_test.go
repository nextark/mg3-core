package plane

import (
	"testing"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/wire"
)

// 2026-10-29 final-wire decision (gate consumption): the two projected
// producers feed the cold gate's evidence — the queue's proven fallback
// demand (the profile.demand stream) and the arbiter's lease-id busy proofs.
// The gate passes when all evidence is positively shown and still denies by
// name when unproven (fail-closed: unknown or unproven demand is not
// authority).

func TestColdEvidenceRecordsProvenDemandAndLeases(t *testing.T) {
	p := &Plane{
		coldDemand:   map[string]lifecycle.DemandRow{},
		coldDemandAt: map[string]float64{},
		coldLeases:   map[string]string{},
	}
	profile := "model-coder-alt"
	p.noteColdEvidence(wire.ProfileDemand{
		DemandID: "pd-1", Entry: "remote-device-a", Profile: &profile,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 10,
		Unit: "model-coder-alt", JobID: "job-1", LiveOwnerProof: "proof-1", Eligible: true,
		LocalCardLeases: map[string]string{"card-a": "lease-a", "card-b": ""},
	})

	// The wire row maps 1:1 onto the gate's DemandRow (the mirror shape).
	got := p.coldFallbackFor("remote-device-a")
	want := lifecycle.DemandRow{Unit: "model-coder-alt", JobID: "job-1",
		LiveOwnerProof: "proof-1", Eligible: true}
	if got != want {
		t.Errorf("fallback demand = %+v, want %+v", got, want)
	}
	// The busy proofs project through the seam ("" = not proven busy).
	leases := p.coldLeasesFor()
	if leases["card-a"] != "lease-a" || leases["card-b"] != "" {
		t.Errorf("leases = %v, want card-a proven and card-b unproven", leases)
	}

	// An older redelivery is idempotent (the freshest row wins).
	old := profile
	p.noteColdEvidence(wire.ProfileDemand{
		DemandID: "pd-0", Entry: "remote-device-a", Profile: &old,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 5,
		Unit: "stale", JobID: "job-0", LiveOwnerProof: "proof-0", Eligible: true,
	})
	if got := p.coldFallbackFor("remote-device-a"); got.JobID != "job-1" {
		t.Errorf("an older redelivery replaced the row: %+v", got)
	}

	// A release (profile null) clears the row — the demand's life is the
	// job's wait.
	p.noteColdEvidence(wire.ProfileDemand{
		DemandID: "pd-1", Entry: "remote-device-a", Profile: nil,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 20,
	})
	if got := p.coldFallbackFor("remote-device-a"); got != (lifecycle.DemandRow{}) {
		t.Errorf("release must clear the fallback demand, got %+v", got)
	}
}

// TestColdEvidenceGatesTheColdStart pins the gate consumption end to end at
// the evidence shape: the proven row + every registered card proven busy
// authorizes the cold start; an unproven half keeps the named denial.
func TestColdEvidenceGatesTheColdStart(t *testing.T) {
	proven := lifecycle.DemandRow{
		Unit: "model-coder-alt", JobID: "job-1", LiveOwnerProof: "proof-1", Eligible: true,
	}
	in := lifecycle.ColdStartInput{
		Reachable:            false,
		FallbackDemand:       proven,
		RegisteredLocalCards: []string{"card-a", "card-b"},
		LocalCards:           map[string]string{"card-a": "lease-a", "card-b": "lease-b"},
	}
	if err := lifecycle.ColdStart(in); err != nil {
		t.Fatalf("all evidence positively shown must authorize: %v", err)
	}

	// Unproven fallback demand: denied by name (fail closed).
	bad := in
	bad.FallbackDemand = lifecycle.DemandRow{}
	if err := lifecycle.ColdStart(bad); err == nil {
		t.Fatal("unproven fallback demand must be denied")
	}

	// One card not proven busy: denied by name.
	bad = in
	bad.LocalCards = map[string]string{"card-a": "lease-a", "card-b": ""}
	if err := lifecycle.ColdStart(bad); err == nil {
		t.Fatal("an unproven local card must be denied")
	}
}
