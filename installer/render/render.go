// Package render turns the one unit table (installer/units/manifest.json) and
// its skeletons (installer/units/skeletons/) into systemd unit text. It is the
// only renderer in the system (rows carry rendered_by: installer/render —
// INV-installer-2) and it only ever writes into a caller-named target
// directory: rendering is build work, never installation. It refuses to write
// under /etc (the live-system boundary), and mg3-install owns the separate,
// operator-run step that places rendered bytes on a host.
//
// Rendering is deterministic and idempotent: the same table, site and
// skeletons produce byte-identical files, so rendering twice over one target
// is a no-op on the tree. A skeleton is filled from exactly one row — name,
// the row's binary or submit entry, restart policy, and its external-dep
// ordering (dep names resolved through site.toml [[external]] unit names) for
// service rows; the paired oneshot and the carried schedule for timer rows.
// Every placeholder is resolved or rendering fails naming the skeleton and the
// placeholder; an unknown placeholder is a gap, never literal text in a unit
// file.
package render

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nextark/mg3-core/installer/units"
)

// ExecPrefix is where a row's executable is expected to live on the target
// host, named after the unit: mg3-control.service runs the kernel tree/bin/mg3-control.
// Service stems live under the checkout's own the kernel tree/bin, owned by the normal
// user and read by the service account — no root build, no root pip, no
// root-owned service code. Stems are provisioned unprivileged (the operator
// builds the Go stems to this prefix; mg3-install verifies them). The one
// definition lives beside the `provisioned` registry (units.ExecPrefix); this
// alias keeps the render vocabulary's call sites readable — one convention, one
// owner.
const ExecPrefix = units.ExecPrefix

// The closed placeholder set a skeleton may carry. exec_start and restart are
// inline values; deps_after_line, deps_wants_line and schedule_lines are
// whole-line values that render to one or more lines or none (an empty line is
// dropped, never left blank). A service skeleton carries exec_start/restart;
// a timer skeleton carries unit_line/schedule_lines.
const (
	phExecStart      = "exec_start"
	phRestart        = "restart"
	phUnitLine       = "unit_line"
	phDepsAfterLine  = "deps_after_line"
	phDepsWantsLine  = "deps_wants_line"
	phScheduleLines  = "schedule_lines"
	fullLineDepsAft  = "{{" + phDepsAfterLine + "}}"
	fullLineDepsWant = "{{" + phDepsWantsLine + "}}"
	fullLineSchedule = "{{" + phScheduleLines + "}}"
)

// placeholder matches any {{...}} token left after substitution.
var placeholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)

// Render writes one rendered unit file per unit row (service or timer) of t
// into dir, filling the matching skeleton from skeletonDir. It returns the
// written file names (sorted). External rows are declared, not owned: they are
// never rendered.
// Rendering fails — before writing anything — on an invalid table/site pair, a
// skeleton↔row mismatch, an unresolvable placeholder, or a target directory
// that is (or lives under) the live /etc.
func Render(t *units.Table, s *units.Site, skeletonDir, dir string) ([]string, error) {
	if err := refuseSourceOverlap(skeletonDir, dir); err != nil {
		return nil, err
	}
	skeletons, err := loadSkeletons(skeletonDir)
	if err != nil {
		return nil, err
	}
	return RenderFrom(t, s, skeletons, dir)
}

// RenderFrom is Render with the skeletons already in memory (the compiled-in
// set mg3-install ships). The rendering rules are identical and owned here:
// one file per unit row, deterministic, every placeholder resolved or the
// render fails naming it, and never a write under the live /etc.
func RenderFrom(t *units.Table, s *units.Site, skeletons map[string]string, dir string) ([]string, error) {
	if t == nil || s == nil {
		return nil, fmt.Errorf("render: unit table and site declarations are both required")
	}
	if gaps := units.Validate(t, s); len(gaps) > 0 {
		return nil, fmt.Errorf("render: the table does not validate, refusing to render:\n%s", gapText(gaps))
	}
	if err := refuseLiveDir(dir); err != nil {
		return nil, err
	}
	if err := matchSkeletons(t, skeletons); err != nil {
		return nil, err
	}
	depUnits := externalUnitMap(s)

	// Fill every unit first: a bad skeleton fails the render before a single
	// file exists, never leaving a half-rendered target behind.
	type rendered struct{ name, text string }
	var files []rendered
	for _, e := range t.Entries {
		if e.Kind != units.KindService && e.Kind != units.KindTimer {
			continue
		}
		text, err := fill(t, e, skeletons[e.Name], depUnits)
		if err != nil {
			return nil, err
		}
		files = append(files, rendered{e.Name, text})
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("render: cannot create target directory %q: %w", dir, err)
	}
	var written []string
	for _, f := range files {
		out := filepath.Join(dir, f.name)
		if err := os.WriteFile(out, []byte(f.text), 0o644); err != nil {
			return nil, fmt.Errorf("render: cannot write %q: %w", out, err)
		}
		written = append(written, f.name)
	}
	sort.Strings(written)
	return written, nil
}

// fill resolves one skeleton against its row. Every placeholder must resolve:
// a leftover {{...}} (or a stray brace pair) fails naming the skeleton and the
// token instead of leaking template text into a unit file.
func fill(t *units.Table, e units.Entry, skeleton string, depUnits map[string]string) (string, error) {
	deps := make([]string, 0, len(e.ExternalDeps))
	for _, dep := range e.ExternalDeps {
		u, ok := depUnits[dep]
		if !ok {
			return "", fmt.Errorf("render: unit %q: external dep %q has no resolvable unit name", e.Name, dep)
		}
		if strings.Contains(u, "*") {
			return "", fmt.Errorf("render: unit %q: external dep %q records wildcard unit %q — a wildcard cannot order a unit", e.Name, dep, u)
		}
		deps = append(deps, u)
	}
	after, wants := "", ""
	if len(deps) > 0 {
		joined := strings.Join(deps, " ")
		after = "After=" + joined
		wants = "Wants=" + joined
	}

	lines := strings.Split(skeleton, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		switch strings.TrimSpace(line) {
		case fullLineDepsAft:
			if after != "" {
				kept = append(kept, after)
			}
			continue
		case fullLineDepsWant:
			if wants != "" {
				kept = append(kept, wants)
			}
			continue
		case fullLineSchedule:
			kept = append(kept, scheduleLines(e)...)
			continue
		}
		kept = append(kept, line)
	}
	text := strings.Join(kept, "\n")

	var inline [][2]string
	switch e.Kind {
	case units.KindTimer:
		inline = append(inline, [2]string{
			"{{" + phUnitLine + "}}", "Unit=" + units.UnitStem(e.Name) + ".service"})
	case units.KindService:
		stem := units.UnitStem(e.Name)
		execStart := t.ExecPath(stem)
		if len(e.Exec) > 0 {
			// The timer-backed oneshot: the row's submit entry argv, argv[0]
			// a provisioned stem (a root helper's root-owned copy for the
			// privileged row that runs one).
			execStart = t.ExecPath(e.Exec[0])
			if len(e.Exec) > 1 {
				execStart += " " + strings.Join(e.Exec[1:], " ")
			}
		}
		inline = append(inline,
			[2]string{"{{" + phExecStart + "}}", execStart},
			[2]string{"{{" + phRestart + "}}", e.Restart})
	}
	for _, kv := range inline {
		text = strings.ReplaceAll(text, kv[0], kv[1])
	}

	if m := placeholder.FindString(text); m != "" {
		return "", fmt.Errorf("render: unit %q skeleton carries unresolvable placeholder %s", e.Name, m)
	}
	if strings.Contains(text, "{{") || strings.Contains(text, "}}") {
		return "", fmt.Errorf("render: unit %q skeleton carries a malformed placeholder brace pair", e.Name)
	}
	return text, nil
}

// loadSkeletons reads every file in skeletonDir keyed by name.
func loadSkeletons(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("render: cannot read skeleton directory %q: %w", dir, err)
	}
	out := map[string]string{}
	for _, de := range entries {
		if de.IsDir() {
			return nil, fmt.Errorf("render: skeleton directory %q contains directory %q — skeletons are flat files named as their unit", dir, de.Name())
		}
		data, err := os.ReadFile(filepath.Join(dir, de.Name()))
		if err != nil {
			return nil, fmt.Errorf("render: cannot read skeleton %q: %w", de.Name(), err)
		}
		out[de.Name()] = string(data)
	}
	return out, nil
}

// matchSkeletons enforces the skeleton↔row bijection the acceptance asks for:
// every rendered unit row (service or timer) rendered, every render traceable
// to exactly one row, no unit outside the table.
func matchSkeletons(t *units.Table, skeletons map[string]string) error {
	rows := map[string]bool{}
	for _, e := range t.Entries {
		if e.Kind != units.KindService && e.Kind != units.KindTimer {
			continue
		}
		rows[e.Name] = true
		if _, ok := skeletons[e.Name]; !ok {
			return fmt.Errorf("render: unit %q has no skeleton (every unit row needs exactly one)", e.Name)
		}
	}
	names := make([]string, 0, len(skeletons))
	for name := range skeletons {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !rows[name] {
			return fmt.Errorf("render: skeleton %q has no row in the unit table — no unit outside the table", name)
		}
	}
	return nil
}

// scheduleLines renders one timer row's schedule to unit lines in a fixed
// order (a schedule is data; the rendering is deterministic): the firing
// directives first, then jitter/accuracy, then persistence. Empty fields
// render nothing.
func scheduleLines(e units.Entry) []string {
	s := e.Schedule
	if s == nil {
		return nil
	}
	var out []string
	for _, kv := range [][2]string{
		{"OnCalendar=", s.OnCalendar},
		{"OnBootSec=", s.OnBootSec},
		{"OnActiveSec=", s.OnActiveSec},
		{"OnUnitActiveSec=", s.OnUnitActiveSec},
		{"OnUnitInactiveSec=", s.OnUnitInactiveSec},
		{"RandomizedDelaySec=", s.RandomizedDelaySec},
		{"AccuracySec=", s.AccuracySec},
	} {
		if kv[1] != "" {
			out = append(out, kv[0]+kv[1])
		}
	}
	if s.Persistent != nil {
		out = append(out, "Persistent="+strconv.FormatBool(*s.Persistent))
	}
	return out
}

// externalUnitMap resolves each external dep's name to the unit name site.toml
// records for it. The map is only consulted for deps a rendered row actually
// references (fill): a declared-but-unused dep may legitimately record a
// wildcard family name, while a wildcard cannot order a unit.
func externalUnitMap(s *units.Site) map[string]string {
	out := map[string]string{}
	for _, e := range s.External {
		out[e.Name] = e.Units
	}
	return out
}

// refuseLiveDir is the live-system boundary: rendering builds files for a
// caller-named target, it never writes /etc or anything under it.
func refuseLiveDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("render: target directory is required")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("render: target directory %q is not absolute", dir)
	}
	clean := filepath.Clean(dir)
	if clean == "/etc" || strings.HasPrefix(clean, "/etc"+string(filepath.Separator)) {
		return fmt.Errorf("render: refusing to render into %q — /etc is installation, and rendering never installs (mg3-install owns placement)", dir)
	}
	return nil
}

// refuseSourceOverlap keeps the skeletons intact: a target equal to (or inside)
// the skeleton source would overwrite the very files rendering reads.
func refuseSourceOverlap(skeletonDir, dir string) error {
	if skeletonDir == "" {
		return fmt.Errorf("render: skeleton directory is required")
	}
	src := filepath.Clean(skeletonDir)
	dst := filepath.Clean(dir)
	if dst == src || strings.HasPrefix(dst, src+string(filepath.Separator)) {
		return fmt.Errorf("render: target directory %q is inside the skeleton source %q — rendering would overwrite its own inputs", dir, skeletonDir)
	}
	return nil
}

func gapText(gaps []units.Gap) string {
	var b strings.Builder
	for _, g := range gaps {
		b.WriteString(g.String())
		b.WriteString("\n")
	}
	return b.String()
}
