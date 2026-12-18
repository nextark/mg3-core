package remote

import (
	"flag"
	"fmt"
	"io"
)

// The `remote-runtime install-unit` argv parser — the ROOT SCRIPT's unit-swap
// invocation surface. It lives here beside the renderer (not inside the
// remote-runtime main) so one test can extract the EXACT invocation the rendered
// script produces and run it through the SAME parse function the device
// binary uses: a render/parser mismatch is a class of bug that stranded a
// live apply mid-swap and must never be typed twice.

// InstallUnitUsage is the one usage line (printed on every refusal).
const InstallUnitUsage = "usage: remote-runtime install-unit --file PATH --expect-sha SHA --was-active 0|1 --backup-dir DIR"

// InstallUnitArgs is one parsed install-unit invocation.
type InstallUnitArgs struct {
	// File is the staged new unit file (its pin self-checked by the caller).
	File string
	// ExpectSHA is the reviewed deployed unit's whole-file sha256 gate
	// ("" = no gate; the rendered script always passes the pin).
	ExpectSHA string
	// WasActive is the service's pre-swap activity (SwapUnit rollback).
	WasActive bool
	// BackupDir is the record-once bookkeeping directory.
	BackupDir string
}

// ParseInstallUnitArgs parses the verb's argv in the VALUE form: --was-active
// takes an explicit 0|1 argument. A bare bool flag would NOT consume the
// runtime value the rendered script passes (`--was-active "$WAS_ACTIVE"`);
// the stranded value then fails the positional check and aborts the
// operator's apply before the swap — exactly the failure this parser's
// shape prevents (bind-tested against the rendered invocation in
// installunitargs_test.go).
func ParseInstallUnitArgs(argv []string) (InstallUnitArgs, error) {
	fs := flag.NewFlagSet("install-unit", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // refusals carry the usage line themselves
	file := fs.String("file", "", "")
	expect := fs.String("expect-sha", "", "")
	wasActive := fs.String("was-active", "", "")
	backupDir := fs.String("backup-dir", "", "")
	if err := fs.Parse(argv); err != nil {
		return InstallUnitArgs{}, fmt.Errorf("%s: %v", InstallUnitUsage, err)
	}
	if fs.NArg() != 0 {
		return InstallUnitArgs{}, fmt.Errorf("%s: unexpected argument %q", InstallUnitUsage, fs.Arg(0))
	}
	var out InstallUnitArgs
	switch *wasActive {
	case "1":
		out.WasActive = true
	case "0":
		out.WasActive = false
	case "":
		return InstallUnitArgs{}, fmt.Errorf("%s: --was-active requires an explicit 0|1 value", InstallUnitUsage)
	default:
		return InstallUnitArgs{}, fmt.Errorf("%s: --was-active value %q must be 0 or 1", InstallUnitUsage, *wasActive)
	}
	if *file == "" {
		return InstallUnitArgs{}, fmt.Errorf("%s: --file is required", InstallUnitUsage)
	}
	if *backupDir == "" {
		return InstallUnitArgs{}, fmt.Errorf("%s: --backup-dir is required", InstallUnitUsage)
	}
	if *expect != "" && !hex64RE.MatchString(*expect) {
		return InstallUnitArgs{}, fmt.Errorf("%s: --expect-sha %q is not a whole-file sha256", InstallUnitUsage, *expect)
	}
	out.File = *file
	out.ExpectSHA = *expect
	out.BackupDir = *backupDir
	return out, nil
}
