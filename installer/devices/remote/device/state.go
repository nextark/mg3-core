package device

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// Device-owned state: profiles.json (the registered set, root-written) and
// selected.json ({"profile": <name>} strictly — the device pack's reviewed runtime).
// Selection is only ever replaced atomically by this controller.

// Profiles loads and strict-validates the device's profiles.json.
func (c *Controller) Profiles() (remote.Profiles, error) {
	raw, err := os.ReadFile(filepath.Join(c.Cfg.Root, "profiles.json"))
	if err != nil {
		return nil, fmt.Errorf("device profiles: %w", err)
	}
	return remote.ParseProfiles(raw)
}

// Selected reads the current selection. The body must be exactly
// {"profile": <registered name>} — an unknown field, a differently-spelled
// key or an unregistered name is an invalid selection, never a default
// (the device pack's reviewed runtime's set(value) != {"profile"} check is an exact
// key check; Go's case-insensitive JSON matching must not weaken it).
func (c *Controller) Selected() (string, error) {
	raw, err := os.ReadFile(c.Cfg.SelectionPath)
	if err != nil {
		return "", fmt.Errorf("device selection: %w", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return "", fmt.Errorf("invalid fixed selection: %w", err)
	}
	value, ok := top["profile"]
	if !ok || len(top) != 1 {
		return "", fmt.Errorf("invalid fixed selection: body is not exactly {\"profile\": …}")
	}
	var name string
	if err := json.Unmarshal(value, &name); err != nil || name == "" {
		return "", fmt.Errorf("invalid fixed selection: body is not exactly {\"profile\": …}")
	}
	profiles, err := c.Profiles()
	if err != nil {
		return "", err
	}
	if _, ok := profiles[name]; !ok {
		return "", fmt.Errorf("invalid fixed selection: profile %q is not registered", name)
	}
	return name, nil
}

// WriteSelection replaces the selection atomically (the ported semantics):
// stage in the same directory, fsync, rename over, fsync the directory. A
// crash between any two steps leaves either the old or the new selection —
// never a partial one.
func (c *Controller) WriteSelection(profile string) error {
	profiles, err := c.Profiles()
	if err != nil {
		return err
	}
	if _, ok := profiles[profile]; !ok {
		return fmt.Errorf("invalid fixed selection: profile %q is not registered", profile)
	}
	body := []byte(`{"profile": ` + quoteName(profile) + `}` + "\n")
	return remote.WriteAtomic(c.Cfg.SelectionPath, body, nil)
}

// quoteName quotes a profile name as a JSON string. Names are restricted
// (ProfileNameRE) so the quoting cannot be abused; it is quoted regardless.
func quoteName(name string) string {
	raw, _ := json.Marshal(name)
	return string(raw)
}
