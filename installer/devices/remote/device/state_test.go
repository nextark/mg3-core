package device

import (
	"os"
	"strings"
	"testing"
)

// Device-owned selection state: strict shape, atomic replace.

func TestSelectedStrictShape(t *testing.T) {
	f := newFixture(t)
	if got := f.selection(); got != "alpha" {
		t.Fatalf("seed selection wrong: %s", got)
	}
	neg := []string{
		`{"profile": "nope"}`,
		`{"profile": "alpha", "extra": 1}`,
		`{"profile": null}`,
		`{}`,
		`{"profile": "alpha"}{"profile": "alpha"}`,
		`[]`,
		`{"Profile": "alpha"}`,
	}
	for _, body := range neg {
		if err := os.WriteFile(f.cfg.SelectionPath, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := f.c.Selected(); err == nil {
			t.Errorf("invalid selection %s read as %q", body, got)
		}
	}
}

func TestWriteSelectionRejectsUnregisteredName(t *testing.T) {
	f := newFixture(t)
	if err := f.c.WriteSelection("nope"); err == nil {
		t.Fatalf("unregistered name written")
	}
	if err := f.c.WriteSelection("alpha; reboot"); err == nil {
		t.Fatalf("injection name written")
	}
	if f.selection() != "alpha" {
		t.Fatalf("refused write changed the selection")
	}
}

func TestWriteSelectionReplacesAtomically(t *testing.T) {
	f := newFixture(t)
	if err := f.c.WriteSelection("beta"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.cfg.SelectionPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "{\"profile\": \"beta\"}\n" {
		t.Fatalf("selection bytes wrong: %q", raw)
	}
	if f.selection() != "beta" {
		t.Fatalf("selection not updated")
	}
	// No staging file survives the replace.
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".new") || strings.HasPrefix(e.Name(), ".remote-publish-") {
			t.Fatalf("staging leftover %s", e.Name())
		}
	}
}

func TestProfilesLoadIsStrict(t *testing.T) {
	f := newFixture(t)
	path := f.cfg.Root + "/profiles.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), `"context_tokens": 43008,`, `"context_tokens": 43008, "drift": 1,`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Profiles(); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatalf("unknown field in device profiles not refused by name: %v", err)
	}
}
