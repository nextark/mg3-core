package config

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

// The per-band wait windows (docs/QUEUE_PLAN.md R2, INV-queue-6).
//
// cards.json's `queue.band_wait_secs` is one table W(band): how long a job of
// that band waits behind another runtime's batch on its entry before it is due
// (ages one band, counts as starved, takes the entry at the next boundary).
// The operator's rulings of 2026-11-25: P1 5 min, P2 15, P3 30, P4 60, P5 120.
// The live table raised P1 to 900 s on 2026-12-10 (`4fa38658`: "we dont change
// runtime every five minutes"); the defaults below are the absent-table fallback.
// The table has exactly one named reader (Registry.BandWaitSecs, INV-config-6)
// and replaces the retired single starvation bound (`starvation_limit_secs`)
// and the 300 s aging interval. There is no disabled value. Owner: core/config.
//
// Amended 2026-12-14 (INV-queue-3, the P0 root lane): the table gains the
// OPTIONAL key "0" — the P0 root lane's window, default 0 = never due. A P0 job
// never ages and never becomes due (ordering.go guards it explicitly), so its
// window is data, never arithmetic: absent "0" reads 0, a declared value is
// still finite-validated 0..86400. Keys "1".."5" stay required.

// bandWaitDefaults is W(0)..W(5) when the queue block carries no table. W(0) is
// the P0 root lane's window (INV-queue-3 as amended 2026-12-14): 0 = never due
// — a P0 job never ages, never becomes due and dispatches at once (ordering.go
// guards P0 explicitly), so the table entry carries no wait.
var bandWaitDefaults = [6]int{0, 300, 900, 1800, 3600, 7200}

// bandWaitKeys is the table's exact key set, band 0..5 in order (each key is
// the named reader of its window, INV-config-6). "1".."5" are REQUIRED; "0" is
// OPTIONAL (the P0 root lane: absent reads the default 0 = never due).
var bandWaitKeys = [6]string{"0", "1", "2", "3", "4", "5"}

// The accepted range of one window: a minute at least (a shorter window turns
// batching off), a day at most (rejects unit errors such as milliseconds).
// Band 0's range is 0..86400 instead: its floor is 0 (never due) and its
// ceiling rejects unit errors like the rest.
const (
	minBandWaitSecs = 60
	maxBandWaitSecs = 86400
	// minRootBandWaitSecs is band 0's floor: 0 (the P0 root lane never waits —
	// the window is declared 0..86400 so a misconfigured non-zero value is still
	// a finite wait, never a unit error).
	minRootBandWaitSecs = 0
)

// parseBandWait reads queue.band_wait_secs. Absent block or absent table: the
// defaults of R2 (W(0) = 0 = never due). Present: an object whose keys are
// "0".."5" ("0" OPTIONAL, "1".."5" REQUIRED), each a finite integer in
// [0, maxBandWaitSecs] for "0" and [minBandWaitSecs, maxBandWaitSecs] for
// "1".."5"; a missing required key, an extra key, a non-integer or an
// out-of-range value fails the load naming the field
// (queue.band_wait_secs.3). The retired key starvation_limit_secs fails the
// load by name.
func parseBandWait(queue json.RawMessage) ([6]int, error) {
	if len(queue) == 0 {
		return bandWaitDefaults, nil
	}
	var obj map[string]*json.RawMessage
	if err := json.Unmarshal(queue, &obj); err != nil {
		return [6]int{}, newConfigError("queue.band_wait_secs", "must be a JSON object")
	}
	if _, retired := obj["starvation_limit_secs"]; retired {
		return [6]int{}, newConfigError("queue.starvation_limit_secs",
			"retired: use queue.band_wait_secs")
	}
	raw, ok := obj["band_wait_secs"]
	if !ok || raw == nil {
		return bandWaitDefaults, nil
	}
	var table map[string]*json.RawMessage
	if err := json.Unmarshal(*raw, &table); err != nil {
		return [6]int{}, newConfigError("queue.band_wait_secs",
			`must be an object with the keys "0".."5"`)
	}
	for key := range table {
		if !slices.Contains(bandWaitKeys[:], key) {
			return [6]int{}, newConfigError("queue.band_wait_secs."+key,
				`unknown band: the keys are "0".."5"`)
		}
	}
	var out [6]int
	for i, key := range bandWaitKeys {
		field := "queue.band_wait_secs." + key
		v, present := table[key]
		if i == 0 {
			// "0" is the OPTIONAL P0 root-lane key: absent reads the default 0
			// (never due); a present value is still validated in range.
			if !present || v == nil {
				out[i] = bandWaitDefaults[i]
				continue
			}
		} else if !present || v == nil {
			return [6]int{}, newConfigError(field, "missing: every band 1..5 needs its window")
		}
		var f float64
		if err := json.Unmarshal(*v, &f); err != nil {
			return [6]int{}, newConfigError(field, "must be an integer number of seconds")
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return [6]int{}, newConfigError(field, "must be a finite integer number of seconds")
		}
		low := float64(minBandWaitSecs)
		if i == 0 {
			low = float64(minRootBandWaitSecs)
		}
		if f < low || f > maxBandWaitSecs {
			return [6]int{}, newConfigError(field, fmt.Sprintf(
				"must be in the range %d..%d", int(low), maxBandWaitSecs))
		}
		out[i] = int(f)
	}
	return out, nil
}
