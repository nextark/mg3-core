package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nextark/mg3-core/core/control/arbiter"
)

// The host-RAM ledger's measured truth (INV-arbiter-13): MemAvailable from
// /proc/meminfo and each holder's cgroup anon (memory.stat `anon`, never page
// cache). Every read is live, never cached: the arbiter rebuilds its ledger at
// each decision. An unreadable fact is an error, which the ledger counts as
// unknown (no fit, or a whole declaration reserved).

// meminfoPath is the kernel's memory summary.
const meminfoPath = "/proc/meminfo"

// hostRAMProbe builds the arbiter's probe over systemd's unit view and the
// unified cgroup tree.
func hostRAMProbe(show showUnitFunc, cgroups, meminfo string) arbiter.HostRAMProbe {
	return arbiter.HostRAMProbe{
		Available:    func() (int64, error) { return memAvailable(meminfo) },
		Anon:         func(unit string) (int64, error) { return unitAnon(show, cgroups, unit) },
		ExternalAnon: func() (int64, error) { return unitAnon(show, cgroups, comfySlice) },
	}
}

// memAvailable reads MemAvailable in bytes.
func memAvailable(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		rest, ok := strings.CutPrefix(line, "MemAvailable:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("meminfo: unreadable MemAvailable %q", line)
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("meminfo: %w", err)
		}
		return kb << 10, nil
	}
	return 0, fmt.Errorf("meminfo: no MemAvailable")
}

// unitAnon reads one unit's (or slice's) cgroup anon. A unit with no control
// group, or a cgroup that no longer exists, holds nothing; anything else that
// cannot be read is an error.
func unitAnon(show showUnitFunc, cgroups, unit string) (int64, error) {
	out, err := show(unit)
	if err != nil {
		return 0, err
	}
	group := parseShow(out)["ControlGroup"]
	if group == "" {
		return 0, nil
	}
	raw, err := os.ReadFile(filepath.Join(cgroups, group, "memory.stat"))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "anon "); ok {
			return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, fmt.Errorf("%s: memory.stat has no anon", unit)
}
