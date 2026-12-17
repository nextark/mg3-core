package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// A model's `default_route_context` is the context ceiling a route to the
// runtime gets when the persona declares no max_context of its own (operator
// 2026-12-06). A runtime whose ceiling is reserved for one canonical coder
// (the 512K Model-Q4 lane) declares it, so every OTHER route — the vision/Persona-A
// personas and any future persona that omits max_context — is capped at it
// instead of inheriting the model's full context. Absent or 0 reads 0 (no
// runtime-level cap: the model's own context is the ceiling, the old
// behavior). A negative value is broken config and fails the load by name.

func defaultRouteFixture(t *testing.T, extra string) (*config.Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json": `{"models":{"r":{` + facts + extra + `}}}`,
		"cards.json":  `{` + `"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,` +
			`"resident_lane":"r","resident_model_key":"r"}]}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"r","card_chain":["A"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return config.Load(dir)
}

func TestDefaultRouteContextAbsentReadsZero(t *testing.T) {
	t.Parallel()
	reg, err := defaultRouteFixture(t, ``)
	if err != nil {
		t.Fatalf("a model declaring no default route context must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.DefaultRouteContext(); got != 0 {
		t.Fatalf("DefaultRouteContext() = %d, want 0 (no runtime-level cap)", got)
	}
}

func TestDefaultRouteContextDeclaredReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := defaultRouteFixture(t, `,"default_route_context":256000`)
	if err != nil {
		t.Fatalf("a declared default route context must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.DefaultRouteContext(); got != 256000 {
		t.Fatalf("DefaultRouteContext() = %d, want 256000", got)
	}
}

func TestDefaultRouteContextExplicitZeroReadsZero(t *testing.T) {
	t.Parallel()
	// An explicit 0 is the same declaration as absent: no runtime-level cap.
	// This is the negative contrast to a declared 256000.
	reg, err := defaultRouteFixture(t, `,"default_route_context":0`)
	if err != nil {
		t.Fatalf("an explicit 0 default route context must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.DefaultRouteContext(); got != 0 {
		t.Fatalf("DefaultRouteContext() = %d, want 0 (0 reads no cap)", got)
	}
}

func TestNegativeDefaultRouteContextFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	_, err := defaultRouteFixture(t, `,"default_route_context":-1`)
	if err == nil || !strings.Contains(err.Error(), "default_route_context") {
		t.Fatalf("err = %v, want it to name default_route_context", err)
	}
}
