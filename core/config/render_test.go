package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// renderFixture writes a two-card registry (card A with a heartbeat bound, card
// B without) whose cards.json carries the given render block ("" for none).
func renderFixture(t *testing.T, render string) (*config.Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	block := ""
	if render != "" {
		block = `"render":` + render + `,`
	}
	files := map[string]string{
		"models.json": `{"models":{"r":{` + facts + `}}}`,
		"cards.json": `{` + block + `"cards":[` +
			`{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"r","resident_model_key":"r",` +
			`"flip_hold_secs":60,"heartbeat_timeout_secs":180,"refusal_fresh_secs":120,"min_ttl_secs":30,"max_ttl_secs":7200},` +
			`{"id":"B","uuid":"GPU-B","bdf":"0000:02:00.0","vram_floor_mb":1,"resident_lane":"r","resident_model_key":"r"}]}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"r","card_chain":["A"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return config.Load(dir)
}

// The render block (docs/QUEUE_PLAN.md C.1): read through RenderExecutor, every
// refusal naming its field.
func TestRenderBlockLoadsAndRefusesByName(t *testing.T) {
	t.Parallel()
	reg, err := renderFixture(t, `{"_comment":"x","executors":{"persona-a":{"cards":["A"],"capacity":1000}}}`)
	if err != nil {
		t.Fatalf("valid block: %v", err)
	}
	e, ok := reg.RenderExecutor("persona-a")
	if !ok || e.Capacity() != 1000 || !e.HasCard("A") || e.HasCard("B") {
		t.Fatalf("executor = %+v ok=%v", e, ok)
	}
	if none, _ := renderFixture(t, ""); none == nil || len(none.RenderExecutorNames()) != 0 {
		t.Fatal("an absent block must register no executor")
	}
	cases := map[string]struct{ block, field string }{
		"unknown block key":    {`{"executors":{},"lanes":1}`, "render.lanes"},
		"no executors":         {`{}`, "render.executors"},
		"bad name":             {`{"executors":{"Persona-A":{"cards":["A"],"capacity":1}}}`, "render.executors.Persona-A"},
		"unknown entry key":    {`{"executors":{"persona-a":{"cards":["A"],"capacity":1,"slots":2}}}`, "render.executors.persona-a.slots"},
		"no cards":             {`{"executors":{"persona-a":{"cards":[],"capacity":1}}}`, "render.executors.persona-a.cards"},
		"unknown card":         {`{"executors":{"persona-a":{"cards":["A","Z"],"capacity":1}}}`, "render.executors.persona-a.cards[1]"},
		"duplicate card":       {`{"executors":{"persona-a":{"cards":["A","A"],"capacity":1}}}`, "render.executors.persona-a.cards[1]"},
		"card without a bound": {`{"executors":{"persona-a":{"cards":["B"],"capacity":1}}}`, "render.executors.persona-a.cards[0]"},
		"capacity 0":           {`{"executors":{"persona-a":{"cards":["A"],"capacity":0}}}`, "render.executors.persona-a.capacity"},
		"capacity 10001":       {`{"executors":{"persona-a":{"cards":["A"],"capacity":10001}}}`, "render.executors.persona-a.capacity"},
		"capacity 1.5":         {`{"executors":{"persona-a":{"cards":["A"],"capacity":1.5}}}`, "render.executors.persona-a.capacity"},
		"capacity missing":     {`{"executors":{"persona-a":{"cards":["A"]}}}`, "render.executors.persona-a.capacity"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := renderFixture(t, tc.block)
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("err = %v, want it to name %s", err, tc.field)
			}
		})
	}
}

// The example registry registers render-a on both cards.
func TestTheDeployedRenderBlockRegistersExternal(t *testing.T) {
	t.Parallel()
	reg, err := config.Load(filepath.Join("..", "..", "example-registry"))
	if err != nil {
		t.Fatalf("load the example registry: %v", err)
	}
	e, ok := reg.RenderExecutor("render-a")
	if !ok || len(e.Cards()) != 2 || e.Capacity() != 4 {
		t.Fatalf("render-a = %+v ok=%v, want both cards and capacity 4", e, ok)
	}
}
