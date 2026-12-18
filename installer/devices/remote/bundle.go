package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The bundle's closed file set ({remote-runtime, runtime.service,
// profiles.json, ssh-control.sh, authorized_key.pub}: the compiled device
// binary replaces the retired script runtime — one language, one integrity
// story). ManifestFile carries the per-file whole-file sha256 pins and is
// not itself listed.
const (
	FileRuntimeBinary = "remote-runtime"
	FileUnit          = "runtime.service"
	FileProfiles      = "profiles.json"
	FileScript        = "ssh-control.sh"
	FileAuthorizedKey = "authorized_key.pub"
	ManifestFile      = "manifest.json"
)

// BundleFiles is the exact membership inspect() enforces (the reviewed
// install transaction's rule: an unexpected entry or a changed file refuses
// the bundle BY NAME, and the manifest must be complete).
var BundleFiles = []string{
	FileRuntimeBinary, FileUnit, FileProfiles, FileScript, FileAuthorizedKey,
}

// Manifest maps a bundle file name to its whole-file sha256.
type Manifest map[string]string

// BundleInput is the reviewed content one bundle is assembled from. The unit
// and script bytes are produced by RenderUnit and RenderProvisioning; the
// binary is a build artifact passed in by the caller (never built here).
type BundleInput struct {
	RuntimeBinary    []byte
	Unit             []byte
	Profiles         []byte
	SSHControlScript string
	AuthorizedKeyPub string
}

// Assemble writes the closed bundle set plus its manifest into dir. Every
// input is validated before the first write: the key shape, the script
// syntax, and the profiles.json body (strict shape + digest pins). The result
// is deterministic — the same inputs give byte-identical bundle files — so a
// manifest pin means one thing.
func Assemble(dir string, in BundleInput) (Manifest, error) {
	if err := ValidateAuthorizedKey(in.AuthorizedKeyPub); err != nil {
		return nil, err
	}
	if err := ValidateScript(in.SSHControlScript); err != nil {
		return nil, err
	}
	profiles, err := ParseProfiles(in.Profiles)
	if err != nil {
		return nil, err
	}
	if err := checkRenderableNames(profiles); err != nil {
		return nil, err
	}
	files := map[string]struct {
		data []byte
		mode os.FileMode
	}{
		FileRuntimeBinary: {in.RuntimeBinary, 0o755},
		FileUnit:          {in.Unit, 0o644},
		FileProfiles:      {in.Profiles, 0o644},
		FileScript:        {[]byte(in.SSHControlScript), 0o755},
		FileAuthorizedKey: {[]byte(strings.TrimSuffix(in.AuthorizedKeyPub, "\n") + "\n"), 0o644},
	}
	if len(in.RuntimeBinary) == 0 {
		return nil, fmt.Errorf("bundle: runtime binary is empty")
	}
	if len(in.Unit) == 0 {
		return nil, fmt.Errorf("bundle: runtime.service is empty")
	}
	manifest := Manifest{}
	for _, name := range BundleFiles {
		manifest[name] = sha256Hex(files[name].data)
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestRaw = append(manifestRaw, '\n')
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	for _, name := range BundleFiles {
		if err := writeNew(filepath.Join(dir, name), files[name].data, files[name].mode); err != nil {
			return nil, err
		}
	}
	if err := writeNew(filepath.Join(dir, ManifestFile), manifestRaw, 0o644); err != nil {
		return nil, err
	}
	return manifest, nil
}

// Inspect verifies a staged bundle: manifest membership is exactly the closed
// set and every entry's whole-file sha256 matches — a mismatch names the file
// ("staged source changed: <name>"), an extra entry names it
// ("unexpected installation bundle entry"), a short manifest is incomplete.
// It also re-checks the key shape, the script syntax and the profiles.json
// body (the same gates inspect() ran in the Python port), and returns the
// bundle's registered profile set.
func Inspect(dir string) (Manifest, Profiles, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return nil, nil, fmt.Errorf("bundle manifest: %w", err)
	}
	var manifest Manifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, nil, fmt.Errorf("bundle manifest: %w", err)
	}
	for name := range manifest {
		if !isBundleFile(name) {
			return nil, nil, fmt.Errorf("unexpected installation bundle entry: %s", name)
		}
	}
	if len(manifest) != len(BundleFiles) {
		return nil, nil, fmt.Errorf("incomplete device installation bundle: %d of %d entries", len(manifest), len(BundleFiles))
	}
	for _, name := range BundleFiles {
		want, ok := manifest[name]
		if !ok {
			return nil, nil, fmt.Errorf("incomplete device installation bundle: %s is missing", name)
		}
		if !hex64RE.MatchString(want) {
			return nil, nil, fmt.Errorf("bundle manifest: %s: %q is not a whole-file sha256", name, want)
		}
		got, err := DigestFile(filepath.Join(dir, name))
		if err != nil {
			return nil, nil, fmt.Errorf("staged source changed: %s: %w", name, err)
		}
		if got != want {
			return nil, nil, fmt.Errorf("staged source changed: %s", name)
		}
	}
	key, err := os.ReadFile(filepath.Join(dir, FileAuthorizedKey))
	if err != nil {
		return nil, nil, fmt.Errorf("staged source changed: %s: %w", FileAuthorizedKey, err)
	}
	if err := ValidateAuthorizedKey(string(key)); err != nil {
		return nil, nil, err
	}
	script, err := os.ReadFile(filepath.Join(dir, FileScript))
	if err != nil {
		return nil, nil, fmt.Errorf("staged source changed: %s: %w", FileScript, err)
	}
	if err := ValidateScript(string(script)); err != nil {
		return nil, nil, err
	}
	profilesRaw, err := os.ReadFile(filepath.Join(dir, FileProfiles))
	if err != nil {
		return nil, nil, fmt.Errorf("staged source changed: %s: %w", FileProfiles, err)
	}
	profiles, err := ParseProfiles(profilesRaw)
	if err != nil {
		return nil, nil, err
	}
	if err := checkRenderableNames(profiles); err != nil {
		return nil, nil, err
	}
	return manifest, profiles, nil
}

// checkRenderableNames refuses profiles whose names the forced command and
// sudoers text cannot name (ProfileNameRE). Parse accepts opaque names (the
// registry agreement, profile_drift_test.go); the RENDER boundary is where a
// shell-unsafe name stops — by name, before anything is written.
func checkRenderableNames(ps Profiles) error {
	for _, name := range sortedNames(ps) {
		if !ProfileNameRE.MatchString(name) {
			return fmt.Errorf("profile name %q cannot be named by the forced command (outside the render-eligible identity shape)", name)
		}
	}
	return nil
}

func isBundleFile(name string) bool {
	for _, n := range BundleFiles {
		if n == name {
			return true
		}
	}
	return false
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// writeNew publishes bytes to path atomically-ish for a staging directory:
// direct create of a new file (a bundle directory is task-owned scratch; the
// protected-path atomic publish discipline is install-side, see backup.go).
func writeNew(path string, raw []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, raw, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// SortedManifestNames is a stable listing helper for reports.
func SortedManifestNames(m Manifest) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
