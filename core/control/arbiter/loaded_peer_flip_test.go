package arbiter

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// TestLoadedPeerWithNoRowIsFlipped pins PLAN.md F8 (2026-11-04 11:05–11:15):
// a swappable peer left loaded on the card with no lease row holds the VRAM
// below the floor. The runtime plane reports it loaded; the arbiter must flip
// it for a waiting requester exactly like the configured resident, never
// answer insufficient_vram forever.
func TestLoadedPeerWithNoRowIsFlipped(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer-x" })
	vr.free[fixtureCard] = 20000 // below the 30000 floor: the peer holds it

	ext := req("gpu-persona-a-render", 2, 1000)
	ext.Unit = ""
	res := a.Acquire(ext)
	if res.State != "busy" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("external claim over a loaded peer = %q grant=%+v, want the flip's stop", res.State, res.Grant)
	}
}

// TestManagedRequestForTheResidentFlipsALoadedPeer: a managed request for the
// configured resident while a peer is loaded must stop the peer (the
// swap-to-resident flip), not refuse itself as "the loaded unit".
func TestManagedRequestForTheResidentFlipsALoadedPeer(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer-x" })
	vr.free[fixtureCard] = 20000

	res := a.Acquire(req("coder", 2, 1000)) // Unit = the fixture's configured resident
	if res.State != "busy" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("resident request over a loaded peer = %q grant=%+v, want the flip's stop", res.State, res.Grant)
	}
}

// TestUnmanagedSquatterStaysFenced keeps INV-arbiter-6: nothing managed
// loaded and VRAM below the floor is a fence, not a flip.
func TestUnmanagedSquatterStaysFenced(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetResidencyReporter(func(string) bool { return false })
	a.SetLoadedRuntimeReporter(func(string) string { return "" })
	vr.free[fixtureCard] = 20000
	ext := req("gpu-persona-a-render", 2, 1000)
	ext.Unit = ""
	if res := a.Acquire(ext); res.State != refusalKindInsufficientVRAM {
		t.Fatalf("an unmanaged VRAM hog must fence, got %q", res.State)
	}
}
