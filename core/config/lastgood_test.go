package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// lastGoodDir writes a minimal valid registry; chain is persona p's card_chain.
func lastGoodDir(t *testing.T, chain string) string {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false`
	files := map[string]string{
		"models.json":   `{"models":{"r":{` + facts + `,"host_ram_bytes":1,"unit":{"name":"mg3-llm-r.service","host":"127.0.0.1","port":19001,"advertised":"r"}}}}`,
		"cards.json":    `{"cards":[{"id":"A","uuid":"GPU-A","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"r","resident_model_key":"r"}]}`,
		"personas.json": `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"r","card_chain":[` + chain + `]}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const goodChain, dupChain = `"A"`, `"A","A"` // dupChain: the 2026-11-24 crash-loop shape

func TestALiveConfigLoadsAsItself(t *testing.T) {
	t.Parallel()
	dir := lastGoodDir(t, goodChain)
	_, src, err := config.LoadOrLastGood(dir, t.TempDir())
	if err != nil || src.LastGood() || src.Dir != dir {
		t.Fatalf("src=%+v err=%v", src, err)
	}
}

func TestABrokenLiveConfigRunsOnTheLastGoodAndNamesTheError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := config.SaveLastGood(lastGoodDir(t, goodChain), root); err != nil {
		t.Fatal(err)
	}
	reg, src, err := config.LoadOrLastGood(lastGoodDir(t, dupChain), root)
	if err != nil {
		t.Fatalf("broken live config with a last-good must load, got %v", err)
	}
	if !src.LastGood() || !strings.Contains(src.LiveErr.Error(), "duplicate entry") {
		t.Fatalf("the live error must ride the source, got %+v", src)
	}
	if reg.PersonaCount() != 1 {
		t.Fatalf("last-good registry personas = %d", reg.PersonaCount())
	}
	// Dir is the resolved immutable snapshot, never the swappable link.
	if filepath.Base(src.Dir) == "current" {
		t.Fatalf("source dir must be resolved, got %s", src.Dir)
	}
}

func TestABrokenLiveConfigWithNoLastGoodFailsWithBothCauses(t *testing.T) {
	t.Parallel()
	_, _, err := config.LoadOrLastGood(lastGoodDir(t, dupChain), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "duplicate entry") || !strings.Contains(err.Error(), "no last-good") {
		t.Fatalf("want the live error and the missing last-good, got %v", err)
	}
}

func TestABrokenConfigNeverBecomesLastGood(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := config.SaveLastGood(lastGoodDir(t, dupChain), root); err == nil {
		t.Fatal("saving an invalid set must fail")
	}
	if _, err := os.Lstat(filepath.Join(root, "current")); !os.IsNotExist(err) {
		t.Fatalf("no snapshot may be published, lstat err=%v", err)
	}
}

func TestSavingTheSameSetTwiceKeepsOneSnapshotAndNewSetsPruneOld(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	a, b := lastGoodDir(t, goodChain), lastGoodDir(t, goodChain)
	c := lastGoodDir(t, goodChain)
	for tag, d := range map[string]string{"b": b, "c": c} { // a distinct but valid set each
		p := filepath.Join(d, "models.json")
		raw, _ := os.ReadFile(p)
		if err := os.WriteFile(p, []byte(`{"_comment":"`+tag+`",`+string(raw[1:])), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{a, a, b, c} {
		if err := config.SaveLastGood(d, root); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 3 { // current + c + its predecessor b; a pruned
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("want current + 2 snapshots, got %v", names)
	}
}
