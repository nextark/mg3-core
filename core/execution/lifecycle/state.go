package lifecycle

// Phase is the contract's model lifecycle phase
// (docs/contracts/execution.md wire/state: "starting|ready|stopped").
type Phase string

const (
	// PhaseStarting: the unit is started but readiness is not yet positively
	// proven. "started" is never readiness (INV-execution-5/9).
	PhaseStarting Phase = "starting"
	// PhaseReady: readiness is positively proven (a live, verified backend).
	PhaseReady Phase = "ready"
	// PhaseStopped: the backend is stopped and its drain proven.
	PhaseStopped Phase = "stopped"
)

// State is the contract's model lifecycle state JSON
// (docs/contracts/execution.md):
//
//	{"model_key":"<key>","phase":"starting|ready|stopped","ready":false,
//	 "drain_proven":false,"host_ram_admission":false}
//
// host_ram_admission is CONFIG-DERIVED: true only when the current config
// places the model in the host-RAM exclusion class (INV-execution-6). It is
// recorded data, never asserted in code and never used to decide anything in
// execution (the admission authority is the arbiter's, INV-arbiter-12).
type State struct {
	ModelKey         string `json:"model_key"`
	Phase            Phase  `json:"phase"`
	Ready            bool   `json:"ready"`
	DrainProven      bool   `json:"drain_proven"`
	HostRAMAdmission bool   `json:"host_ram_admission"`
	// Reason names the decision behind a stop (stops only; absent otherwise):
	// `arbiter_stop grant=<id> job=<id>` (a flip the arbiter instructed),
	// `switch_to=<model>` (the card swaps runtimes), `restore_start_failed`,
	// `restore_floor_unproven` (a restore refused below the card's floor),
	// `plane_shutdown` / `orphan_at_boot` (a host-RAM-excluded runtime only:
	// every other model unit outlives the plane, Manager.OutlivesPlane). A stop
	// with no stated reason is a bug, not a state.
	Reason string `json:"reason,omitempty"`
}
