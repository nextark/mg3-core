package queue

import (
	"crypto/sha256"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Experimental P1 policy. The fairness ceiling is the existing band window,
// shared with the due-wait rule. Twenty seconds is a starting value for the
// offline/host comparison; measurements never change it automatically.
const p1ToolGapSecs = 20

// p1SeqHoldSecs is the mid-sequence hold's TOOL-ROUND bound (D41 amendment,
// 2026-12-10 20:08 live incident): a pending tool round protects its
// conversation for this long, no further. The measured tool-round distribution
// (D37's journal analysis: n=6178, p95 22 s, p95 tool 12 s) says a round
// arriving within a minute is the tail, not the norm; a round NOT arriving
// within a minute is the conversation gone — the human left, the tool died, or
// the parent is waiting on a spawn. Holding the card for the full
// abandoned_idle_secs (420 s) past a silent tool end idled the card-1 with ready
// P1 jobs for 4+ minutes (20:08–20:12) and then paid a cross-runtime reload
// when the due ceiling finally forced the flip. 60 s covers the tail; the due
// branch (fairness ceiling) and the 20 s tool-gap grace stand above it.
const p1SeqHoldSecs = 60

// p1SeqLiveFallbackSecs is the mid-sequence liveness bound for a card with no
// abandoned_idle_secs configured — the arbiter's abandoned-idle default.
const p1SeqLiveFallbackSecs = 420

// p1CrossRuntimeReloadSecs is the per-entry cross-runtime grace's ABSENT-COST
// floor: when the entry has a card but no measured switch yet (the log is
// fresh or pruned — R7 keeps the log a measurement, so an unmeasured card is
// NOT "cheap"), the reload costs this floor. The card's `flip_cooloff_secs` is
// NO LONGER a term of this grace (it stays the arbiter's own per-card flip
// cool-off / weaker-priority handoff grace, untouched — `crossRuntimeGrace`/
// `coolOffUntil`). 45 (operator ruling 2026-12-11, lowered from 60 on the
// measured evidence: 180 non-zero switches since 2026-12-08 — every card-1
// runtime's median is 0.57-0.58 s with a 1.1 s max, so on the card-1 this floor
// IS the grace and 45 s halves the coder->planner hop's wait; the card-2 reads
// its measured 53-64 s medians above the floor whatever it is, and the
// arbiter's untouched 120 s cool-off still protects the actual flip). A card
// that is not in the registry (a remote slot, whose profiles switch per job)
// and a hand-built orderer (no reader) read 0: no grace, the rotate path is
// exactly as before.
const p1CrossRuntimeReloadSecs = 45

// reloadCostGrace is the cross-runtime grace for one entry: the LARGER of the
// entry's MEASURED median switch time (the switch log — the stop+load the flip
// actually pays) and the p1CrossRuntimeReloadSecs absent-cost floor. A wrong
// flip is never cheaper than the wait it imposes, so the measured median can
// only RAISE the grace, never lower it, and no card falls below the floor (an
// unmeasured card is not "cheap" — a fresh log or a pruned one reads the
// floor, the cost of a live reload). Pure, so the reader test drives it
// without a switch log.
func reloadCostGrace(medianSecs float64) float64 {
	g := float64(p1CrossRuntimeReloadSecs)
	if medianSecs > g {
		g = medianSecs
	}
	return g
}

type p1Turn struct {
	owner, family, job, runtime string
	start, end                  float64
	tool                        bool
	// reserve is the owner's effective context ceiling (its personaContext),
	// stamped when the turn's gap arms. While the owner's grace is live the KV
	// budget reserves this much for the owner's NEXT generation, so a parallel
	// join cannot fill the room the follow-up needs (operator 2026-12-06: "a
	// 512K coder should leave room for one 256K QC job. A second QC job must
	// wait during grace"). 0 = no reservation (no ranker wired).
	reserve int
}

// entryP1 is the entry's P1 activity ACROSS all of its slots and
// conversations (operator 2026-12-09: the multi-slot updates — "the same
// model bypass, different-model prio as long as any slot has P1 active").
// byEntry holds the rotation's pick (ONE owner record, replaced when another
// conversation takes the entry on a multi-slot card); this is the entry's
// state: whether ANY slot's P1 turn is still generating (a flip would
// interrupt a live generation — the strongest hold) and when the most recent
// P1 activity (an accept or a turn end) was, which opens the follow-up window
// the reload-cost grace measures. Keyed by entry, not by runtime: a card runs
// exactly one runtime at a time, so every slot's live P1 is the same runtime's
// P1, and "any slot active" is the entry's state — a candidate for a different
// runtime is held against it; a candidate for the loaded runtime is never held
// at all (crossRuntimeHeld).
type entryP1 struct {
	live       bool
	lastActive float64
}

type p1Turns struct {
	mu      sync.Mutex
	byEntry map[string]p1Turn
	enabled bool
	local   func(string) bool
	// runtimeFor resolves the entry's currently reported runtime (the
	// compatibility fact for claims created from a row whose own runtime key
	// is empty — a cancel terminal can carry none). The Queue wires it AFTER
	// construction (the orderer captures it by closure); nil = no reader (the
	// stored runtime stands as recorded).
	runtimeFor func(entry string) string
	// crossReady is the per-entry CROSS-RUNTIME reload-cost grace reader
	// (operator 2026-12-09: chooseP1's rotate path "is complete trash. It
	// needs to differentiate what is same model different slot and what is
	// different model/runtime"; "cross runtime grace needs to be long enough
	// to justify a full model reload"): entry -> how long a queued job for a
	// DIFFERENT runtime must wait before rotating over a protected incumbent.
	// Nil = the grace is off (no reader wired: every local is a single-runtime
	// device in hand-built orderers, and the rotate path is exactly as before).
	crossReady func(entry string) float64
	lastPlan   map[string]p1PlanTrace
	ends       map[string]map[string]p1End
	// live is the entry's P1 turns still generating, keyed by JOB id (a job,
	// not a conversation, so a sessionless P1 and several conversations on a
	// multi-slot entry each hold their own mark): entry -> job id -> its
	// accept time. A mark is dropped at the job's turn end (end) and pruned at
	// the same 1 h bound as the ends map, so a job that never completes cannot
	// hold the entry forever (the band window still caps every hold
	// regardless). Keyed by entry only (not entry+runtime): a card runs one
	// runtime at a time, and removal must match by job id alone so a
	// substitution (a job that runs a different runtime than it was accepted
	// for) cannot orphan a live mark.
	live map[string]map[string]float64
	// lastActive is the entry's most recent P1 accept or turn end across ALL
	// of its conversations — the anchor of the grace when no turn is live:
	// entry -> job id -> its accept or turn-end time.
	lastActive map[string]map[string]float64
	// decisions is the entry's P1 rotation outcome tally (CORE_REQUESTS
	// 2026-12-10 L318 — the grace and fairness counters the operator asked
	// for): entry -> outcome -> count, counted at EVERY chooseP1 decision,
	// not only traced ones (the 30 s trace suppression must not suppress the
	// tally — the counter is the journal's replacement for grep-and-count).
	// The five tallied outcomes are the row's vocabulary exactly: continue,
	// tool_gap, cross_ready, due, rotate (family/uncontended/empty are
	// plan-level reasons the row does not tally). An entry's whole sub-map is
	// dropped at the same 1 h live-mark bound the entry state prunes at;
	// decisionsSince is untouched.
	decisions map[string]map[string]int
	// decisionsSince is the control start the tallies run from (the p1Turns
	// construction stamp, like the switch log's since).
	decisionsSince float64
	// Mid-sequence liveness (D41): per (entry, conversation) state for the
	// rotation's liveness guard. inProg counts the conversation's P1 turns
	// still generating on the entry; toolEnd is its last turn end WITH a tool
	// followup; lastAccept is its last accept on the entry (the freshness
	// anchor). All pruned at the same 1 h bound as the other maps.
	inProg     map[string]map[string]int     // entry -> conv -> in-progress count
	toolEnd    map[string]map[string]float64 // entry -> conv -> last tool turn-end
	lastAccept map[string]map[string]float64 // entry -> conv -> last accept
	// batchCompleted is the fairness-driven batch release's state (CORE_
	// REQUESTS 2026-12-10 L314, operator ruling: "if fairness drains queue, it
	// probably should not hold the card for grace afterwards and just give it
	// the fuck back" + "It should batch whatever fairness things it wants to run
	// and then immediately release"): entry -> whether the entry's LAST
	// COMPLETED P1 job was a fairness-driven admit (picked under the
	// due/rotate/family reasons — the band window's fairness pick, not a
	// natural arrival). At that instant the entry's post-turn grace anchors
	// (the owner's gap grace and the cross-ready reload-cost grace) and the
	// residency defer all read QUIET-PAST-GRACE: a fairness-drained batch is
	// the queue's OWN choice to take the card, so after its completion no
	// post-turn grace or residency hold stands on the entry — the next
	// candidate (same or different runtime) is offerable on the pass right
	// after. A LIVE generation still holds (the live-mark cross-hold is
	// untouched: the release clears only the post-turn anchors), and a NEWER
	// P1 accept or completion by a job WITHOUT a fairness pick (natural
	// activity arriving after the batch) retires the mark — the fairness
	// drain is over, so its grace must not stand over fresh work. A batch's
	// own peers (jobs the walk picked under a fairness reason) never retire
	// it: the batch is a unit, its completion path stamps and consumes its
	// own picks. Nil in a hand-built orderer: every reader is exactly as
	// before.
	batchCompleted map[string]bool
	// pendingPick records the plan's walk's fairness picks that have NOT yet
	// succeeded as offers (review 2026-12-11 blocker 3 parts 2/3: "record
	// the choice when the offer actually succeeds"). job id -> reason. A pick
	// is PROMOTED into fairnessPick at the job's accept (markRunning ->
	// p1.accept, the authoritative accept); a pick whose offer never succeeded
	// (the entry was busy, the job was declined, cancelled-before-accept, or
	// superseded) is retired by the next plan pass that does not carry it and
	// never stamps the batch release. notePick on an ALREADY-live job (a
	// hand-built test order: the D45 tests note the pick after markRunning)
	// stamps fairnessPick immediately — the immediate-promotion fallback.
	pendingPick map[string]string
	// fairnessPick records which jobs were fairness-picked AND accepted (the
	// promoted picks the completion path stamps the entry's batchCompleted
	// from). job id -> true. A job's record is consumed at its end; a job that
	// never ends (a dropped terminal) is pruned at the same 1 h bound the
	// other maps share.
	fairnessPick map[string]bool
	// pendingRelease parks the batch release stamp of a fairness member whose
	// end landed while ANOTHER batch member was still live (the last-member
	// gate, part 3: the release fires only when the LAST relevant active member
	// is gone). entry -> job id. The last member's end consumes it (stamps
	// batchCompleted[entry]); any non-fairness accept retires it (the freshness
	// rule extends: the drain is over, the pending release must not stand over
	// fresh activity).
	pendingRelease map[string]map[string]bool
	// liveBound is the per-entry mid-sequence liveness bound reader
	// (p1turn.go's liveBound wiring in queue.go): a card reads its
	// abandoned_idle_secs (or the p1SeqLiveFallbackSecs fallback), a non-card
	// entry reads 0 (the guard is off on remote slots). Nil = the guard is off
	// (a hand-built orderer: every reader is exactly as before).
	liveBound func(entry string) float64
	// claims holds the per-conversation continuation claims (D47, the 04:40
	// 2026-12-13 incident): entry -> conversation -> claim. A protected P1
	// coder turn ending with a tool follow-up reserves ONE generation slot for
	// its continuation across the existing grace (p1GapGrace: 20 s tool / 7 s
	// ordinary), independent of the rotation's single byEntry owner. The map
	// is written ONLY when claimsOn (Options.P1Claims): off = the map stays
	// empty and every claim reader is a no-op (the old behavior — every
	// existing test builds queues without the knob). Claims expire at their
	// own absolute deadline (lazy sweep at every read) and are pruned at the
	// same 1 h bound as the other maps.
	claims map[string]map[string]contClaim
	// claimsOn gates the claim machine (Options.P1Claims, wired true by the
	// production composition under the same MG3_P1_TURNS env gate as P1Turns;
	// PARENT DECISION 3: the zero value keeps the OLD behavior — a partially
	// applied tree must not enable the new protection).
	claimsOn bool
}

type p1End struct {
	at   float64
	tool bool
}

// contClaim is one per-conversation continuation claim (D47, the 04:40
// 2026-12-13 incident): a protected P1 coder turn ended with a tool follow-up
// and reserved ONE generation slot for its continuation across the existing
// grace, independent of the rotation's single byEntry owner (which a peer
// conversation replaces on a multi-slot card). The KV reservation
// (reservedFor) charges the continuation's TOKENS; the claim reserves its
// SLOT — the two compose (§4A.4: preserve existing context charges). One row
// per (entry, conversation): a newer attempt's terminal REPLACES the row (the
// conversation's own deadline re-anchors); a duplicate terminal of the SAME
// attempt is a no-op (a replay never extends a gap). The capacity decision
// (queue.go hasSlot) skips a claim whose slot is already accounted for by its
// own attempt (boundTo occupying the entry, or the candidate's own unbound
// return); every other live claim adds one to the entry's count.
type contClaim struct {
	conv     string  // conversationOf(job) — the queue's own identity, never a family
	family   string  // SessionID — routing/family facts only, never the key
	openedBy string  // the attempt (job id) whose terminal opened this claim (the stale-event guard: a duplicate terminal of openedBy never re-creates or extends)
	boundTo  string  // the timely eligible waiter (the continuation job id), bound ONCE at its Admit inside the grace; "" until then. Release transitions act only on boundTo (only the matching attempt may change its record)
	terminal float64 // the absolute terminal time (the grace anchor)
	expiry   float64 // the absolute deadline: terminal + p1GapGrace(tool)
	tool     bool    // the grace classification (tool vs ordinary end)
	runtime  string  // the loaded runtime at the terminal (the compatibility fact: a flip of the entry RELEASES the claim; an EMPTY stored runtime releases on ANY flip — fail-closed)
	kvCharge int     // the accept-time context charge (the persona's max_context, the same figure budgetRoom charges)
}

func p1GapGrace(tool bool) float64 {
	if tool {
		return p1ToolGapSecs
	}
	return turnEndGrace.Seconds()
}

func newP1Turns(enabled bool) *p1Turns {
	return newP1TurnsSince(enabled, float64(time.Now().Unix()))
}

// newP1TurnsSince is newP1Turns with an explicit control-start stamp for the
// decision tallies (the metrics read reports it as p1_decisions_since).
func newP1TurnsSince(enabled bool, since float64) *p1Turns {
	return newP1TurnsSinceClaims(enabled, since, false)
}

// newP1TurnsSinceClaims is newP1TurnsSince with the per-conversation
// continuation-claim knob (Options.P1Claims, D47): the zero value keeps the
// claims map EMPTY and every claim reader a no-op (the old behavior — every
// existing test builds queues without the knob and stays byte-identical).
func newP1TurnsSinceClaims(enabled bool, since float64, claims bool) *p1Turns {
	return &p1Turns{byEntry: make(map[string]p1Turn), ends: make(map[string]map[string]p1End), enabled: enabled, lastPlan: make(map[string]p1PlanTrace),
		live: make(map[string]map[string]float64), lastActive: make(map[string]map[string]float64),
		inProg: make(map[string]map[string]int), toolEnd: make(map[string]map[string]float64), lastAccept: make(map[string]map[string]float64),
		batchCompleted: make(map[string]bool), fairnessPick: make(map[string]bool), pendingPick: make(map[string]string),
		pendingRelease: make(map[string]map[string]bool),
		claims:         make(map[string]map[string]contClaim), claimsOn: claims,
		decisions: make(map[string]map[string]int), decisionsSince: since}
}

func p1Label(session string) string {
	if session == "" {
		return "-"
	}
	h := sha256.Sum256([]byte(session))
	return fmt.Sprintf("%x", h[:8])
}

// noteP1Activity records one P1 accept or turn end on the entry — the entry's
// live mark (keyed by job id, so several conversations and a sessionless job
// on a multi-slot entry each hold their own) and the entry's most recent P1
// activity. This is the cross-runtime hold's state (operator 2026-12-09: the
// different-model job waits while ANY slot has a P1 active): the single byEntry
// owner record is replaced when another conversation takes the entry, but the
// activity it carries is not. The caller holds p.mu.
func (p *p1Turns) noteP1Activity(entry, jobID string, live bool, now float64) {
	if p.live[entry] == nil {
		p.live[entry] = make(map[string]float64)
	}
	if live {
		p.live[entry][jobID] = now
	} else {
		delete(p.live[entry], jobID)
	}
	// The most-recent-activity anchor: per job (a job that ends old cannot keep
	// its accept stamp over a newer peer's activity on the entry).
	if p.lastActive[entry] == nil {
		p.lastActive[entry] = make(map[string]float64)
	}
	if now > p.lastActive[entry][jobID] {
		p.lastActive[entry][jobID] = now
	}
	// The same 1 h bound as the ends map: a job that never ends (a dropped
	// terminal) cannot hold the entry forever; the band window caps every
	// hold regardless. Prune on every note so a dead job frees its marks.
	for id, at := range p.live[entry] {
		if now-at > 3600 {
			delete(p.live[entry], id)
		}
	}
	for id, at := range p.lastActive[entry] {
		if now-at > 3600 {
			delete(p.lastActive[entry], id)
		}
	}
	// D41: the liveness maps share the same 1 h bound (a conversation whose
	// marks are all older than the bound is gone: the band window caps every
	// hold regardless).
	p.pruneLivenessLocked(entry, now)
}

// pruneLivenessLocked drops the entry's mid-sequence liveness state older
// than the same 1 h bound the other maps prune at. The caller holds p.mu.
func (p *p1Turns) pruneLivenessLocked(entry string, now float64) {
	for conv, n := range p.inProg[entry] {
		if n <= 0 {
			delete(p.inProg[entry], conv)
		}
	}
	for conv, at := range p.toolEnd[entry] {
		if now-at > 3600 {
			delete(p.toolEnd[entry], conv)
		}
	}
	for conv, at := range p.lastAccept[entry] {
		if now-at > 3600 {
			delete(p.lastAccept[entry], conv)
		}
	}
	// D47: the claims map prunes at its OWN deadline first (claimsFor sweeps
	// expired rows at every read); the 1 h bound is the last resort (a claim
	// whose terminal predates the prune — same bound the ends map prunes at).
	for conv, c := range p.claims[entry] {
		if now-c.terminal > 3600 {
			delete(p.claims[entry], conv)
		}
	}
}

// entryState is the entry's P1 activity across all of its slots: a live mark
// within the 1 h bound, and the most recent accept or turn end on the entry.
func (p *p1Turns) entryState(entry string, now float64) entryP1 {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := entryP1{}
	for _, at := range p.live[entry] {
		if now-at <= 3600 {
			st.live = true
			break
		}
	}
	for _, at := range p.lastActive[entry] {
		if now-at <= 3600 && at > st.lastActive {
			st.lastActive = at
		}
	}
	return st
}

func (p *p1Turns) accept(j Job, now float64, runtime string, reserve int) {
	entry, conv := j.ExecutedEntry, conversationOf(j)
	if entry == "" {
		return
	}
	p.mu.Lock()
	old := p.byEntry[entry]
	if j.Priority == 1 && !j.IsRender() {
		p.noteP1Activity(entry, j.JobID, true, now)
		// The fairness pick's PROMOTION (review 2026-12-11 blocker 3
		// part 2: "record the choice when the offer actually succeeds"). This
		// is the authoritative accept (markRunning funnels here, AdoptLateAccept
		// included): a pending pick of THIS job becomes a promoted pick now.
		// A pending pick of a DIFFERENT job is NOT retired here — it may still
		// accept (the batch is a unit, its members accept together; a peer
		// accept must not destroy its own batch's pending picks). The truly
		// declined ones are retired by the plan pass's byEntry retirement (a
		// pick not in any pass's candidate set and not live) and by the
		// non-peer accept's freshness rule below.
		if p.pendingPick != nil {
			if _, ok := p.pendingPick[j.JobID]; ok {
				if p.fairnessPick == nil {
					p.fairnessPick = make(map[string]bool)
				}
				p.fairnessPick[j.JobID] = true
				delete(p.pendingPick, j.JobID)
			}
		}
		// D41: the conversation's liveness state — its in-progress count and
		// its last accept on the entry (the freshness anchor of the mid-
		// sequence guard). Sessionless P1 jobs carry no conversation and mark
		// nothing here (the entry-level marks above still stand for them).
		if conv != "" {
			if p.inProg[entry] == nil {
				p.inProg[entry] = make(map[string]int)
			}
			p.inProg[entry][conv]++
			if p.lastAccept[entry] == nil {
				p.lastAccept[entry] = make(map[string]float64)
			}
			p.lastAccept[entry][conv] = now
			// D47: the conversation's continuation claim is CONSUMED at the
			// authoritative accept (D2): the claim's boundTo, or, unbound, an
			// enqueue-time-eligible attempt — the deadline protects the SLOT,
			// a late accept of the bound attempt after the grace lapsed still
			// consumes (the accept is authoritative). A DIFFERENT conversation's
			// accept never touches this row (the map is per-conversation). The
			// caller holds p.mu (acceptConsume would re-lock).
			if p.claimsOn {
				p.acceptConsumeLocked(entry, conv, j.JobID, j.QueuedAt)
			}
			p.pruneLivenessLocked(entry, now)
		}
	}
	if j.Priority != 1 || conv == "" || j.IsRender() {
		// A non-coder accept must NOT wipe a live coder turn's owner and
		// reservation (operator 2026-12-06: "accepting the sessionless QC job
		// also cleared the recorded turn owner"). The sessionless QC job runs in
		// parallel; the protected coder's turn and its reserved KV room stand
		// until the coder's own grace lapses or its own follow-up renews the
		// turn. A sessionless, sub-P1 or render accept leaves the turn untouched;
		// only a P1 coder accept of a DIFFERENT conversation replaces the owner
		// (the rotation handed the entry to a different coder).
		if conv == "" || j.Priority != 1 || j.IsRender() {
			// never touch a live turn
		} else if old.owner != "" && old.owner != conv {
			delete(p.byEntry, entry) // a different coder conversation takes the entry
		}
		p.mu.Unlock()
		if j.Priority == 1 && !j.IsRender() {
			traceP1Accept(j, runtime, now, p1End{}, 0, old.owner)
		}
		return
	}
	start := now
	// Selection uses the enqueue time to decide whether the request made
	// its grace. The accept must use the same clock so offer latency cannot
	// grant this conversation a fresh five-minute preference window.
	if old.owner == conv && old.end > 0 && j.QueuedAt > 0 && j.QueuedAt <= old.end+p1GapGrace(old.tool) &&
		(old.runtime == "" || runtime == "" || old.runtime == runtime) {
		start = old.start
	}
	p.byEntry[entry] = p1Turn{owner: conv, family: j.SessionID, job: j.JobID, runtime: runtime, start: start, reserve: reserve}
	// The fairness batch release's freshness rule: a NEW accept by a job
	// WITHOUT a fairness pick retires the completed-batch mark AND the
	// entry's pending release stamp — the batch's drain is over, so its grace
	// must not stand over fresh activity (the live-mark cross-hold is
	// untouched: the mark only gates the post-turn anchor's readers). A job
	// that is STILL carrying a fairness pick (a batch peer of the completing
	// job — promoted at ITS accept and not yet ended) does NOT clear the
	// mark: the batch is a unit, its peers completing after the first
	// completion keep the release through the pass right after the LAST
	// completion.
	if !p.fairnessPick[j.JobID] {
		delete(p.batchCompleted, entry)
		delete(p.pendingRelease, entry)
	}
	ends := p.ends[entry]
	prior := ends[conv]
	delete(ends, conv)
	for id, end := range ends {
		if now-end.at > 3600 {
			delete(ends, id)
		}
	}
	p.mu.Unlock()
	traceP1Accept(j, runtime, now, prior, now-start, old.owner)
}

func traceP1Accept(j Job, runtime string, now float64, prior p1End, turnAge float64, previous string) {
	wait := -1.0
	if j.QueuedAt > 0 {
		wait = max(0, now-j.QueuedAt)
	}
	gap, toolGap, grace := -1.0, -1.0, -1.0
	if prior.at > 0 && j.QueuedAt >= prior.at {
		gap, grace = j.QueuedAt-prior.at, p1GapGrace(prior.tool)
		if prior.tool {
			toolGap = gap
		}
	}
	log.Printf("p1_turn_accept entry=%s job=%s conversation=%s previous=%s requested_runtime=%s queue_wait_s=%.3f tool_gap_s=%.3f turn_age_s=%.3f followup_gap_s=%.3f prior_grace_s=%.0f queued_ts=%.3f family=%s", j.ExecutedEntry, j.JobID, p1Label(conversationOf(j)), p1Label(previous), runtime, wait, toolGap, turnAge, gap, grace, j.QueuedAt, p1Label(j.SessionID))
}

func (p *p1Turns) end(j Job, now float64) {
	p.endTurn(j, now, 0)
}

// endTurn is the turn-end funnel WITH the claim's charge (D47): the charge is
// the job's accept-time context figure (o.contextFor(j, entry) — the same
// figure budgetRoom charges), carried onto the continuation claim's kvCharge
// (a hand-built orderer with no ranker passes 0: the slot claim still stands,
// only its KV-side bookkeeping is absent). The production funnels
// (recordTurnEnd/recordTurnEndOn, ordering.go) call THIS; end stays the
// zero-charge entry every existing test pins (the D7 negative invariant).
func (p *p1Turns) endTurn(j Job, now float64, charge int) {
	entry, conv := j.ExecutedEntry, conversationOf(j)
	if entry == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// D47 (the 04:40 2026-12-13 incident): a protected P1 coder conversation's
	// turn end opens its continuation claim — ONE generation slot reserved for
	// its follow-up across the existing grace, independent of the rotation's
	// single byEntry owner (which a peer conversation replaces on a multi-slot
	// card). Only a DONE turn WITH a tool follow-up arms the claim: the claim
	// IS the tool-gap grace's slot half (an ordinary end's 7 s grace keeps the
	// rotation's owner record only; a cancelled/failed run has no continuation
	// identity to protect). Sessionless rows (conv == "") never create one.
	if p.claimsOn && p.enabled && j.Priority == 1 && !j.IsRender() && conv != "" &&
		(j.Status == StatusDone || j.Status == StatusCancelled) && j.ToolFollowup {
		// The runtime the claim's compatibility is measured against: the row's
		// own runtime key (the funnel's callers — recordTurnEnd/On — pass the
		// row in hand), falling back to the queue's runtime resolution when
		// the caller's row lacks one (a cancelled terminal can arrive without
		// an executed_runtime: the claim must still stand, so the stored
		// runtime must be the entry's currently reported one — never empty,
		// which would fail-closed against any loaded runtime at the next read).
		rt := j.ExecutedRuntime
		if rt == "" {
			rt = p.runtimeFor(entry)
		}
		p.createClaimLocked(entry, j, conv, now, charge, rt)
	}
	// The entry's activity state records EVERY P1 job end — the sessionless
	// ones and the ones whose owner record was replaced by another
	// conversation on a multi-slot entry. The single byEntry record loses a
	// turn when it is replaced; the entry's live mark does not (the
	// cross-runtime hold reads it: as long as any slot has a P1 active).
	if j.Priority == 1 && !j.IsRender() {
		p.noteP1Activity(entry, j.JobID, false, now)
		// The fairness-driven batch release (CORE_REQUESTS 2026-12-10 L314,
		// parts 2/3 of review 2026-12-11 blocker 3): a completed job
		// whose admission the walk made under a fairness reason (due/rotate/
		// family) AND whose offer actually succeeded (promoted at accept)
		// reads the entry QUIET-PAST-GRACE — but ONLY when the LAST relevant
		// active member is gone. The promoted-pick completion consumes the
		// pick, then applies the last-member gate: while ANY other P1 member
		// is still live (the entry reads live after this job's mark was
		// removed), the release stamp PARKS on pendingRelease and the LAST
		// live member's end consumes it — the release never stands over a live
		// generation (part 1's live hold is untouched). When the entry reads
		// not-live, the stamp fires directly (the last relevant active member
		// is gone). A NATURAL turn end (no promoted pick — including a job
		// whose pick was never accepted, the declined offer: its pending pick
		// was retired by the next pass or by a non-peer accept) never stamps —
		// its grace stands exactly as before (L315's behavior), and it retires
		// any parked release (the drain is over; a natural tail keeps its own
		// grace). The stamp is entry-scoped: the next pick-less accept on the
		// entry retires it (accept's freshness rule), so a newer P1 activity
		// (natural or otherwise) retires the release.
		if p.fairnessPick[j.JobID] {
			delete(p.fairnessPick, j.JobID)
			if len(p.live[entry]) == 0 {
				// The last relevant active member is gone: the release fires.
				p.batchCompleted[entry] = true
				delete(p.pendingRelease, entry)
			} else {
				// A batch sibling is still live: park the stamp for the last
				// member's end to consume (the release never stands over a
				// live generation — part 1's live hold is untouched).
				if p.pendingRelease == nil {
					p.pendingRelease = make(map[string]map[string]bool)
				}
				if p.pendingRelease[entry] == nil {
					p.pendingRelease[entry] = make(map[string]bool)
				}
				p.pendingRelease[entry][j.JobID] = true
			}
		} else if len(p.pendingRelease[entry]) > 0 {
			// A pick-less completion on an entry whose release PARKED: the
			// drain is over (a natural member's terminal is not a batch
			// completion), retire the parked stamp. A job that never accepted
			// (cancelled before accept, declined offer) carries NO promoted
			// pick — its pending pick is retired by the next plan pass (the
			// byEntry retirement) or by a non-peer accept, so this arm is its
			// cover too: nothing it leaves can stamp the release.
			delete(p.pendingRelease, entry)
		} else {
			// A pick-less completion on a plain entry: retire any stale mark
			// (a natural turn end keeps its own grace, exactly as before —
			// L315's behavior).
			delete(p.batchCompleted, entry)
		}
		// The last-member gate's consumption: the LAST live member's end (this
		// one, just removed from the live set) consumes any release stamp its
		// peers parked while it was live.
		if len(p.pendingRelease[entry]) > 0 && len(p.live[entry]) == 0 {
			p.batchCompleted[entry] = true
			delete(p.pendingRelease, entry)
		}
		// D41: the conversation's liveness state — release its in-progress
		// count and stamp a tool-followup end as a pending tool round (the
		// liveness anchor of the mid-sequence guard).
		if conv != "" {
			if p.inProg[entry] != nil && p.inProg[entry][conv] > 0 {
				p.inProg[entry][conv]--
				if p.inProg[entry][conv] <= 0 {
					delete(p.inProg[entry], conv)
				}
			}
			if j.Status == StatusDone && j.ToolFollowup {
				if p.toolEnd[entry] == nil {
					p.toolEnd[entry] = make(map[string]float64)
				}
				p.toolEnd[entry][conv] = now
			}
			p.pruneLivenessLocked(entry, now)
		}
	}
	old := p.byEntry[entry]
	if old.job != j.JobID || old.owner != conv || conv == "" {
		return
	}
	old.end, old.tool = now, j.Status == StatusDone && j.ToolFollowup
	if j.ExecutedRuntime != "" {
		old.runtime = j.ExecutedRuntime
	}
	p.byEntry[entry] = old
	if p.ends[entry] == nil {
		p.ends[entry] = make(map[string]p1End)
	}
	p.ends[entry][conv] = p1End{at: now, tool: old.tool}
}

func (p *p1Turns) snapshot(entry, conv string, now float64) (p1Turn, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	end := p.ends[entry][conv]
	return p.byEntry[entry], end.tool && end.at > 0 && now-end.at < residencyChainIdleWindow.Seconds()
}

// seqLive reports whether the conversation is mid-sequence on the entry (D41,
// the 2026-12-10 wedge): a turn still generating, or a pending tool round
// within the hold bound. The bound is the entry's liveness bound CAPPED at
// p1SeqHoldSecs (60 s): a tool round that has not arrived within the hold is
// the conversation gone (human left, tool died, parent waiting on a spawn) —
// the 2026-12-10 20:08 incident held the card-1 for the FULL abandoned bound
// (420 s) past a silent tool end while ready P1 jobs idled, then paid a
// cross-runtime reload when the due ceiling forced the flip. bound <= 0 (a
// remote slot, a hand-built orderer) turns the guard off.
func (p *p1Turns) seqLive(entry, conv string, now, bound float64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if conv == "" || bound <= 0 {
		return false
	}
	if bound > p1SeqHoldSecs {
		bound = p1SeqHoldSecs
	}
	if p.inProg[entry][conv] > 0 {
		return true
	}
	te := p.toolEnd[entry][conv]
	return te > 0 && now-te < bound
}

// convFresh reports whether the conversation is NEW on the entry (D41, the
// spawn exemption): no accept on the entry within the residency window. A
// conversation with no recent accept is new (a fresh subagent or session
// starts); an established conversation with a recent accept waits.
func (p *p1Turns) convFresh(entry, conv string, now float64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	at := p.lastAccept[entry][conv]
	return at == 0 || now-at >= residencyChainIdleWindow.Seconds()
}

// reservedFor is the entry's protected owner's KV reservation for its next
// generation: the owner's context charge (stamped at its accept) while the
// owner's grace is live, 0 otherwise. A parallel join's budget check must keep
// this much free so the owner's follow-up is never blocked by a job that joined
// through the parallel-admission path (operator 2026-12-06). grace is the
// owner's gap length (p1GapGrace of its last turn end); the reservation stands
// from the turn's end until the grace expires without a follow-up.
func (p *p1Turns) reservedFor(entry string, now float64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.byEntry[entry]
	if t.owner == "" || t.reserve <= 0 {
		return 0
	}
	// A live turn (end == 0) reserves nothing extra: its own generation is a
	// live occupant already charged by budgetRoom. The reservation is for the
	// GAP — the owner's turn ended and its follow-up is coming.
	if t.end <= 0 {
		return 0
	}
	gap := p1GapGrace(t.tool)
	if now-t.end >= gap {
		return 0 // the grace lapsed without a follow-up: the reservation is released
	}
	return t.reserve
}

// ---- D47: the per-conversation continuation claim machine ----
//
// The claim reserves ONE generation slot for a protected P1 coder
// conversation's follow-up across its tool-gap grace (p1GapGrace),
// independent of the rotation's single byEntry owner. Transitions: CREATE at
// the turn-end funnel (endTurn, above), BIND at the admit funnel (bind,
// below), CONSUME at the authoritative accept (acceptConsume, below) or at
// the enqueue-time expiry test, RELEASE through releaseContinuation (the
// queue's terminal/cancel paths) or the lazy expiry sweep in claimsFor. The
// map is written ONLY when claimsOn (Options.P1Claims); every transition is
// a no-op with the knob off (the old behavior — D7's negative invariant).

// createClaimLocked opens (or re-anchors) the conversation's claim on the
// entry. One row per (entry, conversation): a NEWER attempt's terminal
// replaces the row (the conversation's own deadline re-anchors); a duplicate
// terminal of the SAME openedBy attempt is a no-op — a replay never extends a
// gap. The caller holds p.mu.
func (p *p1Turns) createClaimLocked(entry string, j Job, conv string, now float64, charge int, runtime string) {
	m := p.claims[entry]
	if m == nil {
		m = make(map[string]contClaim)
		p.claims[entry] = m
	}
	if old, ok := m[conv]; ok && old.openedBy == j.JobID {
		return // a duplicate terminal of the SAME attempt: never re-creates or extends
	}
	m[conv] = contClaim{conv: conv, family: j.SessionID, openedBy: j.JobID,
		terminal: now, expiry: now + p1GapGrace(j.ToolFollowup), tool: j.ToolFollowup,
		runtime: runtime, kvCharge: charge}
}

// bind is the BIND transition (D2, the admit funnel): a timely eligible
// waiter for the claim's conversation is bound ONCE (at its Admit, inside
// the grace — the enqueue-time test: j.QueuedAt <= claim.expiry). The claim
// is keyed by the entry its terminal ran on, so the caller iterates the job's
// chain entries and binds the first (and, per conversation, the only) live
// unbound claim whose conversation matches. An already-bound claim does not
// rebind; a sessionless job (conv == "") binds nothing.
func (p *p1Turns) bind(j Job, entries []string, now float64) {
	if !p.claimsOn || conversationOf(j) == "" {
		return
	}
	conv := conversationOf(j)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, entry := range entries {
		c, ok := p.claims[entry][conv]
		if !ok || c.boundTo != "" || j.QueuedAt <= 0 || j.QueuedAt > c.expiry {
			continue // unbound-only, once, inside the grace (the enqueue-time test)
		}
		c.boundTo = j.JobID
		p.claims[entry][conv] = c
		return // a conversation has at most one live claim PER ENTRY: one bind
	}
}

// acceptConsume is the CONSUME transition (D2, the authoritative accept —
// markRunning, AdoptLateAccept included): the claim row of the accepted
// job's conversation on its executed entry is deleted when the accept
// consumes it — the claim's boundTo, or, unbound, an enqueue-time-eligible
// attempt (j.QueuedAt > 0 && j.QueuedAt <= expiry: the deadline protects
// the SLOT; a late accept of the bound attempt after the grace lapsed still
// consumes — the accept is authoritative). A DIFFERENT conversation's accept
// never touches this row (the map is per-conversation — no code needed).
// The caller must NOT hold p.mu (it locks itself).
func (p *p1Turns) acceptConsume(j Job, entry, conv string, now float64) {
	if !p.claimsOn || entry == "" || conv == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.acceptConsumeLocked(entry, conv, j.JobID, j.QueuedAt)
}

// acceptConsumeLocked is acceptConsume's body for callers that already hold
// p.mu (accept's liveness section).
func (p *p1Turns) acceptConsumeLocked(entry, conv, jobID string, queuedAt float64) {
	m := p.claims[entry]
	c, ok := m[conv]
	if !ok {
		return
	}
	if c.boundTo == jobID || (c.boundTo == "" && queuedAt > 0 && queuedAt <= c.expiry) {
		delete(m, conv)
	}
}

// releaseContinuation releases the claim of a job that is no longer a
// continuation candidate (the queue's terminal/cancel/reroute paths call it
// with a reason for the trace line): cancelled, rerouted, declined, expired.
// A release of a job that is not any claim's boundTo is a no-op — only the
// matching attempt may change its record (§4A.2: the release never steals a
// peer's claim). The caller's own reason string rides the trace line only.
func (p *p1Turns) releaseContinuation(jobID, reason string) {
	if !p.claimsOn || jobID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for entry, m := range p.claims {
		for conv, c := range m {
			if c.boundTo == jobID {
				delete(m, conv)
				log.Printf("p1_claim_release entry=%s conversation=%s job=%s reason=%s", entry, p1Label(conv), jobID, reason)
				return
			}
		}
	}
}

// claimsFor is the reader for the capacity decision (D4): the entry's live
// claims at now, sweeping (a) expired rows (now >= expiry — the lazy sweep at
// every read is the ONLY wake concern; the dispatch pass's pump poll covers
// the wake, ≤poll latency, no new timer), (b) runtime-flipped rows (the
// stored runtime differs from the entry's currently reported runtime — the
// flip killed the compatibility; an EMPTY stored runtime releases on ANY
// non-empty loaded runtime, fail-closed), and (c) rows older than the same
// 1 h bound the other maps prune at (the last resort; the deadline sweeps
// first). The decision (queue.go hasSlot) does the per-claim skip.
func (p *p1Turns) claimsFor(entry string, now float64, loadedRuntime string) []contClaim {
	if !p.claimsOn {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.claims[entry]
	if len(m) == 0 {
		return nil
	}
	var out []contClaim
	for conv, c := range m {
		if now >= c.expiry {
			delete(m, conv) // expired: the grace lapsed without a continuation
			continue
		}
		if now-c.terminal > 3600 {
			delete(m, conv) // the 1 h bound: a claim whose terminal predates the prune
			continue
		}
		if c.runtime != "" && loadedRuntime != "" && c.runtime != loadedRuntime {
			delete(m, conv) // the entry flipped to a different runtime: the claim's compatibility is gone
			continue
		}
		if c.runtime == "" && loadedRuntime != "" {
			delete(m, conv) // an empty stored runtime releases on ANY flip (fail-closed)
			continue
		}
		out = append(out, c)
	}
	if len(m) == 0 {
		delete(p.claims, entry)
	}
	return out
}

// claimCount is the count + earliest expiry of the entry's live claims
// (queue.go's exported LiveClaims read for the listener's generation stamp —
// Packet 2). The earliest expiry is -1 when no claim stands.
func (p *p1Turns) claimCount(entry string, now float64, loadedRuntime string) (int, float64) {
	cs := p.claimsFor(entry, now, loadedRuntime)
	earliest := -1.0
	for _, c := range cs {
		if earliest < 0 || c.expiry < earliest {
			earliest = c.expiry
		}
	}
	return len(cs), earliest
}

// claimFacts renders the claim facts for a capacity refusal's facts string:
// `claims=%d grace_until_s=%.0f` — the live claim count and the EARLIEST
// claim's remaining seconds (the earliest independent deadline, -1 when no
// claim stands). Scalar only (job ids, counts, entry names — never a
// conversation id), the same vocabulary the rest of the evidence lines carry.
func claimFacts(cs []contClaim, now float64) string {
	earliest := -1.0
	for _, c := range cs {
		if earliest < 0 || c.expiry < earliest {
			earliest = c.expiry
		}
	}
	return fmt.Sprintf("claims=%d grace_until_s=%.0f", len(cs), earliest)
}

type p1Candidate struct {
	job, owner, runtime string
	queued              float64
	seq                 int64
	familyExempt        bool
	// fresh is the conversation's spawn-exemption state (D41): true when the
	// candidate's conversation is NEW on the entry (no accept within the
	// residency window). While the entry's owner conversation is mid-sequence
	// (ownerLive), only a fresh candidate still starts; an established one
	// waits (the tool_gap hold).
	fresh bool
	// concurrent is the pass's capacity proof for this job on this entry: the
	// entry carries spare concurrency and the KV budget holds the job ALONGSIDE
	// the live occupants (the same budgetRoom the entry's own admission reads).
	// A concurrent job never rotates over a waiting conversation's job: it runs
	// in parallel (operator 2026-12-06: "why is it picking it OVER instead of
	// assigning in parallel" — with concurrency the pick must not be exclusive).
	concurrent bool
	// coder is the job's conversation rank: a session-bearing job (a coder
	// conversation's turn or follow-up) ranks above a sessionless job (a Persona-A
	// QC / batch job, conversationOf == ""). Operator 2026-12-06: "coder is
	// always higher p than anything". Within the same band a coder's own work is
	// never rotated over by a sessionless job.
	coder bool
	// context is the job's effective context ceiling (personaContext: the
	// persona's max_context, else the route's default). Operator 2026-12-06: "a
	// 512k p1 is always higher prio than 256k p1". A larger ceiling ranks above a
	// smaller one so a 512K coder's follow-up is never starved by 256K work that
	// queued in the same instant. 0 = unknown (never ranks late).
	context int
}

// crossRuntimeHeld reports whether the cross-runtime reload-cost grace holds
// a candidate for a DIFFERENT runtime than the one loaded on the entry
// (operator 2026-12-09: the multi-slot updates — "the same model bypass,
// different-model prio as long as any slot has P1 active"): the entry has a
// reload cost (crossGrace > 0), the loaded runtime is known, the candidate is
// a flip (a different model — a full stop+load), and the loaded runtime has
// ANY slot with a P1 active — a turn still generating (the strongest hold),
// or P1 activity (an accept or a turn end) within the grace. Same-runtime
// candidates are never held by it: no reload to pay. The state is the entry's
// P1 activity ACROSS all of its conversations and slots, not the rotation's
// single tracked owner (which is replaced when another conversation takes the
// entry on a multi-slot card and would drop a peer's live turn).
//
// The hold applies to DUE candidates too, and the candidate's band window
// releases it (D38 as amended, operator 2026-12-12): the 19:02 live flip was a
// DUE model-q job — it had waited its W(1) window and the due branch ran first,
// bypassing the hold entirely — taking a 512K entry whose last warm turn ended
// 30 s earlier; the flip paid a cold prefill and evicted the 512K KV, which
// paid the same on its way back. A job that has waited its window still must
// not flip an entry that still has P1 active (the due branch reads this hold,
// the job falls through as a cross_ready hold, its queue_wait grows in the
// journal) — BUT the wait is itself the fairness ceiling: once the challenger
// has waited its band window, the grace term RELEASES and the flip is allowed
// over a still-warm, non-live incumbent (the 21:17 starvation fix — a waited
// challenger no longer starves until the entry goes quiet).
//
// The ratified rule (operator 2026-12-12, "grace expired OR waited its band
// window — whichever comes first"), composed as ONE predicate:
//
//	held(c) = graceTerm(c) && (st.live || !waited(c))
//
// The window is a RELEASE of the grace term, NEVER a new hold: it cannot hold
// what the grace term does not hold (no grace -> nothing held — a remote slot
// or hand-built orderer keeps the pre-grace rotate path; same-runtime never
// held — the model bypass), and composing it as an additive clause
// (graceHeld || windowHeld) would NOT implement the rule. A fresh challenger
// (not waited) is held by the grace term and releases at grace expiry; a
// waited challenger releases the grace term even over a still-warm, non-live
// incumbent (the ceiling); a live generation holds absolutely at any grace and
// any wait (its grace is its own duration — no mid-generation interrupt).
// `queued` is the candidate's wait clock (queued_ts; P1 is never foreign, so
// the same clock the due branch reads — the two paths can never disagree) and
// `window` is W(1) from the registry's band table (one table, one owner,
// INV-queue-6 — never a constant). A candidate that cannot prove its wait
// (queued <= 0) is never window-released: a missing clock is never due. The
// grace reads its NATURAL value — the reload-cost reader (max(measured
// median, 45 s floor)); the fairness batch release no longer zeroes it for
// challengers (operator 2026-12-12: the release was ruled for jobs that
// fairness-ended — waited their window — and a freshly-arrived cross-runtime
// challenger keeps the reload-cost floor; the 20:31 incident).
func crossRuntimeHeld(st entryP1, loaded, candRuntime string, queued, now, window, crossGrace float64) bool {
	// The runtime-relative gates come first: no loaded runtime, no candidate
	// runtime, or a same-runtime candidate (the model bypass — no reload to
	// pay) holds nothing at ANY grace.
	if loaded == "" || candRuntime == "" || candRuntime == loaded {
		return false
	}
	// review 2026-12-11 blocker 3: the LIVE hold is read BEFORE the
	// post-completion time window, so it stands at any grace and any wait —
	// a W(1)-due challenger never interrupts a generating turn (the
	// ratified rule's releases govern taking the card from a QUIET
	// incumbent). A P1 turn on the loaded runtime is generating NOW — a
	// different-runtime flip would interrupt it — and that hold stands at any
	// grace, zero included. Only the post-completion TIME window (lastActive
	// within the grace) is what a zero grace stands down.
	if st.live {
		return true // a P1 turn on the loaded runtime is generating now: a flip would interrupt it
	}
	if crossGrace <= 0 {
		return false // no grace to protect: the window term never stands without a grace (INV-W6)
	}
	// The grace term: the incumbent's post-completion time window (lastActive
	// within the grace). A cold entry holds nothing.
	if st.lastActive <= 0 || now-st.lastActive >= crossGrace {
		return false // the incumbent's grace has expired: the flip is allowed
	}
	// The window release of the grace term (the ratified rule): the
	// challenger has waited its band window — it flips over the still-warm,
	// non-live incumbent (the fairness ceiling). A candidate that cannot
	// prove its wait (queued <= 0), or an entry with no window, is never
	// window-released: the grace stands.
	if window <= 0 || queued <= 0 {
		return true // warm incumbent, a challenger that cannot prove its wait
	}
	return now-queued < window // the grace stands until the challenger waits its window
}

// chooseP1 works only on eligible P1 requests of this exact entry. A due job
// wins before affinity; a protected loaded runtime may yield when its cohort
// drains, but a 15-second timer never breaks a healthy loaded cohort.
// An empty winner means waiting for the incumbent's short tool gap.
//
// A candidate whose entry has spare concurrency and KV budget room ALONGSIDE
// the live occupants (concurrent) never rotates over a waiting conversation's
// job: the pick is not exclusive when the entry can carry them in parallel
// (operator 2026-12-06). The rotation only chooses among jobs that genuinely
// contend for the entry.
//
// crossGrace is the entry's cross-runtime reload-cost grace (operator
// 2026-12-09): while it stands, a queued job for a DIFFERENT runtime does not
// rotate over an entry whose loaded runtime has ANY slot with a P1 active —
// the flip pays a full model reload that runtime's next generation is likely
// to need back. Same-runtime work (and same-model free-slot, the concurrent
// flag) is never held by it. 0 = the entry has no reload cost (a remote slot,
// a hand-built orderer — the rotate path is exactly as before; the window
// clause never stands without a grace, INV-W6). The fairness-driven batch
// release (D45, amended 2026-12-12) NO LONGER reads a batch-completed entry's
// grace as 0: the release was ruled for jobs that fairness-ended (waited
// their window — the window clause releases them, the 2026-12-12 BUG 2
// ruling), and a freshly-arrived cross-runtime challenger keeps the
// reload-cost floor (the 20:31 incident: a 12 s old job inherited the zero
// and flipped). The live-mark cross-hold still holds a LIVE generation, so
// the release never interrupts an active turn. st is
// the entry's P1 activity across all its conversations and slots (the multi-slot
// state the cross-hold reads; see crossRuntimeHeld).
//
// ownerLive (D41, the 2026-12-10 wedge) is the entry's tracked owner
// conversation being MID-SEQUENCE: a turn still generating, or a pending tool
// round within the liveness bound. While it stands an ESTABLISHED other
// candidate (no accept on the entry within the residency window — c.fresh)
// does not take the entry: the family exemption and the rotate path both wait
// (reason=tool_gap, empty winner — the entry waits the owner's live sequence;
// the due branch above and the owner's own-job paths are untouched, the
// fairness ceiling). A FRESH candidate (the spawn exemption) still starts;
// false = today's behavior (a hand-built orderer, every existing test).
func chooseP1(cs []p1Candidate, t p1Turn, st entryP1, loaded string, now, window, crossGrace float64, ownerLive bool) (winner, reason string) {
	// Operator 2026-12-06: "a 512k p1 is always higher prio than 256k p1 and
	// coder is always higher p than anything". Within a band the pick is ranked
	// by (coder, context) BEFORE age: a coder conversation's work outranks a
	// sessionless job, and a larger context ceiling outranks a smaller one. Age
	// (queued, then seq) breaks ties WITHIN a rank, so the rule never reorders
	// work of equal standing — it only stops a sessionless / smaller-context job
	// that queued in the same instant from winning the rotation over a coder's
	// own turn or follow-up.
	ranked := func(a, b p1Candidate) bool {
		if a.coder != b.coder {
			return a.coder // a coder beats a sessionless job
		}
		if a.context != b.context {
			return a.context > b.context // a larger ceiling beats a smaller one
		}
		// Equal standing: the oldest first (the original rule, unchanged).
		if a.queued <= 0 {
			return false
		}
		if b.queued <= 0 {
			return true
		}
		if a.queued != b.queued {
			return a.queued < b.queued
		}
		return a.seq < b.seq
	}
	oldest := func(allow func(p1Candidate) bool) (p1Candidate, bool) {
		var best p1Candidate
		for _, c := range cs {
			if !allow(c) {
				continue
			}
			if best.job == "" || ranked(c, best) {
				best = c
			}
		}
		return best, best.job != ""
	}
	due := func(c p1Candidate) bool { return c.queued > 0 && now-c.queued >= window }
	// The cross-runtime grace holds a different-runtime candidate's rotation
	// over a recent protected incumbent (crossRuntimeHeld). A same-runtime
	// candidate is never held by it (no reload to pay). It is read BEFORE the
	// due branch (D38, amended 2026-12-12): the candidate's wait clock (c.queued)
	// and the band window are passed so the grace term RELEASES at the earlier
	// of grace expiry (a fresh challenger) or the challenger's W(1) window (a
	// waited one — the 19:02-class flip no longer starves until the entry goes
	// quiet; the 21:17 fix). A due SAME-runtime job never hits the hold and
	// still wins at its window (the fairness ceiling for same-model work is
	// unchanged); a due cross-runtime job whose incumbent has gone cold rotates
	// exactly as before.
	crossHeld := func(c p1Candidate) bool {
		return crossRuntimeHeld(st, loaded, c.runtime, c.queued, now, window, crossGrace)
	}
	if c, ok := oldest(func(c p1Candidate) bool { return due(c) && (t.owner == "" || c.owner != t.owner) && !crossHeld(c) }); ok {
		return c.job, "due"
	}
	warm := func(c p1Candidate) bool { return loaded == "" || c.runtime == "" || c.runtime == loaded }
	_, hasWarm := oldest(warm)
	cohort := func(c p1Candidate) bool { return !hasWarm || warm(c) }
	// The cross-hold bars a flip of a DIFFERENT runtime even for a
	// family-exempt job (D38): the exemption lifts the rotation hold, not the
	// reload cost a model change would pay over an active incumbent. D41:
	// while the owner conversation is mid-sequence, the family exemption
	// lifts for an ESTABLISHED candidate too — the 2026-12-10 wedge was a root
	// (family-exempt) candidate taking the card mid-B-sequence inside B's
	// pending 20 s tool gap; only a fresh (spawn) candidate still starts.
	if c, ok := oldest(func(c p1Candidate) bool {
		return cohort(c) && c.familyExempt && !crossHeld(c) && (!ownerLive || c.fresh)
	}); ok {
		return c.job, "family"
	}
	// A concurrent candidate (spare concurrency + budget room beside the live
	// occupants) is never rotated over: it runs in parallel, so the rotation
	// must not hold it behind a conversation's turn. Only genuinely contending
	// jobs (no concurrent proof) take the rotate/continue/tool_gap path.
	contending := func(c p1Candidate) bool { return cohort(c) && !c.concurrent }
	other, hasOther := oldest(func(c p1Candidate) bool {
		return contending(c) && (c.owner != t.owner || t.owner == "") && !crossHeld(c)
	})
	own, hasOwn := oldest(func(c p1Candidate) bool { return contending(c) && t.owner != "" && c.owner == t.owner })
	// A contender exists but every one is cross-runtime-held: the entry waits
	// the reload-cost grace (named, so the plan trace and the hold evidence
	// say the entry is held for the incumbent's re-load, not for a gap).
	anyOther := false
	{
		_, anyOther = oldest(func(c p1Candidate) bool { return contending(c) && (c.owner != t.owner || t.owner == "") })
	}
	protected := t.owner != "" && now-t.start < window
	gap := p1GapGrace(t.tool)
	if protected && hasOwn && (!hasOther || t.end == 0 || own.queued <= t.end+gap) {
		return own.job, "continue"
	}
	if protected && !hasOwn && t.end > 0 && now < t.end+gap {
		return "", "tool_gap"
	}
	if ownerLive {
		// D41: while the owner's conversation is mid-sequence, an established
		// other conversation does not take the entry; a fresh one (the spawn)
		// still does. The entry waits the owner's live sequence; the liveness
		// bound (and the due branch above) cap the wait.
		if c, ok := oldest(func(c p1Candidate) bool {
			return contending(c) && (c.owner != t.owner || t.owner == "") && !crossHeld(c) && c.fresh
		}); ok {
			return c.job, "rotate"
		}
		if hasOther || anyOther {
			return "", "tool_gap" // wait the owner's live sequence
		}
	}
	if hasOther {
		return other.job, "rotate"
	}
	if anyOther {
		return "", "cross_ready"
	}
	if hasOwn {
		return own.job, "uncontended"
	}
	return "", "empty"
}

// Decision trace memory is one row per entry, independent of queue depth.
type p1PlanTrace struct {
	winner, reason string
	at             float64
}

func (p *p1Turns) shouldTrace(entry, winner, reason string, now float64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	prev := p.lastPlan[entry]
	if prev.winner == winner && prev.reason == reason && now-prev.at < 30 {
		return false
	}
	p.lastPlan[entry] = p1PlanTrace{winner, reason, now}
	return true
}

// noteDecision counts one rotation decision's outcome for the entry (CORE_
// REQUESTS 2026-12-10 L318 — the grace and fairness counters). Only the five
// tallied outcomes count; a plan-level reason (family, uncontended, empty) is
// not a tally. The caller does NOT hold p.mu.
func (p *p1Turns) noteDecision(entry, outcome string, now float64) {
	if outcome != "continue" && outcome != "tool_gap" && outcome != "cross_ready" && outcome != "due" && outcome != "rotate" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.decisions[entry] == nil {
		p.decisions[entry] = make(map[string]int)
	}
	p.decisions[entry][outcome]++
}

// notePick records that the plan's walk picked a job under a fairness reason
// (due/rotate/family) — the pick the fairness-driven batch release (CORE_
// REQUESTS 2026-12-10 L314) stamps at the job's completion. review
// 2026-12-11 blocker 3 part 2 ("record the choice when the offer actually
// succeeds"): the pick is a PENDING record here and is promoted into
// fairnessPick at the job's accept (p1.accept — the authoritative accept,
// reached by markRunning and AdoptLateAccept alike). A pick whose offer never
// succeeded (the entry was busy, the job declined, cancelled-before-accept or
// superseded) is never promoted and is retired by the next plan pass's
// byEntry retirement or by a non-peer accept — it can never stamp the release.
//
// The immediate-promotion fallback: a pick noted for an ALREADY-live job (a
// job with a live mark on any entry — the D45 tests note the pick AFTER
// markRunning by test construction; production's only caller is planP1, which
// runs before any accept) stamps fairnessPick directly. The rule is documented
// in the field comment. The caller does NOT hold p.mu.
func (p *p1Turns) notePick(jobID, reason string) {
	if reason != "due" && reason != "rotate" && reason != "family" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, marks := range p.live {
		if _, ok := marks[jobID]; ok {
			if p.fairnessPick == nil {
				p.fairnessPick = make(map[string]bool)
			}
			p.fairnessPick[jobID] = true
			return
		}
	}
	if p.pendingPick == nil {
		p.pendingPick = make(map[string]string)
	}
	p.pendingPick[jobID] = reason
}

// retireStalePendingPick drops the pending picks that are NOT in the plan's
// pass candidate set and not live on ANY entry (review 2026-12-11
// blocker 3 part 2, the declined-offer retirement): a pick whose job never
// made this pass's candidate set and holds no live mark is a declined/
// superseded offer — it never accepted, so it must never stamp the batch
// release. A pending pick that IS live (on any entry) keeps standing (it may
// still accept — the D45 notePick-after-markRunning contract); a job the walk
// picks on another entry's pass is re-recorded by that pass's pick. The caller
// does NOT hold p.mu.
func (p *p1Turns) retireStalePendingPick(byEntry map[string][]p1Candidate, now float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pendingPick) == 0 {
		return
	}
	inPass := make(map[string]bool)
	for _, cs := range byEntry {
		for _, c := range cs {
			inPass[c.job] = true
		}
	}
	live := make(map[string]bool)
	for _, marks := range p.live {
		for id, at := range marks {
			if now-at <= 3600 {
				live[id] = true
			}
		}
	}
	for id := range p.pendingPick {
		if !inPass[id] && !live[id] {
			delete(p.pendingPick, id)
		}
	}
}

// batchCompletedFor reports whether the entry's last completed P1 job was a
// fairness-driven admit (the due-batch completion whose post-turn grace and
// residency defer the row releases). False when the entry has no such
// completion or a NEWER P1 accept arrived after it (the accept clears the
// mark: the fairness drain is over, its grace must not stand over fresh
// work). The live-mark cross-hold is untouched by this state — the release
// clears only the post-turn anchor. The caller does NOT hold p.mu.
func (p *p1Turns) batchCompletedFor(entry string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.batchCompleted[entry]
	return ok
}

// decisionTallies answers a copy of the entry's outcome tally (nil when the
// entry has none — the omitted field on the metrics read). The same 1 h
// live-mark bound the entry state prunes at applies here (CORE_REQUESTS
// 2026-12-10 L318): an entry that HAS activity marks and every one of them is
// older than the bound has gone quiet — it reads nil and its whole outcome
// sub-map drops. An entry with no marks at all has nothing to age out, so its
// tally stands (the tallies run from the control start, decisionsSince).
func (p *p1Turns) decisionTallies(entry string, now float64) map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.decisions[entry] == nil {
		return nil
	}
	if marks := p.lastActive[entry]; len(marks) > 0 {
		inBound := false
		for _, at := range marks {
			if now-at <= 3600 {
				inBound = true
				break
			}
		}
		if !inBound {
			delete(p.decisions, entry)
			return nil
		}
	}
	out := make(map[string]int, len(p.decisions[entry]))
	for k, v := range p.decisions[entry] {
		out[k] = v
	}
	return out
}

// Report observed result scalars only; an unmeasured generation has no cost.
func traceP1Result(j *Job, timing *wire.Timings) {
	if j == nil || j.Priority != 1 || j.IsRender() || j.ExecutedEntry == "" {
		return
	}
	if timing == nil {
		log.Printf("p1_turn_result entry=%s job=%s conversation=%s tool_followup=%t timing=missing ended_ts=%.3f", j.ExecutedEntry, j.JobID, p1Label(conversationOf(*j)), j.ToolFollowup, j.FinishedAt)
		return
	}
	log.Printf("p1_turn_result entry=%s job=%s conversation=%s runtime=%s tool_followup=%t kv=%s cached_tokens=%d prompt_tokens=%d ttft_ms=%.3f prefill_ms=%.3f switch_ms=%.3f ended_ts=%.3f", j.ExecutedEntry, j.JobID, p1Label(conversationOf(*j)), timing.Model, j.ToolFollowup, timing.KVClassAtStart, timing.CachedTokens, timing.PromptTokens, timing.TTFTMs, timing.PrefillMs, timing.SwitchMs, j.FinishedAt)
}

// contextFor is the job's effective context ceiling on entry e (the injected
// ranker); 0 when no ranker is wired (the age-only order stands).
func (o *priorityOrderer) contextFor(j Job, entry string) int {
	if o.contextOf == nil {
		return 0
	}
	return o.contextOf(j, entry)
}

// planP1 reuses the existing physical entry/free proof, correctness holds and
// backing-off offers. A parked or incompatible row cannot reserve a turn.
func (g *entryGate) planP1(queued []Job, eligible func(Job, string) bool) {
	o := g.o
	if o.p1 == nil || !o.p1.enabled || o.runtimeOn == nil {
		return
	}
	byEntry := make(map[string][]p1Candidate)
	for _, j := range queued {
		if j.Priority != 1 || j.IsRender() || o.namedModelHeld(j) || o.refusalHeld(j, g.now) ||
			(o.breaker != nil && o.breaker.held(j, o.clock.Now())) {
			continue
		}
		for _, e := range o.chainsFor(j) {
			if o.p1.local != nil && !o.p1.local(e) || !eligible(j, e) || o.entryDemoted(j, e) || !o.fitsOn(j, e) {
				continue
			}
			conv := conversationOf(j)
			turn, looping := o.p1.snapshot(e, conv, g.now)
			sameFamily := j.SessionID != "" && j.SessionID == turn.family && conv != turn.owner
			// The entry's loaded runtime, read once per (job, entry) at the
			// stamp site (the choices loop below reads it per entry).
			loadedHere := g.loadedOn(e)
			// The pass's capacity proof: spare concurrency AND KV budget room
			// beside the live occupants — a statement about a SAME-runtime
			// parallel join (D28/D44: a free slot of the loaded model). A
			// cross-runtime candidate is a flip, never a parallel join: the
			// flag is not stamped for it (operator 2026-12-12: "parallel room
			// is a capacity fact, not a fairness escape" — the flag's meaning
			// is asserted at its owner instead of depending on capacityRoom's
			// internals; structurally fail-closed and behaviorally inert in
			// production, whose proof is already same-runtime on both of its
			// branches).
			concurrent := g.capacityRoom != nil && g.capacityRoom(j, e) &&
				(loadedHere == "" || o.runtimeOn == nil || o.runtimeOn(j, e) == loadedHere)
			// D41: the candidate's spawn-exemption state — a conversation with
			// no accept on this entry within the residency window is NEW (a
			// fresh spawn starts over a mid-sequence owner); an established
			// conversation waits.
			fresh := o.p1.convFresh(e, conv, g.now)
			byEntry[e] = append(byEntry[e], p1Candidate{job: j.JobID, owner: conv, runtime: o.runtimeOn(j, e), queued: j.QueuedAt, seq: j.Seq,
				familyExempt: sameFamily && (conv == j.SessionID || !looping), fresh: fresh, concurrent: concurrent,
				coder: conv != "", context: o.contextFor(j, e)})
		}
	}
	g.p1 = make(map[string]map[string]HoldReason)
	for entry, cs := range byEntry {
		t, _ := o.p1.snapshot(entry, "", g.now)
		loaded := g.loadedOn(entry)
		if loaded != "" && t.runtime != "" && loaded != t.runtime {
			t = p1Turn{} // another runtime now occupies the entry; no hot incumbent to protect
			for i := range cs {
				cs[i].familyExempt = false
			}
		}
		crossGrace := float64(0)
		if o.p1.crossReady != nil {
			crossGrace = o.p1.crossReady(entry)
		}
		// The fairness-driven batch release (CORE_REQUESTS 2026-12-10 L314):
		// the entry's tail reads QUIET-PAST-GRACE at the batch's completion —
		// the batch's OWN turn-end anchor retires below (the completion stamped
		// end() at its own completion, so its anchor IS a post-completion
		// grace — L314's release for the tail). The cross-ready reload-cost
		// grace is NO LONGER zeroed here (operator 2026-12-12 BUG 2 ruling:
		// "the release was ruled for jobs that FAIRNESS-ENDED (waited their
		// window); a freshly arrived job must keep the 45 s floor"). A
		// same-runtime tail peer is offered immediately (never cross-held); a
		// cross-runtime challenger that waited its window is released by the
		// window clause (the release stands for it); a FRESH cross-runtime
		// challenger keeps the reload-cost floor from the entry's lastActive
		// (the 20:31 incident: the zeroing let a 12 s old job flip). The
		// window clause is the waited side's release; the natural grace is the
		// fresh side's. A LIVE generation still holds via the untouched
		// live-mark cross-hold (crossRuntimeHeld reads st.live first), and a
		// natural turn end (no fairness pick) keeps its grace exactly as
		// before. The release never touches the owner's gap grace, the due
		// branch, W(1), or the live-mark bound.
		batch := o.p1.batchCompletedFor(entry)
		if batch && t.end > 0 {
			t.end = 0
		}
		// The entry's P1 activity across all of its conversations and slots —
		// the multi-slot state the cross-hold reads (the rotation's single
		// tracked owner t is the pick, not the entry's activity). A flip
		// interrupts the LOADED runtime's P1, so the hold reads the entry's
		// state; on a free entry (nothing loaded) crossRuntimeHeld holds
		// nothing anyway — there is no runtime a flip would interrupt.
		st := o.p1.entryState(entry, g.now)
		// D41: the owner's mid-sequence state — live while its turns/tool-
		// rounds keep arriving within the entry's liveness bound. No bound
		// reader wired (a hand-built orderer) reads the guard off: chooseP1
		// gets false, today's behavior.
		liveBound := 0.0
		if o.p1.liveBound != nil {
			liveBound = o.p1.liveBound(entry)
		}
		ownerLive := false
		if t.owner != "" && liveBound > 0 {
			ownerLive = o.p1.seqLive(entry, t.owner, g.now, liveBound)
		}
		window := float64(o.bw.BandWaitSecs(1))
		winner, why := chooseP1(cs, t, st, loaded, g.now, window, crossGrace, ownerLive)
		// The fairness-driven batch release's pick record (CORE_REQUESTS
		// 2026-12-10 L314): the plan's walk records which job it picked under
		// a fairness reason (due/rotate/family) so the completion path stamps
		// the entry's batchCompleted at the job's end. A job the walk picked
		// under a NON-fairness reason (continue/tool_gap/uncontended) is a
		// natural arrival: its end keeps its grace exactly as before. The
		// record is per job, pruned at the same 1 h bound as the other maps.
		//
		// A bare first-candidate arrival is NOT a fairness pick: the rotate
		// path over an EMPTY entry (t.owner == "" — the due branch found no
		// other-candidate due job, the family branch found no exempt one, and
		// the entry had no tracked owner to rotate over) is the entry taking its
		// FIRST piece of work, not the queue fairness-draining a held card. Its
		// completion keeps its grace exactly as before (the keep-ahead law,
		// 2026-10-30: a natural turn end keeps its window). The fairness pick is
		// the rotation OVER an incumbent (t.owner != ""), the due branch, or the
		// family exemption — the queue's OWN choice to take the card over work
		// already holding it.
		if winner != "" && (why == "due" || why == "family" || (why == "rotate" && t.owner != "")) {
			o.p1.notePick(winner, why)
		}
		// The declined-offer retirement (review 2026-12-11 blocker 3
		// part 2): any pending pick NOT in this pass's candidate set (byEntry,
		// every entry) AND not live is a declined/superseded offer — retire it
		// (it never accepted, so it must never stamp the release). A pending
		// pick that IS live keeps standing (it may still accept — the D45
		// notePick-after-markRunning contract); one in some pass's set is
		// re-recorded by that pass's pick.
		o.p1.retireStalePendingPick(byEntry, g.now)
		// The decision tally (CORE_REQUESTS 2026-12-10 L318): EVERY decision
		// counts, traced or not — the 30 s trace suppression below must not
		// suppress the tally. The five tallied outcomes are the row's
		// vocabulary exactly (family/uncontended/empty are not tallied).
		o.p1.noteDecision(entry, why, g.now)
		choices := make(map[string]HoldReason, len(cs))
		g.p1[entry] = choices
		for _, c := range cs {
			reason := CanaryFollowupDeferred
			if loaded != "" && c.runtime != "" && c.runtime != loaded {
				reason = RuntimeGroupDeferred
			}
			// The override is the actual OFFER path: the walk offers any
			// non-held row to the entry, so clearing a hold here offers the
			// candidate even when chooseP1 never picked it (contending
			// excludes a flagged job from rotate/continue/tool_gap/cross_ready,
			// and it is not due). The same-runtime meaning of the flag is
			// enforced HERE too (operator 2026-12-12, BUG 3): the override
			// clears the hold only for a SAME-runtime concurrent candidate —
			// a flip is never a parallel join. A cross-runtime candidate,
			// flagged or not, keeps its runtime_group_deferred row hold and
			// its composed crossHeld decision (the due/family backstop holds
			// a forced-flag cross-runtime candidate through the window/grace
			// rule). A same-runtime concurrent job keeps its full exemption
			// (D28/D44 untouched).
			if c.job == winner || (c.concurrent && (c.runtime == "" || loaded == "" || c.runtime == loaded)) {
				reason = ""
			}
			choices[c.job] = reason
		}
		// Log one named decision per winner/hold interval, never every poll.
		// cross_ready is the reload-cost hold: it names the entry's measured
		// RELOAD grace (crossGrace, the number the hold actually waits out) so
		// the operator sees a cross-runtime job waiting out the re-load. Every
		// other decision names the owner's short tool/turn-gap grace (distinct:
		// that is a follow-up window, not a flip cost).
		if (len(cs) > 1 || why == "tool_gap" || why == "cross_ready" || t.owner != "" && (why == "rotate" || why == "due" || why == "family")) && o.p1.shouldTrace(entry, winner, why, g.now) {
			endAge, grace := -1.0, -1.0
			if why == "cross_ready" {
				endAge, grace = max(0, g.now-st.lastActive), crossGrace
			} else if t.end > 0 {
				endAge, grace = g.now-t.end, p1GapGrace(t.tool)
			}
			// D41: a mid-sequence hold names the LIVENESS bound the entry
			// waits (the real wait), not the owner's 7/20 s gap grace. The
			// bound is capped at p1SeqHoldSecs (the silent-tool-end fix).
			if why == "tool_gap" && ownerLive {
				grace = liveBound
				if grace > p1SeqHoldSecs {
					grace = p1SeqHoldSecs
				}
			}
			// The cross-ready hold names WHICH release is pending for the
			// oldest held cross-runtime challenger (the D38 observability,
			// completed, operator 2026-12-12): its wait so far
			// (queue_wait_s, elapsed — the same reading the accept line's
			// queue_wait_s carries) and the SECOND its window releases at
			// (window_release_s = its remaining wait, window - now-queued;
			// -1 when the candidate cannot prove its wait or the entry has
			// no window). The journal shows the flip's ceiling — grace lapse
			// (grace_s above) or the window — without a new reason or hold
			// name.
			heldWait, heldWindow := -1.0, -1.0
			if why == "cross_ready" {
				for _, c := range cs {
					if c.runtime == "" || c.runtime == loaded || loaded == "" || !crossRuntimeHeld(st, loaded, c.runtime, c.queued, g.now, window, crossGrace) {
						continue
					}
					if heldWait < 0 || (c.queued > 0 && c.queued < heldWait) {
						heldWait, heldWindow = c.queued, -1
						if c.queued > 0 && window > 0 {
							if rem := window - (g.now - c.queued); rem > 0 {
								heldWindow = rem
							} else {
								heldWindow = 0 // at/past its window: the release is due now
							}
						}
					}
				}
				if heldWait >= 0 {
					heldWait = max(0, g.now-heldWait)
				}
			}
			log.Printf("p1_turn_plan entry=%s loaded=%s owner=%s eligible=%d winner=%s reason=%s turn_age_s=%.3f end_age_s=%.3f grace_s=%.0f queue_wait_s=%.3f window_release_s=%.3f", entry, loaded, p1Label(t.owner), len(cs), winner, why, max(0, g.now-t.start), endAge, grace, heldWait, heldWindow)
		}
	}
}
