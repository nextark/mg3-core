package device

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam
	"github.com/nextark/mg3-core/installer/devices/remote"   // parent pack
)

// Status reports the device's positively-verified physical identity
// (the ported semantics): the managed unit's exact identity (fragment
// path, no drop-ins), the strict selection, the loopback /props and /slots
// identity (model path, context, one slot), and the process argv owning both
// the model artifact and the profile's pinned binary. Anything that differs
// refuses with the exact reason — a status is evidence, not a label.
func (c *Controller) Status(ctx context.Context) (seam.Status, error) {
	_ = ctx
	raw, err := c.Sys.Show(c.Cfg.Unit, "ActiveState", "SubState", "MainPID", "FragmentPath", "DropInPaths")
	if err != nil {
		return seam.Status{}, fmt.Errorf("remote managed service query failed: %w", err)
	}
	if raw["FragmentPath"] != c.Cfg.UnitPath || raw["DropInPaths"] != "" {
		return seam.Status{}, fmt.Errorf("unexpected remote managed service identity")
	}
	profile, err := c.Selected()
	if err != nil {
		return seam.Status{}, err
	}
	if raw["ActiveState"] == "inactive" && raw["MainPID"] == "0" {
		open, err := c.Meta.PortOpen()
		if err != nil {
			return seam.Status{}, fmt.Errorf("remote listener probe failed: %w", err)
		}
		if open {
			return seam.Status{}, fmt.Errorf("unowned model listener remains open")
		}
		return seam.Status{State: "stopped", Profile: profile, Busy: false, PID: 0}, nil
	}
	if raw["ActiveState"] != "active" || raw["SubState"] != "running" {
		return seam.Status{}, fmt.Errorf("remote managed service is not ready")
	}
	props, err := c.Meta.Get("/props")
	if err != nil {
		return seam.Status{}, fmt.Errorf("metadata /props: %w", err)
	}
	profiles, err := c.Profiles()
	if err != nil {
		return seam.Status{}, err
	}
	definition, ok := profiles[profile]
	if !ok {
		return seam.Status{}, fmt.Errorf("invalid fixed selection: profile %q is not registered", profile)
	}
	// Backend-aware identity: a pithos profile has NO /slots endpoint (404);
	// its identity is /props alone (model_alias == the --alias we pass, n_ctx,
	// total_slots, is_busy). An absent/llama-server profile keeps today's
	// /props + /slots comparison unchanged. The argv-ownership check below is
	// backend-agnostic and stays for both.
	var slots json.RawMessage
	pithos := definition.Backend != nil && definition.Backend.Engine == remote.EnginePithos
	if !pithos {
		slots, err = c.Meta.Get("/slots")
		if err != nil {
			return seam.Status{}, fmt.Errorf("metadata /slots: %w", err)
		}
	}
	pid, err := strconv.Atoi(raw["MainPID"])
	if err != nil || pid <= 0 {
		return seam.Status{}, fmt.Errorf("remote managed service has no positive main pid")
	}
	command, err := c.Proc.Cmdline(pid)
	if err != nil {
		return seam.Status{}, fmt.Errorf("remote process identity unreadable: %w", err)
	}
	binary, err := c.binaryFor(profile, definition)
	if err != nil {
		return seam.Status{}, err
	}
	if !containsArg(command, definition.Model) || !containsArg(command, binary.Path) {
		return seam.Status{}, fmt.Errorf("remote process does not own the pinned model and binary")
	}
	var busy bool
	var taskID *int
	if pithos {
		busy, err = checkPithosIdentity(props, definition)
		if err != nil {
			return seam.Status{}, err
		}
	} else {
		busy, taskID, err = checkIdentity(props, slots, definition)
		if err != nil {
			return seam.Status{}, err
		}
	}
	return seam.Status{
		State:         "ready",
		Profile:       profile,
		Model:         definition.Model,
		ContextTokens: definition.ContextTokens,
		Busy:          busy,
		PID:           pid,
		TaskID:        taskID,
	}, nil
}

// checkIdentity is the typed port of the /props + /slots identity comparison
// (the ported semantics): model_path equals the profile model, n_ctx
// equals the profile context, exactly one slot whose is_processing is a
// boolean. The pinned binary check is the port's addition and lives in
// the argv comparison above.
func checkIdentity(propsRaw, slotsRaw json.RawMessage, def remote.Profile) (busy bool, taskID *int, err error) {
	var props map[string]any
	if err := decodeNumber(propsRaw, &props); err != nil {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: %w", err)
	}
	if props["model_path"] != def.Model {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: model_path %v", props["model_path"])
	}
	settings, ok := props["default_generation_settings"].(map[string]any)
	if !ok {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: no default_generation_settings")
	}
	if !numberIs(settings["n_ctx"], def.ContextTokens) {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: n_ctx %v want %d", settings["n_ctx"], def.ContextTokens)
	}
	if !numberIs(props["total_slots"], 1) {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: total_slots %v", props["total_slots"])
	}
	var slots []any
	if err := decodeNumber(slotsRaw, &slots); err != nil {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: %w", err)
	}
	if len(slots) != 1 {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: %d slots", len(slots))
	}
	slot, ok := slots[0].(map[string]any)
	if !ok {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: slot is not an object")
	}
	isProcessing, ok := slot["is_processing"].(bool)
	if !ok {
		return false, nil, fmt.Errorf("physical model, context or slot identity differs: is_processing %v", slot["is_processing"])
	}
	var id *int
	if v, ok := slot["id_task"]; ok && v != nil {
		if n, ok := asInt(v); ok {
			id = &n
		}
	}
	return isProcessing, id, nil
}

// checkPithosIdentity is the pithos /props identity (rev-pinned /props
// contract): model_alias equals the profile's pinned MODEL PATH (the --alias
// ServeArgv passes — pithos advertises the alias as its /v1/models id and its
// /props.model_alias, and the gateway's profiled-slot probe identity is the
// model path, so the alias IS the model path), n_ctx equals the profile
// context, total_slots is 1, and busy is /props.is_busy (a boolean; the
// single-slot server serializes requests). Pithos has NO /slots endpoint and
// no task id — taskID stays nil.
func checkPithosIdentity(propsRaw json.RawMessage, def remote.Profile) (bool, error) {
	var props map[string]any
	if err := decodeNumber(propsRaw, &props); err != nil {
		return false, fmt.Errorf("physical model, context or slot identity differs: %w", err)
	}
	if props["model_alias"] != def.Model {
		return false, fmt.Errorf("physical model, context or slot identity differs: model_alias %v want %q", props["model_alias"], def.Model)
	}
	settings, ok := props["default_generation_settings"].(map[string]any)
	if !ok {
		return false, fmt.Errorf("physical model, context or slot identity differs: no default_generation_settings")
	}
	if !numberIs(settings["n_ctx"], def.ContextTokens) {
		return false, fmt.Errorf("physical model, context or slot identity differs: n_ctx %v want %d", settings["n_ctx"], def.ContextTokens)
	}
	if !numberIs(props["total_slots"], 1) {
		return false, fmt.Errorf("physical model, context or slot identity differs: total_slots %v", props["total_slots"])
	}
	busy, ok := props["is_busy"].(bool)
	if !ok {
		return false, fmt.Errorf("physical model, context or slot identity differs: is_busy %v", props["is_busy"])
	}
	return busy, nil
}

// WaitReady polls until the service is positively ready and idle
// (the ported semantics): a failed unit aborts immediately; a startup
// that never becomes positively ready fails with the last observed error.
func (c *Controller) WaitReady(ctx context.Context) (seam.Status, error) {
	deadline := time.Now().Add(c.Cfg.ReadyTimeout)
	last := "startup not observed"
	for time.Now().Before(deadline) {
		state, err := c.Sys.ShowValue(c.Cfg.Unit, "ActiveState")
		if err != nil {
			return seam.Status{}, fmt.Errorf("remote managed service query failed: %w", err)
		}
		if state == "failed" {
			return seam.Status{}, fmt.Errorf("remote model startup failed")
		}
		status, err := c.Status(ctx)
		if err != nil {
			last = err.Error()
		} else if status.State == "ready" && !status.Busy {
			return status, nil
		} else {
			last = "service is not positively ready"
		}
		c.sleep(c.Cfg.PollInterval)
	}
	return seam.Status{}, fmt.Errorf("remote model did not become positively ready: %s", last)
}

// VerifyProfileArtifacts re-checks every registered artifact digest of one
// profile (registration checking at the device, the device pack's reviewed install transaction
// semantics). A mismatch refuses BY NAME.
func (c *Controller) VerifyProfileArtifacts(name string) error {
	profiles, err := c.Profiles()
	if err != nil {
		return err
	}
	def, ok := profiles[name]
	if !ok {
		return fmt.Errorf("profile %q is not registered", name)
	}
	return remote.VerifyProfileArtifacts(name, def, remote.VerifyWholeFile)
}

func containsArg(command []string, want string) bool {
	for _, arg := range command {
		if arg == want {
			return true
		}
	}
	return false
}

func decodeNumber(raw []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	return dec.Decode(v)
}

// numberIs reports whether v is the JSON integer n (the Python type(...) is
// int comparisons).
func numberIs(v any, n int) bool {
	got, ok := asInt(v)
	return ok && got == n
}

func asInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(num.String())
	if err != nil {
		return 0, false
	}
	return i, true
}
