package device

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// Test fixture: a tmp-dir device with the deployed shape (two registered
// profiles, strict selection, tmpfs-style KV dir) and fakes for the three
// seams. Failure injection is by named call so a test can prove the failure
// reached the intended phase.

type fakeSystem struct {
	active     bool
	pid        int
	fragment   string
	dropins    string
	failed     bool
	failAt     string
	always     bool
	calls      []string
	afterStart func()
}

func (s *fakeSystem) call(name string) error {
	s.calls = append(s.calls, name)
	if s.failAt != name {
		return nil
	}
	if !s.always {
		s.failAt = ""
	}
	return fmt.Errorf("inject-%s", name)
}

func (s *fakeSystem) state() string {
	if s.failed {
		return "failed"
	}
	if s.active {
		return "active"
	}
	return "inactive"
}

func (s *fakeSystem) Show(unit string, props ...string) (map[string]string, error) {
	if err := s.call("Show"); err != nil {
		return nil, err
	}
	sub := "dead"
	pid := "0"
	if s.active {
		sub = "running"
		pid = strconv.Itoa(s.pid)
	}
	all := map[string]string{
		"ActiveState":  s.state(),
		"SubState":     sub,
		"MainPID":      pid,
		"FragmentPath": s.fragment,
		"DropInPaths":  s.dropins,
	}
	out := map[string]string{}
	for _, p := range props {
		out[p] = all[p]
	}
	return out, nil
}

func (s *fakeSystem) ShowValue(unit, prop string) (string, error) {
	if err := s.call("ShowValue"); err != nil {
		return "", err
	}
	if prop == "ActiveState" {
		return s.state(), nil
	}
	return "", fmt.Errorf("unknown property %s", prop)
}

func (s *fakeSystem) Start(unit string) error {
	if err := s.call("Start"); err != nil {
		return err
	}
	s.active = true
	s.failed = false
	if s.afterStart != nil {
		s.afterStart()
	}
	return nil
}

func (s *fakeSystem) Stop(unit string) error {
	if err := s.call("Stop"); err != nil {
		return err
	}
	s.active = false
	return nil
}

type fakeMeta struct {
	props     map[string]any
	slots     []any
	portOpen  bool
	getErr    error
	postErr   error
	saveQueue [][]byte
	restQueue [][]byte
	saveCalls []string
	restCalls []string
}

func (m *fakeMeta) Get(path string) (json.RawMessage, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	switch path {
	case "/props":
		return json.Marshal(m.props)
	case "/slots":
		return json.Marshal(m.slots)
	}
	return nil, fmt.Errorf("no such metadata path %s", path)
}

// realSaveReceipt and realRestoreReceipt reproduce the REAL llama.cpp
// /slots/{id}?action=save|restore response shape verbatim — tools/server
// README "POST /slots/{id_slot}?action=save|restore" response format and
// tools/server/server-task.cpp server_task_result_slot_save_load::to_json
// ({id_slot, filename, n_saved|n_restored, n_written|n_read, timings}).
// The fakes must speak the real shape: a receipt the deployed server actually
// sends must never read as invalid here.
func realSaveReceipt(filename string, nSaved int) []byte {
	return []byte(fmt.Sprintf(
		`{"id_slot": 0, "filename": %q, "n_saved": %d, "n_written": 14309796, "timings": {"save_ms": 49.865}}`,
		filename, nSaved))
}

func realRestoreReceipt(filename string, nRestored int) []byte {
	return []byte(fmt.Sprintf(
		`{"id_slot": 0, "filename": %q, "n_restored": %d, "n_read": 14309796, "timings": {"restore_ms": 42.937}}`,
		filename, nRestored))
}

func (m *fakeMeta) Post(path string, body any) (json.RawMessage, error) {
	if m.postErr != nil {
		return nil, m.postErr
	}
	name, _ := body.(map[string]string)["filename"]
	switch {
	case strings.Contains(path, "action=save"):
		m.saveCalls = append(m.saveCalls, name)
		if len(m.saveQueue) == 0 {
			return realSaveReceipt(name, 1), nil
		}
		raw := m.saveQueue[0]
		m.saveQueue = m.saveQueue[1:]
		return raw, nil
	case strings.Contains(path, "action=restore"):
		m.restCalls = append(m.restCalls, name)
		if len(m.restQueue) == 0 {
			return realRestoreReceipt(name, 1), nil
		}
		raw := m.restQueue[0]
		m.restQueue = m.restQueue[1:]
		return raw, nil
	}
	return nil, fmt.Errorf("no such metadata mutation %s", path)
}

func (m *fakeMeta) PortOpen() (bool, error) { return m.portOpen, nil }

type fakeProc struct {
	cmdline []string
	err     error
}

func (p *fakeProc) Cmdline(pid int) ([]string, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.cmdline, nil
}

const (
	fixtureUnit     = "mg3-remote-model.service"
	fixturePID      = 1170397
	fixtureContextQ = 43008
	fixtureContextL = 65536
	fixtureContextC = 8192 // the pithos profile's served context
)

type fixture struct {
	t           *testing.T
	dir         string
	cfg         Config
	c           *Controller
	sys         *fakeSystem
	meta        *fakeMeta
	proc        *fakeProc
	modelQ      string
	modelL      string
	modelC      string // the pithos profile's model artifact (pithos-a)
	mmproj      string
	binary      string // the declared pin of the beta profile
	binSHA      string
	stockBinary string // the install-time-pinned stock binary (alpha's)
	stockSHA    string
	pithos      string // the declared pin of the pithos-a pithos profile
	pithosSHA   string
	execArg     []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	modelsDir := filepath.Join(dir, "models")
	binaryDir := filepath.Join(dir, "bin")
	for _, d := range []string{modelsDir, binaryDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Three binaries: the declared 0.8.0 pin for the beta profile, the
	// device's stock binary (pinned at apply time) for stock profiles, and
	// the pinned pithos engine for the pithos-a pithos profile.
	binary := filepath.Join(binaryDir, "llama-server-0.8.0")
	if err := os.WriteFile(binary, []byte("\x7fELF pinned 0.8.0 llama-server bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	binSHA, err := remote.DigestFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	stockBinary := filepath.Join(binaryDir, "llama-server-stock")
	if err := os.WriteFile(stockBinary, []byte("\x7fELF pinned stock llama-server bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	stockSHA, err := remote.DigestFile(stockBinary)
	if err != nil {
		t.Fatal(err)
	}
	pithosBinary := filepath.Join(binaryDir, "pithos")
	if err := os.WriteFile(pithosBinary, []byte("\x7fELF pinned pithos e97e01a OpenCL engine bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	pithosSHA, err := remote.DigestFile(pithosBinary)
	if err != nil {
		t.Fatal(err)
	}
	modelQ := filepath.Join(modelsDir, "model-Q4_K_M.gguf")
	modelL := filepath.Join(modelsDir, "model-b-Q4_K_M.gguf")
	modelC := filepath.Join(modelsDir, "pithos-a-Q4_K_M.gguf")
	if err := os.WriteFile(modelC, []byte("\x47\x55\x47\x46 moe pithos-a merged Q4_K_M bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	mmproj := filepath.Join(modelsDir, "model-b-Q8_0.gguf-mmproj")
	profiles := remote.Profiles{
		// alpha is a stock-binary profile: no declared pair (INV-config-14).
		"alpha": {
			Model:         modelQ,
			ContextTokens: fixtureContextQ,
			GpuKV:         true,
			Sha256:        strings.Repeat("7b", 32),
		},
		"beta": {
			Model:         modelL,
			ContextTokens: fixtureContextL,
			GpuKV:         false,
			Sha256:        strings.Repeat("16", 32),
			Binary:        &remote.Artifact{Path: binary, Sha256: binSHA},
			MMProj:        &remote.Artifact{Path: mmproj, Sha256: strings.Repeat("c0", 32)},
		},
		// pithos-a is a pithos-engine profile served by its own pinned
		// binary (the device pack's per-profile backend declaration).
		"pithos-a": {
			Model:         modelC,
			ContextTokens: fixtureContextC,
			GpuKV:         true,
			Sha256:        strings.Repeat("9e", 32),
			Binary:        &remote.Artifact{Path: pithosBinary, Sha256: pithosSHA},
			Backend: &remote.Backend{
				Engine: remote.EnginePithos,
				Pithos: &remote.PithosBackend{
					Gpu:       remote.PithosGpuOpenCL,
					VramMB:    3072,
					Threads:   8,
					Reasoning: remote.PithosReasoningMedium,
				},
			},
		},
	}
	raw, err := profiles.Render()
	if err != nil {
		t.Fatal(err)
	}
	injectBackend(t, &raw, "pithos-a")
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	selection := filepath.Join(dir, "selected.json")
	if err := os.WriteFile(selection, []byte("{\"profile\": \"alpha\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	kv := filepath.Join(dir, "kv")
	if err := os.MkdirAll(kv, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Unit:          fixtureUnit,
		UnitPath:      "/etc/systemd/system/" + fixtureUnit,
		Root:          root,
		SelectionPath: selection,
		KVDir:         kv,
		Port:          9096,
		StockBinary:   remote.Artifact{Path: stockBinary, Sha256: stockSHA},
		ReadyTimeout:  50 * time.Millisecond,
		PollInterval:  time.Millisecond,
	}
	f := &fixture{
		t:   t,
		dir: dir,
		cfg: cfg,
		sys: &fakeSystem{active: true, pid: fixturePID, fragment: cfg.UnitPath},
		meta: &fakeMeta{
			props: map[string]any{
				"model_path":                  modelQ,
				"default_generation_settings": map[string]any{"n_ctx": fixtureContextQ},
				"total_slots":                 1,
			},
			slots: []any{map[string]any{"is_processing": false, "id_task": 3}},
		},
		proc:        &fakeProc{cmdline: []string{stockBinary, "--model", modelQ, "--port", "9096"}},
		modelQ:      modelQ,
		modelL:      modelL,
		modelC:      modelC,
		mmproj:      mmproj,
		binary:      binary,
		binSHA:      binSHA,
		stockBinary: stockBinary,
		stockSHA:    stockSHA,
		pithos:      pithosBinary,
		pithosSHA:   pithosSHA,
	}
	f.c = &Controller{
		Cfg:   cfg,
		Sys:   f.sys,
		Meta:  f.meta,
		Proc:  f.proc,
		Exec:  func(argv []string) error { f.execArg = argv; return nil },
		Sleep: time.Sleep,
	}
	return f
}

// switchIdentity flips the fake endpoint identity to another profile (what a
// real switch makes true after readiness): the model AND the effective
// binary (stock for alpha, the declared pin for beta) move together.
func (f *fixture) switchIdentity(name string) {
	switch name {
	case "alpha":
		f.meta.props["model_path"] = f.modelQ
		f.meta.props["default_generation_settings"] = map[string]any{"n_ctx": fixtureContextQ}
		f.meta.props["total_slots"] = 1
		delete(f.meta.props, "model_alias")
		delete(f.meta.props, "is_busy")
		f.meta.slots = []any{map[string]any{"is_processing": false, "id_task": 3}}
		f.proc.cmdline = []string{f.stockBinary, "--model", f.modelQ, "--port", "9096"}
	case "beta":
		f.meta.props["model_path"] = f.modelL
		f.meta.props["default_generation_settings"] = map[string]any{"n_ctx": fixtureContextL}
		f.meta.props["total_slots"] = 1
		delete(f.meta.props, "model_alias")
		delete(f.meta.props, "is_busy")
		f.meta.slots = []any{map[string]any{"is_processing": false, "id_task": 3}}
		f.proc.cmdline = []string{f.binary, "--model", f.modelL, "--port", "9096"}
	case "pithos-a":
		// pithos identity: model_alias (the --alias = the profile's pinned
		// MODEL PATH — pithos advertises it as its /v1/models id and the
		// gateway probe identity is the model path) instead of model_path;
		// NO /slots endpoint.
		delete(f.meta.props, "model_path")
		f.meta.props["model_alias"] = f.modelC
		f.meta.props["default_generation_settings"] = map[string]any{"n_ctx": fixtureContextC}
		f.meta.props["total_slots"] = 1
		f.meta.props["is_busy"] = false
		f.meta.slots = nil // the real pithos server 404s /slots
		f.proc.cmdline = []string{f.pithos, "-m", f.modelC, "--port", "9096"}
	}
}

// injectBackend rewrites a rendered profiles.json body to carry one entry's
// raw `backend` key (the Backend struct is parse-only, so Render() drops
// it; without the raw key the on-disk fixture state would be backend-less
// and no controller path could see the pithos engine). The rewrite keeps
// Render()'s own layout (2-space indent, trailing newline) so layout-
// dependent fixture checks are unaffected.
func injectBackend(t *testing.T, raw *[]byte, name string) {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal(*raw, &body); err != nil {
		t.Fatalf("rendered profiles.json undecodable: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body[name], &obj); err != nil {
		t.Fatalf("rendered %q entry undecodable: %v", name, err)
	}
	obj["backend"] = json.RawMessage(`{"engine":"pithos","pithos":{"gpu":"opencl","vram_mb":3072,"threads":8,"reasoning":"medium"}}`)
	entry, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body[name] = entry
	newRaw, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	*raw = append(newRaw, '\n')
}

// syncIdentity models the restarted process serving whatever selection is
// now written — after a switch AND after a rollback restart.
func (f *fixture) syncIdentity() {
	if name, err := f.c.Selected(); err == nil {
		f.switchIdentity(name)
	}
}

func (f *fixture) selection() string {
	f.t.Helper()
	name, err := f.c.Selected()
	if err != nil {
		f.t.Fatalf("selection unreadable: %v", err)
	}
	return name
}
