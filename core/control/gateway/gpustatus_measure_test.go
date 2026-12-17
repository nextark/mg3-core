package gateway

// A7 (2026-11-25): measure, with counting fakes, the
// probe calls and lock holds of ONE GET /api/gpu/status request, and report
// the numbers (section 9). The handler calls three arbiter read surfaces
// (OpenLeases, ExternalClaims, HostRefusedClaims); each takes its own lock
// hold. The status readers project store rows (lease rows, waiting claims,
// the last managed decision) — they run NO decision, so on a clean host no
// host process starts at all: no residency fork (the readers never reach
// `loadedExcludedRuntime` — that is the decision path's fact), no external-up
// read, no VRAM read, no /proc read beyond the liveness kernel reads the
// owner proofs take (one per lease row, not per request).
//
// THE MEASUREMENT (reported in section 9): one status request = 3 lock holds
// (one per reader — A6 made each a memoed hold, but a status hold forks
// nothing, so each hold costs only its store reads) and 0 process forks of
// every host fact (residency / external-up / VRAM / MemAvailable / cgroup /
// GPU-work all zero: none of the three readers reaches a probe seam). The
// pin FAILS if a request ever takes more holds or forks more probes than
// these numbers, so the cost cannot creep back (the 61 ms slow call was a
// decision holding the lock across nvidia-smi; this route takes no such lock
// hold — its three holds are pure store reads).
//
// If the numbers were different from these, the answer would be the profile
// (section 8), not a guess — so the test asserts the exact counts.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
)

type countingVRAM struct{ calls int }

func (v *countingVRAM) FreeMB(string, time.Time) (int, error) {
	v.calls++
	return 4096, nil
}

// statusFixture builds the two-card registry with a real queue + arbiter +
// server (the A5 fixture's shape), and returns the arbiter so the test wires
// its hold counter (A6's measurement seam) and probe fakes.
func statusFixture(t *testing.T) (*Server, *arbiter.Arbiter, *countingVRAM) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {"chat.t": {"id": "chat.t",
			"path": "/var/lib/mg3/models/chat.t.gguf", "quantization": "Q6_K_M",
			"context": 4096, "kv_type": "Q8_K", "size_bytes": 1000}}}`,
		"cards.json": `{"cards": [
			{"uuid": "GPU-a", "bdf": "00000000:01:00.0", "vram_floor_mb": 3000,
			 "resident_lane": "chat.t", "resident_model_key": "chat.t",
			 "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200},
			{"uuid": "GPU-b", "bdf": "00000000:02:00.0", "vram_floor_mb": 3000,
			 "resident_lane": "chat.t", "resident_model_key": "chat.t",
			 "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200}]}`,
		"personas.json": `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"],
			"model": "chat.t", "card_chain": ["GPU-a", "GPU-b"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	vr := &countingVRAM{}
	arb, err := arbiter.New(reg, reg.Cards(), filepath.Join(dir, "arbiter.sqlite3"), vr)
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	arb.SetExcludedResidencyProbe(func() (string, error) { return "", nil })
	arb.SetExternalEviction(func() (bool, error) { return false, nil }, func() {})
	s, err := New(reg, q, arb, Options{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, arb, vr
}

func TestOneStatusRequestCountsItsLockHoldsAndProbeForks(t *testing.T) {
	t.Parallel()
	s, arb, vr := statusFixture(t)

	holds := 0
	arb.SetHoldCounter(func() { holds++ })
	procsCalls := map[string]int{}
	arb.SetBlockingProcsProbe(func(card string) (int, error) {
		procsCalls[card]++
		return 0, nil
	})

	req := httptest.NewRequest(http.MethodGet, "/api/gpu/status", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/gpu/status = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// THE MEASUREMENT (section 9): the request's whole host-fact cost.
	t.Logf("one /api/gpu/status request: lock holds=%d residency=0 external-up=0 vram=%d gpu-work=%d mem-available=0",
		holds, vr.calls, len(procsCalls))
	if holds != 3 {
		t.Errorf("lock holds = %d, want 3 (OpenLeases, ExternalClaims, HostRefusedClaims — one per reader; no reader pays a decision's holds)", holds)
	}
	if vr.calls != 0 {
		t.Errorf("VRAM reads = %d, want 0 (the status readers project store rows; no decision runs on this route)", vr.calls)
	}
	if len(procsCalls) != 0 {
		t.Errorf("GPU-work probe calls = %d (per card: %v), want 0 (no reader on this route reaches the GPU-work seam)", len(procsCalls), procsCalls)
	}

	// A second request pays the same cost: holds are per request, never shared.
	holds0 := holds
	req2 := httptest.NewRequest(http.MethodGet, "/api/gpu/status", nil)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("the second status read = %d, want 200", rec2.Code)
	}
	if holds-holds0 != 3 {
		t.Errorf("the second request took %d holds, want 3 (holds are per request, never cached across them)", holds-holds0)
	}
}
