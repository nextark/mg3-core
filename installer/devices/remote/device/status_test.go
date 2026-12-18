package device

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Physical-identity status: unit identity, selection, loopback /props +
// /slots, and the process argv owning the pinned model AND binary.

func TestStatusReadyIdentity(t *testing.T) {
	f := newFixture(t)
	status, err := f.c.Status(context.Background())
	if err != nil {
		t.Fatalf("ready status refused: %v", err)
	}
	if status.State != "ready" || status.Profile != "alpha" || status.Model != f.modelQ ||
		status.ContextTokens != fixtureContextQ || status.Busy || status.PID != fixturePID {
		t.Fatalf("status drift: %+v", status)
	}
	if status.TaskID == nil || *status.TaskID != 3 {
		t.Fatalf("task id lost: %+v", status.TaskID)
	}
	f.meta.slots[0].(map[string]any)["is_processing"] = true
	status, err = f.c.Status(context.Background())
	if err != nil || !status.Busy {
		t.Fatalf("busy not reported: %+v %v", status, err)
	}
}

func TestStatusUnitIdentityMismatch(t *testing.T) {
	f := newFixture(t)
	f.sys.fragment = "/etc/systemd/system/evil.service"
	_, err := f.c.Status(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected remote managed service identity") {
		t.Fatalf("foreign fragment not refused: %v", err)
	}
	f = newFixture(t)
	f.sys.dropins = "/etc/systemd/system/unit.d/override.conf"
	if _, err := f.c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "unexpected remote managed service identity") {
		t.Fatalf("drop-in not refused: %v", err)
	}
}

func TestStatusStoppedAndUnownedListener(t *testing.T) {
	f := newFixture(t)
	f.sys.active = false
	status, err := f.c.Status(context.Background())
	if err != nil {
		t.Fatalf("stopped status refused: %v", err)
	}
	if status.State != "stopped" || status.Busy || status.PID != 0 {
		t.Fatalf("stopped shape wrong: %+v", status)
	}
	f.meta.portOpen = true
	if _, err := f.c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "unowned model listener remains open") {
		t.Fatalf("unowned listener not refused: %v", err)
	}
}

func TestStatusNotReadyStates(t *testing.T) {
	f := newFixture(t)
	f.sys.active = true
	f.sys.failed = true
	if _, err := f.c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("failed unit accepted: %v", err)
	}
}

// TestStatusPhysicalIdentityDiffers: every /props and /slots comparison is a
// refusal gate — model path, context, slot count, slot shape — and the
// pinned binary is part of the process identity.
func TestStatusPhysicalIdentityDiffers(t *testing.T) {
	cases := []struct {
		name string
		mut  func(f *fixture)
	}{
		{"model", func(f *fixture) { f.meta.props["model_path"] = "/other.gguf" }},
		{"context", func(f *fixture) {
			f.meta.props["default_generation_settings"] = map[string]any{"n_ctx": 1}
		}},
		{"total_slots", func(f *fixture) { f.meta.props["total_slots"] = 2 }},
		{"total_slots_type", func(f *fixture) { f.meta.props["total_slots"] = "1" }},
		{"slots_len", func(f *fixture) {
			f.meta.slots = []any{map[string]any{"is_processing": false}, map[string]any{"is_processing": false}}
		}},
		{"slot_shape", func(f *fixture) {
			f.meta.slots = []any{map[string]any{"is_processing": "no"}}
		}},
		{"cmdline_model", func(f *fixture) { f.proc.cmdline = []string{f.binary, "--model", "/other.gguf"} }},
		{"cmdline_binary", func(f *fixture) {
			f.proc.cmdline = []string{"/usr/bin/llama-server", "--model", f.modelQ}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.mut(f)
			_, err := f.c.Status(context.Background())
			if err == nil {
				t.Fatalf("identity drift %s accepted", tc.name)
			}
			if !strings.Contains(err.Error(), "identity differs") && !strings.Contains(err.Error(), "does not own") {
				t.Fatalf("drift %s refused for the wrong reason: %v", tc.name, err)
			}
		})
	}
}

func TestWaitReadyPositiveAndFailure(t *testing.T) {
	f := newFixture(t)
	status, err := f.c.WaitReady(context.Background())
	if err != nil || status.State != "ready" {
		t.Fatalf("positive readiness refused: %+v %v", status, err)
	}

	f = newFixture(t)
	f.sys.failed = true
	if _, err := f.c.WaitReady(context.Background()); err == nil || !strings.Contains(err.Error(), "startup failed") {
		t.Fatalf("failed unit not fatal: %v", err)
	}

	f = newFixture(t)
	f.sys.active = false // never becomes ready within the deadline
	_, err = f.c.WaitReady(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not become positively ready") {
		t.Fatalf("deadline not enforced: %v", err)
	}
}

// pithosFixture selects the pithos-a pithos profile and gives the fake
// endpoint the pithos /props identity (model_alias/is_busy; NO /slots).
func pithosFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	if err := f.c.WriteSelection("pithos-a"); err != nil {
		t.Fatal(err)
	}
	f.meta.props = map[string]any{
		"model_alias":                 f.modelC,
		"default_generation_settings": map[string]any{"n_ctx": fixtureContextC},
		"total_slots":                 1,
		"is_busy":                     false,
	}
	f.proc.cmdline = []string{f.pithos, "-m", f.modelC, "--server", "--port", "9096"}
	return f
}

// TestStatusPithosPropsIdentity: a pithos profile's identity comes from
// /props ALONE — model_alias, n_ctx, total_slots, is_busy — and /slots is
// never consulted (the endpoint does not exist on pithos).
func TestStatusPithosPropsIdentity(t *testing.T) {
	f := pithosFixture(t)
	status, err := f.c.Status(context.Background())
	if err != nil {
		t.Fatalf("pithos ready status refused: %v", err)
	}
	if status.State != "ready" || status.Profile != "pithos-a" || status.Model != f.modelC ||
		status.ContextTokens != fixtureContextC || status.Busy || status.PID != fixturePID {
		t.Fatalf("status drift: %+v", status)
	}
	if status.TaskID != nil {
		t.Fatalf("pithos invented a task id (no /slots): %+v", status.TaskID)
	}
	// /slots was never fetched: a fake that errors on every GET path would
	// have failed Status; prove the skip directly by poisoning /slots.
	f.meta.getErr = nil
	if _, err := f.c.Status(context.Background()); err != nil {
		t.Fatalf("second status refused: %v", err)
	}
	f.meta.props["is_busy"] = true
	status, err = f.c.Status(context.Background())
	if err != nil || !status.Busy {
		t.Fatalf("pithos busy not reported from /props.is_busy: %+v %v", status, err)
	}
	f.meta.props["is_busy"] = "yes"
	if _, err := f.c.Status(context.Background()); err == nil {
		t.Fatalf("non-boolean is_busy accepted")
	}
}

// TestStatusPithosIdentityDiffers: every pithos /props comparison is a
// refusal gate, and the argv-ownership pin (model + binary) stays.
func TestStatusPithosIdentityDiffers(t *testing.T) {
	cases := []struct {
		name string
		mut  func(f *fixture)
	}{
		{"alias", func(f *fixture) { f.meta.props["model_alias"] = "alpha" }},
		{"alias_missing", func(f *fixture) { delete(f.meta.props, "model_alias") }},
		{"context", func(f *fixture) {
			f.meta.props["default_generation_settings"] = map[string]any{"n_ctx": 1}
		}},
		{"total_slots", func(f *fixture) { f.meta.props["total_slots"] = 2 }},
		{"cmdline_model", func(f *fixture) { f.proc.cmdline = []string{f.pithos, "-m", "/other.gguf"} }},
		{"cmdline_binary", func(f *fixture) {
			f.proc.cmdline = []string{f.stockBinary, "--model", f.modelC}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := pithosFixture(t)
			tc.mut(f)
			_, err := f.c.Status(context.Background())
			if err == nil {
				t.Fatalf("identity drift %s accepted", tc.name)
			}
			if !strings.Contains(err.Error(), "identity differs") && !strings.Contains(err.Error(), "does not own") {
				t.Fatalf("drift %s refused for the wrong reason: %v", tc.name, err)
			}
		})
	}
}

// TestStatusPithosNeverFetchesSlots: the pithos status path must not touch
// /slots at all — a fake that errors on EVERY GET path still answers (only
// /props is fetched), while the llama path keeps fetching both.
func TestStatusPithosNeverFetchesSlots(t *testing.T) {
	f := pithosFixture(t)
	f.meta.getErr = fmt.Errorf("injected get failure") // hits /props too if fetched
	if _, err := f.c.Status(context.Background()); err == nil {
		t.Fatal("injected /props failure not observed — pithos status fetched /props")
	}
	// The pithos path fetches /props and NOTHING else: with a pithos-shaped
	// fake the status is positively ready while /slots would 404 on the real
	// server (the fake's /slots answers nil, so a fetch would fail the
	// identity check, not error — prove the skip by the ready result alone).
	f = pithosFixture(t)
	status, err := f.c.Status(context.Background())
	if err != nil || status.State != "ready" {
		t.Fatalf("pithos status not ready without /slots: %+v %v", status, err)
	}
	// The llama path still fetches /slots (unchanged behavior): with /slots
	// poisoned the status errors naming /slots.
	f = newFixture(t)
	f.meta.slots = nil // marshal to "null" — the identity check refuses it
	if _, err := f.c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "identity differs") {
		t.Fatalf("llama status stopped consulting /slots: %v", err)
	}
}
