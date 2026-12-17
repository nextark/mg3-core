package config

// The Device-A launcher/sampler registry's NAME SET (INV-system-5's identity keys
// at the config layer, INV-config-5): config/launchers.json's registered
// profile names, read as OPAQUE IDENTITY KEYS only. The argv knobs and the
// neutral-sampler load rules keep their ONE named reader in host supervision
// (ParseLaunchers) and are deliberately never re-read here — this file reads
// entry NAMES, which are identity data (the same discipline as the registry
// files' entry keys), not fields with readers (INV-config-6).
//
// The names are the wake route's launcher-profile vocabulary
// (core/control/gateway launcherProfileFor / handleWake: the deployed
// caller's exit condition checks launcher profile names verbatim) — opaque
// registered `named_model` identities, compared exactly, never interpreted
// (INV-config-5: no model or launcher identity is compiled into Go; tuning
// the set is a config edit, never a recompile).
//
// File contract: one JSON object whose keys are registered profile names;
// `_`-prefixed keys are registry metadata (metadata.go) and `version` is the
// reserved schema key of the launcher registry's own grammar
// (host supervision) — both are skipped here. An ABSENT file registers no
// vocabulary (the wake route then never names a profile: fail closed, never
// invented). A PRESENT file must name at least one entry (the
// explicitly-empty-is-broken-config rule, INV-config-12's precedent); a
// duplicate key at any depth fails naming the key (the encoding/json last-win
// hole closed by rejectDuplicateKeysIn).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// launcherVersionKey is the launcher registry's one reserved non-metadata
// top-level key (host supervision's grammar, ParseLaunchers).
const launcherVersionKey = "version"

// LauncherProfileNames is the one reader of the registered launcher profile
// name set (INV-config-5 / INV-system-5's wake vocabulary): sorted for
// deterministic enumeration; empty when no launcher registry is loaded.
func (r *Registry) LauncherProfileNames() []string {
	return append([]string(nil), r.launcherNames...)
}

// loadLauncherNames reads the launcher registry's name set (the file contract
// above). It is Load's one call into this registry; the argv knobs stay
// host supervision's (ParseLaunchers).
func (r *Registry) loadLauncherNames(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "launchers.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil // absent = no launcher vocabulary registered
		}
		return newConfigError("launchers.json", fmt.Sprintf("cannot read: %v", err))
	}
	names, err := parseLauncherNames(raw)
	if err != nil {
		return err
	}
	r.launcherNames = names
	return nil
}

// parseLauncherNames reads the registry's opaque entry names (closed name
// grammar: metadata and the reserved version key are not entries).
func parseLauncherNames(raw []byte) ([]string, error) {
	const field = "launchers.json"
	if err := rejectDuplicateJSONKeys(field, raw); err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, newConfigError(field, fmt.Sprintf("must be a JSON object: %v", err))
	}
	names := make([]string, 0, len(top))
	for name := range top {
		if isMetadataKey(name) || name == launcherVersionKey {
			continue // registry metadata / reserved schema key, not an entry
		}
		if name == "" {
			return nil, newConfigError(field, "profile names must not be empty")
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, newConfigError(field,
			"must name at least one launcher entry when declared (or be absent)")
	}
	sort.Strings(names)
	return names, nil
}
