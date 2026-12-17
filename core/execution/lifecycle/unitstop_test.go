package lifecycle

// unitstop_test.go — the unit-aware resident stop/restore (P2): the card's
// resident is its model's mg3-* unit, stopped by the flip's decision record
// and restored by the release-side restore through the unit (the original
// `_stop_resident` / restore.py `start_unit` halves).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// fakeUnitControl records unit actions and scripts is-active answers.
type fakeUnitControl struct {
	mu            sync.Mutex
	stops, starts []string
	active        map[string]bool
	failStop      bool
}

func (f *fakeUnitControl) Stop(_ context.Context, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStop {
		return errors.New("appctl stop refused")
	}
	f.stops = append(f.stops, unit)
	if f.active == nil {
		f.active = map[string]bool{}
	}
	f.active[unit] = false
	return nil
}

func (f *fakeUnitControl) Start(_ context.Context, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, unit)
	if f.active == nil {
		f.active = map[string]bool{}
	}
	f.active[unit] = true
	return nil
}

func (f *fakeUnitControl) IsActive(_ context.Context, unit string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active[unit], nil
}

// stopList is the units stopped so far, read under the fake's lock (an
// actuation runs in its own goroutine).
func (f *fakeUnitControl) stopList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stops...)
}

// statesMu guards every unitManager state sink: the manager emits state from
// the actuation goroutine while the test reads it.
var statesMu sync.Mutex

// emitted is the states emitted so far, read under statesMu.
func emitted(states *[]string) []string {
	statesMu.Lock()
	defer statesMu.Unlock()
	return append([]string(nil), *states...)
}

// unitManager builds a manager over a temp registry whose card-b-style card's
// resident model names its unit (the deployed models.json shape, CO-14).
func unitManager(t *testing.T, uc UnitControl, states *[]string) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {
			"model-chat": {"id": "model-chat",
			"path": "/var/lib/mg3/models/chat.gguf",
			"quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K",
			"size_bytes": 1000000,
			"host_ram_bytes":1,"unit": {"name": "mg3-llm-model-medium-27b.service", "host": "127.0.0.1", "port": 59997, "advertised": "model-chat"}},
			"chat.swap": {"id": "chat.swap",
			"path": "/var/lib/mg3/models/swap.gguf",
			"quantization": "Q4_K_M", "context": 65536, "kv_type": "Q8_K",
			"size_bytes": 1000000,
			"host_ram_bytes":1,"unit": {"name": "mg3-llm-swap.service", "host": "127.0.0.1", "port": 59998, "advertised": "chat.swap"}}}}`,
		"cards.json": `{"cards": [
			{"uuid": "GPU-66666666-7777-8888-9999-000000000000", "bdf": "00000000:72:00.0",
			 "vram_floor_mb": 19000, "resident_lane": "model-chat",
			 "resident_model_key": "model-chat",
			 "swappable_model_keys": ["chat.swap"]}]}`,
		"personas.json": `{"personas": [
			{"persona": "model-chat", "capabilities": ["llm.chat"],
			 "model": "model-chat", "card_chain": ["GPU-66666666-7777-8888-9999-000000000000"],
			 "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	m, err := NewManager([]byte(files["models.json"]), reg, Options{
		Exclusion: RegistryExclusion{Reg: reg},
		ProbeFor:  func(StartSpec) Probe { return ccProbeStub{} },
		VRAM:      ccVRAMStub{},
		StateOut: func(s string) {
			statesMu.Lock()
			*states = append(*states, s)
			statesMu.Unlock()
		},
		UnitControl: uc,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m, "GPU-66666666-7777-8888-9999-000000000000"
}

type ccProbeStub struct{}

func (ccProbeStub) Probe(context.Context) (ProbeResult, error) {
	return ProbeResult{Reachable: true, Verified: true}, nil
}

type ccVRAMStub struct{}

func (ccVRAMStub) FreeBytes(context.Context, string) (int64, error) { return 1 << 40, nil }

// TestFlipStopActuatesTheUnitResident: the flip's stop decision with no backend
// materialized runs the unit-aware stop (the appctl path) and emits the
// contract state evidence (phase=stopped, drain proven).
func TestFlipStopActuatesTheUnitResident(t *testing.T) {
	uc := &fakeUnitControl{active: map[string]bool{"mg3-llm-model-medium-27b.service": true}}
	var states []string
	m, card := unitManager(t, uc, &states)

	m.RecordGrant(wire.RuntimeGrant{
		Entry: card, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-abcdef012345", JobID: "video-1",
		ExpiresAt: float64(time.Now().Add(60 * time.Second).Unix()),
	})
	waitForUnit(t, func() bool { return len(uc.stopList()) == 1 })
	if got := uc.stopList()[0]; got != "mg3-llm-model-medium-27b.service" {
		t.Fatalf("stopped unit = %q, want the resident model's unit", got)
	}
	waitForUnit(t, func() bool { return len(emitted(&states)) >= 1 })
	var st State
	last := emitted(&states)
	if err := json.Unmarshal([]byte(last[len(last)-1]), &st); err != nil {
		t.Fatalf("state JSON: %v (%s)", err, last[len(last)-1])
	}
	if st.ModelKey != "model-chat" || st.Phase != PhaseStopped || !st.DrainProven {
		t.Fatalf("stop evidence = %+v, want model-chat/stopped/drain_proven", st)
	}
	// The stop names its decision (the grant that drove it) — a stop with no
	// stated reason is a bug, not a state.
	if st.Reason != "arbiter_stop grant=gpu-persona-a-abcdef012345 job=video-1" {
		t.Fatalf("stop reason = %q, want the arbiter grant that drove it", st.Reason)
	}
}

// TestFlipStopOfAMaterializedPeerStopsItsOwnUnit: a materialized swappable
// peer is stopped through its own unit, never the resident's.
func TestFlipStopOfAMaterializedPeerStopsItsOwnUnit(t *testing.T) {
	uc := &fakeUnitControl{}
	var states []string
	m, card := unitManager(t, uc, &states)
	if b, err := m.Start(context.Background(), Decision{ModelKey: "chat.swap", Card: card}); err != nil || b == nil {
		t.Fatalf("Start: %v", err)
	}
	m.RecordGrant(wire.RuntimeGrant{
		Entry: card, Runtime: "chat.swap", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-abcdef012345", JobID: "video-2",
		ExpiresAt: float64(time.Now().Add(60 * time.Second).Unix()),
	})
	waitForUnit(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		b := m.backends["chat.swap"]
		return b != nil && b.Stopped()
	})
	if len(uc.stops) != 1 || uc.stops[0] != "mg3-llm-swap.service" {
		t.Fatalf("stopped units = %v, want only the peer's own unit", uc.stops)
	}
}

// TestRestoreUnitResidentIsSymmetric: the release-side restore brings the
// resident back through its unit (start_unit); an already-active unit is a
// no-op (already_resident); a resident this manager already records takes the
// Start transaction instead (the caller's ensure adopts or starts the unit).
func TestRestoreUnitResidentIsSymmetric(t *testing.T) {
	uc := &fakeUnitControl{active: map[string]bool{"mg3-llm-model-medium-27b.service": true}}
	var states []string
	m, card := unitManager(t, uc, &states)

	// Already resident: no unit action, reports handled.
	if !m.RestoreUnitResident(context.Background(), card, "model-chat") {
		t.Fatalf("an active unit must report the unit path handled")
	}
	if len(uc.starts) != 0 {
		t.Fatalf("already-resident must not re-start the unit, got %v", uc.starts)
	}

	// The unit is down (a flip stopped it): the restore starts it.
	uc.active["mg3-llm-model-medium-27b.service"] = false
	if !m.RestoreUnitResident(context.Background(), card, "model-chat") {
		t.Fatalf("a down unit must report the unit path handled")
	}
	if len(uc.starts) != 1 || uc.starts[0] != "mg3-llm-model-medium-27b.service" {
		t.Fatalf("the restore must start the configured resident unit, got %v", uc.starts)
	}

	// A recorded resident: the unit path declines (the Start route restores).
	if _, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if m.RestoreUnitResident(context.Background(), card, "model-chat") {
		t.Fatalf("a recorded resident must take the Start route, not the direct unit start")
	}
}

// TestResidentUnitActiveIsTheUnitActiveSemantics: the presence check is the
// the original's `_unit_active` — ACTIVE INCLUDES STARTING (a starting unit answers
// active exactly like a running one, so a mid-load resident never fences its
// own lane).
func TestResidentUnitActiveIsTheUnitActiveSemantics(t *testing.T) {
	uc := &fakeUnitControl{active: map[string]bool{"mg3-llm-model-medium-27b.service": true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	if !m.ResidentUnitActive(context.Background(), card) {
		t.Fatalf("an active unit must read present")
	}
	uc.active["mg3-llm-model-medium-27b.service"] = false
	if m.ResidentUnitActive(context.Background(), card) {
		t.Fatalf("a stopped unit must read absent")
	}
	if m.ResidentUnitActive(context.Background(), "GPU-unknown") {
		t.Fatalf("an unknown card must read absent")
	}
}

// waitForUnit polls a condition briefly (the actuation runs in goroutines).
func waitForUnit(t *testing.T, cond func() bool) {
	t.Helper()
	bound := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(bound) {
			t.Fatal("condition not reached within 3s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInstructedStopNeverKillsLiveWork is the 2026-10-30 robustness pin: an
// instructed stop (the flip's runtime decision) must revalidate at ACTUATION
// time — a stop minted while the card was free never lands on a backend that
// started serving since. Live incident: stops landing mid-generation killed
// the coder's turns every few minutes. The deferred stop is named evidence
// (flip_stop_deferred) and the flip's requester retries (the stop re-mints
// at a real boundary).
func TestInstructedStopNeverKillsLiveWork(t *testing.T) {
	uc := &fakeUnitControl{}
	var states []string
	m, card := unitManager(t, uc, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil || b == nil {
		t.Fatalf("Start: %v", err)
	}
	// Serving: the stop must NOT actuate.
	b.serving.Store(1)
	m.RecordGrant(wire.RuntimeGrant{
		Entry: card, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-live001", JobID: "job-live",
		ExpiresAt: float64(time.Now().Add(60 * time.Second).Unix()),
	})
	time.Sleep(50 * time.Millisecond) // the actuation is async when it fires
	m.mu.Lock()
	stoppedWhileServing := m.backends["model-chat"].Stopped()
	m.mu.Unlock()
	if stoppedWhileServing {
		t.Fatal("an instructed stop killed a backend serving live work (the mid-run kill class)")
	}
	// Idle: the same instruction actuates (the flip still frees the card).
	b.serving.Store(0)
	m.RecordGrant(wire.RuntimeGrant{
		Entry: card, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-live002", JobID: "job-idle",
		ExpiresAt: float64(time.Now().Add(60 * time.Second).Unix()),
	})
	waitForUnit(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		b := m.backends["model-chat"]
		return b != nil && b.Stopped()
	})
}

// stopRecord is a flip's stop for the test card's resident, numbered as it
// arrives.
func stopRecord(m *Manager, card, job string) (wire.RuntimeGrant, uint64) {
	g := wire.RuntimeGrant{Entry: card, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-abcdef012345", JobID: job, ExpiresAt: float64(time.Now().Add(300 * time.Second).Unix())}
	return g, m.grants.put(g)
}

// swappedIn adopts the test card's resident and swaps the peer in, as a job
// bound to the peer does.
func swappedIn(t *testing.T, m *Manager, card string) *Backend {
	t.Helper()
	res, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatalf("adopt the resident: %v", err)
	}
	_, peer, err := m.Swap(context.Background(), res, Decision{ModelKey: "chat.swap", Card: card})
	if err != nil || peer == nil {
		t.Fatalf("the job's own swap: %v", err)
	}
	return peer
}

// A stop record takes the runtime it names; with that one gone it takes what
// is loaded instead, but only a runtime that was loaded when the record
// arrived. The stop of a job's own grant family arrives with the job's lease
// and waits on the host lock behind the job's swap: before 2026-12-01 it then
// took the runtime the swap had just started, 4 s after its start. The
// requester's next decision is a new record, and that one takes it.
func TestAStopRecordNeverTakesARuntimeStartedAfterIt(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{"mg3-llm-model-medium-27b.service": true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	own, ownSeq := stopRecord(m, card, "job-1") // arrives with the lease, before the swap
	peer := swappedIn(t, m, card)
	stopsAfterSwap := len(uc.stops)
	m.actuateStop(own, ownSeq)
	if peer.Stopped() || len(uc.stops) != stopsAfterSwap {
		t.Fatalf("the job's own stop record took the runtime its swap had just started (unit stops %v)", uc.stops)
	}
	again, againSeq := stopRecord(m, card, "job-2") // a requester that still needs the card
	if againSeq <= ownSeq {
		t.Fatalf("a new decision arrived as number %d after number %d", againSeq, ownSeq)
	}
	m.actuateStop(again, againSeq)
	if !peer.Stopped() {
		t.Fatal("a decision that arrived after the runtime was loaded did not stop it")
	}
}

// A backend an admitted job holds is not stopped by an instructed stop: the
// stop defers, as it does for a completion in flight, and works again once
// the job is over.
func TestAReservedBackendDefersAnInstructedStop(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{"mg3-llm-model-medium-27b.service": true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	peer := swappedIn(t, m, card)
	if !peer.Reserve() {
		t.Fatal("a live backend refused the admitted job's reservation")
	}
	stop, seq := stopRecord(m, card, "job-1")
	m.actuateStop(stop, seq)
	if peer.Stopped() {
		t.Fatalf("an instructed stop took the backend an admitted job holds (unit stops %v)", uc.stops)
	}
	peer.Unreserve()
	m.actuateStop(stop, seq)
	if !peer.Stopped() {
		t.Fatal("with the job over the instructed stop still did not stop the backend")
	}
	if peer.Reserve() {
		t.Fatal("a stopped backend granted a reservation")
	}
}

// A stop record is acted on once: the same record delivered again (the
// stream replays its retained frames after a reconnect) is not news; the
// arbiter's next decision under the same identity is, and is numbered after
// it.
func TestAStopRecordDeliveredAgainIsNotNews(t *testing.T) {
	t.Parallel()
	tbl := newGrantTable()
	g := wire.RuntimeGrant{Entry: "card-1", Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-abcdef012345", JobID: "job-1", ExpiresAt: 1_730_000_300}
	first := tbl.put(g)
	if first == 0 {
		t.Fatal("the first delivery is news")
	}
	if tbl.put(g) != 0 {
		t.Fatal("the same record delivered again is news: its stop would run twice")
	}
	g.ExpiresAt += 60
	if next := tbl.put(g); next <= first {
		t.Fatalf("a new decision under the same identity is number %d after number %d", next, first)
	}
	if len(tbl.snapshot()) != 1 {
		t.Fatalf("the table holds %d records for one identity", len(tbl.snapshot()))
	}
	if tbl.received() != 2 {
		t.Fatalf("the table counts %d decisions, want 2 (a replay is not one)", tbl.received())
	}
}
