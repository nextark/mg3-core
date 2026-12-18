package device

import (
	"context"
	"strings"
	"testing"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam
)

// The typed control interface: closed routes, closed profiles, typed bodies.

func handle(t *testing.T, f *fixture, line string) seam.Response {
	t.Helper()
	req, err := seam.ParseRequest(line)
	if err != nil {
		t.Fatalf("request line %q unparsable: %v", line, err)
	}
	return f.c.Handle(context.Background(), req)
}

func TestRouterLifecycleAndStatus(t *testing.T) {
	f := newFixture(t)
	resp := handle(t, f, "GET /lifecycle")
	if resp.Status != 200 {
		t.Fatalf("lifecycle refused: %d %s", resp.Status, resp.Body)
	}
	life, err := seam.DecodeLifecycle(resp.Body)
	if err != nil {
		t.Fatalf("lifecycle body unreadable: %v", err)
	}
	if !life.Ready || life.Profile != "alpha" || life.Unit != fixtureUnit {
		t.Fatalf("lifecycle drift: %+v", life)
	}
	want := []string{
		"GET /lifecycle", "GET /status", "POST /control/start", "POST /control/stop",
		"POST /control/select/beta", "POST /control/select/alpha",
	}
	for _, line := range want {
		if !containsArg(life.Actions, line) {
			t.Fatalf("action set misses %q: %v", line, life.Actions)
		}
	}
	if !containsArg(life.RegisteredProfiles, "beta") {
		t.Fatalf("registered profiles missing: %v", life.RegisteredProfiles)
	}

	resp = handle(t, f, "GET /status")
	if resp.Status != 200 {
		t.Fatalf("status refused: %d %s", resp.Status, resp.Body)
	}
	if _, err := seam.DecodeStatus(resp.Body); err != nil {
		t.Fatalf("status body unreadable: %v", err)
	}
}

// TestRouterRejectsUnknownProfile: an unregistered select target is a 404
// with the name in the reason — never a silent selection.
func TestRouterRejectsUnknownProfile(t *testing.T) {
	f := newFixture(t)
	req := seam.Request{Method: "POST", Path: "/control/select/nope", Profile: "nope"}
	resp := f.c.Handle(context.Background(), req)
	if resp.Status != 404 || !strings.Contains(string(resp.Body), "nope") {
		t.Fatalf("unknown profile handled as %d %s", resp.Status, resp.Body)
	}
	if f.selection() != "alpha" {
		t.Fatalf("refused select changed the selection")
	}
}

func TestRouterClosedRouteSet(t *testing.T) {
	f := newFixture(t)
	for _, req := range []seam.Request{
		{Method: "GET", Path: "/nope"},
		{Method: "PUT", Path: "/status"},
		{Method: "POST", Path: "/control/erase"},
	} {
		resp := f.c.Handle(context.Background(), req)
		if resp.Status != 404 && resp.Status != 405 {
			t.Fatalf("open route accepted: %+v -> %d", req, resp.Status)
		}
		if _, err := seam.DecodeError(resp.Body); err != nil {
			t.Fatalf("refusal body unreadable: %v", err)
		}
	}
}

func TestRouterBusyConflict(t *testing.T) {
	f := newFixture(t)
	f.meta.slots[0].(map[string]any)["is_processing"] = true
	resp := handle(t, f, "POST /control/start")
	if resp.Status != 409 {
		t.Fatalf("busy handled as %d %s", resp.Status, resp.Body)
	}
	body, err := seam.DecodeError(resp.Body)
	if err != nil || !strings.Contains(body.Error, "device is busy") {
		t.Fatalf("busy reason lost: %s %v", resp.Body, err)
	}
}

func TestRouterSelectRoundTrip(t *testing.T) {
	f := newFixture(t)
	f.sys.afterStart = f.syncIdentity
	resp := handle(t, f, "POST /control/select/beta")
	if resp.Status != 200 {
		t.Fatalf("select refused: %d %s", resp.Status, resp.Body)
	}
	result, err := seam.DecodeTransitionResult(resp.Body)
	if err != nil {
		t.Fatalf("transition body unreadable: %v", err)
	}
	if result.Profile != "beta" || result.KVSave == nil {
		t.Fatalf("transition result drift: %+v", result)
	}
	if f.selection() != "beta" {
		t.Fatalf("selection not switched")
	}
}
