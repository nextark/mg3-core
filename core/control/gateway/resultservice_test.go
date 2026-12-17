package gateway

// result.service names the runtime that served the job (INV-gateway-8): the
// served model's own unit (the resident's included, CO-14), the model key for
// a runtime with no unit, and nothing when no model is known. A swappable peer
// served on the resident's card never reads as the resident (the 2026-11-03
// an excluded runtime first-start job did). A run on a remote slot never reads as a local
// unit, even when its served key equals a local model's (the 2026-11-24 device-b
// `card-b-q4` profile read as the local card-2's unit, CORE_REQUESTS R4).

import (
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

func TestServingUnitNamesTheRuntimeThatServed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {
			"res.a": {"id": "res.a", "path": "/m/res.a.gguf", "quantization": "Q6_K_M",
				"context": 4096, "kv_type": "Q8_K", "size_bytes": 1000,
				"host_ram_bytes":1,"unit": {"name": "mg3-llm-res-a.service", "host": "127.0.0.1", "port": 19193, "advertised": "res-a"}},
			"peer.u": {"path": "/m/peer.gguf", "quantization": "Q", "context": 1, "kv_type": "K",
				"mtp": false, "vision": false, "size_bytes": 1,
				"host_ram_bytes":1,"unit": {"name": "mg3-llm-peer-u.service", "host": "127.0.0.1", "port": 19093, "advertised": "peer-u"}},
			"remote.m": {"path": "/m/remote.gguf", "quantization": "Q", "context": 1, "kv_type": "K",
				"mtp": false, "vision": false, "size_bytes": 1}}}`,
		"cards.json": `{"cards": [{"uuid": "card-a", "bdf": "00000000:01:00.0", "vram_floor_mb": 3000,
			"resident_lane": "res.a", "resident_model_key": "res.a",
			"swappable_model_keys": ["peer.u"], "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
			"refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200}],
			"slots": {"remote-x": {"endpoint": "http://192.0.2.1:9096/v1/chat/completions",
				"enabled": true, "model": "remote.m"}}}`,
		"personas.json": `{"personas": [{"persona": "res.a", "capabilities": ["llm.chat"],
			"model": "res.a", "card_chain": ["card-a"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := writeFile(filepath.Join(dir, name), body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}

	cases := []struct {
		name, entry, model, want string
	}{
		{"resident served", "card-a", "res.a", "mg3-llm-res-a.service"},
		{"peer served on the resident's card", "card-a", "peer.u", "mg3-llm-peer-u.service"},
		{"runtime with no unit", "remote-x", "remote.m", "remote.m"},
		{"remote run of a key a local unit shares", "remote-x", "res.a", "res.a"},
		{"no served model", "card-a", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := servingUnit(reg, c.entry, c.model); got != c.want {
				t.Fatalf("servingUnit(%q, %q) = %q, want %q", c.entry, c.model, got, c.want)
			}
		})
	}
}
