package queue

import (
	"testing"
	"time"
)

// TestRefusalCooldownYieldsAtTheStarvationBound is the 2026-10-30 cooldown
// yield pin (INV-queue-6/7): the per-job refusal cooldown is a POLICY hold and
// every policy hold is bounded by the job's band window W(band) (the one
// starvation bound until 2026-11-25). Live incident: the
// actor's warm-window answered busy to sub-P1 work while a higher-priority
// park was held; every bounce re-armed an EXPONENTIAL cooldown (backoff.next(),
// max kept), so under steady P1 traffic sub-P1 jobs bounced for hours
// (3-hour-old P2/P3s observed queued with BOTH GPUs idle). Contrast: within
// the window the cooldown holds as designed (INV-queue-8 pacing).
func TestRefusalCooldownYieldsAtTheStarvationBound(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, reg)

	starved := admitQueued(t, q, "svc:starved", "model-coding", 3)

	// The exponential bounce residue: a cooldown far past the window.
	q.order.noteRefused(starved, float64(clk.Now().Unix())+10_000)

	// Within the window the cooldown holds (pacing — INV-queue-8).
	if id, _ := dispatchFirst(t, q); id != "" {
		t.Fatalf("dispatch within the bound = %s, want held (cooldown pacing)", id)
	}

	// Once due (W(3) for this P3) the cooldown YIELDS: the job re-competes and
	// takes the gap ("no GPU idle while work is queued" — the operator's law).
	clk.Advance(time.Duration(defaultBandWaits[2]+1) * time.Second)
	id, ok := dispatchFirst(t, q)
	if id != starved || !ok {
		t.Fatalf("dispatch past the bound = (%s,%v), want (%s,true) — the cooldown is a policy hold bounded by INV-queue-6/7", id, ok, starved)
	}
}
