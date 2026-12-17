package arbiter

import "github.com/nextark/mg3-core/core/config"

// hostRAMExclusion reports whether a model is excluded from host-RAM residency
// (INV-arbiter-4: the an excluded runtime profiles are the only models flagged). It is a config-derived
// fact, not a hard-coded bound — the arbiter reads the flag via the registry,
// never asserts it.
type hostRAMExclusion interface {
	// Excluded returns whether the model identified by key is excluded from
	// host-RAM residency (INV-arbiter-4). A model unknown to the registry
	// returns false — it is not excluded, and not eligible for host-RAM work.
	Excluded(key string) bool
}

// registryHostram is the production view: it reads the host-RAM exclusion flag
// from the config registry (INV-config-6 owns the field; the arbiter only
// reads it).
type registryHostram struct {
	reg *config.Registry
}

// newRegistryHostram returns the registry-backed host-RAM exclusion view.
func newRegistryHostram(reg *config.Registry) hostRAMExclusion {
	return &registryHostram{reg: reg}
}

// Excluded reports whether the model key is host-RAM-excluded (INV-arbiter-4).
func (h *registryHostram) Excluded(key string) bool {
	m, ok := h.reg.Model(key)
	if !ok {
		return false
	}
	return m.HostRAMExclusion()
}
