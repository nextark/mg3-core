package lifecycle

// adoption_test.go — the warm-resident adoption contract (the retired
// system's _resident_unit_active + warm adopt): a card's resident unit already
// active and serving the decided model is ADOPTED as the manager's resident —
// never started a second time. A live resident drains before a peer's unit
// starts. An adopted backend's liveness is the unit's is-active answer and its
// drain is the unit stop.

import (
	"context"
	"testing"
)

// servingProbe serves one fixed identity list (the warm endpoint's answer).
type servingProbe struct{ models []string }

func (s servingProbe) Probe(context.Context) (ProbeResult, error) {
	return ProbeResult{Reachable: true, Verified: true, Models: s.models}, nil
}

const adoptUnit = "mg3-llm-model-medium-27b.service"

func TestWarmResidentIsAdoptedNeverStartedTwice(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{adoptUnit: true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	m.probeFor = func(StartSpec) Probe {
		return servingProbe{models: []string{"/var/lib/mg3/models/chat.gguf"}}
	}

	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if b.unit != adoptUnit {
		t.Fatalf("backend unit = %q, want the warm resident unit %q", b.unit, adoptUnit)
	}
	if len(uc.starts) != 0 {
		t.Fatalf("unit starts = %v, want none (the warm resident is adopted, never started twice)", uc.starts)
	}
	if len(uc.stops) != 0 {
		t.Fatalf("unit stops = %v, want none (the resident serves the decided model)", uc.stops)
	}
	if !b.Alive() {
		t.Fatalf("adopted backend must read alive while its unit is active")
	}
	uc.active[adoptUnit] = false
	if b.Alive() {
		t.Fatalf("adopted backend must read dead once its unit is inactive")
	}
}

func TestWarmResidentDrainsBeforeAPeerStarts(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{adoptUnit: true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	if _, err := m.Start(context.Background(), Decision{ModelKey: "chat.swap", Card: card}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(uc.stops) != 1 || uc.stops[0] != adoptUnit {
		t.Fatalf("unit stops = %v, want [%s] (a foreign resident drains first)", uc.stops, adoptUnit)
	}
	if len(uc.starts) != 1 || uc.starts[0] != "mg3-llm-swap.service" {
		t.Fatalf("unit starts = %v, want the peer's own unit once, after the resident drained", uc.starts)
	}
}

func TestAdoptedBackendStopsThroughTheUnit(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{adoptUnit: true}}
	var states []string
	m, card := unitManager(t, uc, &states)
	m.probeFor = func(StartSpec) Probe {
		return servingProbe{models: []string{"/var/lib/mg3/models/chat.gguf"}}
	}

	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	proof, err := m.Stop(context.Background(), b, "test_stop")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !proof.Proven {
		t.Fatalf("drain proof not proven after the confirmed unit stop")
	}
	if len(uc.stops) != 1 {
		t.Fatalf("unit stops = %v, want the one sanctioned unit stop", uc.stops)
	}
	if !b.Stopped() {
		t.Fatalf("adopted backend must read stopped after its unit stop")
	}
}
