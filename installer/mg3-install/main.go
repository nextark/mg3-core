// Command mg3-install is the kernel's one install path, in two phases (the
// operator's order: root is for system administration only):
//
//  1. UNPRIVILEGED (`install`, runs as the normal user): validate the unit
//     table and site declarations, render the units + mgctl helper into the
//     staging directory /opt/mg3/dist (the one root step consumes exactly
//     this), and print a summary. It writes nothing outside the kernel tree.
//  2. THE ONE ROOT STEP (run once by the operator): copy the staged units to
//     /etc/systemd/system, the mgctl helper to /usr/local/libexec, create the
//     declared site paths, install the run root's tmpfiles.d declaration,
//     daemon-reload and enable the roster. That step is the entire root
//     surface.
//
// It is not a service controller: status|start|stop|restart belong to mgctl
// and are refused here by name (this binary never runs systemctl at all). It
// is a pure filesystem + validation tool over --root: every host path it
// touches resolves under the target root, so a scratch DESTDIR run cannot touch
// the live host, and a bad table/site fails the install with the exact gap
// named before anything is written.
//
// It does NOT generate sudoers, ACLs or credentials, and it does not register
// models: those are the deployment's concern. The kernel ships the units, the
// mgctl helper and the enable roster; the operator wires the sudoers profile
// and provisions the runtime state.
//
// Exit codes: 0 success; 1 the operation failed (a validation gap, a tool
// rejection, a write error, verify drift); 2 the request itself was refused
// (usage, unknown verb, a mgctl verb, a bad root — nothing ran).
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/nextark/mg3-core/installer"
	"github.com/nextark/mg3-core/installer/units"
	"github.com/nextark/mg3-core/installer/validate"
)

const (
	exitOK      = 0
	exitFailed  = 1
	exitRefused = 2
)

// verb is one mg3-install action. Typed so control flow never switches on a
// raw string: a raw argument becomes a verb only through verbByArg.
type verb string

// The one install path's verbs: render the units, place them, audit them, or
// remove them. Model registration and the state phase are the deployment's
// concern, not the kernel installer's.
const (
	verbInstall   verb = "install"
	verbUninstall verb = "uninstall"
	verbVerify    verb = "verify"
	verbRender    verb = "render"
)

// verbByArg is the one boundary conversion from raw argument to typed verb.
var verbByArg = map[string]verb{
	"install":   verbInstall,
	"uninstall": verbUninstall,
	"verify":    verbVerify,
	"render":    verbRender,
}

// serviceVerbs are mgctl's verbs (INV-installer-5). They are refused by name
// here — with the pointer to where they live — so asking mg3-install for one
// is a precise error, never a silent unknown and never a service action.
var serviceVerbs = map[string]bool{
	"status":  true,
	"start":   true,
	"stop":    true,
	"restart": true,
}

// Default host paths. The staging directory (/opt/mg3/dist) is the UNPRIVILEGED
// phase's output and the one root step's input; the install layout paths are
// the fixed root-owned host locations the root step places the staged bytes at.
const (
	hostDistDir = "/opt/mg3/dist"
	hostUnitDir = "/etc/systemd/system"
	// hostMGctlPath is THE one root-owned artifact: the service-control
	// helper, placed by the root step. It is root-owned precisely because it
	// fronts root powers via the sudoers profile — a user-writable binary must
	// never be the sudoers target (units.MGctlHelperPath is the one definition).
	hostMGctlPath = units.MGctlHelperPath
)

// Staging layout under hostDistDir: exactly what the one root step consumes.
// The staged units/mgctl are reviewable bytes — the root step copies them,
// never re-renders.
const (
	distUnitsDir    = hostDistDir + "/units"
	distUserUnits   = hostDistDir + "/user-units"
	distEnableUser  = hostDistDir + "/enable-user.roster"
	distUserAccount = hostDistDir + "/user-units.account"
	distMGctl       = hostDistDir + "/mg3-mgctl"
	// distRunTmpfiles is the run root as a tmpfiles.d file (units.RunTmpfiles);
	// the root step installs it at units.RunTmpfilesPath and creates the
	// directories from it at once.
	distRunTmpfiles = hostDistDir + "/mg3-run.tmpfiles"
	distEnableList  = hostDistDir + "/enable.roster"
	distStatePaths  = hostDistDir + "/state-paths.txt"
	distRuntimeAcct = hostDistDir + "/runtime-account"
)

func main() {
	os.Exit(run(os.Args[1:], runExec, os.Chown, os.Stdout, os.Stderr))
}

// chownFunc is the ownership seam over the provisioned runtime state.
type chownFunc func(path string, uid, gid int) error

// run is main() without the process: parse, refuse, dispatch. Every refusal
// returns exitRefused before a single file is touched.
func run(args []string, exec execFunc, chown chownFunc, out, errw io.Writer) int {
	if len(args) == 0 {
		return refuse(errw, "no verb given")
	}
	v, known := verbByArg[args[0]]
	if !known {
		if serviceVerbs[args[0]] {
			return refuse(errw,
				"service control is mgctl's, not mg3-install's (INV-installer-5): %q is refused here by name", args[0])
		}
		return refuse(errw, "unknown verb %q — mg3-install's verbs are %s", args[0], verbList())
	}

	fs := flag.NewFlagSet(string(v), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	root := fs.String("root", "", "target root (DESTDIR): every host path resolves under it (required)")
	mgctlBin := fs.String("mgctl-bin", "", "source mgctl binary to place (default: mgctl beside this binary)")
	outDir := fs.String("out", "", "output directory for render")
	if err := fs.Parse(args[1:]); err != nil {
		return refuse(errw, "%v", err)
	}
	if fs.NArg() > 0 {
		return refuse(errw, "unexpected argument %q", fs.Arg(0))
	}

	a := &app{
		mgctlBin: *mgctlBin,
		out:      *outDir,
		exec:     exec,
		chown:    chown,
		outw:     out,
		errw:     errw,
		site:     nil,
	}
	if v != verbRender {
		if *root == "" {
			return refuse(errw, "--root is required: mg3-install names its target root explicitly and never defaults to the live host")
		}
		if err := checkRoot(*root); err != nil {
			return refuse(errw, "%v", err)
		}
		a.root = filepath.Clean(*root)
	}

	switch v {
	case verbInstall:
		return a.install()
	case verbUninstall:
		return a.uninstall()
	case verbVerify:
		return a.verify()
	case verbRender:
		return a.render()
	}
	return refuse(errw, "unreachable")
}

// checkRoot refuses a target root that cannot be one: not absolute, /etc or
// under it (a root is a filesystem root, never a config directory). "/" is a
// legal root — the operator-run install on a real host uses it — but nothing
// in this repository's tests ever does.
func checkRoot(root string) error {
	if root == "" {
		return fmt.Errorf("target root is required")
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("target root %q is not absolute", root)
	}
	clean := filepath.Clean(root)
	if clean == "/etc" || strings.HasPrefix(clean, "/etc"+string(filepath.Separator)) {
		return fmt.Errorf("target root %q is under /etc — a root is a filesystem root, never a config directory", root)
	}
	return nil
}

// app is one parsed invocation: its inputs, its one subprocess seam (mg3-install
// never runs systemctl), its ownership seam (chown of the provisioned runtime
// state to the service account) and its writers.
type app struct {
	root     string
	mgctlBin string
	out      string

	exec execFunc
	// chown is the ownership seam over the provisioned runtime state (nil =
	// os.Chown; tests substitute a recorder).
	chown func(path string, uid, gid int) error
	outw  io.Writer
	errw  io.Writer

	// loaded once per verb
	table *units.Table
	site  *units.Site
}

// loadShipped fills the compiled-in table, site and skeletons, failing loud on
// a broken build (the shipped data is validated at build time by its tests).
func (a *app) loadShipped() (map[string]string, int) {
	tab, gaps := units.ShippedTable()
	if len(gaps) > 0 {
		fmt.Fprintf(a.errw, "mg3-install: the compiled-in unit table is broken: %s\n", gapText(gaps))
		return nil, exitRefused
	}
	site, gaps := installer.ShippedSite()
	if len(gaps) > 0 {
		fmt.Fprintf(a.errw, "mg3-install: the compiled-in site.toml is broken: %s\n", gapText(gaps))
		return nil, exitRefused
	}
	skeletons, err := installer.ShippedSkeletons()
	if err != nil {
		fmt.Fprintf(a.errw, "mg3-install: %v\n", err)
		return nil, exitFailed
	}
	a.table, a.site = tab, site
	return skeletons, exitOK
}

// refuse is the precise-reason refusal: nothing ran.
func refuse(errw io.Writer, format string, args ...any) int {
	fmt.Fprintf(errw, "mg3-install: "+format+"\n", args...)
	fmt.Fprintf(errw, "usage: mg3-install --root DIR %s\n", verbList())
	return exitRefused
}

// fail reports one operation failure (something ran; the reason is named).
func (a *app) fail(format string, args ...any) int {
	fmt.Fprintf(a.errw, "mg3-install: "+format+"\n", args...)
	return exitFailed
}

func verbList() string {
	parts := make([]string, 0, len(verbByArg))
	for _, v := range []verb{verbInstall, verbUninstall, verbVerify, verbRender} {
		parts = append(parts, string(v))
	}
	return strings.Join(parts, "|")
}

func gapText(gaps []units.Gap) string {
	out := ""
	for _, g := range gaps {
		out += g.String() + "; "
	}
	return out
}

// reportGaps prints every gap in the contract's report shape ({"ok",
// "gaps": [{"file", "gap"}]}) so the exact gap is machine-readable, and one
// human line per gap on stderr so it is impossible to miss.
func (a *app) reportGaps(res validate.Result) {
	for _, g := range res.Gaps {
		fmt.Fprintf(a.errw, "mg3-install: gap: %s\n", g.String())
	}
}

// hostUserUnitDir is where a ScopeUser row's unit lives: the named account's
// systemd --user unit dir (the host's project user-unit convention — the
// account's home, the standard .config path; the account exists on the host
// by the table's user field, never guessed).
func hostUserUnitDir(user string) string {
	return "/home/" + user + "/.config/systemd/user"
}
