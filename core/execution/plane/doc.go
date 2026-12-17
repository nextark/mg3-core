// Package plane is the execution-plane composition (D5/D6): it builds one
// serial slot actor per configured chain entry (a local card or a remote
// slot — `card-GPU-…` / `remote-<name>`, INV-queue-15) over the execution
// machinery of core/execution/{slot,lifecycle} and drives them from the
// D15 stream (core/wire).
//
// What it composes:
//
//	slot.Actor per entry      — the serial boundary (offer/complete/cancel/
//	                           heartbeat/stop; quiescence proof -> receipt ->
//	                           lease release -> backend drain)
//	lifecycle.Manager         — the local model backends, each the model's
//	                           own mg3-* unit (models.json `unit`,
//	                           config.ParseManagedUnits, INV-config-9) with
//	                           positive readiness before use and a positive
//	                           drain proof after stop (INV-execution-5) and
//	                           the host-RAM exclusion fence (INV-execution-6)
//	lifecycle.RegistrySelector— persona -> model binding (INV-execution-8,
//	                           INV-config-10): never a caller model name
//	lifecycle.VRAMProbe       — the exact-card free-VRAM measurement (the
//	                           production provider is core/cmd/mg3-execution's
//	                           newVRAMProbe)
//	wire.StreamClient         — the control<->execution stream peer (the
//	                           sender/receiver of the D15 job events and the
//	                           profile-state truth)
//
// The composition is fail-closed and named: a config entry it cannot wire
// (a card with no registered resident model, a local card with no lease API)
// fails Build with the exact gap; nothing is defaulted into existence.
//
// Backends materialize ON DEMAND (the boundary's Release stage returns the
// positive drain proof, INV-execution-5): at boot the plane has none
// materialized and reports that as ready — the truthful state, never fiction.
package plane
