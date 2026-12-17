package arbiter

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// livenessSource reads a process's identity from the host kernel: its start
// time in clock ticks. The production view reads /proc/<pid>/stat field 22 on
// Linux; tests inject a fake.
type livenessSource interface {
	// StartTicks reports the process's current start time in clock ticks.
	// It returns an error when the kernel refuses the read (the process is
	// gone or inaccessible), which the caller treats as "not live".
	StartTicks(pid int) (int64, error)
}

// procLiveness is the Linux production view: /proc/<pid>/stat field 22 is the
// process start time in clock ticks since boot.
type procLiveness struct {
	// ticksPerSec converts the stat field's tick units (kept for a caller that
	// wants seconds); Linux defaults to 100 ticks/sec.
	ticksPerSec int64
	// statPath returns the /proc/<pid>/stat path for a pid. Split out so a fake
	// can override the base without changing the parser.
	statPath func(pid int) string
}

// clkTck is the Linux clock-tick rate used to scale /proc/<pid>/stat field 22
// (starttime) into seconds. The kernel default is 100; it is a named constant
// rather than a bare literal (REWRITE §3.4).
const clkTck int64 = 100

// newProcLiveness returns a Linux liveness reader with the host's tick rate.
func newProcLiveness() *procLiveness {
	return &procLiveness{
		ticksPerSec: clkTck,
		statPath:    func(pid int) string { return fmt.Sprintf("/proc/%d/stat", pid) },
	}
}

// StartTicks reads /proc/<pid>/stat and returns field 22 ( starttime ).
func (p *procLiveness) StartTicks(pid int) (int64, error) {
	data, err := os.ReadFile(p.statPath(pid))
	if err != nil {
		return 0, fmt.Errorf("arbiter: read /proc/%d/stat: %w", pid, err)
	}
	return parseProcStatStartTime(data), nil
}

// parseProcStatStartTime extracts field 22 of a /proc/<pid>/stat line. The comm
// field (2) is wrapped in parentheses and may contain spaces, so the field
// index is computed from the closing parenthesis, not a fixed split. The text
// after the comm begins with the space that separates it from field 3, so the
// split yields a LEADING EMPTY element: index 0 is that empty, index 1 is
// field 3 (state), and field 22 overall is index 20. (2026-10-29 fix: the
// previous index 19 read field 21 — itrealvalue, hardcoded 0 on Linux — so
// every owner's start-ticks recorded as 0, every holder read provably-dead,
// and the owner-PID proof could never prove.)
func parseProcStatStartTime(data []byte) int64 {
	s := string(data)
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open < 0 || close < 0 || close < open {
		return 0 // malformed; caller treats a zero/err as not-live
	}
	fields := strings.Split(s[close+1:], " ")
	// After comm (with its leading separator): index 0 is empty, index 1 is
	// field 3 (state). Field 22 overall is index 20.
	if len(fields) < 21 {
		return 0
	}
	ticks, err := strconv.ParseInt(fields[20], 10, 64)
	if err != nil {
		return 0
	}
	return ticks
}

// livenessChecker verifies a holder's liveness under INV-arbiter-1: a live
// owner is a PID whose start-ticks still match what it claimed, plus an
// explicit lease phase. A heartbeat alone, and a loaded model's residency, are
// never liveness evidence (INV-arbiter-1).
type livenessChecker struct {
	// src reads the current kernel identity for a PID.
	src livenessSource
	// heartbeatTimeoutSecs is the resident-lane TTL. Beyond it, a verified-live
	// process that has not renewed its lease within the window is reaped
	// (INV-arbiter-1). 0 disables the bound.
	heartbeatTimeoutSecs int
}

// newLivenessChecker builds the checker from the injected liveness source and
// the resident-lane heartbeat bound.
func newLivenessChecker(src livenessSource, heartbeatTimeoutSecs int) *livenessChecker {
	return &livenessChecker{
		src:                  src,
		heartbeatTimeoutSecs: heartbeatTimeoutSecs,
	}
}

// check verifies a holder's identity against the kernel. claimedPID and
// claimedStartTicks are what the lease row recorded at grant; livePID and
// liveStartTicks are the current kernel values read now.
//
// It returns (live, error):
//   - live=true when the PID is unchanged AND its start-ticks still match (a
//     single one is a different process that re-hijacked the PID).
//   - live=false when identity is established-but-not-alive (PID or ticks
//     differ), or when the lease phase is not "active".
//   - error when the kernel refuses to read the live identity at all — the
//     caller treats that as "not live", never a guess.
func (c *livenessChecker) check(claimedPID int, claimedStartTicks int64, livePID int, liveStartTicks int64, phase string) (bool, error) {
	if phase != LeasePhaseActive {
		return false, nil
	}
	if livePID == 0 {
		return false, nil // caller injected no live values (e.g. not-yet-granted)
	}
	if claimedPID != livePID {
		return false, nil
	}
	if claimedStartTicks != liveStartTicks {
		return false, nil
	}
	return true, nil
}
