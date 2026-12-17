package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// Managed-unit runtimes (docs/contracts/excluded_runtime.md): a swappable peer whose only
// runner is a sandboxed mg3-* unit. It is started and stopped through the
// sanctioned UnitControl seam under the same grant and host-RAM rules as a
// child, and the unit outlives this process, so a restart reconciles against
// the unit's own answer instead of assuming nothing is loaded.

// defaultUnitTicketDir sits under the execution unit's own RuntimeDirectory.
const defaultUnitTicketDir = "/run/mg3/unit-admission"

// UnitTicketSchema names the ticket shape (shared/spec/system-unit-admission-ticket.json).
const UnitTicketSchema = "mg3-unit-admission/v1"

// UnitTicket is the start authority a unit's root preflight verifies: the
// arbiter's consumed grant, published for exactly the start that consumed it. A
// unit started any other way finds no ticket and refuses to load.
type UnitTicket struct {
	Schema    string  `json:"schema"`
	Unit      string  `json:"unit"`
	Runtime   string  `json:"runtime"`
	Entry     string  `json:"entry"`
	GrantID   string  `json:"grant_id"`
	JobID     string  `json:"job_id,omitempty"`
	ExpiresAt float64 `json:"expires_at"`
	// HostRAMBytes is the host RAM the arbiter admitted this start against
	// (INV-arbiter-13, RuntimeGrant.HostRAMBytes); absent when none was.
	HostRAMBytes int64 `json:"host_ram_bytes,omitempty"`
}

func unitTicketPath(dir, unit string) string { return filepath.Join(dir, unit+".json") }

// writeUnitTicket publishes one ticket atomically, group-readable only.
func writeUnitTicket(dir string, t UnitTicket) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ticket-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), unitTicketPath(dir, t.Unit))
}

// startManagedUnit is the start transaction's unit half: the ticket first, the
// sanctioned start, then the host-RAM claim and the adopted backend record.
// "Started" is never readiness: the probe at the unit's endpoint answers that.
func (m *Manager) startManagedUnit(ctx context.Context, d Decision, spec StartSpec, u *config.ManagedUnit, excluded bool, g wire.RuntimeGrant) (*Backend, error) {
	if excluded {
		t := UnitTicket{Schema: UnitTicketSchema, Unit: u.Name, Runtime: d.ModelKey, Entry: d.Card,
			GrantID: g.GrantID, JobID: g.JobID, ExpiresAt: g.ExpiresAt, HostRAMBytes: g.HostRAMBytes}
		if err := writeUnitTicket(m.ticketDir, t); err != nil {
			return nil, refuse(CodeGateNotPositive, "unit %s start ticket not published: %v", u.Name, err)
		}
		// One grant admits one start: the preflight has read it by the time
		// the start returns.
		defer os.Remove(unitTicketPath(m.ticketDir, u.Name))
	}
	if err := m.unitControl.Start(ctx, u.Name); err != nil {
		return nil, err
	}
	// The unit is starting again: clear its stop-coalescing state (INV-execution-
	// 24) so a confirmed-stopped state does not outlive the start that brings the
	// unit back — the next stop record stops it again.
	m.unitStopReset(u.Name)
	if excluded {
		m.hostResident = d.ModelKey
	}
	b := &Backend{m: m, ModelKey: d.ModelKey, card: d.Card, spec: spec, hostRAM: excluded,
		unit: u.Name, managed: u, born: m.grants.received(), spawnedAt: time.Now(),
		personaFor: m.personaForRuntime}
	m.mu.Lock()
	m.backends[d.ModelKey] = b
	m.mu.Unlock()
	b.emit()
	return b, nil
}

// managedPeersOf lists the managed units of the card's swappable peers except
// exceptKey's, in config order. The resident's own unit is not a peer: it has
// its own stop, adopt and restore path (Card.ResidentUnit, grants.go).
func (m *Manager) managedPeersOf(card, exceptKey string) []*config.ManagedUnit {
	c, ok := m.reg.Card(card)
	if !ok {
		return nil
	}
	var out []*config.ManagedUnit
	for _, key := range c.SwappableModelKeys() {
		if u := m.units[key]; u != nil && key != exceptKey && key != c.ResidentModelKey() {
			out = append(out, u)
		}
	}
	return out
}

// drainManagedPeers stops any other managed unit still active on the card
// before a start (one runtime per card). Swap stops a recorded backend first;
// this covers a unit that outlived its record across a plane restart.
func (m *Manager) drainManagedPeers(ctx context.Context, d Decision) error {
	for _, peer := range m.managedPeersOf(d.Card, d.ModelKey) {
		active, err := m.unitControl.IsActive(ctx, peer.Name)
		if err != nil || !active {
			continue
		}
		if err := m.unitControl.Stop(ctx, peer.Name); err != nil {
			return err
		}
		m.emitUnitState(d.ModelKey, PhaseStarting, true, "switch_from="+peer.Name)
	}
	return nil
}

// Excluded reports whether a runtime is in the host-RAM exclusion class.
func (m *Manager) Excluded(modelKey string) bool { return m.excl.Excluded(modelKey) }

// OutlivesPlane is the one rule for what a restart of this process leaves
// loaded. Every model is its own unit and outlives the plane (operator
// 2026-11-03, "models are units"): the resident and an ordinary peer keep
// serving, and the next plane adopts them (Start's warm adopt) or drains them at
// the next decision for their card. A host-RAM-excluded runtime does not: its
// host lock is a lease, no lease survives a restart, and no other admission is
// safe beside it, so the plane's shutdown drains it while that lease still
// holds, and boot drains it when a crash skipped the shutdown (DrainOrphanUnits).
func (m *Manager) OutlivesPlane(modelKey string) bool { return !m.excl.Excluded(modelKey) }

// DrainOrphanUnits stops every managed unit still active at boot that does not
// outlive the plane (OutlivesPlane). A unit that will not stop stays visible to
// the arbiter's residency gate, which keeps every other admission out, so a
// failure here is logged and never unsafe.
func (m *Manager) DrainOrphanUnits(ctx context.Context) {
	keys := make([]string, 0, len(m.units))
	for key := range m.units {
		if !m.OutlivesPlane(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		unit := m.units[key].Name
		bound, cancel := context.WithTimeout(ctx, unitPollBound+time.Second)
		active, err := m.unitControl.IsActive(bound, unit)
		if err == nil && active {
			err = m.unitControl.Stop(bound, unit)
			m.emitUnitState(key, PhaseStopped, err == nil, "orphan_at_boot")
		}
		cancel()
		if err != nil {
			log.Printf("lifecycle: orphan managed unit %s not stopped: %v", unit, err)
		}
	}
}

// stopManagedUnit stops one managed unit named by a decision record whose
// Backend record is gone (a plane restart): that unit and nothing else.
//
// Stop coalescing (INV-execution-24, CORE_REQUESTS 2026-12-12 row 71): the
// per-unit gate lets the FIRST stop record own the unit's appctl stop; a later
// record for the SAME unit observes the in-flight/confirmed stop and skips the
// redundant round-trip, but still emits its own phase=stopped line (the
// arbiter/demand ledger read is unchanged). A failed stop does not confirm.
func (m *Manager) stopManagedUnit(g wire.RuntimeGrant, u *config.ManagedUnit) {
	ctx, cancel := context.WithTimeout(context.Background(), unitPollBound+time.Second)
	defer cancel()
	// The first record's stop owns the unit (the gate); a later record for the
	// SAME unit observes the in-flight/confirmed stop and skips the redundant
	// round-trip, but still emits its own phase=stopped line (INV-execution-24's
	// ledger-unchanged contract). A failed stop does not confirm (the next record
	// may still stop it).
	if m.unitStopGate(u.Name) {
		if err := m.unitControl.Stop(ctx, u.Name); err != nil {
			m.unitStopFinished(u.Name, err)
			log.Printf("lifecycle: managed unit %s not stopped: %v", u.Name, err)
			m.emitUnitState(g.Runtime, PhaseStopped, false, stopReason(g))
			return
		}
		m.unitStopFinished(u.Name, nil)
	}
	m.emitUnitState(g.Runtime, PhaseStopped, true, stopReason(g))
}

// reconcileUnitResident clears the host-RAM claim of a managed unit that died
// on its own (a child's claim follows its reap; a unit has no reaper). The
// start fence must not outlive the process that justified it.
func (m *Manager) reconcileUnitResident() {
	if m.hostResident == "" {
		return
	}
	m.mu.Lock()
	b := m.backends[m.hostResident]
	m.mu.Unlock()
	if b != nil && b.managed != nil && !b.Alive() {
		m.hostResident = ""
	}
}

// withManagedSession stamps the request with the session cache identity a
// managed runtime requires (its session_field). The identity binds the artifact,
// the unit's advertised profile, the admitted subject and the session, so one
// caller's cache is never restored into another's. A job with no session is its
// own session. A body that is not a JSON object passes through: the backend
// answers it by name.
//
// The Model-Q4 KV spec Packet B (offline, default off): when the job's persona
// declares `persona_prefix` AND the caller carries NO session, the identity is
// derived from the STABLE PREFIX KEY instead of the job id — the scope the spec
// names: the authenticated caller (the admission's Subject as admitted — the
// gateway's admission is the auth boundary upstream; the opaque body `subject`
// is never an auth boundary), the canonical persona (resolved at admission —
// the job carries its canonical persona, aliasing already resolved, no new
// resolution here), the effective artifact (b.spec.ModelPath), the profile
// (b.managed.Advertised) and the adapter (the managed unit's lora identity,
// absent = ""). The key's NAMESPACE is distinct from caller sessions by the
// tuple's shape (a caller with an explicit session is NEVER touched — the
// explicit-session path above is byte-identical). Old queued rows read the
// default `job` mode by construction: they are stamped at dispatch, and a row
// admitted before the field existed has no persona_cache declaration.
func (b *Backend) withManagedSession(ctx context.Context, jobID string, payload json.RawMessage) json.RawMessage {
	if b.managed == nil || b.managed.SessionField == "" {
		return payload
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return payload
	}
	id := slot.RunIdentityFrom(ctx)
	session := id.Session
	prefixMode := false
	persona := ""
	if session == "" {
		if name, ok := b.personaFor(id.Runtime); ok {
			if p, ok2 := b.m.reg.Persona(name); ok2 && p.CacheMode() == config.PersonaCachePersonaPrefix {
				prefixMode = true
				persona = name
			}
		}
		if !prefixMode {
			session = jobID
		}
	}
	identity, err := json.Marshal(b.identityTuple(id, session, prefixMode, persona))
	if err != nil {
		return payload
	}
	sum := sha256.Sum256(identity)
	key, err := json.Marshal(hex.EncodeToString(sum[:]))
	if err != nil {
		return payload
	}
	obj[b.managed.SessionField] = key
	out, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return out
}

// identityTuple is the session identity's scope tuple: the artifact, the
// profile, the admitted caller, the session (or the canonical persona when the
// prefix mode keyed it). The prefix mode's term is the CANONICAL PERSONA NAME
// — the spec's "canonical persona" scope term, and the distinct namespace the
// spec names: a caller with an explicit session never derives the same key
// shape (its tuple carries the session, not the persona marker).
func (b *Backend) identityTuple(id slot.RunIdentity, session string, prefixMode bool, persona string) []string {
	if prefixMode {
		return []string{b.spec.ModelPath, b.managed.Advertised, id.Subject, persona, b.adapterIdentity()}
	}
	return []string{b.spec.ModelPath, b.managed.Advertised, id.Subject, session}
}

// adapterIdentity is the managed unit's lora identity (the Model-Q4 KV spec
// Packet B's adapter scope term). The unit grammar carries no lora field today
// (config.ManagedUnit: name/host/port/credential/advertised/session_field),
// so the term reads "" — the spec's "absent = ''" — and the slot stands
// reserved for the unit grammar's future lora declaration.
func (b *Backend) adapterIdentity() string { return "" }

// withServedModel names the request's model as the unit's own served id
// (`advertised`, what its /v1/models lists). The caller's selector is a persona
// or a registry key the routing already resolved to this unit; an engine that
// serves only its alias (Model-B) refused every other name with a 404
// (2026-11-24/25: `mg3-card-1-model-q`, `mg3-persona-m`, `mg3-persona-m-mind`).
// A body that is not a JSON object passes through: the backend answers it by name.
func (b *Backend) withServedModel(payload json.RawMessage) json.RawMessage {
	if b.managed == nil || b.managed.Advertised == "" {
		return payload
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return payload
	}
	name, err := json.Marshal(b.managed.Advertised)
	if err != nil {
		return payload
	}
	obj["model"] = name
	out, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return out
}
