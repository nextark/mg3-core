package plane

// cardclient_test.go — the warm-residency contracts of the local card entry
// (INV-execution-5's "start/stop/flip are owned by the arbiter's decisions",
// the retired `_release_resident`'s "the service stays running (resident)"
// semantics — the reload-thrash regression guard):
//
//	POS: the job boundary's Release never unloads the resident — the backend
//	     stays materialized and the next job REUSES it (one unit start per
//	     residency, not per job).
//	NEG: a genuinely STOPPED backend (the flip's arbiter-decided stop) is
//	     never treated as warm — ensure materializes a fresh one.
//
// The unit control and probe are fakes at the lifecycle seams; the release and
// ensure semantics under test are the REAL cardClient.

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// ccUnitName is the fixture model's unit.
const ccUnitName = "mg3-llm-coding.service"

// ccUnits is the UnitControl seam fake: it counts unit starts and stops and
// scripts each unit's is-active answer (a crash is the unit going inactive with
// no ordered stop).
type ccUnits struct {
	mu            sync.Mutex
	starts, stops int
	active        map[string]bool
}

func newCCUnits() *ccUnits { return &ccUnits{active: map[string]bool{}} }

func (u *ccUnits) Start(_ context.Context, unit string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.starts++
	u.active[unit] = true
	return nil
}

func (u *ccUnits) Stop(_ context.Context, unit string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stops++
	u.active[unit] = false
	return nil
}

func (u *ccUnits) IsActive(_ context.Context, unit string) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.active[unit], nil
}

// count is the number of unit starts (one per residency).
func (u *ccUnits) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.starts
}

func (u *ccUnits) stopCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.stops
}

// crash takes the unit down with no ordered stop.
func (u *ccUnits) crash(unit string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.active[unit] = false
}

// ccProbe is the readiness probe seam (positively ready, serving the unit's
// advertised id).
type ccProbe struct{}

func (ccProbe) Probe(context.Context) (lifecycle.ProbeResult, error) {
	return lifecycle.ProbeResult{Reachable: true, Verified: true, Models: []string{"model-coding"}}, nil
}

// ccVRAM proves an abundant free-VRAM floor for the stop's drain proof.
type ccVRAM struct{}

func (ccVRAM) FreeBytes(context.Context, string) (int64, error) {
	return 1 << 40, nil
}

// ccManager builds a real lifecycle.Manager over the fakes and the regdir
// fixture's local card (resident runtime `model-coding`).
func ccManager(t *testing.T, sp *ccUnits) (*lifecycle.Manager, string) {
	t.Helper()
	return ccManagerWith(t, sp, ccProbe{})
}

// ccManagerWith is ccManager with the readiness probe the test names.
func ccManagerWith(t *testing.T, sp *ccUnits, probe lifecycle.Probe) (*lifecycle.Manager, string) {
	t.Helper()
	reg := wPRegistry(t, "http://127.0.0.1:59993", 300)
	models := `{"models": {"model-coding": {"id": "model-coding",
      "path": "/var/lib/mg3/models/model-coding.gguf",
      "host_ram_bytes":1,"unit": {"name": "` + ccUnitName + `", "host": "127.0.0.1", "port": 59994, "advertised": "model-coding"}}}}`
	mgr, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion:   lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:    func(lifecycle.StartSpec) lifecycle.Probe { return probe },
		VRAM:        ccVRAM{},
		StateOut:    func(string) {},
		UnitControl: sp,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	card := "GPU-11111111-2222-3333-4444-555555555555"
	return mgr, card
}

// TestCardClientBoundaryDrainKeepsTheResidentWarm is the reload-thrash
// regression guard (POS): the job boundary's Release reports a proven drain
// WITHOUT unloading the resident, and the next job reuses the same backend —
// one unit start per residency, never one per job.
func TestCardClientBoundaryDrainKeepsTheResidentWarm(t *testing.T) {
	sp := newCCUnits()
	mgr, card := ccManager(t, sp)
	cc := &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}
	ctx := context.Background()

	first := cc.ensure(ctx)
	if first == nil {
		t.Fatalf("ensure must materialize the resident backend")
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("first ensure started %d units, want 1", got)
	}

	proof, err := cc.Release()
	if err != nil || !proof.Proven {
		t.Fatalf("the boundary drain must read proven, got proof=%+v err=%v", proof, err)
	}
	if first.Stopped() {
		t.Fatalf("the job boundary must NOT unload the resident (the reload-thrash bug)")
	}
	if sp.stopCount() != 0 {
		t.Fatalf("the job boundary must not stop the backend's unit")
	}

	second := cc.ensure(ctx)
	if second != first {
		t.Fatalf("the next job must reuse the warm backend, got a different one")
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("warm reuse must not restart the unit, starts=%d", got)
	}
}

// TestCardClientEnsureNeverReusesAStoppedBackend is the NEG: a genuinely
// stopped backend (the arbiter's flip decision actuated through the manager)
// is never treated as warm — the next ensure materializes a fresh one.
func TestCardClientEnsureNeverReusesAStoppedBackend(t *testing.T) {
	sp := newCCUnits()
	mgr, card := ccManager(t, sp)
	cc := &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}
	ctx := context.Background()

	first := cc.ensure(ctx)
	if first == nil {
		t.Fatalf("ensure must materialize the resident backend")
	}
	if proof, err := mgr.Stop(ctx, first, "test_stop"); err != nil || !proof.Proven {
		t.Fatalf("the flip's stop must be actuated with a proven drain, got %+v %v", proof, err)
	}
	if !first.Stopped() {
		t.Fatalf("the stopped backend must report stopped")
	}

	second := cc.ensure(ctx)
	if second == nil || second == first {
		t.Fatalf("a stopped backend is never warm: ensure must materialize a fresh one")
	}
	if got := sp.count(); got != 2 {
		t.Fatalf("the stopped backend must be re-materialized, starts=%d", got)
	}
	if second.Stopped() {
		t.Fatalf("the fresh backend must be live")
	}
}

// TestPresentFollowsUnitActiveSemantics pins the flip gate's presence
// evidence (the original's `_unit_active`: ACTIVE INCLUDES STARTING): a
// materialized-but-STARTING backend is present — the mid-load window must
// never fence the lane — and the entryProfile mapping reports it as the
// resident's identity. An empty entry reads absent.
func TestPresentFollowsUnitActiveSemantics(t *testing.T) {
	sp := newCCUnits()
	mgr, card := ccManager(t, sp)
	cc := &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}
	ctx := context.Background()

	// Nothing present: false.
	if cc.Present(ctx) {
		t.Fatalf("an empty entry must not report present")
	}

	// A materialized-but-starting backend is present (active includes
	// starting).
	if b := cc.ensure(ctx); b == nil {
		t.Fatalf("ensure must materialize the backend")
	}
	if !cc.Present(ctx) {
		t.Fatalf("a materialized backend (starting) must report present (_unit_active semantics)")
	}

	// The entryProfile mapping: presence → Identity = the runtime key —
	// the mid-load case reports the resident PRESENT to the arbiter's flip
	// gate (the adopt then grants and the ported observation-hold waits for
	// readiness under the reservation).
	e := entryProfile("model-coding", nil, nil, cc.Loaded)
	if obs := e.probe(ctx); !obs.Observable || obs.Identity != "model-coding" {
		t.Fatalf("mid-load presence observation = %+v, want Observable with Identity=model-coding", obs)
	}
}

// TestCardClientReleaseIsIdempotentAndHarmless pins the seam's idempotence
// claim: a repeated boundary drain stays proven and still never unloads.
func TestCardClientReleaseIsIdempotentAndHarmless(t *testing.T) {
	sp := newCCUnits()
	mgr, card := ccManager(t, sp)
	cc := &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}
	ctx := context.Background()

	b := cc.ensure(ctx)
	for i := 0; i < 3; i++ {
		proof, err := cc.Release()
		if err != nil || !proof.Proven {
			t.Fatalf("release %d must stay proven, got %+v %v", i, proof, err)
		}
	}
	if b.Stopped() {
		t.Fatalf("repeated boundary drains must never unload the resident")
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("still one residency, starts=%d", got)
	}
}

// duringProbe is a readiness probe that never answers ready and calls back
// each time it is asked: the test's window into a job's readiness wait.
type duringProbe struct{ asked func() }

func (p duringProbe) Probe(context.Context) (lifecycle.ProbeResult, error) {
	p.asked()
	return lifecycle.ProbeResult{}, errors.New("not up yet")
}

// A job holds its backend from the moment it has it: while Complete waits
// for readiness (minutes on a cold load) the backend reads serving, so an
// instructed stop defers. Before 2026-12-01 it read serving only inside the
// generation request, and a flip's stop took the runtime the job had just
// started.
func TestCompleteReservesItsBackendWhileItWaitsForReadiness(t *testing.T) {
	sp := newCCUnits()
	var b *lifecycle.Backend
	var duringWait []bool
	mgr, card := ccManagerWith(t, sp, duringProbe{asked: func() {
		if b == nil {
			return // the start's own probes, before the job has the backend
		}
		duringWait = append(duringWait, b.Serving())
		sp.mu.Lock()
		for unit := range sp.active {
			sp.active[unit] = false // the unit dies: the readiness wait ends
		}
		sp.mu.Unlock()
	}})
	cc := &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}
	if b = cc.ensure(context.Background()); b == nil {
		t.Fatal("ensure must materialize the backend")
	}
	if b.Serving() {
		t.Fatal("fixture: an idle backend reads serving")
	}
	if _, err := cc.Complete(context.Background(), "job-1", json.RawMessage(`{"messages":[]}`), card); err == nil {
		t.Fatal("fixture: the backend never became ready, yet the completion succeeded")
	}
	if len(duringWait) == 0 || !duringWait[0] {
		t.Fatalf("serving during the job's readiness wait = %v, want true: an instructed stop would take the backend", duringWait)
	}
	if b.Serving() {
		t.Fatal("the reservation outlived the job")
	}
}
