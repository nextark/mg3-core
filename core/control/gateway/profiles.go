package gateway

import (
	"sync"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Named-model/profile readiness at the control plane (INV-queue-14).
//
// The queue's named_model_not_loaded hold reads which registered profile is
// loaded on the slot a job targets through queue.ProfileReadiness. The real
// provider is the execution side's positively-verified readiness
// (INV-execution-9's "positive probe, never 'started'" discipline), REPORTED
// over the D15 stream as wire.ProfileState (the execution composition packet's
// disclosed event). Production wires ReportedProfiles below, fed by the
// stream listener's routed profile.state path; FailClosedProfiles stays as
// the fail-closed baseline.
//
// The reported state is truth, never fiction: at boot (or whenever no
// execution peer is attached) nothing is loaded and every named-model demand
// HOLDS — exactly the fail-closed behavior the hold exists for. A provider
// that derived "loaded" from a stale observation (e.g. a past job.result's
// executed_runtime) would fake the positive readiness the hold demands.
//
// The provider is fed by the REAL stream event on the REAL two-process path:
// the control-side stream listener routes wire.EventProfileState frames to
// Apply and reports a departed peer through PeerDown (stream_listener.go's
// routeFrame sink — the transparent ProfileTap observer is retired; the
// listener's own routing, dedup and protocol-error behavior are the single
// authority).
//
// The provider is fed by the REAL stream event on the REAL two-process path:

// FailClosedProfiles is the fail-closed baseline: no profile is known to be
// loaded, ever. It is what runs when no execution plane reports state.
type FailClosedProfiles struct{}

// LoadedProfile implements queue.ProfileReadiness: no profile is known to be
// loaded, ever.
func (FailClosedProfiles) LoadedProfile(queue.Job) string { return "" }

// EntryProfile implements queue.ProfileReadiness: nothing is known loaded.
func (FailClosedProfiles) EntryProfile(string) string { return "" }

// ReportedProfiles is the production queue.ProfileReadiness: backed by the
// execution plane's reported state (wire.ProfileState over the D15 stream).
//
// The resolution rule for "the loaded profile on the slot the job targets"
// (a job may declare a chain of entries, INV-queue-15):
//
//   - a NAMED demand (job.NamedModel) is satisfied by the chain entry that
//     reports exactly that registered profile loaded — that entry is the slot
//     the demand targets, and its reported profile is what is returned (the
//     queue compares it to the named model, exact and opaque);
//   - otherwise the first chain entry with any positively-reported loaded
//     profile is that slot, and its profile is returned;
//   - unknown persona, empty chain, or nothing reported returns "" — which
//     never satisfies a named model (fail-closed hold).
type ReportedProfiles struct {
	reg *config.Registry

	mu sync.Mutex
	// reported is true while a positively-verified snapshot is held (Apply
	// landed and no PeerDown cleared it): the difference between "the peer
	// reported nothing loaded" and "no report exists at all" (boot, departed
	// peer, unwired source). Consumers fail closed on the latter.
	reported bool
	ready    bool
	loaded   map[string]string
	// render is the render lane's runtime read (QUEUE_PLAN C.5): while the
	// lane runs or parks a render job on an entry, that entry's loaded
	// runtime is "render:<model>". nil = no render lane.
	render func(entry string) string
}

// SetRenderRuntime wires the render lane's runtime read (RenderLane.
// RenderRuntime). The lane's lock is its own: it never calls back here.
func (p *ReportedProfiles) SetRenderRuntime(fn func(entry string) string) {
	p.mu.Lock()
	p.render = fn
	p.mu.Unlock()
}

// NewReportedProfiles builds the provider over the config registry (the
// persona -> chain resolution source: Persona.CardChain, the same seam the
// queue's dispatch chain walk uses).
func NewReportedProfiles(reg *config.Registry) *ReportedProfiles {
	return &ReportedProfiles{reg: reg, loaded: map[string]string{}}
}

// Apply ingests one reported profile-state snapshot (a snapshot REPLACES the
// previous report — idempotent under the stream's at-least-once delivery).
// The snapshot is a positively-verified REPORT even when it names no loaded
// profile (a peer saying "nothing is loaded" is a report; the omission rule is
// per entry, not per snapshot).
func (p *ReportedProfiles) Apply(ev wire.ProfileState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reported = true
	p.ready = ev.Ready
	next := make(map[string]string, len(ev.Profiles))
	for entry, profile := range ev.Profiles {
		if entry != "" && profile != "" { // never ""-loaded fiction
			next[entry] = profile
		}
	}
	p.loaded = next
}

// PeerDown records the execution peer's departure (the stream died or a new
// peer attached): the reported state is cleared. A dead stream never leaves
// stale "loaded" fiction behind (INV-gateway-8 rule 5's discipline applied to
// state truth).
func (p *ReportedProfiles) PeerDown() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reported = false
	p.ready = false
	p.loaded = map[string]string{}
}

// Ready reports the execution plane's reported readiness (the deep healthz
// signal, INV-installer-6's `?deep=1`).
func (p *ReportedProfiles) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready
}

// LoadedProfile implements queue.ProfileReadiness (see the resolution rule).
func (p *ReportedProfiles) LoadedProfile(job queue.Job) string {
	entries := p.chainFor(job.Persona)
	p.mu.Lock()
	defer p.mu.Unlock()
	if job.NamedModel != "" {
		for _, e := range entries {
			if p.loaded[e] == job.NamedModel {
				return job.NamedModel
			}
		}
	}
	for _, e := range entries {
		if profile := p.loaded[e]; profile != "" {
			return profile
		}
	}
	return ""
}

// EntryProfile implements queue.ProfileReadiness: the profile reported loaded
// on exactly this chain entry, "" when the entry reports none (omission is the
// only "not loaded" form). It never looks at another entry: the runtime
// grouping (INV-queue-23) asks per entry, and an empty entry read through the
// chain answered with a later entry's runtime (live 2026-11-11 18:41-18:46).
//
// A render job the render lane runs or parks on the entry is the entry's
// runtime ("render:<model>", QUEUE_PLAN C.5), so the queue's switch anchors
// (observeRank, lostAt) treat a render runtime like any other.
func (p *ReportedProfiles) EntryProfile(entry string) string {
	p.mu.Lock()
	render := p.render
	loaded := p.loaded[entry]
	p.mu.Unlock()
	if render != nil {
		if rt := render(entry); rt != "" {
			return rt
		}
	}
	return loaded
}

// chainFor resolves the persona's declared chain (INV-queue-15) through the
// registry — the same source the queue's dispatch walk uses. An unknown
// persona or an empty chain is an unknown slot (fail-closed).
func (p *ReportedProfiles) chainFor(persona string) []string {
	if p.reg == nil {
		return nil
	}
	per, ok := p.reg.Persona(persona)
	if !ok {
		return nil
	}
	return per.CardChain()
}

// ProfileFeed receives the stream-routed profile-state traffic (the stream
// listener's routeFrame sink): one execution peer's report, and its departure.
type ProfileFeed interface {
	// Apply ingests one reported snapshot.
	Apply(wire.ProfileState)
	// PeerDown records that the reporting peer is gone.
	PeerDown()
}

// ProfileReport is one read-only projection of the reported profile truth:
// the data the GPU status surface reports per chain entry (GET /api/gpu/status
// `profiles`, docs/contracts/gateway.md). It is truth projection, never a
// decision: Loaded carries exactly the positively-reported entries (omission
// is the only "not loaded" form — never an empty-value entry).
type ProfileReport struct {
	// Reported is false when no positively-verified report exists at all
	// (boot, departed peer, unwired source). A consumer must not read Ready
	// or Loaded as measurements in that state.
	Reported bool
	// Ready is the reporting plane's own readiness (wire.ProfileState.Ready).
	Ready bool
	// Loaded maps chain-entry id -> the registered profile positively
	// verified loaded there right now.
	Loaded map[string]string
}

// Snapshot projects the current reported truth (side-effect-free).
func (p *ReportedProfiles) Snapshot() ProfileReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	loaded := make(map[string]string, len(p.loaded))
	for entry, profile := range p.loaded {
		loaded[entry] = profile
	}
	return ProfileReport{Reported: p.reported, Ready: p.ready, Loaded: loaded}
}

// ProfileSnapshotter is the read seam the status surface projects the reported
// profile truth through. ReportedProfiles is the production implementation;
// the gateway holds it optionally (nil until the composition wires it) and
// reports "no report" when it is absent — never invented warmth.
type ProfileSnapshotter interface {
	// Snapshot returns the current reported profile truth.
	Snapshot() ProfileReport
}
