package queue

// The cross_ready trace names the WRONG grace (found while checking the live
// journal for the multi-slot fix, 2026-12-09): the `p1_turn_plan` line's grace_s
// field reported the owner's short tool/turn-gap grace (p1GapGrace, 7/20 s) even
// on a reason=cross_ready line, whose hold is the reload-cost grace (>=120 s) —
// so the operator reading the journal saw `grace_s=7` on the very hold he was
// watching. This pins the trace to the number the hold actually waits out.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// loadedProfile is a minimal ProfileReadiness seam reporting one entry's loaded
// runtime (the read loadedOn falls back to).
type loadedProfile struct{ loaded map[string]string }

func (p *loadedProfile) LoadedProfile(Job) string         { return "" }
func (p *loadedProfile) EntryProfile(entry string) string { return p.loaded[entry] }

// TestCrossReadyTraceNamesTheReloadGrace drives a REAL cross-runtime hold through
// planP1: an entry with a loaded runtime rt.a, recent P1 activity on it (an
// accepted turn end), and a queued job for a DIFFERENT runtime (rt.b). The
// crossRuntimeHeld grace (reloadCostGrace, floor 45) holds it. The p1_turn_plan
// trace must report the reload grace, not the owner's 7 s turn-gap grace.
func TestCrossReadyTraceNamesTheReloadGrace(t *testing.T) {
	buf := withCapturedLog(t)
	// A Profiles seam that reports the entry's loaded runtime (loadedOn reads
	// it, so the cross-runtime hold has a runtime to protect).
	const entry = "card-GPU-11111111-2222-3333-4444-555555555555"
	profiles := &loadedProfile{loaded: map[string]string{entry: "rt.a"}}

	// The card fixture whose resident_model_key is a registered model, so
	// reg.Card(entry) resolves (the crossReady reader's gate) and the grace
	// reads the 45 s floor.
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
		  "rt.a": {"id":"rt.a","path":"/m/a.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.b": {"id":"rt.b","path":"/m/b.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000}}}`,
		"cards.json": `{
		  "card-GPU-11111111-2222-3333-4444-555555555555": {"uuid":"GPU-11111111-2222-3333-4444-555555555555","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"rt.a","resident_model_key":"rt.a"},
		  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
		  {"persona":"two.a","capabilities":["llm.coding"],"model":"rt.a","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":1,"max_context":256000},
		  {"persona":"two.b","capabilities":["llm.coding"],"model":"rt.b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":1,"max_context":256000}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "crossready-trace"), Options{Clock: clk, P1Turns: true, Profiles: profiles,
		ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })

	// The P1 activity: an rt.a turn accepted and ended 30 s ago — past the
	// owner's 7 s turn-gap (so the tool_gap branch does not fire first) but
	// within the 45 s reload-cost grace, so a cross-runtime job for rt.b is
	// held by the reload grace and the trace must name it.
	now := float64(clk.Now().Unix())
	q.order.p1.accept(Job{JobID: "occ", Priority: 1, ExecutedEntry: entry, SessionID: "ses-a", QueuedAt: now - 40}, now-40, "rt.a", 256000)
	q.order.p1.end(Job{JobID: "occ", Priority: 1, ExecutedEntry: entry, SessionID: "ses-a", QueuedAt: now - 40}, now-30)

	// A queued P1 job for a DIFFERENT runtime (rt.b) — the flip.
	admitSess(t, q, "svc:cross", "two.b", "ses-b", 1)

	// One pass: planP1 runs, the flip is cross-holded.
	rows, err := q.store.listQueued()
	if err != nil {
		t.Fatalf("listQueued: %v", err)
	}
	g := q.order.newEntryGate(rows, now, everyEntry, nil)
	g.planP1(rows, func(j Job, e string) bool { return true })

	// The trace must report the RELOAD grace (>=45 s floor), not the 7 s
	// turn-gap grace. 46 is accepted as the row allows for clock drift in
	// the trace rendering.
	found := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "reason=cross_ready") {
			found = true
			if strings.Contains(line, "grace_s=7") || strings.Contains(line, "grace_s=20") {
				t.Fatalf("cross_ready trace names the turn-gap grace, not the reload grace: %s", line)
			}
			if !strings.Contains(line, "grace_s=45") && !strings.Contains(line, "grace_s=46") {
				t.Fatalf("cross_ready trace does not name the reload grace (>=45): %s", line)
			}
		}
	}
	if !found {
		t.Fatalf("no cross_ready trace line; captured log:\n%s", buf.String())
	}
}
