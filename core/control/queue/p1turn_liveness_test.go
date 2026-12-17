package queue

// D41 — the mid-sequence liveness guard (the 2026-12-10 15:44–15:47 live
// incident). Entry card-GPU-11111111…, runtime card-1-model-q, conversation A
// (root 4d4a4e1def3a4314) and B (subagent 7f10c7294200ff80): B was accepted,
// A's root job (FAMILY branch) took the card mid-B-sequence inside B's pending
// 20 s tool gap, and B's tool loop then ping-ponged the card (8 rounds). The
// operator's rule: a conversation is LIVE while its turns/tool-rounds keep
// arriving within a bounded window; other same-runtime conversations can't take
// the card mid-sequence.
//
// The state is per (entry, conversation): inProg counts the conversation's
// generating turns, toolEnd its last tool-followup turn end, lastAccept its
// last accept (the freshness anchor). The guard holds while the entry's tracked
// owner is mid-sequence: an ESTABLISHED other candidate (no accept on the entry
// within the residency window) waits (reason=tool_gap); a FRESH candidate (the
// spawn exemption) still starts; the due branch (fairness ceiling) and the
// owner's own-job paths are untouched.
//
// Harness: the p1turn_test.go pattern — drive chooseP1 directly with the
// liveness state recorded by accept/end.

import (
	"testing"
)

// TestP1MidSequenceLivenessHoldsAnEstablishedPeer: the live incident. Owner B
// is mid-sequence — its turn ended WITH a tool followup 1 s ago (a pending tool
// round inside the 420 s liveness bound, inside its own 20 s tool gap). A
// conversation A (ESTABLISHED: its own accept on the entry inside the residency
// window) has a job ready. With the guard on (ownerLive=true) A does NOT take
// the entry: the decision waits the owner's live sequence (reason=tool_gap,
// empty winner). Today A wins (rotate). FAILS TODAY.
func TestP1MidSequenceLivenessHoldsAnEstablishedPeer(t *testing.T) {
	t.Parallel()
	const bound = 420.0 // the card's abandoned_idle_secs (both live cards)

	// The owner B's sequence: accepted at t=990, its turn ends WITH a tool
	// followup at t=1000 (a pending tool round). B is the tracked owner.
	p := newP1Turns(true)
	p.liveBound = func(string) float64 { return bound }
	entry := "GPU-A"
	b := Job{JobID: "b1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "B", QueuedAt: 985}
	p.accept(b, 990.0, "model-q", 0)
	b.Status, b.ToolFollowup = StatusDone, true
	p.end(b, 1000.0)

	// B is live: a pending tool round 25 s ago, inside the 420 s bound — and
	// OUTSIDE B's own 20 s tool gap (the existing gap branch must not be the
	// one holding: the incident's hold is the mid-SEQUENCE one, inside the
	// owner's pending tool round).
	if !p.seqLive(entry, "B", 1025.0, bound) {
		t.Fatal("B must be live: its tool-followup turn ended 25 s ago, inside the bound")
	}
	taken, _ := p.snapshot(entry, "", 1025.0)
	if taken.owner != "B" {
		t.Fatalf("tracked owner = %q, want B", taken.owner)
	}

	// A is ESTABLISHED: its own accept on the entry (1020) is inside the 300 s
	// residency window at now=1025 — it is not a new conversation.
	a := Job{JobID: "a1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "A", QueuedAt: 1015}
	p.accept(a, 1020.0, "model-q", 0)
	if p.convFresh(entry, "A", 1025.0) {
		t.Fatal("A must be established: its accept (1020) is inside the residency window")
	}

	// A's candidate: established (fresh=false). With the guard on, A does NOT
	// take the entry — the entry waits the owner's live sequence. FAILS TODAY
	// (A wins rotate: the owner's own 20 s gap has lapsed, the rotation hands
	// the card over mid-B-sequence).
	aCand := p1Candidate{job: "a1", owner: "A", runtime: "model-q", queued: 1021, fresh: false}
	if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1025.0, 300, 0, true); got != "" || why != "tool_gap" {
		t.Fatalf("established A over a live owner = %q/%q, want (empty)/tool_gap (the entry waits the owner's live sequence)", got, why)
	}
	// Contrast (today's behavior preserved): with the guard off (ownerLive=
	// false — a hand-built orderer) A rotates exactly as before.
	if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1025.0, 300, 0, false); got != "a1" || why != "rotate" {
		t.Fatalf("established A with the guard off = %q/%q, want a1/rotate (today's behavior)", got, why)
	}
}

// TestP1MidSequenceLivenessReleases: the releases — the owner quiet past the
// bound, the owner genuinely idle (a non-tool turn end), and the owner's OWN
// job — each let an established peer take the entry. Plus the spawn exemption:
// a FRESH peer over a live owner still starts, and the due branch (fairness
// ceiling) still caps the wait.
func TestP1MidSequenceLivenessReleases(t *testing.T) {
	t.Parallel()
	const bound = 420.0
	entry := "GPU-A"

	// newOwner: the owner B accepted at `accept` and ended at `end` (tool or
	// not); returns the tracked turn record.
	newOwner := func(p *p1Turns, accept, end float64, tool bool) p1Turn {
		b := Job{JobID: "b1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "B", QueuedAt: accept - 5}
		p.accept(b, accept, "model-q", 0)
		b.Status, b.ToolFollowup = StatusDone, tool
		p.end(b, end)
		taken, _ := p.snapshot(entry, "", end)
		return taken
	}
	// establishedPeer: A accepted on the entry at `accept` (freshness anchor)
	// with a queued job at `queued`.
	establishedPeer := func(p *p1Turns, accept, queued float64) p1Candidate {
		a := Job{JobID: "a1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "A", QueuedAt: queued - 1}
		p.accept(a, accept, "model-q", 0)
		return p1Candidate{job: "a1", owner: "A", runtime: "model-q", queued: queued, fresh: !p.convFresh(entry, "A", queued+20)}
	}

	t.Run("the owner quiet past the bound rotates the peer", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		// B's tool end at 1000; now=1421: 421 s old — past the 420 s bound.
		taken := newOwner(p, 990, 1000, true)
		if p.seqLive(entry, "B", 1421.0, bound) {
			t.Fatal("the owner must not be live past the liveness bound")
		}
		// A established inside the residency window at 1421: accepted at 1415.
		aCand := establishedPeer(p, 1415, 1416)
		if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1421.0, 300, 0, true); got != "a1" || why != "rotate" {
			t.Fatalf("past the bound = %q/%q, want a1/rotate", got, why)
		}
	})

	// The 2026-12-10 20:08 incident, pinned: a tool end that NEVER gets its
	// round must NOT hold the card for the full abandoned bound. The live
	// incident: owner 21bacc56 ended with a tool followup at ~20:08, its round
	// never arrived, the guard held the card-1 with 4 ready P1 jobs for 4+
	// minutes (tool_gap grace_s=420), then the due ceiling forced a
	// cross-runtime flip (a full 35B reload) at 20:12. With the hold capped at
	// p1SeqHoldSecs the peer rotates at 61 s, not 420 s.
	t.Run("a silent tool end releases the peer at the hold cap, not the full bound", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		taken := newOwner(p, 990, 1000, true)
		// Inside the hold cap: the owner IS live (a round within 60 s is the
		// tail, not the norm — it may still arrive).
		if !p.seqLive(entry, "B", 1059.0, bound) {
			t.Fatal("a tool end 59 s old is still inside the hold cap — the owner is live")
		}
		// Past the hold cap (61 s): the round did not arrive — the conversation
		// is gone. FAILS WITHOUT THE CAP (the old code held to 420 s).
		if p.seqLive(entry, "B", 1061.0, bound) {
			t.Fatal("a tool end 61 s old is past the hold cap — the round never arrived, the owner is NOT live")
		}
		aCand := establishedPeer(p, 1058, 1059)
		if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1061.0, 300, 0, true); got != "a1" || why != "rotate" {
			t.Fatalf("silent tool end 61 s old = %q/%q, want a1/rotate (the cap releases at 60 s, not 420)", got, why)
		}
	})

	t.Run("a genuinely idle owner (non-tool end) rotates the peer", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		// B's last turn ended WITHOUT a tool followup (genuinely idle): no
		// toolEnd stamps, so the conversation is not mid-sequence.
		taken := newOwner(p, 990, 1000, false)
		if p.seqLive(entry, "B", 1010.0, bound) {
			t.Fatal("a genuinely idle conversation (tool=false end) is not mid-sequence")
		}
		aCand := establishedPeer(p, 1005, 1006)
		if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1010.0, 300, 0, true); got != "a1" || why != "rotate" {
			t.Fatalf("genuinely idle owner = %q/%q, want a1/rotate (today's rotation stands)", got, why)
		}
	})

	t.Run("the owner's own job is unaffected", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		taken := newOwner(p, 990, 1000, true)
		if !p.seqLive(entry, "B", 1010.0, bound) {
			t.Fatal("the owner must be live (the tool end stamped)")
		}
		// The owner's OWN follow-up queued inside the guard: the owner's own-
		// job path is untouched — it continues (the guard bars the PEER, never
		// the owner's own work). now=1025: past the owner's own 20 s gap (the
		// gap branch must not be the one deciding), the owner's own work still
		// continues.
		own := Job{JobID: "b2", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "B", QueuedAt: 1020}
		p.accept(own, 1021.0, "model-q", 0)
		ownCand := p1Candidate{job: "b2", owner: "B", runtime: "model-q", queued: 1021, fresh: true}
		if got, why := chooseP1([]p1Candidate{ownCand}, taken, entryP1{}, "model-q", 1025.0, 300, 0, true); got != "b2" || why != "continue" {
			t.Fatalf("owner's own job = %q/%q, want b2/continue (the owner is never held by its own sequence)", got, why)
		}
	})

	t.Run("a fresh peer over a live owner starts (the spawn exemption)", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		taken := newOwner(p, 990, 1000, true)
		if !p.seqLive(entry, "B", 1025.0, bound) {
			t.Fatal("the owner must be live (the tool end stamped)")
		}
		// A FRESH conversation (no accept on the entry within the residency
		// window — a new subagent/spawn): it still starts over the live owner.
		// now=1025: past the owner's own 20 s gap, so only the spawn exemption
		// can start it.
		if !p.convFresh(entry, "B9", 1025.0) {
			t.Fatal("B9 must read fresh (no accept on the entry)")
		}
		freshCand := p1Candidate{job: "b9", owner: "B9", runtime: "model-q", queued: 1020, fresh: true}
		if got, why := chooseP1([]p1Candidate{freshCand}, taken, entryP1{}, "model-q", 1025.0, 300, 0, true); got != "b9" || why != "rotate" {
			t.Fatalf("fresh peer over a live owner = %q/%q, want b9/rotate (the spawn exemption still starts)", got, why)
		}
	})

	t.Run("a live generation holds an established peer", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		b := Job{JobID: "b1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "B", QueuedAt: 985}
		p.accept(b, 990.0, "model-q", 0) // a generating turn, no end yet
		if !p.seqLive(entry, "B", 1000.0, bound) {
			t.Fatal("a generating turn is the strongest live state")
		}
		taken, _ := p.snapshot(entry, "", 1000.0)
		// An established peer (accepted on the entry inside the window) waits.
		a := Job{JobID: "a1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "A", QueuedAt: 995}
		p.accept(a, 996.0, "model-q", 0)
		aCand := p1Candidate{job: "a1", owner: "A", runtime: "model-q", queued: 996, fresh: false}
		if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1000.0, 300, 0, true); got != "" || why != "tool_gap" {
			t.Fatalf("established peer over a generating owner = %q/%q, want (empty)/tool_gap", got, why)
		}
	})

	t.Run("the due branch still caps the wait (fairness ceiling)", func(t *testing.T) {
		t.Parallel()
		p := newP1Turns(true)
		p.liveBound = func(string) float64 { return bound }
		taken := newOwner(p, 990, 1000, true)
		// An established peer that has waited its full window (the test's
		// 300 s): the due branch runs BEFORE the guard — the fairness ceiling
		// stands over the mid-sequence wait.
		aCand := p1Candidate{job: "a1", owner: "A", runtime: "model-q", queued: 700, fresh: false}
		if got, why := chooseP1([]p1Candidate{aCand}, taken, entryP1{}, "model-q", 1010.0, 300, 0, true); got != "a1" || why != "due" {
			t.Fatalf("due peer over a live owner = %q/%q, want a1/due (the window stands for same-model work)", got, why)
		}
	})
}

// TestP1LivenessStateIsPerConversationAndPruned: the liveness state is
// per-(entry, conversation), never shared across entries, and pruned at the
// same 1 h bound as the other maps.
func TestP1LivenessStateIsPerConversationAndPruned(t *testing.T) {
	t.Parallel()
	const bound = 420.0
	p := newP1Turns(true)
	entry := "GPU-A"
	a := Job{JobID: "a1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "A", QueuedAt: 985}
	p.accept(a, 990.0, "model-q", 0)
	// A different entry's conversation is independent: the state never leaks
	// across entries.
	other := Job{JobID: "x1", Persona: "model-coding", Priority: 1, ExecutedEntry: "GPU-B", SessionID: "A", QueuedAt: 985}
	p.accept(other, 990.0, "model-q", 0)
	if !p.seqLive("GPU-A", "A", 995.0, bound) || !p.seqLive("GPU-B", "A", 995.0, bound) {
		t.Fatal("each entry's liveness state is its own")
	}
	// A tool-followup end keeps the conversation live (the pending tool round).
	a.Status, a.ToolFollowup = StatusDone, true
	p.end(a, 1000.0)
	if !p.seqLive(entry, "A", 1010.0, bound) {
		t.Fatal("the tool end keeps the conversation live (the tool round is pending)")
	}
	// A conversation with no accept reads fresh.
	if !p.convFresh(entry, "NEVER", 1010.0) {
		t.Fatal("a conversation with no accept reads fresh")
	}
	// An accept inside the residency window reads established.
	recent := Job{JobID: "r1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "R", QueuedAt: 1005}
	p.accept(recent, 1008.0, "model-q", 0)
	if p.convFresh(entry, "R", 1010.0) {
		t.Fatal("R's accept (1008) is inside the residency window: established")
	}
	// Prune: a mark older than 1 h drops out (a lost terminal cannot hold the
	// entry forever; the band window caps every hold regardless).
	stale := Job{JobID: "s1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "OLD", QueuedAt: 1}
	p.accept(stale, 10.0, "model-q", 0)
	stale.Status, stale.ToolFollowup = StatusDone, true
	p.end(stale, 20.0)
	if !p.convFresh(entry, "OLD", 5000.0) {
		t.Fatal("OLD's accept (10) is past the residency window: fresh")
	}
	// A prune pass (any later note) drops the hour-old marks.
	late := Job{JobID: "l1", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "L", QueuedAt: 4990}
	p.accept(late, 5000.0, "model-q", 0)
	p.mu.Lock()
	_, hasOldAccept := p.lastAccept[entry]["OLD"]
	_, hasOldTool := p.toolEnd[entry]["OLD"]
	p.mu.Unlock()
	if hasOldAccept || hasOldTool {
		t.Fatal("the 1 h bound must prune the stale conversation's marks")
	}
}

// TestP1LiveBoundReader: the liveBound wiring reads the card's
// abandoned_idle_secs (420 on both live cards) and reads 0 for a non-card
// entry (a remote slot: the guard is off).
func TestP1LiveBoundReader(t *testing.T) {
	t.Parallel()
	const card = "card-GPU-11111111-2222-3333-4444-555555555555"
	reg := fixtureRegistry(t)
	q := newFromStore(reg, newTempStore(t, "livebound"), Options{P1Turns: true})
	t.Cleanup(func() { _ = q.Close() })
	if q.order.p1.liveBound == nil {
		t.Fatal("newFromStore must wire the liveBound reader with P1Turns")
	}
	if got := q.order.p1.liveBound(card); got != 420 {
		t.Fatalf("the card's liveness bound = %g, want 420 (abandoned_idle_secs)", got)
	}
	if got := q.order.p1.liveBound("remote-device-b"); got != 0 {
		t.Fatalf("a non-card entry reads 0 (the guard is off on remote slots), got %g", got)
	}
	if got := q.order.p1.liveBound("lane-B"); got != 0 {
		t.Fatalf("an unknown entry reads 0, got %g", got)
	}
}

// TestP1SeqLiveFallbackSecsIsTheArbiterDefault: the named fallback constant
// is the arbiter's abandoned-idle default (420, ABANDONED_IDLE_SECS).
func TestP1SeqLiveFallbackSecsIsTheArbiterDefault(t *testing.T) {
	t.Parallel()
	if p1SeqLiveFallbackSecs != 420 {
		t.Fatalf("p1SeqLiveFallbackSecs = %d, want 420 (the arbiter's abandoned-idle default)", p1SeqLiveFallbackSecs)
	}
}
