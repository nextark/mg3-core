package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

func unitEntry(body string) string {
	return `{"models":{"s":{"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,` + body + `}}}`
}

const goodUnit = `"host_ram_bytes":1,"unit":{"name":"mg3-llm-s.service","host":"127.0.0.1","port":19092,"advertised":"srv","session_field":"f"}`

func TestParseManagedUnitsReadsTheDeclaredSpec(t *testing.T) {
	t.Parallel()
	got, err := config.ParseManagedUnits(json.RawMessage(unitEntry(goodUnit)))
	if err != nil {
		t.Fatal(err)
	}
	u := got["s"]
	if u == nil || u.Name != "mg3-llm-s.service" || u.Port != 19092 || u.Advertised != "srv" || u.SessionField != "f" {
		t.Fatalf("unit = %+v", u)
	}
	if ep := u.Endpoint(); ep.Host != "127.0.0.1" || ep.Port != 19092 {
		t.Fatalf("endpoint facts = %+v", ep)
	}
}

func TestParseManagedUnitsRefusesBadSpecsByName(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ body, want string }{
		"unknown key":  {`"host_ram_bytes":1,"unit":{"name":"mg3-a.service","host":"127.0.0.1","port":1,"advertised":"a","x":1}`, "unit.x"},
		"bad grammar":  {`"host_ram_bytes":1,"unit":{"name":"mg3 a.service","host":"127.0.0.1","port":1,"advertised":"a"}`, "unit.name"},
		"not loopback": {`"host_ram_bytes":1,"unit":{"name":"mg3-a.service","host":"10.0.0.1","port":1,"advertised":"a"}`, "unit.host"},
		"bad port":     {`"host_ram_bytes":1,"unit":{"name":"mg3-a.service","host":"127.0.0.1","port":0,"advertised":"a"}`, "unit.port"},
		"no identity":  {`"host_ram_bytes":1,"unit":{"name":"mg3-a.service","host":"127.0.0.1","port":1}`, "unit.advertised"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := config.ParseManagedUnits(json.RawMessage(unitEntry(tc.body)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestParseManagedUnitsRefusesASharedPort(t *testing.T) {
	t.Parallel()
	doc := `{"models":{
	 "a":{"host_ram_bytes":1,"unit":{"name":"mg3-a.service","host":"127.0.0.1","port":19092,"advertised":"a"}},
	 "b":{"host_ram_bytes":1,"unit":{"name":"mg3-b.service","host":"127.0.0.1","port":19092,"advertised":"b"}}}}`
	if _, err := config.ParseManagedUnits(json.RawMessage(doc)); err == nil || !strings.Contains(err.Error(), "port 19092") {
		t.Fatalf("err = %v, want the shared port named", err)
	}
}

func TestParseManagedUnitsRefusesADuplicateArrayID(t *testing.T) {
	t.Parallel()
	doc := `{"models":[{"id":"a"},{"id":"a"}]}`
	if _, err := config.ParseManagedUnits(json.RawMessage(doc)); err == nil || !strings.Contains(err.Error(), `duplicate model entry id "a"`) {
		t.Fatalf("err = %v, want the duplicate id named", err)
	}
}

// A model never runs as a child of mg3-execution (CO-14): the retired child
// launch spec is refused by name at load, never silently ignored.
func TestAModelNamingTheRetiredLaunchFailsTheLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": unitEntry(goodUnit + `,"launch":{"host":"127.0.0.1","port":2,"binary":"/bin/true"}`),
		"cards.json": `{"cards":[{"uuid":"GPU-1","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"s",
		  "resident_model_key":"s"}]}`,
		"personas.json": `{"personas":[{"persona":"s","capabilities":["llm.chat"],"model":"s","card_chain":["GPU-1"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := config.Load(dir); err == nil || !strings.Contains(err.Error(), "launch") ||
		!strings.Contains(err.Error(), "retired") {
		t.Fatalf("err = %v, want the retired launch refused by name", err)
	}
}

// The card's resident unit is its resident model's unit (CO-14). The retired
// card field is refused by name, even when it names that same unit.
func TestACardNamingTheRetiredResidentUnitFailsTheLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": unitEntry(goodUnit),
		"cards.json": `{"cards":[{"uuid":"GPU-1","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"s",
		  "resident_model_key":"s","resident_unit":"mg3-llm-s.service"}]}`,
		"personas.json": `{"personas":[{"persona":"s","capabilities":["llm.chat"],"model":"s","card_chain":["GPU-1"]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := config.Load(dir); err == nil || !strings.Contains(err.Error(), "cards.resident_unit") ||
		!strings.Contains(err.Error(), "retired") {
		t.Fatalf("err = %v, want the retired field refused by name", err)
	}
}
