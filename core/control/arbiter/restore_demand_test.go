package arbiter

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// TestOwedRestoreWaitsWhileAClaimWaits pins PLAN.md F9 (2026-11-04 11:34): an
// owed resident restore must not ship while a waiting claim stands on the
// card. The waiter takes the card; the restore stays owed for its release.
func TestOwedRestoreWaitsWhileAClaimWaits(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.armResident(fixtureCard)

	coder := req("coder", 2, 1000)
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("coder acquire = %q", res.State)
	}
	render := req("gpu-persona-a-render", 2, 1001)
	render.Unit = ""
	if res := a.Acquire(render); res.State == "granted" {
		t.Fatalf("the waiter took a live holder's card: %q", res.State)
	}
	if res := a.Release(coder); res.State != "released" {
		t.Fatalf("coder release = %q", res.State)
	}
	// The released row carries the flip debt; its restore is owed.
	a.notePendingRestore(fixtureCard, "coder", clk.now().Add(-time.Minute))

	clk.advance(2 * time.Second)
	late := a.Acquire(req("late", 4, 1002)) // weaker, refused behind the P2 claim
	if late.State == "granted" {
		t.Fatalf("a weaker request took the card past a waiting P2 claim: %q", late.State)
	}
	if late.Grant != nil && late.Grant.Decision == wire.RuntimeDecisionStart && late.Grant.JobID == "" {
		t.Fatalf("a resident restore shipped while a claim was waiting: %+v", late.Grant)
	}
	if _, owed := a.pendingRestore[fixtureCard]; !owed {
		t.Fatal("the restore must stay owed while the waiter stands")
	}
}
