package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// holdsFixture writes a two-card registry: card A serves its resident "r" and the
// peer "x"; card B serves "b". peer is x's entry body after its physical facts.
func holdsFixture(t *testing.T, peer string) (*config.Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json": `{"models":{
		  "r":{` + facts + `,"host_ram_bytes":1,"unit":{"name":"mg3-llm-r.service","host":"127.0.0.1","port":19001,"advertised":"r"}},
		  "b":{` + facts + `,"host_ram_bytes":1,"unit":{"name":"mg3-llm-b.service","host":"127.0.0.1","port":19002,"advertised":"b"}},
		  "x":{` + facts + peer + `}}}`,
		"cards.json": `{"cards":[
		  {"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"r","resident_model_key":"r","swappable_model_keys":["x"]},
		  {"id":"B","uuid":"GPU-B","bdf":"0000:02:00.0","vram_floor_mb":1,"resident_lane":"b","resident_model_key":"b"}]}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"r","card_chain":["A"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return config.Load(dir)
}

const xUnit = `,"host_ram_bytes":1,"unit":{"name":"mg3-llm-x.service","host":"127.0.0.1","port":19003,"advertised":"x"}`

func TestAnExcludedUnitDeclaresTheCardsItHolds(t *testing.T) {
	t.Parallel()
	reg, err := holdsFixture(t, `,"host_ram_exclusion":true,"holds_cards":["B"]`+xUnit)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	x, _ := reg.Model("x")
	if got := x.HoldsCards(); len(got) != 1 || got[0] != "B" || !x.Holds("B") || x.Holds("A") {
		t.Fatalf("holds = %v", got)
	}
	if r, _ := reg.Model("r"); len(r.HoldsCards()) != 0 {
		t.Fatalf("a model that declares nothing holds nothing, got %v", r.HoldsCards())
	}
}

func TestBadHoldsCardsFailTheLoadByName(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ peer, want string }{
		"an unknown card":                {`,"host_ram_exclusion":true,"holds_cards":["C"]` + xUnit, `card "C" which is not defined`},
		"its own entry":                  {`,"host_ram_exclusion":true,"holds_cards":["A"]` + xUnit, "its own entry"},
		"a card twice":                   {`,"host_ram_exclusion":true,"holds_cards":["B","B"]` + xUnit, `"B" twice`},
		"an empty list":                  {`,"host_ram_exclusion":true,"holds_cards":[]` + xUnit, "at least one card"},
		"not host-RAM-excluded":          {`,"holds_cards":["B"]` + xUnit, "only a host-RAM-excluded model with a unit"},
		"an excluded model with no unit": {`,"host_ram_exclusion":true,"holds_cards":["B"]`, "only a host-RAM-excluded model with a unit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := holdsFixture(t, tc.peer)
			if err == nil || !strings.Contains(err.Error(), "models.x.holds_cards") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want models.x.holds_cards naming %q", err, tc.want)
			}
		})
	}
}
