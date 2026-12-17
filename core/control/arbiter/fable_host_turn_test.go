package arbiter

import (
	"testing"
	"time"
)

// Runtime-only overlay: reproduce the incident without editing locked core.
func TestFableUngrantableProfile_SDoesNotBarFreeCard(t *testing.T) {
	for _, priority := range []int{1, 2} {
		t.Run(sprintf("render-P%d", priority), func(t *testing.T) {
			f := newLedgerArb(t, reserve4)
			f.avail = 55 * gib
			coder := reqUnit(fixtureCard, "coder", "model-coding", 1, 1000)
			f.a.SetCoderTurnReporter(func(job string) bool { return job == coder.JobID })
			if got := f.a.Acquire(coder); got.State != "granted" {
				t.Fatalf("coder must be granted: %+v", got)
			}
			f.loaded[fixtureCard] = "model-coding"
			f.anon[ledgerUnit("model-coding")] = 12 * gib
			f.avail = 26 * gib // 34 GiB an excluded runtime fits only after replacing the coder.
			excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 1, 1001)
			if got := f.a.Acquire(excluded_runtime); got.State == "granted" {
				t.Fatal("an excluded runtime must not displace the active P1 coder")
			}
			if priority == 1 {
				// Keep both holder and claim alive past the equal-band wait.
				for n := 0; n < 6; n++ {
					f.clk.advance(60 * time.Second)
					if got := f.a.Renew(coder); got.State != "renewed" {
						t.Fatalf("coder renewal: %+v", got)
					}
					if got := f.a.Acquire(excluded_runtime); got.State == "granted" {
						t.Fatal("waiting an excluded runtime displaced the active P1 coder")
					}
				}
			}
			picture := render(thirdCard, "gpu-persona-a-free-card", "picture", priority, 8*gib)
			got := f.a.Acquire(picture)
			if got.State == "granted" {
				if renewal := f.a.Renew(coder); renewal.State != "renewed" {
					t.Fatalf("the other card's coder lost its lease: %+v", renewal)
				}
				return
			}
			outcome := f.a.extOutcome[picture.Card+"|"+picture.Owner]
			f.a.WithdrawDemand(excluded_runtime)
			if control := f.a.Acquire(picture); control.State != "granted" {
				t.Fatalf("fit control without an excluded runtime claim must grant: %+v", control)
			}
			if got.State != "granted" {
				t.Fatalf("fit control granted, but ungrantable an excluded runtime bars free card: state=%s outcome=%s", got.State, outcome)
			}
		})
	}
}
