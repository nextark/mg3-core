package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	digestA = strings.Repeat("a", 64)
	digestB = strings.Repeat("b", 64)
	digestC = strings.Repeat("c", 64)
)

// fixtureProfiles is a remote-device profiles.json dump mapped to the
// registry profile-entry shape
// (core/config/profiles.go: the device's `context` key is
// `context_tokens` here, the host-serving name) — live names, paths,
// contexts and gpu_kv; SYNTHETIC digests (the live pins are installer-held)
// and the beta model directory elided, mirroring the registry parse's
// own deployed-shape fixture (tests/contracts/config_profiles_test.go).
// Both profiles are stock-binary profiles: they declare NO binary/mmproj
// pair — the live profiles.json carries none.
var fixtureProfiles = `{
  "beta": {
    "model": "/var/lib/mg3-remote/models/<elided>/AgentCPM-Explore.Q4_K_M.gguf",
    "context_tokens": 65536,
    "gpu_kv": false,
    "sha256": "` + digestB + `"
  },
  "alpha": {
    "model": "/var/lib/mg3-remote/models/remote-model-a/model-Q4_K_M.gguf",
    "context_tokens": 43008,
    "gpu_kv": true,
    "sha256": "` + digestA + `"
  }
}`

// fixtureProfileFull is one entry with both optional pairs declared
// (INV-config-14): model + binary + mmproj.
var fixtureProfileFull = `{
  "model": "/srv/staging/models/model-b/model-b-Q4_K_M.gguf",
  "context_tokens": 65536,
  "gpu_kv": true,
  "sha256": "` + digestA + `",
  "binary": {
    "path": "/usr/local/libexec/mg3-remote/bin/llama-server",
    "sha256": "` + digestB + `"
  },
  "mmproj": {
    "path": "/srv/staging/models/model-b/model-b-Q8_0.gguf-mmproj",
    "sha256": "` + digestC + `"
  }
}`

// fixtureProfilePithos is the pithos-engine shape: a pithos-engine
// profile with its pithos sub-object declared.
var fixtureProfilePithos = `{
  "model": "/var/lib/mg3-remote/models/pithos-a/LFM2.5-8B-A1B-Q4_K_M.gguf",
  "context_tokens": 8192,
  "gpu_kv": true,
  "sha256": "` + digestA + `",
  "binary": {
    "path": "/usr/local/libexec/mg3-remote/bin/pithos",
    "sha256": "` + digestB + `"
  },
  "backend": {
    "engine": "pithos",
    "pithos": {"gpu": "opencl", "vram_mb": 3072, "threads": 8, "reasoning": "medium"}
  }
}`

// TestParseProfilesBackendAbsent: an entry WITHOUT a backend parses to
// Backend == nil (today's exact behavior — the registry shape is unchanged).
func TestParseProfilesBackendAbsent(t *testing.T) {
	ps, err := ParseProfiles([]byte(fixtureProfiles))
	if err != nil {
		t.Fatalf("deployed shape refused: %v", err)
	}
	for name, p := range ps {
		if p.Backend != nil {
			t.Errorf("profile %q invented a backend: %+v", name, p.Backend)
		}
		if !p.KVSlotCapable() {
			t.Errorf("profile %q without a backend lost KV slot capability", name)
		}
	}
}

// TestParseProfilesPithosBackend: the declared pithos shape parses; every
// knob lands on the typed Backend; KV slot capability is refused for pithos.
func TestParseProfilesPithosBackend(t *testing.T) {
	ps, err := ParseProfiles([]byte(`{"pithos-a": ` + fixtureProfilePithos + `}`))
	if err != nil {
		t.Fatalf("pithos shape refused: %v", err)
	}
	p := ps["pithos-a"]
	if p.Backend == nil {
		t.Fatal("backend lost")
	}
	if p.Backend.Engine != EnginePithos || p.Backend.Pithos == nil || p.Backend.Llama != nil {
		t.Fatalf("backend shape wrong: %+v", p.Backend)
	}
	pb := p.Backend.Pithos
	if pb.Gpu != PithosGpuOpenCL || pb.VramMB != 3072 || pb.Threads != 8 || pb.Reasoning != PithosReasoningMedium {
		t.Fatalf("pithos knobs lost: %+v", pb)
	}
	if p.KVSlotCapable() {
		t.Fatal("pithos profile claims a KV slot API")
	}
	// The explicit-null backend is absent (not declared): today's behavior.
	nullBody := `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `", "backend": null}}`
	ps, err = ParseProfiles([]byte(nullBody))
	if err != nil {
		t.Fatalf("explicit-null backend refused: %v", err)
	}
	if ps["m"].Backend != nil {
		t.Fatalf("explicit-null backend invented an object: %+v", ps["m"].Backend)
	}
}

// TestParseProfilesLlamaBackend: the optional llama.cpp knobs parse for both
// engines and default cleanly when keys are absent.
func TestParseProfilesLlamaBackend(t *testing.T) {
	body := `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",
		"backend": {"engine": "llama-server", "llama": {"gpu_layers": "all", "cpu_moe": 10, "fit": "on", "override_tensor": "exps=CPU"}}}}`
	ps, err := ParseProfiles([]byte(body))
	if err != nil {
		t.Fatalf("llama-knobs shape refused: %v", err)
	}
	l := ps["m"].Backend.Llama
	if l == nil || !l.GpuLayersAll || l.GpuLayers != 0 || l.CpuMoe != 10 || l.Fit != "on" || l.OverrideTensor != "exps=CPU" {
		t.Fatalf("llama knobs lost: %+v", l)
	}
	// An integer gpu_layers is a count.
	body = `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",
		"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1, "reasoning": "off"}, "llama": {"gpu_layers": 12}}}}`
	ps, err = ParseProfiles([]byte(body))
	if err != nil {
		t.Fatalf("integer gpu_layers refused: %v", err)
	}
	if l := ps["m"].Backend.Llama; l == nil || l.GpuLayers != 12 || l.GpuLayersAll {
		t.Fatalf("integer gpu_layers lost: %+v", l)
	}
	// Absent knobs = absent overrides (zero values).
	body = `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",
		"backend": {"engine": "llama-server"}}}`
	ps, err = ParseProfiles([]byte(body))
	if err != nil {
		t.Fatalf("knob-less backend refused: %v", err)
	}
	if ps["m"].Backend.Llama != nil || ps["m"].Backend.Pithos != nil {
		t.Fatalf("knob-less backend invented sub-objects: %+v", ps["m"].Backend)
	}
	if !ps["m"].KVSlotCapable() {
		t.Fatal("llama-server backend lost KV slot capability")
	}
}

// TestParseProfilesBackendNamedGaps: every validation gap of the backend
// object is refused BY NAME, and the key set stays closed at every level.
func TestParseProfilesBackendNamedGaps(t *testing.T) {
	head := `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",`
	cases := []struct{ name, backend, want string }{
		{"missing_engine", `"backend": {}`, ".backend.engine: is required"},
		{"unknown_engine", `"backend": {"engine": "cuda"}`, ".backend.engine: \"cuda\" is not a recognized engine"},
		{"missing_pithos", `"backend": {"engine": "pithos"}`, ".backend.pithos: is required"},
		{"unknown_backend_key", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1, "reasoning": "off"}, "oops": 1}`, "must be an object with only recognized keys"},
		{"unknown_pithos_key", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1, "reasoning": "off", "oops": 1}}`, "must be an object with only recognized keys"},
		{"bad_gpu", `"backend": {"engine": "pithos", "pithos": {"gpu": "cuda", "vram_mb": 1, "threads": 1, "reasoning": "off"}}`, ".backend.pithos.gpu: \"cuda\" is not a recognized GPU backend"},
		{"missing_vram", `"backend": {"engine": "pithos", "pithos": {"threads": 1, "reasoning": "off"}}`, ".backend.pithos.vram_mb: is required"},
		{"zero_vram", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 0, "threads": 1, "reasoning": "off"}}`, ".backend.pithos.vram_mb: must be a positive integer"},
		{"missing_threads", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "reasoning": "off"}}`, ".backend.pithos.threads: is required"},
		{"zero_threads", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 0, "reasoning": "off"}}`, ".backend.pithos.threads: must be a positive integer"},
		{"missing_reasoning", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1}}`, ".backend.pithos.reasoning: is required"},
		{"bad_reasoning", `"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1, "reasoning": "loud"}}`, ".backend.pithos.reasoning: \"loud\" is not a recognized reasoning setting"},
		{"unknown_llama_key", `"backend": {"engine": "llama-server", "llama": {"oops": 1}}`, "must be an object with only recognized keys"},
		{"bad_gpu_layers", `"backend": {"engine": "llama-server", "llama": {"gpu_layers": 0}}`, ".backend.llama.gpu_layers: 0 is not a positive integer"},
		{"bad_gpu_layers_string", `"backend": {"engine": "llama-server", "llama": {"gpu_layers": "many"}}`, ".backend.llama.gpu_layers: \"many\" is not a positive integer"},
		{"bad_gpu_layers_type", `"backend": {"engine": "llama-server", "llama": {"gpu_layers": true}}`, ".backend.llama.gpu_layers: must be a positive integer"},
		{"zero_cpu_moe", `"backend": {"engine": "llama-server", "llama": {"cpu_moe": 0}}`, ".backend.llama.cpu_moe: must be a positive integer"},
		{"bad_fit", `"backend": {"engine": "llama-server", "llama": {"fit": "maybe"}}`, ".backend.llama.fit: \"maybe\" is not"},
		{"empty_override_tensor", `"backend": {"engine": "llama-server", "llama": {"override_tensor": ""}}`, ".backend.llama.override_tensor: must not be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := head + tc.backend + "}}"
			_, err := ParseProfiles([]byte(body))
			if err == nil {
				t.Fatalf("malformed backend accepted: %s", tc.backend)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal does not name the gap %q: %v", tc.want, err)
			}
		})
	}
}

// TestParseProfilesBackendValidShapes: the accepted reasoning spellings and
// the gpu default (absent gpu = opencl).
func TestParseProfilesBackendValidShapes(t *testing.T) {
	for _, reasoning := range []string{"high", "medium", "low", "off", "4096"} {
		t.Run("reasoning_"+reasoning, func(t *testing.T) {
			t.Parallel()
			body := `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",
				"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1, "reasoning": "` + reasoning + `"}}}}`
			ps, err := ParseProfiles([]byte(body))
			if err != nil {
				t.Fatalf("reasoning %q refused: %v", reasoning, err)
			}
			if got := ps["m"].Backend.Pithos.Reasoning; got != reasoning {
				t.Fatalf("reasoning %q lost: %q", reasoning, got)
			}
		})
	}
	body := `{"m": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",
		"backend": {"engine": "pithos", "pithos": {"vram_mb": 1, "threads": 1, "reasoning": "off"}}}}`
	ps, err := ParseProfiles([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if got := ps["m"].Backend.Pithos.Gpu; got != PithosGpuOpenCL {
		t.Fatalf("gpu default is not opencl: %q", got)
	}
}

func TestParseProfilesAcceptsDeployedShape(t *testing.T) {
	ps, err := ParseProfiles([]byte(fixtureProfiles))
	if err != nil {
		t.Fatalf("deployed shape refused: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("want 2 profiles, got %d", len(ps))
	}
	q := ps["alpha"]
	if q.ContextTokens != 43008 || !q.GpuKV || q.Model == "" {
		t.Fatalf("deployed values lost: %+v", q)
	}
	// The deployed entries are stock-binary text profiles: no pairs declared.
	if q.Binary != nil || q.MMProj != nil {
		t.Fatalf("deployed shape invented pairs: %+v", q)
	}
	full, err := ParseProfiles([]byte(`{"beta": ` + fixtureProfileFull + `}`))
	if err != nil {
		t.Fatalf("full shape refused: %v", err)
	}
	if full["beta"].Binary == nil || full["beta"].MMProj == nil {
		t.Fatalf("declared pairs lost")
	}
}

func TestParseProfilesRejectsUnknownField(t *testing.T) {
	bad := strings.Replace(fixtureProfiles, `"context_tokens": 43008,`, `"context_tokens": 43008, "oops": 1,`, 1)
	if _, err := ParseProfiles([]byte(bad)); err == nil || !strings.Contains(err.Error(), "oops") {
		t.Fatalf("unknown field not refused by name: %v", err)
	}
}

// TestParseProfilesRejectsSharedDigest: one digest pinning two artifacts of
// one entry is the copy-paste failure class (INV-config-14) — refused by
// name.
func TestParseProfilesRejectsSharedDigest(t *testing.T) {
	bad := `{"alpha": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `",
		"binary": {"path": "/bin/x", "sha256": "` + digestA + `"}}}`
	if _, err := ParseProfiles([]byte(bad)); err == nil || !strings.Contains(err.Error(), "digest duplicates") {
		t.Fatalf("shared digest not refused by name: %v", err)
	}
	// Distinct profiles MAY pin the same artifact (same bytes, same pin).
	ok := `{"a": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `"},
		"b": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": false, "sha256": "` + digestA + `"}}`
	if _, err := ParseProfiles([]byte(ok)); err != nil {
		t.Fatalf("cross-profile shared pin refused: %v", err)
	}
}

// TestParseProfilesRejectsDuplicateKeys: encoding/json would silently
// last-win; a duplicate key at any depth is a named gap (the registry parse's
// rule).
func TestParseProfilesRejectsDuplicateKeys(t *testing.T) {
	dupName := `{"alpha": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `"},
		"alpha": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestB + `"}}`
	if _, err := ParseProfiles([]byte(dupName)); err == nil || !strings.Contains(err.Error(), `duplicate key "alpha"`) {
		t.Fatalf("duplicate profile name not refused by name: %v", err)
	}
	dupDigest := `{"alpha": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true,
		"sha256": "` + digestA + `", "sha256": "` + digestB + `"}}`
	if _, err := ParseProfiles([]byte(dupDigest)); err == nil || !strings.Contains(err.Error(), `duplicate key "sha256"`) {
		t.Fatalf("duplicate digest declaration not refused by name: %v", err)
	}
}

// TestParseProfilesOpaqueNamesAccepted: names are opaque registered
// identities at PARSE time (INV-queue-14 exact-name semantics); the
// render-eligible shape is enforced where names enter shell/sudoers text
// (TestBundleRefusesUnrenderableName, provisioning_test).
func TestParseProfilesOpaqueNamesAccepted(t *testing.T) {
	body := `{"Omni.V2_1": ` + fixtureProfileFull + `,
		"weird name": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` + digestA + `"}}`
	ps, err := ParseProfiles([]byte(body))
	if err != nil {
		t.Fatalf("opaque names refused at parse: %v", err)
	}
	if _, ok := ps["weird name"]; !ok {
		t.Fatalf("opaque name not preserved verbatim")
	}
	if _, err := ParseProfiles([]byte(`{"": ` + fixtureProfileFull + `}`)); err == nil {
		t.Fatalf("empty profile name accepted")
	}
}

func TestProfileNameShape(t *testing.T) {
	valid := []string{"alpha", "beta", "beta", "x", "A.b-c_9", "Omni.V2_1"}
	for _, name := range valid {
		if !ProfileNameRE.MatchString(name) {
			t.Errorf("render-eligible name %q refused", name)
		}
	}
	invalid := []string{"", "-x", "a b", "alpha;rm", `alpha"`, "select;id", "\n", strings.Repeat("x", 65)}
	for _, name := range invalid {
		if ProfileNameRE.MatchString(name) {
			t.Errorf("injection name %q accepted for rendering", name)
		}
	}
}

// TestVerifyRejectsWrongHashAtCorrectSize is the real known failure case
// (the staged model-c-vl-Q8_0.gguf): a file of the correct size
// whose bytes differ from the pin is refused, by name. Size is never
// evidence.
func TestVerifyRejectsWrongHashAtCorrectSize(t *testing.T) {
	dir := t.TempDir()
	right := filepath.Join(dir, "right.gguf")
	wrong := filepath.Join(dir, "wrong.gguf")
	good := bytesOf(4096, 'a')
	bad := append([]byte(nil), good...)
	bad[len(bad)-1] = 'b' // same length, different bytes
	write(t, right, good)
	write(t, wrong, bad)
	want := digestOf(good)

	if err := VerifyWholeFile(right, want); err != nil {
		t.Fatalf("matching artifact refused: %v", err)
	}
	err := VerifyWholeFile(wrong, want)
	if err == nil {
		t.Fatalf("wrong-hash artifact accepted")
	}
	if !strings.Contains(err.Error(), wrong) || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("refusal does not name the artifact and the digest: %v", err)
	}
}

func TestVerifyProfileArtifactsNamesTheOffender(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "model.gguf")
	binary := filepath.Join(dir, "llama-server")
	write(t, model, []byte("model bytes"))
	write(t, binary, []byte("binary bytes"))
	prof := Profile{
		Model:         model,
		ContextTokens: 43008,
		GpuKV:         true,
		Sha256:        digestOf([]byte("model bytes")),
		Binary:        &Artifact{Path: binary, Sha256: digestOf([]byte("WRONG"))},
	}
	err := VerifyProfileArtifacts("alpha", prof, VerifyWholeFile)
	if err == nil {
		t.Fatalf("wrong binary pin accepted")
	}
	if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), binary) {
		t.Fatalf("refusal does not name profile and artifact: %v", err)
	}
}

// TestVerifyProfileArtifactsStockBinary: a stock profile (no declared pair)
// verifies its model artifacts only — the stock binary pin is an exec-time
// check, never a registration gap.
func TestVerifyProfileArtifactsStockBinary(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "model.gguf")
	write(t, model, []byte("model bytes"))
	prof := Profile{
		Model:         model,
		ContextTokens: 43008,
		GpuKV:         true,
		Sha256:        digestOf([]byte("model bytes")),
	}
	if err := VerifyProfileArtifacts("alpha", prof, VerifyWholeFile); err != nil {
		t.Fatalf("stock profile refused: %v", err)
	}
}

// TestParseProfilesBackendRoundtrip: Profiles.Render/Validate/Verify take
// the parsed set through Go values — the backend rules must hold on the
// in-memory shape too (a hand-built invalid backend is refused by name).
func TestParseProfilesBackendRoundtrip(t *testing.T) {
	ps, err := ParseProfiles([]byte(`{"pithos-a": ` + fixtureProfilePithos + `}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Validate(); err != nil {
		t.Fatalf("valid backend failed Validate: %v", err)
	}
	if err := VerifyProfileArtifacts("pithos-a", ps["pithos-a"], func(string, string) error { return nil }); err != nil {
		t.Fatalf("valid backend failed VerifyProfileArtifacts: %v", err)
	}
	bad := ps["pithos-a"]
	bad.Backend = &Backend{Engine: EnginePithos} // pithos sub-object missing
	set := Profiles{"pithos-a": bad}
	if err := set.Validate(); err == nil ||
		!strings.Contains(err.Error(), ".backend.pithos: is required") {
		t.Fatalf("in-memory backend gap not refused by name: %v", err)
	}
	bad = ps["pithos-a"]
	bad.Backend = &Backend{Engine: "cuda"}
	set = Profiles{"pithos-a": bad}
	if err := set.Validate(); err == nil ||
		!strings.Contains(err.Error(), "not a recognized engine") {
		t.Fatalf("in-memory bad engine not refused: %v", err)
	}
	bad = ps["pithos-a"]
	bad.Backend = &Backend{Engine: EnginePithos, Pithos: &PithosBackend{Gpu: "cuda", VramMB: 1, Threads: 1, Reasoning: "off"}}
	set = Profiles{"pithos-a": bad}
	if err := set.Validate(); err == nil ||
		!strings.Contains(err.Error(), "not a recognized GPU backend") {
		t.Fatalf("in-memory bad gpu not refused: %v", err)
	}
}

// TestRenderDeterministic: render stays byte-stable and roundtrips — and an
// ABSENT backend renders to nothing (omitempty keeps today's deployed shape
// byte-identical); the declared backend is parse-only (no JSON tags), so
// Render drops it rather than emitting keys the wire shape never carries.
func TestRenderDeterministic(t *testing.T) {
	ps, err := ParseProfiles([]byte(fixtureProfiles))
	if err != nil {
		t.Fatal(err)
	}
	a, err := ps.Render()
	if err != nil {
		t.Fatal(err)
	}
	b, err := ps.Render()
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("render is not deterministic")
	}
	if strings.Contains(string(a), "backend") {
		t.Fatalf("absent-backend render invented a backend key: %s", a)
	}
	round, err := ParseProfiles(a)
	if err != nil {
		t.Fatalf("rendered body does not roundtrip: %v", err)
	}
	if round["alpha"].ContextTokens != 43008 {
		t.Fatalf("roundtrip lost data")
	}
	// The declared backend is parse-only: Render drops it (the device
	// profiles.json is hand-edited state, not a Render output), the parsed
	// set stays valid, and an absent-backend render never invents the key.
	withBackend, err := ParseProfiles([]byte(`{"pithos-a": ` + fixtureProfilePithos + `}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := withBackend.Render()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"Backend"`) || strings.Contains(string(raw), `"backend"`) {
		t.Fatalf("render emitted parse-only backend keys: %s", raw)
	}
	again, err := ParseProfiles(raw)
	if err != nil {
		t.Fatalf("rendered body does not roundtrip: %v", err)
	}
	if again["pithos-a"].Backend != nil {
		t.Fatalf("render invented a backend: %+v", again["pithos-a"].Backend)
	}
	if !again["pithos-a"].KVSlotCapable() {
		t.Fatal("rendered entry lost KV slot capability")
	}
}

func bytesOf(n int, fill byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = fill
	}
	return out
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func write(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
