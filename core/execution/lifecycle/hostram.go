package lifecycle

import (
	"fmt"

	"github.com/nextark/mg3-core/core/config"
)

// Typed refusal codes (the execution plane's closed vocabulary).
const (
	// CodeHostRAMBusy is the contract's typed refusal name for unproven host
	// admission (INV-execution-6): "a refusal for unproven host admission is
	// reported as host_ram_busy, never attributed to another borrower".
	CodeHostRAMBusy = "host_ram_busy"
	// CodeGrantMismatch: the runtime grant a start claims names another entry
	// or runtime, or is a stop decision — a wrong-identity record is never a
	// start authority (INV-execution-6's "never a guess").
	CodeGrantMismatch = "grant_mismatch"
	// CodeGrantExpired: the runtime grant a start claims is past its expiry —
	// an expired record is never a start authority (INV-execution-6).
	CodeGrantExpired = "grant_expired"
	// CodeNoLaunchSpec: the model names no `unit` (models.json): mg3-execution
	// has no runner for it (it is served elsewhere, a remote slot) and refuses
	// to pretend otherwise; a model never runs as a child (CO-14). The code
	// string predates the unit record and is kept as the wire vocabulary.
	CodeNoLaunchSpec = "no_launch_spec"
	// CodeNoDecision: a start/stop carried no arbiter decision (INV-execution-5:
	// start/stop/flip are owned by the arbiter's decisions).
	CodeNoDecision = "no_decision"
	// CodeColdStartDenied: the evidence for a cold start is incomplete
	// (INV-execution-10). The message names the exact gap.
	CodeColdStartDenied = "cold_start_denied"
	// CodeSwitchLatched: a latched switch failure is within its backoff
	// (INV-execution-10).
	CodeSwitchLatched = "switch_latched"
	// CodeTerminalRecoveryDenied: finished-owner terminal recovery evidence
	// is incomplete (INV-execution-10). The message names the exact gap.
	CodeTerminalRecoveryDenied = "terminal_recovery_denied"
	// CodeGateNotPositive: a recovery gate carried no positive proof
	// (INV-execution-10: physical readiness is not execution release).
	CodeGateNotPositive = "gate_not_positive"
)

// Refusal is a typed execution refusal. It is terminal until state changes
// (there is no retry loop behind it); callers answer it and stop. Code is one
// of the closed codes above, Msg names the exact gap (INV-config-4's
// discipline applied to execution).
type Refusal struct {
	Code string
	Msg  string
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Msg }

// refuse builds a typed refusal.
func refuse(code, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// IsRefusalCode reports whether err is a Refusal with the given code.
func IsRefusalCode(err error, code string) bool {
	r, ok := err.(*Refusal)
	return ok && r.Code == code
}

// HostExclusion reports the configured host-RAM exclusion class (INV-
// execution-6). The class is a config fact only (models.json
// `host_ram_exclusion` read through config.Model.HostRAMExclusion()); it is
// never invented in code. A model unknown to the registry is NOT excluded —
// the same fail-neutral reading as the arbiter's own host-RAM rule
// (INV-arbiter-12), kept identical so the two can never disagree about the
// class.
type HostExclusion interface {
	Excluded(modelKey string) bool
}

// RegistryExclusion reads the class from the config registry (the production
// HostExclusion).
type RegistryExclusion struct {
	Reg *config.Registry
}

// Excluded reports the registry's host_ram_exclusion flag for the model key.
func (r RegistryExclusion) Excluded(modelKey string) bool {
	if r.Reg == nil {
		return false
	}
	m, ok := r.Reg.Model(modelKey)
	return ok && m.HostRAMExclusion()
}
