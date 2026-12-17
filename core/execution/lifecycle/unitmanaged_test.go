package lifecycle

// unitmanaged_test.go: a managed-unit runtime's start, stop and request shape.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

const (
	umCard     = "GPU-66666666-7777-8888-9999-000000000000"
	umPeer     = "peer.unit"
	umPeerUnit = "mg3-llm-peer.service"
	umResident = "resident.q"
	umResUnit  = "mg3-llm-res.service"
)

type umVRAM struct {
	free int64
	err  error
}

func (v *umVRAM) FreeBytes(context.Context, string) (int64, error) { return v.free, v.err }

// ticketReadingUnits reads the ticket during Start, as the preflight does.
type ticketReadingUnits struct {
	*fakeUnitControl
	dir    string
	ticket *UnitTicket
}

func (u *ticketReadingUnits) Start(ctx context.Context, unit string) error {
	if raw, err := os.ReadFile(unitTicketPath(u.dir, unit)); err == nil {
		var t UnitTicket
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		u.ticket = &t
	}
	return u.fakeUnitControl.Start(ctx, unit)
}

func newUnitManager(t *testing.T) (*Manager, *ticketReadingUnits, *umVRAM) {
	t.Helper()
	m, units, vram := newUnitManagerWithPersonas(t, "")
	return m, units, vram
}

// newUnitManagerWithPersonas is newUnitManager with the persona table carried
// verbatim (the default table when extra is "") — the Model-Q4 KV spec Packet B's
// prefix-key cases need personas that declare persona_cache.
func newUnitManagerWithPersonas(t *testing.T, personas string) (*Manager, *ticketReadingUnits, *umVRAM) {
	t.Helper()
	return newUnitManagerWithModels(t, "", personas)
}

// newUnitManagerWithModels is newUnitManager with the models and personas
// tables carried verbatim (each the default table when its argument is "").
func newUnitManagerWithModels(t *testing.T, models, personas string) (*Manager, *ticketReadingUnits, *umVRAM) {
	t.Helper()
	dir := t.TempDir()
	if models == "" {
		models = `{"models":{
	 "` + umResident + `":{"path":"/m/r.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,
	   "host_ram_bytes":1,"unit":{"name":"` + umResUnit + `","host":"127.0.0.1","port":19999,"advertised":"srv-res"}},
	 "` + umPeer + `":{"path":"/m/p.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,
	   "host_ram_exclusion":true,
	   "host_ram_bytes":1,"unit":{"name":"` + umPeerUnit + `","host":"127.0.0.1","port":19092,"advertised":"srv-peer","session_field":"mg3_session"}}}}`
	}
	cards := `{"cards":[{"uuid":"` + umCard + `","bdf":"00000000:72:00.0","vram_floor_mb":100,
	  "resident_lane":"` + umResident + `","resident_model_key":"` + umResident + `",
	  "swappable_model_keys":["` + umPeer + `"],"flip_hold_secs":60,"heartbeat_timeout_secs":180,"refusal_fresh_secs":120,
	  "min_ttl_secs":30,"max_ttl_secs":7200}]}`
	if personas == "" {
		personas = `{"personas":[{"persona":"p","capabilities":["llm.chat"],"model":"` + umPeer + `","card_chain":["` + umCard + `"],"default_priority":3}]}`
	}
	for name, body := range map[string]string{"models.json": models, "cards.json": cards, "personas.json": personas} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	ticketDir := filepath.Join(dir, "tickets")
	units := &ticketReadingUnits{fakeUnitControl: &fakeUnitControl{active: map[string]bool{}}, dir: ticketDir}
	vram := &umVRAM{free: 1 << 40}
	m, err := NewManager([]byte(models), reg, Options{
		Exclusion:     RegistryExclusion{Reg: reg},
		ProbeFor:      HTTPProbes,
		VRAM:          vram,
		StateOut:      func(string) {},
		UnitControl:   units,
		UnitTicketDir: ticketDir,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m, units, vram
}

func umGrant() wire.RuntimeGrant {
	return wire.RuntimeGrant{Entry: umCard, Runtime: umPeer, Decision: wire.RuntimeDecisionSwitch,
		GrantID: "g-1", JobID: "job-1", StoppedUnits: []string{umResident},
		ExpiresAt: float64(time.Now().Add(time.Minute).Unix())}
}

func TestManagedUnitStartWithoutAGrantStartsNothing(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	_, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard})
	if !IsRefusalCode(err, CodeHostRAMBusy) {
		t.Fatalf("err = %v, want %s", err, CodeHostRAMBusy)
	}
	if len(units.starts) != 0 {
		t.Fatalf("started %v without a grant", units.starts)
	}
}

func TestManagedUnitStartConsumesTheGrantAndPublishesItsTicket(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	units.active[umResUnit] = true
	m.RecordGrant(umGrant())

	b, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(units.stops) != 1 || units.stops[0] != umResUnit {
		t.Fatalf("stops = %v, want the resident drained first", units.stops)
	}
	if len(units.starts) != 1 || units.starts[0] != umPeerUnit {
		t.Fatalf("starts = %v, want the peer's unit", units.starts)
	}
	if units.ticket == nil || units.ticket.GrantID != "g-1" || units.ticket.Runtime != umPeer || units.ticket.Schema != UnitTicketSchema {
		t.Fatalf("ticket at start = %+v", units.ticket)
	}
	if _, err := os.Stat(unitTicketPath(units.dir, umPeerUnit)); !os.IsNotExist(err) {
		t.Fatalf("the ticket must not outlive its start: %v", err)
	}
	if m.HostResident() != umPeer || !b.Alive() {
		t.Fatalf("host resident = %q alive = %v", m.HostResident(), b.Alive())
	}
	if len(m.PendingGrants()) != 0 {
		t.Fatalf("one grant admits one start, still pending: %v", m.PendingGrants())
	}
}

func TestManagedUnitReleaseIsProvenOnlyWhenTheVRAMFloorIsMet(t *testing.T) {
	t.Parallel()
	m, _, vram := newUnitManager(t)
	m.RecordGrant(umGrant())
	b, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard})
	if err != nil {
		t.Fatal(err)
	}
	vram.free = 0
	if _, err := m.Stop(context.Background(), b, "t"); !IsRefusalCode(err, CodeGateNotPositive) {
		t.Fatalf("err = %v, want the unproven release named", err)
	}
	if m.HostResident() != umPeer {
		t.Fatalf("the host-RAM claim must survive an unproven release, got %q", m.HostResident())
	}
	vram.free = 1 << 40
	proof, err := m.Stop(context.Background(), b, "t")
	if err != nil || !proof.Proven || !proof.HostRAMReleased {
		t.Fatalf("proof = %+v err = %v", proof, err)
	}
	if m.HostResident() != "" {
		t.Fatalf("claim = %q, want cleared", m.HostResident())
	}
}

func TestAUnitThatDiedClearsItsClaimAtTheNextStart(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	m.RecordGrant(umGrant())
	if _, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard}); err != nil {
		t.Fatal(err)
	}
	units.active[umPeerUnit] = false // died on its own
	g := umGrant()
	g.GrantID = "g-2"
	m.RecordGrant(g)
	if _, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard}); err != nil {
		t.Fatalf("a dead unit's claim blocked the next start: %v", err)
	}
}

func TestStartingTheResidentDrainsAPeerThatOutlivedThePlane(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	units.active[umPeerUnit] = true // no Backend record: a restarted plane
	if _, err := m.Start(context.Background(), Decision{ModelKey: umResident, Card: umCard}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(units.stops) == 0 || units.stops[0] != umPeerUnit {
		t.Fatalf("stops = %v, want the orphaned peer drained", units.stops)
	}
	if !m.ResidentUnitActive(context.Background(), umCard) {
		t.Fatal("the resident's unit must read present")
	}
}

func TestManagedSessionIdentityIsStableAndScoped(t *testing.T) {
	t.Parallel()
	m, _, _ := newUnitManager(t)
	m.RecordGrant(umGrant())
	b, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard})
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(id slot.RunIdentity, job string) string {
		out := b.withManagedSession(slot.WithRunIdentity(context.Background(), id), job, json.RawMessage(`{"model":"x"}`))
		var obj struct {
			Model   string `json:"model"`
			Session string `json:"mg3_session"`
		}
		if err := json.Unmarshal(out, &obj); err != nil || obj.Model != "x" {
			t.Fatalf("stamped body %s: %v", out, err)
		}
		return obj.Session
	}
	key := stamp(slot.RunIdentity{Subject: "a", Session: "s"}, "job-1")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(key) {
		t.Fatalf("identity %q breaks the runtime's grammar", key)
	}
	if got := stamp(slot.RunIdentity{Subject: "a", Session: "s"}, "job-2"); got != key {
		t.Fatal("two jobs of one session must share the identity")
	}
	if stamp(slot.RunIdentity{Subject: "b", Session: "s"}, "job-1") == key {
		t.Fatal("another subject must never share the identity")
	}
	if stamp(slot.RunIdentity{Subject: "a"}, "job-1") == stamp(slot.RunIdentity{Subject: "a"}, "job-2") {
		t.Fatal("a job with no session is its own session")
	}
	if got := string(b.withManagedSession(context.Background(), "j", json.RawMessage(`[1]`))); got != `[1]` {
		t.Fatalf("a non-object body must pass through, got %s", got)
	}
}

// TestManagedSessionIdentityPrefixModeIsStableScopedAndDefaultUntouched: the
// Model-Q4 KV spec Packet B's four cases at the managed boundary —
//  1. two sessionless jobs of the SAME configured persona + SAME caller share
//     the SAME stamped key (and differ from what job-scoped stamping would
//     produce);
//  2. a different persona (same caller, sessionless) → a different key;
//  3. a different caller (same persona, sessionless) → a different key;
//  4. the default-mode (persona_cache absent) job → the jobID-derived key
//     exactly as today — byte-identity with the pre-change behavior, the
//     no-drift proof.
//
// A caller carrying an explicit session is never touched (case 4's second
// half): the prefix branch runs only on the empty-session path.
func TestManagedSessionIdentityPrefixModeIsStableScopedAndDefaultUntouched(t *testing.T) {
	t.Parallel()
	// The manager fixture is rebuilt with a second model key (peer2) that
	// binds the SAME artifact path as umPeer: both persona bindings resolve to
	// the same managed backend, so the prefix key's persona term is the only
	// thing case 2 changes. pB binds peer2 — a different persona through a
	// different binding — case 2's distinction is real, not two aliases of one
	// binding.
	m, _, _ := newUnitManagerWithModels(t, `{"models":{
	 "` + umResident + `":{"path":"/m/r.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,
	   "host_ram_bytes":1,"unit":{"name":"` + umResUnit + `","host":"127.0.0.1","port":19999,"advertised":"srv-res"}},
	 "` + umPeer + `":{"path":"/m/p.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,
	   "host_ram_exclusion":true,
	   "host_ram_bytes":1,"unit":{"name":"` + umPeerUnit + `","host":"127.0.0.1","port":19092,"advertised":"srv-peer","session_field":"mg3_session"}},
	 "peer2":{"path":"/m/p.gguf","quantization":"Q","context":100,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1,
	   "host_ram_exclusion":true,
	   "host_ram_bytes":1,"unit":{"name":"mg3-llm-peer2.service","host":"127.0.0.1","port":19093,"advertised":"srv-peer","session_field":"mg3_session"}}}}`,
		`{"personas":[
	  {"persona":"pA","capabilities":["llm.chat"],"model":"` + umPeer + `","card_chain":["` + umCard + `"],"default_priority":3,"persona_cache":"persona_prefix"},
	  {"persona":"pB","capabilities":["llm.chat"],"model":"peer2","card_chain":["` + umCard + `"],"default_priority":3,"persona_cache":"persona_prefix"},
	  {"persona":"pPlain","capabilities":["llm.chat"],"model":"` + umPeer + `","card_chain":["` + umCard + `"],"default_priority":3}]}`)
	m.RecordGrant(umGrant())
	b, err := m.Start(context.Background(), Decision{ModelKey: umPeer, Card: umCard})
	if err != nil {
		t.Fatal(err)
	}
	// stampWith stamps with the runtime identity's Runtime as the persona
	// resolution key (the admission resolves the persona binding to its model
	// — the registry's own resolution, no new aliasing here).
	stampWith := func(id slot.RunIdentity, job string) string {
		out := b.withManagedSession(slot.WithRunIdentity(context.Background(), id), job, json.RawMessage(`{"model":"x"}`))
		var obj struct {
			Model   string `json:"model"`
			Session string `json:"mg3_session"`
		}
		if err := json.Unmarshal(out, &obj); err != nil || obj.Model != "x" {
			t.Fatalf("stamped body %s: %v", out, err)
		}
		return obj.Session
	}
	idA := slot.RunIdentity{Subject: "a", Runtime: umPeer}
	idB := slot.RunIdentity{Subject: "b", Runtime: umPeer}
	keyA1 := stampWith(idA, "job-1")
	keyA2 := stampWith(idA, "job-2")
	if keyA1 == "" || keyA1 != keyA2 {
		t.Fatal("two sessionless jobs of one persona+caller must share the prefix key")
	}
	// The prefix key is NOT the job-scoped key the default mode would mint:
	// the namespace is distinct by the tuple's shape (the spec's "distinct
	// namespace" — a caller with an explicit session never derives it).
	if keyA1 == stampWith(slot.RunIdentity{Subject: "a"}, "job-1") {
		t.Fatal("the prefix key must differ from the job-scoped stamp (distinct namespace)")
	}
	// Case 2: a different persona (pB, bound to peer2) → a different key.
	if stampWith(slot.RunIdentity{Subject: "a", Runtime: "peer2"}, "job-1") == keyA1 {
		t.Fatal("another persona must never share the prefix key")
	}
	// Case 3: a different caller → a different key.
	if stampWith(idB, "job-1") == keyA1 {
		t.Fatal("another caller must never share the prefix key")
	}
	// Case 4: the default-mode persona (field absent) → the jobID-derived key
	// exactly as today. Its runtime is umPeer; the persona pPlain declares no
	// persona_cache, so CacheMode() reads "job" and the old path runs.
	defaultKey := stampWith(slot.RunIdentity{Subject: "a"}, "job-9")
	jobKey := stampWith(slot.RunIdentity{Subject: "a", Session: ""}, "job-9")
	if defaultKey != jobKey {
		t.Fatal("default mode must stamp the jobID-derived key exactly as before")
	}
	if defaultKey == keyA1 {
		t.Fatal("default-mode and prefix-mode keys must differ")
	}
	// An explicit caller session is NEVER touched even on a prefix persona.
	explicit := stampWith(slot.RunIdentity{Subject: "a", Session: "s1", Runtime: umPeer}, "job-1")
	if explicit == keyA1 || explicit == "" {
		t.Fatal("an explicit session must keep its own identity")
	}
	if stampWith(slot.RunIdentity{Subject: "a", Session: "s1", Runtime: umPeer}, "job-2") != explicit {
		t.Fatal("an explicit session's identity must stay stable across jobs")
	}
}

func TestAwaitGrantRidesOutTheStreamRace(t *testing.T) {
	t.Parallel()
	m, _, _ := newUnitManager(t)
	done := make(chan struct{})
	go func() {
		m.AwaitGrant(context.Background(), umCard, umPeer)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("AwaitGrant returned before any record arrived")
	case <-time.After(20 * time.Millisecond):
	}
	m.RecordGrant(umGrant())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the record's arrival did not wake the wait")
	}
}

func TestAwaitGrantIsBoundedAndSkipsOrdinaryRuntimes(t *testing.T) {
	t.Parallel()
	m, _, _ := newUnitManager(t)
	m.AwaitGrant(context.Background(), umCard, umResident) // would hang if it waited
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	m.AwaitGrant(ctx, umCard, umPeer)
	if ctx.Err() == nil {
		t.Fatal("the wait must end with its context, not before")
	}
}

func TestDrainOrphanUnitsStopsWhatABootFinds(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	units.active[umPeerUnit] = true
	units.active[umResUnit] = true // the card's resident is not an orphan
	m.DrainOrphanUnits(context.Background())
	if len(units.stops) != 1 || units.stops[0] != umPeerUnit {
		t.Fatalf("stops = %v, want only the managed peer", units.stops)
	}
}

func TestAStopNamingAManagedPeerWithNoRecordStopsOnlyThatUnit(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	units.active[umPeerUnit] = true
	units.active[umResUnit] = true
	m.RecordGrant(wire.RuntimeGrant{Entry: umCard, Runtime: umPeer, Decision: wire.RuntimeDecisionStop,
		GrantID: "g-stop", ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if active, _ := units.IsActive(context.Background(), umPeerUnit); !active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the orphan was not stopped")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if active, _ := units.IsActive(context.Background(), umResUnit); !active {
		t.Fatal("the resident must keep running")
	}
}

// noneExcluded is an exclusion class with no members: every managed unit is an
// ordinary model unit.
type noneExcluded struct{}

func (noneExcluded) Excluded(string) bool { return false }

func TestDrainOrphanUnitsLeavesAnOrdinaryModelUnitServing(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	m.excl = noneExcluded{}
	units.active[umPeerUnit] = true
	m.DrainOrphanUnits(context.Background())
	if len(units.stops) != 0 {
		t.Fatalf("stops = %v, want none: a model unit keeps serving through a plane restart", units.stops)
	}
}

func TestAModelWithNoUnitIsRefusedNeverSpawned(t *testing.T) {
	t.Parallel()
	m, units, _ := newUnitManager(t)
	_, err := m.Start(context.Background(), Decision{ModelKey: "no-unit", Card: umCard})
	if len(units.starts) != 0 {
		t.Fatalf("starts = %v, want none for a model with no unit", units.starts)
	}
	var r *Refusal
	if !errors.As(err, &r) || r.Code != CodeNoLaunchSpec || !strings.Contains(r.Error(), "no-unit") {
		t.Fatalf("err = %v, want the named %s refusal", err, CodeNoLaunchSpec)
	}
}
