package remote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFixtureKeyMaterialOnly0000000000000000000000 control@x3"

const fixtureScript = `#!/bin/sh
set -eu
case "${SSH_ORIGINAL_COMMAND-}" in
    "GET /status")
        exec /usr/bin/sudo -n /usr/local/libexec/mg3-remote/remote-runtime http GET /status
        ;;
    *) exit 64 ;;
esac
`

func fixtureBundleInput() BundleInput {
	unit, err := RenderUnit(UnitInput{
		UnitName:   "mg3-remote-model.service",
		Root:       "/usr/local/libexec/mg3-remote",
		User:       "llama",
		Group:      "llama",
		WorkingDir: "/var/lib/llama",
		KVDirName:  "mg3-remote-kv",
	})
	if err != nil {
		panic(err)
	}
	return BundleInput{
		RuntimeBinary:    []byte("\x7fELF fixture binary bytes"),
		Unit:             unit,
		Profiles:         []byte(fixtureProfiles),
		SSHControlScript: fixtureScript,
		AuthorizedKeyPub: fixtureKey,
	}
}

func TestBundleAssembleInspectRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := fixtureBundleInput()
	manifest, err := Assemble(dir, in)
	if err != nil {
		t.Fatalf("assemble refused: %v", err)
	}
	if len(manifest) != len(BundleFiles) {
		t.Fatalf("manifest covers %d files, want %d", len(manifest), len(BundleFiles))
	}
	got, profiles, err := Inspect(dir)
	if err != nil {
		t.Fatalf("inspect refused a fresh bundle: %v", err)
	}
	for _, name := range BundleFiles {
		if got[name] != manifest[name] {
			t.Fatalf("manifest drift on %s", name)
		}
	}
	if _, ok := profiles["alpha"]; !ok {
		t.Fatalf("inspect lost the registered profile set")
	}
	// Determinism: a second assembly is byte-identical.
	dir2 := t.TempDir()
	manifest2, err := Assemble(dir2, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range BundleFiles {
		a, _ := os.ReadFile(filepath.Join(dir, name))
		b, _ := os.ReadFile(filepath.Join(dir2, name))
		if string(a) != string(b) || manifest[name] != manifest2[name] {
			t.Fatalf("assembly is not deterministic for %s", name)
		}
	}
}

func TestBundleInspectRejectsTamperedFileByName(t *testing.T) {
	dir := t.TempDir()
	if _, err := Assemble(dir, fixtureBundleInput()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileUnit), []byte("[Unit]\nDescription=changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := Inspect(dir)
	if err == nil {
		t.Fatalf("tampered bundle accepted")
	}
	if !strings.Contains(err.Error(), "staged source changed: "+FileUnit) {
		t.Fatalf("refusal does not name the changed file: %v", err)
	}
}

func TestBundleInspectRejectsUnexpectedEntryByName(t *testing.T) {
	dir := t.TempDir()
	if _, err := Assemble(dir, fixtureBundleInput()); err != nil {
		t.Fatal(err)
	}
	// A smuggled extra manifest entry must be refused BY NAME before any
	// file is trusted.
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), "{", `{"evil.sh": "`+strings.Repeat("e", 64)+`",`, 1)
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = Inspect(dir)
	if err == nil {
		t.Fatalf("unexpected bundle entry accepted")
	}
	if !strings.Contains(err.Error(), "unexpected installation bundle entry: evil.sh") {
		t.Fatalf("refusal does not name the unexpected entry: %v", err)
	}
}

func TestBundleInspectRejectsIncompleteManifest(t *testing.T) {
	dir := t.TempDir()
	if _, err := Assemble(dir, fixtureBundleInput()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, `"remote-runtime"`) {
			continue
		}
		lines = append(lines, line)
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = Inspect(dir)
	if err == nil {
		t.Fatalf("incomplete manifest accepted")
	}
	if !strings.Contains(err.Error(), "incomplete device installation bundle") {
		t.Fatalf("refusal does not name the incompleteness: %v", err)
	}
}

func TestBundleAssembleRefusesBadMaterial(t *testing.T) {
	bad := fixtureBundleInput()
	bad.AuthorizedKeyPub = "ssh-rsa AAAA..."
	if _, err := Assemble(t.TempDir(), bad); err == nil || !strings.Contains(err.Error(), "public key") {
		t.Fatalf("bad key accepted: %v", err)
	}

	bad = fixtureBundleInput()
	bad.SSHControlScript = "#!/bin/sh\ncase \"${SSH_ORIGINAL_COMMAND-}\" in\n"
	if _, err := Assemble(t.TempDir(), bad); err == nil || !strings.Contains(err.Error(), "does not parse") {
		t.Fatalf("unparsable script accepted: %v", err)
	}

	bad = fixtureBundleInput()
	bad.Profiles = []byte(`{"alpha": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "zz", "binary": {"path": "/x", "sha256": "zz"}}}`)
	if _, err := Assemble(t.TempDir(), bad); err == nil {
		t.Fatalf("bad profiles accepted")
	}

	bad = fixtureBundleInput()
	bad.RuntimeBinary = nil
	if _, err := Assemble(t.TempDir(), bad); err == nil {
		t.Fatalf("empty runtime binary accepted")
	}
}

// TestBundleRefusesUnrenderableName: parse accepts opaque names (registry
// agreement), but a name the forced command and sudoers text cannot name is
// refused at the bundle boundary — by name, before anything is written.
func TestBundleRefusesUnrenderableName(t *testing.T) {
	bad := fixtureBundleInput()
	bad.Profiles = []byte(`{"weird name": {"model": "/m.gguf", "context_tokens": 1, "gpu_kv": true, "sha256": "` +
		strings.Repeat("a", 64) + `"}}`)
	_, err := Assemble(t.TempDir(), bad)
	if err == nil || !strings.Contains(err.Error(), "weird name") || !strings.Contains(err.Error(), "forced command") {
		t.Fatalf("unrenderable name not refused by name: %v", err)
	}
}
