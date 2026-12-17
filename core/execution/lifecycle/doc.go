// Package lifecycle owns the model-backend lifecycle of the execution plane
// (INV-execution-5/6/10/12).
//
// A local model backend is the model's own mg3-* unit (models.json `unit`,
// read by config.ParseManagedUnits — INV-config-9), started, adopted and
// stopped through the sanctioned appctl seam (UnitControl); a model never runs
// as a child of the execution process (operator ruling 2026-11-03). Every
// backend has positive readiness before use and a positive drain proof after
// stop (INV-execution-5). Start/stop/flip are owned by the
// arbiter's decisions; execution never decides admission.
//
// The host-RAM exclusion class (INV-execution-6) is a config fact read from
// the registry (Model.HostRAMExclusion()); execution's obligation is readiness
// and drain only, plus a process-safety fence: a host-RAM-excluded backend is
// never started without a proven grant and never co-resident with any other
// backend, and a refusal for unproven host admission is reported as the typed
// host_ram_busy — never attributed to another borrower. Absent the config
// entry the class does not exist and no exception is invented.
//
// The remote-slot machinery (INV-execution-9/10/12) lives here too: positive
// endpoint probes (never "started"), cold-start/recovery decisions with the
// latched switch-failure backoff and finished-owner terminal recovery, and the
// chat-anchor / idle-return profile policy. The serial actor seam for those is
// core/execution/slot (its authenticated wake and bounded probe); this
// package owns the decisions and the backend actions behind them.
//
// This package also owns the INV-queue-10 consumer-wait guard
// (consumerwait.go): a worker/actor holding a card lease must not block on
// its own queue — the guard runs before submitting or polling, refuses the
// wait before it can join behind a queued prerequisite of its own, and so a
// lease renewal never waits on one; dependency workflows use the durable
// nonblocking child-admission path.
package lifecycle
