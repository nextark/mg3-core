package units

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Gap is one exact reason a manifest fails. File names the manifest; Gap names
// the precise problem — a validator that says only "invalid" hides the fix.
// The JSON spelling is the installer's validation report shape
// ({"ok", "gaps": [{"file", "gap"}]}, docs/contracts/installer.md INV-installer-3).
type Gap struct {
	File string `json:"file"`
	Gap  string `json:"gap"`
}

func (g Gap) String() string { return g.File + ": " + g.Gap }

const (
	fileTable = "manifest.json"
	fileSite  = "site.toml"
)

// CodeRoot is where this checkout deploys its code on the host (the prefix
// mg3-system's default site path encodes: /opt/github.com/nextark/mg3-core/installer/site.toml). It
// is the one non-site root a submit-entry argv may name (e.g. the derived
// index's corpus); every other absolute path in an argv is runtime state and
// must live under site.toml's declared root.
const CodeRoot = "/opt/mg3"

// serviceName matches the one unit naming shape the table carries: a bare
// lowercase name and .service. timerName is its deliberate twin for the
// timer-backed jobs (docs/contracts/installer.md INV-installer-2 amendment):
// one table, two rendered unit shapes, one naming grammar.
var (
	serviceName = regexp.MustCompile(`^[a-z0-9-]+\.service$`)
	// helperUnitName is the shape the helper's grants interpolate: a service or a timer.
	helperUnitName = regexp.MustCompile(`^[a-z0-9-]+\.(service|timer)$`)
	timerName      = regexp.MustCompile(`^[a-z0-9-]+\.timer$`)
	stemName       = regexp.MustCompile(`^[a-z0-9-]+$`)
)

// ownerPlanes is the home a registered owner may come from: mg3 core. The
// installer itself renders units but owns none, and an external dep is never an
// owner here. A deployment that runs services beside the kernel registers them
// under its own owners and extends this list with its homes.
var ownerPlanes = []string{"core"}

// Validate checks the unit table and the site declarations, alone and against
// each other. It returns every gap found; the real pair must validate clean.
func Validate(t *Table, s *Site) []Gap {
	var gaps []Gap
	if t == nil {
		return []Gap{{File: fileTable, Gap: "no unit table loaded"}}
	}
	if s == nil {
		return []Gap{{File: fileSite, Gap: "no site manifest loaded"}}
	}
	gaps = append(gaps, validateOwners(t)...)
	gaps = append(gaps, validateProvisioned(t)...)
	gaps = append(gaps, validateEntries(t, s)...)
	gaps = append(gaps, validatePairs(t)...)
	gaps = append(gaps, validateRequiredUnits(t)...)
	gaps = append(gaps, validateGapList(t)...)
	gaps = append(gaps, validateSite(s)...)
	return gaps
}

// Check loads both manifests from disk and validates them: the one entrypoint
// install-time validation calls.
func Check(tablePath, sitePath string) []Gap {
	t, tgaps := LoadTable(tablePath)
	s, sgaps := LoadSite(sitePath)
	gaps := append(tgaps, sgaps...)
	if len(tgaps) > 0 || len(sgaps) > 0 {
		return gaps
	}
	return append(gaps, Validate(t, s)...)
}

func validateOwners(t *Table) []Gap {
	var gaps []Gap
	if len(t.Owners) == 0 {
		return []Gap{{File: fileTable, Gap: "the owner registry is empty"}}
	}
	if t.Schema != TableSchema {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit table schema %q is not %q", t.Schema, TableSchema)})
	}
	seen := map[string]bool{}
	for _, o := range t.Owners {
		if o.ID == "" {
			gaps = append(gaps, Gap{File: fileTable, Gap: "an owner registry row has no id"})
			continue
		}
		if seen[o.ID] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("duplicate owner registry row %q", o.ID)})
		}
		seen[o.ID] = true
		if !contains(ownerPlanes, o.Plane) {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("owner %q has unknown plane %q (want one of %s)",
					o.ID, o.Plane, strings.Join(ownerPlanes, ", "))})
			continue
		}
		if !ownerInHome(o.ID, o.Plane) {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("owner %q declares plane %q but is not under that plane's home", o.ID, o.Plane)})
		}
	}
	return gaps
}

func ownerInHome(id, plane string) bool {
	switch plane {
	case "core": // mg3-idiom: plane name of the frozen domain shape (unit-table data being validated here) owner=units
		return strings.HasPrefix(id, "core/")
	}
	return false
}

func validateEntries(t *Table, s *Site) []Gap {
	var gaps []Gap
	if len(t.Entries) == 0 {
		return []Gap{{File: fileTable, Gap: "the unit table has no entries"}}
	}
	owners := map[string]bool{}
	for _, o := range t.Owners {
		owners[o.ID] = true
	}
	provisioned := map[string]bool{}
	for _, p := range t.Provisioned {
		if p.Stem != "" {
			provisioned[p.Stem] = true
		}
	}
	declaredExts := map[string]bool{}
	for _, e := range s.External {
		declaredExts[e.Name] = true
	}

	seen := map[string]bool{}
	ownedBy := map[string]bool{}
	userAccounts := map[string]bool{}
	for _, e := range t.Entries {
		if e.Scope == ScopeUser && e.User != "" {
			userAccounts[e.User] = true
		}
	}
	if len(userAccounts) > 1 {
		gaps = append(gaps, Gap{File: fileTable, Gap: fmt.Sprintf(
			"the unit table declares %d user-scope accounts %v — the user units belong to exactly one account", len(userAccounts), userAccounts)})
	}
	for _, e := range t.Entries {
		if e.Name == "" {
			gaps = append(gaps, Gap{File: fileTable, Gap: "a unit row has no name"})
			continue
		}
		if seen[e.Name] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("duplicate unit row %q", e.Name)})
		}
		seen[e.Name] = true

		switch e.Kind {
		case KindService:
			gaps = append(gaps, validateServiceEntry(e, s, owners, provisioned)...)
			ownedBy[e.Owner] = true
		case KindTimer:
			gaps = append(gaps, validateTimerEntry(e, owners)...)
			ownedBy[e.Owner] = true
		case KindExternal:
			gaps = append(gaps, validateExternalEntry(e, declaredExts)...)
		default:
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("unit %q has unknown kind %q (want %q, %q or %q)",
					e.Name, e.Kind, KindService, KindTimer, KindExternal)})
		}

		for _, dep := range e.ExternalDeps {
			if dep == "" {
				gaps = append(gaps, Gap{File: fileTable,
					Gap: fmt.Sprintf("unit %q references an external dep with no name", e.Name)})
				continue
			}
			if !declaredExts[dep] {
				gaps = append(gaps, Gap{File: fileTable,
					Gap: fmt.Sprintf("unit %q references undeclared external dep %q (not declared in site.toml [[external]])",
						e.Name, dep)})
			}
		}
	}

	for _, o := range t.Owners {
		if o.ID != "" && !ownedBy[o.ID] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("owner %q is declared but owns no unit", o.ID)})
		}
	}
	return gaps
}

func validateServiceEntry(e Entry, s *Site, owners, provisioned map[string]bool) []Gap {
	var gaps []Gap
	if !serviceName.MatchString(e.Name) {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q is not a service unit name (want <name>.service)", e.Name)})
	}
	gaps = append(gaps, validateOwnedRow(e, owners)...)
	if !contains([]string{RestartAlways, RestartOnFailure, RestartNo}, e.Restart) {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q has restart policy %q (want one of %q, %q, %q)",
				e.Name, e.Restart, RestartAlways, RestartOnFailure, RestartNo)})
	}
	if e.Schedule != nil {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q carries a schedule — only a timer row schedules (its paired oneshot carries the work)", e.Name)})
	}
	if e.Privileged && !e.IsOneshot() {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q is privileged (runs as root inside its unit) but is not a timer-fired oneshot — only a oneshot may be privileged; a long-lived service runs as the one runtime account", e.Name)})
	}
	if e.IsOneshot() {
		// The timer-backed oneshot: its ExecStart names the submit entry
		// (a provisioned stem + arguments) — the work the timer fires. An
		// oneshot with no entry is a silent death at fire time, and an entry
		// no provisioning source produces is a unit that cannot run.
		if len(e.Exec) == 0 {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("oneshot unit %q names no submit entry (want exec: [\"<stem>\", ...]) — a timer that fires nothing is a silent death", e.Name)})
		} else {
			gaps = append(gaps, validateExec(e, s, provisioned)...)
		}
		return gaps
	}
	if len(e.Exec) > 0 {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("long-lived unit %q carries a submit entry — only a timer-backed oneshot (restart %q) does", e.Name, RestartNo)})
	}
	if !provisioned[UnitStem(e.Name)] {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q runs %s%s but %q is not in the provisioned registry (ExecStart targets resolve to provisioned entries)",
				e.Name, ExecPrefix, UnitStem(e.Name), UnitStem(e.Name))})
	}
	return gaps
}

// validateExec holds the oneshot ExecStart rule: argv[0] names a provisioned
// stem, every token is non-empty and unquoted (the argv is interpolated into
// unit text, so a space or quote would silently change the command), and the
// stem is one the installer provisions.
func validateOwnedRow(e Entry, owners map[string]bool) []Gap {
	var gaps []Gap
	switch e.Scope {
	case ScopeSystem:
		if e.User != "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("unit %q names user %q but is not scope %q — a system row runs its skeleton's User=/Group= pair", e.Name, e.User, ScopeUser)})
		}
	case ScopeUser:
		if e.User == "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("unit %q is scope %q but names no user — a user unit must name its account", e.Name, ScopeUser)})
		}
	default:
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q has scope %q (want %q or %q)", e.Name, e.Scope, ScopeSystem, ScopeUser)})
	}
	if e.RenderedBy != RendererInstaller {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q is rendered by %q — only %q may render a unit",
				e.Name, e.RenderedBy, RendererInstaller)})
	}
	if e.Owner == "" {
		gaps = append(gaps, Gap{File: fileTable, Gap: fmt.Sprintf("unit %q has no owner", e.Name)})
	} else if !owners[e.Owner] {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q references unknown owner %q (not in the owners registry)", e.Name, e.Owner)})
	}
	return gaps
}

func validateExternalEntry(e Entry, declaredExts map[string]bool) []Gap {
	var gaps []Gap
	if e.RenderedBy != "" {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("external dep %q declares renderer %q — external deps are declared, not rendered",
				e.Name, e.RenderedBy)})
	}
	if e.Owner != OwnerOperator {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("external dep %q has owner %q — external deps are operator-owned",
				e.Name, e.Owner)})
	}
	if e.Restart != RestartOperatorManaged {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("external dep %q has restart policy %q — external deps are %q",
				e.Name, e.Restart, RestartOperatorManaged)})
	}
	if !declaredExts[e.Name] {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("the unit table lists external dep %q which is not declared in site.toml [[external]]", e.Name)})
	}
	return gaps
}

// validateProvisioned holds the registry rules and the closed cross-check:
// every ExecStart target a rendered row names resolves to exactly one
// provisioned entry, and no registry row is dead. The registry's truth (does
// this stem really get provisioned?) is the tests' cross-check against the
// checkout's real provisioning sources.
func validateRequiredUnits(t *Table) []Gap {
	var gaps []Gap
	seen := map[string]bool{}
	for _, e := range t.Entries {
		seen[e.Name] = true
	}
	for _, want := range RequiredUnits {
		if !seen[want] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("the unit table is missing required unit %q (the two mg3 processes)", want)})
		}
	}
	return gaps
}

func validateSite(s *Site) []Gap {
	var gaps []Gap
	if !filepath.IsAbs(s.Root) || s.Root == "" {
		gaps = append(gaps, Gap{File: fileSite,
			Gap: fmt.Sprintf("site root %q is not an absolute path", s.Root)})
	}
	if !filepath.IsAbs(s.RunRoot) || s.RunRoot == "" {
		gaps = append(gaps, Gap{File: fileSite,
			Gap: fmt.Sprintf("run root %q is not an absolute path", s.RunRoot)})
	}

	extPaths := map[string][]string{}
	for _, e := range s.External {
		extPaths[e.Name] = e.Paths
	}

	if len(s.RuntimeState) == 0 {
		gaps = append(gaps, Gap{File: fileSite, Gap: "site.toml has no runtime_state declarations"})
	}
	for _, kind := range sortedRuntimeKinds(s) {
		rs := s.RuntimeState[kind]
		for _, f := range []struct{ field, val string }{
			{"intended", rs.Intended},
			{"declared_size", rs.DeclaredSize},
			{"owner", rs.Owner},
		} {
			if f.val == "" {
				gaps = append(gaps, Gap{File: fileSite,
					Gap: fmt.Sprintf("runtime-state kind %q is missing %q", kind, f.field)})
			}
		}
		if rs.Source != "" && !filepath.IsAbs(rs.Source) {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("runtime-state kind %q source %q is not an absolute path", kind, rs.Source)})
		}
		if rs.Intended != "" && !filepath.IsAbs(rs.Intended) {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("runtime-state kind %q intended target %q is not an absolute path", kind, rs.Intended)})
		}
		// `to` is the per-kind override: unset (empty) until the operator
		// approves the extraction, then an absolute path — which may differ
		// from the intended one exactly because a single kind may be overridden.
		if rs.To != "" {
			if !filepath.IsAbs(rs.To) {
				gaps = append(gaps, Gap{File: fileSite,
					Gap: fmt.Sprintf("runtime-state kind %q target %q is not an absolute path", kind, rs.To)})
			} else if rs.To == rs.Source {
				gaps = append(gaps, Gap{File: fileSite,
					Gap: fmt.Sprintf("runtime-state kind %q target %q equals its source — extraction must leave the code tree", kind, rs.To)})
			}
		}
		for dep, paths := range extPaths {
			for _, p := range paths {
				if rs.Source != "" && pathCovers(p, rs.Source) {
					gaps = append(gaps, Gap{File: fileSite,
						Gap: fmt.Sprintf("runtime-state kind %q source %q belongs to external dep %q — external paths are never runtime state we own",
							kind, rs.Source, dep)})
				}
			}
		}
	}

	seenExt := map[string]bool{}
	for _, e := range s.External {
		if e.Name == "" {
			gaps = append(gaps, Gap{File: fileSite, Gap: "an [[external]] row has no name"})
			continue
		}
		if seenExt[e.Name] {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("duplicate external dep %q", e.Name)})
		}
		seenExt[e.Name] = true
		if e.Owned {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("external dep %q is declared owned — external deps are declared, not owned", e.Name)})
		}
		if e.HealthProbe == "" {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("external dep %q has no health probe", e.Name)})
		}
		if e.Units == "" {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("external dep %q has no recorded unit name", e.Name)})
		}
		for _, p := range e.Paths {
			if !filepath.IsAbs(p) {
				gaps = append(gaps, Gap{File: fileSite,
					Gap: fmt.Sprintf("external dep %q path %q is not an absolute path", e.Name, p)})
			}
		}
		if len(e.Paths) > 0 && e.Retention == "" {
			gaps = append(gaps, Gap{File: fileSite,
				Gap: fmt.Sprintf("external dep %q declares paths but no retention rule", e.Name)})
		}
	}

	return gaps
}

// pathCovers reports whether child is root itself or lives under it. Both are
// absolute; a relative or empty input covers nothing.
func pathCovers(root, child string) bool {
	if root == "" || child == "" {
		return false
	}
	root = filepath.Clean(root)
	child = filepath.Clean(child)
	if child == root {
		return true
	}
	return strings.HasPrefix(child, root+string(filepath.Separator))
}

func sortedRuntimeKinds(s *Site) []string {
	out := make([]string, 0, len(s.RuntimeState))
	for k := range s.RuntimeState {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
