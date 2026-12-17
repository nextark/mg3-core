package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// A model's `max_concurrent_jobs` is the number of independent generation
// sessions its backend admits CONCURRENTLY on one card (INV-execution-1 as
// amended). It is a physical artifact fact (the engine's own serving capacity),
// never a per-model constant in code: absent or 0 reads 1 (the serial floor),
// and a model that declares more opts into concurrent sessions on its entry.

func capacityFixture(t *testing.T, capacity string) (*config.Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json": `{"models":{"r":{` + facts + capacity + `},"remote":{` + facts + `}}}`,
		"cards.json": `{` + `"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,` +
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

func TestAModelWithNoDeclaredCapacityReadsTheSerialFloor(t *testing.T) {
	t.Parallel()
	reg, err := capacityFixture(t, ``)
	if err != nil {
		t.Fatalf("a model declaring no capacity must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.MaxConcurrentJobs(); got != 1 {
		t.Fatalf("MaxConcurrentJobs() = %d, want 1 (the serial floor)", got)
	}
}

func TestADeclaredCapacityReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := capacityFixture(t, `,"max_concurrent_jobs":2`)
	if err != nil {
		t.Fatalf("a declared capacity must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.MaxConcurrentJobs(); got != 2 {
		t.Fatalf("MaxConcurrentJobs() = %d, want 2", got)
	}
}

func TestAnExplicitZeroCapacityReadsTheSerialFloor(t *testing.T) {
	t.Parallel()
	// An explicit 0 is the same declaration as absent: the serial floor. This
	// is the negative contrast to a declared 2 — the accessor never returns 0.
	reg, err := capacityFixture(t, `,"max_concurrent_jobs":0`)
	if err != nil {
		t.Fatalf("an explicit 0 capacity must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.MaxConcurrentJobs(); got != 1 {
		t.Fatalf("MaxConcurrentJobs() = %d, want 1 (0 reads the serial floor)", got)
	}
}

func TestANegativeCapacityFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	_, err := capacityFixture(t, `,"max_concurrent_jobs":-1`)
	if err == nil || !strings.Contains(err.Error(), "max_concurrent_jobs") {
		t.Fatalf("err = %v, want it to name max_concurrent_jobs", err)
	}
}
