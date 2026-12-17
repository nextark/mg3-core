package main

// The execution-plane epoch boundary the boot recovery's running-row
// disposition reads (core/control/gateway/recovery.go): a job that started
// before the OLDEST live mg3-execution process cannot be served by any live
// execution-plane process — the actor that accepted it (and its in-memory
// receipt-retry state) died with a previous one — so its durable row is
// provably unresolvable and is terminalized with a named reason. A job that
// started under a live process may still be executing and is never cleared.
//
// Evidence is the host's own process table (/proc), the same liveness source
// the arbiter's reaper reads (arbiter/liveness.go's /proc/<pid>/stat field 22).
// The measurement FAILS CLOSED: an unmeasurable epoch (no /proc, no readable
// identity) reports unknown and the disposition then clears nothing on the
// restart rule — never a fabricated boundary.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// execProcessComm is the execution plane's process identity (the mg3-execution
// binary's comm name in /proc/<pid>/comm).
const execProcessComm = "mg3-execution"

// clkTck is the Linux clock-tick rate scaling /proc/<pid>/stat field 22 (the
// arbiter's liveness checker uses the same kernel default).
const clkTck int64 = 100

// execEpochStart returns the start time of the oldest LIVE mg3-execution
// process and whether the boundary could be measured. Oldest is the
// conservative choice: with several live processes, a job predating all of
// them is dead whatever served it, and a job predating only some is kept (the
// oldest may still be serving it).
func execEpochStart() (time.Time, bool) {
	btime, ok := bootTimeSecs()
	if !ok {
		return time.Time{}, false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return time.Time{}, false
	}
	var oldest time.Time
	found := false
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if !procCommIs(pid, execProcessComm) {
			continue
		}
		ticks, err := procStartTicks(pid)
		if err != nil {
			// A process that vanished mid-scan proves nothing; a process we
			// cannot read proves nothing either. Neither is a boundary.
			continue
		}
		start := time.Unix(btime+ticks/clkTck, (ticks%clkTck)*(int64(time.Second)/clkTck))
		if !found || start.Before(oldest) {
			oldest, found = start, true
		}
	}
	if !found {
		// No live execution-plane process measured: unknown, never "all dead"
		// (a scan that cannot see the process set must not clear anything).
		return time.Time{}, false
	}
	return oldest, true
}

// procCommIs reports whether pid's comm matches name exactly.
func procCommIs(pid int, name string) bool {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(raw)) == name
}

// procStartTicks reads /proc/<pid>/stat field 22 (starttime, clock ticks) —
// the same parse as the arbiter's liveness seam (the comm field may contain
// spaces, so the fields split at the LAST closing parenthesis).
func procStartTicks(pid int) (int64, error) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	s := string(raw)
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open < 0 || close < 0 || close < open {
		return 0, os.ErrInvalid
	}
	fields := strings.Fields(s[close+1:])
	// After comm: index 0 is field 3 (state); field 22 overall is index 19.
	if len(fields) < 20 {
		return 0, os.ErrInvalid
	}
	return strconv.ParseInt(fields[19], 10, 64)
}

// processEpoch is a process's identity across restarts: its pid and kernel
// start ticks, the PID-reuse-safe pair the arbiter's owner proof records. The
// stream listener's hello carries mg3-control's own (N-4c): the offer seq
// restarts with the process, so a frame is named by (epoch, seq). An
// unreadable identity is an error: the boot fails, never an empty epoch.
func processEpoch(pid int) (string, error) {
	ticks, err := procStartTicks(pid)
	if err != nil {
		return "", fmt.Errorf("process epoch: /proc/%d/stat: %w", pid, err)
	}
	return fmt.Sprintf("pid:%d:start:%d", pid, ticks), nil
}

// bootTimeSecs reads /proc/stat's btime (the boot instant in Unix seconds) —
// the anchor converting a starttime tick count into wall-clock time.
func bootTimeSecs() (int64, bool) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		rest, ok := strings.CutPrefix(line, "btime ")
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}
