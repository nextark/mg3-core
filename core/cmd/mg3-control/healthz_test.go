package main

// GET /healthz (INV-installer-6) and the profile-state route at the wiring
// level, pinned to the RETIRED mg3 health contract (core/cmd/mg3-control/
// healthz.go; the deployed recovery checker
// the agent plane/opencode/recovery.js reads exactly these shapes):
//
//	GET /healthz      -> 200 {"status":"ok"} ONLY (liveness — unconditional)
//	GET /healthz?deep=1 -> 200 {"status":"ok","gateway":"ok","worker":{"status":"ok"}}
//	                     when config + stream + store + execution_ready;
//	                   -> 503 {"status":"degraded","gateway":"ok","worker":{"status":"unreachable"|"degraded","reason":…}}
//	                     (unreachable for config/store/stream gaps, degraded
//	                     for execution not ready) — the fact fields
//	                     (config_loaded, stream_listening, store_open,
//	                     execution_ready) remain in the deep body.
//
// The `?deep=1` readiness requires the execution plane's reported readiness
// over the REAL D15 stream (the listener's routed profile.state frames feed
// the provider), and a dead peer clears the truth.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// assertDeepHealthzShape pins the recovery checker's predicate on one DEEP
// body: 200 -> status ok + gateway ok + worker.status ok; 503 -> status
// degraded + gateway ok + worker.status in {unreachable, degraded} with a
// reason.
func assertDeepHealthzShape(t *testing.T, code int, body map[string]any) {
	t.Helper()
	if body["gateway"] != "ok" {
		t.Errorf("healthz gateway = %v, want ok", body["gateway"])
	}
	worker, _ := body["worker"].(map[string]any)
	if worker == nil {
		t.Fatalf("healthz body carries no worker object: %v", body)
	}
	switch code {
	case http.StatusOK:
		if body["status"] != "ok" {
			t.Errorf("200 healthz status = %v, want ok", body["status"])
		}
		if worker["status"] != "ok" {
			t.Errorf("200 healthz worker.status = %v, want ok", worker["status"])
		}
	case http.StatusServiceUnavailable:
		if body["status"] != "degraded" {
			t.Errorf("503 healthz status = %v, want degraded", body["status"])
		}
		if worker["status"] != "unreachable" && worker["status"] != "degraded" {
			t.Errorf("503 healthz worker.status = %v, want unreachable|degraded", worker["status"])
		}
		if reason, _ := worker["reason"].(string); reason == "" {
			t.Errorf("503 healthz worker.reason = %v, want the named gap", worker["reason"])
		}
	default:
		t.Fatalf("unexpected healthz code %d", code)
	}
}

// shallowHealthz asserts the shallow shape: 200 {"status":"ok"} ONLY.
func shallowHealthz(t *testing.T, url string) {
	t.Helper()
	body := getHealthz(t, url+"/healthz", http.StatusOK)
	if body["status"] != "ok" {
		t.Errorf("shallow healthz status = %v, want ok", body["status"])
	}
	if len(body) != 1 {
		t.Errorf("shallow healthz body = %v, want ONLY {\"status\":\"ok\"}", body)
	}
}

func TestHealthzPassesFromConfigFilesAlone(t *testing.T) {
	dir := deployedConfigDir(t)
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load on the deployed config must succeed: %v", err)
	}
	state := t.TempDir()
	handler, stream, err := wireGateway(reg, state, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("wireGateway must compose on the deployed config shape: %v", err)
	}
	defer stream.Stop()
	go stream.Serve() // main drives the accept loop; the test does the same
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Shallow healthz: liveness from config files alone (INV-installer-6's
	// fresh-host acceptance) — 200 {"status":"ok"} ONLY, unconditionally.
	shallowHealthz(t, srv.URL)

	// Deep before the execution plane reports: degraded (execution not
	// ready -> worker.status "degraded"), with the fact fields in the body.
	body := getHealthz(t, srv.URL+"/healthz?deep=1", http.StatusServiceUnavailable)
	assertDeepHealthzShape(t, http.StatusServiceUnavailable, body)
	for _, field := range []string{"config_loaded", "stream_listening", "store_open"} {
		if body[field] != true {
			t.Errorf("deep healthz %s = %v, want true", field, body[field])
		}
	}
	if body["execution_ready"] != false {
		t.Errorf("deep healthz execution_ready = %v, want false (no execution plane yet)", body["execution_ready"])
	}

	// The execution side reports over the REAL stream (the routed
	// profile.state frames feed the provider): deep turns healthy.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var client *wire.StreamClient
	client, err = wire.NewStreamClient(wire.StreamClientOptions{
		Addr: stream.Addr(), ReconnectInterval: 20 * time.Millisecond,
		OnEvent: func(wire.Event) {},
		OnConnect: func() {
			_ = client.Send(wire.ProfileState{Ready: true,
				Profiles: map[string]string{"card-GPU-11111111-2222-3333-4444-555555555555": "model-coding"}})
		},
	})
	if err != nil {
		t.Fatalf("NewStreamClient: %v", err)
	}
	runDone := make(chan struct{})
	go func() { defer close(runDone); _ = client.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if body := getHealthz(t, srv.URL+"/healthz?deep=1", 0); body["execution_ready"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("deep healthz never saw the execution plane's readiness report")
		}
		time.Sleep(50 * time.Millisecond)
	}
	body = getHealthz(t, srv.URL+"/healthz?deep=1", http.StatusOK)
	assertDeepHealthzShape(t, http.StatusOK, body)
	if body["execution_ready"] != true {
		t.Errorf("deep healthz execution_ready = %v, want true", body["execution_ready"])
	}

	// The peer dies: the reported truth clears (never stale fiction).
	cancel()
	<-runDone
	deadline = time.Now().Add(10 * time.Second)
	for {
		if body := getHealthz(t, srv.URL+"/healthz?deep=1", 0); body["execution_ready"] == false {
			assertDeepHealthzShape(t, http.StatusServiceUnavailable, body)
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("deep healthz kept a stale readiness report after the peer died")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestHealthzStoreFailsClosedOnBrokenState (NEG): a broken store makes the
// DEEP probe fail closed (503, worker unreachable with the named gap) — the
// shallow answer is liveness only and never reads state. Every other path
// falls through to the inner handler untouched.
func TestHealthzStoreFailsClosedOnBrokenState(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("inner"))
	})
	h := withHealthz(inner, func() healthzState {
		return healthzState{ConfigLoaded: true, StreamListening: true, StoreOpen: false}
	})

	// Shallow: liveness only — 200 {"status":"ok"} even with a broken store.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("shallow healthz with a broken store = %d, want 200 (liveness only)", rec.Code)
	}
	var shallow map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &shallow); err != nil {
		t.Fatalf("shallow healthz body is not JSON: %q", rec.Body.String())
	}
	if shallow["status"] != "ok" {
		t.Errorf("shallow healthz status = %v, want ok", shallow["status"])
	}
	if len(shallow) != 1 {
		t.Errorf("shallow healthz body = %v, want ONLY {\"status\":\"ok\"}", shallow)
	}

	// Deep: the store gap is worker "unreachable" (fail closed), never a
	// silent pass.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz?deep=1", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("deep healthz with a broken store = %d, want 503", rec.Code)
	}
	var deep map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &deep); err != nil {
		t.Fatalf("deep healthz body is not JSON: %q", rec.Body.String())
	}
	assertDeepHealthzShape(t, http.StatusServiceUnavailable, deep)
	if worker, _ := deep["worker"].(map[string]any); worker["status"] != "unreachable" {
		t.Errorf("deep healthz worker.status = %v, want unreachable (store gap)", worker["status"])
	}
	if deep["store_open"] != false {
		t.Errorf("deep healthz store_open = %v, want false", deep["store_open"])
	}

	// Every other path falls through to the inner handler untouched.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "inner" {
		t.Errorf("non-healthz request = %d %q, want the inner handler's answer", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Body.String() != "inner" {
		t.Errorf("POST /healthz must fall through to the gateway router, got %q", rec.Body.String())
	}
}

// getHealthz fetches the healthz endpoint. want==0 polls for any answer and
// returns the body without asserting the status.
func getHealthz(t *testing.T, url string, want int) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if want == 0 || resp.StatusCode == want {
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatalf("healthz body is not JSON: %q", raw)
				}
				return m
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if want != 0 {
		t.Fatalf("healthz %s never answered %d", url, want)
	}
	return nil
}

// TestHealthzReportsDrainingAsNotReady: once Drain ran, both the shallow and
// the deep probe answer 503 "draining" — a resuming caller's readiness gate
// must not pass against the process that is leaving (2026-11-02: it did, and
// the caller's six re-attach attempts burned in under a second).
func TestHealthzReportsDrainingAsNotReady(t *testing.T) {
	t.Parallel()
	handler := withHealthz(http.NotFoundHandler(), func() healthzState {
		return healthzState{ConfigLoaded: true, StreamListening: true, StoreOpen: true, ExecutionReady: true, Draining: true}
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	for _, path := range []string{"/healthz", "/healthz?deep=1"} {
		body := getHealthz(t, srv.URL+path, http.StatusServiceUnavailable)
		if body["status"] != "draining" {
			t.Errorf("%s status = %v, want draining", path, body["status"])
		}
	}
	deep := getHealthz(t, srv.URL+"/healthz?deep=1", http.StatusServiceUnavailable)
	if deep["gateway"] != "draining" || deep["reason"] != "gateway_restarting" || deep["draining"] != true {
		t.Errorf("deep draining body = %v", deep)
	}
}

// TestHealthzNamesALastGoodBoot (INV-config-16): a plane booted on the
// last-good snapshot stays healthy (status codes unchanged) and both bodies
// name the live config's failure, so a bad edit is never silent.
func TestHealthzNamesALastGoodBoot(t *testing.T) {
	t.Parallel()
	h := withHealthz(http.NotFoundHandler(), func() healthzState {
		return healthzState{ConfigLoaded: true, StreamListening: true, StoreOpen: true,
			ExecutionReady: true, ConfigError: "personas.p.card_chain: duplicate"}
	})
	for _, path := range []string{"/healthz", "/healthz?deep=1"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusOK || body["config_source"] != "last-good" ||
			body["config_error"] != "personas.p.card_chain: duplicate" {
			t.Errorf("%s = %d %v, want 200 naming the last-good boot", path, rec.Code, body)
		}
	}
}
