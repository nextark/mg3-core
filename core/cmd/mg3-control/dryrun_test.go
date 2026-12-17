package main

// The `--dry-run` verify mode (the nine stems' boot contract, the CHANGELOG's
// boot-layer entry): the WHOLE production composition is constructed from the
// deployed config shape and the readiness summary printed, without binding
// any port or serving — proved by pointing every bind flag at a port this
// test already holds: a dry-run that bound anything would die on
// address-in-use (that is also the live-host case: the deployed ports are
// held by the running services while a verify runs). Config gaps fail named
// and non-zero exactly like boot. Process tests in the smoke_test style: the
// test builds and runs only its own binary against its own temp state dir and
// touches no service or deployed port.

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// holdPort keeps one loopback port bound for the whole test. Success of a
// dry-run whose bind flags point at held ports is the no-port proof.
func holdPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold a test port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, ln.Addr().(*net.TCPAddr).Port
}

// buildMG3Control builds the real binary into the test's temp dir (the
// smoke_test build discipline: the test owns its build and nothing else).
func buildMG3Control(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("no go toolchain to build the binary: %v", err)
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	bin := filepath.Join(t.TempDir(), "mg3-control")
	build := exec.Command("go", "build", "-o", bin, "./core/cmd/mg3-control")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build mg3-control: %v\n%s", err, out)
	}
	return bin
}

func TestDryRunConstructsOnDeployedConfigShapeWithoutBinding(t *testing.T) {
	if os.Getenv("MG3_NO_PROCESS_TESTS") == "1" || testing.Short() {
		t.Skip("process tests disabled (MG3_NO_PROCESS_TESTS=1 or -short)")
	}
	bin := buildMG3Control(t)
	// Both bind points are ALREADY HELD by this test: a dry-run that bound a
	// listener would fail on address-in-use instead of exiting 0.
	_, bindPort := holdPort(t)
	_, streamPort := holdPort(t)
	bindAddr := "127.0.0.1:" + strconv.Itoa(bindPort)
	streamAddr := "127.0.0.1:" + strconv.Itoa(streamPort)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin,
		"-config-dir", deployedConfigDir(t),
		"-state-dir", t.TempDir(),
		"-bind", bindAddr,
		"-stream-addr", streamAddr,
		"--dry-run")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("mg3-control --dry-run timed out:\n%s", out)
	}
	if err != nil {
		t.Fatalf("mg3-control --dry-run must exit 0 against held ports (it binds nothing): %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{
		"dry-run ok personas=",
		"bind=" + bindAddr,
		"stream=" + streamAddr,
		"config_dir=" + deployedConfigDir(t),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dry-run summary %q not found in:\n%s", want, text)
		}
	}
	t.Logf("dry-run output: %s", strings.TrimSpace(text))
}

func TestDryRunFailsNamedOnAConfigGap(t *testing.T) {
	if os.Getenv("MG3_NO_PROCESS_TESTS") == "1" || testing.Short() {
		t.Skip("process tests disabled (MG3_NO_PROCESS_TESTS=1 or -short)")
	}
	bin := buildMG3Control(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin,
		"-config-dir", t.TempDir(), // empty: no models.json/cards.json/personas.json
		"-state-dir", t.TempDir(),
		"--dry-run")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("mg3-control --dry-run must fail non-zero on a config gap:\n%s", out)
	}
	if !strings.Contains(string(out), "mg3-control: config load failed") {
		t.Errorf("config gap is not named on stderr in the stem's own style:\n%s", out)
	}
	if strings.Contains(string(out), "dry-run ok") {
		t.Errorf("a failed dry-run printed a success summary:\n%s", out)
	}
}
