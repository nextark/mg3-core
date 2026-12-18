package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Rollback bookkeeping for the install transaction (the reviewed install
// transaction's bookkeeping + a transaction over an abstract Host — nothing
// here touches a live system; the live Host implementation belongs to the
// separate apply step).

// Backup is the preserved pre-install artifact directory
// (/var/lib/mg3-remote/backups/remote-pack). Ensure records the original
// bytes exactly once: an existing backup that differs refuses the install
// ("previous service backup differs") — the backup is evidence of the
// reviewed baseline, never a rolling copy.
type Backup struct {
	Dir string
}

// Ensure books original under name. It returns recorded=false when the
// identical backup already existed (idempotent).
func (b Backup) Ensure(name string, original []byte) (recorded bool, err error) {
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return false, err
	}
	path := filepath.Join(b.Dir, name)
	if existing, err := os.ReadFile(path); err == nil {
		if !bytes.Equal(existing, original) {
			return false, fmt.Errorf("previous service backup differs: %s", path)
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.WriteFile(path, original, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// Host is the install transaction's device surface: unit bytes and systemd
// activity only. The live implementation runs on the device in the apply
// step; tests inject failures at each call to prove the rollback reaches the
// intended phase.
type Host interface {
	// ReadUnit returns the currently installed unit bytes.
	ReadUnit() ([]byte, error)
	// WriteUnit atomically replaces the unit file but ONLY when its current
	// bytes equal expected (concurrent-change refusal, atomic_write:60-79).
	WriteUnit(expected, content []byte) error
	Stop() error
	Start() error
	Reload() error
	// PortClosed reports whether the model listener is refused
	// (port_closed:149-152).
	PortClosed() (bool, error)
	// WaitReady blocks until the model service is positively ready.
	WaitReady(ctx context.Context) error
}

// SwapUnit performs the stop → port check → atomic swap → reload → start →
// readiness transaction and its full rollback (the reviewed install
// transaction's):
// on failure the previous unit bytes and the previous activity are restored,
// and a rollback that cannot restore (a concurrent installed-unit change)
// refuses to overwrite instead of guessing.
func SwapUnit(ctx context.Context, h Host, original, target []byte, wasActive bool) error {
	current, err := h.ReadUnit()
	if err != nil {
		return fmt.Errorf("install phase read: %w", err)
	}
	if !bytes.Equal(current, original) {
		return fmt.Errorf("install phase precheck: unit changed before stopping the service")
	}
	if err := h.Stop(); err != nil {
		return rollback(ctx, h, original, target, wasActive, fmt.Errorf("install phase stop: %w", err))
	}
	closed, err := h.PortClosed()
	if err != nil {
		return rollback(ctx, h, original, target, wasActive, fmt.Errorf("install phase port check: %w", err))
	}
	if !closed {
		return rollback(ctx, h, original, target, wasActive,
			fmt.Errorf("install phase port check: listener remained open after stopping the known service"))
	}
	if err := h.WriteUnit(original, target); err != nil {
		return rollback(ctx, h, original, target, wasActive, fmt.Errorf("install phase swap: %w", err))
	}
	if err := h.Reload(); err != nil {
		return rollback(ctx, h, original, target, wasActive, fmt.Errorf("install phase reload: %w", err))
	}
	if err := h.Start(); err != nil {
		return rollback(ctx, h, original, target, wasActive, fmt.Errorf("install phase start: %w", err))
	}
	if err := h.WaitReady(ctx); err != nil {
		return rollback(ctx, h, original, target, wasActive, fmt.Errorf("install phase readiness: %w", err))
	}
	return nil
}

// rollback restores the exact previous unit and activity. It never
// overwrites a unit that changed concurrently (the reviewed transaction's
// rule).
func rollback(ctx context.Context, h Host, original, target []byte, wasActive bool, failure error) error {
	current, err := h.ReadUnit()
	if err != nil {
		return fmt.Errorf("install failed: %v; rollback failed: %w", failure, err)
	}
	if !bytes.Equal(current, original) && !bytes.Equal(current, target) {
		return fmt.Errorf("install failed: %v; rollback failed: concurrent installed unit change; refusing overwrite", failure)
	}
	if err := h.Stop(); err != nil {
		return fmt.Errorf("install failed: %v; rollback failed: %w", failure, err)
	}
	if !bytes.Equal(current, original) {
		if err := h.WriteUnit(target, original); err != nil {
			return fmt.Errorf("install failed: %v; rollback failed: %w", failure, err)
		}
		if err := h.Reload(); err != nil {
			return fmt.Errorf("install failed: %v; rollback failed: %w", failure, err)
		}
	}
	if wasActive {
		if err := h.Start(); err != nil {
			return fmt.Errorf("install failed: %v; rollback failed: %w", failure, err)
		}
		if err := h.WaitReady(ctx); err != nil {
			return fmt.Errorf("install failed: %v; rollback failed: %w", failure, err)
		}
	}
	return fmt.Errorf("install failed; previous service restored: %w", failure)
}

// WriteAtomic publishes raw to path with the atomic_write discipline (the
// reviewed transaction's): a temp file in the destination directory,
// fsync, replace, directory fsync; when expected is non-nil the current bytes
// must already equal it (concurrent-change refusal) and a missing destination
// is an error.
func WriteAtomic(path string, raw, expected []byte) error {
	dir := filepath.Dir(path)
	if expected != nil {
		current, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("expected destination disappeared: %s", path)
		}
		if !bytes.Equal(current, expected) {
			return fmt.Errorf("concurrent or unreviewed destination change: %s", path)
		}
	}
	f, err := os.CreateTemp(dir, ".remote-publish-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
