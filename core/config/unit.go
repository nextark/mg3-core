package config

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ManagedUnit is one local model's unit run spec (INV-config-9, CO-14: every
// local model names its `unit`, the card residents included; a model with none
// is served elsewhere, a remote slot). The model's runtime is a mg3-*
// systemd unit that mg3-execution starts and stops through the sanctioned
// appctl helper; a model never runs as a child of mg3-execution (operator
// ruling 2026-11-03). ParseManagedUnits is the one named reader (INV-config-6).
type ManagedUnit struct {
	// Name is the unit (the helper's closed mg3-*.service grammar).
	Name string
	// Host and Port are the loopback endpoint the unit serves.
	Host string
	Port int
	// APIKeyFile is the unit's own credential file ("" = no credentials).
	APIKeyFile string
	// Advertised is the exact id the unit's /v1/models serves: the readiness
	// probe's identity, which differs from the registry key.
	Advertised string
	// SessionField names the request field that carries the admitted session's
	// cache identity when the runtime requires one ("" = none).
	SessionField string
}

// Endpoint renders the endpoint facts the shared backend clients read (the
// probe and completion URLs and the credential).
func (u *ManagedUnit) Endpoint() *Endpoint {
	return &Endpoint{Host: u.Host, Port: u.Port, APIKeyFile: u.APIKeyFile}
}

// managedUnitKeys is the unit object's CLOSED key set (the shared/spec
// ManagedUnitSpec `additionalProperties: false` contract).
var managedUnitKeys = map[string]bool{
	"name":          true,
	"host":          true,
	"port":          true,
	"api_key_file":  true,
	"advertised":    true,
	"session_field": true,
}

// ParseManagedUnits returns the unit specs of a models.json container (the
// bare entry array or object, or the whole file with its `models` wrapper),
// keyed by model id. Reserved `_` metadata keys are skipped (metadata.go). A
// unit port is unique across the file: two models sharing one fail naming the
// port and both ids.
func ParseManagedUnits(raw json.RawMessage) (map[string]*ManagedUnit, error) {
	out := map[string]*ManagedUnit{}
	if len(raw) == 0 {
		return out, nil
	}
	entries, err := modelEntries(raw)
	if err != nil {
		return nil, err
	}
	portOwner := map[int]string{}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		u, err := decodeManagedUnit(entries[id])
		if err != nil {
			return nil, err
		}
		if u == nil {
			continue
		}
		if owner, dup := portOwner[u.Port]; dup {
			return nil, newConfigError("unit.port",
				fmt.Sprintf("port %d is used by both %q and %q", u.Port, owner, id))
		}
		portOwner[u.Port] = id
		out[id] = u
	}
	return out, nil
}

// modelEntries reads the raw entries by id from either container form. An
// array-form entry needs an id, and an id appears once (INV-config-4).
func modelEntries(raw json.RawMessage) (map[string]json.RawMessage, error) {
	raw = unwrapModels(raw)
	out := map[string]json.RawMessage{}
	if len(raw) > 0 && raw[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, newConfigError("models", "entries must be a JSON array or object")
		}
		for _, el := range arr {
			var id struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(el, &id); err != nil || id.ID == "" {
				return nil, newConfigError("models", "array-form model entry requires an id")
			}
			if _, dup := out[id.ID]; dup {
				return nil, newConfigError("models", fmt.Sprintf("duplicate model entry id %q", id.ID))
			}
			out[id.ID] = el
		}
		return out, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, newConfigError("models", "entries must be a JSON array or object")
	}
	for id, el := range obj {
		if !isMetadataKey(id) {
			out[id] = el
		}
	}
	return out, nil
}

// decodeManagedUnit extracts the OPTIONAL unit object of one model entry.
func decodeManagedUnit(entry json.RawMessage) (*ManagedUnit, error) {
	var m struct {
		Unit json.RawMessage `json:"unit"`
	}
	if err := json.Unmarshal(entry, &m); err != nil {
		return nil, newConfigError("unit", fmt.Sprintf("invalid model entry: %v", err))
	}
	if len(m.Unit) == 0 || string(m.Unit) == "null" {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(m.Unit, &fields); err != nil {
		return nil, newConfigError("unit", fmt.Sprintf("invalid unit object: %v", err))
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !isMetadataKey(name) && !managedUnitKeys[name] {
			return nil, newConfigError("unit."+name, fmt.Sprintf("unknown unit field %q", name))
		}
	}
	var raw struct {
		Name         string `json:"name"`
		Host         string `json:"host"`
		Port         int    `json:"port"`
		APIKeyFile   string `json:"api_key_file"`
		Advertised   string `json:"advertised"`
		SessionField string `json:"session_field"`
	}
	if err := json.Unmarshal(m.Unit, &raw); err != nil {
		return nil, newConfigError("unit", fmt.Sprintf("invalid unit object: %v", err))
	}
	if !strings.HasSuffix(raw.Name, ".service") ||
		strings.ContainsAny(raw.Name, " \t\n\r/;|&$`\\\"'") {
		return nil, newConfigError("unit.name",
			fmt.Sprintf("unit %q is not a plain <name>.service name (the service-control helper's grammar)", raw.Name))
	}
	if !loopbackHosts[raw.Host] {
		return nil, newConfigError("unit.host",
			fmt.Sprintf("host must be loopback (127.0.0.1, ::1 or localhost), got %q", raw.Host))
	}
	if raw.Port < 1 || raw.Port > 65535 {
		return nil, newConfigError("unit.port", fmt.Sprintf("port must be in the range 1..65535, got %d", raw.Port))
	}
	if raw.Advertised == "" {
		return nil, newConfigError("unit.advertised", "advertised is required (the readiness probe's identity)")
	}
	if raw.APIKeyFile != "" {
		if err := checkAPIKeyFileWhenPresent(raw.APIKeyFile); err != nil {
			return nil, newConfigError("unit.api_key_file", err.Error())
		}
	}
	return &ManagedUnit{Name: raw.Name, Host: raw.Host, Port: raw.Port, APIKeyFile: raw.APIKeyFile,
		Advertised: raw.Advertised, SessionField: raw.SessionField}, nil
}

// deriveResidentUnits gives every card its resident unit from the resident
// model's own `unit` (CO-14, 2026-11-12): the model record owns its runner and
// the card names only its resident model (the retired card field
// `resident_unit` is refused by name at decode, cards.go).
func (r *Registry) deriveResidentUnits() {
	for _, c := range r.cards {
		if u := r.units[c.residentModelKey]; u != nil {
			c.residentUnit = u.Name
		}
	}
}
