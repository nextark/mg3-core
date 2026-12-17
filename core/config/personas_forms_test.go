package config

// The 2026-10-31 persona-routing rulings, pinned as behavior: the `current`
// no-pin model binding ("whatever model is loaded"), `<target>@<model>` chain
// pins, and the retired personas staying unregistered (naming one at the queue
// is the typed unknown_persona refusal). (The excluded_runtime lanes were retired
// 2026-12-07; their names now bind card-1-model-q4-35b — see the persona-m-research
// block below and tests/contracts/config_profile_s_test.go.)
//
// The live assertions load the CHECKOUT's config/ (derived from this file's
// location, never a fixture), so the deployed data and the rulings cannot
// drift apart silently.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// and a pin entry may coexist for different targets). The registry is built
// here so the test proves the validation contract independent of any one
// deployment's data.
func TestChainPinAndCurrentFormsValidate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		persona string
		wantErr string
	}{
		{"bare and pinned entries together load", `{"model":"current","card_chain":["remote-device-b"],"capabilities":["llm.chat"],"priority":{"default":1}}`, ""},
		{"a pin must name a registered model", `{"model":"current","card_chain":["remote-device-b@nosuch-model"],"capabilities":["llm.chat"],"priority":{"default":1}}`, "pins model"},
		{"a local card pin in the serve set loads", `{"model":"current","card_chain":["GPU-11111111-2222-3333-4444-555555555555@model-y"],"capabilities":["llm.chat"],"priority":{"default":1}}`, ""},
		{"a local card pin outside the serve set is refused", `{"model":"current","card_chain":["GPU-11111111-2222-3333-4444-555555555555@nosuch"],"capabilities":["llm.chat"],"priority":{"default":1}}`, "pins model"},
		{"duplicate targets are refused", `{"model":"current","card_chain":["remote-device-b","remote-device-b"],"capabilities":["llm.chat"],"priority":{"default":1}}`, "duplicate"},
		{"a non-model binding still must resolve", `{"model":"nosuch-model","card_chain":["remote-device-b"],"capabilities":["llm.chat"],"priority":{"default":1}}`, "is not defined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := t.TempDir()
			writeTo := func(name string, raw []byte) {
				if err := os.WriteFile(filepath.Join(d, name), raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeTo("models.json", []byte(`{"models":{
				"model-x":{"id":"model-x","path":"/m/x","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,"host_ram_bytes":1,"unit":{"name":"mg3-llm-x.service","host":"127.0.0.1","port":19092,"advertised":"x","session_field":"f"}},
				"model-y":{"id":"model-y","path":"/m/y","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,"host_ram_bytes":1,"unit":{"name":"mg3-llm-y.service","host":"127.0.0.1","port":19093,"advertised":"y","session_field":"f"}},
				"model-remote":{"id":"model-remote","path":"/m/r","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1}
			}}`))
			writeTo("cards.json", []byte(`{"cards":[
				{"uuid":"GPU-11111111-2222-3333-4444-555555555555","bdf":"0000:01:00.0","vram_floor_mb":1,"resident_lane":"model-x","resident_model_key":"model-x","swappable_model_keys":["model-x","model-y"],"flip_hold_secs":1,"heartbeat_timeout_secs":1,"refusal_fresh_secs":1,"demand_fresh_secs":1,"flip_cooloff_secs":1}
			],"slots":{"remote-device-b":{"host":"h","port":1,"endpoint":"http://h:1/v1/chat/completions","enabled":true,"model":"profile-1","idle_grace_seconds":1,"switch_backoff_secs":1,"profiles":{"profile-1":{"model":"/m/r","context_tokens":1,"gpu_kv":true}}}}}`))
			writeTo("personas.json", []byte(`{"p1":`+tc.persona+`}`))
			_, err := Load(d)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want load, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want refusal %q, got a clean load", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("refusal %q does not name %q", err.Error(), tc.wantErr)
			}
		})
	}
}
