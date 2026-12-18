package device

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// The ROOT SCRIPT's unit-swap verb (`remote-runtime install-unit`): the reviewed
// install transaction runs as GO, never reimplemented in shell —
// remote.Backup's record-once bookkeeping of the deployed unit, then
// remote.SwapUnit (stop -> port check -> atomic swap -> reload -> start ->
// positive readiness, with full rollback and the concurrent-change
// refusal). The script passes the target unit bytes (whose pin it already
// self-checked) plus the reviewed original's digest and the pre-stop
// activity; this verb owns the swap half.

// InstallUnitOptions parameterises the one swap.
type InstallUnitOptions struct {
	// TargetUnit is the new unit file's exact bytes.
	TargetUnit []byte
	// ExpectSHA is the reviewed deployed unit's whole-file sha256 (the
	// pre-install baseline gate); empty skips the gate (never for the
	// rendered script).
	ExpectSHA string
	// WasActive records whether the service was active before the swap
	// (SwapUnit's rollback restores that activity).
	WasActive bool
	// BackupDir is the bookkeeping directory (the script's rollback source).
	BackupDir string
}

// InstallUnitResult is the typed outcome.
type InstallUnitResult struct {
	// AlreadyCurrent is the idempotent re-run: the deployed unit already
	// equals the target bytes and nothing was touched.
	AlreadyCurrent bool   `json:"already_current"`
	Unit           string `json:"unit"`
	Backup         string `json:"backup"`
}

// InstallUnit performs the gated swap over an abstract remote.Host (the live
// unit host is wired only by the remote-runtime binary; tests inject fakes and
// fail each phase to prove the rollback reaches it).
func InstallUnit(ctx context.Context, h remote.Host, unit string, opts InstallUnitOptions) (InstallUnitResult, error) {
	if len(opts.TargetUnit) == 0 {
		return InstallUnitResult{}, fmt.Errorf("install-unit: target unit is empty")
	}
	if opts.BackupDir == "" {
		return InstallUnitResult{}, fmt.Errorf("install-unit: backup dir not set")
	}
	out := InstallUnitResult{Unit: unit, Backup: opts.BackupDir + "/unit.service.original"}
	current, err := h.ReadUnit()
	if err != nil {
		return InstallUnitResult{}, fmt.Errorf("install-unit: read deployed unit: %w", err)
	}
	if bytes.Equal(current, opts.TargetUnit) {
		out.AlreadyCurrent = true
		return out, nil
	}
	if opts.ExpectSHA != "" {
		got, err := remote.DigestStream(bytes.NewReader(current))
		if err != nil {
			return InstallUnitResult{}, err
		}
		if got != opts.ExpectSHA {
			return InstallUnitResult{}, fmt.Errorf(
				"install-unit: installed unit changed outside this install: got %s want %s (refusing to swap over unreviewed bytes)",
				got, opts.ExpectSHA)
		}
	}
	// Record-once bookkeeping (the device pack's reviewed install transaction's backup discipline):
	// the deployed bytes are booked exactly once; a booking that differs
	// refuses the swap ("previous service backup differs").
	backup := remote.Backup{Dir: opts.BackupDir}
	if _, err := backup.Ensure("unit.service.original", current); err != nil {
		return InstallUnitResult{}, fmt.Errorf("install-unit: %w", err)
	}
	if err := remote.SwapUnit(ctx, h, current, opts.TargetUnit, opts.WasActive); err != nil {
		return InstallUnitResult{}, err
	}
	return out, nil
}

// UnitHost is the live remote.Host over the device's own systemctl, unit file
// and loopback model endpoint. Wired only by the remote-runtime binary (the
// real.go live-seam discipline); tests inject fakes instead.
type UnitHost struct {
	Ctrl *Controller
	// Reload runs `systemctl daemon-reload` (install-side; never part of the
	// runtime System interface).
	ReloadFn func() error
}

// ReadUnit returns the deployed unit bytes.
func (h UnitHost) ReadUnit() ([]byte, error) { return os.ReadFile(h.Ctrl.Cfg.UnitPath) }

// WriteUnit atomically replaces the unit file when its current bytes equal
// expected (remote.WriteAtomic's concurrent-change refusal).
func (h UnitHost) WriteUnit(expected, content []byte) error {
	return remote.WriteAtomic(h.Ctrl.Cfg.UnitPath, content, expected)
}

// Stop stops the managed model service.
func (h UnitHost) Stop() error { return h.Ctrl.Sys.Stop(h.Ctrl.Cfg.Unit) }

// Start starts the managed model service.
func (h UnitHost) Start() error { return h.Ctrl.Sys.Start(h.Ctrl.Cfg.Unit) }

// Reload reloads systemd's unit files.
func (h UnitHost) Reload() error {
	if h.ReloadFn != nil {
		return h.ReloadFn()
	}
	return exec.Command("/usr/bin/systemctl", "daemon-reload").Run()
}

// PortClosed reports whether the model listener is refused (remote.Host's
// post-stop gate).
func (h UnitHost) PortClosed() (bool, error) {
	open, err := h.Ctrl.Meta.PortOpen()
	return !open, err
}

// WaitReady blocks until the model service is positively ready.
func (h UnitHost) WaitReady(ctx context.Context) error {
	_, err := h.Ctrl.WaitReady(ctx)
	return err
}
