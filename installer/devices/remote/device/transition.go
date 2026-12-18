package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam
)

// Transition is the typed port of transition(action)
// (the ported semantics): refuse when busy; idempotent no-op when the
// desired profile is already positively ready; KV slot save receipt before
// any stop (ONLY for a KV-capable active profile — a pithos profile has no
// /slots API, so its save is skipped with NSaved=0 semantics); stop → atomic
// selection write → start → positive readiness → KV restore receipt (ONLY
// when the target has a slot file AND a KV slot API); full rollback of a
// failed switch (previous selection and previous activity restored), and a
// rollback failure is reported together with the original failure.
func (c *Controller) Transition(ctx context.Context, action Action) (Result, error) {
	before, err := c.Status(ctx)
	if err != nil {
		return Result{}, err
	}
	if before.Busy {
		return Result{}, errBusy
	}
	desired := before.Profile
	if action.Kind == ActSelect {
		desired = action.Profile
		profiles, err := c.Profiles()
		if err != nil {
			return Result{}, err
		}
		definition, ok := profiles[desired]
		if !ok {
			return Result{}, fmt.Errorf("invalid fixed selection: profile %q is not registered", desired)
		}
		// The target's KV capability decides the restore half of the
		// transaction (a pithos target never restores).
		targetKV := definition.KVSlotCapable()
		if before.State == "ready" && desired == before.Profile {
			return Result{Status: before}, nil
		}
		return c.transition(ctx, action, before, desired, targetKV)
	}
	if action.Kind != ActStop && before.State == "ready" && desired == before.Profile {
		return Result{Status: before}, nil
	}
	return c.transition(ctx, action, before, desired, true)
}

// transition is the transaction body: the pre-stop KV save (capability-
// conditional), the mutating switch, and the post-switch status/rollback.
func (c *Controller) transition(ctx context.Context, action Action, before seam.Status, desired string, targetKV bool) (Result, error) {
	var save *seam.SaveReceipt
	if before.State == "ready" {
		// This saves the active slot in tmpfs. Native RAM prompt-cache
		// entries remain process-local; they are not claimed preserved
		// across restart (the ported semantics). A pithos active
		// profile has no KV slot API: the save is skipped with the same
		// NSaved=0 semantics (no receipt; any stale slot file removed).
		receipt, err := c.saveActiveKV(ctx, before.Profile)
		if err != nil {
			return Result{}, err
		}
		save = receipt
		if err := c.Sys.Stop(c.Cfg.Unit); err != nil {
			return Result{}, fmt.Errorf("remote transition failed: stop after KV save: %w", err)
		}
	}
	if action.Kind == ActStop {
		after, err := c.Status(ctx)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: after, KVSave: save}, nil
	}

	restored, err := c.switchTo(ctx, desired, targetKV)
	if err != nil {
		if rerr := c.undoSwitch(ctx, before); rerr != nil {
			return Result{}, fmt.Errorf("remote transition failed: %v; rollback failed: %w", err, rerr)
		}
		return Result{}, fmt.Errorf("remote transition failed; previous selection restored: %w", err)
	}
	after, err := c.Status(ctx)
	if err != nil {
		if rerr := c.undoSwitch(ctx, before); rerr != nil {
			return Result{}, fmt.Errorf("remote transition failed: %v; rollback failed: %w", err, rerr)
		}
		return Result{}, fmt.Errorf("remote transition failed; previous selection restored: %w", err)
	}
	return Result{Status: after, KVSave: save, KVRestore: restored}, nil
}

// saveActiveKV saves the active profile's KV slot before a stop. A KV-capable
// profile (llama-server or absent backend) saves through the slot API and
// keeps today's receipt discipline: a save that does not produce a valid
// receipt refuses the transition BEFORE the service is stopped. A pithos
// profile has no /slots API: the save is skipped, no receipt is produced
// (NSaved=0 semantics), and any stale slot file for the profile is removed —
// the same cleanup the zero-save receipt path performs.
func (c *Controller) saveActiveKV(ctx context.Context, profile string) (*seam.SaveReceipt, error) {
	profiles, err := c.Profiles()
	if err != nil {
		return nil, err
	}
	definition, ok := profiles[profile]
	if !ok {
		return nil, fmt.Errorf("invalid fixed selection: profile %q is not registered", profile)
	}
	if !definition.KVSlotCapable() {
		_ = os.Remove(c.slotPath(profile + ".slot"))
		return nil, nil
	}
	// This saves the active slot in tmpfs. Native RAM prompt-cache entries
	// remain process-local; they are not claimed preserved across restart
	// (the ported semantics).
	receipt, err := c.saveSlot(ctx, profile+".slot")
	if err != nil {
		return nil, err
	}
	if receipt.NSaved == 0 {
		_ = os.Remove(c.slotPath(profile + ".slot"))
	}
	return receipt, nil
}

// switchTo performs the mutating half of a switch: atomic selection write,
// start, positive readiness, and the KV restore receipt when the target has
// a KV slot API AND a slot file exists (the ported semantics). A
// pithos target never restores (no /slots API); a stale slot file left for a
// pithos target is not consumed.
func (c *Controller) switchTo(ctx context.Context, desired string, targetKV bool) (*seam.RestoreReceipt, error) {
	if err := c.WriteSelection(desired); err != nil {
		return nil, fmt.Errorf("selection write: %w", err)
	}
	if err := c.Sys.Start(c.Cfg.Unit); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	if _, err := c.WaitReady(ctx); err != nil {
		return nil, err
	}
	if !targetKV {
		return nil, nil
	}
	cache := c.slotPath(desired + ".slot")
	if info, err := os.Stat(cache); err == nil && info.Mode().IsRegular() {
		receipt, err := c.restoreSlot(ctx, filepath.Base(cache))
		if err != nil {
			return nil, err
		}
		return receipt, nil
	}
	return nil, nil
}

// undoSwitch restores the previous selection and the previous activity
// (the ported semantics).
func (c *Controller) undoSwitch(ctx context.Context, before seam.Status) error {
	if err := c.Sys.Stop(c.Cfg.Unit); err != nil {
		return err
	}
	if err := c.WriteSelection(before.Profile); err != nil {
		return err
	}
	if before.State == "ready" {
		if err := c.Sys.Start(c.Cfg.Unit); err != nil {
			return err
		}
		if _, err := c.WaitReady(ctx); err != nil {
			return err
		}
	}
	return nil
}

// The KV receipts come from the LLAMA-SERVER response, so the decode contract
// is dictated by llama.cpp's schema, not ours. BOUNDARY RULE (external
// response: consumed-fields-strict, unknown-siblings-tolerant): the body must
// be a JSON object and the ONE field we consume (n_saved for save,
// n_restored for restore) must be a present JSON integer — n_saved >= 0,
// n_restored > 0 (the device pack's reviewed runtime's contract) — while every
// sibling is tolerated: the real /slots/{id}?action=save|restore response is
// {id_slot, filename, n_saved|n_restored, n_written|n_read, timings} (llama.cpp
// tools/server README "POST /slots/{id_slot}?action=save|restore" response
// format and tools/server/server-task.cpp server_task_result_slot_save_load::
// to_json — true for the deployed 0.6.0-dev and the 0.8.0-dev beta builds)
// and future additions must not fail a receipt. Strictness lives at the
// boundaries WE own: request framing, the route set, profile names,
// selection state, and our own control-wire bodies (seam.StrictBody).
//
// decodeSlotCount applies exactly that rule and returns the consumed count.
func decodeSlotCount(raw []byte, field string, requirePositive bool) (int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body any
	if err := dec.Decode(&body); err != nil {
		return 0, fmt.Errorf("%s is not a JSON object: %w", field, err)
	}
	if dec.More() {
		return 0, fmt.Errorf("%s: trailing JSON after the receipt body", field)
	}
	obj, ok := body.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("%s: receipt body is not a JSON object", field)
	}
	value, ok := obj[field]
	if !ok {
		return 0, fmt.Errorf("%s is missing from the receipt", field)
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s is not a JSON integer", field)
	}
	count, err := strconv.ParseInt(number.String(), 10, 64) //1.5 / 1e3 / overflow are not integers
	if err != nil {
		return 0, fmt.Errorf("%s is not a JSON integer", field)
	}
	if count < 0 || (requirePositive && count == 0) {
		return 0, fmt.Errorf("%s is out of range: %d", field, count)
	}
	return int(count), nil
}

// saveSlot asks the model endpoint to save slot 0 and validates the receipt
// by the boundary rule above (the device pack's reviewed runtime: n_saved an
// integer >= 0). The typed receipt carries the filename we saved under.
func (c *Controller) saveSlot(ctx context.Context, filename string) (*seam.SaveReceipt, error) {
	_ = ctx
	raw, err := c.Meta.Post("/slots/0?action=save", map[string]string{"filename": filename})
	if err != nil {
		return nil, fmt.Errorf("remote transition failed: active KV save did not produce a valid receipt: %w", err)
	}
	n, err := decodeSlotCount(raw, "n_saved", false)
	if err != nil {
		return nil, fmt.Errorf("remote transition failed: active KV save did not produce a valid receipt: %s (%v)", string(raw), err)
	}
	out := seam.SaveReceipt{NSaved: n, Filename: filename}
	if _, err := seam.StrictBody(out); err != nil {
		return nil, fmt.Errorf("remote transition failed: active KV save did not produce a valid receipt: %w", err)
	}
	return &out, nil
}

// restoreSlot restores slot 0 from a saved slot file and validates the
// receipt by the boundary rule above (the device pack's reviewed runtime: a restore
// counts only with n_restored > 0).
func (c *Controller) restoreSlot(ctx context.Context, filename string) (*seam.RestoreReceipt, error) {
	_ = ctx
	raw, err := c.Meta.Post("/slots/0?action=restore", map[string]string{"filename": filename})
	if err != nil {
		return nil, fmt.Errorf("saved KV did not restore: %w", err)
	}
	n, err := decodeSlotCount(raw, "n_restored", true)
	if err != nil {
		return nil, fmt.Errorf("saved KV did not restore: %s (%v)", string(raw), err)
	}
	out := seam.RestoreReceipt{NRestored: n, Filename: filename}
	if _, err := seam.StrictBody(out); err != nil {
		return nil, fmt.Errorf("saved KV did not restore: %w", err)
	}
	return &out, nil
}

func (c *Controller) slotPath(name string) string {
	return filepath.Join(c.Cfg.KVDir, name)
}

// errBusy is reserved for callers that need errors.Is on the busy refusal.
var errBusy = errors.New("device is busy; refusing model transition")
