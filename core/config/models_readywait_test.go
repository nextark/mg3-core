package config

// models_readywait_test.go — the per-model demand-start readiness ceiling
// (CORE_REQUESTS 2026-12-12 row 69): a model declares `ready_wait_secs`
// (models.json), read through the one named accessor (INV-config-6). A model
// that declares none reads 0 (the plane keeps its backendReadyWait fallback);
// a negative value fails the load by name; the live row pins the card-2 model-s
// peer's declaration (its measured 224.3 s cold load exceeds the 180 s
// constant, so it names the 300 s ceiling its launch needs).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readyWaitFixture(t *testing.T, declaration string) (*Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json": `{"models":{"r":{` + facts + declaration + `},"remote":{` + facts + `}}}`,
		"cards.json": `{` + `"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,` +
			`"resident_lane":"r","resident_model_key":"r"}]}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"r","card_chain":["A"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Load(dir)
}

func TestAModelWithNoDeclaredReadinessCeilingReadsZero(t *testing.T) {
	t.Parallel()
	reg, err := readyWaitFixture(t, ``)
	if err != nil {
		t.Fatalf("a model declaring no ceiling must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.ReadyWaitSecs(); got != 0 {
		t.Fatalf("ReadyWaitSecs() = %d, want 0 (not declared: the plane keeps the fallback)", got)
	}
}

func TestADeclaredReadinessCeilingReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := readyWaitFixture(t, `,"ready_wait_secs":300`)
	if err != nil {
		t.Fatalf("a declared ceiling must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.ReadyWaitSecs(); got != 300 {
		t.Fatalf("ReadyWaitSecs() = %d, want 300", got)
	}
}

func TestANegativeReadinessCeilingFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	_, err := readyWaitFixture(t, `,"ready_wait_secs":-1`)
	if err == nil || !strings.Contains(err.Error(), "ready_wait_secs") {
		t.Fatalf("err = %v, want it to name ready_wait_secs", err)
	}
}

