package arbiter

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

func TestConfiguredDefaultResidentLetsEqualExternalBatchRun(t *testing.T) {
	t.Parallel()
	a, _, vr, loaded := flipBackCard(t)
	card, _ := a.reg.Card(fixtureCard)
	*loaded = card.ResidentModelKey()
	queueWaits(t, a, "ordinary-resident", *loaded, 2)
	borrow := borrower(externalRender1, 2, 1001)
	borrow.JobID = "render-first"
	flip := a.Acquire(borrow)
	if flip.Grant == nil || flip.Grant.Decision != wire.RuntimeDecisionStop || flip.Grant.Runtime != *loaded {
		t.Fatalf("idle configured default must receive the stop: %+v", flip)
	}
	*loaded, vr.free[fixtureCard] = "", 50000
	if got := a.Acquire(borrow); got.State != "granted" {
		t.Fatalf("Persona-A did not get the empty card: %+v", got)
	}
	resident := req("slot", 2, 1000)
	resident.JobID = "ordinary-resident"
	if got := a.Acquire(resident); got.State == "granted" {
		t.Fatal("default model took the active batch's card back")
	}
	borrow.JobID = "render-next"
	if got := a.Renew(borrow); got.State != "renewed" || got.Yielded {
		t.Fatalf("ordinary equal-priority work cut the batch at the job boundary: %+v", got)
	}
}
