package lifecycle

// servedmodel_adopt_test.go — the resident-adopt branch of the R8 served-name
// rewrite (docs/CORE_REQUESTS.md 2026-11-28 personaN row): a persona-named
// request that lands on a RESIDENT-ADOPTED unit (the warm-resident path of
// startLocked, never started by this plane) reaches the engine under the unit's
// advertised id, exactly as a managed peer's does. Live 2026-11-30: while the
// card-2 was training-held, every persona-named job falling to the card-1's
// resident-adopted `card-1-model-q` (Model-B, alias-only) 404'd — the adopt
// branch built its Backend with managed nil, and withServedModel is a no-op on
// a nil managed, so the rewrite the managed path carries was exempted there.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// splitHostPort renders a test server URL's host/port for a config.Endpoint.
func splitHostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse test server URL %q: %v", rawURL, err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	return u.Hostname(), port
}

// configEndpointForTest builds the Endpoint a backend's spec points at (the
// capture server's loopback endpoint).
func configEndpointForTest(host string, port int) *config.Endpoint {
	return &config.Endpoint{Host: host, Port: port}
}

// captureCompletionServer answers one chat completion and captures the request
// body's fields (the same shape as servedmodel_test.go's server).
func captureCompletionServer(t *testing.T) (*httptest.Server, chan map[string]json.RawMessage) {
	t.Helper()
	got := make(chan map[string]json.RawMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]json.RawMessage
		_ = json.Unmarshal(raw, &obj)
		got <- obj
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// A resident-adopted unit whose engine serves only its advertised alias (the
// Model-B card-1-model-q shape) is asked for the advertised id, whatever persona
// selector the caller named; the caller's other fields pass unchanged. The
// pre-fix adopt branch kept Backend.managed nil, so the rewrite below did not
// happen and this call would have 404'd at the engine (the 2026-11-30 live
// mg3-persona-p cluster).
func TestResidentAdoptedUnitIsAskedByItsServedName(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{adoptUnit: true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	// The warm endpoint serves the decided model's own artifact path (the
	// readiness probe's identity, as adoption_test.go proves).
	m.probeFor = func(StartSpec) Probe {
		return servingProbe{models: []string{"/var/lib/mg3/models/chat.gguf"}}
	}

	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatalf("Start (adopt): %v", err)
	}
	if b.unit != adoptUnit {
		t.Fatalf("backend unit = %q, want the warm resident unit %q", b.unit, adoptUnit)
	}
	if len(uc.starts) != 0 {
		t.Fatalf("unit starts = %v, want none (the warm resident is adopted, never started twice)", uc.starts)
	}

	// The completion must leave the manager's unit endpoint and reach a live
	// engine: re-point this backend's spec at the capture server (the unit's
	// endpoint itself is the 59997 port from the temp registry; the rewrite is
	// the assertion, not the transport).
	srv, got := captureCompletionServer(t)
	host, port := splitHostPort(t, srv.URL)
	b.spec.Endpoint = configEndpointForTest(host, port)

	// The caller named the PERSONA (the gateway's selector), not the engine's
	// served id — exactly the live 404 shape.
	if _, err := b.Complete(context.Background(), "job-adopt-alias",
		json.RawMessage(`{"model":"mg3-persona-p","messages":[],"temperature":0.7}`), card); err != nil {
		t.Fatalf("complete on the adopted backend: %v", err)
	}
	obj := <-got
	if string(obj["model"]) != `"model-chat"` {
		t.Fatalf("engine was asked for model %s, want the unit's advertised id \"model-chat\" (the unitManager registry's advertised value)", obj["model"])
	}
	if string(obj["temperature"]) != `0.7` {
		t.Fatalf("caller's fields changed: %v", obj)
	}
}

// The managed-path behavior is the contrast: when the advertised id EQUALS the
// model key (a llama-server engine that advertises its artifact path or its own
// key), the rewrite is an invisible no-op on the adopted backend too — the
// adoption never changes what a self-named engine already receives.
func TestResidentAdoptedSelfNamedEngineIsUnchanged(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{adoptUnit: true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	m.probeFor = func(StartSpec) Probe {
		return servingProbe{models: []string{"/var/lib/mg3/models/chat.gguf"}}
	}
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatalf("Start (adopt): %v", err)
	}
	srv, got := captureCompletionServer(t)
	host, port := splitHostPort(t, srv.URL)
	b.spec.Endpoint = configEndpointForTest(host, port)

	if _, err := b.Complete(context.Background(), "job-adopt-self",
		json.RawMessage(`{"model":"model-chat","messages":[]}`), card); err != nil {
		t.Fatalf("complete on the adopted backend: %v", err)
	}
	obj := <-got
	if string(obj["model"]) != `"model-chat"` {
		t.Fatalf("a self-named engine's model field changed: %v", obj)
	}
}
