package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// The excluded units' residency truth (the arbiter's host-RAM exclusion,
// hostlock.go): the port of the original's host_memory.stopped. Only a positive
// proof reads stopped: a known-absent or inactive unit, no main PID, and a
// drained cgroup. Anything else, unreadable included, reads resident.

// unitShowTimeout bounds one read-only systemctl query.
const unitShowTimeout = 5 * time.Second

// cgroupRoot is the unified cgroup mount.
const cgroupRoot = "/sys/fs/cgroup"

// showUnitFunc reads one unit's properties (a seam for tests).
type showUnitFunc func(unit string) (string, error)

// showUnit is the production read. It needs no privilege.
func showUnit(unit string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unitShowTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "show", unit,
		"--property=LoadState,ActiveState,MainPID,ControlGroup").Output()
	return string(out), err
}

// showUnitsFunc reads several units' properties in one query: one answer per
// unit, in the order asked (a seam for tests).
type showUnitsFunc func(units ...string) ([]string, error)

// showUnits is the production read of several units: ONE systemctl call, whose
// answer is one blank-line-separated block per unit in argument order (a
// property is never printed as a blank line). The arbiter asks it under its
// lock: one fork per question, not one per unit (2026-11-25, session mg3-8e: five
// forks per card per queue view held the lock ~80 ms).
func showUnits(units ...string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unitShowTimeout)
	defer cancel()
	args := append([]string{"show"}, units...)
	args = append(args, "--property=LoadState,ActiveState,MainPID,ControlGroup")
	out, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	if err != nil {
		return nil, err
	}
	return showBlocks(string(out), len(units))
}

// showBlocks splits a multi-unit systemctl show answer into its n blocks. Any
// other count is an error (the caller reads unreadable as resident).
func showBlocks(out string, n int) ([]string, error) {
	blocks := strings.Split(strings.Trim(out, "\n"), "\n\n")
	if len(blocks) != n {
		return nil, fmt.Errorf("systemctl show answered %d blocks for %d units", len(blocks), n)
	}
	return blocks, nil
}

// excludedResidencyProbe reports the first host-RAM-excluded managed runtime
// whose unit is not positively stopped ("" = all stopped, deterministic order).
// All the excluded units are read in one query.
func excludedResidencyProbe(reg *config.Registry, show showUnitsFunc) func() (string, error) {
	var keys, names []string
	units := reg.ManagedUnits()
	for key := range units {
		if m, ok := reg.Model(key); ok && m.HostRAMExclusion() {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		names = append(names, units[key].Name)
	}
	return func() (string, error) {
		if len(names) == 0 {
			return "", nil
		}
		outs, err := show(names...)
		if err != nil {
			return "", err
		}
		for i, key := range keys {
			if !unitStopped(outs[i], cgroupRoot) {
				return key, nil
			}
		}
		return "", nil
	}
}

// comfyUnits are Comfy's two real services and comfySlice holds all its processes.
// The slice must match system/excluded_runtime/admit's, which finds the Comfy services on a
// an excluded runtime unit's cards by it and keeps those down once the unit starts (pinned by
// tests/contracts/config_profile_s_test.go). This shutdown is the one action mg3 takes
// on Persona-A's units, on the operator's ruling.
var comfyUnits = []string{"mg3-persona_a-render-backend-primary.service", "mg3-persona_a-render-backend-fallback.service"}

const comfySlice = "mg3-persona_a-comfy.slice"

// comfyUp reports whether Comfy is anything but positively down. A masked unit
// counts as down when it has stopped: that is how the preflight leaves it. The
// two services and the slice that holds their processes are asked in ONE
// `systemctl show` (7048575f's one-fork-per-question pattern; before it this
// probe forked once per unit — three forks per ask, under the arbiter's lock
// since it is the external-eviction up seam). The answer is unchanged: up if
// any service is not positively stopped (masked-stopped counts as down) or the
// slice's cgroup is populated; down only when both services are stopped and the
// slice has drained.
func comfyUp(show showUnitsFunc, cgroups string) func() (bool, error) {
	return func() (bool, error) {
		asked := append(append([]string{}, comfyUnits...), comfySlice)
		outs, err := show(asked...)
		if err != nil {
			return true, err
		}
		for _, block := range outs[:len(comfyUnits)] {
			if !unitStopped(strings.Replace(block, "LoadState=masked", "LoadState=loaded", 1), cgroups) {
				return true, nil
			}
		}
		// A slice stays active with no members, so only its cgroup answers.
		fields := parseShow(outs[len(comfyUnits)])
		if group := fields["ControlGroup"]; group != "" {
			return !cgroupDrained(cgroups, group), nil
		}
		return false, nil
	}
}

// comfyStopBound covers Comfy's own stop timeout (30 s per service) plus margin.
const comfyStopBound = 90 * time.Second

// stopComfy shuts Comfy down through the sanctioned helper. A failure is logged and
// Comfy then reads as up, so the exclusion keeps refusing.
func stopComfy() { stopComfyUnits(comfyUnits) }

// stopComfyUnits stops the named Comfy services through the sanctioned helper.
func stopComfyUnits(units []string) {
	ctx, cancel := context.WithTimeout(context.Background(), comfyStopBound)
	defer cancel()
	args := append([]string{"-n", "/usr/local/libexec/mg3-appctl", "stop"}, units...)
	out, err := exec.CommandContext(ctx, "sudo", args...).CombinedOutput()
	log.Printf("comfy_shutdown_for_profile_s units=%s err=%v output=%q", strings.Join(units, ","), err, strings.TrimSpace(string(out)))
}

// comfyOnCards names the Comfy services computing on the cards (the per-card
// eviction, 2026-11-17): per card the driver's compute processes, then each
// process's cgroup; a process under comfySlice belongs to the service the next
// path component names. It is the an excluded runtime preflight's discovery rule for its
// profile's cards (system/excluded_runtime/admit comfy.go, c2bf72c), read here for the
// cards one grant needs. A process outside the slice is not Comfy's and names
// nothing (the arbiter's GPU-work gate answers for it); a service that is not
// one of comfyUnits, or anything unreadable, is an error: unknown is up and
// stops nothing.
func comfyOnCards(reg *config.Registry, run smiRunFunc, readFile func(string) ([]byte, error), cards []string) ([]string, error) {
	seen := map[string]bool{}
	var units []string
	for _, id := range cards {
		c, ok := reg.Card(id)
		if !ok || c.UUID() == "" {
			return nil, fmt.Errorf("comfy: card %q has no GPU uuid", id)
		}
		ctx, cancel := context.WithTimeout(context.Background(), smiTimeout)
		out, err := run(ctx, "nvidia-smi", "--query-compute-apps=pid", "--format=csv,noheader", "--id="+c.UUID())
		cancel()
		if err != nil {
			return nil, err
		}
		for _, pid := range strings.Fields(string(out)) {
			raw, err := readFile("/proc/" + pid + "/cgroup")
			if err != nil {
				return nil, fmt.Errorf("comfy: the cgroup of compute process %s is unreadable: %w", pid, err)
			}
			unit, err := comfyServiceOf(string(raw))
			if err != nil {
				return nil, fmt.Errorf("comfy: compute process %s: %w", pid, err)
			}
			if unit != "" && !seen[unit] {
				seen[unit] = true
				units = append(units, unit)
			}
		}
	}
	sort.Strings(units)
	return units, nil
}

// comfyServiceOf reads a /proc/<pid>/cgroup (the unified "0::" line): the Comfy
// service the process runs in, "" for a process outside comfySlice.
func comfyServiceOf(raw string) (string, error) {
	for _, line := range strings.Split(raw, "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		parts := strings.Split(path, "/")
		for i, part := range parts {
			if part != comfySlice {
				continue
			}
			if i+1 < len(parts) && slices.Contains(comfyUnits, parts[i+1]) {
				return parts[i+1], nil
			}
			return "", fmt.Errorf("it is in %s but in no known Comfy service (%s)", comfySlice, path)
		}
		return "", nil
	}
	return "", fmt.Errorf("its cgroup is unreadable (%q)", raw)
}

// comfyOn reports whether Comfy computes on any of the cards (an error reads
// up, the arbiter's unknown).
func comfyOn(reg *config.Registry, run smiRunFunc, readFile func(string) ([]byte, error)) func(cards []string) (bool, error) {
	return func(cards []string) (bool, error) {
		units, err := comfyOnCards(reg, run, readFile, cards)
		return err != nil || len(units) > 0, err
	}
}

// stopComfyOn stops only the Comfy services computing on the cards. A
// discovery failure is logged and stops nothing; Comfy then reads up there.
func stopComfyOn(reg *config.Registry, run smiRunFunc, readFile func(string) ([]byte, error), stop func(units []string)) func(cards []string) {
	return func(cards []string) {
		units, err := comfyOnCards(reg, run, readFile, cards)
		if err != nil {
			log.Printf("comfy_shutdown_for_profile_s cards=%s err=%v", strings.Join(cards, ","), err)
			return
		}
		if len(units) > 0 {
			stop(units)
		}
	}
}

func parseShow(show string) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(show, "\n") {
		if name, value, ok := strings.Cut(line, "="); ok {
			fields[name] = strings.TrimSpace(value)
		}
	}
	return fields
}

// cgroupDrained reads a cgroup's populated flag; a missing cgroup is drained and
// an unreadable one is not.
func cgroupDrained(cgroups, group string) bool {
	events, err := os.ReadFile(filepath.Join(cgroups, group, "cgroup.events"))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(events), "\n") {
		if strings.TrimSpace(line) == "populated 0" {
			return true
		}
	}
	return false
}

// unitStopped applies the positive stopped proof to one `systemctl show` answer.
func unitStopped(show, cgroups string) bool {
	fields := parseShow(show)
	if load := fields["LoadState"]; load != "loaded" && load != "not-found" {
		return false
	}
	if active := fields["ActiveState"]; active != "inactive" && active != "failed" {
		return false
	}
	if fields["MainPID"] != "0" {
		return false
	}
	group := fields["ControlGroup"]
	return group == "" || cgroupDrained(cgroups, group)
}
