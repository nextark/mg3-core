package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// Last-known-good registry (INV-config-16, operator 2026-11-24: a bad edit to
// config/*.json crash-looped mg3-control 105 times; the planes must start on
// the last set that worked and say loudly what is wrong with the live one).
//
// Layout under the root (runtime state, never the repo):
//
//	<root>/<hash>/{models,cards,personas,launchers}.json  immutable, validated
//	<root>/current -> <hash>                              swapped atomically
//
// A snapshot directory is named by the content hash of its files and never
// rewritten, so a reader that resolved `current` keeps a consistent set even
// while a newer snapshot is being published.

// lastGoodFiles are the files Load reads; launchers.json is optional.
var lastGoodFiles = []string{"models.json", "cards.json", "personas.json", "launchers.json"}

const lastGoodCurrent = "current"

// Source names where a registry came from.
type Source struct {
	// Dir is the directory the registry was loaded from: the live config
	// directory, or the resolved (immutable) last-good snapshot.
	Dir string
	// LiveErr is the live directory's load failure when Dir is the last-good
	// snapshot; nil when the live config loaded.
	LiveErr error
}

// LastGood reports whether the registry is the last-good snapshot.
func (s Source) LastGood() bool { return s.LiveErr != nil }

// LoadOrLastGood loads dir. When that fails it loads the last-good snapshot
// under root and returns the live failure in Source.LiveErr. It fails only
// when both fail (or root is empty and the live load failed).
func LoadOrLastGood(dir, root string) (*Registry, Source, error) {
	r, err := Load(dir)
	if err == nil {
		return r, Source{Dir: dir}, nil
	}
	if root == "" {
		return nil, Source{}, err
	}
	snap, lerr := filepath.EvalSymlinks(filepath.Join(root, lastGoodCurrent))
	if lerr != nil {
		return nil, Source{}, fmt.Errorf("%w (no last-good config: %v)", err, lerr)
	}
	r, lerr = Load(snap)
	if lerr != nil {
		return nil, Source{}, fmt.Errorf("%w (last-good %s also fails: %v)", err, snap, lerr)
	}
	return r, Source{Dir: snap, LiveErr: err}, nil
}

// SaveLastGood publishes dir's config files as the last-good snapshot under
// root. The copy is itself loaded before it is published, so a file edited
// between the caller's load and this copy can never become last-good unless
// it is valid. Snapshots other than the new and the previous one are removed.
func SaveLastGood(dir, root string) error {
	files := map[string][]byte{}
	h := sha256.New()
	for _, name := range lastGoodFiles {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if os.IsNotExist(err) && name == "launchers.json" {
			continue
		}
		if err != nil {
			return fmt.Errorf("last-good: read %s: %w", name, err)
		}
		files[name] = raw
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(raw))
		h.Write(raw)
	}
	name := hex.EncodeToString(h.Sum(nil))[:16]
	if err := os.MkdirAll(root, 0o750); err != nil {
		return fmt.Errorf("last-good: %w", err)
	}
	snap := filepath.Join(root, name)
	if _, err := os.Stat(snap); os.IsNotExist(err) {
		tmp, err := os.MkdirTemp(root, ".tmp-")
		if err != nil {
			return fmt.Errorf("last-good: %w", err)
		}
		defer os.RemoveAll(tmp)
		for f, raw := range files {
			if err := os.WriteFile(filepath.Join(tmp, f), raw, 0o640); err != nil {
				return fmt.Errorf("last-good: write %s: %w", f, err)
			}
		}
		if _, err := Load(tmp); err != nil {
			return fmt.Errorf("last-good: copy no longer loads (edited mid-save?): %w", err)
		}
		if err := os.Rename(tmp, snap); err != nil {
			if _, serr := os.Stat(snap); serr != nil { // not a concurrent publish of the same set
				return fmt.Errorf("last-good: %w", err)
			}
		}
	}
	current := filepath.Join(root, lastGoodCurrent)
	previous, _ := os.Readlink(current)
	if previous == name {
		return nil
	}
	link := filepath.Join(root, ".tmp-link-"+name)
	_ = os.Remove(link)
	if err := os.Symlink(name, link); err != nil {
		return fmt.Errorf("last-good: %w", err)
	}
	if err := os.Rename(link, current); err != nil {
		return fmt.Errorf("last-good: %w", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil // published; pruning is housekeeping
	}
	for _, e := range entries {
		n := e.Name()
		if n == name || n == previous || n == lastGoodCurrent {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, n))
	}
	return nil
}
