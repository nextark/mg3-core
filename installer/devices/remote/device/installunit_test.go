package device

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/installer/devices/remote" // parent pack
)

// InstallUnit (the root script's unit-swap verb) over a fake remote.Host: the
// swap reaches the reviewed remote.SwapUnit transaction, the baseline gate and
// the record-once backup behave as named, and every failure rolls back.

type fakeUnitHost struct {
	unit      []byte
	stopped   int
	started   int
	reloaded  int
	active    bool
	portOpen  bool
	failAfter string // one-shot fault: "stop" | "write" | "reload" | "start" | "wait"
}

func (h *fakeUnitHost) ReadUnit() ([]byte, error) { return h.unit, nil }
func (h *fakeUnitHost) WriteUnit(expected, content []byte) error {
	if h.failAfter == "write" {
		h.failAfter = "" // one-shot fault
		return errors.New("injected write failure")
	}
	if !bytes.Equal(h.unit, expected) {
		return errors.New("concurrent change")
	}
	h.unit = content
	return nil
}
func (h *fakeUnitHost) Stop() error {
	h.stopped++
	h.active = false
	if h.failAfter == "stop" {
		h.failAfter = "" // one-shot fault: the rollback must be able to stop
		return errors.New("injected stop failure")
	}
	return nil
}
func (h *fakeUnitHost) Start() error {
	h.started++
	if h.failAfter == "start" {
		h.failAfter = ""
		return errors.New("injected start failure")
	}
	h.active = true
	return nil
}
func (h *fakeUnitHost) Reload() error {
	h.reloaded++
	if h.failAfter == "reload" {
		h.failAfter = ""
		return errors.New("injected reload failure")
	}
	return nil
}
func (h *fakeUnitHost) PortClosed() (bool, error) {
	return !h.portOpen, nil
}
func (h *fakeUnitHost) WaitReady(context.Context) error {
	if h.failAfter == "wait" {
		h.failAfter = ""
		return errors.New("injected readiness failure")
	}
	return nil
}

const (
	oldUnit = "[Unit]\nDescription=old\n"
	newUnit = "[Unit]\nDescription=new\n"
)

// POS: baseline gate + record-once backup + swap through remote.SwapUnit.
func TestInstallUnitSwaps(t *testing.T) {
	dir := t.TempDir()
	h := &fakeUnitHost{unit: []byte(oldUnit)}
	sum, _ := remote.DigestStream(bytes.NewReader(h.unit))
	res, err := InstallUnit(context.Background(), h, "u.service", InstallUnitOptions{
		TargetUnit: []byte(newUnit),
		ExpectSHA:  sum,
		WasActive:  true,
		BackupDir:  dir,
	})
	if err != nil {
		t.Fatalf("InstallUnit: %v", err)
	}
	if res.AlreadyCurrent {
		t.Error("fresh swap reported already-current")
	}
	if string(h.unit) != newUnit {
		t.Errorf("unit not swapped: %q", h.unit)
	}
	if h.stopped == 0 || h.started == 0 || h.reloaded == 0 {
		t.Errorf("swap did not run the full transaction (stop=%d start=%d reload=%d)",
			h.stopped, h.started, h.reloaded)
	}
	booked, err := os.ReadFile(dir + "/unit.service.original")
	if err != nil || string(booked) != oldUnit {
		t.Errorf("original not booked: %v %q", err, booked)
	}
}

// POS: idempotent re-run — deployed bytes already equal the target.
func TestInstallUnitAlreadyCurrent(t *testing.T) {
	dir := t.TempDir()
	h := &fakeUnitHost{unit: []byte(newUnit)}
	res, err := InstallUnit(context.Background(), h, "u.service", InstallUnitOptions{
		TargetUnit: []byte(newUnit), BackupDir: dir,
	})
	if err != nil || !res.AlreadyCurrent {
		t.Fatalf("want already-current no-op, got %v %v", res, err)
	}
	if h.stopped != 0 || h.started != 0 {
		t.Error("no-op must not touch the service")
	}
}

// NEG: the reviewed-baseline gate refuses an unreviewed deployed unit.
func TestInstallUnitBaselineGate(t *testing.T) {
	h := &fakeUnitHost{unit: []byte("[Unit]\nDescription=tampered\n")}
	_, err := InstallUnit(context.Background(), h, "u.service", InstallUnitOptions{
		TargetUnit: []byte(newUnit),
		ExpectSHA:  "3333333333333333333333333333333333333333333333333333333333333333",
		BackupDir:  t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "changed outside this install") {
		t.Fatalf("want named baseline refusal, got %v", err)
	}
	if h.stopped != 0 {
		t.Error("baseline refusal must precede any service action")
	}
}

// NEG: record-once backup — a pre-existing differing booking refuses.
func TestInstallUnitBackupDiffers(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir+"/unit.service.original", []byte("something else"))
	h := &fakeUnitHost{unit: []byte(oldUnit)}
	_, err := InstallUnit(context.Background(), h, "u.service", InstallUnitOptions{
		TargetUnit: []byte(newUnit), BackupDir: dir,
	})
	if err == nil || !strings.Contains(err.Error(), "previous service backup differs") {
		t.Fatalf("want backup refusal, got %v", err)
	}
}

// NEG: a mid-swap failure rolls back to the deployed unit and activity.
func TestInstallUnitRollback(t *testing.T) {
	for _, phase := range []string{"stop", "write", "reload", "start", "wait"} {
		dir := t.TempDir()
		h := &fakeUnitHost{unit: []byte(oldUnit), active: true, failAfter: phase}
		_, err := InstallUnit(context.Background(), h, "u.service", InstallUnitOptions{
			TargetUnit: []byte(newUnit), WasActive: true, BackupDir: dir,
		})
		if err == nil || !strings.Contains(err.Error(), "previous service restored") {
			t.Errorf("phase %s: want rollback error, got %v", phase, err)
		}
		if string(h.unit) != oldUnit {
			t.Errorf("phase %s: rollback left the unit %q", phase, h.unit)
		}
		if !h.active {
			t.Errorf("phase %s: rollback did not restore activity", phase)
		}
	}
}

func writeFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
