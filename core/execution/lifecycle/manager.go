package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// Decision is the arbiter's decision for one model on one card (INV-
// execution-5: start/stop/flip are owned by the arbiter's decisions, never by
// execution). A host-RAM-excluded model additionally requires a CONSUMED
// runtime grant — the arbiter's decision record (the D15 runtime.grant event,
// grants.go): the start matches and consumes one before the unit starts (INV-
// execution-6). JobID and LeaseID are the start's CLAIM of the grant identity
// it consumes (a claim alone is never authority — the record is); an
// on-demand resident load claims none and its entry/runtime pair identifies
// the record. Ordinary (non-excluded) residents keep the lease-based start
// path.
type Decision struct {
	// ModelKey is the opaque runtime key of the model (models.json id).
	ModelKey string
	// Card is the local card the backend runs on (its config id).
	Card string
	// JobID is the job the claimed grant admits ("" = no claimed job grant).
	JobID string
	// LeaseID is the lease the claimed grant identifies ("" = no claimed
	// lease grant).
	LeaseID string
}

// Proven reports whether the decision CLAIMS a grant identity (job id plus
// lease id). A claim is not authority: the runtime grant record is (grants.go)
// — this is the renewal-side identity check only.
func (d Decision) Proven() bool { return d.JobID != "" && d.LeaseID != "" }

// VRAMProbe measures the exact-card free VRAM in bytes (INV-execution-5's
// drain proof: the exact-card free-VRAM floor after stop). The production
// wiring supplies the deployment's measurement source; tests supply fakes.
type VRAMProbe interface {
	FreeBytes(ctx context.Context, card string) (int64, error)
}

// StartSpec is what one backend start serves (INV-execution-5): the model,
// its artifact path, the id its endpoint must advertise and the endpoint its
// unit serves (config.ManagedUnit — every local model names its unit, CO-14).
type StartSpec struct {
	// ModelKey is the opaque runtime key of the model (models.json id).
	ModelKey string
	// ModelPath is the model artifact path from models.json (a managed unit's
	// session identity, unitmanaged.go).
	ModelPath string
	// Advertised is the model id the readiness probe must see at the endpoint
	// (the unit's `advertised`); empty = any live, verified backend at the
	// endpoint passes (INV-execution-9).
	Advertised string
	// Endpoint is the unit's loopback endpoint.
	Endpoint *config.Endpoint
}

// ProbeFor builds the readiness probe for one backend endpoint (INV-
// execution-9). The production factory is HTTPProbes; tests replace it.
type ProbeFor func(spec StartSpec) Probe

// Options are the manager's construction seams. Every seam is required: a
// missing seam is a construction error, never a silent default (a nil
// HostExclusion would fail OPEN on the host-RAM fence).
type Options struct {
	// Exclusion is the configured host-RAM exclusion class (INV-execution-6).
	Exclusion HostExclusion
	// ProbeFor builds each backend's readiness probe (INV-execution-5/9).
	ProbeFor ProbeFor
	// VRAM measures the exact-card free VRAM for the drain proof
	// (INV-execution-5).
	VRAM VRAMProbe
	// StateOut receives the contract's model lifecycle state JSON on every
	// state change (starting|ready|stopped). Required: a state change is
	// never silently dropped.
	StateOut func(string)
	// UnitControl starts, stops and reads every local model's mg3-* unit
	// (INV-execution-5: a model never runs as a child of this process).
	// Required: production passes NewAppctlControl (the sanctioned sudo -n
	// mg3-appctl path), tests a fake. There is no default: a nil control
	// once meant the real helper, and a test binary that forgot its fake
	// stopped live an excluded runtime units (2026-11-13/14).
	UnitControl UnitControl
	// UnitTicketDir is where a managed unit's start ticket is published for its
	// root preflight (unitmanaged.go). Empty selects defaultUnitTicketDir.
	UnitTicketDir string
}

// Manager owns the model backends of one execution process — each a local
// model's mg3-* unit, started, adopted and stopped through UnitControl
// (INV-execution-5) — and the host-RAM exclusion process-safety fence (INV-
// execution-6). The host lock (the Manager's serial lock) serializes internal
// card-swap transactions and the exclusion holder's renewals; a swap's
// transient drain fence is never observable as host-RAM ownership (the
// resident claim moves only on a start or a positive drain proof).
type Manager struct {
	reg *config.Registry
	// units are the local models' unit run specs (config.ParseManagedUnits,
	// unitmanaged.go).
	units     map[string]*config.ManagedUnit
	ticketDir string
	excl      HostExclusion
	probeFor  ProbeFor
	vram      VRAMProbe
	stateOut  func(string)
	// unitControl is the resident-unit control seam (legacy mg3-*
	// residents — the flip's stop executor and the restore's start half).
	unitControl UnitControl

	// hostMu is the host lock (INV-execution-6). It serializes every backend
	// start/stop/swap transaction and the exclusion holder's renewals.
	hostMu sync.Mutex
	// hostResident is the model key of the live host-RAM-excluded backend
	// ("" = none). It is claimed at start and cleared only on a positive
	// drain proof that includes the host-RAM release.
	hostResident string

	// grants holds the arbiter's runtime decision records (the D15
	// runtime.grant events — grants.go): the start transaction consumes one
	// before starting a host-RAM-excluded resident (INV-execution-5/6).
	grants *grantTable

	mu       sync.Mutex
	backends map[string]*Backend

	// unitStopMu guards unitStops, the per-unit stop-coalescing state (INV- execution-24): the unit-stop path
	// actuates ONE unitControl.Stop per unit per stop-completion. A unit that
	// is already stopped (confirmed) or has a stop in flight is not appctl
	// stop-ed again by a later stop record for the same unit — but every record
	// still emits its own phase=stopped line (the arbiter/demand ledger is
	// unchanged). The first grant owns the stop; the later grants observe it.
	unitStopMu sync.Mutex
	unitStops  map[string]unitStopState

	// restartBound is the restart verb's drain wait's bound seam (tests
	// shorten it; the production default is restartDrainBound — the slot's
	// runtimeDrainBound, restart.go). Zero reads the default.
	restartBound time.Duration
}

// unitStopState is one unit's stop-coalescing state (INV-execution-24): inFlight
// is true while a unitControl.Stop for the unit is running; confirmed is true
// once a stop SUCCEEDED and stands until the unit is started again (the reset on
// start). A FAILED stop clears inFlight but does NOT set confirmed (the unit is
// not proven stopped — the next record may still stop it).
type unitStopState struct {
	inFlight  bool
	confirmed bool
}

// SeamRequiredError names a required Options seam NewManager was not given.
type SeamRequiredError struct{ Seam string }

func (e *SeamRequiredError) Error() string {
	return "lifecycle: Options." + e.Seam + " seam is required"
}

// NewManager builds the backend manager from the models.json bytes — their
// unit specs are read by config.ParseManagedUnits (INV-config-9, the one named
// reader) — the config registry (artifact paths, card VRAM floors) and the
// required seams. A unit spec that fails validation fails construction with
// the exact gap named.
func NewManager(modelsJSON []byte, reg *config.Registry, opts Options) (*Manager, error) {
	if reg == nil {
		return nil, fmt.Errorf("lifecycle: config registry is required")
	}
	for name, ok := range map[string]bool{
		"Exclusion":   opts.Exclusion != nil,
		"ProbeFor":    opts.ProbeFor != nil,
		"VRAM":        opts.VRAM != nil,
		"StateOut":    opts.StateOut != nil,
		"UnitControl": opts.UnitControl != nil,
	} {
		if !ok {
			return nil, &SeamRequiredError{Seam: name}
		}
	}
	units, err := config.ParseManagedUnits(modelsJSON)
	if err != nil {
		return nil, err
	}
	ticketDir := opts.UnitTicketDir
	if ticketDir == "" {
		ticketDir = defaultUnitTicketDir
	}
	return &Manager{
		reg:         reg,
		units:       units,
		ticketDir:   ticketDir,
		excl:        opts.Exclusion,
		probeFor:    opts.ProbeFor,
		vram:        opts.VRAM,
		stateOut:    opts.StateOut,
		unitControl: opts.UnitControl,
		grants:      newGrantTable(),
		backends:    map[string]*Backend{},
		unitStops:   map[string]unitStopState{},
	}, nil
}

// HostResident reports the model key of the live host-RAM-excluded backend
// ("" = none) — the host-RAM ownership claim (INV-execution-6).
func (m *Manager) HostResident() string {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	return m.hostResident
}

// ModelReadyWaitSecs is the registry fact behind the demand-start readiness
// ceiling: the model's declared ready_wait_secs
// (0 = none — the plane falls back to its own default).
func (m *Manager) ModelReadyWaitSecs(modelKey string) int {
	if model, ok := m.reg.Model(modelKey); ok {
		return model.ReadyWaitSecs()
	}
	return 0
}

// unitStopGate is the per-unit stop-coalescing gate (INV-execution-24). It
// reports whether the caller must actuate the unitControl.Stop for `unit`:
//
//   - a stop already IN FLIGHT for the unit: false (a later stop record for the
//     same unit observes the first grant's stop; it does not appctl stop again);
//   - the unit CONFIRMED stopped (a stop succeeded and stands until the unit is
//     started again): false (the unit is already stopped — no redundant
//     round-trip) — BUT the confirmation is re-proved against the unit's own
//     is-active answer first: a start that never went through the manager's
//     start paths (a raw `appctl restart`, or Restart=always after a crash)
//     never reaches unitStopReset, so the confirmation must not outlive the
//     unit's own liveness. An ACTIVE unit invalidates the confirmation and the
//     gate opens (the 2026-12-15 wedge: the arbiter's stop records logged
//     phase=stopped for 50+ minutes against a live unit). An ERRORED probe is
//     not evidence of death: the confirmation stands (fail closed; the next
//     record probes again);
//   - otherwise: true, and the unit's stop is marked in flight (the first grant
//     owns the stop).
//
// The caller that wins the gate MUST call unitStopFinished(unit, err) when its
// Stop returns: err == nil marks the unit confirmed (stopped, drain proven); a
// failed stop clears in flight WITHOUT confirming (the unit is not proven
// stopped — the next record may still stop it). Every stop record emits its own
// phase=stopped line regardless of the gate (the arbiter/demand ledger read is
// unchanged — the row's contract).
func (m *Manager) unitStopGate(ctx context.Context, unit string) bool {
	if unit == "" {
		return false
	}
	m.unitStopMu.Lock()
	defer m.unitStopMu.Unlock()
	st := m.unitStops[unit]
	if st.inFlight {
		return false
	}
	if st.confirmed {
		// The confirmation is a claim that the unit is stopped; the unit's own
		// is-active answer is the liveness of record (the same source
		// Backend.Alive reads). Re-prove it: an active unit came back through
		// a start no manager path saw, so the next record must actuate. An
		// unreadable answer is NOT evidence of death — the confirmation stands
		// (fail closed; the next record probes again). The probe is bounded
		// (unitAliveProbe) and runs under the gate mutex — every caller actuates
		// under the host lock, so this serializes with the start/stop
		// transactions, never against them.
		probeCtx, cancel := context.WithTimeout(ctx, unitAliveProbe)
		active, err := m.unitControl.IsActive(probeCtx, unit)
		cancel()
		switch {
		case err != nil:
			log.Printf("unit_stop_confirm_unreadable unit=%s (is-active err=%v; the confirmed stop stands, the next record probes again)", unit, err)
			return false
		case active:
			log.Printf("unit_stop_confirm_invalidated unit=%s (the unit reads ACTIVE: a start outside the manager's start paths brought it back; this record's stop actuates)", unit)
			st = unitStopState{} // the stale confirmation dies with the invalidation
		default:
			return false
		}
	}
	st.inFlight = true
	m.unitStops[unit] = st
	return true
}

// unitStopFinished ends one unit's in-flight stop: err == nil confirms the unit
// stopped (the stop stands until the unit is started again); a failed stop
// clears in flight WITHOUT confirming (the next record may still stop it).
func (m *Manager) unitStopFinished(unit string, err error) {
	if unit == "" {
		return
	}
	m.unitStopMu.Lock()
	defer m.unitStopMu.Unlock()
	st := m.unitStops[unit]
	st.inFlight = false
	st.confirmed = st.confirmed || err == nil
	m.unitStops[unit] = st
}

// unitStopReset clears one unit's stop-coalescing state on START (the confirmed
// stopped state must not outlive the start that brings the unit back): a unit
// started again is no longer "confirmed stopped", so the next stop record stops
// it again.
func (m *Manager) unitStopReset(unit string) {
	if unit == "" {
		return
	}
	m.unitStopMu.Lock()
	defer m.unitStopMu.Unlock()
	delete(m.unitStops, unit)
}

// Start brings up the model's unit for the arbiter's decision (INV-execution-5).
// The host lock serializes the whole start transaction (INV-execution-6).
// Refusals are typed and terminal until state changes: no unit
// (CodeNoLaunchSpec), no decision (CodeNoDecision), and the host-RAM fence
// (CodeHostRAMBusy).
func (m *Manager) Start(ctx context.Context, d Decision) (*Backend, error) {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	return m.startLocked(ctx, d)
}

// startLocked is Start's transaction body (the host lock is held).
func (m *Manager) startLocked(ctx context.Context, d Decision) (*Backend, error) {
	if d.ModelKey == "" || d.Card == "" {
		return nil, refuse(CodeNoDecision, "no arbiter decision: model key and card are required")
	}
	managed := m.units[d.ModelKey]
	if managed == nil {
		return nil, refuse(CodeNoLaunchSpec,
			"model %q names no unit in models.json: a model never runs as a child of mg3-execution", d.ModelKey)
	}
	m.reconcileUnitResident()
	// INV-execution-6: while a host-RAM-excluded resident is live, NO backend
	// may be started (a second excluded profile included — an excluded runtime profiles
	// share no live process). This is the process-safety fence that makes
	// co-residency structurally impossible even if a stale decision arrives;
	// it is not a second admission authority.
	if m.hostResident != "" {
		return nil, refuse(CodeHostRAMBusy,
			"host-RAM resident %q is live: co-residency is fenced (refusal is unproven host admission, not another borrower's)", m.hostResident)
	}
	excluded := m.excl.Excluded(d.ModelKey)
	var grant wire.RuntimeGrant
	if excluded {
		// Every card the runtime holds besides its own is empty before its
		// unit starts; a refused start leaves the grant unspent (heldcards.go).
		if err := m.heldCardsEmpty(ctx, d.ModelKey); err != nil {
			return nil, err
		}
		// INV-execution-6: a host-RAM-excluded resident's start CONSUMES the
		// arbiter's runtime grant (the decision record — grants.go) BEFORE
		// the unit starts. No record is the documented host_ram_busy refusal (host
		// admission unproven); a wrong-identity, wrong-kind or expired record
		// is refused by name (grant_mismatch / grant_expired), never guessed
		// at. The claim in d.JobID/d.LeaseID selects the record it consumes;
		// one grant admits one start (a flip's stop+start is one grant family).
		g, err := m.grants.take(d)
		if err != nil {
			return nil, err
		}
		grant = g
	}
	spec := StartSpec{ModelKey: d.ModelKey, Advertised: managed.Advertised, Endpoint: managed.Endpoint()}
	if err := m.drainManagedPeers(ctx, d); err != nil {
		return nil, err
	}
	if model, ok := m.reg.Model(d.ModelKey); ok {
		spec.ModelPath = model.Path()
	}
	// WARM ADOPT (the retired system's _resident_unit_active + warm adopt,
	// mg3's runtime plane): when the card's configured resident unit is
	// active and its endpoint already serves the DECIDED model, that running
	// backend is ADOPTED as the resident — never double-spawned onto the port
	// it already owns (the 2026-10-31 card-2 wedge: the warm unit served
	// card-b-q4 on 9092 while ensure kept spawning a second server onto the
	// same port and the readiness observation never concluded). A resident
	// unit serving a DIFFERENT model drains first (the one-resident
	// transaction), then the decided model starts.
	// THE RESIDENCY LAW (operator, 2026-10-31): MODELS STAY RESIDENT UNTIL A
	// SWITCH IS REQUIRED. The card's resident model runs as its own UNIT
	// (mg3's model: the unit outlives every plane restart), and this
	// manager ADOPTS that unit — the resident model's own `unit` IS the
	// identity (never a served-path string: the unit advertises its own
	// artifact path). A plane restart therefore costs ZERO reloads; only a
	// decision for a DIFFERENT model on the card drains the unit and loads the
	// switch target.
	if unit := m.residentUnitOf(d.Card); m.unitControl != nil && unit != "" {
		if d.ModelKey == m.residentModelOf(d.Card) {
			active, _ := m.unitControl.IsActive(ctx, unit)
			if !active {
				if err := m.proveResidentStartVRAM(ctx, d.Card, 0); err != nil {
					return nil, err
				}
				// The resident model's unit is its runner: start it.
				if err := m.unitControl.Start(ctx, unit); err != nil {
					return nil, err
				}
			}
			// The unit is the resident's runner again (started or warm-adopted):
			// clear its stop-coalescing state (INV-execution-24) so a
			// confirmed-stopped state does not outlive the start — the next stop
			// record stops it again.
			m.unitStopReset(unit)
			if excluded {
				m.hostResident = d.ModelKey
			}
			// The resident's own managed-unit spec rides the adopted backend
			// exactly as it rides a peer's (startManagedUnit, unitmanaged.go):
			// the request's model is rewritten to the unit's own advertised id
			// (withServedModel) and the session stamp uses its session field.
			// An adopted backend that kept managed nil was the 2026-11-28 P0:
			// a persona-named request (e.g. mg3-persona-p) reached the
			// resident's alias-only engine unrewritten and 404'd — the rewrite
			// is a no-op when managed is nil, so the adopt path was exempted
			// from the R8 withServedModel fix the managed path carries.
			b := &Backend{
				m:        m,
				ModelKey: d.ModelKey,
				card:     d.Card,
				spec:     spec,
				hostRAM:  excluded,
				unit:     unit,
				managed:  managed,
				born:     m.grants.received(),

				spawnedAt:  time.Now(),
				personaFor: m.personaForRuntime,
			}
			m.mu.Lock()
			m.backends[d.ModelKey] = b
			m.mu.Unlock()
			b.emit()
			return b, nil
		}
		// A SWITCH target: the resident unit must drain first (one resident
		// per card at a time — the swap transaction).
		if active, _ := m.unitControl.IsActive(ctx, unit); active {
			if err := m.unitControl.Stop(ctx, unit); err != nil {
				return nil, err
			}
			m.emitUnitState(m.residentModelOf(d.Card), PhaseStopped, true, "switch_to="+d.ModelKey)
		}
	}
	return m.startManagedUnit(ctx, d, spec, managed, excluded, grant)
}

// Stop stops the backend's unit and returns its positive drain proof (INV-
// execution-5): the sanctioned unit stop, confirmed by the unit's own
// is-active answer (UnitControl.Stop). A host-RAM-excluded runtime
// additionally proves its release — the exact-card free-VRAM floor met —
// before the proof may read positive (INV-execution-6). Stop is idempotent:
// a proven stop returns its recorded proof. reason names the decision behind
// the stop and rides the published state (State.Reason).
func (m *Manager) Stop(ctx context.Context, b *Backend, reason string) (DrainProof, error) {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	return m.stopLocked(ctx, b, reason)
}

// stopLocked is Stop's transaction body (the host lock is held).
func (m *Manager) stopLocked(ctx context.Context, b *Backend, reason string) (DrainProof, error) {
	if b == nil || b.m != m {
		return DrainProof{}, refuse(CodeNoDecision, "backend is not this manager's")
	}
	b.mu.Lock()
	done := b.drainProven
	proof0 := b.proof
	if !done {
		b.stopReason = reason
	}
	b.mu.Unlock()
	if done {
		return proof0, nil
	}
	if err := m.unitControl.Stop(ctx, b.unit); err != nil {
		return DrainProof{}, err
	}
	b.mu.Lock()
	hostRAM := b.hostRAM
	b.mu.Unlock()
	// An excluded runtime's claim clears only on a positive release: the
	// unit is gone (above) and the card's free-VRAM floor is met.
	if hostRAM {
		free, err := m.vram.FreeBytes(ctx, b.card)
		if floor := m.vramFloor(b.card); err != nil || free < floor {
			return DrainProof{}, refuse(CodeGateNotPositive,
				"unit %s stopped but the release of %q is unproven (free-VRAM floor %d bytes, read err=%v)", b.unit, b.ModelKey, floor, err)
		}
		// The cards it holds besides its own are released too (heldcards.go).
		for _, card := range m.heldCardsOf(b.ModelKey) {
			if err := m.heldFloorMet(ctx, b.ModelKey, card); err != nil {
				return DrainProof{}, err
			}
		}
	}
	b.mu.Lock()
	b.stopped = true
	b.ready = false
	b.proof = DrainProof{Proven: true, HostRAMReleased: hostRAM}
	b.drainProven = true
	b.mu.Unlock()
	if hostRAM && m.hostResident == b.ModelKey {
		m.hostResident = ""
	}
	b.emit()
	return DrainProof{Proven: true, HostRAMReleased: hostRAM}, nil
}

// vramFloor is the card's configured free-VRAM floor in bytes (INV-arbiter-6
// / INV-execution-5). An unknown card has no proven floor: -1 cannot satisfy
// the drain comparison, so unknown is never proven (fail closed).
func (m *Manager) vramFloor(card string) int64 {
	c, ok := m.reg.Card(card)
	if !ok {
		return -1
	}
	return int64(c.VRAMFloorMB()) * 1024 * 1024
}

// Swap runs one internal card-swap transaction under a single host-lock
// acquisition (INV-execution-6): the old backend drains and stops, the new
// one starts. The swap's transient drain fence is never observable as
// host-RAM ownership — the hostResident claim moves only on a start or a
// positive drain proof, both inside this transaction.
func (m *Manager) Swap(ctx context.Context, from *Backend, to Decision) (DrainProof, *Backend, error) {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	proof, err := m.stopLocked(ctx, from, "switch_to="+to.ModelKey)
	if err != nil {
		return proof, nil, err
	}
	b, err := m.startLocked(ctx, to)
	return proof, b, err
}

// RenewExclusion renews the host-RAM exclusion hold of the live resident
// (INV-execution-6: the host lock serializes the exclusion holder's
// renewals). A renewal by anyone but the resident, or without a proven grant,
// is refused as host_ram_busy — never attributed to another borrower.
func (m *Manager) RenewExclusion(modelKey string, d Decision) error {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	if m.hostResident == "" || m.hostResident != modelKey {
		return refuse(CodeHostRAMBusy,
			"host-RAM renewal for %q refused: the resident is %q (unproven host admission, not another borrower's)",
			modelKey, m.hostResident)
	}
	if !d.Proven() {
		return refuse(CodeHostRAMBusy,
			"host-RAM renewal for %q refused: host admission unproven (no live owner grant)", modelKey)
	}
	return nil
}

// Backend is one local model's running unit (INV-execution-5). It implements
// slot.ExecutionClient: the slot actor runs its jobs through the backend and
// consumes the drain proof at the job boundary.
type Backend struct {
	m        *Manager
	ModelKey string
	card     string
	spec     StartSpec
	// serving counts in-flight generation requests (Complete). The flip's
	// instructed stop REVALIDATES against it at actuation time (2026-10-30):
	// an instructed stop never kills live work — a stop minted while the card
	// was free must not land after the next job started (the live incident:
	// SIGTERM mid-generation killed the coder's turns every few minutes).
	serving atomic.Int32

	// unit is the backend's mg3-* unit: its liveness is the unit's own
	// is-active answer and its drain is the sanctioned unit stop.
	unit string
	// managed is the run spec of the backend's unit (a swappable peer started
	// through startManagedUnit, or the card's resident adopted on its
	// resident path — both ride the unit's own advertised id and session
	// field, the R8 rewrite and session stamp included; a backend that is
	// neither a managed unit nor an adopted resident keeps it nil).
	managed *config.ManagedUnit
	// personaFor resolves the canonical persona the job's resolved runtime
	// serves (the Model-Q4 KV spec Packet B's prefix-key read, withManagedSession).
	// The Manager owns the registry; a backend built without the seam reads no
	// persona (the default job-scoped mode stands).
	personaFor func(runtime string) (string, bool)

	mu             sync.Mutex
	hostRAM        bool
	ready          bool
	stopped        bool
	stopInProgress bool // under mu; excludes new completions during an instructed stop
	// stopGrantID is the GrantID of the arbiter stop record actuating RIGHT
	// NOW (set beside stopInProgress in actuateStop, cleared with it): the
	// interruption identity a completion racing the stop is attributed to
	// (beginCompletionID — the queue-fixes design note). Empty whenever no
	// stop is in flight: a terminal on a backend with no in-flight stop never
	// carries a stale grant.
	stopGrantID string
	drainProven bool
	proof       DrainProof
	// stopReason names the decision behind the stop (State.Reason).
	stopReason string

	// born is the number of runtime decisions the plane had received when
	// this backend was started (grantTable.seq): a stop record that arrived
	// before it was never about this backend (actuateStop).
	born uint64

	// Generation telemetry facts (INV-execution-13): the unit's start time,
	// the first positive readiness observation (together the observed model
	// load cost), and the count of generations it has served (0 = the next
	// generation is first after the load).
	spawnedAt time.Time
	readyAt   time.Time
	gens      int64
}

// Key is the runtime key the backend serves (models.json id — never a model
// name literal, INV-config-5).
func (b *Backend) Key() string { return b.ModelKey }

// personaForRuntime resolves the canonical persona whose binding names the
// runtime (the Model-Q4 KV spec Packet B's prefix-key read: the job's resolved
// runtime identity is the persona's resolved binding — the registry's own
// resolution, no new aliasing). A runtime no persona binds reads false: the
// default job-scoped mode stands.
func (m *Manager) personaForRuntime(runtime string) (string, bool) {
	if runtime == "" {
		return "", false
	}
	for _, name := range m.reg.PersonaNames() {
		if p, ok := m.reg.Persona(name); ok && p.Model() == runtime {
			return name, true
		}
	}
	return "", false
}

// Serving reports whether the backend is mid-generation (an in-flight
// Complete). A serving backend is never stopped by an instructed stop: the
// instruction was minted for a card state that no longer holds (the flip's
// requester retries and the stop re-mints at a real boundary).
func (b *Backend) Serving() bool { return b.serving.Load() > 0 }

// Stopped reports whether this backend has been stopped (its drain ran — the
// arbiter's flip decision or a shutdown). A stopped backend is never warm: a
// holder must materialize a fresh one instead of reusing it.
func (b *Backend) Stopped() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopped
}

// Card reports the local card the backend runs on (INV-execution-7).
func (b *Backend) Card() string { return b.card }

// Alive reports whether the backend's unit still runs — the honest liveness of
// a materialized backend: the unit's own is-active answer (the retired
// _resident_unit_active check). A stopped backend is never alive. A crashed
// unit is never warm (its endpoint is dark): the ensure path drops and
// rematerializes it (2026-10-30: every completion rode a bare Post error into
// a dark port because only an ORDERED stop read not-warm). An errored
// is-active answer is not evidence of life.
func (b *Backend) Alive() bool {
	b.mu.Lock()
	stopped := b.stopped
	unit := b.unit
	b.mu.Unlock()
	if stopped || unit == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), unitAliveProbe)
	defer cancel()
	active, err := b.m.unitControl.IsActive(ctx, unit)
	return err == nil && active
}

// unitAliveProbe bounds a backend's liveness check (its unit's is-active
// answer).
const unitAliveProbe = 5 * time.Second

// Readiness reports positive, verified readiness of the backend (a live,
// verified endpoint serving the advertised model when one is configured) —
// never "started", never a cached observation (INV-execution-5/9). It is the
// bool view of the typed observation (INV-execution-16's ObserveReadiness,
// the single probe/bookkeeping implementation): a positive probe moves
// starting -> ready; an OBSERVED failed probe of a ready backend records it
// as not ready again; a PENDING observation (the probe could not complete) is
// momentarily unobservable and records no absence (fail closed to not-ready
// on the bool view, never a fabricated flip). A backend credential refusal
// (the named class, auth.go) is additionally PUBLISHED through the state
// output (the state_error precedent in emit): the bool alone would answer
// busy forever with the mis-provisioned credential unattributed — a failed
// observation is never silently folded into "not ready".
func (b *Backend) Readiness(ctx context.Context) bool {
	return b.ObserveReadiness(ctx) == slot.ReadinessReady
}

// State renders the contract's model lifecycle state (INV-execution-5's
// wire shape). host_ram_admission is config-derived (INV-execution-6).
func (b *Backend) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := State{
		ModelKey:         b.ModelKey,
		Phase:            PhaseStarting,
		HostRAMAdmission: b.hostRAM,
		DrainProven:      b.drainProven,
	}
	switch {
	case b.stopped:
		st.Phase = PhaseStopped
		st.Reason = b.stopReason
	case b.ready:
		st.Phase = PhaseReady
		st.Ready = true
	}
	return st
}

// emit publishes the lifecycle state JSON. A serialization failure is
// published as an explicit error record (the actor's discipline): a failed
// observation is never a fake empty state.
func (b *Backend) emit() {
	if b.m.stateOut == nil {
		return // no state sink wired (emitUnitState's rule): nothing to publish
	}
	js, err := json.Marshal(b.State())
	if err != nil {
		js = []byte(`{"state_error":"lifecycle_state_serialize","model_key":` + strconv.Quote(b.ModelKey) +
			`,"error":` + strconv.Quote(err.Error()) + `}`)
	}
	b.m.stateOut(string(js))
}

// emitAuthFailure publishes one named backend authentication failure
// (backend_auth_failed — auth.go) as an explicit error record on the state
// output (the state_error precedent above). The record carries the class, the
// model key and the named detail; it never carries key content.
func (b *Backend) emitAuthFailure(a *AuthError) {
	js, err := json.Marshal(map[string]string{
		"probe_error": "backend_auth_failed",
		"model_key":   b.ModelKey,
		"error":       a.Error(),
	})
	if err != nil {
		js = []byte(`{"probe_error":"backend_auth_failed","model_key":` + strconv.Quote(b.ModelKey) +
			`,"error":` + strconv.Quote(a.Error()) + `}`)
	}
	b.m.stateOut(string(js))
}

// DrainProof is the positive drain proof of one backend stop (slot's
// DrainProof: INV-execution-5). See slot.DrainProof for the fields.
type DrainProof = slot.DrainProof

// compile-time check: the backend is the slot actor's client.
var _ slot.ExecutionClient = (*Backend)(nil)
