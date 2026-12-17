package lifecycle

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// A managed engine that serves only its alias (Model-B) receives the unit's
// advertised id, whatever selector the caller named; the caller's other fields
// pass unchanged (2026-11-24/25: `mg3-card-1-model-q` answered 404 on the card-1).
func TestAManagedUnitIsAskedByItsServedName(t *testing.T) {
	t.Parallel()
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
	b := backendFor(t, completionManager(t, `{}`), srv)
	b.managed = &config.ManagedUnit{Name: "mg3-llm-x.service", Advertised: "card-1-model-q"}

	if _, err := b.Complete(context.Background(), "job-alias",
		json.RawMessage(`{"model":"mg3-card-1-model-q","messages":[],"temperature":0.7}`), "entry-A"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	obj := <-got
	if string(obj["model"]) != `"card-1-model-q"` {
		t.Fatalf("engine was asked for model %s, want the unit's served id \"card-1-model-q\"", obj["model"])
	}
	if string(obj["temperature"]) != `0.7` {
		t.Fatalf("caller's fields changed: %v", obj)
	}
}

// An ordinary (unmanaged) backend and a non-object body pass through untouched.
func TestServedModelLeavesOtherBodiesAlone(t *testing.T) {
	t.Parallel()
	plain := &Backend{}
	if got := string(plain.withServedModel(json.RawMessage(`{"model":"a"}`))); got != `{"model":"a"}` {
		t.Fatalf("an unmanaged backend rewrote the body: %s", got)
	}
	managed := &Backend{managed: &config.ManagedUnit{Advertised: "srv"}}
	if got := string(managed.withServedModel(json.RawMessage(`[1]`))); got != `[1]` {
		t.Fatalf("a non-object body must pass through, got %s", got)
	}
}
