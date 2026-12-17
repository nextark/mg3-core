package arbiter

// Every yield a renewal reports is one journal line per change, never one per
// heartbeat (yieldlog.go). On 2026-11-10 whether the reviewer's lease had been
// told to yield to the P1 render had to be inferred from its boundary drains.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// traced captures one arbiter's lease-event lines.
func traced(a *Arbiter) *[]string {
	lines := &[]string{}
	a.logf = func(format string, args ...any) {
		*lines = append(*lines, fmt.Sprintf(format, args...))
	}
	return lines
}

// advised returns the yield_advised lines among the captured ones.
func advised(lines *[]string) []string {
	var out []string
	for _, l := range *lines {
		if strings.Contains(l, " event=yield_advised ") {
			out = append(out, l)
		}
	}
	return out
}

func wantFields(t *testing.T, line string, fields ...string) {
	t.Helper()
	for _, f := range fields {
		if !strings.Contains(line+" ", " "+f+" ") {
			t.Fatalf("the yield line lacks %q:\n%s", f, line)
		}
	}
}

func TestRenewalYieldIsLoggedOncePerChange(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	lines := traced(a)

	if res := a.Acquire(req("slot", 2, 1000)); res.State != "granted" {
		t.Fatalf("the P2 job's acquire = %q", res.State)
	}
	if r := a.Renew(req("slot", 2, 1000)); r.Yielded || len(advised(lines)) != 0 {
		t.Fatalf("a renewal with nothing waiting reported or logged a yield: %+v %v", r, advised(lines))
	}
	ext := borrower(strongerExternal, 1, 1001)
	if res := a.Acquire(ext); res.State == "granted" {
		t.Fatalf("the P1 external took a running job's card")
	}

	// Five heartbeats of the same advice: one line.
	for i := 0; i < 5; i++ {
		clk.advance(5 * time.Second)
		if r := a.Renew(req("slot", 2, 1000)); !r.Yielded {
			t.Fatalf("heartbeat %d lost the yield: %+v", i, r)
		}
	}
	got := advised(lines)
	if len(got) != 1 {
		t.Fatalf("five heartbeats of one advice logged %d lines, want 1:\n%s", len(got), strings.Join(got, "\n"))
	}
	wantFields(t, got[0], "card="+fixtureCard, "owner=slot", `role="model-coding"`, "priority=2",
		"reason="+refusalKindHigherPriorityWaiter, "job=job-slot", "demand_owner="+strongerExternal,
		"demand_priority=1", "demand_wait_secs=5")

	// The lease moves to its next job with the claim still standing: a change.
	next := nextJob("slot", 2, 1000)
	a.Renew(next)
	a.Renew(next)
	if got = advised(lines); len(got) != 2 {
		t.Fatalf("a new job under the same advice logged %d lines in all, want 2", len(got))
	}
	wantFields(t, got[1], "job=job-slot-2", "demand_owner="+strongerExternal)

	// The claim leaves and comes back: the advice ends, then is news again.
	if r := a.Release(ext); r.State != "released" {
		t.Fatalf("the external's cancel = %q", r.State)
	}
	if r := a.Renew(next); r.Yielded {
		t.Fatalf("a renewal with the claim withdrawn still yields: %+v", r)
	}
	again := ext // the same requester, back with its next job
	again.JobID = "render-2"
	if res := a.Acquire(again); res.State == "granted" {
		t.Fatalf("the returning P1 external took a running job's card")
	}
	a.Renew(next)
	a.Renew(next)
	if got = advised(lines); len(got) != 3 {
		t.Fatalf("the same advice after a renewal that reported none logged %d lines in all, want 3", len(got))
	}
	wantFields(t, got[2], "job=job-slot-2", "demand_owner="+strongerExternal)
}

// TestEveryYieldReasonLeavesItsLine walks the reasons a renewal can report.
func TestEveryYieldReasonLeavesItsLine(t *testing.T) {
	t.Parallel()

	t.Run(yieldReasonIdleFlip, func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		lines := traced(a)
		a.Acquire(req("coder", 2, 1000))
		park := req("coder", 2, 1000)
		park.JobID = ""
		a.Renew(park)
		render := borrower("gpu-persona-a-0123456789ab", 2, 1001)
		a.Acquire(render)
		clk.advance(31 * time.Second)
		if res := a.Acquire(render); res.YieldReason != yieldReasonIdleFlip {
			t.Fatalf("the idle flip did not fire: %+v", res)
		}
		a.Renew(park)
		a.Renew(park)
		got := advised(lines)
		if len(got) != 1 {
			t.Fatalf("the delivered idle flip logged %d lines, want 1: %v", len(got), got)
		}
		wantFields(t, got[0], "reason="+yieldReasonIdleFlip, "job=", "demand_owner=gpu-persona-a-0123456789ab", "demand_priority=2")
	})

	t.Run("same_priority_waiter to a managed holder", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		a.SetCoderTurnReporter(func(string) bool { return false })
		lines := traced(a)
		a.Acquire(req("tagger", 1, 1000))
		a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
		// The personaA boundary grace (operator 2026-12-13): the hand is owed
		// at the BOUNDARY (a park renewal) past the card's grace. The four
		// heartbeats before it never yield (the job runs); the boundary
		// renewal inside the grace never yields either; past the grace the
		// boundary reports the yield — once per change, never per heartbeat.
		park := req("tagger", 1, 1000)
		park.JobID = ""
		for i := 0; i < 4; i++ {
			a.Renew(req("tagger", 1, 1000))
		}
		if r := a.Renew(park); r.Yielded {
			t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
		}
		clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
		if r := a.Renew(park); !r.Yielded {
			t.Fatalf("the boundary past the grace must report the yield: %+v", r)
		}
		a.Renew(park)
		a.Renew(park)
		got := advised(lines)
		if len(got) != 1 {
			t.Fatalf("the boundary yield logged %d lines, want 1 (it logged every heartbeat until 2026-11-11)", len(got))
		}
		wantFields(t, got[0], "reason=same_priority_waiter", "owner=tagger", "job=")
	})

	t.Run("same_priority_waiter to an external holder at its boundary", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		lines := traced(a)
		ext := borrower("persona-a", 1, 1001)
		a.Acquire(ext)
		c := queueClaim("async-v1-waiter")
		c.CreatedAt, c.WaitStart = a.now(), a.now()
		if err := a.store.insertClaim(fixtureCard, c); err != nil {
			t.Fatal(err)
		}
		boundary := ext
		boundary.JobID = "job-persona-a-2"
		a.Renew(boundary)
		a.Renew(boundary)
		got := advised(lines)
		if len(got) != 1 {
			t.Fatalf("the external's boundary yield logged %d lines, want 1: %v", len(got), got)
		}
		wantFields(t, got[0], "reason=same_priority_waiter", `role=""`, "job=job-persona-a-2", "demand_owner="+c.OwnerID, `demand_unit="card-a-q6"`)
	})

	t.Run("host_ram_priority", func(t *testing.T) {
		t.Parallel()
		a, _, _ := newExcludedPeerArb(t)
		lines := traced(a)
		peer := req("slot", 2, 1000)
		peer.Unit = excludedPeerKey
		if res := a.Acquire(peer); res.State != "granted" {
			t.Fatalf("the excluded peer's acquire = %q", res.State)
		}
		a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
		a.Renew(peer)
		a.Renew(peer)
		got := advised(lines)
		if len(got) != 1 {
			t.Fatalf("the excluded holder's yield logged %d lines, want 1: %v", len(got), got)
		}
		wantFields(t, got[0], "reason=host_ram_priority", `role="`+excludedPeerKey+`"`)
	})
}

// TestYieldTraceStateIsBounded: the dedupe state holds one entry per lease
// that still has a row. A release forgets its lease; a lease that vanished
// without one (reaped, re-granted) is dropped when the next new entry lands.
func TestYieldTraceStateIsBounded(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	traced(a)

	a.Acquire(req("slot", 2, 1000))
	a.Acquire(borrower(strongerExternal, 1, 1001))
	a.Renew(req("slot", 2, 1000))
	if len(a.yieldNoted) != 1 {
		t.Fatalf("one yielding lease holds %d entries", len(a.yieldNoted))
	}
	if r := a.Release(req("slot", 2, 1000)); r.State != "released" {
		t.Fatalf("release = %q", r.State)
	}
	if len(a.yieldNoted) != 0 {
		t.Fatalf("a released lease left %d entries", len(a.yieldNoted))
	}

	// Leases that ended with no release of their own.
	for i := 0; i < 40; i++ {
		a.yieldNoted[fmt.Sprintf("gone-%d", i)] = "job|reason|owner"
	}
	a.Acquire(req("slot", 2, 1000)) // the same job resumes on its own row
	a.Renew(req("slot", 2, 1000))
	if len(a.yieldNoted) != 1 {
		t.Fatalf("after a new entry the state holds %d entries, want 1 (rows that are gone must be dropped)", len(a.yieldNoted))
	}
}
