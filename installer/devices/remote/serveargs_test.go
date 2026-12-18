package remote

import (
	"strings"
	"testing"
)

// The render/parser agreement for the UNIT's serve ExecStart — the same
// class as the install-unit side (installunitargs_test.go): the rendered
// unit carries `remote-runtime serve -stock-binary PATH -stock-sha256 SHA`
// (subcommand first, value-form flags after) while the pre-fix dispatch
// accepted serve only as `len(args) == 1` (flags before the subcommand);
// the mismatch killed every start of the swapped-in unit and an apply once
// aborted at the unit swap's readiness gate. The argv under test is
// EXTRACTED from the render (never retyped) and run through the SAME
// function remote-runtime uses.

// extractServeExecStart returns the full serve argv the rendered unit's
// ExecStart carries (the leading "serve" token included; the binary token
// excluded).
func extractServeExecStart(t *testing.T, script string) []string {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(l, "ExecStart=") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("want exactly one ExecStart in the render, got %d", len(lines))
	}
	tokens := shellTokens(strings.TrimPrefix(lines[0], "ExecStart="))
	if len(tokens) == 0 || tokens[0] != DeployedRoot+"/remote-runtime" {
		t.Fatalf("rendered ExecStart has an unexpected shape: %q", lines[0])
	}
	return append([]string(nil), tokens[1:]...)
}

// POS + the mismatch class: the EXACT argv the rendered unit carries parses
// under the same function remote-runtime uses, stock pins carried through to the
// serve path. Cover the no-pins form too (StockBinary absent: serve is
// unpinned and stock profiles refuse by name in Serve).
//
// MUTATION CHECK (kept honest): restoring the pre-fix gate
// (`len(argv) != 1` in ParseServeArgs) makes this test fail on the rendered
// argv — the rendered-argv test is what binds the gate, not just the parse.
func TestRenderedServeArgvParses(t *testing.T) {
	in := testInput()
	script := renderOK(t, in)
	argv := extractServeExecStart(t, script)
	if len(argv) == 0 || argv[0] != "serve" {
		t.Fatalf("rendered ExecStart argv does not open with the serve subcommand: %v", argv)
	}
	got, err := ParseServeArgs(argv)
	if err != nil {
		t.Fatalf("rendered argv refused by the parser: %v\nargv: %v", err, argv)
	}
	if got != in.StockBinary {
		t.Errorf("parsed stock pin = %+v, want the rendered pin %+v", got, in.StockBinary)
	}

	unpinned := in
	unpinned.StockBinary = Artifact{}
	script = renderOK(t, unpinned)
	argv = extractServeExecStart(t, script)
	if len(argv) != 1 || argv[0] != "serve" {
		t.Fatalf("unpinned rendered ExecStart argv has an unexpected shape: %v", argv)
	}
	got, err = ParseServeArgs(argv)
	if err != nil {
		t.Fatalf("unpinned rendered argv refused by the parser: %v\nargv: %v", err, argv)
	}
	if got != (Artifact{}) {
		t.Errorf("unpinned form parsed stock pin = %+v, want absent", got)
	}
}

// NEG: the parser refuses the shapes the render cannot produce but a human
// might type. Every refusal carries the serve usage line and is a usage
// error (exit 2 at the dispatch — bound at process level in
// remoteruntime/main_test.go).
func TestParseServeArgsRefusals(t *testing.T) {
	sha := strings.Repeat("a", 64)
	cases := map[string][]string{
		"not a serve invocation":       {"install-unit", "--file", "/tmp/u"},
		"empty argv":                   {},
		"stray positional after serve": {"serve", "junk"},
		"positional before flags":      {"serve", "junk", "-stock-binary", "/usr/bin/llama-server", "-stock-sha256", sha},
		"unknown flag":                 {"serve", "-oops"},
		"flag missing its value":       {"serve", "-stock-binary"},
		"stock pair missing the sha":   {"serve", "-stock-binary", "/usr/bin/llama-server"},
		"stock pair missing the path":  {"serve", "-stock-sha256", sha},
		"stock sha malformed":          {"serve", "-stock-binary", "/usr/bin/llama-server", "-stock-sha256", "abc"},
	}
	for name, argv := range cases {
		if _, err := ParseServeArgs(argv); err == nil {
			t.Errorf("%s: parsed, want named refusal", name)
		} else if !strings.Contains(err.Error(), "remote-runtime serve") {
			t.Errorf("%s: refusal does not carry the usage line: %v", name, err)
		}
	}
	// POS: the = form and the bare unpinned form parse.
	got, err := ParseServeArgs([]string{"serve", "-stock-binary=/usr/bin/llama-server", "-stock-sha256=" + sha})
	if err != nil || got.Path != "/usr/bin/llama-server" || got.Sha256 != sha {
		t.Errorf("POS = form: got %+v err %v", got, err)
	}
	if got, err := ParseServeArgs([]string{"serve"}); err != nil || got != (Artifact{}) {
		t.Errorf("POS unpinned: got %+v err %v", got, err)
	}
}
