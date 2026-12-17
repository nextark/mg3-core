package main

// The `--dry-run` verify mode for mg3-execution (the nine stems' boot
// contract): runtime credentials resolve, the registry and launch inputs
// load and the plane composes — then the readiness summary prints and the
// process exits 0 without connecting to the control stream, spawning a
// backend child or serving. The no-port proof is the held control-stream
// listener below: the stream client dials lazily, so a dry-run that
// connected (or a plane that spawned) would show up at this listener or in
// the process result. Missing runtime credentials fail named and non-zero
// exactly like boot. Process tests in the smoke_test style: the test builds
// and runs only its own binary against its own temp state dir.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

// gatewayCredentialEnv/wakeTokenFile are the boot layer's own names (main.go,
// wire-token-resolution.go); the test exercises exactly those sources.

// deployedConfigDir is the checkout's real config/ (the deployed config
// shape; read-only here).
func deployedConfigDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "example-registry")
}

// holdPort keeps one loopback port bound for the whole test.
func holdPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold a test port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, ln.Addr().(*net.TCPAddr).Port
}

func buildMG3Execution(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("no go toolchain to build the binary: %v", err)
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	bin := filepath.Join(t.TempDir(), "mg3-execution")
	build := exec.Command("go", "build", "-o", bin, "./core/cmd/mg3-execution")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build mg3-execution: %v\n%s", err, out)
	}
	return bin
}

// provisionCredential writes one fresh random runtime credential (256-bit,
// mode 0600) into the state dir — the exact shape `mg3-install install`
// provisions. Generated here, never a committed literal.
func provisionCredential(t *testing.T, stateDir, name string) {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate test credential: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, name), []byte(hex.EncodeToString(raw[:])+"\n"), 0o600); err != nil {
		t.Fatalf("provision test credential %s: %v", name, err)
	}
}

// noConnection asserts the held listener saw no inbound connection: proof
// that the dry-run neither listens nor dials this endpoint.
func noConnection(t *testing.T, ln net.Listener) {
	t.Helper()
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond))
	conn, err := ln.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("the dry-run opened a connection to its control-stream endpoint")
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("unexpected accept error on the held listener: %v", err)
	}
}

func TestDryRunConstructsWithoutConnectingOrSpawning(t *testing.T) {
	if os.Getenv("MG3_NO_PROCESS_TESTS") == "1" || testing.Short() {
		t.Skip("process tests disabled (MG3_NO_PROCESS_TESTS=1 or -short)")
	}
	bin := buildMG3Execution(t)
	stateDir := t.TempDir()
	provisionCredential(t, stateDir, gatewayCredentialFile)
	provisionCredential(t, stateDir, wakeTokenFile)

	// The control-stream endpoint is HELD by this test: a dry-run that
	// connected is caught by noConnection below; one that bound anything
	// would die on address-in-use.
	ln, streamPort := holdPort(t)
	streamAddr := "127.0.0.1:" + strconv.Itoa(streamPort)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin,
		"-config-dir", deployedConfigDir(t),
		"-state-dir", stateDir,
		"-control-stream", streamAddr,
		"--dry-run")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("mg3-execution --dry-run timed out:\n%s", out)
	}
	if err != nil {
		t.Fatalf("mg3-execution --dry-run must exit 0 on the deployed config shape: %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{
		"dry-run ok personas=",
		// units=/ports= on the DRY-RUN line report the CONFIGURED local
		// runners (models.json's `unit` specs, CO-14) with their endpoint
		// ports in sorted model-key order. The example registry's two local
		// models are model-x:18080 and model-y:18081 (sorted model-key order,
		// so model-x is the FIRST entry — no leading comma).
		"units=",
		"model-x:18080",
		"model-y:18081",
		"stream=" + streamAddr,
		"state_dir=" + stateDir,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dry-run summary %q not found in:\n%s", want, text)
		}
	}
	noConnection(t, ln)
	t.Logf("dry-run output: %s", strings.TrimSpace(text))
}

func TestDryRunFailsNamedWithoutTheGatewayCredential(t *testing.T) {
	if os.Getenv("MG3_NO_PROCESS_TESTS") == "1" || testing.Short() {
		t.Skip("process tests disabled (MG3_NO_PROCESS_TESTS=1 or -short)")
	}
	bin := buildMG3Execution(t)
	// Empty state dir and both credential sources absent from the
	// environment: the boot fails named before anything is composed.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin,
		"-config-dir", deployedConfigDir(t),
		"-state-dir", t.TempDir(),
		"--dry-run")
	cmd.Env = withoutEnv(os.Environ(), gatewayCredentialEnv, wakeTokenEnv)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("mg3-execution --dry-run must fail non-zero without a gateway credential:\n%s", out)
	}
	if !strings.Contains(string(out), "no gateway credential") ||
		!strings.Contains(string(out), gatewayCredentialEnv) {
		t.Errorf("the credential gap is not named (want the env name %s):\n%s", gatewayCredentialEnv, out)
	}
	if strings.Contains(string(out), "dry-run ok") {
		t.Errorf("a failed dry-run printed a success summary:\n%s", out)
	}
}

// withoutEnv returns env minus the named variables.
func withoutEnv(env []string, names ...string) []string {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !drop[name] {
			out = append(out, kv)
		}
	}
	return out
}
