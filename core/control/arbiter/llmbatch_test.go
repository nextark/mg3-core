package arbiter

// The personaA boundary ruling (operator 2026-12-13, llmbatch.go): a managed
// non-coder holder owes its card at its job boundary to an equal coder claim
// AT ONCE, and to an equal external (personaA) claim only when no P1
// coder/chat claim stands AND the holder's boundary has stood for the card's
// personaA grace (60 s on the card-1, 120 s on the card-2). The band-window
// starvation path is REMOVED from the managed boundary — "the fairness
// doesn't apply to persona-a". These tests pin that clock: every personaA hand is
// checked at boundary+1 s, at grace-1 s and at grace+1 s, and every
// starvation-shaped assertion is replaced by the ruling's own clock.

import (
	"testing"
	"time"
)

// taggerRunning has a managed job that is not a coder turn on the card and an
// equal external claim waiting behind it, at band 1.
func taggerRunning(t *testing.T, a *Arbiter) (Request, Request) {
	t.Helper()
	return taggerRunningAt(t, a, 1)
}

// taggerRunningAt is taggerRunning at band prio.
func taggerRunningAt(t *testing.T, a *Arbiter, prio int) (Request, Request) {
	t.Helper()
	onlyCoder(a, "turn-1")
	tag := req("slot", prio, 1000)
	tag.JobID = "tag-1"
	if res := a.Acquire(tag); res.State != "granted" {
		t.Fatalf("the tagger's acquire = %q", res.State)
	}
	render := borrower(externalRender1, prio, 1001)
	render.JobID = "render-1"
	if res := a.Acquire(render); res.State != refusalKindQueueBusy {
		t.Fatalf("the equal render behind a running job = %q, want %q", res.State, refusalKindQueueBusy)
	}
	return tag, render
}

func queuedFor(t *testing.T, a *Arbiter, job, unit string, prio int) {
	t.Helper()
	if err := a.SignalQueueDemand(QueueDemand{
		Card: fixtureCard, Owner: "queue:" + fixtureCard, JobID: job, Unit: unit, Priority: prio,
	}); err != nil {
		t.Fatalf("signal the queue's claim for %s: %v", job, err)
	}
}

// parkRenew renews the holder naming NO job — its job boundary (the personaA
// grace's clock starts here).
func parkRenew(tag Request) Request {
	tag.JobID = ""
	return tag
}

func TestQueuedLLMBatchIsNotCutByAnEqualExternal(t *testing.T) {
	t.Parallel()

	t.Run("nothing queued behind it: the card goes to the render at the boundary after the grace", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		tag, _ := taggerRunning(t, a)
		park := parkRenew(tag)
		if r := a.Renew(park); r.Yielded {
			t.Fatalf("a park renewal at the boundary yielded before the persona-a grace: %+v", r)
		}
		// Inside the grace: the render's claim stands, the holder keeps the
		// card (the 2026-11-09 !batch hand is now owed the grace).
		clk.advance(a.cardExternalBoundaryGrace(fixtureCard) - time.Second)
		if r := a.Renew(park); r.Yielded {
			t.Fatalf("one second before the grace the holder handed the card to the equal render: %+v", r)
		}
		clk.advance(time.Second)
		if r := a.Renew(park); !r.Yielded || r.YieldReason != "same_priority_waiter" {
			t.Fatalf("past the grace the holder's boundary = %+v, want the same_priority_waiter yield", r)
		}
	})

	t.Run("its runtime's next equal job is queued: it keeps the card through the grace too", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		tag, _ := taggerRunning(t, a)
		queuedFor(t, a, "tag-2", "model-coding", 1)
		park := parkRenew(tag)
		if r := a.Renew(park); r.Yielded {
			t.Fatalf("a park renewal with its next job queued yielded to the equal render: %+v", r)
		}
		// The park continues (renewals naming no job leave the anchor
		// standing) — inside the grace the holder still keeps the card even
		// though its batch has drained: the ruling's personaA hand is the ONLY
		// personaA path and it owes the grace (ruling 3: the fairness does not
		// apply to personaA).
		clk.advance(a.cardExternalBoundaryGrace(fixtureCard) - time.Second)
		if r := a.Renew(park); r.Yielded {
			t.Fatalf("inside the grace the holder handed the card to the equal render: %+v", r)
		}
		clk.advance(time.Second)
		if r := a.Renew(park); !r.Yielded {
			t.Fatalf("past the grace with its batch drained the holder must hand the card to the waiting render: %+v", r)
		}
	})

	t.Run("the queue's claim for the job that is running is not a next job", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		tag, _ := taggerRunning(t, a)
		queuedFor(t, a, "tag-1", "model-coding", 1)
		// The renewal names the SAME in-flight job: a mid-job heartbeat. The
		// anchor never armed (a heartbeat clears it), so the personaA hand can
		// never fire mid-job — the holder keeps the card.
		if r := a.Renew(tag); r.Yielded {
			t.Fatalf("the running job's own claim kept the card as if a next job were queued: %+v", r)
		}
	})

	t.Run("another runtime's job, or a weaker one, is not this batch", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		tag, _ := taggerRunning(t, a)
		queuedFor(t, a, "other-1", "another.runtime", 1)
		queuedFor(t, a, "tag-weak", "model-coding", 2)
		// Same-job renewal: a heartbeat, not the boundary — the holder keeps
		// the card (the personaA hand only fires at a BOUNDARY).
		if r := a.Renew(tag); r.Yielded {
			t.Fatalf("a queued job of another runtime or band cut the batch mid-job: %+v", r)
		}
	})

	t.Run("an equal queue job alone never makes the holder yield", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		onlyCoder(a, "turn-1")
		tag := req("slot", 1, 1000)
		tag.JobID = "tag-1"
		if res := a.Acquire(tag); res.State != "granted" {
			t.Fatalf("the tagger's acquire = %q", res.State)
		}
		queuedFor(t, a, "other-1", "another.runtime", 1)
		if r := a.Renew(tag); r.Yielded {
			t.Fatalf("a managed holder was told to yield to the queue's own equal job (the queue orders its jobs): %+v", r)
		}
	})

	t.Run("a card the batch released is the render's", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		tag, render := taggerRunning(t, a)
		park := parkRenew(tag)
		if r := a.Renew(park); r.Yielded {
			t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
		}
		clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
		if r := a.Renew(park); !r.Yielded {
			t.Fatalf("the tagger's boundary past the grace = %+v, want the yield", r)
		}
		if rel := a.Release(tag); rel.State != "released" {
			t.Fatalf("release = %q", rel.State)
		}
		// Its next job arrives in the gap, with its model still loaded.
		queuedFor(t, a, "tag-2", "model-coding", 1)
		next := tag
		next.JobID = "tag-2"
		if res := a.Acquire(next); res.State != refusalKindHigherPriorityWaiter {
			t.Fatalf("the tagger's next job on the card it yielded = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
		}
		if state := takes(a, render); state != "granted" {
			t.Fatalf("the render after the tagger's boundary = %q, want granted (never both refused)", state)
		}
	})
}

// TestExternalFairnessDoesNotApplyToTheManagedBoundary replaces the old
// starvation-bound test: an equal external claim that has waited its ENTIRE
// band window — at every band, at every checkpoint — never takes a managed
// batch's card through the band window at the boundary (ruling 3, operator
// 2026-12-13). The only personaA hands are the coder hand (at once) and the
// grace (the holder's boundary moment). The holder stays ACTIVE (mid-job)
// here: the acquire side's idle-flip/starvation paths (decision.go
// externalStarved, the idle-flip rule) are preserved by the ruling and belong
// to their own tests. Taking the removed path out is making any of these
// renewals yield.
func TestExternalFairnessDoesNotApplyToTheManagedBoundary(t *testing.T) {
	t.Parallel()
	for _, prio := range []int{2, 4} {
		t.Run(sprintf("P%d waited past its band window", prio), func(t *testing.T) {
			t.Parallel()
			a, clk := newArbWithBandWaits(t, uniformWaits(600))
			tag, _ := taggerRunningAt(t, a, prio)
			// The render's claim stands from t0 and is kept fresh; the batch's
			// own next job stands too — the old starvation path cut the batch
			// even with the next job queued.
			for waited := 0; waited <= 1800; waited += 60 {
				clk.advance(60 * time.Second)
				queuedFor(t, a, "tag-2", "model-coding", prio)
				// The holder renews its IN-FLIGHT job (the running job keeps
				// its work clock: the acquire side's idle-flip rule does not
				// fire on active work). Same-job renewal = heartbeat: the
				// personaA hand never fires mid-job (ruling 3's boundary is the
				// only personaA surface here).
				if r := a.Renew(tag); r.Yielded {
					t.Fatalf("P%d render cut the managed batch at %d s (band window %d): %+v", prio, waited, 600, r)
				}
				// Keep the render's claim fresh with the acquire ask; the
				// boundary check above is the ruling's assertion.
				render := borrower(externalRender1, prio, 1001)
				render.JobID = "render-1"
				a.Acquire(render)
			}
		})
	}
}

// TestClaimIsNeverDueAgainstAManagedBoundary replaces the old
// band-window-due test for the managed boundary: for every band, an equal
// external claim is NEVER owed a managed batch's card at the band window —
// the starvation path is gone (ruling 3). The personaA hand's clock is the
// holder's boundary grace, tested at the boundary in TestExternalWaitsTheGrace.
func TestClaimIsNeverDueAgainstAManagedBoundary(t *testing.T) {
	t.Parallel()
	windows := r2BandWaits
	for _, prio := range []int{2, 4} {
		t.Run(sprintf("P%d at its band window", prio), func(t *testing.T) {
			t.Parallel()
			a, clk := newArbWithBandWaits(t, windows)
			tag, _ := taggerRunningAt(t, a, prio)
			// The holder parks (the boundary) at the last second before the
			// window and checks at the window itself: the claim is not owed.
			clk.advance(time.Duration(windows[prio-1]-1) * time.Second)
			if r := a.Renew(parkRenew(tag)); r.Yielded {
				t.Fatalf("one second before W(%d) the batch was cut: %+v", prio, r)
			}
			clk.advance(time.Second)
			if r := a.Renew(parkRenew(tag)); r.Yielded {
				t.Fatalf("at W(%d) = %d s the batch was cut by the band window: %+v", prio, windows[prio-1], r)
			}
		})
	}
}

// TestCoderTurnIsUntouchedByTheBatchRule: a coder turn never yielded to an
// equal external claim, queued work or not; and a stronger claim cuts any
// batch.
func TestCoderTurnIsUntouchedByTheBatchRule(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	turn := req("slot", 1, 1000)
	turn.JobID = "turn-1"
	if res := a.Acquire(turn); res.State != "granted" {
		t.Fatalf("the coder's acquire = %q", res.State)
	}
	a.Acquire(borrower(externalRender1, 1, 1001))
	if r := a.Renew(turn); r.Yielded {
		t.Fatalf("a coder turn was told to yield to an equal render: %+v", r)
	}

	b, _, _, _, _ := newArb(t, false)
	onlyCoder(b, "turn-1")
	tag := req("slot", 2, 1000)
	tag.JobID = "tag-1"
	if res := b.Acquire(tag); res.State != "granted" {
		t.Fatalf("the P2 tagger's acquire = %q", res.State)
	}
	queuedFor(t, b, "tag-2", "model-coding", 2)
	b.Acquire(borrower(externalRender1, 1, 1001))
	if r := b.Renew(tag); !r.Yielded || r.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("a P2 batch with a P1 render waiting = %+v, want the higher_priority_waiter yield", r)
	}
}
