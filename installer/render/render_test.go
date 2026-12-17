package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/installer/units"
)

// The shipped kernel table, site and skeletons are the fixture baseline: these
// tests render the real pair and mutate copies only for the gap under test.
const (
	shippedTable     = "../units/manifest.json"
	shippedSite      = "../site.toml"
	shippedSkeletons = "../units/skeletons"
)

func mustTable(t *testing.T) *units.Table {
	t.Helper()
	tab, gaps := units.LoadTable(shippedTable)
	if len(gaps) > 0 {
		t.Fatalf("shipped manifest.json does not load: %v", gaps)
	}
	return tab
}

func mustSite(t *testing.T) *units.Site {
	t.Helper()
	s, gaps := units.LoadSite(shippedSite)
	if len(gaps) > 0 {
		t.Fatalf("shipped site.toml does not load: %v", gaps)
	}
	return s
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("cannot read rendered %s: %v", name, err)
	}
	return string(data)
}

// TestRenderDeterministicByteIdentical: the same table, site and skeletons
// produce byte-identical files, so rendering twice over one target is a no-op.
func TestRenderDeterministicByteIdentical(t *testing.T) {
	t.Parallel()
	tab, site := mustTable(t), mustSite(t)
	dirA, dirB := t.TempDir(), t.TempDir()
	if _, err := Render(tab, site, shippedSkeletons, dirA); err != nil {
		t.Fatalf("render A: %v", err)
	}
	if _, err := Render(tab, site, shippedSkeletons, dirB); err != nil {
		t.Fatalf("render B: %v", err)
	}
	for _, name := range []string{"mg3-control.service", "mg3-execution.service"} {
		a := readFile(t, dirA, name)
		b := readFile(t, dirB, name)
		if a != b {
			t.Errorf("%s differs between two renders (rendering is not deterministic)", name)
		}
	}
}

// TestRenderFillsKernelRows: each kernel unit renders from its row and skeleton
// with ExecStart and Restart filled and no leftover placeholder.
func TestRenderFillsKernelRows(t *testing.T) {
	t.Parallel()
	tab, site := mustTable(t), mustSite(t)
	dir := t.TempDir()
	written, err := Render(tab, site, shippedSkeletons, dir)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(written) != 2 {
		t.Errorf("rendered %d units, want the table's 2 service rows", len(written))
	}
	control := readFile(t, dir, "mg3-control.service")
	if !strings.Contains(control, "ExecStart=/opt/mg3/bin/mg3-control") {
		t.Errorf("mg3-control.service ExecStart not filled from its row:\n%s", control)
	}
	if !strings.Contains(control, "Restart=always") {
		t.Errorf("mg3-control.service Restart not filled from its row:\n%s", control)
	}
	execution := readFile(t, dir, "mg3-execution.service")
	if !strings.Contains(execution, "ExecStart=/opt/mg3/bin/mg3-execution") {
		t.Errorf("mg3-execution.service ExecStart not filled from its row:\n%s", execution)
	}
	for _, name := range []string{"mg3-control.service", "mg3-execution.service"} {
		text := readFile(t, dir, name)
		if strings.Contains(text, "{{") || strings.Contains(text, "}}") {
			t.Errorf("%s leaked a placeholder into rendered text:\n%s", name, text)
		}
	}
}

// TestRenderIdempotentOverSameTarget: a second render over the same target
// leaves the tree byte-identical (install is a literal no-op on re-run).
func TestRenderIdempotentOverSameTarget(t *testing.T) {
	t.Parallel()
	tab, site := mustTable(t), mustSite(t)
	dir := t.TempDir()
	if _, err := Render(tab, site, shippedSkeletons, dir); err != nil {
		t.Fatalf("first render: %v", err)
	}
	before := map[string]string{}
	for _, name := range []string{"mg3-control.service", "mg3-execution.service"} {
		before[name] = readFile(t, dir, name)
	}
	if _, err := Render(tab, site, shippedSkeletons, dir); err != nil {
		t.Fatalf("second render: %v", err)
	}
	for name, want := range before {
		if got := readFile(t, dir, name); got != want {
			t.Errorf("%s changed on re-render (not idempotent)", name)
		}
	}
}

// TestRenderRefusesEtcTargets: rendering never writes under /etc (the
// live-system boundary); a target there is refused by name.
func TestRenderRefusesEtcTargets(t *testing.T) {
	t.Parallel()
	tab, site := mustTable(t), mustSite(t)
	_, err := Render(tab, site, shippedSkeletons, "/etc/systemd/system")
	if err == nil {
		t.Fatal("render into /etc/systemd/system was accepted; it must be refused")
	}
	if !strings.Contains(err.Error(), "/etc") {
		t.Errorf("refusal does not name /etc: %v", err)
	}
}

// TestRenderSkeletonRowMismatchFails: a skeleton with no matching row (or a row
// with no skeleton) fails the render naming the unit, never a half-rendered
// target.
func TestRenderSkeletonRowMismatchFails(t *testing.T) {
	t.Parallel()
	tab, site := mustTable(t), mustSite(t)
	skel := t.TempDir()
	// Only one of the two required skeletons: the other row has no skeleton.
	data, err := os.ReadFile(filepath.Join(shippedSkeletons, "mg3-control.service"))
	if err != nil {
		t.Fatalf("cannot read control skeleton: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skel, "mg3-control.service"), data, 0o644); err != nil {
		t.Fatalf("cannot stage skeleton: %v", err)
	}
	_, err = Render(tab, site, skel, t.TempDir())
	if err == nil {
		t.Fatal("render with a missing skeleton was accepted; it must fail")
	}
}
