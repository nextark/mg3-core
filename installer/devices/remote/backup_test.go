package remote

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestBackupEnsureIsIdempotentAndRefuseDifferingBaseline(t *testing.T) {
	b := Backup{Dir: t.TempDir()}
	recorded, err := b.Ensure("unit.service", []byte("original"))
	if err != nil || !recorded {
		t.Fatalf("first ensure: recorded=%v err=%v", recorded, err)
	}
	recorded, err = b.Ensure("unit.service", []byte("original"))
	if err != nil || recorded {
		t.Fatalf("second ensure is not idempotent: recorded=%v err=%v", recorded, err)
	}
	_, err = b.Ensure("unit.service", []byte("changed"))
	if err == nil || !strings.Contains(err.Error(), "previous service backup differs") {
		t.Fatalf("differing baseline not refused by name: %v", err)
	}
}

// fakeHost records the transaction and injects a failure at one named call.
// failAt fails the FIRST call of that name only (a transient failure — the
// rollback's retry of the same operation succeeds); failAlways fails every
// call of that name (an unrollbackable failure).
type fakeHost struct {
	unit       []byte
	active     bool
	failAt     string
	failAlways bool
	calls      []string
	portOpen   bool
	onWrite    func()
}

func (h *fakeHost) call(name string) error {
	h.calls = append(h.calls, name)
	if h.failAt != name {
		return nil
	}
	if !h.failAlways {
		h.failAt = "" // one-shot injection
	}
	return errors.New("inject-" + name)
}

func (h *fakeHost) ReadUnit() ([]byte, error) {
	if err := h.call("ReadUnit"); err != nil {
		return nil, err
	}
	return append([]byte(nil), h.unit...), nil
}

func (h *fakeHost) WriteUnit(expected, content []byte) error {
	if err := h.call("WriteUnit"); err != nil {
		return err
	}
	if !bytes.Equal(h.unit, expected) {
		return errors.New("concurrent or unreviewed destination change")
	}
	h.unit = append([]byte(nil), content...)
	if h.onWrite != nil {
		h.onWrite()
	}
	return nil
}

func (h *fakeHost) Stop() error {
	if err := h.call("Stop"); err != nil {
		return err
	}
	h.active = false
	return nil
}

func (h *fakeHost) Start() error {
	if err := h.call("Start"); err != nil {
		return err
	}
	h.active = true
	return nil
}

func (h *fakeHost) Reload() error { return h.call("Reload") }

func (h *fakeHost) PortClosed() (bool, error) {
	if err := h.call("PortClosed"); err != nil {
		return false, err
	}
	return !h.portOpen, nil
}

func (h *fakeHost) WaitReady(ctx context.Context) error {
	if err := h.call("WaitReady"); err != nil {
		return err
	}
	return nil
}

func TestSwapUnitHappyPath(t *testing.T) {
	h := &fakeHost{unit: []byte("original"), active: true}
	if err := SwapUnit(context.Background(), h, []byte("original"), []byte("target"), true); err != nil {
		t.Fatalf("swap refused: %v", err)
	}
	if string(h.unit) != "target" || !h.active {
		t.Fatalf("unit bytes/activity not swapped: %q active=%v", h.unit, h.active)
	}
}

// TestSwapUnitRollbackReachesIntendedPhase: every injected failure rolls the
// exact previous unit bytes and activity back, and the reported failure names
// the phase it reached (an unrelated exception is not a pass).
func TestSwapUnitRollbackReachesIntendedPhase(t *testing.T) {
	cases := []struct {
		failAt    string
		wantPhase string
	}{
		{"Stop", "install phase stop"},
		{"PortClosed", "install phase port check"},
		{"WriteUnit", "install phase swap"},
		{"Reload", "install phase reload"},
		{"Start", "install phase start"},
		{"WaitReady", "install phase readiness"},
	}
	for _, tc := range cases {
		t.Run(tc.failAt, func(t *testing.T) {
			h := &fakeHost{unit: []byte("original"), active: true, failAt: tc.failAt}
			err := SwapUnit(context.Background(), h, []byte("original"), []byte("target"), true)
			if err == nil {
				t.Fatalf("injected failure at %s not observed", tc.failAt)
			}
			if !strings.Contains(err.Error(), "inject-"+tc.failAt) || !strings.Contains(err.Error(), tc.wantPhase) {
				t.Fatalf("failure does not name the phase reached: %v", err)
			}
			if !strings.Contains(err.Error(), "previous service restored") {
				t.Fatalf("rollback not reported: %v", err)
			}
			if string(h.unit) != "original" {
				t.Fatalf("rollback left unit bytes %q", h.unit)
			}
			if !h.active {
				t.Fatalf("rollback did not restore the previous activity")
			}
		})
	}
}

// TestSwapUnitRollbackFailureIsLoud: when the rollback itself cannot restore,
// both failures are reported together and nothing is claimed restored.
func TestSwapUnitRollbackFailureIsLoud(t *testing.T) {
	h := &fakeHost{unit: []byte("original"), active: true, failAt: "WaitReady", failAlways: true}
	err := SwapUnit(context.Background(), h, []byte("original"), []byte("target"), true)
	if err == nil {
		t.Fatalf("unrollbackable failure not observed")
	}
	if !strings.Contains(err.Error(), "install phase readiness: inject-WaitReady") ||
		!strings.Contains(err.Error(), "rollback failed: inject-WaitReady") {
		t.Fatalf("combined failure not reported: %v", err)
	}
}

func TestSwapUnitRefusesOpenListener(t *testing.T) {
	h := &fakeHost{unit: []byte("original"), active: true, portOpen: true}
	err := SwapUnit(context.Background(), h, []byte("original"), []byte("target"), true)
	if err == nil || !strings.Contains(err.Error(), "listener remained open") {
		t.Fatalf("open listener not refused: %v", err)
	}
	if string(h.unit) != "original" {
		t.Fatalf("rollback left unit bytes %q", h.unit)
	}
}

func TestSwapUnitRefusesConcurrentUnitChange(t *testing.T) {
	h := &fakeHost{unit: []byte("drifted")}
	err := SwapUnit(context.Background(), h, []byte("original"), []byte("target"), true)
	if err == nil || !strings.Contains(err.Error(), "unit changed before stopping") {
		t.Fatalf("concurrent change not refused: %v", err)
	}
}

// TestSwapUnitRollbackRefusesOverwrite: a unit that changed concurrently
// during the failed swap is never overwritten during rollback — the refusal
// names the concurrent change.
func TestSwapUnitRollbackRefusesOverwrite(t *testing.T) {
	h := &fakeHost{unit: []byte("original"), active: true, failAt: "WaitReady"}
	h.onWrite = func() { h.unit = []byte("third-party") }
	err := SwapUnit(context.Background(), h, []byte("original"), []byte("target"), true)
	if err == nil || !strings.Contains(err.Error(), "refusing overwrite") {
		t.Fatalf("rollback overwrite not refused: %v", err)
	}
	if string(h.unit) != "third-party" {
		t.Fatalf("rollback clobbered the concurrent change: %q", h.unit)
	}
}

func TestWriteAtomicConcurrentChangeRefused(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/unit"
	if err := WriteAtomic(path, []byte("original"), nil); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(path, []byte("target"), []byte("different")); err == nil ||
		!strings.Contains(err.Error(), "concurrent or unreviewed destination change") {
		t.Fatalf("expected-byte mismatch not refused: %v", err)
	}
	if err := WriteAtomic(path+"-gone", []byte("target"), []byte("original")); err == nil ||
		!strings.Contains(err.Error(), "expected destination disappeared") {
		t.Fatalf("vanished destination not refused: %v", err)
	}
	if err := WriteAtomic(path, []byte("target"), []byte("original")); err != nil {
		t.Fatalf("expected swap refused: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "target" {
		t.Fatalf("swap did not publish: %q", got)
	}
}
