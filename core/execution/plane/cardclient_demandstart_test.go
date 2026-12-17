package plane

// The demand-start wire (2026-10-30, the live model-coding outage): every
// completion errored `run_failed:lifecycle: ... Post "http://127.0.0.1:9094/
// v1/chat/completions"` because the role's backend was down and the ensure
// treated a CRASHED backend as warm (only an ordered stop read not-warm). The
// acceptance: a request to a down backend LAUNCHES it and completes; a launch
// that never becomes ready fails bounded with a clear retryable error; and
// concurrent requests share one launch.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

// dsProbe is the readiness seam: ready only when armed (the launch's
// readiness), or never (the bounded-wait case).
type dsProbe struct {
	mu    sync.Mutex
	ready bool
}

func (p *dsProbe) Probe(context.Context) (lifecycle.ProbeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return lifecycle.ProbeResult{Reachable: true, Verified: p.ready, Models: []string{"model-coding"}}, nil
}

func (p *dsProbe) set(v bool) {
	p.mu.Lock()
	p.ready = v
	p.mu.Unlock()
}

// dsVRAM proves an abundant free-VRAM floor for the stop's drain proof.
type dsVRAM struct{}

func (dsVRAM) FreeBytes(context.Context, string) (int64, error) { return 1 << 40, nil }

// dsFixture builds the manager + card client over the fakes, with the model's
// unit serving the fake backend endpoint (the real POST path is exercised —
// "forwards successfully after readiness").
func dsFixture(t *testing.T, probe *dsProbe, endpoint string) (*cardClient, *ccUnits) {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	port := u.Port()
	models := `{"models": {"model-coding": {"id": "model-coding",
      "path": "/var/lib/mg3/models/model-coding.gguf",
      "host_ram_bytes":1,"unit": {"name": "` + ccUnitName + `", "host": "127.0.0.1", "port": ` + port + `, "advertised": "model-coding"}}}}`
	reg := wPRegistry(t, "http://127.0.0.1:59993", 300)
	sp := newCCUnits()
	mgr, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion:   lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:    func(lifecycle.StartSpec) lifecycle.Probe { return probe },
		VRAM:        dsVRAM{},
		StateOut:    func(string) {},
		UnitControl: sp,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	card := "GPU-11111111-2222-3333-4444-555555555555"
	return &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}, sp
}

// dsServer is the fake backend endpoint: a completion body on POST.
func dsServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
}

// TestDemandStartLaunchesDownBackendAndCompletes is the acceptance (a): a
// completion for a role whose backend is down LAUNCHES it (the mocked
// unit start), waits its readiness, and forwards successfully.
func TestDemandStartLaunchesDownBackendAndCompletes(t *testing.T) {
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{} // not ready: the backend is down
	cc, sp := dsFixture(t, probe, srv.URL)

	// The launch makes the endpoint ready (the mocked readiness after launch).
	go func() {
		for i := 0; i < 40 && sp.count() == 0; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		probe.set(true)
	}()

	res, err := cc.Complete(context.Background(), "job-1", json.RawMessage(`{"messages":[]}`), "card-A")
	if err != nil {
		t.Fatalf("demand-start completion: %v", err)
	}
	if !strings.Contains(string(res.Payload), "pong") {
		t.Fatalf("forwarded completion payload = %s, want the backend's pong (the forward must reach the launched backend)", res.Payload)
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("launches = %d, want exactly 1", got)
	}
}

// TestDemandStartRematerializesCrashedBackend is the regression pin for
// tonight's exact bug: a CRASHED backend (never ordered-stopped) is not warm —
// the next completion rematerializes the backend instead of POSTing into a
// dark port.
func TestDemandStartRematerializesCrashedBackend(t *testing.T) {
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{ready: true}
	cc, sp := dsFixture(t, probe, srv.URL)

	if _, err := cc.Complete(context.Background(), "job-1", json.RawMessage(`{}`), "card-A"); err != nil {
		t.Fatalf("first completion: %v", err)
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("launches after first completion = %d, want 1", got)
	}

	// The backend crashes (its endpoint goes dark; no ordered stop).
	sp.crash(ccUnitName)
	probe.set(false)
	// The relaunch brings the endpoint back up (the mocked readiness).
	go func() {
		for i := 0; i < 100 && sp.count() < 2; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		probe.set(true)
	}()

	res, err := cc.Complete(context.Background(), "job-2", json.RawMessage(`{}`), "card-A")
	if err != nil {
		t.Fatalf("completion after the crash: %v", err)
	}
	if !strings.Contains(string(res.Payload), "pong") {
		t.Fatalf("payload = %s, want the backend's pong", res.Payload)
	}
	if got := sp.count(); got != 2 {
		t.Fatalf("launches after the crash = %d, want 2 (the crashed backend must rematerialize)", got)
	}
}

// TestDemandStartNeverReadyFailsBoundedRetryable is the acceptance's negative:
// a launch that never becomes ready fails BOUNDED with a clear retryable
// error (never a bare Post error).
func TestDemandStartNeverReadyFailsBoundedRetryable(t *testing.T) {
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{} // never ready
	cc, _ := dsFixture(t, probe, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := cc.Complete(ctx, "job-1", json.RawMessage(`{}`), "card-A")
	if err == nil {
		t.Fatalf("a never-ready backend must fail the completion")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the failure took %v: it must be bounded", elapsed)
	}
	if !strings.Contains(err.Error(), "retryable") {
		t.Fatalf("the failure must be the clear retryable error, got %v", err)
	}
}

// TestDemandStartConcurrentRequestsShareOneLaunch is the acceptance's
// concurrency rule: concurrent completions for the same role share one launch
// (ensure serializes it; the waiters wait on the shared backend).
func TestDemandStartConcurrentRequestsShareOneLaunch(t *testing.T) {
	srv := dsServer(t)
	defer srv.Close()
	probe := &dsProbe{}
	cc, sp := dsFixture(t, probe, srv.URL)

	go func() {
		for i := 0; i < 40 && sp.count() == 0; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		probe.set(true)
	}()

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if _, err := cc.Complete(context.Background(), "job", json.RawMessage(`{}`), "card-A"); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent completion: %v", err)
	}
	if got := sp.count(); got != 1 {
		t.Fatalf("launches = %d, want 1 (concurrent requests share one launch)", got)
	}
}
