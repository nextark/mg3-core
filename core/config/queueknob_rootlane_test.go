package config

// queueknob_rootlane_test.go — the P0 root lane's queue-block knobs (operator
// 2026-12-14): the band_wait_secs table's OPTIONAL key "0" (the root lane's
// window, default 0 = never due) and the root_lane_personas allowlist (the
// personas whose requests may DECLARE priority 0).

import (
	"strings"
	"testing"
)

func TestBandWaitZeroKeyAbsentReadsZero(t *testing.T) {
	t.Parallel()
	// A table with only the required keys 1..5: the absent "0" reads 0 (never
	// due). REVERT-PROOF: a reader that errored on the absent "0" would break
	// every existing cards.json. Mutation: make "0" a required key.
	reg, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200}}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := reg.BandWaitSecs(0); got != 0 {
		t.Fatalf("BandWaitSecs(0) = %d, want 0 (the absent root-lane window)", got)
	}
}

func TestBandWaitZeroKeyDeclaredReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := launchRetryFixture(t, `{"band_wait_secs":{"0":45,"1":300,"2":900,"3":1800,"4":3600,"5":7200}}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := reg.BandWaitSecs(0); got != 45 {
		t.Fatalf("BandWaitSecs(0) = %d, want 45 (the declared root-lane window)", got)
	}
}

func TestBandWaitZeroKeyOutOfRangeFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	// A negative "0" window is rejected by name (the finite-validation half).
	_, err := launchRetryFixture(t, `{"band_wait_secs":{"0":-1,"1":300,"2":900,"3":1800,"4":3600,"5":7200}}`)
	if err == nil || !strings.Contains(err.Error(), "band_wait_secs") {
		t.Fatalf("err = %v, want it to name band_wait_secs", err)
	}
}

func TestBandWaitRequiredKeysStillRequired(t *testing.T) {
	t.Parallel()
	// Dropping a required key ("3") still fails the load: the amendment added
	// the optional "0", it did not relax the required 1..5.
	_, err := launchRetryFixture(t, `{"band_wait_secs":{"0":45,"1":300,"2":900,"4":3600,"5":7200}}`)
	if err == nil || !strings.Contains(err.Error(), "band_wait_secs") {
		t.Fatalf("err = %v, want it to name band_wait_secs (the missing required key)", err)
	}
}

func TestRootLanePersonasAbsentIsEmpty(t *testing.T) {
	t.Parallel()
	reg, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200}}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := reg.RootLanePersonas(); len(got) != 0 {
		t.Fatalf("RootLanePersonas() = %v, want empty (the absent key lists nobody)", got)
	}
	if reg.IsRootLanePersona("p") {
		t.Fatal("IsRootLanePersona(p) = true with no allowlist — the lane must be closed")
	}
}

func TestRootLanePersonasDeclarationReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200},"root_lane_personas":["root","operator"]}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !reg.IsRootLanePersona("root") || !reg.IsRootLanePersona("operator") {
		t.Fatal("a listed persona must read as a root-lane persona")
	}
	if reg.IsRootLanePersona("other") {
		t.Fatal("an unlisted persona must not read as a root-lane persona")
	}
	got := reg.RootLanePersonas()
	if len(got) != 2 || got[0] != "operator" || got[1] != "root" {
		t.Fatalf("RootLanePersonas() = %v, want the sorted listing", got)
	}
}

func TestRootLanePersonasBadShapeFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	// A non-array value fails the load naming the field (the policy list is
	// data, never invented).
	_, err := launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200},"root_lane_personas":"root"}`)
	if err == nil || !strings.Contains(err.Error(), "root_lane_personas") {
		t.Fatalf("err = %v, want it to name root_lane_personas", err)
	}
	// A padded entry fails named (a padded name matches no persona).
	_, err = launchRetryFixture(t, `{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200},"root_lane_personas":[" root "]}`)
	if err == nil || !strings.Contains(err.Error(), "root_lane_personas") {
		t.Fatalf("err = %v, want it to name root_lane_personas (the padded entry)", err)
	}
}
