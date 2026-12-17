package lifecycle

// complete_timeout_test.go — the completion call's client-timeout safety net
// (complete.go's completionTimeout): with a DETACHED ctx (the audit
// lane-c-esc-interrupt.md failure class — nothing else bounds the call) a
// wedged backend must fail the completion inside the bound with a clear
// timeout error — never hang the run, never panic, never end in a silent
// empty success. The bound derives from the job wall clock (the fixture's 1s
// queue.job_wall_clock_seconds, INV-config-13), so the test injects a short
// bound through production config and never waits for the 3600s default.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// timeoutManager is the completion manager whose queue block carries a 1s job
// wall clock (the injected short bound). Only the tests OF that bound use it:
// a 1s bound is shorter than this host's first loopback connect of a freshly
// built test binary (measured 2026-11-12: ~1.02 s, one SYN retransmission, on
// the first dial of each new executable path, every later dial instant), so a
// test that is not about the bound and draws that dial times out.
func timeoutManager(t *testing.T) *Manager {
	t.Helper()
	return completionManager(t, `{"job_wall_clock_seconds": 1}`)
}

// completionManager builds the completion path's minimal manager over a temp
// registry with the given queue block (`{}` = the production default wall
// clock). The completion path touches only the registry (model context for
// admission, the wall clock for the safety bound), so no manager seams are
// exercised and none are stubbed.
func completionManager(t *testing.T, queueBlock string) *Manager {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {"model-chat": {"id": "model-chat",
			"path": "/var/lib/mg3/models/chat.gguf",
			"quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K",
			"size_bytes": 1000000,
			"host_ram_bytes":1,"unit": {"name": "mg3-llm-model-medium-27b.service", "host": "127.0.0.1", "port": 59996, "advertised": "model-chat"}}}}`,
		"cards.json": `{"cards": [
			{"uuid": "GPU-66666666-7777-8888-9999-000000000000", "bdf": "00000000:72:00.0",
			 "vram_floor_mb": 19000, "resident_lane": "model-chat",
			 "resident_model_key": "model-chat"}],
		 "queue": ` + queueBlock + `}`,
		"personas.json": `{"personas": [
			{"persona": "model-chat", "capabilities": ["llm.chat"],
			 "model": "model-chat", "card_chain": ["GPU-66666666-7777-8888-9999-000000000000"],
			 "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return &Manager{reg: reg}
}

// backendFor points one Backend's endpoint at a live test server.
func backendFor(t *testing.T, m *Manager, srv *httptest.Server) *Backend {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split test server address: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return &Backend{
		m:        m,
		ModelKey: "model-chat",
		spec:     StartSpec{Endpoint: &config.Endpoint{Host: host, Port: port}},
	}
}

// TestCompletionTimeoutBoundsAWedgedBackend is the safety net's proof: a
// backend that never answers within the bound fails the call with the named
// timeout error (the empty result beside its error — the run boundary maps it
// to job.error), and a stream that wedges mid-read is an error, not a
// silently truncated success. A detached ctx is used on purpose: the client
// timeout must bound the call without one.
//
// The test keeps no clock of its own (CO-17b): each wedged handler waits only
// for the client to leave, so the call returns only when the bound ends it,
// and the error proves that it did (a net timeout naming the client safety
// bound with the ctx live). A missing bound hangs, and the test binary's
// deadline fails it.
func TestCompletionTimeoutBoundsAWedgedBackend(t *testing.T) {
	t.Parallel()
	m := timeoutManager(t)

	// Phase 1 — the response never arrives. The handler drains the request
	// body first: net/http starts its disconnect notification only after the
	// body is consumed, so an undrained handler would hold the server open
	// regardless of the client's bound.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done() // the bounded client gave up: nothing to answer
	}))
	defer slow.Close()
	b := backendFor(t, m, slow)
	if got := b.completionTimeout(); got != time.Second {
		t.Fatalf("completionTimeout = %s, want the fixture's 1s job wall clock (INV-config-13)", got)
	}
	res, err := b.Complete(context.Background(), "job-wedge",
		json.RawMessage(`{"messages":[]}`), "entry-A")
	requireSafetyTimeout(t, err)
	if res.Err != nil || res.Payload != nil {
		t.Fatalf("a timed-out completion must return the empty result beside its error, got %+v", res)
	}

	// Phase 2 — the stream wedges MID-READ (one live delta, then silence):
	// the bound ends the read with the same named error, never a silently
	// truncated or empty synthesized success. Whether the delta lands before
	// the bound is the host's timing, so it is not asserted here (phase 3).
	wedged := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // see the phase-1 note on disconnects
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done() // then silence: the read wedges here
	}))
	defer wedged.Close()
	res2, err := backendFor(t, m, wedged).CompleteStream(context.Background(), "job-stream",
		json.RawMessage(`{"messages":[]}`), "entry-A", func(string) {})
	requireSafetyTimeout(t, err)
	if res2.Err != nil || res2.Payload != nil {
		t.Fatalf("a timed-out stream must return the empty result beside its error, got %+v", res2)
	}

	// Phase 3 — a stream that fails MID-READ keeps the delta it delivered and
	// is an error. Event order, no clock: the handler resets the connection
	// only after the client's callback has the delta, under the production
	// wall clock (no bound can fire first).
	got := make(chan struct{})
	reset := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		<-got
		panic(http.ErrAbortHandler) // the connection resets mid-stream
	}))
	defer reset.Close()
	deltas := 0
	res3, err := backendFor(t, completionManager(t, "{}"), reset).CompleteStream(context.Background(),
		"job-reset", json.RawMessage(`{"messages":[]}`), "entry-A", func(string) {
			deltas++
			if deltas == 1 {
				close(got)
			}
		})
	if err == nil {
		t.Fatalf("a stream reset mid-read must fail the completion, got silent success %+v", res3)
	}
	if deltas != 1 {
		t.Fatalf("the live delta delivered before the reset must survive, got %d deltas", deltas)
	}
}

// requireSafetyTimeout asserts err is the client safety bound's named timeout
// (complete.go completionFailure): a net timeout, named as the bound.
func requireSafetyTimeout(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a wedged backend must fail the completion, got a silent success")
	}
	var ne net.Error
	if !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "client safety bound") ||
		!errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("the timeout error must name the timeout and the bound, got %v", err)
	}
}

// stateUnits is a unit control that names each unit's state word.
type stateUnits struct{ state map[string]string }

func (u stateUnits) Stop(context.Context, string) error  { return nil }
func (u stateUnits) Start(context.Context, string) error { return nil }
func (u stateUnits) IsActive(_ context.Context, unit string) (bool, error) {
	return u.state[unit] == "active", nil
}
func (u stateUnits) State(_ context.Context, unit string) (string, error) { return u.state[unit], nil }

// A unit that died under a job and that nobody restarts (it reads inactive
// or failed) ends the run at once: the card is not held until the job wall
// clock for an endpoint that cannot come back. A unit systemd is restarting
// (activating) is waited for, as before.
func TestAUnitNobodyRestartsEndsTheRunAtOnce(t *testing.T) {
	t.Parallel()
	const unit = "mg3-llm-model-medium-27b.service"
	for _, tc := range []struct {
		state string
		waits bool
	}{{"inactive", false}, {"failed", false}, {"activating", true}} {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			m := completionManager(t, `{"job_wall_clock_seconds": 3600}`)
			srv := httptest.NewServer(http.NotFoundHandler())
			b := backendFor(t, m, srv)
			srv.Close() // the engine is gone: connection refused from now on
			m.unitControl = stateUnits{state: map[string]string{unit: tc.state}}
			b.unit = unit
			m.probeFor = func(StartSpec) Probe { return &HTTPProbe{ModelsURL: srv.URL + "/v1/models"} }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := b.Complete(ctx, "job-dead", json.RawMessage(`{"messages":[]}`), "entry-A")
				done <- err
			}()
			if !tc.waits {
				select {
				case err := <-done:
					if err == nil {
						t.Fatal("a completion against a dead engine succeeded")
					}
				case <-time.After(20 * time.Second):
					t.Fatal("the run waits for a unit nobody restarts: it would hold the card until the job wall clock")
				}
				return
			}
			select {
			case err := <-done:
				t.Fatalf("the run ended (%v) while systemd was restarting its unit", err)
			case <-time.After(300 * time.Millisecond):
			}
			cancel() // the caller leaves: the wait ends with it
			<-done
		})
	}
}

// The production unit control names the unit's state from the helper's own
// answer: the word systemctl is-active prints, whatever its exit code.
func TestAppctlStateIsTheHelpersWord(t *testing.T) {
	t.Parallel()
	answers := map[string]string{
		"mg3-llm-a.service": "active\n",
		"mg3-llm-b.service": "activating\n",
		"mg3-llm-c.service": "inactive\n",
		"mg3-llm-d.service": "",
	}
	c := &appctlControl{run: func(_ context.Context, args ...string) ([]byte, error) {
		out := answers[args[len(args)-1]]
		if out != "active\n" {
			return []byte(out), errors.New("exit status 3")
		}
		return []byte(out), nil
	}}
	for unit, want := range map[string]string{"mg3-llm-a.service": "active", "mg3-llm-b.service": "activating", "mg3-llm-c.service": "inactive"} {
		if got, err := c.State(context.Background(), unit); err != nil || got != want {
			t.Errorf("State(%s) = %q, %v; want %q", unit, got, err, want)
		}
	}
	if got, err := c.State(context.Background(), "mg3-llm-d.service"); err == nil {
		t.Errorf("a helper that names no state answered %q with no error", got)
	}
	if _, err := c.State(context.Background(), "not-ours.service"); err == nil {
		t.Error("a unit outside the helper's grammar was asked")
	}
}
