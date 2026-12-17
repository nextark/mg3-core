package plane

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/wire"
)

func TestFreshStartGrantRetiresAnEarlierMissingGrantRefusal(t *testing.T) {
	t.Parallel()
	const card = "GPU-11111111-2222-3333-4444-555555555555"
	const model = "model-coding"
	models := `{"models":{"` + model + `":{"path":"/m/test.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,"host_ram_exclusion":true,"host_ram_bytes":1,"unit":{"name":"` + ccUnitName + `","host":"127.0.0.1","port":59994,"advertised":"` + model + `"}}}}`
	cards := `{"cards":[{"uuid":"` + card + `","bdf":"00000000:01:00.0","resident_lane":"` + model + `","resident_model_key":"` + model + `","vram_floor_mb":100,"flip_hold_secs":60,"heartbeat_timeout_secs":180,"refusal_fresh_secs":120,"min_ttl_secs":30,"max_ttl_secs":7200}]}`
	personas := `{"personas":[{"persona":"fixture","capabilities":["llm.chat"],"model":"` + model + `","card_chain":["` + card + `"],"default_priority":3}]}`
	dir := t.TempDir()
	for name, body := range map[string]string{"models.json": models, "cards.json": cards, "personas.json": personas} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	units := newCCUnits()
	m, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion: lifecycle.RegistryExclusion{Reg: reg}, VRAM: ccVRAM{}, UnitControl: units,
		ProbeFor: func(lifecycle.StartSpec) lifecycle.Probe { return ccProbe{} },
		StateOut: func(string) {}, UnitTicketDir: filepath.Join(dir, "tickets"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &cardClient{entry: card, card: card, key: model, mgr: m, serve: map[string]bool{model: true}}
	ctx := context.Background()
	if c.ensure(ctx) != nil || units.count() != 0 || c.refusal == nil {
		t.Fatal("missing grant must refuse and launch nothing")
	}
	c.refusalRetry = time.Now().Add(time.Hour) // still in cooldown for both reoffers
	g := wire.RuntimeGrant{Entry: card, Runtime: model, Decision: wire.RuntimeDecisionStart, GrantID: "first", JobID: "old", ExpiresAt: float64(time.Now().Add(-time.Minute).Unix())}
	m.RecordGrant(g)
	if c.ensure(ctx) != nil || units.count() != 0 {
		t.Fatal("expired grant cleared the refusal")
	}
	g.GrantID, g.JobID, g.ExpiresAt = "second", "new", float64(time.Now().Add(time.Minute).Unix())
	m.RecordGrant(g)
	if !c.EnsureRuntime(ctx, model) || !c.Readiness(ctx) || units.count() != 1 {
		t.Fatalf("fresh authority must start exactly one ready runtime; starts = %d", units.count())
	}
}
