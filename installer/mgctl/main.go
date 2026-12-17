// Command mgctl is the system's one service-control entrypoint. It exposes
// exactly one thing — the fixed, permissioned set of
// docs/contracts/installer.md INV-installer-5: status|start|stop|restart over
// the enumerated service rows of the one unit table (installer/units/
// manifest.json, compiled in so the set cannot drift with an install
// location), and nothing else. The switchover composite (`switch`) was
// retired 2026-11-12 (FINISH_PLAN CO-40): the flip is done and its old side
// is gone, so `switch` is an unknown action like any other. The one
// operator-side composition is `deploy` (deploy.go, CO-19): it holds no grant
// of its own, runs only the granted `restart` lines and is refused as root.
//
// It is not an installer: install/uninstall/verify/render belong to
// mg3-install and are refused here by name. It is not a general-purpose
// controller: an unknown verb, an unknown unit, an external dependency or a
// bare actuation without a target each fail loud with a precise reason and a
// nonzero exit, before anything runs. External deps are declared, never
// controlled.
//
// Every action shells out to exactly `sudo -n /usr/local/libexec/mg3-mgctl
// <verb> <unit>` — one command per unit, matching the generated sudoers
// profile line for that verb and unit (installer/units.Sudoers). The granted
// program is THE root-owned helper (this binary's installed form): reached as
// root through the grant, it runs `systemctl <verb> <unit>` directly, behind
// its own fence. No broader systemctl path exists in this binary, and it
// never prompts for a password.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/nextark/mg3-core/installer/units"
)

// Exit codes: 0 success; 1 an action failed or could not run; 2 the request
// itself was refused (usage, unknown verb, unknown unit — nothing ran).
const (
	exitOK      = 0
	exitFailed  = 1
	exitRefused = 2
)

func main() {
	tab, gaps := units.ShippedTable()
	if len(gaps) > 0 {
		fmt.Fprintf(os.Stderr, "mgctl: the compiled-in unit table is broken: %s\n", gapText(gaps))
		os.Exit(exitRefused)
	}
	// Only the real CLI talks to the live gateway; run() and the tests use
	// the hermetic default (or a test's own stub).
	drainAPIFactory = liveDrainAPI
	os.Exit(run(os.Args[1:], tab, defaultRunner(), os.Stdout, os.Stderr))
}

func gapText(gaps []units.Gap) string {
	out := ""
	for _, g := range gaps {
		out += g.String() + "; "
	}
	return out
}

// run is main() without the process: parse, refuse, dispatch. Every refusal
// returns exitRefused before a single command runs; every executed action
// reports its own outcome.
func run(args []string, tab *units.Table, r *runner, out, errw io.Writer) int {
	ctl := &control{table: tab, runner: r, out: out, errw: errw}

	if len(args) == 0 {
		return ctl.refuseUsage("no action given")
	}
	if args[0] == drainAction {
		// The operator's queue-hold read and release (2026-12-09): the
		// gateway is local, so this needs no grant and no unit target.
		return runDrain(args[1:], ctl, drainAPIFactory(), r.isRoot())
	}
	v, known := verbByArg[args[0]]
	if !known {
		if _, isInstall := installVerbs[args[0]]; isInstall {
			return ctl.refuse("install/uninstall/verify/render are mg3-install's, not mgctl's (INV-installer-5): %q is refused here by name", args[0])
		}
		return ctl.refuse("unknown action %q — mgctl's fixed permissioned set is %s (per-unit service control, INV-installer-5), plus drain status|release (the queue-hold read and release)",
			args[0], verbList())
	}

	targets := args[1:]
	if len(targets) == 0 {
		if v == verbStatus {
			// `mgctl status` (the contract's acceptance form) reads the whole
			// permissioned set. Actuation never gets this shorthand: an
			// implicit "everything" must not be startable by omission.
			targets = ctl.serviceUnits()
		} else {
			return ctl.refuseUsage("%s names no unit — mgctl never actuates without an explicit target", v)
		}
	}
	for _, unit := range targets {
		if !ctl.permitted(unit) {
			if ctl.external(unit) {
				return ctl.refuse("unit %q is an external dependency — declared, not controlled (INV-installer-5)", unit)
			}
			if ctl.userScope(unit) {
				return ctl.refuse("unit %q is a user-scope unit — it answers to its account's own systemctl --user, not to this helper", unit)
			}
			return ctl.refuse("unknown unit %q — not in mgctl's permissioned set", unit)
		}
	}
	return ctl.dispatch(v, targets)
}

// control carries the permissioned set and the one command seam.
type control struct {
	table  *units.Table
	runner *runner
	out    io.Writer
	errw   io.Writer
}

// serviceUnits returns the long-lived system service rows in table order: what a
// bare `mgctl status` reads. The timers and their oneshots are also permitted
// by name (`permitted`), but "everything" reads the services.
func (c *control) serviceUnits() []string {
	var out []string
	for _, e := range c.table.Entries {
		if e.IsControlTarget() {
			out = append(out, e.Name)
		}
	}
	return out
}

// permitted reports whether a unit is one of the enumerated control rows.
// This lookup is the fence; nothing outside it ever reaches the runner — and
// the fence is the SAME set the sudoers profile grants (the inner/outer drift
// is pinned by TestRunnerMatchesGeneratedSudoersProfile).
func (c *control) permitted(unit string) bool {
	for _, e := range c.table.Entries {
		if e.IsHelperTarget() && e.Name == unit {
			return true
		}
	}
	return false
}

// userScope reports whether a name is a user-scope row, so the refusal can say
// why instead of a bare "unknown unit".
func (c *control) userScope(unit string) bool {
	for _, e := range c.table.Entries {
		if e.Name == unit && e.Scope == units.ScopeUser {
			return true
		}
	}
	return false
}

// external reports whether a name is a declared external dep, so the refusal
// can say why instead of just "unknown".
func (c *control) external(unit string) bool {
	for _, e := range c.table.Entries {
		if e.Kind == units.KindExternal && e.Name == unit {
			return true
		}
	}
	return false
}

// dispatch runs one action per target unit and reports every outcome. A
// partial multi-unit failure is exactly as loud as a total one: each failing
// unit names its reason, and the exit code is nonzero.
func (c *control) dispatch(v verb, targets []string) int {
	if v == verbStatus {
		// The queue hold is the one thing the unit states cannot show (a
		// deploy freeze outlives the planes it froze, 2026-12-09): status
		// leads with it, so a `mgctl status` after any restart answers "is
		// the queue admitting?" before the unit table.
		drainLine(c.out, drainAPIFactory())
	}
	status := exitOK
	multi := len(targets) > 1
	var failures []string
	for _, unit := range targets {
		stdout, stderr, err := c.runner.call(v, unit)
		if multi {
			fmt.Fprintf(c.out, "==> %s\n", unit)
		}
		if _, werr := c.out.Write(stdout); werr != nil {
			fmt.Fprintf(c.errw, "mgctl: cannot write output: %v\n", werr)
			return exitFailed
		}
		if err != nil {
			status = exitFailed
			failures = append(failures, unit)
			fmt.Fprintf(c.errw, "mgctl: %s %s failed: %s\n", v, unit, reason(err, stderr))
		}
	}
	if status != exitOK {
		fmt.Fprintf(c.errw, "mgctl: %s failed for %d of %d units (%v)\n", v, len(failures), len(targets), failures)
	}
	return status
}

// refuse is the precise-reason refusal: never silent, never a password prompt,
// never a partial action. exitRefused means nothing ran.
func (c *control) refuse(format string, args ...any) int {
	fmt.Fprintf(c.errw, "mgctl: "+format+"\n", args...)
	return exitRefused
}

func (c *control) refuseUsage(format string, args ...any) int {
	fmt.Fprintf(c.errw, "mgctl: "+format+"\n", args...)
	fmt.Fprintf(c.errw, "usage: mgctl %s <unit...>\n", verbList())
	fmt.Fprintf(c.errw, "       mgctl drain status|release                  (read or clear a standing queue hold/freeze, local gateway only)\n")
	fmt.Fprintf(c.errw, "permissioned units (%d): %s\n", len(c.serviceUnits()), c.serviceUnits())
	return exitRefused
}
