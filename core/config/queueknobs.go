package config

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The queue-block policy knobs (INV-config-11 as amended 2026-10-28): the
// pending-observation hold (INV-execution-16), the doomed-source circuit
// breaker pair (INV-queue-18), the accept-then-fail entry breaker pair
// (INV-queue-25) and the idle-with-work alarm (INV-queue-27). Each knob is validated at load — a non-integer,
// non-finite or out-of-range value fails the load naming the field (fail
// closed at the load boundary) — and each has exactly one named reader
// (INV-config-6: Registry.ObservationHoldSeconds / SourceBreakerConsecutive /
// SourceBreakerHoldSeconds / EntryBreakerConsecutive / EntryBreakerHoldSeconds /
// IdleWithWorkAlarmSecs). Changing a knob is a config edit, never a
// recompile. Owner: core/config.

// queue.observation_hold_secs: the readiness re-observation cadence of the
// completion's transport retry while a backend restarts (lifecycle
// complete.go awaitRestart — its one reader, Registry.ObservationHoldSeconds).
// Default 1 second; 0 re-observes as soon as the probe answers; the 300s
// ceiling rejects unit errors.
const (
	defaultObservationHoldSecs = 1
	minObservationHoldSecs     = 0
	maxObservationHoldSecs     = 300
)

// queue.source_breaker_consecutive (INV-queue-18): the number of CONSECUTIVE
// hard context refusals (`context_length_exceeded` run outcomes) one submitter
// source produces before its jobs are held (`source_budget_exhausted`).
// Default 5 (the ported mg3 limit); 1..100 — the breaker is always armed
// (there is no 0 = off; an unreachable threshold is a policy, not a disable).
const (
	defaultSourceBreakerConsecutive = 5
	minSourceBreakerConsecutive     = 1
	maxSourceBreakerConsecutive     = 100
)

// queue.source_breaker_hold_seconds (INV-queue-18): the safety-net cooldown of
// a tripped source's hold. Default 86400 (24h — long enough that one bad
// submitter cannot spam preflight work all day, short enough that a genuinely
// fixed source recovers without queue surgery). A value of ZERO OR LESS means
// explicit-release-only: the hold survives until ReleaseSource /
// ReleaseAllSources. The accepted magnitude is capped at 604800 (7 days) to
// reject unit errors (milliseconds written as seconds); the negative floor
// exists because the <= 0 semantics is part of the field's contract.
const (
	defaultSourceBreakerHoldSeconds = 86400
	minSourceBreakerHoldSeconds     = -604800
	maxSourceBreakerHoldSeconds     = 604800
)

// queue.entry_breaker_consecutive (INV-queue-25): the number of CONSECUTIVE
// accept-then-fail runs (`run_failed` terminals of jobs an entry accepted)
// one (chain entry, runtime) produces before the chain walk demotes it.
// Default 3: one transient failure between served runs never demotes a
// healthy entry, and a backend that dies inside every run is demoted after
// three. 1..100 — the breaker is always armed.
const (
	defaultEntryBreakerConsecutive = 3
	minEntryBreakerConsecutive     = 1
	maxEntryBreakerConsecutive     = 100
)

// queue.entry_breaker_hold_seconds (INV-queue-25): how long a demoted (chain
// entry, runtime) stays out of the walk before one job may probe it again.
// Default 300 (the source breaker's deployed short self-healing cooldown, the
// 2026-11-01 lesson). STRICTLY POSITIVE: a demotion always ends, so a
// recovered backend is used again without queue surgery; the 86400 ceiling
// rejects unit errors.
const (
	defaultEntryBreakerHoldSeconds = 300
	minEntryBreakerHoldSeconds     = 1
	maxEntryBreakerHoldSeconds     = 86400
)

// queue.launch_retry_limit (CORE_REQUESTS 2026-12-12): the number of
// CONSECUTIVE launch budget expiries (wire.CodeLaunchBudgetExceeded terminals
// of an admitted job's own launch) a job is re-queued for before its bounded
// retry expires and the job terminalizes. Default 3: a slow (not dead)
// backend is re-offered a bounded number of times; a genuinely broken entry
// still demotes through the entry breaker (INV-queue-25, which counts every
// launch expiry). 1..100 — the retry is always bounded.
const (
	defaultLaunchRetryLimit = 3
	minLaunchRetryLimit     = 1
	maxLaunchRetryLimit     = 100
)

// queue.idle_with_work_alarm_secs (INV-queue-27, docs/QUEUE_PLAN.md R9 and
// Packet E): how long a chain entry may stay free while eligible work in no
// correctness hold waits for it before the queue names the spell an alarm
// (the entry_idle_with_work log line, the sentinel incident, the wall row).
// Default 120: above every bounded hold that can keep a job off a free entry
// (the canary 7 s, crossModelP1Grace 15 s, the park grace 30 s, the
// residency hold at most 30 s). 30..3600: below 30 s the alarm fires inside
// those holds; above an hour it is no alarm.
const (
	defaultIdleWithWorkAlarmSecs = 120
	minIdleWithWorkAlarmSecs     = 30
	maxIdleWithWorkAlarmSecs     = 3600
)

// parseIntKnob reads one bounded integer knob from the given block. Absent
// block or absent key takes the caller's default; a present value must be a
// finite integer inside [min, max], else the load fails naming field (fail
// closed — a wrong knob never silently disables or inflates the policy).
func parseIntKnob(field string, block json.RawMessage, key string, def, min, max int) (int, error) {
	if len(block) == 0 {
		return def, nil
	}
	var obj map[string]*json.RawMessage
	if err := json.Unmarshal(block, &obj); err != nil {
		return 0, newConfigError(field, "must be a JSON object")
	}
	raw, ok := obj[key]
	if !ok || raw == nil {
		return def, nil
	}
	var v float64
	if err := json.Unmarshal(*raw, &v); err != nil {
		return 0, newConfigError(field, "must be an integer number of seconds")
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
		return 0, newConfigError(field, "must be a finite integer number of seconds")
	}
	if v < float64(min) || v > float64(max) {
		return 0, newConfigError(field, fmt.Sprintf(
			"must be in the range %d..%d", min, max))
	}
	return int(v), nil
}

// parseObservationHold reads queue.observation_hold_secs.
func parseObservationHold(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.observation_hold_secs", queue, "observation_hold_secs",
		defaultObservationHoldSecs, minObservationHoldSecs, maxObservationHoldSecs)
}

// parseSourceBreakerConsecutive reads queue.source_breaker_consecutive
// (INV-queue-18).
func parseSourceBreakerConsecutive(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.source_breaker_consecutive", queue, "source_breaker_consecutive",
		defaultSourceBreakerConsecutive, minSourceBreakerConsecutive, maxSourceBreakerConsecutive)
}

// parseSourceBreakerHold reads queue.source_breaker_hold_seconds
// (INV-queue-18). The value is stored verbatim: the reader's contract is
// "zero or less = explicit-release-only", so a negative value is data, not a
// rejection.
func parseSourceBreakerHold(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.source_breaker_hold_seconds", queue, "source_breaker_hold_seconds",
		defaultSourceBreakerHoldSeconds, minSourceBreakerHoldSeconds, maxSourceBreakerHoldSeconds)
}

// parseEntryBreakerConsecutive reads queue.entry_breaker_consecutive
// (INV-queue-25).
func parseEntryBreakerConsecutive(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.entry_breaker_consecutive", queue, "entry_breaker_consecutive",
		defaultEntryBreakerConsecutive, minEntryBreakerConsecutive, maxEntryBreakerConsecutive)
}

// parseEntryBreakerHold reads queue.entry_breaker_hold_seconds (INV-queue-25).
func parseEntryBreakerHold(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.entry_breaker_hold_seconds", queue, "entry_breaker_hold_seconds",
		defaultEntryBreakerHoldSeconds, minEntryBreakerHoldSeconds, maxEntryBreakerHoldSeconds)
}

// parseIdleWithWorkAlarm reads queue.idle_with_work_alarm_secs (INV-queue-27).
func parseIdleWithWorkAlarm(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.idle_with_work_alarm_secs", queue, "idle_with_work_alarm_secs",
		defaultIdleWithWorkAlarmSecs, minIdleWithWorkAlarmSecs, maxIdleWithWorkAlarmSecs)
}

// parseLaunchRetryLimit reads queue.launch_retry_limit (CORE_REQUESTS 2026-12-12).
func parseLaunchRetryLimit(queue json.RawMessage) (int, error) {
	return parseIntKnob("queue.launch_retry_limit", queue, "launch_retry_limit",
		defaultLaunchRetryLimit, minLaunchRetryLimit, maxLaunchRetryLimit)
}

// parseInteractivePersonas reads the queue block's `interactive_personas` key
// (docs/BATCH_RELEASE_PLAN.md item 1, R1/R6): the persona names that count as
// INTERACTIVE (his chat UI). Absent key = nothing listed (only a session
// makes a request interactive). A present key must be an array of non-empty
// strings — anything else fails the load naming the field (fail closed, the
// list is policy data, never invented).
func parseInteractivePersonas(queue json.RawMessage) (map[string]bool, error) {
	set := map[string]bool{}
	if len(queue) == 0 {
		return set, nil
	}
	var obj map[string]*json.RawMessage
	if err := json.Unmarshal(queue, &obj); err != nil {
		return nil, newConfigError("queue", "must be a JSON object")
	}
	raw, ok := obj["interactive_personas"]
	if !ok || raw == nil {
		return set, nil
	}
	var names []string
	if err := json.Unmarshal(*raw, &names); err != nil {
		return nil, newConfigError("queue.interactive_personas", "must be an array of persona names")
	}
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			return nil, newConfigError("queue.interactive_personas", "entries must be non-empty persona names")
		}
		if n != strings.TrimSpace(n) {
			// A padded name matches no persona: his chat would silently be
			// batch (no warm hold).
			return nil, newConfigError("queue.interactive_personas", "entry "+strconv.Quote(n)+" has surrounding space")
		}
		set[n] = true
	}
	return set, nil
}

// parseRootLanePersonas reads the queue block's `root_lane_personas` key (the
// P0 root lane, operator 2026-12-14): the persona names whose requests may
// DECLARE priority 0 — the operator's own interactive lane. Absent key =
// nothing listed (no persona may declare 0; Admit's named refusal governs). A
// present key must be an array of non-empty strings — anything else fails the
// load naming the field (fail closed, the list is policy data, never
// invented), mirroring parseInteractivePersonas exactly.
func parseRootLanePersonas(queue json.RawMessage) (map[string]bool, error) {
	set := map[string]bool{}
	if len(queue) == 0 {
		return set, nil
	}
	var obj map[string]*json.RawMessage
	if err := json.Unmarshal(queue, &obj); err != nil {
		return nil, newConfigError("queue", "must be a JSON object")
	}
	raw, ok := obj["root_lane_personas"]
	if !ok || raw == nil {
		return set, nil
	}
	var names []string
	if err := json.Unmarshal(*raw, &names); err != nil {
		return nil, newConfigError("queue.root_lane_personas", "must be an array of persona names")
	}
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			return nil, newConfigError("queue.root_lane_personas", "entries must be non-empty persona names")
		}
		if n != strings.TrimSpace(n) {
			// A padded name matches no persona: the root lane would silently
			// refuse the operator's own follow-up.
			return nil, newConfigError("queue.root_lane_personas", "entry "+strconv.Quote(n)+" has surrounding space")
		}
		set[n] = true
	}
	return set, nil
}
