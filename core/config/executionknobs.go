package config

import (
	"encoding/json"
	"sort"
)

// executionBlockKeys is the closed key set of the cards.json `execution`
// block (INV-config-15). An unknown, misspelled or superseded key fails the
// load naming it — never silently absorbed into a documented default (the
// rawSlot closed-key discipline). `_`-prefixed keys are registry metadata
// (metadata.go) and are skipped.
var executionBlockKeys = map[string]bool{
	"demand_preemption_seconds":   true,
	"cancel_abort_budget_seconds": true,
}

// checkExecutionKeys rejects any unrecognized `execution` block key by name
// before the per-knob readers parse it (INV-config-15's fail-closed "the
// field named" boundary). A block that is not a JSON object is left to the
// shared parseIntKnob boundary, whose error is unchanged.
func checkExecutionKeys(execution json.RawMessage) error {
	if len(execution) == 0 {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(execution, &obj); err != nil {
		return nil // the per-knob parsers own the object-shape error
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic first-gap order
	for _, k := range keys {
		if isMetadataKey(k) || executionBlockKeys[k] {
			continue
		}
		return newConfigError("execution."+k, "is not a recognized execution key")
	}
	return nil
}

// The cards.json `execution` block (INV-config-15): the execution-plane policy
// knobs whose seams already exist and await these readers —
// `execution.demand_preemption_seconds` (INV-execution-18's named-demand
// preemption bound; the seam is core/execution/lifecycle.NewIdleRuntime /
// plane.Options.DemandPreemption) and `execution.cancel_abort_budget_seconds`
// (D2's cooperative-cancel confirmation budget; the seam is
// slot.Options.CancelAbortBudget). Both are validated at load (fail closed,
// the field named — the shared parseIntKnob boundary) and each has exactly one
// named reader (INV-config-6). Changing either is a config edit, never a
// recompile. Owner: core/config.

// execution.demand_preemption_seconds (INV-execution-18): the bounded delay
// after which a CONTINUOUS unmet named-profile demand preempts the idle grace.
// Default 75 (the documented DefaultDemandPreemption value); range 0..3600;
// 0 disables preemption (the named demand then waits out the idle grace like
// every switch). Absent = the default; a present 0 is the DISABLED value and
// is read through as 0 — never folded back into the default (a silent policy
// default would make "off" unexpressible).
const (
	defaultDemandPreemptionSeconds = 75
	minDemandPreemptionSeconds     = 0
	maxDemandPreemptionSeconds     = 3600
)

// execution.cancel_abort_budget_seconds (D2): the bounded confirmation budget
// of a cooperative cancel — the window in which the abort must land for the
// `cancel_abort_accepted` quiescence proof to hold. Default 30; range
// 0..3600; 0 disables the abort acceptance (the deadline path still bounds
// the run). Absent = the default; a present 0 is read through as 0.
const (
	defaultCancelAbortBudgetSeconds = 30
	minCancelAbortBudgetSeconds     = 0
	maxCancelAbortBudgetSeconds     = 3600
)

// parseDemandPreemption reads execution.demand_preemption_seconds
// (INV-config-15, INV-execution-18).
func parseDemandPreemption(execution json.RawMessage) (int, error) {
	if err := checkExecutionKeys(execution); err != nil {
		return 0, err
	}
	return parseIntKnob("execution.demand_preemption_seconds", execution, "demand_preemption_seconds",
		defaultDemandPreemptionSeconds, minDemandPreemptionSeconds, maxDemandPreemptionSeconds)
}

// parseCancelAbortBudget reads execution.cancel_abort_budget_seconds
// (INV-config-15, D2).
func parseCancelAbortBudget(execution json.RawMessage) (int, error) {
	if err := checkExecutionKeys(execution); err != nil {
		return 0, err
	}
	return parseIntKnob("execution.cancel_abort_budget_seconds", execution, "cancel_abort_budget_seconds",
		defaultCancelAbortBudgetSeconds, minCancelAbortBudgetSeconds, maxCancelAbortBudgetSeconds)
}
