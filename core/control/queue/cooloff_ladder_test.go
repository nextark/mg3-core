package queue

// G5/G6 (the scheduling study's dispatch cooloff ladder + the KV-class
// tiebreak): the original's dispatch rank was
// (group, locality_rank, affinity_rank, runtime_rank, pri, seq) —
// queue/_dispatch.py:162-205 — with the window ladder from _runtime.py's
// class table (rec. rows 1-2: same-model canary 12s < cross-model P1 15s; the
// operator's floor 10-15s). Without the runtime tier every dispatch was a
// cold coin-flip (96-125s cold prefill vs 1.6-3.2s warm). Row 3, the 30s
// window after which any cross-runtime job fell back to FIFO, was removed by
// the operator's 2026-11-11 ruling (INV-queue-23; runtime_group_test.go).

import (
	"testing"
	"time"
)

// cooloffProfiles is the one-slot profile seam: every job targets the entry
// with this loaded runtime.
type cooloffProfiles struct{ loaded string }

func (p cooloffProfiles) LoadedProfile(Job) string   { return p.loaded }
func (p cooloffProfiles) EntryProfile(string) string { return p.loaded }

// ladderFixture builds an orderer over a temp store with controlled seams and
// every window at the maximum: the rank under test is the tiebreak, not the
// fairness term.
func ladderFixture(t *testing.T, loaded string, kv func(Job, string) int) (*priorityOrderer, *store, *fakeClock) {
	t.Helper()
	return ladderFixtureWith(t, loaded, kv, maxBandWaits)
}

// ladderFixtureWith is ladderFixture over the given band wait windows.
func ladderFixtureWith(t *testing.T, loaded string, kv func(Job, string) int, w [5]int) (*priorityOrderer, *store, *fakeClock) {
	t.Helper()
	st := newTempStore(t, "cooloff")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	runtimeOn := func(j Job, _ string) string { return j.NamedModel }
	var kvRanker func() func(Job, string) int
	if kv != nil {
		kvRanker = func() func(Job, string) int { return kv }
	}
	o := newOrderer(clk, stubBandWait(w), st,
		func(Job) []string { return []string{"entry-a"} }, nil, cooloffProfiles{loaded}, nil,
		runtimeOn, kvRanker, nil)
	return o, st, clk
}

// seedQueued inserts one queued row at the clock's now.
func seedQueued(t *testing.T, st *store, clk *fakeClock, id, model, session string, prio int) {
	t.Helper()
	j := Job{JobID: id, Persona: "model-chat", NamedModel: model, SessionID: session,
		Priority: prio, Status: StatusQueued, QueuedAt: float64(clk.Now().Unix())}
	if err := st.insert(j, float64(clk.Now().Unix())); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

// TestG5RuntimeStickinessHoldsTheLoadedRuntime is the G5 core as ruled on
// 2026-11-11 (INV-queue-23): the LOADED runtime's work outranks an older
// cross-runtime competitor for as long as such work is queued. Until that day
// the competitor went through FIFO once a 30s window lapsed; this test pinned
// that lapse and now pins that there is none.
func TestG5RuntimeStickinessHoldsTheLoadedRuntime(t *testing.T) {
	o, st, clk := ladderFixture(t, "rt-x", nil)
	// The cross-runtime competitor is OLDER: FIFO would pick it first.
	seedQueued(t, st, clk, "older-cross", "rt-y", "s2", 2)
	clk.Advance(time.Second)
	seedQueued(t, st, clk, "sticky", "rt-x", "s1", 2)

	// At once, past the retired 30s window, and ten minutes on (band 2 never
	// ages): the loaded runtime's job goes first despite being younger.
	for _, wait := range []time.Duration{0, 31 * time.Second, 10 * time.Minute} {
		clk.Advance(wait)
		if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "sticky" {
			t.Fatalf("%v later pick = %v, want the loaded runtime's job (no lapse)", wait, got)
		}
	}
	// With no work left for the loaded runtime the competitor goes.
	if _, ok, err := st.cas("sticky",
		`UPDATE jobs SET status='running', updated_at=? WHERE job_id=? AND status='queued'`,
		float64(clk.Now().Unix()), "sticky"); err != nil || !ok {
		t.Fatalf("consume pick: ok=%v err=%v", ok, err)
	}
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "older-cross" {
		t.Fatalf("pick with no loaded-runtime work queued = %v, want the competitor", got)
	}
}

// TestG5ClassLadder is what the 2026-11-11 ruling left of the ladder
// (INV-queue-23): the one cross-runtime competitor with a clock is a band-1
// coder turn, through 15s after the runtime switch ("a true P1 could never
// switch in" was the flat-window bug). A sessionless band-1 job and a band-2
// job have no clock and stay behind the loaded runtime's work. Until that day
// this test pinned the 15s window for a sessionless P1 and a 30s one for band
// 2. The canary's 12s stays the shortest window.
func TestG5ClassLadder(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		prio          int
		through       bool
	}{
		{"band-1 coder turn", "ses-coder", 1, true},
		{"band-1 sessionless job", "", 1, false},
		{"band-2 job with a session", "ses-other", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o, st, clk := ladderFixture(t, "rt-x", nil)
			seedQueued(t, st, clk, "cross", "rt-y", tc.session, tc.prio)
			o.observeRank(mustRows(t, st), float64(clk.Now().Unix())) // the switch anchor at t0
			clk.Advance(10 * time.Second)
			seedQueued(t, st, clk, "sticky", "rt-x", "", tc.prio)

			clk.Advance(3 * time.Second) // t0+13s: inside the 15s window
			if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "sticky" {
				t.Fatalf("at 13s pick = %v, want the loaded runtime's job", got)
			}
			want := "sticky"
			if tc.through {
				want = "cross" // older: FIFO decides once the coder's window lapsed
			}
			for _, wait := range []time.Duration{3 * time.Second, 4 * time.Minute} { // t0+16s, then far later
				clk.Advance(wait)
				if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != want {
					t.Fatalf("%v later pick = %v, want %s", wait, got, want)
				}
			}
		})
	}
	if sameModelCanaryGrace >= crossModelP1Grace {
		t.Fatalf("the canary's window must stay the shortest: %v < %v", sameModelCanaryGrace, crossModelP1Grace)
	}
}

// TestG6KVTiebreakWarmAffine is G6's KV-class tiebreak (the original's
// locality_rank — _cache_policy.py:30-33): at equal standing the WARM cache
// ranks first (warm-affine), protecting the coder's KV at equal priority.
func TestG6KVTiebreakWarmAffine(t *testing.T) {
	kv := func(j Job, _ string) int {
		switch j.JobID {
		case "warm":
			return 0
		case "parked":
			return 1
		default:
			return 2
		}
	}
	o, st, clk := ladderFixture(t, "rt-x", kv)
	seedQueued(t, st, clk, "cold", "rt-x", "s1", 2)
	seedQueued(t, st, clk, "warm", "rt-x", "s2", 2)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "warm" {
		t.Fatalf("pick = %v, want the warm-KV job first (warm-affine)", got)
	}
}

// TestG6CanaryKeepAhead is the same-session canary window (rec. row 1: the
// 12s operator floor): the picked session's own next job ranks ahead within
// the window; the window expires so an idle canary never holds the card.
// The seeds are admission-ordered (canary-1 first): the pre-fix first pick
// here was decided by the job-id tiebreak ("canary-1" < "peer"), not FIFO —
// P0's seq FIFO made that visible, so the fixture now expresses the comment's
// actual claim (FIFO) instead of the coin flip it used to ride.
func TestG6CanaryKeepAhead(t *testing.T) {
	o, st, clk := ladderFixture(t, "rt-x", nil)
	seedQueued(t, st, clk, "canary-1", "rt-x", "canary", 2)
	seedQueued(t, st, clk, "peer", "rt-x", "other", 2)
	// The canary's job is picked.
	first := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil)
	if first == nil || first.JobID != "canary-1" {
		t.Fatalf("first pick = %v, want the canary's job (FIFO — first admitted)", first)
	}
	// The entry accepts it (out of the queued set): its own accept anchors the
	// window (CO-7: the accept, not the pick, is the canary's activity).
	if _, ok, err := st.cas("canary-1",
		`UPDATE jobs SET status='running', updated_at=? WHERE job_id=? AND status='queued'`,
		float64(clk.Now().Unix()), "canary-1"); err != nil || !ok {
		t.Fatalf("consume pick: ok=%v err=%v", ok, err)
	}
	o.recordAccept(*first, "", float64(clk.Now().Unix()))
	// The canary's follow-up (younger, same session) stays ahead of the older
	// peer while its tool loop is live.
	clk.Advance(time.Second)
	seedQueued(t, st, clk, "canary-2", "rt-x", "canary", 2)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "canary-2" {
		t.Fatalf("inside the 12s canary window pick = %v, want the canary's follow-up", got)
	}
	// The window expires: the older peer goes.
	clk.Advance(sameModelCanaryGrace)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "peer" {
		t.Fatalf("after the canary window pick = %v, want the older peer", got)
	}
}

// mustRows reads every store row (the ordering's own view).
func mustRows(t *testing.T, st *store) []Job {
	t.Helper()
	rows, err := st.listAll()
	if err != nil {
		t.Fatalf("listAll: %v", err)
	}
	return rows
}
