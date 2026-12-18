package remote_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/installer/devices/remote"
)

// The shared verdict table binding this pack's profile parse
// (remote.ParseProfiles) to the registry's own parse (config.Load's slots
// `profiles` decode) — the file doc.go, bundle.go and profile.go cite: the
// bundle's profiles.json carries exactly the registry's profile entries, so
// the two parses must admit and refuse the same shapes or the pack would
// build bundles the registry rejects (or vice versa).
//
// One verdict is DELIBERATELY not shared and is pinned here as the named
// divergence (INV-config-14's device-pack clause): a model entry with an
// ABSENT sha256 is unpinned-legal for legacy remote registries (the registry
// parse's carve-out for pre-digest legacy registries) while a device pack
// refuses
// it — device packs carry mandatory whole-file digests. When the INV-config-14
// amendment records that split in the registry policy, flip the registry
// expectation on that row to match and keep the pack's refusal.

// driftRow is one input shape and its verdict in each parse.
type driftRow struct {
	name        string
	profiles    string // a profiles.json body (the registry `profiles` block verbatim)
	wantAccept  bool   // the SHARED verdict (both parses)
	registryAlt bool   // named divergence: registry accepts-unpinned while the pack refuses
	wantSubstr  string // expected in a refusal's message (shared tail wording)
}

const (
	d1 = "8f6b24182258205e9e01e21f1f24a1f208c1e8115578825d202ce39976af20b6"
	d2 = "3793e1e6e2266919d6e015287221b41100175a98eddaba92e111aed3b05c93c4"
	d3 = "d0d8a9d511d11365b1fdb67c3a4f136409994b87afd7bce7e73349a222d3ba0d"
)

func driftTable() []driftRow {
	return []driftRow{
		{name: "valid_full_pair_set", wantAccept: true, profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "binary": {"path": "/b", "sha256": "` + d2 + `"}, "mmproj": {"path": "/mm.gguf", "sha256": "` + d3 + `"}}}`},
		{name: "valid_stock_binary_omits_pair", wantAccept: true, profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `"}}`},
		{name: "valid_pairs_explicit_null", wantAccept: true, profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "binary": null, "mmproj": null}}`},
		{name: "valid_metadata_key_skipped", wantAccept: true, profiles: `{"_comment": "registry metadata, not a profile", "m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `"}}`},

		{name: "missing_model", profiles: `{"m": {"context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `"}}`, wantSubstr: ".model: is required"},
		{name: "missing_context_tokens", profiles: `{"m": {"model": "/m.gguf", "gpu_kv": true, "sha256": "` + d1 + `"}}`, wantSubstr: ".context_tokens: is required"},
		{name: "nonpositive_context", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 0, "gpu_kv": true, "sha256": "` + d1 + `"}}`, wantSubstr: ".context_tokens: must be a positive integer"},
		{name: "missing_gpu_kv", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "sha256": "` + d1 + `"}}`, wantSubstr: ".gpu_kv: is required"},
		{name: "unknown_field", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "ctx": 1}}`, wantSubstr: "invalid profile"},
		{name: "duplicate_key_in_entry", profiles: `{"m": {"model": "/m.gguf", "model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `"}}`, wantSubstr: "duplicate key"},
		{name: "malformed_sha256_upper", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + strings.ToUpper(d1) + `"}}`, wantSubstr: "64 lowercase hex"},
		{name: "empty_sha256", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": ""}}`, wantSubstr: "64 lowercase hex"},
		{name: "partial_binary_pair", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "binary": {"path": "/b"}}}`, wantSubstr: ".binary.sha256: is required"},
		{name: "artifact_missing_path", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "mmproj": {"sha256": "` + d2 + `"}}}`, wantSubstr: ".mmproj.path: is required"},
		{name: "artifact_malformed_sha256", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "binary": {"path": "/b", "sha256": "xyz"}}}`, wantSubstr: "64 lowercase hex"},
		{name: "shared_digest_one_entry", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `", "binary": {"path": "/b", "sha256": "` + d1 + `"}}}`, wantSubstr: "digest duplicates"},
		{name: "empty_declared_block", profiles: `{}`, wantSubstr: "at least one profile"},
		{name: "empty_profile_name", profiles: `{"": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d1 + `"}, "m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true, "sha256": "` + d2 + `"}}`, wantSubstr: "must not be empty"},

		// THE named divergence (INV-config-14 device-pack clause): absent
		// model digest = unpinned-legal legacy registry entry (registry
		// carve-out) vs refused device-pack entry (mandatory pins here).
		{name: "missing_sha256", profiles: `{"m": {"model": "/m.gguf", "context_tokens": 32768, "gpu_kv": true}}`, registryAlt: true, wantSubstr: ".sha256: is required"},
	}
}

// registryAccepts runs the registry's own parse through the public loader:
// a minimal but valid models/personas fixture plus one remote slot carrying
// the profiles body under test. Accept = Load succeeds and registers the
// profile set verbatim.
func registryAccepts(t *testing.T, profilesBody string) (bool, string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("models.json", map[string]any{"m": map[string]any{
		"path": "/tmp/fixture.gguf", "quantization": "Q8_0",
		"context": 1, "kv_type": "q8_0", "size_bytes": 1}})
	write("personas.json", map[string]any{
		"p": map[string]any{"model": "m", "card_chain": []string{"remote-a"}}})
	var profiles json.RawMessage
	if err := json.Unmarshal([]byte(profilesBody), &profiles); err != nil {
		t.Fatalf("fixture body is not valid JSON: %v", err)
	}
	write("cards.json", map[string]any{
		"card-a": map[string]any{"uuid": "GPU-FIXTURE", "bdf": "0000:01:00.0", "vram_floor_mb": 1000, "resident_lane": "m", "resident_model_key": "m"},
		"slots": map[string]any{
			"remote-a": map[string]any{
				"host": "192.0.2.1", "port": 9096, "enabled": true,
				"model": "m", "profiles": profiles}}})
	reg, err := config.Load(dir)
	if err != nil {
		return false, err.Error()
	}
	slot, ok := reg.Slot("remote-a")
	if !ok {
		t.Fatal("fixture slot missing")
	}
	return true, strings.Join(profileNames(slot.Profiles()), ",")
}

func profileNames(profs map[string]*config.Profile) []string {
	out := make([]string, 0, len(profs))
	for name := range profs {
		out = append(out, name)
	}
	return out
}

// TestProfileParseSharedVerdicts feeds one table of profile-entry shapes to
// both parses and requires verdict agreement, with the one named divergence
// asserted on both sides explicitly. A refusal must carry its gap in the
// message on both sides (the shared wording tail).
func TestProfileParseSharedVerdicts(t *testing.T) {
	t.Parallel()
	for _, row := range driftTable() {
		row := row
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			// Pack verdict.
			_, packErr := remote.ParseProfiles([]byte(row.profiles))
			packAccepts := packErr == nil
			// Registry verdict.
			regAccepts, regDetail := registryAccepts(t, row.profiles)

			if row.registryAlt {
				// Named divergence: registry accepts-unpinned, pack refuses.
				if !regAccepts {
					t.Errorf("registry: want accept (unpinned legacy carve-out), got refuse: %s", regDetail)
				}
				if packAccepts {
					t.Error("pack: want refuse (device-pack mandatory pins), got accept")
				}
				if packErr != nil && !strings.Contains(packErr.Error(), row.wantSubstr) {
					t.Errorf("pack refusal %q does not name the gap %q", packErr, row.wantSubstr)
				}
				return
			}
			if packAccepts != row.wantAccept {
				t.Errorf("pack: accepts=%v, want %v (err=%v)", packAccepts, row.wantAccept, packErr)
			}
			if regAccepts != row.wantAccept {
				t.Errorf("registry: accepts=%v, want %v (detail=%s)", regAccepts, row.wantAccept, regDetail)
			}
			if !row.wantAccept && row.wantSubstr != "" {
				if packErr == nil || !strings.Contains(packErr.Error(), row.wantSubstr) {
					t.Errorf("pack refusal %v does not name the gap %q", packErr, row.wantSubstr)
				}
				if !strings.Contains(regDetail, row.wantSubstr) {
					t.Errorf("registry refusal %q does not name the gap %q", regDetail, row.wantSubstr)
				}
			}
		})
	}
}
