package lifecycle

import (
	"errors"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// A manager built without a unit control is refused by name: a nil control
// once defaulted to the real appctl helper, and a test binary that forgot its
// fake stopped live an excluded runtime units (2026-11-13/14, bb613c8 fenced the smoke
// test). Production passes NewAppctlControl explicitly.
func TestNewManagerRefusesANilUnitControl(t *testing.T) {
	t.Parallel()
	_, err := NewManager([]byte(`{"models": {}}`), &config.Registry{}, Options{
		Exclusion: RegistryExclusion{},
		ProbeFor:  func(StartSpec) Probe { return ccProbeStub{} },
		VRAM:      ccVRAMStub{},
		StateOut:  func(string) {},
	})
	var missing *SeamRequiredError
	if !errors.As(err, &missing) || missing.Seam != "UnitControl" {
		t.Fatalf("NewManager with no UnitControl = %v, want a SeamRequiredError naming UnitControl", err)
	}
}
