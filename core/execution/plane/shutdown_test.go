package plane

// What a plane shutdown leaves loaded (lifecycle.Manager.OutlivesPlane): every
// model is its own unit and outlives this process (operator 2026-11-03), so the
// resident and an ordinary swappable peer keep serving for the next plane to
// adopt; a host-RAM-excluded runtime is drained while this process's lease still
// holds the host lock, because no lease survives the restart. 2026-11-12: every
// deploy's shutdown stopped both cards' residents and they cold-loaded again.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/wire"
)

const shutCard = "GPU-SHUT"

func shutUnit(key string) string { return "mg3-llm-" + key + ".service" }

func shutModel(key string, port int, excluded bool) string {
	return `"` + key + `": {"id": "` + key + `", "path": "/m/` + key + `.gguf", "quantization": "Q", "context": 100,
      "kv_type": "K", "size_bytes": 1, "host_ram_exclusion": ` + strconv.FormatBool(excluded) + `,
      "host_ram_bytes":1,"unit": {"name": "` + shutUnit(key) + `", "host": "127.0.0.1", "port": ` + strconv.Itoa(port) + `, "advertised": "` + key + `"}}`
}

// shutClient is the card's entry over a real Manager: resident res.q, an ordinary
// peer peer.q and a host-RAM-excluded peer peer.x, each its own unit.
func shutClient(t *testing.T) (*cardClient, *lifecycle.Manager, *ccUnits) {
	t.Helper()
	dir := t.TempDir()
	models := `{"models": {` + shutModel("res.q", 59101, false) + `,` + shutModel("peer.q", 59102, false) +
		`,` + shutModel("peer.x", 59103, true) + `}}`
	cards := `{"cards": [{"id": "` + shutCard + `", "uuid": "GPU-SHUT-0000", "bdf": "00000000:01:00.0",
     "vram_floor_mb": 64, "resident_lane": "res.q", "resident_model_key": "res.q",
     "swappable_model_keys": ["peer.q", "peer.x"]}]}`
	personas := `{"personas": [{"persona": "p", "capabilities": ["llm.chat"], "model": "res.q",
     "card_chain": ["` + shutCard + `"], "default_priority": 3}]}`
	for name, body := range map[string]string{"models.json": models, "cards.json": cards, "personas.json": personas} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	units := newCCUnits()
	mgr, err := lifecycle.NewManager([]byte(models), reg, lifecycle.Options{
		Exclusion:     lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:      func(lifecycle.StartSpec) lifecycle.Probe { return ccProbe{} },
		VRAM:          ccVRAM{},
		StateOut:      func(string) {},
		UnitControl:   units,
		UnitTicketDir: filepath.Join(t.TempDir(), "tickets"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	serve := map[string]bool{"res.q": true, "peer.q": true, "peer.x": true}
	return &cardClient{entry: shutCard, card: shutCard, key: "res.q", serve: serve, target: "res.q", mgr: mgr}, mgr, units
}

func TestShutdownLeavesOnlyAnExcludedRuntimeUnloaded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		runtime  string
		outlives bool
	}{
		{"res.q", true},   // the resident: the next plane adopts it
		{"peer.q", true},  // an ordinary peer: it serves through the restart
		{"peer.x", false}, // host-RAM-excluded: its host lock dies with this process
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			t.Parallel()
			cc, mgr, units := shutClient(t)
			ctx := context.Background()
			if !tc.outlives {
				mgr.RecordGrant(wire.RuntimeGrant{GrantID: "g-" + tc.runtime, Entry: shutCard, Runtime: tc.runtime,
					Decision: wire.RuntimeDecisionStart, ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
			}
			cc.mu.Lock()
			cc.target = tc.runtime
			cc.mu.Unlock()
			if cc.ensure(ctx) == nil {
				t.Fatalf("ensure %s: %s", tc.runtime, cc.refusalText())
			}
			if err := cc.shutdown(ctx); err != nil {
				t.Fatalf("shutdown: %v", err)
			}
			active, _ := units.IsActive(ctx, shutUnit(tc.runtime))
			if tc.outlives && (units.stopCount() != 0 || !active) {
				t.Fatalf("shutdown stopped %d unit(s), %s active=%v: a model unit outlives the plane",
					units.stopCount(), tc.runtime, active)
			}
			if !tc.outlives && (units.stopCount() != 1 || active || mgr.HostResident() != "") {
				t.Fatalf("shutdown stopped %d unit(s), %s active=%v, host resident %q: an excluded runtime is drained",
					units.stopCount(), tc.runtime, active, mgr.HostResident())
			}
			if cc.live() {
				t.Fatal("the backend record outlived the plane that held it")
			}
		})
	}
}
