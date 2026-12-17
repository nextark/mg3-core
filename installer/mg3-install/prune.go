package main

// Install prunes what the table no longer names. The install owns exactly what
// it wrote: every run records the table-driven files it placed — each staged
// unit — in the staged roster, and the next run removes the recorded files the
// table no longer produces, naming each. A file the installer never recorded (a
// foreign unit in dist/, a built Go stem, a `*.rollback-*`) is never in a
// roster and so never removed. First run (no roster): record, remove nothing.
// Idempotent: a second run removes nothing. The root-owned copies under
// /etc/systemd/system are the root step's to report, never removed here.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nextark/mg3-core/installer/units"
)

// distStagedRoster is the record of the table-driven files the last install
// placed, one host path per line, sorted.
const distStagedRoster = hostDistDir + "/staged.roster"

// rosterPrefixes are the only directories a roster line may name a file in:
// what install writes per row. A line outside them is refused, never removed.
var rosterPrefixes = []string{distUnitsDir + "/", distUserUnits + "/", units.ExecPrefix}

// installStems is every stem install writes, as host paths. The kernel's table
// is go-cmd only (the two kernel binaries the operator builds to the prefix),
// so the install path writes no stems — this is empty, kept as the seam the
// roster record and prune walk share.
func installStems() []string {
	return nil
}

// previousRoster reads the last install's record (absent = empty, the first
// run) and fences every line. It runs before the first write, so a malformed
// roster fails the install with nothing written or removed.
func (a *app) previousRoster() ([]string, error) {
	data, err := os.ReadFile(filepath.Join(a.root, filepath.Clean(distStagedRoster)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", distStagedRoster, err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		if !inRosterPrefix(line) {
			return nil, fmt.Errorf("%s names %q, outside what install writes — refusing to remove it", distStagedRoster, line)
		}
		out = append(out, line)
	}
	return out, nil
}

// pruneRetired removes every recorded file the current install no longer
// places, naming each, and returns the new roster's bytes for the caller to
// stage.
func (a *app) pruneRetired(prev, placed []string) ([]byte, error) {
	sort.Strings(placed)
	now := map[string]bool{}
	for _, p := range placed {
		now[p] = true
	}
	for _, p := range prev {
		if now[p] {
			continue
		}
		switch err := os.Remove(filepath.Join(a.root, filepath.Clean(p))); {
		case err == nil:
			fmt.Fprintf(a.outw, "removed %s (row retired)\n", p)
		case errors.Is(err, os.ErrNotExist):
		default:
			return nil, fmt.Errorf("cannot remove retired %s: %w", p, err)
		}
	}
	return []byte(strings.Join(placed, "\n") + "\n"), nil
}

// inRosterPrefix fences a roster line: a plain file name directly inside one
// of the directories install writes per row.
func inRosterPrefix(p string) bool {
	for _, prefix := range rosterPrefixes {
		name, ok := strings.CutPrefix(p, prefix)
		if ok && name != "" && !strings.Contains(name, "/") && name != "." && name != ".." {
			return true
		}
	}
	return false
}
