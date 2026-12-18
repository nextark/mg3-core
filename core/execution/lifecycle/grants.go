package lifecycle

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Runtime-grant consumption (INV-execution-5/6).
//
// start/stop/flip of a resident runtime are the arbiter's decisions
// (INV-execution-5) and the decision REACHES the start transaction as the
// arbiter's decision record (the D15 runtime.grant event — wire.RuntimeGrant,
// routed here by the plane). This file is the record's table and the
// consumption rule the start transaction runs BEFORE spawn for a host-RAM-
// EXCLUDED resident:
//
//   - the start presents its claim (Decision.JobID/LeaseID — the grant
//     identity it consumes; an on-demand resident load claims none and the
//     entry/runtime pair identifies the record);
//   - a matching, unexpired, correctly-identified record is CONSUMED (removed
//     — one grant admits one start; a flip's stop+start is one grant family)
//     and the start proceeds;
//   - no record is the documented host_ram_busy refusal (host admission
//     unproven); a record that names another entry/runtime, is a stop
//     decision, or is past its expiry is refused BY NAME (grant_mismatch /
//     grant_expired) — never guessed at (failures.md Root 4: a wrong record
//     is never a fallback).
//
// Ordinary (non-excluded) residents keep the lease-based start path (the
// granted lease is the arbiter's decision that reaches their start); the
// exclusion class is where the contract demands a proven grant
// (INV-execution-6 "no spawn without a proven grant"). A record is never
// minted here: recording demand is not a grant (INV-arbiter-11/12) and the
// table only ever receives what the arbiter decided.

// grantTable holds the arbiter's runtime decision records (the runtime.grant
// events) that have not yet been consumed. A record with the same grant
// identity REPLACES its predecessor (a re-grant supersedes; the stream is
// at-least-once and a redelivery is idempotent — wire/stream.go rule 2).
type grantTable struct {
	mu   sync.Mutex
	rows []wire.RuntimeGrant
	// seq counts the decisions received (news only). A record's number and a
	// backend's birth number (Backend.born) order the two without a clock:
	// a backend born at n was started after the first n decisions arrived.
	seq uint64
	// arrived is closed and replaced by every put, waking AwaitGrant.
	arrived chan struct{}
}

func newGrantTable() *grantTable { return &grantTable{arrived: make(chan struct{})} }

// put records one decision, superseding any record with the same identity,
// and returns its number in arrival order. It returns 0 for the record the
// table already holds, delivered again: the stream is at-least-once and
// replays its retained frames after a reconnect, and a replay is not news.
func (t *grantTable) put(g wire.RuntimeGrant) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	defer func() {
		close(t.arrived)
		t.arrived = make(chan struct{})
	}()
	for i := range t.rows {
		if t.rows[i].GrantID == g.GrantID && t.rows[i].JobID == g.JobID && t.rows[i].GrantID != "" {
			old := t.rows[i]
			t.rows[i] = g
			if old.Entry == g.Entry && old.Runtime == g.Runtime && old.Decision == g.Decision && old.ExpiresAt == g.ExpiresAt {
				return 0
			}
			t.seq++
			return t.seq
		}
	}
	t.rows = append(t.rows, g)
	t.seq++
	return t.seq
}

// received is the number of decisions received so far (a backend's birth
// number, see seq).
func (t *grantTable) received() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seq
}

// snapshot copies the recorded decisions (newest last).
func (t *grantTable) snapshot() []wire.RuntimeGrant {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]wire.RuntimeGrant(nil), t.rows...)
}

// find returns the record a start claims (see the consumption rule above), or
// nil when the table holds none it can select. claimed selects by the grant
// identity (lease id + job id); unclaimed selects the newest record for the
// entry/runtime pair that is not a stop decision.
func (t *grantTable) find(d Decision) *wire.RuntimeGrant {
	t.mu.Lock()
	defer t.mu.Unlock()
	claimed := d.LeaseID != "" || d.JobID != ""
	var found *wire.RuntimeGrant
	for i := range t.rows {
		g := t.rows[i]
		if claimed {
			if g.GrantID == d.LeaseID && g.JobID == d.JobID {
				found = &t.rows[i] // newest wins (the scan ends at the last match)
			}
			continue
		}
		if g.Entry == d.Card && g.Runtime == d.ModelKey && g.Decision != wire.RuntimeDecisionStop {
			found = &t.rows[i]
		}
	}
	if found == nil {
		return nil
	}
	out := *found
	return &out
}

// take finds and CONSUMES the record a start claims (single-use authority:
// one grant admits one start). The named refusals are typed and exact — a
// wrong-identity, wrong-kind or expired record is refused by name, never
// reused and never guessed at.
func (t *grantTable) take(d Decision) (wire.RuntimeGrant, error) {
	g := t.find(d)
	if g == nil {
		return wire.RuntimeGrant{}, refuse(CodeHostRAMBusy,
			"host admission unproven for host-RAM-excluded model %q: no runtime grant (the arbiter's decision record) has reached the start transaction",
			d.ModelKey)
	}
	if g.Entry != d.Card || g.Runtime != d.ModelKey {
		return wire.RuntimeGrant{}, refuse(CodeGrantMismatch,
			"runtime grant %q names entry %q runtime %q; this start names entry %q runtime %q (a wrong-identity grant is never a start authority)",
			g.GrantID, g.Entry, g.Runtime, d.Card, d.ModelKey)
	}
	if g.Decision == wire.RuntimeDecisionStop {
		return wire.RuntimeGrant{}, refuse(CodeGrantMismatch,
			"runtime grant %q is a stop decision for %q, not a start authority", g.GrantID, g.Runtime)
	}
	if !time.Now().Before(time.Unix(int64(g.ExpiresAt), 0)) {
		return wire.RuntimeGrant{}, refuse(CodeGrantExpired,
			"runtime grant %q for %q expired at %d (an expired grant is never a start authority)",
			g.GrantID, g.Runtime, int64(g.ExpiresAt))
	}
	t.remove(g.GrantID, g.JobID)
	return *g, nil
}

// remove deletes the consumed record (its grant family is spent).
func (t *grantTable) remove(grantID, jobID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.rows[:0]
	for _, r := range t.rows {
		if r.GrantID == grantID && r.JobID == jobID {
			continue
		}
		out = append(out, r)
	}
	t.rows = out
}

// StartAuthority identifies a still-unconsumed launch decision for retry
// invalidation. It is not sufficient to authorize a launch; Start still
// validates and consumes the grant under the host lock.
type StartAuthority struct {
	GrantID, JobID string
	ExpiresAt      float64
}

func (m *Manager) PendingStartAuthority(entry, runtime string) StartAuthority {
	if !m.Excluded(runtime) {
		return StartAuthority{}
	}
	g := m.grants.find(Decision{ModelKey: runtime, Card: entry})
	if g == nil || g.GrantID == "" || !time.Now().Before(time.Unix(int64(g.ExpiresAt), 0)) {
		return StartAuthority{}
	}
	return StartAuthority{g.GrantID, g.JobID, g.ExpiresAt}
}

// AwaitGrant waits for a start authority for the runtime on the entry when the
// runtime needs one. The lease answer and its decision record travel on separate
// channels, so the actor's start can outrun the record; answering that race with
// host_ram_busy would bounce the job and flap the resident. ctx bounds the wait,
// and the start transaction still gives the named refusal when nothing arrived.
func (m *Manager) AwaitGrant(ctx context.Context, entry, runtime string) {
	if !m.excl.Excluded(runtime) {
		return
	}
	d := Decision{ModelKey: runtime, Card: entry}
	for {
		m.grants.mu.Lock()
		arrived := m.grants.arrived
		m.grants.mu.Unlock()
		if m.PendingStartAuthority(d.Card, d.ModelKey) != (StartAuthority{}) {
			return
		}
		select {
		case <-arrived:
		case <-ctx.Done():
			return
		}
	}
}

// RecordGrant records the arbiter's runtime decision (the D15 runtime.grant
// event's one consumer — the plane routes every decoded record here). A stop
// decision is recorded as the decision it is (it never admits a start); a
// start/switch decision is start authority until it is consumed or expires.
func (m *Manager) RecordGrant(g wire.RuntimeGrant) {
	seq := m.grants.put(g)
	// INV-execution-5: a stop decision with live authority is ACTUATED here —
	// the named runtime is stopped through the bounded-drain Stop (SIGTERM ->
	// drain -> watchdog, the positive drain proof) — the flip's stop, the
	// retired stop_q6_and_prove_free half. A stop record whose authority has
	// lapsed (the release's end-of-lease marker carries no expiry) is recorded
	// only: the retired arbiter never unloaded healthy idle residency at
	// lease end ("a later external acquire owns stop+drain").
	// A stop is acted on once. Its record is live for the lease's term, and
	// the same record delivered again inside it (a reconnect's replay) used to
	// run the stop again — on whatever the card had loaded by then
	// (2026-12-01).
	if g.Decision != wire.RuntimeDecisionStop || g.ExpiresAt <= float64(time.Now().Unix()) || seq == 0 {
		return
	}
	go m.actuateStop(g, seq)
}

// actuateStop resolves the current backend under the same host lock as Start
// and Swap, then reserves the stop against completion admission. seq is the
// record's arrival number (grantTable.put).
//
// The arbiter's record names the card's resident whatever the card has
// loaded, so a stop whose resident is gone takes the runtime that is loaded
// instead. It takes only a runtime that was loaded when the record arrived
// (born before seq). One started later was started under this decision or a
// newer one: the stop of a job's own grant family waits on the host lock
// behind that job's swap, and used to take the runtime the swap had just
// started, before the job could reach it (2026-12-01; the "stopped 4 s after its start" of). A requester that still
// needs the card empty asks again, and that decision is a new record.
func (m *Manager) actuateStop(g wire.RuntimeGrant, seq uint64) {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	if g.ExpiresAt <= float64(time.Now().Unix()) {
		return
	}
	m.mu.Lock()
	b := m.backends[g.Runtime]
	if b != nil && b.card != g.Entry {
		b = nil
	}
	u := m.units[g.Runtime]
	resident := g.Runtime == m.residentModelOf(g.Entry)
	newer := ""
	if resident && (b == nil || b.Stopped()) {
		b = nil
		for _, cand := range m.backends {
			if cand.card != g.Entry || cand.Stopped() || !cand.Alive() {
				continue
			}
			if cand.born >= seq {
				newer = cand.ModelKey
				continue
			}
			b = cand
			break
		}
	}
	m.mu.Unlock()
	if b == nil && newer != "" {
		log.Printf("flip_stop_superseded runtime=%s entry=%s grant=%s loaded=%s (started after this decision arrived; the requester asks again)",
			g.Runtime, g.Entry, g.GrantID, newer)
		return
	}
	if b == nil || b.Stopped() {
		if u != nil && !resident {
			m.stopManagedUnit(g, u)
		} else if resident {
			m.stopUnitResident(g)
		}
		return
	}
	b.mu.Lock()
	if b.Serving() {
		b.mu.Unlock()
		log.Printf("flip_stop_deferred runtime=%s entry=%s grant=%s (the backend is serving live work; the requester retries)",
			g.Runtime, g.Entry, g.GrantID)
		return
	}
	b.stopInProgress = true
	b.stopGrantID = g.GrantID
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), unitPollBound+time.Second)
	defer cancel()
	if _, err := m.stopLocked(ctx, b, stopReason(g)); err != nil {
		log.Printf("flip_stop_failed runtime=%s entry=%s grant=%s: %v", g.Runtime, g.Entry, g.GrantID, err)
	}
	b.mu.Lock()
	b.stopInProgress = false
	b.stopGrantID = ""
	b.mu.Unlock()
}

// Reserve keeps the backend for an admitted job from the moment the job has
// it to the job's boundary: an instructed stop defers while a reservation
// stands, exactly as it does for a completion in flight. It reports false
// when the backend is stopped or a stop is in progress; the caller releases
// with Unreserve. Without it the backend was protected only inside the
// completion call: a flip's stop record, which names the card's resident and
// takes whatever is loaded, stopped the runtime a job had just started and
// was waiting on for readiness (2026-12-01; the "stopped 4 s after its start" of).
func (b *Backend) Reserve() bool { return b.beginCompletion() }

// ReserveID is Reserve's identity-carrying twin for callers outside this
// package (the queue-fixes design note): it reports the same win/lose answer
// AND, when the reservation LOST to an in-flight instructed stop, the stop
// grant's ID (wire.RuntimeGrant.GrantID) that is stopping this backend — the
// interruption identity the loser rides on its run_failed. The plane's
// readiness gate (cardclient) calls this seam because the unexported
// beginCompletionID is lifecycle-private; the correctness boundary is the same
// one beginCompletionID documents: the ID is carried ONLY while a stop is IN
// FLIGHT, never a stale grant.
func (b *Backend) ReserveID() (bool, string) { return b.beginCompletionID() }

// Unreserve ends a reservation Reserve granted.
func (b *Backend) Unreserve() { b.serving.Add(-1) }

// beginCompletion atomically wins or loses against an instructed stop.
func (b *Backend) beginCompletion() bool {
	ok, _ := b.beginCompletionID()
	return ok
}

// beginCompletionID is beginCompletion's identity-carrying twin
// (the queue-fixes design note): it reports the same win/lose answer AND,
// when the completion LOST to an in-flight instructed stop, the stop grant's
// ID (wire.RuntimeGrant.GrantID) that is stopping this backend — the
// interruption identity the lifecycle records at the stop (actuateStop sets
// stopGrantID beside stopInProgress). The ID rides the racing completion's
// run_failed (the execution half of the incident identity the queue's entry
// breaker dedups on). The correctness boundary: the ID is carried ONLY while
// a stop is IN FLIGHT (stopInProgress) — a completion that loses to an
// ALREADY-completed stop (b.stopped, no in-flight stop) or to any other state
// reads the EMPTY id, never a stale grant (the id is cleared with
// stopInProgress at the stop's end).
func (b *Backend) beginCompletionID() (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || b.stopInProgress {
		if b.stopInProgress {
			return false, b.stopGrantID
		}
		return false, ""
	}
	b.serving.Add(1)
	return true, ""
}

// stopReason names an arbiter-instructed stop by the grant that drove it.
func stopReason(g wire.RuntimeGrant) string {
	return "arbiter_stop grant=" + g.GrantID + " job=" + g.JobID
}

// residentUnitOf is the card's resident unit (its resident model's own `unit`,
// CO-14), "" when that model names none.
func (m *Manager) residentUnitOf(card string) string {
	c, ok := m.reg.Card(card)
	if !ok {
		return ""
	}
	return c.ResidentUnit()
}

// residentModelOf is the card's configured resident model key (cards.json
// resident_model_key) — the model whose canonical runner is the resident unit.
func (m *Manager) residentModelOf(card string) string {
	c, ok := m.reg.Card(card)
	if !ok {
		return ""
	}
	return c.ResidentModelKey()
}

// stopUnitResident is the flip's stop for a unit-managed resident (P2): the
// sanctioned appctl stop of the card's resident unit, confirmed by
// the unit's own is-active answer, with the same contract state evidence the
// child path emits (phase=stopped, drain_proven on the confirmed stop).
//
// Stop coalescing (INV-execution-24): ONE
// unitControl.Stop per unit per stop-completion. Each arbiter stop record (one
// per grant) actuates this path; the per-unit gate (unitStopGate) lets the FIRST
// grant own the stop and the later grants for the SAME unit observe it — they
// skip the redundant appctl stop (the unit is in flight or already confirmed
// stopped) but STILL emit their own phase=stopped line, so the arbiter and the
// demand ledger read is unchanged. A failed stop does not confirm (the next
// record may still stop it). The live evidence: the card-2 model-s unit stopped
// SEVEN times in two seconds (one per render grant), the card-1 model-b unit TWICE
// in one second — each redundant appctl stop a redundant systemd round-trip
// against an already-stopping unit.
func (m *Manager) stopUnitResident(g wire.RuntimeGrant) {
	c, ok := m.reg.Card(g.Entry)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), unitPollBound+time.Second)
	defer cancel()
	// A managed peer that outlived its Backend record (a plane restart) is what
	// holds the card when no record names a live backend.
	for _, peer := range m.managedPeersOf(g.Entry, "") {
		if active, err := m.unitControl.IsActive(ctx, peer.Name); err == nil && active {
			// The first grant's stop owns the peer unit (the gate); a later
			// grant observes the in-flight/confirmed stop and skips the redundant
			// appctl stop, but still emits its own stopped line.
			stopped := true
			if m.unitStopGate(ctx, peer.Name) {
				err := m.unitControl.Stop(ctx, peer.Name)
				m.unitStopFinished(peer.Name, err)
				stopped = err == nil
			}
			m.emitUnitState(g.Runtime, PhaseStopped, stopped, stopReason(g))
		}
	}
	unit := c.ResidentUnit()
	if unit == "" {
		return
	}
	// The resident unit: the first grant's stop owns it (the gate); a later
	// grant for the same unit observes the in-flight/confirmed stop and skips the
	// redundant appctl stop, but still emits its own phase=stopped (drain proven
	// by the confirmed stop the first grant proved).
	if m.unitStopGate(ctx, unit) {
		if err := m.unitControl.Stop(ctx, unit); err != nil {
			m.unitStopFinished(unit, err)
			m.emitUnitState(g.Runtime, PhaseStopped, false, stopReason(g))
			return
		}
		m.unitStopFinished(unit, nil)
	}
	m.emitUnitState(g.Runtime, PhaseStopped, true, stopReason(g))
}

// RestoreUnitResident is the release-side restore's unit half (the original `start_unit`): the card's resident unit is started directly. It
// reports true when the unit path handled the restore (started, or already
// resident); false means the caller restores through its Start transaction
// instead: the card names no resident unit, or this manager already holds a
// record for the resident (Start's resident branch then adopts or starts the
// unit and the record follows it; records are kept for the process's life).
// The unit path proves the card floor while holding the start lock.
func (m *Manager) RestoreUnitResident(ctx context.Context, card, modelKey string) bool {
	c, ok := m.reg.Card(card)
	if !ok {
		return false
	}
	unit := c.ResidentUnit()
	if unit == "" {
		return false
	}
	m.mu.Lock()
	_, recorded := m.backends[modelKey]
	m.mu.Unlock()
	if recorded {
		return false
	}
	// The host lock serializes this start against an excluded start, and a
	// card the live host resident holds restores nothing (heldcards.go).
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	if m.restoreHeld(card, modelKey) {
		return true
	}
	if active, err := m.unitControl.IsActive(ctx, unit); err == nil && active {
		return true // already resident (the original's "already_resident")
	}
	if !m.RestoreFloorProven(ctx, card, modelKey) {
		return true
	}
	m.emitUnitState(modelKey, PhaseStarting, false, "")
	if err := m.unitControl.Start(ctx, unit); err != nil {
		m.emitUnitState(modelKey, PhaseStopped, false, "restore_start_failed")
		return true // the unit path handled it; the failure is the state evidence
	}
	m.unitStopReset(unit) // the restore brought the unit back: the confirmed-stopped
	// state must not outlive it (INV-execution-24) — the third start path
	// (startLocked manager.go:375, startManagedUnit unitmanaged.go:97 already
	// reset). A FAILED start above does NOT reset: the unit didn't come back.
	m.emitUnitState(modelKey, PhaseReady, false, "")
	return true
}

// RestoreFloorUnproven is the stop-state reason of a release-side restore the
// plane refused because the card's free VRAM is below its floor or unreadable.
const RestoreFloorUnproven = "restore_floor_unproven"

// RestoreFloorProven re-proves INV-arbiter-6 at the actuator before a
// release-side restore starts the card's resident (arbiter PLAN F2): the
// arbiter proved the floor when it shipped the restore, up to one sweep ago,
// and a borrower's process can keep its VRAM after its lease ends (2026-11-06:
// a render cache held 19 GiB of the card-1; 2026-11-04 09:41 a resident started
// under a live render and OOMed it). A resident already up starts nothing and
// needs no proof. An unproven floor emits a stopped state naming
// RestoreFloorUnproven and the restore stays undone: the arbiter keeps it owed.
func (m *Manager) RestoreFloorProven(ctx context.Context, card, modelKey string) bool {
	if unit := m.residentUnitOf(card); unit != "" {
		if active, err := m.unitControl.IsActive(ctx, unit); err == nil && active {
			return true
		}
	}
	if err := m.proveResidentStartVRAM(ctx, card, m.vramFloor(card)); err != nil {
		log.Printf("restore_refused card=%s runtime=%s reason=%s %v", card, modelKey, RestoreFloorUnproven, err)
		m.emitUnitState(modelKey, PhaseStopped, false, RestoreFloorUnproven)
		return false
	}
	return true
}

// proveResidentStartVRAM checks the configured cold-launch budget at the actuator.
// A release restore also provides the general card floor.
func (m *Manager) proveResidentStartVRAM(ctx context.Context, card string, floor int64) error {
	c, ok := m.reg.Card(card)
	if !ok {
		return refuse(CodeGateNotPositive, "resident launch has no registered card %s", card)
	}
	floor = max(floor, int64(c.ResidentStartVRAMMB())<<20)
	if floor == 0 {
		return nil
	}
	free, err := m.vram.FreeBytes(ctx, card)
	if err != nil || free < floor {
		return refuse(CodeGateNotPositive, "resident launch on %s needs %d free VRAM bytes, measured %d (probe: %v)", card, floor, free, err)
	}
	return nil
}

// ResidentUnitActive is the flip gate's decision-time presence check for a
// unit-managed resident — the original's `_unit_active` semantics exactly:
// ACTIVE INCLUDES STARTING (the retired arbiter asked the lifecycle wrapper
// `is-active`, which answers active throughout a start). It sources the
// card's resident unit (the resident model's own `unit`, CO-14) through the
// sanctioned appctl seam. A card whose resident names no unit reports false.
func (m *Manager) ResidentUnitActive(ctx context.Context, card string) bool {
	c, ok := m.reg.Card(card)
	if !ok {
		return false
	}
	for _, peer := range m.managedPeersOf(card, "") {
		if active, err := m.unitControl.IsActive(ctx, peer.Name); err == nil && active {
			return true
		}
	}
	unit := c.ResidentUnit()
	if unit == "" {
		return false
	}
	active, err := m.unitControl.IsActive(ctx, unit)
	return err == nil && active
}

// unit-managed resident (no Backend exists to emit its own). The shape is the
// child path's exactly: a stop carries ready:false with its drain proof.
func (m *Manager) emitUnitState(modelKey string, phase Phase, drain bool, reason string) {
	if m.stateOut == nil {
		return
	}
	st := State{ModelKey: modelKey, Phase: phase, Ready: phase == PhaseReady, DrainProven: drain, Reason: reason}
	if m.excl != nil {
		st.HostRAMAdmission = m.excl.Excluded(modelKey)
	}
	if js, err := json.Marshal(st); err == nil {
		m.stateOut(string(js))
	}
}

// PendingGrants returns the recorded, unconsumed decision records (the
// observability seam tests and operators read; it never mutates).
func (m *Manager) PendingGrants() []wire.RuntimeGrant {
	return m.grants.snapshot()
}
