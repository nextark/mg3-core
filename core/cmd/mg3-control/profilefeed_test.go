package main

import (
	"errors"
	"testing"

	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/wire"
)

// 2026-10-29 final-wire decision (the lease-id busy-proof producer) + the
// arbiter lane's semantic fact: the existence of a lease_state row does NOT
// mean the entry is busy — a busy proof names a LIVE holder only (TTL
// unexpired, OR renewed, OR the owner process proven alive — PID + start-
// ticks, PID-reuse-safe). The default classifier consumes the existing
// exported surface's OwnerProven (the owner-alive branch); the arbiter lane's
// pending liveness predicate swaps in read-only. Unproven reads "" — the cold
// gate denies by name, never a guessed phantom holder.

func TestOwnerAliveProofNamesOnlyLiveHolders(t *testing.T) {
	if got := ownerAliveProof(arbiter.OpenLease{LeaseID: "lease-1", OwnerProven: true}); got != "lease-1" {
		t.Errorf("proven live holder = %q, want its lease id", got)
	}
	if got := ownerAliveProof(arbiter.OpenLease{LeaseID: "lease-1", OwnerProven: false}); got != "" {
		t.Errorf("unproven holder = %q, want \"\" (not proven busy)", got)
	}
	if got := ownerAliveProof(arbiter.OpenLease{LeaseID: "", OwnerProven: true}); got != "" {
		t.Errorf("proofless row = %q, want \"\" (a proof without a lease id is not a proof)", got)
	}
}

type sendRecorder struct {
	batches [][]wire.ProfileDemand
	err     error
}

func (s *sendRecorder) send(batch []wire.ProfileDemand) error {
	s.batches = append(s.batches, batch)
	return s.err
}

func TestPublishProfileDemandEnrichesWithBusyProofs(t *testing.T) {
	rec := &sendRecorder{}
	f := &profileDemandFeed{
		cards: []string{"card-a", "card-b"},
		leases: func() ([]arbiter.OpenLease, error) {
			return []arbiter.OpenLease{
				{LeaseID: "lease-a", Card: "card-a", OwnerProven: true},  // live holder
				{LeaseID: "lease-b", Card: "card-b", OwnerProven: false}, // phantom: not proven
				{LeaseID: "lease-x", Card: "card-x", OwnerProven: true},  // unregistered card
			}, nil
		},
		liveHolder: ownerAliveProof,
		send:       rec.send,
	}
	batch := []wire.ProfileDemand{{DemandID: "pd-1", Entry: "remote-device-a"}}
	if err := f.PublishProfileDemand(batch); err != nil {
		t.Fatalf("PublishProfileDemand: %v", err)
	}
	got := batch[0].LocalCardLeases
	if got["card-a"] != "lease-a" {
		t.Errorf("card-a proof = %q, want lease-a (the live holder)", got["card-a"])
	}
	if got["card-b"] != "" {
		t.Errorf("card-b proof = %q, want \"\" (a phantom row is never busy)", got["card-b"])
	}
	if _, ok := got["card-x"]; ok {
		t.Errorf("a proof outside the registered set must not ride: %v", got)
	}
	if len(rec.batches) != 1 || len(rec.batches[0]) != 1 {
		t.Fatalf("send recorded %v, want one batch of one row", rec.batches)
	}

	// A failed lease read leaves every card unproven (fail closed).
	f.leases = func() ([]arbiter.OpenLease, error) { return nil, errors.New("locked") }
	batch2 := []wire.ProfileDemand{{DemandID: "pd-2"}}
	if err := f.PublishProfileDemand(batch2); err != nil {
		t.Fatalf("PublishProfileDemand: %v", err)
	}
	if batch2[0].LocalCardLeases["card-a"] != "" {
		t.Errorf("an unreadable lease state must never prove busy: %v", batch2[0].LocalCardLeases)
	}

	// An unbound sender refuses (never a fake delivery); a failed send
	// reports the error (nothing is claimed published).
	if err := (&profileDemandFeed{cards: []string{"card-a"}}).PublishProfileDemand(nil); err == nil {
		t.Error("an unbound sender must refuse")
	}
	rec.err = errors.New("no peer")
	if err := f.PublishProfileDemand([]wire.ProfileDemand{{DemandID: "pd-3"}}); err == nil {
		t.Error("a failed delivery must report the error")
	}
}
