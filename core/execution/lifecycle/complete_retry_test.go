package lifecycle

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The completion's transport retry (complete.go awaitRestart): a transport
// failure while the backend restarts is retried once the endpoint observes
// READY again; a transport failure against an endpoint that already reads
// READY is returned as the real failure — retries never inflate.

const retryModels = `{"object":"list","data":[{"id":"model-chat","object":"model"}]}`
const retryCompletion = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`

// restartingBackend models a backend restart: the first `dropFirst`
// completion connections are dropped at the transport (hijack + close) and
// the first `notReadyProbes` readiness probes answer 503 (the endpoint is
// coming back); then both serve normally. attempts counts completion requests.
func restartingBackend(t *testing.T, dropFirst, notReadyProbes int, attempts, probes *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			if int(probes.Add(1)) <= notReadyProbes {
				http.Error(w, "loading", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(retryModels))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		n := attempts.Add(1)
		if int(n) <= dropFirst {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close() // the client sees EOF: a transport failure, no status
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(retryCompletion))
	}))
}

// retryManager is the completion manager with a 5 s job wall clock: room for
// one configured observation hold (the default 1 s) inside the bound.
func retryManager(t *testing.T) *Manager {
	t.Helper()
	return completionManager(t, `{"job_wall_clock_seconds": 5}`)
}

// retryBackend wires a backend whose readiness probe is the real HTTP probe
// against the test server (the restart is observed, never assumed).
func retryBackend(t *testing.T, srv *httptest.Server) *Backend {
	t.Helper()
	m := retryManager(t)
	m.probeFor = func(StartSpec) Probe { return &HTTPProbe{ModelsURL: srv.URL + "/v1/models"} }
	b := backendFor(t, m, srv)
	b.readyAt = time.Now() // the backend had been ready before (a restart, not a birth)
	// Host property (re-measured 2026-11-12, not the toolchain): the FIRST
	// loopback dial of a freshly built executable stalls ~1.02 s (one SYN
	// retransmission); every later dial is instant (timeoutManager's note).
	// One warm GET against a THROWAWAY server keeps
	// the attempt counts about the retry — and leaves no pooled connection to
	// the backend under test, whose closing would make net/http replay the
	// POST on its own (its idempotent-replay rule for reused connections).
	warm := httptest.NewServer(http.NotFoundHandler())
	if resp, err := (&http.Client{Timeout: time.Second}).Get(warm.URL); err == nil {
		resp.Body.Close()
	}
	warm.Close()
	return b
}

func TestCompletionRetriesOnceTheRestartedBackendReadsReady(t *testing.T) {
	t.Parallel()
	var attempts, probes atomic.Int32
	srv := restartingBackend(t, 1, 1, &attempts, &probes)
	defer srv.Close()
	b := retryBackend(t, srv)

	start := time.Now()
	res, err := b.Complete(context.Background(), "job-restart", json.RawMessage(`{"messages":[]}`), "entry-A")
	if err != nil {
		t.Fatalf("a completion racing a restart must succeed on the retry, got %v", err)
	}
	if res.Err != nil || len(res.Payload) == 0 {
		t.Fatalf("retried completion result = %+v, want the backend's answer", res)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("completion attempts = %d, want exactly 2 (the dropped one and its retry)", got)
	}
	// One not-ready observation, one configured hold (1 s), one ready
	// observation, the retry — well inside the 5 s wall clock.
	if got := probes.Load(); got < 2 {
		t.Fatalf("readiness probes = %d, want the not-ready and the ready observation (the retry waits on readiness)", got)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("the retry took %s; it must follow the readiness observation, not the wall clock", elapsed)
	}
}

func TestCompletionTransportFailureAgainstAReadyBackendIsNotInflated(t *testing.T) {
	t.Parallel()
	var attempts, probes atomic.Int32
	srv := restartingBackend(t, 1<<30, 0, &attempts, &probes) // every completion drops; the endpoint reads READY
	defer srv.Close()
	b := retryBackend(t, srv)

	start := time.Now()
	_, err := b.Complete(context.Background(), "job-eof", json.RawMessage(`{"messages":[]}`), "entry-A")
	if err == nil {
		t.Fatal("a transport failure against a READY backend must be returned, not retried into success")
	}
	// The endpoint read READY at the first re-observation: exactly one call
	// was made and the failure came back without waiting out the wall clock.
	if got := attempts.Load(); got != 1 {
		t.Fatalf("completion attempts = %d, want exactly 1 (no inflated retries)", got)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the failure took %s to return; a READY endpoint must not be waited on", elapsed)
	}
}
