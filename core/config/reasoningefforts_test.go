package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// A model's `reasoning_efforts` declares the closed set of reasoning-effort
// words its backend accepts. An unknown word, a duplicate, or a non-list fails
// the load by name; a valid list reads back through the accessor.

func reasoningFixture(t *testing.T, efforts string) (*config.Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json": `{"models":{"r":{` + facts + efforts + `},"remote":{` + facts + `}}}`,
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

func TestAReasoningEffortsListIsValidAndReadsBack(t *testing.T) {
	t.Parallel()
	reg, err := reasoningFixture(t, `,"reasoning_efforts":["low","high","xhigh"]`)
	if err != nil {
		t.Fatalf("a valid reasoning_efforts list must load: %v", err)
	}
	m, ok := reg.Model("r")
	if !ok {
		t.Fatal("model r missing")
	}
	got := m.ReasoningEfforts()
	if len(got) != 3 || got[0] != "low" || got[1] != "high" || got[2] != "xhigh" {
		t.Fatalf("ReasoningEfforts() = %v, want [low high xhigh]", got)
	}
}

func TestAUnknownReasoningEffortWordFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	_, err := reasoningFixture(t, `,"reasoning_efforts":["low","turbo"]`)
	if err == nil || !strings.Contains(err.Error(), "turbo") ||
		!strings.Contains(err.Error(), "models.r.reasoning_efforts") {
		t.Fatalf("err = %v, want it to name the unknown word and models.r.reasoning_efforts", err)
	}
}

func TestADuplicateReasoningEffortFailsTheLoad(t *testing.T) {
	t.Parallel()
	_, err := reasoningFixture(t, `,"reasoning_efforts":["high","high"]`)
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("err = %v, want a duplicate-word error", err)
	}
}

func TestAModelWithNoReasoningEffortsReadsEmpty(t *testing.T) {
	t.Parallel()
	reg, err := reasoningFixture(t, ``)
	if err != nil {
		t.Fatalf("a model declaring no reasoning_efforts must load: %v", err)
	}
	m, _ := reg.Model("r")
	if got := m.ReasoningEfforts(); len(got) != 0 {
		t.Fatalf("ReasoningEfforts() = %v, want empty", got)
	}
}
