package queue

// The fallback gate's demand-peek evidence (INV-queue-19): an unreadable
// durable heap must be distinguishable from "no P1 demand". The peek itself
// fails OPEN (empty demand — dispatch order still runs P1 first), and emits
// exactly one typed, content-free line so the two states never look alike in
// the logs. The line's literal shape is pinned here (the source_breaker
// evidence precedent): a content-bearing or absent line breaks this test.

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

// withCapturedLog routes the standard logger into a buffer for the test and
// restores it afterwards.
func withCapturedLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldOut, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(&buf)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	})
	return &buf
}

func TestP1LaneDemandMarksAStoreFailureWithOneTypedLine(t *testing.T) {
	reg := fixtureRegistry(t)
	st := newTempStore(t, "demand-evidence")
	q := newFromStore(reg, st, Options{})
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	buf := withCapturedLog(t)

	demand := q.p1LaneDemand()
	if len(demand) != 0 {
		t.Fatalf("an unreadable store must read as no demand (fail-open), got %v", demand)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 || lines[0] != "fallback_gate_demand_unavailable reason=store_unreadable" {
		t.Fatalf("want exactly one typed evidence line, got %q", buf.String())
	}
}

func TestP1LaneDemandStaysSilentOnAHealthyStore(t *testing.T) {
	reg := fixtureRegistry(t)
	st := newTempStore(t, "demand-silence")
	q := newFromStore(reg, st, Options{})
	buf := withCapturedLog(t)

	if demand := q.p1LaneDemand(); len(demand) != 0 {
		t.Fatalf("empty store = no queued P1 demand, got %v", demand)
	}
	if buf.Len() != 0 {
		t.Fatalf("a healthy peek is silent — the evidence line must mark only store failures, got %q", buf.String())
	}
}

// A queued P1 job is lane demand on its chain (INV-queue-19), held for its
// named model or not: the lane is kept for the moment the profile loads. Two
// P1 jobs are no demand, because they cannot come to run: one held for a
// model the registry says the entry can never serve, and one held by its
// source's breaker.
func TestP1LaneDemandCountsOnlyAP1JobThatCanComeToRunThere(t *testing.T) {
	t.Parallel()
	const card = "card-GPU-11111111-2222-3333-4444-555555555555"
	demandOf := func(t *testing.T, persona, model string) (*Queue, map[string]bool) {
		t.Helper()
		q := demandTestHarness(t, &fakeDemandProfiles{loaded: "alpha-profile"}, nil)
		admitNamedOn(t, q, "s:p1", persona, model, 1)
		return q, q.p1LaneDemand()
	}
	if _, got := demandOf(t, "rbq.device-b", ""); !got[remoteRb] {
		t.Fatalf("a P1 job that names no model is demand on its chain: %v", got)
	}
	if _, got := demandOf(t, "rbq.device-b", "model-small"); !got[remoteRb] {
		t.Fatalf("a P1 job held for a profile its slot registers keeps the slot for the switch: %v", got)
	}
	if _, got := demandOf(t, "rbq.device-b", "other-profile"); !got[remoteRb] {
		t.Fatalf("a P1 job held for the slot's declared model keeps the slot: %v", got)
	}
	if _, got := demandOf(t, "rbq.device-b", "no-such-profile"); len(got) != 0 {
		t.Fatalf("a P1 job held for a model its slot can never load is no demand: %v", got)
	}
	if _, got := demandOf(t, "model-local", "no-such-model"); len(got) != 0 {
		t.Fatalf("a P1 job held for a model its card does not serve is no demand: %v", got)
	}
	q, before := demandOf(t, "model-local", "")
	if !before[card] {
		t.Fatalf("a P1 job on a card is demand there: %v", before)
	}
	rows, err := q.store.listQueued()
	if err != nil || len(rows) != 1 {
		t.Fatalf("queued rows: %v %v", rows, err)
	}
	for !q.order.breaker.held(rows[0], q.clock.Now()) {
		q.order.breaker.recordHard(rows[0], q.clock.Now()) // the source trips
	}
	if got := q.p1LaneDemand(); len(got) != 0 {
		t.Fatalf("a P1 job held by its source's breaker is no demand: %v", got)
	}
}

// TestNamedHeldP1DemandStopsAtItsBandWindow: D40 — the 2026-12-10 wedge's
// demand bound. Two unrunnable device-a-model-fast P1 jobs held the remote-device-a
// lane's demand 38 minutes; the local background jobs (chains starting
// remote-device-a) were p1_demand_deferred for the duration. The demand exists to
// reserve the lane for the moment the named model loads; an UNRUNNABLE
// (named-held) P1's reservation stops at its own band window (the fixture's
// W(1)=300 s, the queue's one starvation bound — the same due reader the gate's
// own starvation valve honors). A runnable P1 is never bounded here.
func TestNamedHeldP1DemandStopsAtItsBandWindow(t *testing.T) {
	t.Parallel()
	// The registry's card entry and one entry the registry does NOT describe
	// (lane-B: unknown is not never — its demand stands).
	const card = "card-GPU-11111111-2222-3333-4444-555555555555"
	reg := fixtureRegistry(t)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "demand-bound"), Options{Clock: clk,
		ChainFor: func(j Job) []string {
			if j.Persona == "model-coding" {
				return []string{"lane-B"}
			}
			return []string{card}
		}})
	t.Cleanup(func() { _ = q.Close() })

	// The named-held P1 (prof-x is loaded nowhere: the seam reports none) and
	// a P3 job, both chained to lane-B, queued at t0.
	one := 1
	p1 := admitNamedOn(t, q, "s:p1", "model-coding", "prof-x", one)
	three := 3
	p3 := admitQueued(t, q, "s:p3", "model-chat", three)
	if !q.order.namedModelHeld(mustGet(t, q, p1)) {
		t.Fatal("the named P1 must be named-held (prof-x loaded nowhere)")
	}

	// Within W(1): the reservation stands — the P3 is held by the P1's demand.
	if !q.p1LaneDemand()["lane-B"] {
		t.Fatal("the named-held P1's lane reservation must stand before its band window")
	}
	snap := &laneSnapshot{demand: q.p1LaneDemand(), starved: q.order.isDue, band: nil, bands: map[string]int{}, kept: map[string]HoldReason{}}
	if snap.allow(mustGet(t, q, p3), "lane-B") {
		t.Fatal("the P3 must be demand-held inside W(1)")
	}
	if r := snap.admit(mustGet(t, q, p3), "lane-B", []string{"lane-B"}, func(string) bool { return true }); r {
		t.Fatal("the P3 must wait inside W(1) (the reservation stands)")
	}
	if snap.kept[p3] != P1DemandDeferred {
		t.Fatalf("the P3's hold = %q, want p1_demand_deferred", snap.kept[p3])
	}

	// Past the fixture's W(1)=300 s (the P3 is NOT due — its W(3)=1800 s): the named-held
	// P1's reservation has stopped; the P3 is no longer demand-held. FAILS
	// TODAY (the demand stands until the P1's own W... it never released).
	clk.Advance(301 * time.Second)
	if q.p1LaneDemand()["lane-B"] {
		t.Fatal("the named-held P1's demand must stop at its band window (D40)")
	}
	snap = &laneSnapshot{demand: q.p1LaneDemand(), starved: q.order.isDue, band: nil, bands: map[string]int{}, kept: map[string]HoldReason{}}
	if !snap.allow(mustGet(t, q, p3), "lane-B") {
		t.Fatal("the P3 must no longer be demand-held past the P1's band window")
	}
	if !snap.admit(mustGet(t, q, p3), "lane-B", []string{"lane-B"}, func(string) bool { return true }) {
		t.Fatal("the P3 must dispatch past the named P1's band window")
	}

	// The negative: a RUNNABLE P1 (no named hold) keeps its demand past W(1)
	// (invariant 1: a dispatchable remote job still drives the deferral
	// semantics — its demand is short-lived by design, not bounded here).
	q2 := newFromStore(reg, newTempStore(t, "demand-bound-runnable"), Options{Clock: clk,
		ChainFor: func(j Job) []string {
			if j.Persona == "model-coding" {
				return []string{"lane-B"}
			}
			return []string{card}
		}})
	t.Cleanup(func() { _ = q2.Close() })
	run := admitQueued(t, q2, "s:run", "model-coding", one)
	if q2.order.namedModelHeld(mustGet(t, q2, run)) {
		t.Fatal("the runnable P1 must not be named-held")
	}
	clk.Advance(301 * time.Second)
	if !q2.p1LaneDemand()["lane-B"] {
		t.Fatal("a runnable P1's demand is unbounded (invariant 1)")
	}
}

// mustGet reads a job's row (test helper: the demand tests' asserts need the
// durable Job, not just its id).
func mustGet(t *testing.T, q *Queue, id string) Job {
	t.Helper()
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return *j
}
