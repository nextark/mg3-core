package main

// The serve dispatch's usage-error EXIT SEMANTICS are part of the rendered
// invocation's contract: a rendered argv that fell through to usage + exit 2
// on every unit start once killed the swapped-in unit, and a refused serve
// argv must keep that shape (usage line, exit 2 — never exitAction's 64 or a
// partial run). The dispatch lives in main(), so the exit code is bound by
// running the built binary; the argv parse itself is bound by
// remote.TestRenderedServeArgvParses / TestParseServeArgsRefusals.

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildRemoteRuntime builds the device binary into t's temp dir (paths derived
// from the checkout's package directory).
func buildRemoteRuntime(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "remote-runtime")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build remote-runtime: %v: %s", err, out)
	}
	return bin
}

// NEG at process level: garbage after `serve` reaches the usage/refusal
// path — the usage line printed and exit 2 returned, the pre-fix
// fall-through's exit semantics.
func TestServeGarbageExitsUsage(t *testing.T) {
	t.Parallel()
	bin := buildRemoteRuntime(t)
	out, err := exec.Command(bin, "serve", "junk").CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("running %s serve junk: %v", bin, err)
		}
		code = ee.ExitCode()
	}
	if code != 2 {
		t.Errorf("garbage after serve exited %d, want 2 (the usage/refusal path); output: %s", code, out)
	}
	if !strings.Contains(string(out), "usage: remote-runtime serve") {
		t.Errorf("refusal did not carry the serve usage line: %s", out)
	}
}
