package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A caller that names a generic persona (a registry model key) is served as
// before and reported: GET /v1/queue/metrics `generic_personas` counts it per
// (persona, subject). A dedicated persona is never reported (operator
// 2026-11-25).
func TestAGenericPersonaIsServedAndReported(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	f.s.cancelSink = func(string, string) error { return nil }
	if !f.s.isGenericPersona("chat.t") {
		t.Fatal("chat.t is a model key in the fixture: it must read generic")
	}
	if f.s.isGenericPersona("no-such-model") {
		t.Fatal("a name that is no model key read generic")
	}
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions/async",
			strings.NewReader(`{"model":"mg3-chat.t","subject":"panel:persona-th","messages":[{"role":"user","content":"x"}]}`))
		rec := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("admit under a generic name = http %d, want 202 (served as before): %s", rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics = http %d: %s", rec.Code, rec.Body.String())
	}
	var m struct {
		Generic []genericPersonaUse `json:"generic_personas"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("metrics body: %v", err)
	}
	if len(m.Generic) != 1 || m.Generic[0].Persona != "chat.t" || m.Generic[0].Subject != "panel:persona-th" || m.Generic[0].Count != 2 {
		t.Fatalf("generic_personas = %+v, want one use of chat.t by panel:persona-th counted twice", m.Generic)
	}
	var g genericPersonas
	g.note(false, "persona-th-review", "x", "", 1)
	if len(g.snapshot()) != 0 {
		t.Fatal("a dedicated persona was reported")
	}
}
