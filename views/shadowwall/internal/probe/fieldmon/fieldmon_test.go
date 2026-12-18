package fieldmon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func fixturePgrep() string {
	return strings.Join([]string{
		`2112 /usr/bin/python3 /opt/field/bin/field-vm-capture.py`,
		`2181 bash /opt/field/bin/field-x11vnc-watchdog.sh run`,
		`643691 /home/operator/.local/share/field/webui-venv/bin/python /opt/field/bin/field-webui.py`,
		`1133010 ssh -N -T -o BatchMode=yes -i /opt/field/keys/field_vm_ed25519 -p 19324 -L 127.0.0.1:5905:127.0.0.1:5904 operator@127.0.0.1`,
		`3356727 ssh -N -o BatchMode=yes -i /opt/field/keys/field_vm_ed25519 -p 19324 -R 127.0.0.1:9090:127.0.0.1:9090 operator@127.0.0.1`,
		`777 qemu-system-x86_64 -name field-vm ...`,
		`888 bash /opt/field/bin/field-phone-autoattach.sh watch`,
		`/bin/zsh -c pgrep -af field|scrcpy`,
		``,
	}, "\n")
}

func runnerReturning(out string, err error) Runner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte(out), err
	}
}

func TestFetchNormal(t *testing.T) {
	var gotName string
	var gotArgs []string
	c := New()
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return []byte(fixturePgrep()), nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusUnauthorized) // live UI is auth-walled
	}))
	t.Cleanup(srv.Close)
	c.UIURL = srv.URL

	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotName != "pgrep" || len(gotArgs) != 2 || gotArgs[0] != "-af" {
		t.Errorf("command = %q %v", gotName, gotArgs)
	}

	want := Components{
		VM:              true,
		Capture:         true,
		WebUI:           true,
		PhoneAutoAttach: true,
		VNCWatchdog:     true,
		Tunnel:          true,
	}
	if snap.Components != want {
		t.Errorf("components = %+v, want %+v", snap.Components, want)
	}
	// The self-matching shell line must be filtered out: 7 real processes.
	if snap.ProcessCount != 7 {
		t.Errorf("process count = %d, want 7", snap.ProcessCount)
	}
	if !snap.UI.Reachable || snap.UI.StatusCode != 401 {
		t.Errorf("ui = %+v", snap.UI)
	}
}

func TestFetchEmptyValid(t *testing.T) {
	c := New()
	c.Run = runnerReturning("", nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	c.UIURL = srv.URL

	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.ProcessCount != 0 {
		t.Errorf("count = %d, want 0", snap.ProcessCount)
	}
	if (snap.Components != Components{}) {
		t.Errorf("components = %+v, want zero", snap.Components)
	}
	if !snap.UI.Reachable {
		t.Errorf("ui = %+v", snap.UI)
	}
}

// TestFetchPgrepExitOneNoMatch proves pgrep's exit 1 is a valid empty sample.
func TestFetchPgrepExitOneNoMatch(t *testing.T) {
	c := New()
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		// Real exit status 1: pgrep's "no processes matched" code.
		err := exec.Command("sh", "-c", "exit 1").Run()
		return nil, err
	}
	c.UIURL = "http://127.0.0.1:0/" // unreachable is fine: state, not error
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.ProcessCount != 0 {
		t.Errorf("count = %d, want 0", snap.ProcessCount)
	}
}

func TestFetchGarbageOutputSafe(t *testing.T) {
	// Invalid UTF-8 and NUL bytes must be tolerated, never panic.
	c := New()
	c.Run = runnerReturning("\x00\xff\xfe garbage \x00\r\nzsh -c pgrep\n", nil)
	c.UIURL = "http://127.0.0.1:0/"
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.ProcessCount != 1 {
		t.Errorf("count = %d, want 1 (garbage line counted, self-match dropped)", snap.ProcessCount)
	}
	if snap.Components != (Components{}) {
		t.Errorf("components = %+v, want zero", snap.Components)
	}
}

func TestFetchCommandError(t *testing.T) {
	c := New()
	c.Run = runnerReturning("", errors.New("pgrep: permission denied"))
	c.UIURL = "http://127.0.0.1:0/"
	snap, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindCommandFailed) {
		t.Fatalf("Fetch err = %v, want command_failed", err)
	}
	if snap != nil {
		t.Errorf("snapshot = %v, want nil", snap)
	}
}

func TestFetchTimeout(t *testing.T) {
	c := New()
	c.Timeout = 30 * time.Millisecond
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c.UIURL = "http://127.0.0.1:0/"
	_, err := c.Fetch(context.Background())
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}

func TestFetchUIUnreachableIsState(t *testing.T) {
	// UI down must not fail the fetch: reachability is the signal itself.
	c := New()
	c.Run = runnerReturning(fixturePgrep(), nil)
	c.UIURL = "http://127.0.0.1:1/"
	c.Timeout = 2 * time.Second
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.UI.Reachable {
		t.Errorf("ui = %+v, want unreachable", snap.UI)
	}
	if snap.UI.Err == nil {
		t.Error("ui error missing")
	}
	if !snap.Components.WebUI {
		t.Error("pgrep results lost alongside UI failure")
	}
}

func TestClassifyTunnelPatterns(t *testing.T) {
	cases := map[string]bool{
		`ssh -N -R 127.0.0.1:9090:127.0.0.1:9090 operator@127.0.0.1`: true,
		`ssh -N -R 9090:127.0.0.1:9090 host`:                         true,
		`/opt/field/bin/field-vm-tunnel.service exec ssh`:            true,
		`ssh -N -L 127.0.0.1:5905:127.0.0.1:5904 operator@x`:         false,
		`field-webui.py --port 7070`:                                 false,
	}
	for line, want := range cases {
		if got := isReverseTunnel(line); got != want {
			t.Errorf("isReverseTunnel(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestFetchCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := New()
	c.Run = runnerReturning("", nil)
	_, err := c.Fetch(ctx)
	if err == nil || !IsKind(err, KindTimeout) {
		t.Fatalf("Fetch err = %v, want timeout", err)
	}
}
