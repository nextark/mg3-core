package validate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nextark/mg3-core/installer/render"
	"github.com/nextark/mg3-core/installer/units"
)

// InstallInput is everything install-time validation needs. Root is the target
// root (the DESTDIR): every host path the installer checks or writes resolves
// under it, which is what keeps a scratch run from ever touching the live host.
type InstallInput struct {
	Root  string
	Table *units.Table
	Site  *units.Site
}

// requiredRuntimeKinds is the kernel's runtime-state inventory: the two kinds
// the kernel's two processes read at boot. `state` holds what mg3-control and
// mg3-execution read (the gateway bearer credential, the wake token, the
// control key, the last-good config snapshots); `models` holds the model
// artifacts the execution plane serves. A site.toml that silently drops one
// cannot pass install and leave an undeclared path later. A deployment adds
// its own kinds to site.toml; the installer never requires them.
var requiredRuntimeKinds = []string{"state", "models"}

// Install runs the kernel's install-time validation: the unit table and site
// declarations validate against each other (units.Validate), every service
// row's binary resolves at the path its rendered ExecStart names
// (UnitBinaryGaps), and the site's runtime-state inventory is complete. Every
// gap is reported; mg3-install fails the install on any gap BEFORE it writes
// anything.
//
// The registry semantics of a deployment's models/cards/personas are NOT
// checked here: that is core/config's job at boot (the kernel validates its own
// registry), and a kernel self-hoster may not have a full registry at install
// time. The installer's job is the table, the site and the binaries.
func Install(in InstallInput) Result {
	var gaps []units.Gap
	gaps = append(gaps, units.Validate(in.Table, in.Site)...)
	gaps = append(gaps, UnitBinaryGaps(in.Table, in.Root)...)
	gaps = append(gaps, siteInventoryGaps(in.Site)...)
	return result(gaps)
}

// UnitBinaryGaps resolves every service row's binary at the path its rendered
// ExecStart names: units.ExecPrefix + <unit stem> for a long-lived row, and
// the row's submit-entry stem for a timer-backed oneshot (exec argv[0] — the
// same ExecPrefix convention, one provisioned entry per rendered ExecStart).
// Timer rows carry no program and are never checked here. The resolution is
// rooted under the target root so a scratch install checks a scratch tree, and
// it ONLY ever resolves at the current prefix: a stem sitting at a retired
// prefix is not a resolution — the drift rule — a gap names the unit and the
// exact expected path and install refuses to place a unit whose program is not
// there.
//
// Which rows resolve on disk is decided by the row's `provisioned` kind: a
// "go-cmd" stem is a built artifact (the normal user builds it to the prefix
// before install; the gap names the exact `go build -o` command), while
// "console-script" and "shell-script" stems are provisioned by this very
// install, so their absence here is not a gap. A present stem of any kind must
// still be a regular executable file.
func UnitBinaryGaps(t *units.Table, root string) []units.Gap {
	var gaps []units.Gap
	if t == nil {
		return []units.Gap{{File: "manifest.json", Gap: "no unit table loaded"}}
	}
	if root == "" {
		return []units.Gap{{File: "site.toml", Gap: "no target root named — binaries cannot be resolved"}}
	}
	prov := map[string]string{}
	for _, p := range t.Provisioned {
		prov[p.Stem] = p.ProvisionedBy
	}
	for _, e := range t.Entries {
		if e.Kind != units.KindService {
			continue
		}
		stem := strings.TrimSuffix(e.Name, ".service")
		if e.IsOneshot() && len(e.Exec) > 0 {
			stem = e.Exec[0]
		}
		hostPath := render.ExecPrefix + stem
		resolved := filepath.Join(root, hostPath)
		fi, err := os.Stat(resolved)
		if err != nil {
			if prov[stem] == units.ProvisionedByConsoleScript || prov[stem] == units.ProvisionedByShellScript {
				continue // this install generates or copies the stem at the prefix
			}
			gaps = append(gaps, units.Gap{File: "manifest.json", Gap: fmt.Sprintf(
				"unit %q is not resolvable: its rendered ExecStart is %s but %q is not present on the target (build it as the normal user: go build -o %s %s)",
				e.Name, hostPath, resolved, hostPath, goSourceOf(t, stem))})
			continue
		}
		switch {
		case !fi.Mode().IsRegular():
			gaps = append(gaps, units.Gap{File: "manifest.json", Gap: fmt.Sprintf(
				"unit %q binary %q is not a regular file", e.Name, resolved)})
		case fi.Mode().Perm()&0o111 == 0:
			gaps = append(gaps, units.Gap{File: "manifest.json", Gap: fmt.Sprintf(
				"unit %q binary %q is not executable", e.Name, resolved)})
		}
	}
	return gaps
}

// goSourceOf names a stem's go-cmd source (for the build-command hint in a
// resolvability gap); empty for anything the registry does not call go-cmd.
func goSourceOf(t *units.Table, stem string) string {
	for _, p := range t.Provisioned {
		if p.Stem == stem && p.ProvisionedBy == units.ProvisionedByGoCmd {
			return "./" + p.Source
		}
	}
	return "./" + stem
}

// siteInventoryGaps checks the site-path inventory is complete: every
// runtime-state kind the kernel requires is declared. The deeper site checks
// (paths absolute, external paths never runtime state, the unset `to` rules)
// are units.Validate's.
func siteInventoryGaps(s *units.Site) []units.Gap {
	if s == nil {
		return []units.Gap{{File: "site.toml", Gap: "no site manifest loaded"}}
	}
	var gaps []units.Gap
	for _, kind := range requiredRuntimeKinds {
		if _, ok := s.RuntimeState[kind]; !ok {
			gaps = append(gaps, units.Gap{File: "site.toml", Gap: fmt.Sprintf(
				"runtime_state.%s is not declared — every site path must be declared", kind)})
		}
	}
	return gaps
}
