package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// 2026-10-29 wiring-audit (wake receipt parity): the route must speak the
// the original vocabulary (device_watchdog/http.py gateway_wakeup + the slot actor's
// request_wakeup) so the caller's own exit condition passes —
// `200 {"state":"ready","profile":<one of the launcher profiles>}`. The
// pre-change receipt always read {"state":"pending",...} and the caller's
// bounded wait loop therefore never exited (RECODED WRONG).

type fakeProfiles struct {
	report ProfileReport
}

func (f fakeProfiles) Snapshot() ProfileReport { return f.report }

func wakeReq(t *testing.T, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/runtime/device-a/wake", strings.NewReader(body))
	ctx := chi.NewRouteContext()
	ctx.URLParams.Add("slot", "device-a")
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, ctx))
}

func wakeDo(t *testing.T, f *clearFixture, body string) (int, wakeReceipt) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.s.handleWake(rec, wakeReq(t, body))
	var out wakeReceipt
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("receipt is not JSON: %v (%s)", err, rec.Body.String())
		}
	}
	return rec.Code, out
}

// TestWakeReceiptReadyNamesALauncherProfile is the acceptance shape: when the
// reported profile surface is ready and the slot serves a launcher profile,
// the receipt is `200 {"state":"ready","profile":<launcher name>}` — the
// caller exits. Both reported vocabularies resolve: the profiled-entry name
// passes through, the profile-free runtime key resolves by shared artifact
// path (the registry's alias idiom).
func TestWakeReceiptReadyNamesALauncherProfile(t *testing.T) {
	f := newClearFixture(t)
	delivered := 0
	f.s.wakeSink = func(string) error { delivered++; return nil }
	f.s.SetProfiles(fakeProfiles{ProfileReport{
		Reported: true, Ready: true,
		Loaded: map[string]string{"remote-device-a": "model-o.device-a"},
	}})

	status, r := wakeDo(t, f, "{}")
	if status != http.StatusOK || r.State != "ready" || r.Profile != "model-o-chat" {
		t.Fatalf("receipt = (%d %+v), want 200 ready/model-o-chat (the runtime key resolves by shared artifact path)", status, r)
	}
	if delivered != 1 {
		t.Errorf("wake deliveries = %d, want 1", delivered)
	}
	// The direct profiled-entry vocabulary passes through verbatim.
	f.s.SetProfiles(fakeProfiles{ProfileReport{
		Reported: true, Ready: true,
		Loaded: map[string]string{"remote-device-a": "model-coder-alt"},
	}})
	if status, r := wakeDo(t, f, "{}"); status != http.StatusOK || r.State != "ready" || r.Profile != "model-coder-alt" {
		t.Fatalf("receipt = (%d %+v), want 200 ready/model-coder-alt", status, r)
	}
}

// TestWakeReceiptPendingKeepsTheCallerLooping: not-ready / not-loaded /
// unreported reads pending (the caller's 2s retry loop continues) — never a
// fake ready, and never the pre-change shape that could not satisfy the exit
// condition.
func TestWakeReceiptPendingKeepsTheCallerLooping(t *testing.T) {
	f := newClearFixture(t)
	f.s.wakeSink = func(string) error { return nil }

	cases := []ProfileReport{
		{}, // no report at all (boot / departed peer)
		{Reported: true, Ready: false, Loaded: map[string]string{"remote-device-a": "model-o.device-a"}},
		{Reported: true, Ready: true, Loaded: map[string]string{}}, // positively nothing loaded
		{Reported: true, Ready: true, Loaded: map[string]string{"remote-device-a": "unknown-model"}},
	}
	for i, rep := range cases {
		f.s.SetProfiles(fakeProfiles{rep})
		status, r := wakeDo(t, f, "{}")
		if status != http.StatusOK || r.State != "pending" || r.Profile != "" {
			t.Fatalf("case %d: receipt = (%d %+v), want 200 pending with no profile", i, status, r)
		}
	}
}

// TestWakeFailClosedSeamNeverAnswersReady: the unwired/refused seam keeps the
// fail-closed behavior in the original vocabulary — 503 PENDING (the caller
// keeps waiting for the worker to return), never a fake success.
func TestWakeFailClosedSeamNeverAnswersReady(t *testing.T) {
	f := newClearFixture(t)
	f.s.SetProfiles(fakeProfiles{ProfileReport{
		Reported: true, Ready: true,
		Loaded: map[string]string{"remote-device-a": "model-o.device-a"},
	}})

	status, r := wakeDo(t, f, "{}") // wakeSink nil (unwired)
	if status != http.StatusServiceUnavailable || r.State != "pending" || r.Code == "" {
		t.Fatalf("unwired seam receipt = (%d %+v), want 503 pending with a code (never ready)", status, r)
	}
	f.s.wakeSink = func(string) error { return errWakeTest{} }
	status, r = wakeDo(t, f, "{}")
	if status != http.StatusServiceUnavailable || r.State != "pending" || r.Code == "" {
		t.Fatalf("refused seam receipt = (%d %+v), want 503 pending with a code", status, r)
	}
}

type errWakeTest struct{}

func (errWakeTest) Error() string { return "delivery refused" }

// TestWakeBlockedShapes: the `{}` body contract and the unknown slot answer
// the original's `blocked`/code vocabulary (the caller raises `Device-A wake blocked:
// <code>` on anything outside {200,503}×pending or 200-ready).
func TestWakeBlockedShapes(t *testing.T) {
	f := newClearFixture(t)
	f.s.wakeSink = func(string) error { return nil }
	f.s.SetProfiles(fakeProfiles{ProfileReport{Reported: true, Ready: true,
		Loaded: map[string]string{"remote-device-a": "model-o.device-a"}}})

	status, r := wakeDo(t, f, `{"x":1}`)
	if status != http.StatusBadRequest || r.State != "blocked" || r.Code != "wake_body_invalid" {
		t.Fatalf("bad body receipt = (%d %+v), want 400 blocked/wake_body_invalid", status, r)
	}
	status, r = wakeDo(t, f, `[]`)
	if status != http.StatusBadRequest || r.State != "blocked" {
		t.Fatalf("non-object body receipt = (%d %+v), want 400 blocked", status, r)
	}

	rec := httptest.NewRecorder()
	rq := httptest.NewRequest(http.MethodPost, "/v1/runtime/not-a-slot/wake", strings.NewReader("{}"))
	ctx := chi.NewRouteContext()
	ctx.URLParams.Add("slot", "not-a-slot")
	rq = rq.WithContext(context.WithValue(rq.Context(), chi.RouteCtxKey, ctx))
	f.s.handleWake(rec, rq)
	var out wakeReceipt
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusNotFound || out.State != "blocked" || out.Code != "unknown_slot" {
		t.Fatalf("unknown slot receipt = (%d %+v), want 404 blocked/unknown_slot", rec.Code, out)
	}
}
