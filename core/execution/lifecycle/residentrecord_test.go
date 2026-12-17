package lifecycle

// The one model record (CO-14, 2026-11-12): the resident model names its own
// unit in models.json and the card names only its resident model. The
// resident's unit is then also a managed unit, but never a swappable peer: a
// stop naming the resident still stops whatever runtime the card has loaded,
// each unit once.

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

const (
	recordCard     = "GPU-66666666-7777-8888-9999-000000000000"
	recordResident = "mg3-llm-model-medium-27b.service"
	recordPeer     = "mg3-llm-model-o-card-2.service"
)

// recordManager builds a manager over the deployed record shape: resident and
// peer each carry a `unit`, the card carries no resident_unit.
func recordManager(t *testing.T, uc UnitControl) *Manager {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {
			"model-chat": {"id": "model-chat", "path": "/var/lib/mg3/models/chat.gguf",
			 "quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000,
			 "host_ram_bytes":1,"unit": {"name": "` + recordResident + `", "host": "127.0.0.1", "port": 59997,
			          "advertised": "/var/lib/mg3/models/chat.gguf"}},
			"chat.peer": {"id": "chat.peer", "path": "/var/lib/mg3/models/peer.gguf",
			 "quantization": "Q4_K_M", "context": 65536, "kv_type": "Q8_K", "size_bytes": 1000000,
			 "host_ram_bytes":1,"unit": {"name": "` + recordPeer + `", "host": "127.0.0.1", "port": 59998,
			          "advertised": "/var/lib/mg3/models/peer.gguf"}}}}`,
		"cards.json": `{"cards": [
			{"uuid": "` + recordCard + `", "bdf": "00000000:72:00.0",
			 "vram_floor_mb": 19000, "resident_lane": "model-chat",
			 "resident_model_key": "model-chat", "swappable_model_keys": ["chat.peer"]}]}`,
		"personas.json": `{"personas": [
			{"persona": "model-chat", "capabilities": ["llm.chat"],
			 "model": "model-chat", "card_chain": ["` + recordCard + `"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	c, _ := reg.Card(recordCard)
	if c.ResidentUnit() != recordResident {
		t.Fatalf("the card's resident unit = %q, want its resident model's unit %q", c.ResidentUnit(), recordResident)
	}
	m, err := NewManager([]byte(files["models.json"]), reg, Options{
		Exclusion:   RegistryExclusion{Reg: reg},
		ProbeFor:    func(StartSpec) Probe { return ccProbeStub{} },
		VRAM:        ccVRAMStub{},
		StateOut:    func(string) {},
		UnitControl: uc,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m
}

func stopGrant() wire.RuntimeGrant {
	return wire.RuntimeGrant{
		Entry: recordCard, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-abcdef012345", JobID: "video-1",
		ExpiresAt: float64(time.Now().Add(60 * time.Second).Unix()),
	}
}

func (f *fakeUnitControl) stopped(unit string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.stops {
		if u == unit {
			return true
		}
	}
	return false
}

// A flip's stop names the card's resident while a peer may be the loaded
// runtime: it takes the resident path, which frees the card of the peer too.
func TestAStopNamingTheResidentAlsoStopsTheLoadedPeer(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{recordPeer: true}}
	m := recordManager(t, uc)
	m.RecordGrant(stopGrant())
	waitForUnit(t, func() bool { return uc.stopped(recordPeer) && uc.stopped(recordResident) })
}

// The resident's unit is not one of its own card's peers: the resident stop
// stops the loaded peer, then the resident, each once.
func TestTheResidentUnitIsNotItsCardsPeer(t *testing.T) {
	t.Parallel()
	uc := &fakeUnitControl{active: map[string]bool{recordPeer: true, recordResident: true}}
	m := recordManager(t, uc)
	m.stopUnitResident(stopGrant())
	if want := []string{recordPeer, recordResident}; !reflect.DeepEqual(uc.stops, want) {
		t.Fatalf("stops = %v, want the loaded peer then the resident, each once: %v", uc.stops, want)
	}
}
