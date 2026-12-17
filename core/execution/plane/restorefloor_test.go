package plane

// The release-side restore re-proves the card's floor at the actuator (arbiter
// PLAN F2, CO-14): the arbiter proved it when it shipped the restore, up to one
// sweep earlier, and a borrower's process can keep its VRAM after its lease
// ends. Below the floor, or unreadable, nothing starts and the stop state says
// why.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
)

type floorVRAM struct {
	free int64
	err  error
}

func (v floorVRAM) FreeBytes(context.Context, string) (int64, error) { return v.free, v.err }

func restoreClient(t *testing.T, vram lifecycle.VRAMProbe) (*cardClient, *ccUnits, *[]string) {
	t.Helper()

	models := `{"models": {"model-coding": {"id": "model-coding",
      "path": "/var/lib/mg3/models/model-coding.gguf",
      "host_ram_bytes":1,"unit": {"name": "` + ccUnitName + `", "host": "127.0.0.1", "port": 59994, "advertised": "model-coding"}}}}`
	reg := wPRegistry(t, "http://127.0.0.1:59993", 300, func(files map[string]string) {
		files["models.json"] = strings.Replace(files["models.json"], `"model-coding": {"id":`,
			`"model-coding": {"host_ram_bytes":1, "unit": {"name": "`+ccUnitName+`", "host": "127.0.0.1", "port": 59994, "advertised": "model-coding"}, "id":`, 1)
		files["cards.json"] = strings.Replace(files["cards.json"], `"vram_floor_mb": 30000`,
			`"vram_floor_mb": 30000, "resident_start_vram_mb": 32000`, 1)
	})
	sp := newCCUnits()
	states := &[]string{}
	mgr, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion:   lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:    func(lifecycle.StartSpec) lifecycle.Probe { return ccProbe{} },
		VRAM:        vram,
		StateOut:    func(s string) { *states = append(*states, s) },
		UnitControl: sp,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	card := "GPU-11111111-2222-3333-4444-555555555555"
	return &cardClient{entry: card, card: card, key: "model-coding", mgr: mgr}, sp, states
}

func TestARestoreBelowTheCardsFloorStartsNothing(t *testing.T) {
	t.Parallel()
	for name, vram := range map[string]floorVRAM{
		"below the floor": {free: 1 << 20},
		"unreadable":      {err: errors.New("nvidia-smi: no answer")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cc, sp, states := restoreClient(t, vram)
			cc.Restore(context.Background())
			if sp.count() != 0 {
				t.Fatalf("a restore with the floor unproven started the resident %d time(s)", sp.count())
			}
			if len(*states) != 1 || !strings.Contains((*states)[0], `"reason":"`+lifecycle.RestoreFloorUnproven+`"`) ||
				!strings.Contains((*states)[0], `"phase":"stopped"`) {
				t.Fatalf("states = %v, want one stopped state naming %s", *states, lifecycle.RestoreFloorUnproven)
			}
		})
	}
}

func TestARestoreWithTheFloorProvenStartsTheResident(t *testing.T) {
	t.Parallel()
	cc, sp, _ := restoreClient(t, floorVRAM{free: 1 << 40})
	cc.Restore(context.Background())
	if sp.count() != 1 {
		t.Fatalf("a restore with the floor proven started the resident %d time(s), want 1", sp.count())
	}
}

func TestResidentWaitsForLaunchHeadroomAfterTheBorrower(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"release restore", "queued demand"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			vram := &floorVRAM{free: 31000 << 20}
			cc, units, _ := restoreClient(t, vram)
			start := func() {
				if path == "release restore" {
					cc.Restore(ctx)
				} else {
					_, _ = cc.mgr.Start(ctx, lifecycle.Decision{Card: cc.card, ModelKey: cc.key})
				}
			}
			start()
			if units.count() != 0 {
				t.Fatal("resident started with the borrower's remaining VRAM still allocated")
			}
			vram.free = 32000 << 20
			start()
			if units.count() != 1 {
				t.Fatal("resident did not start once launch headroom was available")
			}
			vram.free = 0
			start()
			if units.count() != 1 {
				t.Fatal("warm resident was started again")
			}
		})
	}
}
