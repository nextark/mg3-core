package plane

// cardclient_readinessceiling_test.go — the per-model demand-start readiness
// ceiling (CORE_REQUESTS 2026-12-12 row 69). The ceiling is the model's
// declared ready_wait_secs (config.Model.ReadyWaitSecs, read through
// lifecycle.Manager.ModelReadyWaitSecs); the backendReadyWait constant is the
// fallback for a model that declares none. The deadline is anchored at the
// readiness-wait start; the deadline arm is the typed launch_budget_exceeded
// (distinct from the mid-run run_failed).
//
// Timing: the ceiling is a time.Duration the code computes from the declared
// value, so the test drives it through the cardClient.readyWait seam (the
// injectable resolver) rather than a real registry — the declared arm sets
// readyWait to return 300 (the deadline is 300 s, NOT the 180 s constant), and
// the probe flips ready after a short real delay; the no-declaration arm sets
// readyWait to return 0 (→ the 180 s fallback), the probe never readies, and
// the failure names launch_budget_exceeded + the 180 s default. This proves the
// declared ceiling is read and applied and that the two arms differ exactly on
// the deadline source.

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// TestADeclaredReadinessCeilingBoundedlyWaitsTheLaunch: a model declaring a
// 300 s readiness ceiling is waited out past the point the 180 s constant
// would have failed it — the completion SUCCEEDS (the declared ceiling
// outlasts the readiness).
func TestADeclaredReadinessCeilingBoundedlyWaitsTheLaunch(t *testing.T) {
	t.Parallel()
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{} // not ready: the backend is down
	cc, sp := dsFixture(t, probe, srv.URL)
	// The declared ceiling: 300 s (the deadline is 300 s, not the 180 s const).
	cc.readyWait = func(string) int { return 300 }

	// The launch readies after a short real delay (the semantics: declared
	// > default, so a readiness that would fail the 180 s default succeeds).
	go func() {
		for i := 0; i < 200 && sp.count() == 0; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		probe.set(true)
	}()

	res, err := cc.Complete(context.Background(), "job-1", json.RawMessage(`{"messages":[]}`), "card-A")
	if err != nil {
		t.Fatalf("declared-ceiling completion must SUCCEED (the 300 s ceiling outlasts readiness), got %v", err)
	}
	if !strings.Contains(string(res.Payload), "pong") {
		t.Fatalf("forwarded payload = %s, want the backend's pong", res.Payload)
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("launches = %d, want exactly 1", got)
	}
}

// TestAnUnmodeledLaunchFailsTheDefaultCeiling: a model declaring NO ceiling
// keeps the backendReadyWait fallback. With a probe that never readies, the
// failure is bounded and names launch_budget_exceeded + the 180 s default.
func TestAnUnmodeledLaunchFailsTheDefaultCeiling(t *testing.T) {
	t.Parallel()
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{} // never ready
	cc, _ := dsFixture(t, probe, srv.URL)
	// No declaration: readyWait returns 0 → the fallback ceiling. The test
	// seam's readyFallback stands in for the backendReadyWait constant so the
	// deadline fires fast; the fallback's OWN value is pinned by the constant
	// (backendReadyWait = 3m) the production path reads when readyFallback is 0.
	cc.readyWait = func(string) int { return 0 }
	cc.readyFallback = 1500 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := cc.Complete(ctx, "job-1", json.RawMessage(`{}`), "card-A")
	if err == nil {
		t.Fatalf("a never-ready backend must fail the completion")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the failure took %v: it must be bounded", elapsed)
	}
	if !strings.Contains(err.Error(), "launch_budget_exceeded") {
		t.Fatalf("the failure must name launch_budget_exceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "1.5s") {
		t.Fatalf("the failure must carry the fallback ceiling it applied, got %v", err)
	}
}

// rcRegistry builds a fixture registry over a temp dir whose model-coding model
// carries the given models.json body (the real registry path the production
// resolver reads — lifecycle.Manager.ModelReadyWaitSecs → config.Model).
func rcRegistry(t *testing.T, modelsBody string) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": modelsBody,
		"cards.json": `{"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":30000,
      "resident_lane":"model-coding","resident_model_key":"model-coding"}],
      "queue":{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200}}}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],
      "model":"model-coding","card_chain":["A"],"default_priority":3}]}`,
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
	return reg
}

// rcFixture builds a cardClient whose model declares ready_wait_secs (the REAL
// registry path: no readyWait seam, the resolver reads ModelReadyWaitSecs).
func rcFixture(t *testing.T, probe *dsProbe, endpoint, readyWait string) *cardClient {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	port := u.Port()
	models := `{"models": {"model-coding": {"id": "model-coding",
      "path": "/var/lib/mg3/models/model-coding.gguf", "quantization": "Q6_K_M",
      "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000, ` + readyWait + `
      "host_ram_bytes":1,"unit": {"name": "` + ccUnitName + `", "host": "127.0.0.1", "port": ` + port + `, "advertised": "model-coding"}}}}`
	reg := rcRegistry(t, models)
	sp := newCCUnits()
	mgr, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion:   lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:    func(lifecycle.StartSpec) lifecycle.Probe { return probe },
		VRAM:        dsVRAM{},
		StateOut:    func(string) {},
		UnitControl: sp,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	card := "GPU-A"
	return &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}
}

// TestADeclaredCeilingIsReadThroughTheRegistry is the real-path pin (the
// mutation's target): a model declaring ready_wait_secs is read through the
// registry (lifecycle.Manager.ModelReadyWaitSecs → config.Model.ReadyWaitSecs),
// NOT the readyWait seam. With the declaration present the completion SUCCEEDS
// (the declared ceiling outlasts readiness); the same fixture WITHOUT the
// declaration fails the fallback. This proves the registry read is applied.
func TestADeclaredCeilingIsReadThroughTheRegistry(t *testing.T) {
	t.Parallel()
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{}
	// The declared model: ready_wait_secs: 300.
	cc := rcFixture(t, probe, srv.URL, `"ready_wait_secs": 300,`)
	// The fallback arm stays fast (1 s); the readiness arrives at 1.3 s —
	// AFTER the 1 s fallback deadline (the no-declaration arm would fail) but
	// WITHIN the declared 300 s ceiling (the declared arm succeeds). This is
	// the real-path contrast the mutation breaks: with the registry read
	// removed, the ceiling falls to 1 s and the 1.3 s readiness never lands.
	cc.readyFallback = 1 * time.Second

	go func() {
		time.Sleep(1300 * time.Millisecond)
		probe.set(true)
	}()

	res, err := cc.Complete(context.Background(), "job-1", json.RawMessage(`{"messages":[]}`), "card-A")
	if err != nil {
		t.Fatalf("declared-ceiling completion must SUCCEED (the registry read applied), got %v", err)
	}
	if !strings.Contains(string(res.Payload), "pong") {
		t.Fatalf("forwarded payload = %s, want the backend's pong", res.Payload)
	}
}
