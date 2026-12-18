package device

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// serve(): the executed binary is always sha256-pinned — a profile's DECLARED
// binary pair, or the install-time-pinned stock binary for a stock profile
// (INV-config-14). The pin is verified before exec: the device never execs
// an unpinned binary, and /usr/bin/llama-server is
// never replaced on disk.

func TestServeArgvStockProfileUsesPinnedStockBinary(t *testing.T) {
	f := newFixture(t) // selects alpha, a stock-binary profile
	argv, err := f.c.ServeArgv()
	if err != nil {
		t.Fatalf("serve argv refused: %v", err)
	}
	if argv[0] != f.stockBinary {
		t.Fatalf("executed binary is not the pinned stock binary: %s", argv[0])
	}
	want := map[string]string{
		"--model":          f.modelQ,
		"--ctx-size":       "43008",
		"--slot-save-path": f.cfg.KVDir,
		"--cache-type-k":   "q8_0",
		"--cache-type-v":   "q8_0",
		"--port":           "9096",
	}
	for flag, value := range want {
		if !hasPair(argv, flag, value) {
			t.Fatalf("argv lost %s %s: %v", flag, value, argv)
		}
	}
	if !hasFlag(argv, "--kv-offload") || hasFlag(argv, "--no-kv-offload") {
		t.Fatalf("gpu_kv flag wrong: %v", argv)
	}
	if hasFlag(argv, "--mmproj") {
		t.Fatalf("text-only profile carries an mmproj: %v", argv)
	}
}

func TestServeArgvDeclaredBinaryAndMMProj(t *testing.T) {
	f := newFixture(t)
	if err := f.c.WriteSelection("beta"); err != nil {
		t.Fatal(err)
	}
	argv, err := f.c.ServeArgv()
	if err != nil {
		t.Fatalf("serve argv refused: %v", err)
	}
	if argv[0] != f.binary {
		t.Fatalf("executed binary is not the profile's declared pin: %s", argv[0])
	}
	if !hasPair(argv, "--mmproj", f.mmproj) {
		t.Fatalf("multimodal profile lost its mmproj pair: %v", argv)
	}
	if hasFlag(argv, "--kv-offload") || !hasFlag(argv, "--no-kv-offload") {
		t.Fatalf("gpu_kv flag wrong: %v", argv)
	}
	if !hasPair(argv, "--ctx-size", "65536") {
		t.Fatalf("context not the profile's: %v", argv)
	}
}

// TestServeRefusesUnpinnedBinaries: whichever binary a profile resolves to,
// a digest mismatch refuses exec BY NAME before the process is spawned —
// both the declared pin and the install-time stock pin.
func TestServeRefusesUnpinnedBinaries(t *testing.T) {
	t.Run("stock", func(t *testing.T) {
		f := newFixture(t) // alpha: stock
		if err := writeBinary(f.stockBinary, []byte("\x7fELF tampered stock bytes")); err != nil {
			t.Fatal(err)
		}
		_, err := f.c.ServeArgv()
		if err == nil {
			t.Fatalf("tampered stock binary accepted")
		}
		if !strings.Contains(err.Error(), "refusing to exec an unpinned binary") ||
			!strings.Contains(err.Error(), f.stockBinary) {
			t.Fatalf("refusal does not name the stock binary: %v", err)
		}
		if f.execArg != nil {
			t.Fatalf("tampered stock binary reached exec")
		}
	})
	t.Run("declared", func(t *testing.T) {
		f := newFixture(t)
		if err := f.c.WriteSelection("beta"); err != nil {
			t.Fatal(err)
		}
		if err := writeBinary(f.binary, []byte("\x7fELF tampered declared bytes")); err != nil {
			t.Fatal(err)
		}
		_, err := f.c.ServeArgv()
		if err == nil {
			t.Fatalf("tampered declared binary accepted")
		}
		if !strings.Contains(err.Error(), "refusing to exec an unpinned binary") ||
			!strings.Contains(err.Error(), f.binary) {
			t.Fatalf("refusal does not name the declared binary: %v", err)
		}
	})
	t.Run("stock-pin-absent", func(t *testing.T) {
		f := newFixture(t) // alpha: stock
		f.c.Cfg.StockBinary = remote.Artifact{}
		if _, err := f.c.ServeArgv(); err == nil || !strings.Contains(err.Error(), "stock binary is not pinned") {
			t.Fatalf("unpinned stock config accepted: %v", err)
		}
	})
}

func TestServeExecSeamReceivesArgv(t *testing.T) {
	f := newFixture(t)
	if err := f.c.Serve(); err != nil {
		t.Fatalf("serve refused: %v", err)
	}
	if len(f.execArg) == 0 || f.execArg[0] != f.stockBinary {
		t.Fatalf("exec seam not called with the pinned argv: %v", f.execArg)
	}
}

// TestServeArgvAbsentBackendIsTodaysArgv: a profile WITHOUT a backend emits
// today's llama.cpp argv byte-for-byte (the alpha guarantee).
func TestServeArgvAbsentBackendIsTodaysArgv(t *testing.T) {
	f := newFixture(t)
	argv, err := f.c.ServeArgv()
	if err != nil {
		t.Fatalf("serve argv refused: %v", err)
	}
	want := []string{
		f.stockBinary,
		"--model", f.modelQ,
		"--host", "0.0.0.0",
		"--port", "9096",
		"--ctx-size", "43008",
		"--n-gpu-layers", "all",
		"--device", "CUDA0",
		"--split-mode", "none",
		"--fit", "off",
		"--override-tensor", ".*=CUDA0",
		"--threads", "4",
		"--parallel", "1",
		"--cont-batching",
		"--batch-size", "256",
		"--ubatch-size", "64",
		"--jinja",
		"--flash-attn", "on",
		"--cache-type-k", "q8_0",
		"--cache-type-v", "q8_0",
		"--kv-offload",
		"--cache-ram", "2048",
		"--cache-idle-slots",
		"--slot-save-path", f.cfg.KVDir,
		"--reasoning", "on",
		"--temp", "0.6",
		"--top-p", "0.95",
		"--min-p", "0",
		"--top-k", "20",
		"--presence-penalty", "0",
		"--metrics",
		"--slots",
		"--perf",
	}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("absent-backend argv drifted from today's:\n got %v\nwant %v", argv, want)
	}
}

// TestServeArgvPithos: a pithos-engine profile is served by its pinned
// pithos binary with the pithos server argv: no KV/slot flags,
// the llama-writable cache dir, and --alias = the registered profile name
// (the /props identity handle).
func TestServeArgvPithos(t *testing.T) {
	f := newFixture(t)
	if err := f.c.WriteSelection("pithos-a"); err != nil {
		t.Fatal(err)
	}
	argv, err := f.c.ServeArgv()
	if err != nil {
		t.Fatalf("serve argv refused: %v", err)
	}
	if argv[0] != f.pithos {
		t.Fatalf("executed binary is not the profile's pinned pithos binary: %s", argv[0])
	}
	want := []string{
		f.pithos,
		"-m", f.modelC,
		"--server",
		"--host", "0.0.0.0",
		"--port", "9096",
		"--gpu", "opencl",
		"--gpu-mem", "3072",
		"-c", "8192",
		"-t", "8",
		"--reasoning", "medium",
		"--alias", f.modelC,
		"--temp", "0.6",
		"--top-p", "0.95",
		"--top-k", "20",
		"--min-p", "0",
		"--seed", "42",
		"--cache-dir", "/var/lib/llama/pithos-cache",
	}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("pithos argv wrong:\n got %v\nwant %v", argv, want)
	}
	for _, flag := range []string{"--slot-save-path", "--kv-offload", "--no-kv-offload", "--cache-type-k", "--cache-type-v", "--mmproj", "--n-gpu-layers"} {
		if hasFlag(argv, flag) {
			t.Fatalf("pithos argv carries a llama.cpp/KV flag %s: %v", flag, argv)
		}
	}
}

// TestServeArgvPithosRefusesUnpinnedBinary: the pinned-binary discipline is
// unchanged for the
// pithos engine — a tampered pithos binary refuses exec BY NAME.
func TestServeArgvPithosRefusesUnpinnedBinary(t *testing.T) {
	f := newFixture(t)
	if err := f.c.WriteSelection("pithos-a"); err != nil {
		t.Fatal(err)
	}
	if err := writeBinary(f.pithos, []byte("\x7fELF tampered pithos bytes")); err != nil {
		t.Fatal(err)
	}
	_, err := f.c.ServeArgv()
	if err == nil {
		t.Fatalf("tampered pithos binary accepted")
	}
	if !strings.Contains(err.Error(), "refusing to exec an unpinned binary") ||
		!strings.Contains(err.Error(), f.pithos) {
		t.Fatalf("refusal does not name the pithos binary: %v", err)
	}
}

// TestServeArgvLlamaKnobsOverride: the optional llama.cpp knobs override the
// hardcoded placement defaults when present; absent knobs keep today's
// defaults exactly.
func TestServeArgvLlamaKnobsOverride(t *testing.T) {
	f := newFixture(t)
	// A llama-server-engine profile with the fallback knobs.
	profile := remote.Profile{
		Model:         f.modelL,
		ContextTokens: fixtureContextL,
		GpuKV:         false,
		Sha256:        strings.Repeat("16", 32),
		Binary:        &remote.Artifact{Path: f.binary, Sha256: f.binSHA},
		Backend: &remote.Backend{
			Engine: remote.EngineLlamaServer,
			Llama: &remote.LlamaBackend{
				GpuLayers:      24,
				CpuMoe:         10,
				Fit:            "on",
				OverrideTensor: "exps=CPU",
			},
		},
	}
	f.addProfile("fallback", profile)
	if err := f.c.WriteSelection("fallback"); err != nil {
		t.Fatal(err)
	}
	argv, err := f.c.ServeArgv()
	if err != nil {
		t.Fatalf("serve argv refused: %v", err)
	}
	for _, pair := range [][2]string{
		{"--n-gpu-layers", "24"},
		{"--n-cpu-moe", "10"},
		{"--fit", "on"},
		{"--override-tensor", "exps=CPU"},
	} {
		if !hasPair(argv, pair[0], pair[1]) {
			t.Fatalf("knob %s %s not applied: %v", pair[0], pair[1], argv)
		}
	}
	// "all" gpu_layers keeps the literal.
	profile.Backend.Llama = &remote.LlamaBackend{GpuLayersAll: true}
	f.addProfile("fallback2", profile)
	if err := f.c.WriteSelection("fallback2"); err != nil {
		t.Fatal(err)
	}
	argv, err = f.c.ServeArgv()
	if err != nil {
		t.Fatalf("serve argv refused: %v", err)
	}
	if !hasPair(argv, "--n-gpu-layers", "all") {
		t.Fatalf("gpu_layers all lost: %v", argv)
	}
}

// TestVerifyProfileArtifactsRejectsWrongModelDigest: the registration gate
// at the device — the known wrong-hash artifact case is refused BY NAME.
func TestVerifyProfileArtifactsRejectsWrongModelDigest(t *testing.T) {
	f := newFixture(t)
	// Materialise the profile's model file with bytes that do not match the pin.
	if err := writeBinary(f.modelQ, []byte("model bytes")); err != nil {
		t.Fatal(err)
	}
	err := f.c.VerifyProfileArtifacts("alpha")
	if err == nil {
		t.Fatalf("wrong model digest accepted")
	}
	if !strings.Contains(err.Error(), f.modelQ) || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("refusal does not name the artifact: %v", err)
	}
}

// addProfile registers one extra profile in the fixture's on-disk
// profiles.json (re-rendered + re-parsed through the same strict path the
// controller uses). The Backend struct is parse-only (Render drops it), so a
// declared backend is injected into the raw body as the wire key — the same
// shape the device profiles.json carries by hand. Used by the backend-knobs
// tests.
func (f *fixture) addProfile(name string, p remote.Profile) {
	f.t.Helper()
	profiles, err := f.c.Profiles()
	if err != nil {
		f.t.Fatal(err)
	}
	profiles[name] = p
	raw, err := profiles.Render()
	if err != nil {
		f.t.Fatal(err)
	}
	if p.Backend != nil {
		raw = injectBackendRaw(f, raw, name, p.Backend)
	}
	path := filepath.Join(f.cfg.Root, "profiles.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.c.Profiles(); err != nil {
		f.t.Fatalf("added profile does not re-parse: %v", err)
	}
}

// injectBackendRaw rewrites a rendered profiles.json body so one entry
// carries the given backend as its raw wire `backend` key (the Backend
// marshals to exactly the wire key set ParseProfiles decodes), keeping the
// Render layout (2-space indent, trailing newline).
func injectBackendRaw(f *fixture, raw []byte, name string, backend *remote.Backend) []byte {
	f.t.Helper()
	body, err := backend.BackendWire()
	if err != nil {
		f.t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		f.t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(top[name], &obj); err != nil {
		f.t.Fatal(err)
	}
	obj["backend"] = body
	entry, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}
	top[name] = entry
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}
	return append(out, '\n')
}

func hasFlag(argv []string, flag string) bool {
	for _, a := range argv {
		if a == flag {
			return true
		}
	}
	return false
}

func hasPair(argv []string, flag, value string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == value {
			return true
		}
	}
	return false
}

func writeBinary(path string, raw []byte) error {
	return remote.WriteAtomic(path, raw, nil)
}
