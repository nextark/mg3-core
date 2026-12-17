package arbiter

import (
	"github.com/nextark/mg3-core/core/wire"
	"testing"
)

func TestFableGrantableProfile_SProtectsItsRAM(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		avail         int64
		observable    bool
		excludedRuntimeRefusal string
	}{
		{"grantable", 40 * gib, true, ""},
		{"actual shortage", 37 * gib, true, "host_ram_fit"},
		{"unknown available", 40 * gib, false, "host_ram_unknown=mem_available_unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, reserve4)
			f.avail = 55 * gib
			coder := reqUnit(fixtureCard, "coder", "model-coding", 1, 1000)
			f.a.SetCoderTurnReporter(func(job string) bool { return job == coder.JobID })
			if got := f.a.Acquire(coder); got.State != "granted" {
				t.Fatalf("coder state = %s, want grant", got.State)
			}
			excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 1, 1001)
			if got := f.a.Acquire(excluded_runtime); got.State == "granted" {
				t.Fatal("an excluded runtime displaced a live coder")
			}
			if got := f.a.Release(coder); got.State != "released" {
				t.Fatalf("coder state = %s, want release", got.State)
			}
			// Model a completed drain: no loaded runtime is reported, and the
			// new available value comes from the host probe, not assumed credit.
			f.avail, f.availOK = tc.avail, tc.observable
			if tc.excludedRuntimeRefusal != "" {
				hostLockWhy(t, f, excluded_runtime, f.a.Acquire(excluded_runtime), tc.excludedRuntimeRefusal)
				return
			}
			picture := render(thirdCard, "gpu-persona-a-free-card", "picture", 2, 8*gib)
			got := f.a.Acquire(picture)
			if got.State != refusalKindHostLock || f.a.extOutcome[picture.Card+"|"+picture.Owner] != "host_lock|excluded_claim_owed=excluded_runtime|-" {
				t.Fatalf("grantable an excluded runtime must retain its RAM: state=%s outcome=%s", got.State, f.a.extOutcome[picture.Card+"|"+picture.Owner])
			}
			flip := f.a.Acquire(excluded_runtime)
			if flip.State != "busy" || flip.Grant == nil || flip.Grant.Decision != wire.RuntimeDecisionStop {
				t.Fatalf("owed an excluded runtime must advance to the exact resident stop: %+v", flip)
			}
			// The fixture reports positive empty-card VRAM; consume the stop
			// decision and let the same waiting job retry at its hint.
			f.clk.advance(flip.RetryAfter)
			if got := f.a.Acquire(excluded_runtime); got.State != "granted" {
				t.Fatalf("owed an excluded runtime must grant after the stop: state=%s refusal=%+v", got.State, got.Refusal)
			}
		})
	}
}
