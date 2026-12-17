package units

import (
	"fmt"
	"strings"
)

// The timer-backed job mechanism (docs/contracts/installer.md INV-installer-2
// amendment): a timer row schedules exactly one oneshot service row of the
// same stem and vice versa, the oneshot's exec names a provisioned submit
// entry, a timer must be able to fire, and every old job the table does not
// bind is named in the gap list. Each failure is one Gap naming its row —
// an unpaired timer fires at nothing and an unpaired oneshot runs never, and
// both are silent deaths.

func validateProvisioned(t *Table) []Gap {
	var gaps []Gap
	if len(t.Provisioned) == 0 {
		return []Gap{{File: fileTable, Gap: "the provisioned-entry registry is empty — no ExecStart target could resolve"}}
	}
	seen := map[string]bool{}
	for _, p := range t.Provisioned {
		if p.Stem == "" {
			gaps = append(gaps, Gap{File: fileTable, Gap: "a provisioned-entry row has no stem"})
			continue
		}
		if !stemName.MatchString(p.Stem) {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("provisioned entry %q is not a plain stem", p.Stem)})
		}
		if seen[p.Stem] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("duplicate provisioned-entry row %q", p.Stem)})
		}
		seen[p.Stem] = true
		if !contains([]string{ProvisionedByGoCmd, ProvisionedByConsoleScript, ProvisionedByShellScript, ProvisionedByRootHelper}, p.ProvisionedBy) {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("provisioned entry %q has provisioning source %q (want %q, %q, %q or %q)",
					p.Stem, p.ProvisionedBy, ProvisionedByGoCmd, ProvisionedByConsoleScript, ProvisionedByShellScript, ProvisionedByRootHelper)})
		}
		if p.Source == "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("provisioned entry %q names no source — a stem with no provisioning source is not provisioned", p.Stem)})
		}
	}

	// Every rendered ExecStart target must resolve to a registry row (the
	// validate-time half of "never a unit that cannot run" — named per row by
	// validateServiceEntry/validateExec), and every registry row must be named
	// by one (no dead inventory).
	// A root helper runs only as a privileged row: the root-owned copy exists
	// for root alone, and any other row would run as the service account.
	used := map[string]bool{}
	helpers := t.RootHelpers()
	for _, e := range t.Entries {
		stem := ""
		switch {
		case e.Kind == KindService && e.IsOneshot() && len(e.Exec) > 0:
			stem = e.Exec[0]
		case e.Kind == KindService:
			stem = UnitStem(e.Name)
		default:
			continue
		}
		used[stem] = true
		if e.Privileged && !helpers[stem] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("privileged unit %q runs %q, which is not a root helper — root never executes a file another account can rewrite; provision the stem as %q so it runs from %s", e.Name, stem, ProvisionedByRootHelper, RootHelperPrefix)})
		}
		if helpers[stem] && !e.Privileged {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("unit %q runs root helper %q but is not a privileged row — a root helper runs only as root, inside a privileged oneshot", e.Name, stem)})
		}
	}
	for _, p := range t.Provisioned {
		if p.Stem != "" && !used[p.Stem] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("provisioned entry %q is named by no ExecStart — dead registry row", p.Stem)})
		}
	}
	return gaps
}

// validatePairs is the timer<->oneshot pairing rule (the INV-installer-2
// amendment): a timer pairs with exactly one service row of the same stem and
// vice versa, and the pair is always a timer plus a oneshot. An unpaired timer
// fires at nothing; an unpaired oneshot runs never. Both are silent deaths.

func validatePairs(t *Table) []Gap {
	var gaps []Gap
	rows := map[string]Entry{}
	for _, e := range t.Entries {
		if e.Kind == KindService || e.Kind == KindTimer {
			rows[e.Name] = e
		}
	}
	for _, e := range t.Entries {
		if e.Kind != KindTimer {
			continue
		}
		stem := UnitStem(e.Name)
		mate, ok := rows[stem+".service"]
		switch {
		case !ok:
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("timer %q has no paired service row (want %s.service, the oneshot it fires)", e.Name, stem)})
		case !mate.IsOneshot():
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("timer %q pairs with %q which is not a oneshot (restart %q) — a timer fires a oneshot, never a long-lived service",
					e.Name, mate.Name, mate.Restart)})
		}
	}
	for _, e := range t.Entries {
		if e.Kind != KindService {
			continue
		}
		stem := UnitStem(e.Name)
		_, hasTimer := rows[stem+".timer"]
		if e.IsOneshot() && !hasTimer {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("oneshot unit %q has no paired timer row (want %s.timer — nothing would ever fire it)", e.Name, stem)})
		}
		if !e.IsOneshot() && hasTimer {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("long-lived unit %q has a paired timer row %q — a timer fires oneshots only", e.Name, stem+".timer")})
		}
	}
	return gaps
}

// validateGapList keeps the named gap list honest: every declined job carries
// its reason and the operator decision needed, every out-of-scope timer names
// its owner, and no job is both rendered and declined (one home or one named
// refusal — never both, never neither).

func validateGapList(t *Table) []Gap {
	var gaps []Gap
	seen := map[string]bool{}
	rendered := map[string]bool{}
	for _, e := range t.Entries {
		rendered[e.Name] = true
	}
	for _, d := range t.Declined {
		if d.Job == "" {
			gaps = append(gaps, Gap{File: fileTable, Gap: "a _declined row has no job name"})
			continue
		}
		if seen[d.Job] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("duplicate _declined row %q", d.Job)})
		}
		seen[d.Job] = true
		if rendered[d.Job] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("job %q is both rendered and declined — one home or one named refusal, never both", d.Job)})
		}
		if d.Why == "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("declined job %q names no reason — a gap without a reason hides the fix", d.Job)})
		}
		if d.Decision == "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("declined job %q names no operator decision needed", d.Job)})
		}
	}
	extSeen := map[string]bool{}
	for _, o := range t.OutOfScope {
		if o.Job == "" {
			gaps = append(gaps, Gap{File: fileTable, Gap: "an _out_of_scope row has no job name"})
			continue
		}
		if extSeen[o.Job] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("duplicate _out_of_scope row %q", o.Job)})
		}
		extSeen[o.Job] = true
		if rendered[o.Job] {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("job %q is both rendered and recorded out of scope", o.Job)})
		}
		if o.Owner == "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("out-of-scope timer %q names no owner", o.Job)})
		}
	}
	return gaps
}

func validateTimerEntry(e Entry, owners map[string]bool) []Gap {
	var gaps []Gap
	if !timerName.MatchString(e.Name) {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("unit %q is not a timer unit name (want <name>.timer)", e.Name)})
	}
	gaps = append(gaps, validateOwnedRow(e, owners)...)
	if e.Restart != "" {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("timer %q has restart policy %q — a timer row carries no restart policy, its paired oneshot does", e.Name, e.Restart)})
	}
	if len(e.Exec) > 0 {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("timer %q carries a submit entry — the paired oneshot service row does", e.Name)})
	}
	gaps = append(gaps, validateSchedule(e)...)
	return gaps
}

// validateSchedule requires a schedule that can fire and carries no line
// breaks into the rendered unit: one firing directive at minimum, every
// declared value non-empty and single-line.

func validateSchedule(e Entry) []Gap {
	var gaps []Gap
	s := e.Schedule
	if s == nil {
		return []Gap{{File: fileTable,
			Gap: fmt.Sprintf("timer %q carries no schedule — a timer that cannot fire is a silent death", e.Name)}}
	}
	firing := 0
	for _, v := range []struct{ field, val string }{
		{"on_calendar", s.OnCalendar},
		{"on_boot_sec", s.OnBootSec},
		{"on_active_sec", s.OnActiveSec},
		{"on_unit_active_sec", s.OnUnitActiveSec},
		{"on_unit_inactive_sec", s.OnUnitInactiveSec},
	} {
		if v.val != "" {
			firing++
		}
	}
	if firing == 0 {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("timer %q declares no firing directive (want at least one of on_calendar, on_boot_sec, on_active_sec, on_unit_active_sec, on_unit_inactive_sec) — a timer that cannot fire is a silent death", e.Name)})
	}
	for _, v := range []struct{ field, val string }{
		{"on_calendar", s.OnCalendar},
		{"on_boot_sec", s.OnBootSec},
		{"on_active_sec", s.OnActiveSec},
		{"on_unit_active_sec", s.OnUnitActiveSec},
		{"on_unit_inactive_sec", s.OnUnitInactiveSec},
		{"randomized_delay_sec", s.RandomizedDelaySec},
		{"accuracy_sec", s.AccuracySec},
	} {
		if strings.ContainsAny(v.val, "\r\n") {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("timer %q schedule %s carries a line break — refusing to interpolate it into the unit", e.Name, v.field)})
		}
	}
	return gaps
}

// validateExec holds the oneshot ExecStart rule: argv[0] names a provisioned
// stem, every token is non-empty and unquoted (the argv is interpolated into
// unit text, so a space or quote would silently change the command), and a
// runtime path in the argv lives under the declared site root or the code
// root — site.toml owns runtime paths, the row must not drift into a second
// owner of one (/opt/webservices/evidence/notes/failures.md Root 5).
func validateExec(e Entry, s *Site, provisioned map[string]bool) []Gap {
	var gaps []Gap
	for i, tok := range e.Exec {
		if tok == "" {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("oneshot unit %q exec token %d is empty", e.Name, i)})
			continue
		}
		if strings.ContainsAny(tok, " \t\r\n\"'\\") {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("oneshot unit %q exec token %q carries whitespace or a quote — refusing to interpolate it into ExecStart", e.Name, tok)})
		}
		if strings.HasPrefix(tok, "/") && !pathCovers(s.Root, tok) && !pathCovers(CodeRoot, tok) {
			gaps = append(gaps, Gap{File: fileTable,
				Gap: fmt.Sprintf("oneshot unit %q exec path %q is outside the declared site root %q and the code root %q — site.toml owns runtime paths",
					e.Name, tok, s.Root, CodeRoot)})
		}
	}
	stem := e.Exec[0]
	if !stemName.MatchString(stem) {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("oneshot unit %q exec target %q is not a plain stem (want a provisioned entry name)", e.Name, stem)})
		return gaps
	}
	if !provisioned[stem] {
		gaps = append(gaps, Gap{File: fileTable,
			Gap: fmt.Sprintf("oneshot unit %q runs %s%s but %q is not in the provisioned registry (ExecStart targets resolve to provisioned entries)",
				e.Name, ExecPrefix, stem, stem)})
	}
	return gaps
}

// validateTimerEntry holds the timer row rules: a .timer name, the one
// renderer, a registered owner, no restart policy (the paired oneshot's is the
// service's), no submit entry (the paired oneshot carries the work), and a
// schedule that can actually fire.
