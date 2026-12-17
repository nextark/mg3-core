package lifecycle

// heldcards_test.go: a host-RAM-excluded runtime that holds a second card
// (operator 2026-11-14, excluded_runtime-deepseek on the card-2 and the card-1). The plane
// repeats the arbiter's proof where the state changes: the start, the drain and
// the restore.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

const (
	hcOwn      = "GPU-66666666-7777-8888-9999-000000000000"
	hcHeld     = "GPU-11111111-2222-3333-4444-555555555555"
	hcDeep     = "deep.holding"
	hcDeepUnit = "mg3-llm-deep.service"
	hcHeldRes  = "held.q5"
	hcHeldUnit = "mg3-llm-held5.service"
	hcHeldPeer = "mg3-llm-held.service"
)

// cardVRAM reports free VRAM per card.
type cardVRAM struct {
	mu   sync.Mutex
	free map[string]int64
}

func (v *cardVRAM) FreeBytes(_ context.Context, card string) (int64, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.free[card], nil
}

func (v *cardVRAM) set(card string, free int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.free[card] = free
}

func newHeldManager(t *testing.T) (*Manager, *fakeUnitControl, *cardVRAM) {
	t.Helper()
	dir := t.TempDir()
	facts := `"path":"/m/x.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1`
	models := `{"models":{
	 "model-own":{` + facts + `,"host_ram_bytes":1,"unit":{"name":"mg3-llm-own.service","host":"127.0.0.1","port":19990,"advertised":"own"}},
	 "` + hcDeep + `":{` + facts + `,"host_ram_exclusion":true,"holds_cards":["` + hcHeld + `"],
	   "host_ram_bytes":1,"unit":{"name":"` + hcDeepUnit + `","host":"127.0.0.1","port":19097,"advertised":"deep"}},
	 "` + hcHeldRes + `":{` + facts + `,"host_ram_bytes":1,"unit":{"name":"` + hcHeldUnit + `","host":"127.0.0.1","port":19991,"advertised":"q5"}},
	 "model-held":{` + facts + `,"host_ram_bytes":1,"unit":{"name":"` + hcHeldPeer + `","host":"127.0.0.1","port":19992,"advertised":"q6"}}}}`
	cards := `{"cards":[
	 {"uuid":"` + hcOwn + `","bdf":"00000000:72:00.0","vram_floor_mb":100,"resident_lane":"model-own","resident_model_key":"model-own",
	  "swappable_model_keys":["` + hcDeep + `"],"flip_hold_secs":60,"heartbeat_timeout_secs":180,"refusal_fresh_secs":120,
	  "min_ttl_secs":30,"max_ttl_secs":7200},
	 {"uuid":"` + hcHeld + `","bdf":"00000000:01:00.0","vram_floor_mb":100,"resident_lane":"held.q5","resident_model_key":"` + hcHeldRes + `",
	  "swappable_model_keys":["model-held"],"flip_hold_secs":60,"heartbeat_timeout_secs":180,"refusal_fresh_secs":120,
	  "min_ttl_secs":30,"max_ttl_secs":7200}]}`
	personas := `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"` + hcDeep + `","card_chain":["` + hcOwn + `"],"default_priority":4}]}`
	for name, body := range map[string]string{"models.json": models, "cards.json": cards, "personas.json": personas} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	units := &fakeUnitControl{active: map[string]bool{}}
	vram := &cardVRAM{free: map[string]int64{hcOwn: 1 << 40, hcHeld: 1 << 40}}
	m, err := NewManager([]byte(models), reg, Options{
		Exclusion:     RegistryExclusion{Reg: reg},
		ProbeFor:      HTTPProbes,
		VRAM:          vram,
		StateOut:      func(string) {},
		UnitControl:   units,
		UnitTicketDir: filepath.Join(dir, "tickets"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m, units, vram
}

func hcGrant() wire.RuntimeGrant {
	return wire.RuntimeGrant{Entry: hcOwn, Runtime: hcDeep, Decision: wire.RuntimeDecisionStart,
		GrantID: "g-deep", JobID: "job-deep", ExpiresAt: float64(time.Now().Add(time.Minute).Unix())}
}

func hcDecision() Decision {
	return Decision{ModelKey: hcDeep, Card: hcOwn, LeaseID: "g-deep", JobID: "job-deep"}
}

func TestTheHoldingRuntimeStartsOnlyOnAnEmptyHeldCard(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		active string
		free   int64
	}{
		"its resident still up": {hcHeldUnit, 1 << 40},
		"a peer still up":       {hcHeldPeer, 1 << 40},
		"its floor unmet":       {"", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, units, vram := newHeldManager(t)
			if tc.active != "" {
				units.active[tc.active] = true
			}
			vram.set(hcHeld, tc.free)
			m.RecordGrant(hcGrant())
			if _, err := m.Start(context.Background(), hcDecision()); !IsRefusalCode(err, CodeGateNotPositive) {
				t.Fatalf("err = %v, want %s", err, CodeGateNotPositive)
			}
			if len(units.starts) != 0 {
				t.Fatalf("started %v over a held card that is not empty", units.starts)
			}
			if len(m.PendingGrants()) != 1 {
				t.Fatalf("a refused start must leave its grant unspent, got %+v", m.PendingGrants())
			}

			units.active[tc.active] = false
			vram.set(hcHeld, 1<<40)
			if _, err := m.Start(context.Background(), hcDecision()); err != nil {
				t.Fatalf("start over an empty held card: %v", err)
			}
		})
	}
}

func TestTheHoldingRuntimesDrainProvesTheHeldCardsFloor(t *testing.T) {
	t.Parallel()
	m, _, vram := newHeldManager(t)
	m.RecordGrant(hcGrant())
	b, err := m.Start(context.Background(), hcDecision())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	vram.set(hcHeld, 1) // the engine's share of the held card not yet freed
	if proof, err := m.Stop(context.Background(), b, "lease_end"); !IsRefusalCode(err, CodeGateNotPositive) || proof.Proven {
		t.Fatalf("drain over an unreleased held card = %+v, %v; want unproven %s", proof, err, CodeGateNotPositive)
	}
	if m.HostResident() != hcDeep {
		t.Fatalf("the host claim must stand until both cards are released, got %q", m.HostResident())
	}
	vram.set(hcHeld, 1<<40)
	if proof, err := m.Stop(context.Background(), b, "lease_end"); err != nil || !proof.Proven || !proof.HostRAMReleased {
		t.Fatalf("drain once both cards are free = %+v, %v; want proven", proof, err)
	}
}

func TestAHeldCardRestoresNothingWhileTheHoldingRuntimeLives(t *testing.T) {
	t.Parallel()
	m, units, _ := newHeldManager(t)
	m.RecordGrant(hcGrant())
	b, err := m.Start(context.Background(), hcDecision())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !m.RestoreUnitResident(context.Background(), hcHeld, hcHeldRes) || units.active[hcHeldUnit] {
		t.Fatalf("a restore on the held card must be refused while the holding runtime lives (starts %v)", units.starts)
	}
	if _, err := m.Stop(context.Background(), b, "lease_end"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !m.RestoreUnitResident(context.Background(), hcHeld, hcHeldRes) || !units.active[hcHeldUnit] {
		t.Fatalf("the held card's resident must restore once the runtime is gone")
	}
}
