package plane

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/wire"
)

// profileTracker is the profile-state truth (INV-queue-14's readiness source):
// which registered identity is POSITIVELY verified loaded on each chain entry
// right now. Three identities stay DISTINCT and are never aliased:
//
//	entry key     — the chain entry's runtime binding key (a profiled slot's
//	                ANCHOR profile's name, the config anchor rule);
//	profile name  — the loaded identity the report carries (a profiled
//	                entry's registered profile name — a profile-free
//	                entry's runtime key);
//	model         — the /v1/models artifact id the probe verifies against
//	                (the registered profile's pinned Model()).
//
// The loaded identity is POSITIVE evidence only — the switch transaction's
// identity-matched post-verify receipt (setLoaded) or the probe's identity
// match (refresh) — and an unobservable probe NEVER changes it (absence of
// evidence is not absence of the identity: no delete-and-reset-to-key). Only
// a positive observation changes it: a different observed identity replaces
// it (an out-of-band change), and an endpoint positively serving no
// registered identity clears it to the truthful absence (an unloaded entry
// is ABSENT from the report — never a ""-loaded fiction).
//
// Beside the identity it keeps which remote entries did not answer the last
// probe at all (CO-9's `unreachable`): that is positive evidence too — the
// endpoint gave no HTTP answer inside the probe bound — and the control plane
// holds its offers to such an entry until a report drops it.
type profileTracker struct {
	mu          sync.Mutex
	entries     map[string]profileEntry
	loaded      map[string]string
	unreachable map[string]bool
	ready       bool
}

// identityObservation is one endpoint identity observation (the tracker's
// probe seam — the P1 probe-rule reconciliation: a profiled slot's
// readiness-probe identity is the LOADED PROFILE's MODEL, matched back to its
// registered NAME here so the three identities never alias).
type identityObservation struct {
	// Observable: the endpoint could be POSITIVELY observed (it answered
	// with a readable model list). false = unobservable/unknown state — the
	// identity is preserved, never deleted and never reset.
	Observable bool
	// Identity is the positively-observed loaded identity: the registered
	// PROFILE NAME whose pinned model the endpoint serves (a profile-free
	// entry's runtime key when its advertised id is served), or "" when the
	// endpoint positively serves none of them (the truthful absence).
	Identity string
	// Unreachable: a remote endpoint gave no HTTP answer at all (connection
	// refused, no route, the probe bound). Never set for a local entry, whose
	// backend loads on demand.
	Unreachable bool
}

// profileEntry is one entry's identity vocabulary (three distinct fields —
// the entry key, the registered profile names, and the pinned models; never
// aliased) plus its identity-observation seam.
type profileEntry struct {
	key      string
	profiles map[string]string // registered profile NAME -> pinned MODEL (nil for a profile-free entry)
	probe    func(context.Context) identityObservation
}

// newProfileTracker builds an empty tracker (boot truth: nothing verified).
func newProfileTracker() *profileTracker {
	return &profileTracker{entries: map[string]profileEntry{}, loaded: map[string]string{}, unreachable: map[string]bool{}}
}

// add registers one entry (Build time).
func (t *profileTracker) add(entry string, e profileEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries[entry] = e
}

// entryProfile builds one entry's identity vocabulary from the composition's
// pieces (lifecycle's endpoint probe and the registry slot; the card client's
// loaded-runtime seam for a local card — the key of the runtime it materialized,
// which is its resident or one of its swappable peers).
// The identity derivation is P1's probe rule: the endpoint's served model
// list is matched against the registered profile NAME -> MODEL pins through
// the ONE shared matcher (lifecycle.ProfileIdentity — the same matcher
// ReadySlot admits offers on, so the two can never drift), so the observed
// identity is the PROFILE NAME and the entry key is never reported as a
// loaded identity. One backend serves one artifact; if a registry ever pins
// one model twice the lowest name wins deterministically (registration
// aliasing is a registry concern, not an observation).
func entryProfile(key string, s *config.Slot, reach lifecycle.Probe, loaded func(context.Context) (string, bool)) profileEntry {
	if s == nil {
		// Local card entry: presence is the original's `_unit_active` gate —
		// ACTIVE INCLUDES STARTING (the retired arbiter asked the lifecycle
		// wrapper `is-active`, which answers active throughout a start).
		// The identity is the runtime the card RUNS: the backend the card
		// client materialized (starting or ready — the resident or one of
		// its swappable peers; a card serves one runtime of its set at a
		// time, and not always the resident: 2026-11-03 the card-1 reported
		// its resident card-a-q5 for an afternoon while its card-a-q6 unit
		// answered every job), else the resident while its configured unit
		// answers active (the loaded seam), else the resident when a foreign
		// resident SERVES at its endpoint (reach — the endpoint truth
		// "however it was started"). Absence is positive only when none of
		// the three hold: nothing registered is present on the card. With no
		// endpoint probe wired (tests), the loaded seam alone is the
		// evidence.
		return profileEntry{key: key, probe: func(ctx context.Context) identityObservation {
			if loaded != nil {
				if k, ok := loaded(ctx); ok && k != "" {
					return identityObservation{Observable: true, Identity: k}
				}
			}
			if reach != nil {
				if res, err := reach.Probe(ctx); err == nil && res.Reachable {
					return identityObservation{Observable: true, Identity: key}
				}
			}
			return identityObservation{Observable: true}
		}}
	}
	pins := lifecycle.ProfilePins(s)
	advertised := s.Advertised()
	return profileEntry{key: key, profiles: pins, probe: func(ctx context.Context) identityObservation {
		res, err := reach.Probe(ctx)
		if err != nil || !res.Reachable || !res.Verified {
			// Unobservable/unknown: a transport failure or a non-readable
			// model list is never positive evidence of an identity. No
			// answer at all is the evidence `unreachable` reports (CO-9).
			return identityObservation{Unreachable: !res.Reachable}
		}
		if len(pins) == 0 {
			// Profile-free entry: the loaded identity is the runtime key.
			// With no declared probe identity any live, verified backend
			// passes (INV-config-8's documented case); with one, the
			// advertised id must be served.
			if advertised == "" {
				return identityObservation{Observable: true, Identity: key}
			}
			for _, m := range res.Models {
				if m == advertised {
					return identityObservation{Observable: true, Identity: key}
				}
			}
			return identityObservation{Observable: true}
		}
		// Profiled entry: the identity is the registered NAME whose pinned
		// MODEL the endpoint serves (the shared matcher).
		if name := lifecycle.ProfileIdentity(res.Models, pins); name != "" {
			return identityObservation{Observable: true, Identity: name}
		}
		return identityObservation{Observable: true}
	}}
}

// setReady marks the plane's own readiness (config loaded, actors running).
func (t *profileTracker) setReady(ready bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ready = ready
}

// refresh re-observes every entry's identity and reports whether the truth
// changed. The merge honors the evidence hierarchy: an UNOBSERVABLE
// observation preserves the current identity (never delete-and-reset-to-key);
// a positive observation replaces it (a different identity — an out-of-band
// change — or the truthful absence when the endpoint positively serves no
// registered identity). The entries are probed concurrently, each inside the
// round's bound: one dark endpoint's timeout is never charged to the entries
// after it (a sequential round read them all unreachable). A round cut short
// by the caller's own cancellation (shutdown) changes nothing.
func (t *profileTracker) refresh(ctx context.Context) bool {
	t.mu.Lock()
	entries := make(map[string]profileEntry, len(t.entries))
	for k, v := range t.entries {
		entries[k] = v
	}
	t.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, profileProbeTimeout)
	defer cancel()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		obss = make(map[string]identityObservation, len(entries))
	)
	for entry, e := range entries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			obs := e.probe(probeCtx)
			mu.Lock()
			obss[entry] = obs
			mu.Unlock()
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return false
	}
	observed := make(map[string]string, len(entries))
	dark := map[string]bool{}
	for entry, obs := range obss {
		if obs.Unreachable {
			dark[entry] = true
		}
		if !obs.Observable {
			continue // unobservable/unknown: the identity is preserved
		}
		observed[entry] = obs.Identity
	}
	t.mu.Lock()
	changed := !maps.Equal(dark, t.unreachable)
	t.unreachable = dark
	for entry, identity := range observed {
		if identity == "" {
			// Positive absence: the entry is UNLOADED — absent from the
			// report (never a ""-loaded fiction).
			if _, ok := t.loaded[entry]; ok {
				delete(t.loaded, entry)
				changed = true
			}
			continue
		}
		if t.loaded[entry] != identity {
			changed = true
			t.loaded[entry] = identity
		}
	}
	t.mu.Unlock()
	return changed
}

// loadedFor reports the entry's positively verified loaded identity ("" =
// the truthful absence — positively nothing registered is loaded). The value
// is positive evidence (the switch receipt or a probe identity match); an
// unobservable moment never changes it and the entry key is never substituted
// for a profile name.
func (t *profileTracker) loadedFor(entry string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.loaded[entry]
}

// snapshot renders the state truth (a fresh snapshot is idempotent under the
// stream's at-least-once delivery: it replaces the previous report).
func (t *profileTracker) snapshot() wire.ProfileState {
	t.mu.Lock()
	defer t.mu.Unlock()
	profiles := make(map[string]string, len(t.loaded))
	for entry, key := range t.loaded {
		if key == "" {
			continue // never a ""-loaded fiction
		}
		profiles[entry] = key
	}
	var dark []string
	for entry := range t.unreachable {
		dark = append(dark, entry)
	}
	sort.Strings(dark)
	return wire.ProfileState{Ready: t.ready, Profiles: profiles, Unreachable: dark}
}

// profileProbeTimeout bounds one refresh round of endpoint probes.
const profileProbeTimeout = 3 * time.Second

// setLoaded records one POSITIVELY verified loaded identity — the INV-
// execution-19 switch transaction's identity-matched post-verify receipt. It
// WINS until a positively-observed identity says otherwise: refresh preserves
// it through unobservable moments and through matching observations, and
// replaces it only on a positive observation of a different identity (an
// out-of-band change) or of no registered identity (the truthful absence).
func (t *profileTracker) setLoaded(entry, profile string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loaded[entry] = profile
}

// entryClaims reports the entry's live job evidence for the INV-execution-19
// switch preconditions: the job running on the entry right now ("" =
// positively none) and every open ownership claim (a dispatched job whose
// boundary has not completed — its receipt is still owed). Positive evidence
// only: the claims list must be empty for a switch to be authorized.
func (r *router) entryClaims(entry string) (running string, open []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, rec := range r.jobs {
		if rec.entry != entry {
			continue
		}
		if rec.running && running == "" {
			running = id
		}
		open = append(open, id)
	}
	sort.Strings(open)
	return running, open
}

// requireRegisteredAnchor asserts the composition-time anchor rule (defense
// in depth over the config anchor rule, which refuses such registries at
// load): a profiled entry's anchor — its `model` binding key — MUST name one
// of its registered profiles, or INV-execution-12 rule 4's idle-return target
// would be refused switch_unknown_profile at Run. Refused BY NAME before
// anything is constructed.
func requireRegisteredAnchor(entry, anchor string, profiles map[string]*config.Profile) error {
	if anchor == "" {
		return fmt.Errorf("plane: entry %s: the `model` binding key is absent: a profiled entry's anchor must name one of its registered profiles (INV-execution-12 rule 4's idle-return target)", entry)
	}
	if _, ok := profiles[anchor]; !ok {
		names := make([]string, 0, len(profiles))
		for name := range profiles {
			names = append(names, name)
		}
		sort.Strings(names)
		return fmt.Errorf("plane: entry %s: anchor %q is not a registered profile of the entry (registered: %v): rule 4's idle-return target must be registered (INV-execution-12/19)", entry, anchor, names)
	}
	return nil
}

// entrySwitchSpec is buildEntrySwitch's composition data (the seams the
// package binds around the registry's slot entry).
type entrySwitchSpec struct {
	entry   string
	slot    *config.Slot
	idle    *lifecycle.IdleRuntime
	control lifecycle.DeviceControl
	reach   lifecycle.Probe
	claims  func() (running string, open []string)
	wake    func() error
	report  func(entry, profile string)
	log     func(string)
	now     func() time.Time
	cards   []string // the registered local card set (the cold gate's evidence)
	// fallbackDemand is the cold gate's fallback-demand seam (2026-10-29
	// final-wire): the queue's proven demand row for this entry, projected
	// over the D15 profile.demand stream (the same seam shape as claims).
	fallbackDemand func() lifecycle.DemandRow
	// localCardLeases is the cold gate's lease-id busy-proof seam (2026-10-29
	// final-wire): the arbiter's projected lease state per registered local
	// card (a live lease id; "" = not proven busy).
	localCardLeases func() map[string]string
}

// buildEntrySwitch wires one profiled remote entry's switch path (P5's
// production wiring): the entry's switch-failure latch (the registry's
// validated switch_backoff_secs — 0 = the documented default), its INV-
// execution-19 Switcher (construction-bound to the entry's serial actor
// identity — construction IS the ownership binding) and the Decide ->
// Switcher.Run wiring over the entry's idle runtime. The device control
// channel and the wake/relaunch seam come from the composition; the cold
// gate's evidence is assembled here from what this plane can POSITIVELY show
// (reachability from the endpoint probe, open ownership claims, the
// registered local-card set) PLUS the two projected producers (2026-10-29
// final-wire decision): the queue's proven fallback demand (the
// profile.demand stream — entrySwitchSpec.fallbackDemand) and the arbiter's
// lease-id busy proofs (the same stream's LocalCardLeases —
// entrySwitchSpec.localCardLeases). Unproven halves stay unproven and the
// gate still denies by name for them (fail-closed: unknown or unproven
// demand is not authority).
func buildEntrySwitch(s entrySwitchSpec) (*lifecycle.SwitchWiring, error) {
	owner := lifecycle.ActorIdentity(s.entry)
	if err := requireRegisteredAnchor(s.entry, s.slot.Model(), s.slot.Profiles()); err != nil {
		return nil, err
	}
	targets := lifecycle.SwitchTargetsFrom(s.slot.Profiles())
	latch := lifecycle.NewSwitchLatch(time.Duration(s.slot.SwitchBackoffSecs()) * time.Second)
	report := s.report
	if report == nil {
		report = func(string, string) {}
	}
	// The cold gate's claims evidence ages through the same bounded staleness
	// adjudicator as the switch precondition (lifecycle.ClaimEvidenceTTL /
	// ClaimsReaper): a claim whose terminal can no longer be pending is stale
	// evidence — reaped by name and logged, never a permanent cold-start
	// freeze and never a silent drop.
	claimReaper := lifecycle.NewClaimsReaper(0)
	sw, err := lifecycle.NewSwitcher(lifecycle.SwitcherOptions{
		Entry:      s.entry,
		Owner:      owner,
		Registered: targets,
		Control:    s.control,
		Latch:      latch,
		Now:        s.now,
		Report:     report,
		Log:        s.log,
	})
	if err != nil {
		return nil, err
	}
	coldEvidence := func() lifecycle.ColdStartInput {
		_, open := s.claims()
		fresh, reaped := claimReaper.Filter(s.now(), open)
		for _, n := range reaped {
			s.log(n.Line())
		}
		reachable := false
		ctx, cancel := context.WithTimeout(context.Background(), profileProbeTimeout)
		if res, err := s.reach.Probe(ctx); err == nil {
			reachable = res.Reachable
		}
		cancel()
		// 2026-10-29 final-wire: the two projected producers feed the gate
		// (the same seam shape as claims) — the queue's proven fallback
		// demand and the arbiter's lease-id busy proofs. Unproven stays
		// unproven (the zero row / an empty map) and the gate denies by name.
		var demand lifecycle.DemandRow
		if s.fallbackDemand != nil {
			demand = s.fallbackDemand()
		}
		leases := map[string]string{}
		if s.localCardLeases != nil {
			leases = s.localCardLeases()
		}
		return lifecycle.ColdStartInput{
			Reachable:            reachable,
			FallbackDemand:       demand,
			RegisteredLocalCards: append([]string(nil), s.cards...),
			LocalCards:           leases,
			UnresolvedOwnership:  fresh,
		}
	}
	return lifecycle.NewSwitchWiring(lifecycle.SwitchWiringOptions{
		Entry:        s.entry,
		Owner:        owner,
		Idle:         s.idle,
		Switcher:     sw,
		Latch:        latch,
		Running:      func() string { running, _ := s.claims(); return running },
		Claims:       func() []string { _, open := s.claims(); return open },
		ColdEvidence: coldEvidence,
		ColdLaunch:   func(string) error { return s.wake() },
		Recoverer:    lifecycle.NewDeviceRecoverer(s.control, 0),
		Now:          s.now,
		Log:          s.log,
	})
}

// noteColdEvidence records one profile.demand row as the cold gate's evidence
// (2026-10-29 final-wire decision): the proven fallback-demand row per entry
// (the freshest wins — the row's At is the freshness anchor, and a release
// clears it: the row's life is the job's wait) and the arbiter's lease-id
// busy proofs (the frame's LocalCardLeases — the plane's latest snapshot).
// Demand is data: the gate still adjudicates "unknown or unproven demand is
// not authority" (ColdStartInput's Proven rule).
func (p *Plane) noteColdEvidence(d wire.ProfileDemand) {
	p.coldMu.Lock()
	defer p.coldMu.Unlock()
	if len(d.LocalCardLeases) > 0 {
		p.coldLeases = d.LocalCardLeases
	}
	if d.Profile == nil {
		delete(p.coldDemand, d.Entry)
		delete(p.coldDemandAt, d.Entry)
		return
	}
	if at, ok := p.coldDemandAt[d.Entry]; ok && d.At < at {
		return // an older redelivery is idempotent — never a fresher row
	}
	p.coldDemandAt[d.Entry] = d.At
	p.coldDemand[d.Entry] = lifecycle.DemandRow{
		Unit: d.Unit, JobID: d.JobID,
		LiveOwnerProof: d.LiveOwnerProof, Eligible: d.Eligible,
	}
}

// coldFallbackFor is the cold gate's fallback-demand seam (the same seam shape
// as claims): the entry's latest proven demand row, or the zero row (unproven
// — the gate denies by name, never guesses).
func (p *Plane) coldFallbackFor(entry string) lifecycle.DemandRow {
	p.coldMu.Lock()
	defer p.coldMu.Unlock()
	return p.coldDemand[entry]
}

// coldLeasesFor is the cold gate's lease-id busy-proof seam: the latest
// per-card proofs ("" = not proven busy; a card outside the registered set is
// the gate's own "unknown is not authority" case).
func (p *Plane) coldLeasesFor() map[string]string {
	p.coldMu.Lock()
	defer p.coldMu.Unlock()
	out := make(map[string]string, len(p.coldLeases))
	for k, v := range p.coldLeases {
		out[k] = v
	}
	return out
}

// tickProfiles is the idle-wait tick (INV-execution-12/17/18/19): every
// profile-policy entry's wiring runs the Decide -> Switcher.Run path over the
// freshly probed loaded identity, with its typed evidence (the pure decision's
// `demand_preempted` line, the transaction's `switch_transaction` line, the
// cold path's `cold_start` line). The decision's target is CONSUMED here —
// nothing hand-rolls a switch anywhere else. A refused or failed transaction
// is already its own typed evidence (and a failed one latched inside the
// transaction); nothing is retried at the tick — the next observation decides
// again. A profile-free entry keeps the log-only decision: it registers no
// profile set and switches nothing.
//
// Each profiled entry's switch tick is SINGLE-FLIGHT and NON-BLOCKING for the
// loop (operator 2026-12-10): the Device-A switch's device wait (Control.Select,
// readyTimeout 300 s — installer/device-a/control.go) must never stall the other
// entries' idle/switch ticks. An entry whose tick is already in flight is
// SKIPPED this tick; otherwise the tick starts in a goroutine derived from the
// loop ctx (a Stop's cancel still kills an in-flight attempt). Evidence
// publishing is unchanged (the transaction's own report seams).
func (p *Plane) tickProfiles(ctx context.Context) {
	for entry, rt := range p.idle {
		if !p.idleEval[entry] {
			continue
		}
		loaded := p.profile.loadedFor(entry)
		if w := p.switches[entry]; w != nil {
			p.tickSwitchAsync(ctx, entry, w, loaded)
			continue
		}
		_ = rt.Decide(loaded)
	}
}

// tickSwitchAsync starts one entry's switch tick single-flight: an in-flight
// attempt makes this tick skip the entry (the next tick re-decides — the
// decision is consumed when it runs, never twice at once).
func (p *Plane) tickSwitchAsync(ctx context.Context, entry string, w *lifecycle.SwitchWiring, loaded string) {
	p.tickMu.Lock()
	if p.tickInFlight[entry] {
		p.tickMu.Unlock()
		return // an attempt is in flight: skip this tick for this entry
	}
	p.tickInFlight[entry] = true
	p.tickMu.Unlock()
	go func() {
		defer func() {
			p.tickMu.Lock()
			delete(p.tickInFlight, entry)
			p.tickMu.Unlock()
		}()
		_, _ = w.Tick(ctx, loaded)
	}()
}
