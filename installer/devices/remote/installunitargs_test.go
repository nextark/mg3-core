package remote

import (
	"strings"
	"testing"
)

// The render/parser agreement for the ROOT SCRIPT's unit-swap invocation.
// The argv under test is EXTRACTED from the rendered script (never retyped):
// the failure class this binds is a render/parser mismatch — an apply once
// aborted mid-swap because the render passed `--was-active VALUE` while
// the device parser treated the flag as bare (the value failed the positional
// check, usage printed, `set -e` aborted before any unit write).

// shellTokens splits one rendered line into its quoted-aware tokens and
// strips the quotes (the generated line uses %q and "$VAR" quoting only).
func shellTokens(line string) []string {
	var out []string
	var cur strings.Builder
	inQ := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range line {
		switch {
		case r == '"':
			inQ = !inQ
		case r == ' ' && !inQ:
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

// extractInstallUnitArgv returns the tokens the rendered script passes to
// remote-runtime install-unit (the binary token excluded), with the three
// runtime shell variables substituted by the caller's values.
func extractInstallUnitArgv(t *testing.T, script string, file, wasActive, backupDir string) []string {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, `"$ROOT/remote-runtime" install-unit --file `) {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("want exactly one install-unit invocation in the render, got %d", len(lines))
	}
	tokens := shellTokens(lines[0])
	if len(tokens) < 2 || tokens[0] != "$ROOT/remote-runtime" || tokens[1] != "install-unit" {
		t.Fatalf("rendered invocation has an unexpected shape: %q", lines[0])
	}
	args := append([]string(nil), tokens[2:]...)
	for i := range args {
		switch args[i] {
		case "$UNIT_TMP":
			args[i] = file
		case "$WAS_ACTIVE":
			args[i] = wasActive
		case "$BACKUP_DIR":
			args[i] = backupDir
		}
	}
	return args
}

// POS + the mismatch class: the EXACT argv the render produces parses under
// the same function remote-runtime uses, for both was-active values.
func TestRenderedInstallUnitArgvParses(t *testing.T) {
	script := renderOK(t, testInput())
	for _, tc := range []struct {
		wasActive string
		want      bool
	}{
		{"0", false},
		{"1", true},
	} {
		args := extractInstallUnitArgv(t, script, "/tmp/unit.service", tc.wasActive, "/tmp/backup")
		got, err := ParseInstallUnitArgs(args)
		if err != nil {
			t.Fatalf("was-active=%s: rendered argv refused by the parser: %v\nargv: %v", tc.wasActive, err, args)
		}
		if got.WasActive != tc.want {
			t.Errorf("was-active=%s: parsed WasActive=%v, want %v", tc.wasActive, got.WasActive, tc.want)
		}
		if got.File != "/tmp/unit.service" || got.BackupDir != "/tmp/backup" {
			t.Errorf("was-active=%s: paths not carried through: %+v", tc.wasActive, got)
		}
		if got.ExpectSHA == "" {
			t.Errorf("was-active=%s: --expect-sha not carried through", tc.wasActive)
		}
	}
}

// NEG: the parser refuses the shapes the render cannot produce but a human
// might type — including the bare-flag form that caused the failed apply.
func TestParseInstallUnitArgsRefusals(t *testing.T) {
	cases := map[string][]string{
		"bare --was-active (the old mismatch form)": {"--file", "/tmp/u", "--expect-sha", strings.Repeat("a", 64), "--was-active", "--backup-dir", "/tmp/b"},
		"was-active missing":                        {"--file", "/tmp/u", "--backup-dir", "/tmp/b"},
		"was-active not 0|1":                        {"--file", "/tmp/u", "--was-active", "2", "--backup-dir", "/tmp/b"},
		"file missing":                              {"--was-active", "1", "--backup-dir", "/tmp/b"},
		"backup-dir missing":                        {"--file", "/tmp/u", "--was-active", "1"},
		"stray positional":                          {"--file", "/tmp/u", "--was-active", "0", "--backup-dir", "/tmp/b", "stray"},
		"unknown flag":                              {"--file", "/tmp/u", "--was-active", "0", "--backup-dir", "/tmp/b", "--oops"},
		"expect-sha malformed":                      {"--file", "/tmp/u", "--expect-sha", "abc", "--was-active", "0", "--backup-dir", "/tmp/b"},
	}
	for name, argv := range cases {
		if _, err := ParseInstallUnitArgs(argv); err == nil {
			t.Errorf("%s: parsed, want named refusal", name)
		} else if !strings.Contains(err.Error(), "install-unit") {
			t.Errorf("%s: refusal does not carry the usage line: %v", name, err)
		}
	}
	// POS: the = form and a bare "" expect-sha (no gate) also parse.
	got, err := ParseInstallUnitArgs([]string{"--file=/tmp/u", "--was-active=1", "--backup-dir=/tmp/b"})
	if err != nil || !got.WasActive || got.ExpectSHA != "" {
		t.Errorf("POS = form: got %+v err %v", got, err)
	}
}
