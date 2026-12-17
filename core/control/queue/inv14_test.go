package queue

// INV-queue-14 internal: named-model hold (named_model_not_loaded).
//
// A job that names a model waits in a correctness hold for exactly that
// profile and is never dispatched-then-failed at preflight:
//
//  1. named model + profile not loaded -> held: never offered, never
//     dispatched, stays durable queued;
//  2. the EXACT named profile becomes loaded -> dispatched;
//  3. the WRONG profile loaded -> still held (exact profile, never a prefix
//     or "some model" match);
//  4. a job without a named model is unaffected — including an unwired
//     readiness seam;
//  5. the starvation bound never releases the correctness hold (contrast: a
//     policy hold releases past the bound at the same gate);
//  6. the hold never reorders peers (pure priority §5b): the held job is
//     skipped and the peers keep their rank order.
//
// Fakes only (the ProfileReadiness seam is injected); no live services. Every
// negative is paired with a positive per D14.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// fakeProfiles is the fake ProfileReadiness seam: the test controls exactly
// which registered profile is "loaded" ("" = none/unknown).
type fakeProfiles struct{ loaded string }

func (f *fakeProfiles) LoadedProfile(Job) string   { return f.loaded }
func (f *fakeProfiles) EntryProfile(string) string { return f.loaded }

// newModelHarness composes a queue with the injected readiness seam.
func newModelHarness(t *testing.T, clk Clock, profiles ProfileReadiness) *Queue {
	t.Helper()
	reg := fixtureRegistry(t)
	store := newTempStore(t, "harnessmodel")
	q := newFromStore(reg, store, Options{Clock: clk, Profiles: profiles})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// newModelHarnessRegistry is newModelHarness with a caller-supplied registry
// (so the starvation bound can be varied) and chain resolver.
func newModelHarnessRegistry(t *testing.T, clk Clock, reg *config.Registry, profiles ProfileReadiness, chainFor func(Job) []string) *Queue {
	t.Helper()
	store := newTempStore(t, "harnessmodelreg")
	q := newFromStore(reg, store, Options{Clock: clk,
		Profiles: profiles, ChainFor: chainFor})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// admitNamed admits a uid-less (starts queued) job that names a model. The
// purpose is non-coding so the INV-queue-11 delegate cap never confounds these
// tests (INV-queue-14 keys on the named model only — no coding purpose is
// required).
func admitNamed(t *testing.T, q *Queue, subject, model string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: "model-coding", Priority: &v,
		Purpose: "chat.interactive", NamedModel: model,
		NativeSession: fixtureIdentity(q, "model-coding")})
	if r.Error != nil {
		t.Fatalf("admit named %s (%q): %v", subject, model, r.Error)
	}
	return r.Job.JobID
}

// dispatchPass runs one dispatch pass against a recording seam and returns the
// picked job id ("" when nothing dispatched), the outcome, and how many offers
// reached the seam ("never offered" reads as 0).
func dispatchPass(t *testing.T, q *Queue) (string, OfferOutcome, int) {
	t.Helper()
	seam := &recordingSeam{}
	d, out, err := q.Dispatch(seam)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out, len(seam.offers)
}

// TestInv14NamedModelHeldUntilExactProfile: named model + not loaded -> held
// (never offered, never dispatched, stays queued); the exact profile loads ->
// dispatched.
func TestInv14NamedModelHeldUntilExactProfile(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	prof := &fakeProfiles{loaded: ""} // nothing loaded
	q := newModelHarness(t, clk, prof)

	j := admitNamed(t, q, "service:a", "model-coder", 3)

	// Negative: not loaded -> no offer at all, and the job is queued (never
	// dispatched-then-failed at preflight).
	if id, out, offers := dispatchPass(t, q); out != OfferRefused || id != "" || offers != 0 {
		t.Fatalf("dispatch (not loaded) = (%q,%v,%d offers), want (\"\", OfferRefused, 0 offers)", id, out, offers)
	}
	if s := status(t, q, j); s != StatusQueued {
		t.Fatalf("status with profile not loaded = %v, want queued (held, never failed)", s)
	}

	// Positive: the exact named profile is loaded -> dispatches.
	prof.loaded = "model-coder"
	id, out, offers := dispatchPass(t, q)
	if out != OfferAccepted || id != j || offers != 1 {
		t.Fatalf("dispatch (exact profile loaded) = (%q,%v,%d offers), want (%q, OfferAccepted, 1)", id, out, offers, j)
	}
}

// TestInv14WrongProfileNeverReleases: the named-model hold unblocks only on
// the EXACT profile. A different registered profile loaded (and a strict
// prefix of the named model) keeps the hold; the exact profile releases it.
func TestInv14WrongProfileNeverReleases(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	prof := &fakeProfiles{}
	q := newModelHarness(t, clk, prof)

	j := admitNamed(t, q, "service:a", "model-coder", 3)

	for _, wrong := range []string{"", "model-coder-alt", "model-o-chat", "model-coder-2", "model-coder/v1"} {
		prof.loaded = wrong
		id, out, offers := dispatchPass(t, q)
		if out == OfferAccepted || id == j || offers != 0 {
			t.Fatalf("dispatch with loaded %q = (%q,%v,%d offers), want held (never offered)", wrong, id, out, offers)
		}
		if s := status(t, q, j); s != StatusQueued {
			t.Fatalf("status with loaded %q = %v, want queued (held)", wrong, s)
		}
	}

	// Positive contrast: the exact profile releases the hold.
	prof.loaded = "model-coder"
	if id, out, _ := dispatchPass(t, q); out != OfferAccepted || id != j {
		t.Fatalf("dispatch with exact profile = (%q,%v), want (%q, OfferAccepted)", id, out, j)
	}
}

// TestInv14NoNamedModelUnaffected: a job that names no model takes no hold —
// it dispatches while a named peer holds, and it dispatches even with the
// readiness seam unwired (the fail-closed default applies to named jobs only).
func TestInv14NoNamedModelUnaffected(t *testing.T) {
	// Wired seam, nothing loaded: unnamed peer dispatches, named job holds.
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	prof := &fakeProfiles{loaded: ""}
	q := newModelHarness(t, clk, prof)

	plain := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
	named := admitNamed(t, q, "service:b", "model-coder", 3)

	id, out, _ := dispatchPass(t, q)
	if out != OfferAccepted || id != plain {
		t.Fatalf("dispatch = (%q,%v), want (%q, OfferAccepted) (unnamed job unaffected)", id, out, plain)
	}
	if id, out, offers := dispatchPass(t, q); out == OfferAccepted || id == named || offers != 0 {
		t.Fatalf("dispatch = (%q,%v,%d offers), want named job held", id, out, offers)
	}

	// Unwired seam (Options.Profiles == nil): same split — the named job fails
	// closed, the unnamed job is unaffected.
	q2 := newHarness(t, NewFakeClock(time.Unix(1_730_000_000, 0)))
	plain2 := admitLabeled(t, q2, "service:a", "model-coding", "chat.interactive", 3)
	named2 := admitNamed(t, q2, "service:b", "model-coder", 3)
	if id, out, _ := dispatchPass(t, q2); out != OfferAccepted || id != plain2 {
		t.Fatalf("unwired dispatch = (%q,%v), want (%q, OfferAccepted)", id, out, plain2)
	}
	if id, out, offers := dispatchPass(t, q2); out == OfferAccepted || id == named2 || offers != 0 {
		t.Fatalf("unwired dispatch = (%q,%v,%d offers), want named job held (fail-closed)", id, out, offers)
	}
}

// TestInv14StarvationDoesNotReleaseCorrectnessHold: the named-model hold is a
// correctness hold — past the starvation bound the job still holds (behavior),
// the hold gate never yields it (taxonomy), and the policy holds at the same
// gate DO release past the bound (contrast). Only the named condition
// (exact profile loaded) releases it.
func TestInv14StarvationDoesNotReleaseCorrectnessHold(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	prof := &fakeProfiles{loaded: ""}
	q := newModelHarnessRegistry(t, clk, reg, prof, nil)

	j := admitNamed(t, q, "service:a", "model-coder", 3)
	clk.Advance(2 * 1801 * time.Second) // far past the starvation bound

	// Behavioral: still held, never offered, still queued.
	if id, out, offers := dispatchPass(t, q); out == OfferAccepted || id == j || offers != 0 {
		t.Fatalf("dispatch past bound = (%q,%v,%d offers), want held (correctness hold never yields)", id, out, offers)
	}
	if s := status(t, q, j); s != StatusQueued {
		t.Fatalf("status past bound = %v, want queued (held, never failed)", s)
	}

	// Gate taxonomy: the named-model hold yields nothing at any age...
	now := clk.Now()
	d := q.gate.Gate(holdState{Reason: NamedModelHold, Unblock: false, Age: 2 * 1801 * time.Second}, 3, now)
	if !d.Hold || d.Release || d.Reason != NamedModelHold {
		t.Fatalf("gate(NamedModelHold, unmet, past bound) = %+v, want Hold with readable reason", d)
	}
	// ...while a policy hold releases past the same bound (contrast pair).
	p := q.gate.Gate(holdState{Reason: MaintenanceHold, Age: 2 * 1801 * time.Second}, 3, now)
	if !p.Release || p.Hold {
		t.Fatalf("gate(MaintenanceHold, past bound) = %+v, want Release (policy hold is bound-bounded)", p)
	}
	// And the gate's named condition, once met, is dispatchable.
	if d := q.gate.Gate(holdState{Reason: NamedModelHold, Unblock: true, Age: 0}, 3, now); d.Hold || d.Release {
		t.Fatalf("gate(NamedModelHold, met) = %+v, want dispatchable", d)
	}

	// Positive: the exact profile releases the hold even while starved.
	prof.loaded = "model-coder"
	if id, out, _ := dispatchPass(t, q); out != OfferAccepted || id != j {
		t.Fatalf("dispatch after profile load = (%q,%v), want (%q, OfferAccepted)", id, out, j)
	}
}

// TestInv14HoldNeverReordersPeers: the hold is eligibility only. A held job
// with a BETTER rank than its peers does not reorder them (they keep FIFO
// order within their band) and is not dispatched; when its profile loads it
// dispatches on its own rank.
func TestInv14HoldNeverReordersPeers(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	prof := &fakeProfiles{loaded: ""}
	q := newModelHarness(t, clk, prof)

	a := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3) // older peer
	clk.Advance(time.Second)
	h := admitNamed(t, q, "service:h", "model-coder", 2) // better rank, held
	clk.Advance(time.Second)
	b := admitLabeled(t, q, "service:b", "model-coding", "chat.interactive", 3) // newer peer

	// Peers dispatch in their own rank order: the held P2 disturbs nothing.
	for i, want := range []string{a, b} {
		id, out, _ := dispatchPass(t, q)
		if out != OfferAccepted || id != want {
			t.Fatalf("dispatch %d = (%q,%v), want (%q, OfferAccepted) (hold must not reorder peers)", i+1, id, out, want)
		}
	}
	// Held job is still queued, then dispatches on its own rank once released.
	if s := status(t, q, h); s != StatusQueued {
		t.Fatalf("held job status = %v, want queued", s)
	}
	prof.loaded = "model-coder"
	if id, out, _ := dispatchPass(t, q); out != OfferAccepted || id != h {
		t.Fatalf("dispatch after release = (%q,%v), want (%q, OfferAccepted)", id, out, h)
	}
}

// TestInv14ReleasedWorkFollowsChainEligibility: once the hold releases, the
// job dispatches through its persona card chain (INV-queue-15): the first FREE
// entry in declared order.
func TestInv14ReleasedWorkFollowsChainEligibility(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	prof := &fakeProfiles{loaded: "model-coder"}
	reg := fixtureRegistry(t)
	chain := []string{"GPU-A", "remote-device-a"}
	q := newModelHarnessRegistry(t, clk, reg, prof, func(j Job) []string { return chain })

	j := admitNamed(t, q, "service:a", "model-coder", 3)
	seam := newChainSeam("GPU-A") // GPU-A busy; remote-device-a free

	id, out := dispatchChain(t, q, seam)
	if out != OfferAccepted || id != j {
		t.Fatalf("dispatch = (%q,%v), want (%q, OfferAccepted)", id, out, j)
	}
	if got := lastEntry(t, seam); got != "remote-device-a" {
		t.Fatalf("dispatched to %q, want remote-device-a (first free chain entry, INV-queue-15)", got)
	}
}

// TestInv14HoldVocabularyAndCategory: the hold reason is the contract's stable
// vocabulary (`named_model_not_loaded`, docs/contracts/queue.md holds table) and
// classifies as a correctness hold — the typed enum and its category are the
// two places that must agree with the contract.
func TestInv14HoldVocabularyAndCategory(t *testing.T) {
	if NamedModelHold != HoldReason("named_model_not_loaded") {
		t.Fatalf("NamedModelHold = %q, want %q (contract holds table)", NamedModelHold, "named_model_not_loaded")
	}
	if NamedModelHold.category() != CorrectnessHold {
		t.Fatalf("NamedModelHold category = %v, want CorrectnessHold (unbounded; starvation never releases it)", NamedModelHold.category())
	}
}
