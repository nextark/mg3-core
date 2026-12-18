package device

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The switch transaction: atomic selection, KV save/restore receipts,
// rollback under failure injection. Every injected failure must reach the
// intended phase (its marker appears in the outcome) and leave the device on
// the previous selection with the previous activity restored.

func TestTransitionRefusesBusy(t *testing.T) {
	f := newFixture(t)
	f.meta.slots[0].(map[string]any)["is_processing"] = true
	_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err == nil || !strings.Contains(err.Error(), "device is busy; refusing model transition") {
		t.Fatalf("busy transition not refused: %v", err)
	}
	for _, call := range f.sys.calls {
		if call == "Stop" || call == "Start" {
			t.Fatalf("busy refusal mutated the service: %v", f.sys.calls)
		}
	}
	if f.selection() != "alpha" {
		t.Fatalf("busy refusal changed the selection")
	}
}

func TestTransitionRejectsUnknownProfile(t *testing.T) {
	f := newFixture(t)
	for _, action := range []Action{
		{Kind: ActSelect, Profile: "nope"},
		{Kind: ActSelect, Profile: "alpha; reboot"},
	} {
		_, err := f.c.Transition(context.Background(), action)
		if err == nil {
			t.Fatalf("unknown profile %q accepted", action.Profile)
		}
		if !strings.Contains(err.Error(), "not registered") && !strings.Contains(err.Error(), "identity shape") {
			t.Fatalf("unknown profile refused for the wrong reason: %v", err)
		}
	}
	if f.selection() != "alpha" {
		t.Fatalf("refused select changed the selection")
	}
}

func TestTransitionSelectIsIdempotentOnCurrentProfile(t *testing.T) {
	f := newFixture(t)
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "alpha"})
	if err != nil {
		t.Fatalf("idempotent select refused: %v", err)
	}
	if result.Status.State != "ready" || len(f.meta.saveCalls) != 0 {
		t.Fatalf("idempotent select did work: %+v saves=%v", result, f.meta.saveCalls)
	}
}

// TestTransitionSaveReceiptShape: receipt validation is consumed-fields
// strict (the real llama.cpp shape's siblings are TOLERATED — its own test
// below) but a body that does not carry the consumed field correctly refuses
// the transition BEFORE the service is stopped: not an object, n_saved
// missing, wrong type, non-integer, or negative.
func TestTransitionSaveReceiptShape(t *testing.T) {
	for _, raw := range []string{
		`[]`,
		`null`,
		`{"id_slot": 0, "filename": "alpha.slot", "n_written": 1, "timings": {"save_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "alpha.slot", "n_saved": "many", "n_written": 1, "timings": {"save_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "alpha.slot", "n_saved": 1.5, "n_written": 1, "timings": {"save_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "alpha.slot", "n_saved": -1, "n_written": 1, "timings": {"save_ms": 1.0}}`,
	} {
		f := newFixture(t)
		f.meta.saveQueue = [][]byte{[]byte(raw)}
		_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
		if err == nil || !strings.Contains(err.Error(), "active KV save did not produce a valid receipt") {
			t.Fatalf("malformed save receipt %s not refused: %v", raw, err)
		}
		if len(f.meta.saveCalls) != 1 {
			t.Fatalf("failure did not reach the save phase: %v", f.meta.saveCalls)
		}
		if containsCall(f.sys.calls, "Stop") {
			t.Fatalf("service stopped despite the receipt refusal: %v", f.sys.calls)
		}
		if f.selection() != "alpha" {
			t.Fatalf("receipt refusal changed the selection")
		}
	}
}

// TestTransitionAcceptsRealLlamaCppReceiptShape: the EXACT response the
// deployed llama-server sends (tools/server README "POST
// /slots/{id_slot}?action=save|restore" response format; server-task.cpp
// server_task_result_slot_save_load::to_json) is a valid receipt — its
// siblings (id_slot, filename, n_written|n_read, timings) are tolerated
// because that schema is llama.cpp's, not ours.
func TestTransitionAcceptsRealLlamaCppReceiptShape(t *testing.T) {
	f := newFixture(t)
	slot := filepath.Join(f.cfg.KVDir, "beta.slot")
	if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sys.afterStart = f.syncIdentity
	f.meta.saveQueue = [][]byte{realSaveReceipt("alpha.slot", 2)}
	f.meta.restQueue = [][]byte{realRestoreReceipt("beta.slot", 2)}
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err != nil {
		t.Fatalf("the real llama.cpp receipt shape was refused: %v", err)
	}
	if result.KVSave == nil || result.KVSave.NSaved != 2 || result.KVSave.Filename != "alpha.slot" {
		t.Fatalf("save receipt not consumed from the real shape: %+v", result.KVSave)
	}
	if result.KVRestore == nil || result.KVRestore.NRestored != 2 {
		t.Fatalf("restore receipt not consumed from the real shape: %+v", result.KVRestore)
	}
}

// TestTransitionReceiptForwardTolerance: a FUTURE llama.cpp adding sibling
// fields must not fail a receipt — the decode consumes n_saved/n_restored
// only (forward-tolerance proof).
func TestTransitionReceiptForwardTolerance(t *testing.T) {
	f := newFixture(t)
	slot := filepath.Join(f.cfg.KVDir, "beta.slot")
	if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sys.afterStart = f.syncIdentity
	f.meta.saveQueue = [][]byte{[]byte(
		`{"id_slot": 0, "filename": "alpha.slot", "n_saved": 3, "n_written": 14309796,` +
			` "timings": {"save_ms": 49.865}, "future_field": {"nested": true}, "n_saved_v2": 3}`)}
	f.meta.restQueue = [][]byte{[]byte(
		`{"id_slot": 0, "filename": "beta.slot", "n_restored": 3, "n_read": 14309796,` +
			` "timings": {"restore_ms": 42.937}, "future_field": {"nested": true}}`)}
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err != nil {
		t.Fatalf("future sibling fields broke the receipt decode: %v", err)
	}
	if result.KVSave == nil || result.KVSave.NSaved != 3 || result.KVRestore == nil || result.KVRestore.NRestored != 3 {
		t.Fatalf("future-tolerant decode lost the consumed fields: %+v", result)
	}
}

// TestTransitionRestoreReceiptShape: the restore side of the same contract —
// not an object, n_restored missing or mistyped, or a zero/negative restore
// ("saved KV did not restore") all refuse AFTER the switch started and roll
// back.
func TestTransitionRestoreReceiptShape(t *testing.T) {
	for _, raw := range []string{
		`[]`,
		`{"id_slot": 0, "filename": "beta.slot", "n_read": 1, "timings": {"restore_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "beta.slot", "n_restored": "many", "n_read": 1, "timings": {"restore_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "beta.slot", "n_restored": 1.5, "n_read": 1, "timings": {"restore_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "beta.slot", "n_restored": 0, "n_read": 1, "timings": {"restore_ms": 1.0}}`,
		`{"id_slot": 0, "filename": "beta.slot", "n_restored": -2, "n_read": 1, "timings": {"restore_ms": 1.0}}`,
	} {
		f := newFixture(t)
		slot := filepath.Join(f.cfg.KVDir, "beta.slot")
		if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.sys.afterStart = f.syncIdentity
		f.meta.restQueue = [][]byte{[]byte(raw)}
		_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
		if err == nil || !strings.Contains(err.Error(), "saved KV did not restore") {
			t.Fatalf("malformed restore receipt %s not refused: %v", raw, err)
		}
		if !strings.Contains(err.Error(), "previous selection restored") {
			t.Fatalf("restore refusal did not roll back: %v", err)
		}
	}
}

func TestTransitionZeroSaveRemovesSlotFile(t *testing.T) {
	f := newFixture(t)
	slot := filepath.Join(f.cfg.KVDir, "alpha.slot")
	if err := os.WriteFile(slot, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.meta.saveQueue = [][]byte{realSaveReceipt("alpha.slot", 0)}
	f.sys.afterStart = f.syncIdentity
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err != nil {
		t.Fatalf("switch refused: %v", err)
	}
	if result.KVSave == nil || result.KVSave.NSaved != 0 {
		t.Fatalf("save receipt lost: %+v", result)
	}
	if _, err := os.Stat(slot); !os.IsNotExist(err) {
		t.Fatalf("zero-save left the stale slot file")
	}
}

// TestTransitionSwitchWithKVRestore: the happy path returns both typed
// receipts and lands on the new profile's verified identity.
func TestTransitionSwitchWithKVRestore(t *testing.T) {
	f := newFixture(t)
	slot := filepath.Join(f.cfg.KVDir, "beta.slot")
	if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sys.afterStart = f.syncIdentity
	f.meta.restQueue = [][]byte{realRestoreReceipt("beta.slot", 4)}
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err != nil {
		t.Fatalf("switch refused: %v", err)
	}
	if f.selection() != "beta" {
		t.Fatalf("selection not switched: %s", f.selection())
	}
	if result.KVSave == nil || result.KVSave.Filename != "alpha.slot" {
		t.Fatalf("save receipt wrong: %+v", result.KVSave)
	}
	if result.KVRestore == nil || result.KVRestore.NRestored != 4 || result.KVRestore.Filename != "beta.slot" {
		t.Fatalf("restore receipt wrong: %+v", result.KVRestore)
	}
	if result.Status.Model != f.modelL || result.Status.ContextTokens != fixtureContextL {
		t.Fatalf("status is not the new physical identity: %+v", result.Status)
	}
	if !f.sys.active {
		t.Fatalf("service not active after switch")
	}
}

// TestTransitionRollbackReachesIntendedPhase: failures after the selection
// write roll the previous selection and activity back; each error names the
// phase that failed (marker in the outcome), not a generic fault.
func TestTransitionRollbackReachesIntendedPhase(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		f := newFixture(t)
		f.sys.failAt = "Start" // one-shot: the rollback restart succeeds
		_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
		assertRolledBack(t, f, err, "inject-Start")
	})
	t.Run("readiness", func(t *testing.T) {
		f := newFixture(t)
		// The endpoint identity never flips: readiness times out on the new
		// profile and the rollback restores the identity that does verify.
		_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
		assertRolledBack(t, f, err, "remote model did not become positively ready")
	})
	t.Run("restore", func(t *testing.T) {
		f := newFixture(t)
		slot := filepath.Join(f.cfg.KVDir, "beta.slot")
		if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.sys.afterStart = f.syncIdentity
		f.meta.restQueue = [][]byte{realRestoreReceipt("beta.slot", 0)}
		_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
		assertRolledBack(t, f, err, "saved KV did not restore")
	})
}

// TestTransitionRollbackFailureIsLoud: when the rollback cannot restore the
// previous activity, both failures are reported and nothing is claimed
// restored.
func TestTransitionRollbackFailureIsLoud(t *testing.T) {
	f := newFixture(t)
	f.sys.failAt = "Start"
	f.sys.always = true // rollback restart fails too
	_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err == nil {
		t.Fatalf("unrollbackable switch not observed")
	}
	if !strings.Contains(err.Error(), "inject-Start") || !strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("combined failure not reported: %v", err)
	}
	if strings.Contains(err.Error(), "previous selection restored") {
		t.Fatalf("restoration claimed despite rollback failure: %v", err)
	}
	if f.selection() != "alpha" {
		t.Fatalf("selection left on the failed profile")
	}
}

// TestTransitionStopAndRestart: stop keeps the selection, carries the save
// receipt, and a later start restores the slot receipt.
func TestTransitionStopAndRestart(t *testing.T) {
	f := newFixture(t)
	result, err := f.c.Transition(context.Background(), Action{Kind: ActStop})
	if err != nil {
		t.Fatalf("stop refused: %v", err)
	}
	if result.Status.State != "stopped" || result.KVSave == nil {
		t.Fatalf("stop result wrong: %+v", result)
	}
	if f.selection() != "alpha" {
		t.Fatalf("stop changed the selection")
	}
	// Restart from stopped: no save phase, the slot file restores.
	slot := filepath.Join(f.cfg.KVDir, "alpha.slot")
	if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.meta.restQueue = [][]byte{realRestoreReceipt("alpha.slot", 2)}
	f.sys.afterStart = f.syncIdentity
	result, err = f.c.Transition(context.Background(), Action{Kind: ActStart})
	if err != nil {
		t.Fatalf("start refused: %v", err)
	}
	if result.Status.State != "ready" || result.KVSave != nil {
		t.Fatalf("start-from-stopped result wrong: %+v", result)
	}
	if result.KVRestore == nil || result.KVRestore.NRestored != 2 {
		t.Fatalf("restart lost the restore receipt: %+v", result.KVRestore)
	}
}

func assertRolledBack(t *testing.T, f *fixture, err error, marker string) {
	t.Helper()
	if err == nil {
		t.Fatalf("injected failure not observed")
	}
	if !strings.Contains(err.Error(), marker) {
		t.Fatalf("failure did not reach the intended phase (%s): %v", marker, err)
	}
	if !strings.Contains(err.Error(), "remote transition failed; previous selection restored") {
		t.Fatalf("rollback not reported: %v", err)
	}
	if f.selection() != "alpha" {
		t.Fatalf("rollback left selection %s", f.selection())
	}
	if !f.sys.active {
		t.Fatalf("rollback did not restore the previous activity")
	}
	if got := f.sys.calls; len(got) == 0 {
		t.Fatalf("no service calls recorded")
	}
}

// selectCuriosity moves the fixture onto the pithos profile (the active
// profile for the pithos-side transition tests) with the pithos endpoint
// identity in place.
func selectCuriosity(t *testing.T, f *fixture) {
	t.Helper()
	if err := f.c.WriteSelection("pithos-a"); err != nil {
		t.Fatal(err)
	}
	f.switchIdentity("pithos-a")
}

// TestTransitionPithosActiveSkipsSave: a pithos ACTIVE profile has no KV
// slot API — the save is skipped (no POST, no receipt), a stale slot file is
// removed (NSaved=0 semantics), and the switch proceeds.
func TestTransitionPithosActiveSkipsSave(t *testing.T) {
	f := newFixture(t)
	selectCuriosity(t, f)
	stale := filepath.Join(f.cfg.KVDir, "pithos-a.slot")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sys.afterStart = f.syncIdentity
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err != nil {
		t.Fatalf("pithos-active switch refused: %v", err)
	}
	if len(f.meta.saveCalls) != 0 {
		t.Fatalf("pithos active profile was saved through the slot API: %v", f.meta.saveCalls)
	}
	if result.KVSave != nil {
		t.Fatalf("pithos active profile produced a save receipt: %+v", result.KVSave)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("pithos-active switch left the stale slot file")
	}
	if f.selection() != "beta" || !f.sys.active {
		t.Fatalf("switch did not land: sel=%s active=%v", f.selection(), f.sys.active)
	}
}

// TestTransitionPithosTargetSkipsRestore: a pithos TARGET never restores —
// even with a slot file present for it (the file is not consumed).
func TestTransitionPithosTargetSkipsRestore(t *testing.T) {
	f := newFixture(t)
	slot := filepath.Join(f.cfg.KVDir, "pithos-a.slot")
	if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sys.afterStart = f.syncIdentity
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "pithos-a"})
	if err != nil {
		t.Fatalf("switch to pithos target refused: %v", err)
	}
	if len(f.meta.restCalls) != 0 {
		t.Fatalf("pithos target was restored through the slot API: %v", f.meta.restCalls)
	}
	if result.KVRestore != nil {
		t.Fatalf("pithos target produced a restore receipt: %+v", result.KVRestore)
	}
	if _, err := os.Stat(slot); err != nil {
		t.Fatalf("pithos target consumed its stale slot file: %v", err)
	}
	if f.selection() != "pithos-a" || !f.sys.active {
		t.Fatalf("switch did not land: sel=%s active=%v", f.selection(), f.sys.active)
	}
}

// TestTransitionDoryToPithosToDory: the full round trip the operator directive
// needs — save on the llama active (alpha/alpha), no save on the pithos active,
// no restore on the pithos target, restore on the alpha target.
func TestTransitionDoryToPithosToDory(t *testing.T) {
	f := newFixture(t)
	f.sys.afterStart = f.syncIdentity
	// alpha(alpha) → pithos-a: alpha's KV saves; pithos-a never restores.
	result, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "pithos-a"})
	if err != nil {
		t.Fatalf("alpha→pithos switch refused: %v", err)
	}
	if len(f.meta.saveCalls) != 1 || f.meta.saveCalls[0] != "alpha.slot" {
		t.Fatalf("alpha KV save lost: %v", f.meta.saveCalls)
	}
	if result.KVSave == nil || result.KVSave.Filename != "alpha.slot" {
		t.Fatalf("alpha save receipt wrong: %+v", result.KVSave)
	}
	if len(f.meta.restCalls) != 0 || result.KVRestore != nil {
		t.Fatalf("pithos target restored: %v %+v", f.meta.restCalls, result.KVRestore)
	}
	if result.Status.Profile != "pithos-a" || result.Status.State != "ready" {
		t.Fatalf("status is not the pithos identity: %+v", result.Status)
	}
	// pithos-a → alpha(alpha): no save (pithos active), alpha target restores
	// from the file the first leg saved... the first leg saved alpha.slot into
	// the KV dir via the receipt; write the slot file the restore expects.
	slot := filepath.Join(f.cfg.KVDir, "alpha.slot")
	if err := os.WriteFile(slot, []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.meta.restQueue = [][]byte{realRestoreReceipt("alpha.slot", 5)}
	result, err = f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "alpha"})
	if err != nil {
		t.Fatalf("pithos→alpha switch refused: %v", err)
	}
	if len(f.meta.saveCalls) != 1 { // still only the first leg's save
		t.Fatalf("pithos active profile was saved: %v", f.meta.saveCalls)
	}
	if result.KVSave != nil {
		t.Fatalf("pithos active produced a save receipt on the way back: %+v", result.KVSave)
	}
	if result.KVRestore == nil || result.KVRestore.NRestored != 5 || result.KVRestore.Filename != "alpha.slot" {
		t.Fatalf("alpha target restore lost: %+v", result.KVRestore)
	}
	if result.Status.Profile != "alpha" || result.Status.Model != f.modelQ {
		t.Fatalf("status is not the alpha identity: %+v", result.Status)
	}
}

// TestTransitionPithosActiveSaveRefusalIsSkippedNotRaised: the save-receipt
// discipline (refuse BEFORE stopping) applies to KV-capable profiles only —
// a pithos active profile with a poisoned save queue still transitions.
func TestTransitionPithosActiveSaveRefusalIsSkippedNotRaised(t *testing.T) {
	f := newFixture(t)
	selectCuriosity(t, f)
	f.meta.saveQueue = [][]byte{[]byte(`{"n_saved": "many"}`)} // would refuse a llama save
	f.sys.afterStart = f.syncIdentity
	if _, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"}); err != nil {
		t.Fatalf("pithos active refused on a poisoned save queue: %v", err)
	}
	if len(f.meta.saveCalls) != 0 {
		t.Fatalf("pithos active reached the save API: %v", f.meta.saveCalls)
	}
}

// TestTransitionRollbackKeepsKVShape: the rollback path is backend-agnostic —
// a pithos→llama switch that fails readiness rolls back to the pithos profile
// with the pithos identity verified (no KV save on the rollback restart).
func TestTransitionRollbackKeepsKVShape(t *testing.T) {
	f := newFixture(t)
	selectCuriosity(t, f)
	// The endpoint identity never flips: readiness times out on the new
	// profile and the rollback restores the identity that does verify.
	_, err := f.c.Transition(context.Background(), Action{Kind: ActSelect, Profile: "beta"})
	if err == nil {
		t.Fatal("injected failure not observed")
	}
	if !strings.Contains(err.Error(), "remote model did not become positively ready") {
		t.Fatalf("failure did not reach readiness: %v", err)
	}
	if !strings.Contains(err.Error(), "previous selection restored") {
		t.Fatalf("rollback not reported: %v", err)
	}
	if f.selection() != "pithos-a" {
		t.Fatalf("rollback left selection %s", f.selection())
	}
	if !f.sys.active {
		t.Fatalf("rollback did not restore the previous activity")
	}
	if len(f.meta.saveCalls) != 0 {
		t.Fatalf("rollback saved the pithos profile: %v", f.meta.saveCalls)
	}
}

func containsCall(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}
