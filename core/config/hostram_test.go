package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// hostFixture writes a one-card registry whose model "r" has the given body after
// its physical facts, and whose cards.json carries host (a top-level fragment,
// "" for none).
func hostFixture(t *testing.T, model, host string) (*config.Registry, error) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json": `{"models":{"r":{` + facts + model + `},"remote":{` + facts + `}}}`,
		"cards.json": `{` + host + `"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,` +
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

const rUnit = `,"unit":{"name":"mg3-llm-r.service","host":"127.0.0.1","port":19001,"advertised":"r"}`

// INV-arbiter-13: every model with a unit declares its host-RAM need; the load
// names the model and the field when it does not.
func TestAUnitModelWithoutAHostRAMFigureFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ body, want string }{
		"missing":           {rUnit, "is required for a model with a unit"},
		"negative":          {`,"host_ram_bytes":-1` + rUnit, "must be a nonnegative number"},
		"declared, no unit": {`,"host_ram_bytes":5`, "must be 0 or absent for a model with no unit"},
		"not an integer":    {`,"host_ram_bytes":"5"` + rUnit, "invalid model"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := hostFixture(t, tc.body, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if tc.want != "invalid model" && !strings.Contains(err.Error(), "models.r.host_ram_bytes") {
				t.Fatalf("err = %v, want it to name models.r.host_ram_bytes", err)
			}
		})
	}
}

func TestADeclaredFigureAndTheHostReserveReadThrough(t *testing.T) {
	t.Parallel()
	reg, err := hostFixture(t, `,"host_ram_bytes":1234`+rUnit, `"host":{"_comment":"c","ram_reserve_bytes":4096},`)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := reg.Model("r"); m.HostRAMBytes() != 1234 {
		t.Fatalf("HostRAMBytes = %d, want 1234", m.HostRAMBytes())
	}
	if m, _ := reg.Model("remote"); m.HostRAMBytes() != 0 {
		t.Fatalf("a model with no unit declares nothing, got %d", m.HostRAMBytes())
	}
	if n, ok := reg.HostRAMReserveBytes(); !ok || n != 4096 {
		t.Fatalf("HostRAMReserveBytes = %d,%v, want 4096,true", n, ok)
	}
	if _, ok := reg.Card("host"); ok {
		t.Fatal("the host block is not a card")
	}
	// Absent, the registry says so: the arbiter then admits nothing it must fit.
	bare, err := hostFixture(t, `,"host_ram_bytes":1`+rUnit, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bare.HostRAMReserveBytes(); ok {
		t.Fatal("no host block must read as no reserve")
	}
}

// A unit model may declare 0: the runtime needs no host RAM (the arbiter's
// zero-RAM managed spare, INV-arbiter-12 as amended 2026-12-04). The declaration
// reads through as 0 and the load is clean.
func TestAZeroDeclarationIsAValidFigureForAUnitModel(t *testing.T) {
	t.Parallel()
	reg, err := hostFixture(t, `,"host_ram_bytes":0`+rUnit, `"host":{"_comment":"c","ram_reserve_bytes":4096},`)
	if err != nil {
		t.Fatalf("host_ram_bytes:0 on a unit model must load: %v", err)
	}
	if m, _ := reg.Model("r"); m.HostRAMBytes() != 0 {
		t.Fatalf("HostRAMBytes = %d, want 0", m.HostRAMBytes())
	}
}

func TestABadHostBlockFailsTheLoadByName(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ host, want string }{
		"unknown key":  {`"host":{"ram_reserve_bytes":1,"ram_reserve_gib":1},`, "host.ram_reserve_gib"},
		"no reserve":   {`"host":{"_comment":"c"},`, "host.ram_reserve_bytes"},
		"zero reserve": {`"host":{"ram_reserve_bytes":0},`, "host.ram_reserve_bytes"},
		"not object":   {`"host":4,`, "host"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := hostFixture(t, `,"host_ram_bytes":1`+rUnit, tc.host)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The deployed registry carries the reserve: without it the ledger admits
// nothing it must fit.
func TestTheDeployedHostCarriesItsReserve(t *testing.T) {
	t.Parallel()
	reg, err := config.Load(filepath.Join("..", "..", "example-registry"))
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := reg.HostRAMReserveBytes(); !ok || n <= 0 {
		t.Fatalf("config/cards.json host.ram_reserve_bytes = %d,%v, want a positive reserve", n, ok)
	}
}
