package queue

// Internal-test helpers: build a registry + temp store under the frozen
// modernc.org/sqlite driver, admit a queued (uid-less, P2-clamped) job, and
// drive the injected fake clock. All fakes (clock, store path, heap) stay local
// to this internal test package; they never read the kernel tree or another
// session's temp files (REWRITE §5.7).

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// fixtureRegistry loads the small persona registry used across the queue
// tests (model-coding; model-chat; bg.bg). The personas carry `default_priority`
// rows the amended INV-queue-3 ladder reads when a request declares no
// priority (operator ruling 2026-10-28).
func fixtureRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json":   modelsJSON,
		"cards.json":    cardsJSON,
		"personas.json": personasJSON,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry fixture: %v", err)
	}
	return reg
}

// newTempStore opens a fresh temp SQLite store (frozen modernc.org/sqlite).
func newTempStore(t *testing.T, name string) *store {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sqlite3")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// admitQueued admits a uid-less job (starts queued) at the given declared
// priority. It returns the job id. Coding personas (the INV-queue-28 gate)
// need a session identity: the helper supplies a synthetic one when the caller
// does not, so the fixture's coding admits keep exercising dispatch without
// tripping the gate (the gate itself is pinned in
// sessionless_coding_gate_test.go).
func admitQueued(t *testing.T, q *Queue, subject, role string, prio int) string {
	t.Helper()
	v := prio
	in := AdmitInput{Subject: subject, Persona: role, Priority: &v, NativeSession: fixtureIdentity(q, role)}
	if role == "bg.bg" {
		in.BackgroundOnly = true
	}
	r := q.Admit(in)
	if r.Error != nil {
		t.Fatalf("admit: %v", r.Error)
	}
	return r.Job.JobID
}

// admitCoding admits a "coding"-purpose job at the declared priority. The
// job_class label is routing/display only (pure priority §5b).
func admitCoding(t *testing.T, q *Queue, subject, role string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: role, Priority: &v, Purpose: "coding",
		NativeSession: fixtureIdentity(q, role)})
	if r.Error != nil {
		t.Fatalf("admit: %v", r.Error)
	}
	return r.Job.JobID
}

// fixtureIdentity is the synthetic session identity the admit helpers attach to
// coding-persona admits (the INV-queue-28 gate requires a session identity on
// an llm.coding persona). It returns a NativeSession value, NOT a SessionID:
// the gate discriminates on (SessionID=="" && NativeSession==""), so a
// NativeSession-only identity satisfies the gate while leaving SessionID empty
// — the exact key every canary/residency/canary_rank dispatch hold gates on.
// The fixtures' dispatch semantics therefore stay sessionless-equivalent (their
// honest shape) instead of each fixture job becoming a distinct live canary that
// defers its peers. A non-coding persona gets the empty identity: the gate does
// not rule on it and the fixtures keep their honest shape.
//
// Budget safety: the self-block exemption (budgetRoom) fires only when the
// incoming job's conversation is non-empty. A NativeSession-only fixture has
// conversationOf=="" for every occupant, so the exemption never fires and every
// occupant charges its full context — exactly what the multi-occupant budget
// tests pin (distinct occupants must all be charged).
func fixtureIdentity(q *Queue, persona string) string {
	if q.isCodingPersona(persona) {
		return fmt.Sprintf("ses-fixture-%d", atomic.AddInt64(&fixtureIdentitySeq, 1))
	}
	return ""
}

// fixtureIdentitySeq numbers the synthetic fixture identities (test-package
// global; the fixtures run in parallel but only ever READ distinct values).
var fixtureIdentitySeq int64

// dispatchAccept dispatches the next queued job against an always-accepting
// seam and returns the dispatched job id and the outcome.
func dispatchAccept(t *testing.T, q *Queue) (string, OfferOutcome) {
	t.Helper()
	acc := &countingSeam{accept: true}
	d, out, err := q.Dispatch(acc)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out
}

// dispatchFirst dispatches one job against an always-accepting seam and
// returns the dispatched job id and whether the offer was accepted.
func dispatchFirst(t *testing.T, q *Queue) (string, bool) {
	t.Helper()
	d, out, err := q.Dispatch(&countingSeam{accept: true})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out == OfferAccepted
}

// status returns the durable status of a job id.
func status(t *testing.T, q *Queue, id string) Status {
	t.Helper()
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return j.Status
}

// newHarness composes a full Queue around a temp store + registry with the
// injected fake clock and the fixture's band wait windows.
func newHarness(t *testing.T, clk Clock) *Queue {
	t.Helper()
	reg := fixtureRegistry(t)
	store := newTempStore(t, "harness")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// newHarnessRegistry composes a Queue with a caller-supplied registry (so the
// band wait windows can be varied).
func newHarnessRegistry(t *testing.T, clk Clock, reg *config.Registry) *Queue {
	t.Helper()
	store := newTempStore(t, "harnessreg")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// defaultBandWaits is W(1)..W(5) of docs/QUEUE_PLAN.md R2, the fixtures'
// declared table.
var defaultBandWaits = [5]int{300, 900, 1800, 3600, 7200}

// bandWaitJSON renders a band_wait_secs table for a fixture's queue block.
func bandWaitJSON(w [5]int) string {
	return fmt.Sprintf(`{"1": %d, "2": %d, "3": %d, "4": %d, "5": %d}`, w[0], w[1], w[2], w[3], w[4])
}

// maxBandWaits sets every window to the maximum the config accepts: the
// tests whose subject is a tiebreak below the windows (they used to disable
// the retired starvation bound).
var maxBandWaits = [5]int{86400, 86400, 86400, 86400, 86400}

// stubBandWait is a fixed window table for predicate pins (bandWaitSource).
type stubBandWait [5]int

// BandWaitSecs implements bandWaitSource.
func (w stubBandWait) BandWaitSecs(band int) int { return w[min(max(band, 1), len(w))-1] }

// loadRegistryWithBandWaits loads a registry carrying the given band wait
// windows. The cards.json is the deployed keyed-object shape: the card
// registry id is the `card-GPU-…` map key (config/cards.json), which is what
// persona chain entries reference (RF4's join convention).
func loadRegistryWithBandWaits(t *testing.T, w [5]int) *config.Registry {
	t.Helper()
	files := map[string]string{
		"models.json":   modelsJSON,
		"personas.json": personasJSON,
		"cards.json": `{"card-GPU-11111111-2222-3333-4444-555555555555": {"uuid": "GPU-11111111-2222-3333-4444-555555555555", "bdf": "00000000:01:00.0", "vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding"}, "queue": {"band_wait_secs": ` +
			bandWaitJSON(w) + `}}`,
	}
	return loadFixture(t, files)
}

// loadFixture loads a registry from the given file map.
func loadFixture(t *testing.T, files map[string]string) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry fixture: %v", err)
	}
	return reg
}

// modelsJSON: one coding model and one chat (vision) model.
const modelsJSON = `{
  "models": {
    "model-coding": {"id": "model-coding", "path": "/var/lib/mg3/models/model-coding.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000},
    "model-chat": {"id": "model-chat", "path": "/var/lib/mg3/models/model-chat.gguf",
      "quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000}
  }
}`

// cardsJSON carries the band wait windows the queue reads (INV-queue-6).
// The deployed keyed-object shape: the card registry id is the `card-GPU-…`
// map key (config/cards.json), which is what persona chain entries reference.
const cardsJSON = `{
  "card-GPU-11111111-2222-3333-4444-555555555555": {
    "uuid": "GPU-11111111-2222-3333-4444-555555555555",
    "bdf": "00000000:01:00.0",
    "vram_floor_mb": 30000,
    "resident_lane": "model-coding",
    "resident_model_key": "model-coding"
  },
  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}
}`

// personasJSON: model-coding (model model-coding, default P3), model-chat (model
// model-chat, default P3), bg.bg (model model-chat, default P5). Each persona
// declares its single-entry card chain (the chain-entry id shape is the
// deployed `card-GPU-…` registry key — RF4's join convention) and its model
// binding.
const personasJSON = `{
  "personas": [
    {"persona": "model-coding", "capabilities": ["llm.coding"],
     "model": "model-coding", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3},
    {"persona": "model-chat", "capabilities": ["llm.chat"],
     "model": "model-chat", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3},
    {"persona": "bg.bg", "capabilities": ["llm.chat"],
     "model": "model-chat", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 5}
  ]
}`
