package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

func TestUnitStoppedNeedsPositiveProof(t *testing.T) {
	t.Parallel()
	cgroups := t.TempDir()
	write := func(group, body string) {
		dir := filepath.Join(cgroups, group)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("aigpu.slice/full", "populated 1\nfrozen 0\n")
	write("aigpu.slice/empty", "populated 0\nfrozen 0\n")
	cases := map[string]struct {
		show string
		want bool
	}{
		"inactive":        {"LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=\n", true},
		"failed":          {"LoadState=loaded\nActiveState=failed\nMainPID=0\nControlGroup=\n", true},
		"not installed":   {"LoadState=not-found\nActiveState=inactive\nMainPID=0\nControlGroup=\n", true},
		"drained group":   {"LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=/aigpu.slice/empty\n", true},
		"group gone":      {"LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=/aigpu.slice/gone\n", true},
		"active":          {"LoadState=loaded\nActiveState=active\nMainPID=7\nControlGroup=/aigpu.slice/full\n", false},
		"stopping":        {"LoadState=loaded\nActiveState=deactivating\nMainPID=7\nControlGroup=/aigpu.slice/full\n", false},
		"starting":        {"LoadState=loaded\nActiveState=activating\nMainPID=0\nControlGroup=\n", false},
		"leftover procs":  {"LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=/aigpu.slice/full\n", false},
		"a leftover main": {"LoadState=loaded\nActiveState=inactive\nMainPID=9\nControlGroup=\n", false},
		"masked":          {"LoadState=masked\nActiveState=inactive\nMainPID=0\nControlGroup=\n", false},
		"empty answer":    {"", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := unitStopped(tc.show, cgroups); got != tc.want {
				t.Fatalf("unitStopped = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExcludedResidencyProbeOfTheDeployedRegistry(t *testing.T) {
	t.Parallel()
	reg, err := config.Load(filepath.Join("..", "..", "..", "example-registry"))
	if err != nil {
		t.Fatal(err)
	}
	// The probe reads only the host-RAM-excluded managed units. With no excluded
	// runtime (the an excluded runtime retirement of 2026-12-07 emptied the class) the probe
	// has no subject and answers "" with no error; the per-unit and
	// unreadable-unit assertions below are vacuous and skipped.
	excluded := 0
	for key := range reg.ManagedUnits() {
		if m, ok := reg.Model(key); ok && m.HostRAMExclusion() {
			excluded++
		}
	}
	if excluded == 0 {
		t.Skip("the deployed config has no host-RAM-excluded managed unit; the residency probe has no subject (the an excluded runtime retirement of 2026-12-07 emptied the class)")
	}
	const stopped = "LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=\n"
	loaded := ""
	probe := excludedResidencyProbe(reg, perUnit(func(unit string) (string, error) {
		if unit == loaded {
			return "LoadState=loaded\nActiveState=active\nMainPID=7\n", nil
		}
		return stopped, nil
	}))
	if got, err := probe(); err != nil || got != "" {
		t.Fatalf("all stopped = %q, %v", got, err)
	}
	for key, u := range reg.ManagedUnits() {
		loaded = u.Name
		want := ""
		if m, ok := reg.Model(key); ok && m.HostRAMExclusion() {
			want = key
		}
		if got, err := probe(); err != nil || got != want {
			t.Fatalf("%s loaded: probe = %q, %v, want %q (only an excluded unit fences the host)", u.Name, got, err, want)
		}
	}
	failing := excludedResidencyProbe(reg, perUnit(func(string) (string, error) { return "", errors.New("no systemd") }))
	if _, err := failing(); err == nil && len(reg.ManagedUnits()) > 0 {
		t.Fatal("an unreadable unit must surface, so the arbiter refuses")
	}
}

// perUnit answers a multi-unit query one unit at a time (the tests' fakes).
func perUnit(show showUnitFunc) showUnitsFunc {
	return func(units ...string) ([]string, error) {
		out := make([]string, 0, len(units))
		for _, u := range units {
			o, err := show(u)
			if err != nil {
				return nil, err
			}
			out = append(out, o)
		}
		return out, nil
	}
}

// The multi-unit answer splits into one block per unit, in order; a slice's
// block lacks MainPID, and a count that does not match is an error, never a
// misread unit.
func TestShowBlocksSplitsOneBlockPerUnit(t *testing.T) {
	t.Parallel()
	out := "LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=\n\nLoadState=loaded\nActiveState=active\nControlGroup=/a.slice\n"
	blocks, err := showBlocks(out, 2)
	if err != nil || len(blocks) != 2 || !strings.Contains(blocks[0], "ActiveState=inactive") || !strings.Contains(blocks[1], "ActiveState=active") {
		t.Fatalf("blocks = %q, %v", blocks, err)
	}
	if _, err := showBlocks(out, 3); err == nil {
		t.Fatal("two blocks for three units must be an error")
	}
}

// The production read against the host's own systemd answers one block per
// unit asked (skipped without systemctl).
func TestShowUnitsAnswersEachUnitInOrder(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("no systemctl")
	}
	blocks, err := showUnits("mg3-no-such-unit-a.service", "mg3-no-such-unit-b.service")
	if err != nil {
		t.Skipf("systemctl unusable here: %v", err)
	}
	for i, b := range blocks {
		if !unitStopped(b, t.TempDir()) {
			t.Fatalf("block %d of a missing unit reads not stopped: %q", i, b)
		}
	}
}

func TestComfyUpNeedsBothServicesDownAndTheSliceDrained(t *testing.T) {
	t.Parallel()
	cgroups := t.TempDir()
	slice := filepath.Join(cgroups, "mg3.slice", "comfy.slice")
	if err := os.MkdirAll(slice, 0o755); err != nil {
		t.Fatal(err)
	}
	setPopulated := func(n string) {
		if err := os.WriteFile(filepath.Join(slice, "cgroup.events"), []byte("populated "+n+"\nfrozen 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const down = "LoadState=loaded\nActiveState=inactive\nMainPID=0\nControlGroup=\n"
	sliceShow := "LoadState=loaded\nActiveState=active\nControlGroup=/mg3.slice/comfy.slice\n"
	serving := ""
	var showCalls int
	show := func(units ...string) ([]string, error) {
		// ONE systemctl call answers every unit (the 7048575f pattern): the
		// pin counts the calls, so a regression to one-fork-per-unit shows.
		showCalls++
		out := make([]string, 0, len(units))
		for _, unit := range units {
			switch {
			case unit == comfySlice:
				out = append(out, sliceShow)
			case unit == serving:
				out = append(out, "LoadState=loaded\nActiveState=active\nMainPID=7\nControlGroup=\n")
			default:
				out = append(out, down)
			}
		}
		return out, nil
	}
	up := comfyUp(show, cgroups)

	setPopulated("0")
	if got, err := up(); err != nil || got {
		t.Fatalf("all down: up = %v, %v", got, err)
	}
	for _, unit := range comfyUnits {
		serving = unit
		if got, _ := up(); !got {
			t.Fatalf("%s running must read up", unit)
		}
	}
	serving = ""
	setPopulated("1")
	if got, _ := up(); !got {
		t.Fatal("a populated slice must read up, whatever the units say")
	}

	masked := comfyUp(func(units ...string) ([]string, error) {
		out := make([]string, 0, len(units))
		for _, unit := range units {
			if unit == comfySlice {
				out = append(out, "ControlGroup=\n")
				continue
			}
			out = append(out, "LoadState=masked\nActiveState=inactive\nMainPID=0\nControlGroup=\n")
		}
		return out, nil
	}, cgroups)
	if got, _ := masked(); got {
		t.Fatal("a stopped, masked Comfy is down: that is how the preflight leaves it")
	}
	failing := comfyUp(func(...string) ([]string, error) {
		return nil, errors.New("no systemd")
	}, cgroups)
	if got, err := failing(); !got || err == nil {
		t.Fatalf("unknown must surface as up: %v, %v", got, err)
	}
	// THE K3 PIN: every up() call asks all three units in ONE systemctl
	// (showCalls advanced once per up() call; the old per-unit code advanced
	// it up to three times and early-returned after the first running unit).
	// The `up` instance's show closure is called 4x: all-down, service-1
	// running, service-2 running, populated slice.
	if showCalls != 4 {
		t.Fatalf("systemctl calls = %d, want 4 (one per up() call, all units in each — not one per unit)", showCalls)
	}
}
