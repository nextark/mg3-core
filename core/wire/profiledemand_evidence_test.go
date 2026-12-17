package wire

import (
	"encoding/json"
	"testing"
)

// 2026-10-29 final-wire decision: the profile.demand frame carries the cold
// gate's evidence (the proven fallback-demand row + the arbiter's lease-id
// busy proofs) and the demand's chat/coding class as DECLARED demand-data
// fields (the disclosed-addition precedent). Demand stays data: the frame
// carries no grant identity and no expiry, and the Proven discipline stays
// the consumer's adjudication.

func TestProfileDemandEvidenceRoundTrips(t *testing.T) {
	profile := "model-coder-alt"
	row := ProfileDemand{
		DemandID:       "pd-0123456789abcdef",
		Entry:          "remote-device-a",
		Profile:        &profile,
		Source:         ProfileDemandSourceQueue,
		DemandOnly:     true,
		At:             1730000000.5,
		Priority:       1,
		Class:          ProfileDemandClassCoding,
		Unit:           "model-coder-alt",
		JobID:          "async-v1-abc",
		LiveOwnerProof: "proof-1",
		Eligible:       true,
		LocalCardLeases: map[string]string{
			"card-GPU-66666666-7777-8888-9999-000000000000": "gpu-persona-a-0000",
			"card-GPU-11111111-2222-3333-4444-555555555555": "",
		},
	}
	body, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got ProfileDemand
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("strict decode rejected the declared evidence fields: %v", err)
	}
	if got.Unit != row.Unit || got.JobID != row.JobID || got.LiveOwnerProof != row.LiveOwnerProof ||
		!got.Eligible || got.Class != row.Class {
		t.Errorf("evidence did not round-trip: %+v", got)
	}
	if len(got.LocalCardLeases) != 2 || got.LocalCardLeases["card-GPU-11111111-2222-3333-4444-555555555555"] != "" {
		t.Errorf("local_card_leases did not round-trip: %v", got.LocalCardLeases)
	}

	// A release row (profile null) carries the same identity and no proof.
	release := row
	release.Profile = nil
	release.Priority = 0
	body, err = json.Marshal(release)
	if err != nil {
		t.Fatalf("marshal release: %v", err)
	}
	var gotRel ProfileDemand
	if err := json.Unmarshal(body, &gotRel); err != nil {
		t.Fatalf("release rejected: %v", err)
	}
	if gotRel.Profile != nil {
		t.Errorf("release profile = %v, want nil", gotRel.Profile)
	}
}

func TestProfileDemandClassAndEvidenceValidation(t *testing.T) {
	profile := "model-o-chat"
	base := ProfileDemand{
		DemandID: "pd-1", Entry: "remote-device-a", Profile: &profile,
		Source: ProfileDemandSourceQueue, DemandOnly: true, At: 1,
	}

	// The class is the closed chat/coding set when provided (item 4: the
	// class rides the persona's capability — both classes are demand rows).
	for _, class := range []string{ProfileDemandClassChat, ProfileDemandClassCoding, ""} {
		row := base
		row.Class = class
		if err := row.Validate(); err != nil {
			t.Errorf("class %q rejected: %v", class, err)
		}
	}
	bad := base
	bad.Class = "reasoning"
	if err := bad.Validate(); err == nil {
		t.Error("an open class set must be rejected")
	}

	// The evidence fields are opaque identities (INV-config-5): the boundary
	// rejects a NUL in an identity and an empty lease-map key, and never
	// guesses at the Proven discipline (the consumer's adjudication).
	nul := base
	nul.LiveOwnerProof = "proof\x00x"
	if err := nul.Validate(); err == nil {
		t.Error("a NUL in an opaque identity must be rejected")
	}
	emptyCard := base
	emptyCard.LocalCardLeases = map[string]string{"": "lease"}
	if err := emptyCard.Validate(); err == nil {
		t.Error("an empty local_card_leases key must be rejected")
	}

	// Demand stays data: no undeclared key ever lands (the strict decode).
	var row ProfileDemand
	err := json.Unmarshal([]byte(`{"demand_id":"pd-1","entry":"remote-device-a","profile":"p",`+
		`"source":"queue-demand","demand_only":true,"at":1,"grant_id":"g1"}`), &row)
	if err == nil {
		t.Error("an authority-shaped extra key must be rejected, never dropped")
	}
}
