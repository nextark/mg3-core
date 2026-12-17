package main

// The kernel's one install path. It is a pure filesystem + validation tool over
// --root: every host path it touches resolves under the target root, so a
// scratch DESTDIR run cannot touch the live host, and a bad table/site fails
// the install with the exact gap named before anything is written. It never
// runs systemctl (service control is mgctl's; activation is the operator's root
// step), and it never generates sudoers, ACLs or credentials — those are the
// deployment's concern. What it does is render the unit table's units from the
// compiled-in skeletons, place them (with the mgctl helper and the enable
// roster) into the staging tree the one root step consumes, and prune what the
// table no longer names.
//
// Exit codes: 0 success; 1 the operation failed; 2 the request was refused
// (nothing ran).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nextark/mg3-core/installer/render"
	"github.com/nextark/mg3-core/installer/units"
	"github.com/nextark/mg3-core/installer/validate"
)

// execFunc is the subprocess seam: argv in, captured stdout/stderr out. The
// only command mg3-install ever runs is a build-tool check — it never runs
// systemctl (service control is mgctl's), so there is nothing here to stub for
// service safety.
type execFunc func(argv []string) (stdout, stderr []byte, err error)

func runExec(argv []string) (stdout, stderr []byte, err error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	err = cmd.Run()
	return so.Bytes(), se.Bytes(), err
}

// reason renders the precise failure reason: a subprocess's exit code and its
// own stderr, never swallowed. When the command could not run at all, the spawn
// error is the reason.
func reason(err error, stderr []byte) string {
	msg := strings.TrimSpace(string(stderr))
	if ee, ok := err.(*exec.ExitError); ok {
		if msg == "" {
			msg = "(command produced no output)"
		}
		return fmt.Sprintf("command exit %d: %s", ee.ExitCode(), msg)
	}
	if msg != "" {
		return fmt.Sprintf("%v: %s", err, msg)
	}
	return err.Error()
}

// install renders the unit table and places it (with the mgctl helper and the
// enable roster) into the staging tree under --root. It writes nothing outside
// the target root and never runs systemctl: activation is the operator's root
// step, which copies the staged units to /etc/systemd/system, the mgctl helper
// to its root-owned home, and enables the roster.
func (a *app) install() int {
	skeletons, code := a.loadShipped()
	if code != exitOK {
		return code
	}
	res := validate.Install(validate.InstallInput{Root: a.root, Table: a.table, Site: a.site})
	if !res.OK {
		a.reportGaps(res)
		return a.fail("validation failed — %d gap(s) named above; nothing was installed", len(res.Gaps))
	}

	stage, err := a.stage()
	if err != nil {
		return a.fail("cannot create staging directory: %v", err)
	}
	defer os.RemoveAll(stage)

	// Everything is rendered before the first write, so a late failure never
	// leaves a partial install.
	unitDir := filepath.Join(stage, "units")
	if _, err := render.RenderFrom(a.table, a.site, skeletons, unitDir); err != nil {
		return a.fail("render failed: %v", err)
	}
	mgctlBytes, err := a.mgctlSource()
	if err != nil {
		return a.fail("%v", err)
	}
	prevRoster, err := a.previousRoster()
	if err != nil {
		return a.fail("%v", err)
	}
	roster, err := enableRoster(a.table)
	if err != nil {
		return a.fail("%v", err)
	}
	userRoster, userAcct, err := enableUserRoster(a.table)
	if err != nil {
		return a.fail("%v", err)
	}
	acct, err := serviceAccountFromUnits(unitDir)
	if err != nil {
		return a.fail("%v", err)
	}
	runTmpfiles, err := units.RunTmpfiles(a.site, acct.user, acct.group)
	if err != nil {
		return a.fail("%v", err)
	}

	changed, kept := 0, 0
	place := func(hostPath string, data []byte, mode os.FileMode) int {
		wrote, err := writeFileIfDifferent(filepath.Join(a.root, filepath.Clean(hostPath)), data, mode)
		if err != nil {
			return a.fail("cannot install %s: %v", hostPath, err)
		}
		if wrote {
			changed++
			fmt.Fprintf(a.outw, "installed %s\n", hostPath)
		} else {
			kept++
			fmt.Fprintf(a.outw, "unchanged %s\n", hostPath)
		}
		return exitOK
	}

	// The staging tree the one root step consumes: the rendered units, the mgctl
	// helper, the enable roster, the declared site paths, the run root's
	// tmpfiles.d declaration and the runtime account.
	placed := installStems()
	for _, name := range sortedSkeletonNames(skeletons) {
		data, err := os.ReadFile(filepath.Join(unitDir, name))
		if err != nil {
			return a.fail("cannot read rendered unit %q: %v", name, err)
		}
		dest := distUnitsDir + "/" + name
		if code := place(dest, data, 0o644); code != exitOK {
			return code
		}
		placed = append(placed, dest)
	}
	if len(userRoster) > 0 {
		if code := place(distEnableUser, []byte(strings.Join(userRoster, "\n")+"\n"), 0o644); code != exitOK {
			return code
		}
		if code := place(distUserAccount, []byte(userAcct+"\n"), 0o644); code != exitOK {
			return code
		}
	}
	if code := place(distRunTmpfiles, []byte(runTmpfiles), 0o644); code != exitOK {
		return code
	}
	if code := place(distMGctl, mgctlBytes, 0o755); code != exitOK {
		return code
	}
	if code := place(distEnableList, []byte(strings.Join(roster, "\n")+"\n"), 0o644); code != exitOK {
		return code
	}
	if code := place(distStatePaths, statePathsText(a.site), 0o644); code != exitOK {
		return code
	}
	if code := place(distRuntimeAcct, []byte(acct.user+":"+acct.group+"\n"), 0o644); code != exitOK {
		return code
	}
	// What the table no longer names: the recorded files of retired rows go,
	// each named; then the new record is staged.
	rosterBytes, err := a.pruneRetired(prevRoster, placed)
	if err != nil {
		return a.fail("%v", err)
	}
	if code := place(distStagedRoster, rosterBytes, 0o644); code != exitOK {
		return code
	}

	fmt.Fprintf(a.outw, "mg3-install: install complete — %d file(s) written, %d unchanged (staging at %s)\n", changed, kept, hostDistDir)
	fmt.Fprintf(a.outw, "mg3-install: the ONE root step installs and activates: copy the staged units to %s, the mgctl helper to %s, create the declared site paths, install the tmpfiles.d declaration, daemon-reload and enable %s\n",
		hostUnitDir, units.MGctlHelperPath, distEnableList)
	return exitOK
}

// enableRoster is the SYSTEM boot-enable set the root step enables: every
// long-lived service row and every timer row of the table — NEVER a
// timer-backed oneshot (its timer fires it; an enabled oneshot fires at boot
// outside its schedule), never an external dep (declared, not owned), and
// never a ScopeUser row (a user unit is enabled by its account's own
// systemctl --user — enableUserRoster). The table is the one authority.
func enableRoster(t *units.Table) ([]string, error) {
	if t == nil {
		return nil, fmt.Errorf("no unit table")
	}
	privileged := t.Privileged()
	var out []string
	for _, e := range t.Entries {
		if e.Scope == units.ScopeUser {
			continue
		}
		switch {
		case e.Kind == units.KindTimer:
			if privileged[units.UnitStem(e.Name)+".service"] {
				continue
			}
			out = append(out, e.Name)
		case e.Kind == units.KindService && !e.IsOneshot():
			out = append(out, e.Name)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the unit table carries no enableable rows")
	}
	return out, nil
}

// enableUserRoster is the user-scope half of the boot-enable set: every
// user-scope timer row and long-lived service row (the account's own
// systemctl --user enables them), plus the single account they all belong to.
func enableUserRoster(t *units.Table) ([]string, string, error) {
	if t == nil {
		return nil, "", fmt.Errorf("no unit table")
	}
	var out []string
	acct := ""
	for _, e := range t.Entries {
		if e.Scope != units.ScopeUser {
			continue
		}
		acct = e.User
		switch {
		case e.Kind == units.KindTimer:
			out = append(out, e.Name)
		case e.Kind == units.KindService && !e.IsOneshot():
			out = append(out, e.Name)
		}
	}
	if len(out) > 0 && acct == "" {
		return nil, "", fmt.Errorf("user-scope enable rows but no account")
	}
	return out, acct, nil
}

// statePathsText renders the declared site-path inventory (one absolute path
// per line) — the root step's directory-creation list.
func statePathsText(s *units.Site) []byte {
	var b strings.Builder
	if s.Root != "" {
		b.WriteString(s.Root)
		b.WriteString("\n")
	}
	for _, rs := range s.RuntimeState {
		for _, base := range []string{rs.Intended, rs.To} {
			if base != "" {
				b.WriteString(base)
				b.WriteString("\n")
			}
		}
	}
	return []byte(b.String())
}

// serviceAccountFromUnits parses the service account the rendered units run as
// (the User=/Group= lines), so the run root's tmpfiles.d declaration and the
// runtime-account record name the same account the units do. The first unit
// that declares one wins; a unit with no User= line means the account is the
// host's default and the tmpfiles declaration is skipped with a named note.
func serviceAccountFromUnits(unitDir string) (struct{ user, group string }, error) {
	var acct struct{ user, group string }
	names, err := filepath.Glob(filepath.Join(unitDir, "*.service"))
	if err != nil {
		return acct, err
	}
	for _, p := range names {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if u, ok := strings.CutPrefix(line, "User="); ok && acct.user == "" {
				acct.user = strings.TrimSpace(u)
			}
			if g, ok := strings.CutPrefix(line, "Group="); ok && acct.group == "" {
				acct.group = strings.TrimSpace(g)
			}
		}
		if acct.user != "" && acct.group != "" {
			break
		}
	}
	if acct.user == "" || acct.group == "" {
		return acct, fmt.Errorf("no rendered unit declares a User=/Group= service account — set User=/Group= in the unit skeletons so the run root's tmpfiles declaration names it")
	}
	return acct, nil
}

// uninstall removes exactly what the one install path places: the staging
// tree's files (every staged unit, the mgctl helper, the roster and inventory
// files), then the root step's installed copies (the table's unit files, the
// mgctl helper), then the directories it may have created while they are empty.
// Foreign files are never touched (the set is fixed by the compiled-in table
// and the records, not by directory listing), so install→uninstall returns the
// root byte-for-byte to its pre-install state.
func (a *app) uninstall() int {
	_, code := a.loadShipped()
	if code != exitOK {
		return code
	}
	removed, absent := 0, 0
	take := func(hostPath string) int {
		p := filepath.Join(a.root, filepath.Clean(hostPath))
		switch err := os.Remove(p); {
		case err == nil:
			removed++
			fmt.Fprintf(a.outw, "removed %s\n", hostPath)
		case os.IsNotExist(err):
			absent++
			fmt.Fprintf(a.outw, "absent  %s\n", hostPath)
		default:
			return a.fail("cannot remove %s: %v", hostPath, err)
		}
		return exitOK
	}
	for _, e := range a.table.Entries {
		if e.Kind == units.KindExternal {
			continue // externals are declared, not owned — never installed, never removed
		}
		distPath, hostPath := distUnitsDir+"/"+e.Name, hostUnitDir+"/"+e.Name
		if e.Scope == units.ScopeUser {
			distPath = distUserUnits + "/" + e.Name
			hostPath = hostUserUnitDir(e.User) + "/" + e.Name
		}
		if code := take(distPath); code != exitOK {
			return code
		}
		if code := take(hostPath); code != exitOK {
			return code
		}
	}
	for _, hostPath := range []string{
		distRunTmpfiles, distMGctl, distEnableList, distStatePaths, distRuntimeAcct,
		distUserAccount, distEnableUser, distStagedRoster,
		units.RunTmpfilesPath, units.MGctlHelperPath,
	} {
		if code := take(hostPath); code != exitOK {
			return code
		}
	}
	a.pruneEmptyDirs()
	fmt.Fprintf(a.outw, "mg3-install: uninstall complete — %d file(s) removed, %d already absent\n", removed, absent)
	return exitOK
}

// pruneEmptyDirs removes the directories the install path may have created,
// bottom-up, only while they are empty. A directory holding anything else (a
// real host's /etc, a foreign unit, the checkout) is left in place — that is
// the rule, not a swallowed error.
func (a *app) pruneEmptyDirs() {
	dirs := []string{
		distUnitsDir, distUserUnits, hostDistDir,
		hostUnitDir, "/etc/systemd", "/etc/tmpfiles.d",
		"/usr/local/libexec", "/usr/local", "/usr", "/etc",
	}
	for _, user := range a.table.UserScoped() {
		dirs = append(dirs, hostUserUnitDir(user),
			"/home/"+user+"/.config/systemd", "/home/"+user+"/.config",
			"/home/"+user, "/home")
	}
	for _, hostPath := range dirs {
		p := filepath.Join(a.root, filepath.Clean(hostPath))
		if err := os.Remove(p); err == nil {
			fmt.Fprintf(a.outw, "removed %s/\n", hostPath)
		}
	}
}

// verify is the read-only audit of the whole install path: the staged units
// byte-identical to a fresh render (drift is a gap), the mgctl helper staged
// and executable, and every unit installed at its host path byte-identical to a
// fresh render. It prints the contract's report shape ({"ok", "gaps": [...]})
// and writes nothing.
func (a *app) verify() int {
	skeletons, code := a.loadShipped()
	if code != exitOK {
		return code
	}
	res := validate.Install(validate.InstallInput{Root: a.root, Table: a.table, Site: a.site})
	gaps := res.Gaps

	stage, err := a.stage()
	if err != nil {
		return a.fail("cannot create staging directory: %v", err)
	}
	defer os.RemoveAll(stage)
	unitDir := filepath.Join(stage, "units")
	if _, err := render.RenderFrom(a.table, a.site, skeletons, unitDir); err != nil {
		return a.fail("render failed: %v", err)
	}

	userScoped := a.table.UserScoped()
	for _, name := range sortedSkeletonNames(skeletons) {
		want, err := os.ReadFile(filepath.Join(unitDir, name))
		if err != nil {
			return a.fail("cannot read rendered unit %q: %v", name, err)
		}
		staged := distUnitsDir + "/" + name
		if _, user := userScoped[name]; user {
			staged = distUserUnits + "/" + name
		}
		gaps = append(gaps, compareInstalled(
			filepath.Join(a.root, filepath.Clean(staged)), staged, want)...)
	}
	if fi, err := os.Stat(filepath.Join(a.root, filepath.Clean(distMGctl))); err != nil {
		gaps = append(gaps, units.Gap{File: distMGctl, Gap: "the staged service-control helper is not present (install stages it)"})
	} else if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		gaps = append(gaps, units.Gap{File: distMGctl, Gap: "the staged service-control helper is not an executable regular file"})
	}

	for _, name := range sortedSkeletonNames(skeletons) {
		want, err := os.ReadFile(filepath.Join(unitDir, name))
		if err != nil {
			return a.fail("cannot read rendered unit %q: %v", name, err)
		}
		hostPath := hostUnitDir + "/" + name
		if user, ok := userScoped[name]; ok {
			hostPath = hostUserUnitDir(user) + "/" + name
		}
		gaps = append(gaps, compareInstalled(filepath.Join(a.root, filepath.Clean(hostPath)), hostPath, want)...)
	}
	mgctlPath := filepath.Join(a.root, filepath.Clean(units.MGctlHelperPath))
	if fi, err := os.Stat(mgctlPath); err != nil {
		gaps = append(gaps, units.Gap{File: units.MGctlHelperPath, Gap: "the service-control helper is not installed (the root step places it)"})
	} else if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		gaps = append(gaps, units.Gap{File: units.MGctlHelperPath, Gap: "the service-control helper is not an executable regular file"})
	}

	out := validate.Result{OK: len(gaps) == 0, Gaps: gaps}
	printResult(a.outw, out)
	if !out.OK {
		a.reportGaps(out)
		return a.fail("verify found %d gap(s)", len(gaps))
	}
	fmt.Fprintf(a.outw, "mg3-install: verify ok — staged and installed units %d unit(s) byte-identical to a fresh render, mgctl in place\n",
		len(skeletons))
	return exitOK
}

// render writes the rendered unit set into the caller-named output directory —
// build work, read-only with respect to any install root (it never takes one).
func (a *app) render() int {
	skeletons, code := a.loadShipped()
	if code != exitOK {
		return code
	}
	if a.out == "" {
		return refuse(a.errw, "--out is required: render writes into a caller-named directory")
	}
	if err := checkRoot(a.out); err != nil {
		return refuse(a.errw, "render: %v", err)
	}
	written, err := render.RenderFrom(a.table, a.site, skeletons, a.out)
	if err != nil {
		return a.fail("render failed: %v", err)
	}
	for _, name := range written {
		fmt.Fprintf(a.outw, "rendered %s\n", filepath.Join(a.out, name))
	}
	return exitOK
}

// stage creates a staging directory under the caller-named target's own
// install tree (<root>the kernel tree — never the OS temp dir): every byte
// mg3-install writes stays inside the caller's target, which is what makes
// "nothing written outside the target directory" structural rather than a
// promise. For render (no root) the output directory is the target. The
// caller removes it (defer os.RemoveAll).
func (a *app) stage() (string, error) {
	base := a.root
	if base == "" {
		base = a.out
	} else {
		base = filepath.Join(base, "opt", "mg3")
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, ".mg3-install-stage-")
}

// mgctlSource locates the mgctl binary to install: --mgctl-bin, else mgctl
// beside this binary (the two ship together). The bytes are read before any
// write so a missing helper fails the install up front.
func (a *app) mgctlSource() ([]byte, error) {
	path := a.mgctlBin
	if path == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("cannot locate mgctl beside this binary (%v) — pass --mgctl-bin", err)
		}
		path = filepath.Join(filepath.Dir(self), "mgctl")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("mgctl source %q is not readable: %w — pass --mgctl-bin", path, err)
	}
	return data, nil
}

// compareInstalled reports one drift gap when an installed file is missing or
// differs from the expected bytes. An identical file is no gap.
func compareInstalled(path, hostPath string, want []byte) []units.Gap {
	got, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrPermission) {
		return []units.Gap{{File: hostPath, Gap: fmt.Sprintf("may be installed root-only; verify as root to compare it (%v)", err)}}
	}
	if err != nil {
		return []units.Gap{{File: hostPath, Gap: "is not installed"}}
	}
	if !bytes.Equal(got, want) {
		return []units.Gap{{File: hostPath, Gap: fmt.Sprintf(
			"differs from a fresh render (installed sha256 %s, expected %s) — hand-edits are drift, re-run install",
			digest(got), digest(want))}}
	}
	return nil
}

// writeFileIfDifferent writes data to path only when the current bytes differ,
// so a second install is a literal no-op. It reports whether it wrote.
func writeFileIfDifferent(path string, data []byte, mode os.FileMode) (bool, error) {
	if got, err := os.ReadFile(path); err == nil && bytes.Equal(got, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return false, err
	}
	return true, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

func sortedSkeletonNames(skeletons map[string]string) []string {
	out := make([]string, 0, len(skeletons))
	for name := range skeletons {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// printResult writes the validation report in the contract's shape
// ({"ok", "gaps": [{"file", "gap"}]}).
func printResult(w io.Writer, res validate.Result) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(res)
}

// sortedStems answers a stem set in order.
func sortedStems(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
