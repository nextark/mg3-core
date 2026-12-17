package config

// The persona cache identity mode (persona_cache, Model-Q4 KV spec Packet B):
// the typed opt-in field, the default-naming reader and the closed vocabulary.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// personaCacheRegistry writes a one-persona registry with the given
// persona_cache value (empty = the key absent) and loads it.
func personaCacheRegistry(t *testing.T, personaCache string) *Registry {
	t.Helper()
	dir := t.TempDir()
	models := `{"models": {"m": {"id": "m", "path": "/m.gguf", "quantization": "Q",
  "context": 100, "kv_type": "K", "size_bytes": 1}}}`
	cards := `{"cards": [{"uuid": "C1", "bdf": "00000000:01:00.0", "vram_floor_mb": 100,
  "resident_lane": "m", "resident_model_key": "m"}]}`
	personaRow := `{"persona": "p", "capabilities": ["llm.chat"], "model": "m", ` +
		`"card_chain": ["C1"], "default_priority": 3`
	if personaCache != "" {
		personaRow += `,"persona_cache": ` + jsonValue(personaCache)
	}
	personaRow += `}`
	files := map[string]string{
		"models.json":   models,
		"cards.json":    cards,
		"personas.json": `{"personas": [` + personaRow + `]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return reg
}

func jsonValue(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestPersonaCacheModeDefaultsToJob: the ABSENT field reads "job" — never ""
// (the reader names the default; the spec's "keep QC off by default" is
// satisfied by the default, not by a flag someone must remember).
func TestPersonaCacheModeDefaultsToJob(t *testing.T) {
	t.Parallel()
	reg := personaCacheRegistry(t, "")
	p, ok := reg.Persona("p")
	if !ok {
		t.Fatal("persona p missing")
	}
	if got := p.CacheMode(); got != "job" {
		t.Fatalf("CacheMode() = %q, want job (absent reads the named default)", got)
	}
}

// TestPersonaCacheModeAcceptsBothWordsAndRefusesOthers: the closed vocabulary
// — "job" and "persona_prefix" load; any other value fails by name.
func TestPersonaCacheModeAcceptsBothWordsAndRefusesOthers(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"job", "persona_prefix"} {
		reg := personaCacheRegistry(t, mode)
		p, ok := reg.Persona("p")
		if !ok {
			t.Fatalf("mode %q: persona missing", mode)
		}
		if got := p.CacheMode(); got != mode {
			t.Fatalf("CacheMode() = %q, want %q", got, mode)
		}
	}
	dir := t.TempDir()
	models := `{"models": {"m": {"id": "m", "path": "/m.gguf", "quantization": "Q",
  "context": 100, "kv_type": "K", "size_bytes": 1}}}`
	cards := `{"cards": [{"uuid": "C1", "bdf": "00000000:01:00.0", "vram_floor_mb": 100,
  "resident_lane": "m", "resident_model_key": "m"}]}`
	personas := `{"personas": [{"persona": "p", "capabilities": ["llm.chat"], "model": "m",
  "card_chain": ["C1"], "default_priority": 3, "persona_cache": "prefix"}]}`
	for name, body := range map[string]string{"models.json": models, "cards.json": cards,
		"personas.json": personas} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if _, err := Load(dir); err == nil {
		t.Fatal(`persona_cache "prefix" must fail by name (the vocabulary is job/persona_prefix)`)
	} else if got := err.Error(); !strings.Contains(got, "persona_cache") || !strings.Contains(got, "job or persona_prefix") {
		t.Fatalf("refusal must name the field and vocabulary, got %q", got)
	}
}
