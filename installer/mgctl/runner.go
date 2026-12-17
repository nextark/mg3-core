package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/nextark/mg3-core/installer/units"
)

// sudoPath is the one sudo binary. -n (non-interactive) is mandatory on every
// call: the operator is never prompted for a password (the permission model of
// a sudoers-fronting control helper), and a grant that would need one fails
// instead.
const sudoPath = "/usr/bin/sudo"

// execFunc is the subprocess seam: argv in, captured stdout/stderr out.
type execFunc func(argv []string) (stdout, stderr []byte, err error)

// runner executes exactly one command shape: as the operator,
// `sudo -n /usr/local/libexec/mg3-mgctl <verb> <unit>` — one unit per call,
// matching that verb-unit line of the sudoers profile generated from the unit
// table. Invoked AS ROOT (the helper role: the operator reaches the profile's
// grant with `sudo -n <helper> …`) it runs `systemctl <verb> <unit>` directly —
// no second sudo hop, and its own fixed verb/unit set is the inner fence the
// policy must not assume. There is no broader systemctl path in mgctl.
type runner struct {
	sudo      string
	helper    string
	systemctl string
	exec      execFunc
	// euid is the privileged-invocation seam (nil = os.Geteuid): root means
	// the sudoers grant already carried us here.
	euid func() int
}

func defaultRunner() *runner {
	return &runner{sudo: sudoPath, helper: units.MGctlHelperPath, systemctl: units.SystemctlPath,
		exec: runExec, euid: os.Geteuid}
}

func (r *runner) call(v verb, unit string) (stdout, stderr []byte, err error) {
	if r.isRoot() {
		return r.exec([]string{r.systemctl, string(v), unit})
	}
	return r.exec([]string{r.sudo, "-n", r.helper, string(v), unit})
}

// isRoot reports whether this process is already privileged (the helper
// role reached through the sudoers grant).
func (r *runner) isRoot() bool {
	euid := r.euid
	if euid == nil {
		euid = os.Geteuid
	}
	return euid() == 0
}

// runExec is the real subprocess seam. Stdout and stderr are captured
// separately — which also keeps systemctl's pager off (its stdout is never a
// tty here), so output is delivered as-is.
func runExec(argv []string) (stdout, stderr []byte, err error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	err = cmd.Run()
	return so.Bytes(), se.Bytes(), err
}

// reason renders the precise failure reason: systemctl's exit code and its own
// stderr, never swallowed. When the command could not run at all, the spawn
// error is the reason.
func reason(err error, stderr []byte) string {
	msg := strings.TrimSpace(string(stderr))
	if ee, ok := err.(*exec.ExitError); ok {
		if msg == "" {
			msg = "(command produced no output)"
		}
		return fmt.Sprintf("systemctl exit %d: %s", ee.ExitCode(), msg)
	}
	if msg != "" {
		return fmt.Sprintf("%v: %s", err, msg)
	}
	return err.Error()
}
