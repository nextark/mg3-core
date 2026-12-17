package config

import (
	"encoding/json"
	"fmt"
	"sort"
)

// The host-RAM facts of the arbiter's ledger (INV-arbiter-13, operator
// 2026-11-14: "why would we block something on RAM that doesn't need RAM"):
//   - every model with a unit declares its peak host-RAM need in bytes
//     (models.json `host_ram_bytes`, anon, never page cache); a model with no
//     unit runs nowhere mg3 admits on this host and declares 0 or nothing;
//   - the host keeps ONE reserve for what nobody declares (cards.json
//     `host.ram_reserve_bytes`). Absent, the ledger has no reserve and admits
//     nothing it would have to fit (the arbiter fails closed).

// hostBlockKeys is the closed key set of the cards.json `host` block. An
// unknown key fails the load naming it; `_`-prefixed keys are metadata.
var hostBlockKeys = map[string]bool{"ram_reserve_bytes": true}

// HostRAMReserveBytes is the host's reserve for undeclared consumers (the
// always-on services, the kernel), in bytes, and whether the file carries it.
// The arbiter's ledger admits a request only into MemAvailable minus this.
func (r *Registry) HostRAMReserveBytes() (int64, bool) {
	return r.hostRAMReserve, r.hostRAMReserveSet
}

// topLevelBlock returns one top-level block of a registry file, if present.
func topLevelBlock(raw []byte, key string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m[key]
}

// loadHostBlock reads the `host` block: a JSON object whose only key is a
// positive `ram_reserve_bytes`. Absent is allowed (no reserve configured).
func (r *Registry) loadHostBlock(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return newConfigError("host", "must be a JSON object")
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !isMetadataKey(k) && !hostBlockKeys[k] {
			return newConfigError("host."+k, "is not a recognized host key")
		}
	}
	v, ok := obj["ram_reserve_bytes"]
	if !ok {
		return newConfigError("host.ram_reserve_bytes", "is required when the host block is present")
	}
	var n int64
	if err := json.Unmarshal(v, &n); err != nil || n <= 0 {
		return newConfigError("host.ram_reserve_bytes", "must be a positive integer number of bytes")
	}
	r.hostRAMReserve, r.hostRAMReserveSet = n, true
	return nil
}

// validateHostRAM checks every model's `host_ram_bytes` (INV-arbiter-13): a
// model with a unit declares a nonnegative figure, by name when it does not —
// 0 is a declaration that the runtime needs no host RAM (the arbiter's
// zero-RAM managed spare, INV-arbiter-12); a model with no unit declares 0 or
// nothing. It runs after the units are parsed.
func (r *Registry) validateHostRAM() error {
	ids := make([]string, 0, len(r.models))
	for id := range r.models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		m := r.models[id]
		field := fmt.Sprintf("models.%s.host_ram_bytes", id)
		if k := m.hostRAMFreeHeadroom; k != 0 && (k < 0 || k >= m.hostRAMBytes || r.units[id] == nil || !m.HostRAMExclusion()) {
			return newConfigError(fmt.Sprintf("models.%s.host_ram_free_headroom_bytes", id),
				"must be a nonnegative part of host_ram_bytes smaller than the total, on a host-RAM-excluded unit only")
		}
		if r.units[id] != nil {
			if !m.hostRAMBytesSet {
				return newConfigError(field, "is required for a model with a unit: its peak host-RAM anon need in bytes (INV-arbiter-13)")
			}
			if m.hostRAMBytes < 0 {
				return newConfigError(field, "must be a nonnegative number of bytes for a model with a unit")
			}
			continue
		}
		if m.hostRAMBytes != 0 {
			return newConfigError(field, "must be 0 or absent for a model with no unit: mg3 admits it on no host")
		}
	}
	return nil
}
