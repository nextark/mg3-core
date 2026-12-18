package plane

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// Sender delivers one job-level event to the control plane (the D15 stream
// peer — wire.StreamClient in production). A send that cannot deliver reports
// an error; the job boundary retries its receipt until the send succeeds on a
// live stream (INV-execution-4/5), and fire-and-forget observations (acks,
// quiescent, profile state) have the documented drop path (counted here).
type Sender interface {
	Send(ev wire.Event) error
}

// DefaultHeartbeat is the slot actor's lease-renewal / boundary-retry period
// when none is configured. It is the cadence at which a lost receipt is
// re-sent and an open boundary is retried; lease renewals ride the same tick.
const DefaultHeartbeat = 5 * time.Second

// DefaultProfileInterval is the cadence at which the plane re-probes its
// entries' loaded profiles (the profile-state truth is positively re-verified,
// never cached from a stale observation — INV-execution-9).
const DefaultProfileInterval = 2 * time.Second

// Options are the execution plane's construction seams. The machinery seams
// are required: a missing seam is a construction error, never a silent
// default.
type Options struct {
	// Registry is the validated config registry (config.Load).
	Registry *config.Registry
	// ModelsJSON are the raw models.json bytes (the unit-spec reader's
	// input — config.ParseManagedUnits, INV-config-9).
	ModelsJSON []byte
	// ProbeFor builds each backend's readiness probe (lifecycle.HTTPProbes in
	// production).
	ProbeFor lifecycle.ProbeFor
	// VRAM measures the exact-card free VRAM for the drain proof (the
	// production provider is core/cmd/mg3-execution's newVRAMProbe).
	VRAM lifecycle.VRAMProbe
	// UnitControl starts, stops and reads the local models' units. Required
	// (lifecycle.Options.UnitControl): production passes
	// lifecycle.NewAppctlControl, tests a fake.
	UnitControl lifecycle.UnitControl
	// LeaseFor returns the lease API for one LOCAL card entry (the production
	// provider is lifecycle.LeaseClient against the control plane's lease
	// HTTP API). A local card entry with no lease API is refused at Build:
	// a leaseless generation is never admitted (INV-execution-1).
	LeaseFor func(entry string) slot.LeaseAPI
	// Sender delivers the plane's events to the control plane (required).
	Sender Sender
	// Heartbeat is the slot actor's renewal/boundary-retry period
	// (0 = DefaultHeartbeat).
	Heartbeat time.Duration
	// ProfileInterval is the loaded-profile re-probe cadence
	// (0 = DefaultProfileInterval).
	ProfileInterval time.Duration
	// StateOut receives the slot-actor and lifecycle state JSON on every
	// state change (nil = stderr log: a state change is never silently
	// dropped).
	StateOut func(string)
	// WakeAuth is the token authorizing an on-demand wake of the actors'
	// backends (INV-execution-10). Empty = no wake is ever authorized (fail
	// closed).
	WakeAuth string
	// DemandPreemption is the named-demand preemption bound (INV-execution-18).
	// 0 derives it from the config source through the structural seam
	// (lifecycle.DemandPreemptionFrom: the registry's
	// execution.demand_preemption_seconds reader when landed — its absent-key
	// default of 75s and the present-0 "disabled" value pass through
	// verbatim; the documented DefaultDemandPreemption while the reader is
	// absent). Non-zero overrides it explicitly. Negative is a build error.
	DemandPreemption time.Duration
	// CancelAbortBudget is the cooperative-cancel confirmation budget (D2,
	// slot.Options.CancelAbortBudget). 0 derives it from the config source —
	// the registry's execution.cancel_abort_budget_seconds reader
	// (INV-config-15): its absent-key default of 30s and the present-0
	// "disabled" value (the conservative-only path) pass through verbatim,
	// never folded back into the default (knobs.go). Non-zero overrides it
	// explicitly. Negative is a build error.
	CancelAbortBudget time.Duration
	// SwitchControlFor returns the typed device control channel of one remote
	// entry (installer/device-b's client over the config-declared control material).
	// A PROFILED remote entry requires one at Build: its INV-execution-19
	// switch path is constructed from it (construction is the ownership
	// binding — one switcher per entry, actor-bound). Entries without
	// registered profiles switch nothing and need none.
	SwitchControlFor func(entry string) lifecycle.DeviceControl
	// QueueRows reads the queue's row count (running + queued rows) through the
	// gateway's single ingress (GET <gateway>/v1/queue/rows, the display read's
	// shape). The boot-residency gate (bootResidency.go) reads it at Start: the
	// configured residents are warmed AUTONOMOUSLY only when the queue is
	// PROVEN empty; queued work is served first. An error is never 0 (the
	// readQueueRows rule: a failed read is a failed read, never an empty
	// queue). Nil (a test that wires no queue) reads as "unprovable" and takes
	// the persistent-error path — fail-open warm, the prior behavior.
	QueueRows func(ctx context.Context) (int, error)
	// Epoch is THIS execution process's identity (its incarnation), carried on
	// every slot.state report as the old-incarnation guard (review 2026-12-11 blocker 2): the control compares
	// a report's epoch to the live peer's and ignores one of another process.
	// Production passes core/cmd/mg3-execution's process epoch (pid + kernel
	// start ticks, the same shape the control's N-4c epoch uses). Empty (a test
	// or a plane from before the addition) reports no epoch — the control's
	// epoch guard is then inert (the legacy behavior, never worse).
	Epoch string
}

// buildError names the exact composition gap (fail-closed startup).
type buildError struct {
	Field string
	Msg   string
}

func (e *buildError) Error() string {
	if e.Field == "" {
		return e.Msg
	}
	return e.Field + ": " + e.Msg
}

// Plane is one running execution plane: the slot actors, their backend
// lifecycle, the routing of the D15 stream events and the profile-state truth.
type Plane struct {
	reg      *config.Registry
	sender   Sender
	// epoch is THIS execution process's identity (Options.Epoch), carried on
	// every slot.state report as the old-incarnation guard (review
	// 2026-12-11 blocker 2): the control ignores a report of another process.
	// Empty reports no epoch (the guard is inert — the legacy behavior).
	epoch    string
	manager  *lifecycle.Manager
	selector lifecycle.RegistrySelector
	profile  *profileTracker
	router   *router

	entries     []string
	entryKey    map[string]string
	slotGroup   map[string][]string
	cardClients map[string]*cardClient

	// idle is the per-entry idle/demand runtime (INV-execution-17/18): the
	// real-work activity clock feeding the pure ProfilePolicy and the
	// standing named-profile demand. idleEval names the entries whose
	// INV-execution-12 profile policy is evaluated at the idle-wait tick
	// (remote slots — the profile-residency policy's domain; a local card's
	// resident is fixed config and switches nothing).
	idle     map[string]*lifecycle.IdleRuntime
	idleEval map[string]bool

	// switches is the per-entry Decide -> Switcher.Run wiring (INV-
	// execution-12/17/18/19, P5): the idle-wait tick's switch path. Entries
	// without a registered profile set have none (they switch nothing).
	switches map[string]*lifecycle.SwitchWiring

	// ctl is the per-entry device control channel registry (the Device-A lifecycle verbs' resolver — review 2026-12-11 blocker 1): resolved per profiled entry at Build (the SAME instance the switch
	// wiring and the wake-recover seam use) under ctlMu; an entry without one
	// reads nil and the router answers its named refusal. The router's ctlFor
	// (wired into newRouter at construction) reads this map — the duplicate
	// Plane.ctlFor field is deleted, so the lifecycle verbs never reach a nil
	// resolver.
	ctlMu sync.Mutex
	ctl   map[string]lifecycle.DeviceControl

	// coldEvidence is the cold gate's projected evidence (2026-10-29
	// final-wire decision): the queue's proven fallback-demand row per entry
	// and the arbiter's lease-id busy proofs, refreshed by the profile.demand
	// stream (demand data — the gate still adjudicates "unknown or unproven
	// demand is not authority"). It is the plane's latest knowledge; the
	// gate's seams read it (the same seam shape as claims).
	coldMu       sync.Mutex
	coldDemand   map[string]lifecycle.DemandRow
	coldDemandAt map[string]float64
	coldLeases   map[string]string

	// queueRows is the boot-residency gate's queue-read seam (Options.QueueRows;
	// nil reads as "unprovable" — the persistent-error fail-open path).
	queueRows func(ctx context.Context) (int, error)
	// reaches is the per-entry endpoint reachability probe the drain's
	// reach-gated abort uses (Plane.Drain): the remote entries' HTTP probes
	// (spec.reach). A local card entry has no entry here — it is never probed
	// or aborted during the drain (its generations reach their job boundary).
	reaches map[string]lifecycle.Probe

	// tickMu/tickInFlight make each profiled entry's switch tick single-flight
	// (tickProfiles): an entry whose Tick is in flight is skipped on the next
	// tick — the Device-A device wait (300 s) never stalls the loop's other entries.
	tickMu       sync.Mutex
	tickInFlight map[string]bool
	// residencyDeferred is the boot-residency gate's deferred state (operator's
	// 2026-12-10 policy): true from the moment the boot queue read proved
	// NONEMPTY until the deferred warm lands (bootResidency.go). The profile
	// tick's deferred path re-reads the queue and warms the residents when it
	// empties, once. A boot read error fails OPEN (warm now) and never sets
	// this flag. residencyDone records that the warm decision ran (or landed):
	// the deferred path fires ONCE and never re-warms. Both are under
	// residencyMu (the profile tick and the boot path touch them).
	residencyMu      sync.Mutex
	residencyDone    bool
	residencyDeferred bool

	heartbeat       time.Duration
	profileInterval time.Duration

	// knobs is the resolved policy-knob wiring (knobs.go) — the exact
	// construction state the contract tests read via SeamKnobsForTest.
	knobs SeamKnobs

	mu     sync.Mutex
	actors map[string]*slot.Actor
	cancel context.CancelFunc
	runCtx context.Context
	wg     sync.WaitGroup
}

// runContext returns the plane's run context (Start's ctx before Start — the
// restart seam's bound; a demand arriving before Start is refused by the actor's
// unavailability, never panics).
func (p *Plane) runContext() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runCtx != nil {
		return p.runCtx
	}
	return context.Background()
}

// Build wires the execution plane for a validated registry. It fails loudly
// and by name on every seam it cannot wire (fail-closed startup).
func Build(opts Options) (*Plane, error) {
	if opts.Registry == nil {
		return nil, &buildError{Msg: "plane: config registry is required"}
	}
	if opts.ProbeFor == nil || opts.VRAM == nil {
		return nil, &buildError{Msg: "plane: ProbeFor and VRAM seams are required"}
	}
	if opts.Sender == nil {
		return nil, &buildError{Msg: "plane: Sender seam is required"}
	}
	if opts.LeaseFor == nil {
		return nil, &buildError{Msg: "plane: LeaseFor seam is required (a local card entry needs its lease API)"}
	}
	reg := opts.Registry
	heartbeat := opts.Heartbeat
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeat
	}
	profileInterval := opts.ProfileInterval
	if profileInterval <= 0 {
		profileInterval = DefaultProfileInterval
	}
	// The policy knobs (INV-config-11/15) resolve under ONE documented
	// meaning (knobs.go, pinned by tests/contracts/execution/
	// plane_knobs_test.go): a knob option of 0 derives the registry reader's
	// value VERBATIM — the absent-key documented default is applied at the
	// parse boundary, a present 0 is the DISABLED value (preemption off /
	// the conservative-only cancel path / re-observe at the next tick) and
	// never folded back into a default here; a non-zero option overrides
	// explicitly; a negative option is a build error (never a silent
	// disable).
	demandPreempt := opts.DemandPreemption
	if demandPreempt == 0 {
		var err error
		demandPreempt, err = lifecycle.DemandPreemptionFrom(opts.Registry)
		if err != nil {
			return nil, &buildError{Field: "DemandPreemption", Msg: err.Error()}
		}
	}
	if demandPreempt < 0 {
		return nil, &buildError{Field: "DemandPreemption", Msg: "must not be negative (0 = derived from the config source)"}
	}
	cancelBudget, err := resolveCancelAbortBudget(opts.CancelAbortBudget, reg)
	if err != nil {
		return nil, err
	}
	knobs := SeamKnobs{
		DemandPreemption:  demandPreempt,
		CancelAbortBudget: cancelBudget,
	}
	stateOut := opts.StateOut
	logger := log.New(os.Stderr, "mg3-execution: ", log.LstdFlags)
	if stateOut == nil {
		stateOut = func(js string) { logger.Print(js) }
	}

	// The unit-spec reader's input (config.ParseManagedUnits is the one named
	// reader, INV-config-9) is the models.json bytes VERBATIM: the reader
	// skips reserved metadata keys (the `_comment` convention) and stays
	// strict on everything else (config/metadata.go), so the composition
	// needs no shape normalization here.
	manager, err := lifecycle.NewManager(opts.ModelsJSON, reg, lifecycle.Options{
		Exclusion:   lifecycle.RegistryExclusion{Reg: reg},
		ProbeFor:    opts.ProbeFor,
		VRAM:        opts.VRAM,
		StateOut:    stateOut,
		UnitControl: opts.UnitControl,
	})
	if err != nil {
		return nil, &buildError{Field: "lifecycle", Msg: err.Error()}
	}

	p := &Plane{
		reg:             reg,
		sender:          opts.Sender,
		manager:         manager,
		selector:        lifecycle.RegistrySelector{Reg: reg},
		profile:         newProfileTracker(),
		entryKey:        map[string]string{},
		slotGroup:       map[string][]string{},
		cardClients:     map[string]*cardClient{},
		reaches:         map[string]lifecycle.Probe{},
		tickInFlight:    map[string]bool{},
		idle:            map[string]*lifecycle.IdleRuntime{},
		idleEval:        map[string]bool{},
		switches:        map[string]*lifecycle.SwitchWiring{},
		ctl:             map[string]lifecycle.DeviceControl{},
		coldDemand:      map[string]lifecycle.DemandRow{},
		coldDemandAt:    map[string]float64{},
		coldLeases:      map[string]string{},
		queueRows:       opts.QueueRows,
		epoch:           opts.Epoch,
		heartbeat:       heartbeat,
		profileInterval: profileInterval,
		knobs:           knobs,
		actors:          map[string]*slot.Actor{},
	}
	// remotes is the reach-probe set of the drain's reach-gated abort
	// (Plane.Drain): the registry's remote slot entries (the slot keys ARE
	// the chain-entry ids `remote-<name>` — config/slots.go loadSlots). Built
	// here from the same registry the specs come from — the router learns its
	// remote entries at construction, never by guessing.
	remotes := map[string]bool{}
	for name, s := range reg.Slots() {
		if s.Enabled() {
			remotes[name] = true
		}
	}

	p.router = newRouter(opts.Sender, p.selector, stateOut, func(g wire.RuntimeGrant) {
		manager.RecordGrant(g)
		// The release-side restore (INV-arbiter-5) rides the lease-ending
		// decision record (wire/runtimegrant.go: "the release-side restore
		// of INV-arbiter-5 rides it"): a start claiming NO job is the wire's
		// documented on-demand resident load form ("an on-demand resident
		// load claims none and the entry/runtime pair identifies the
		// record") — the arbiter mints it on a restoring release and this
		// plane ACTUATES it by materializing the entry's resident (the the original `start_unit` half). Every deployed lease
		// acquire names its job; the unclaimed form is exactly the restore.
		if g.Decision == wire.RuntimeDecisionStart && g.JobID == "" &&
			g.ExpiresAt > float64(time.Now().Unix()) {
			if cc := p.cardClients[g.Entry]; cc != nil {
				go cc.Restore(context.Background())
			}
		}
	},
		func(d wire.ProfileDemand) {
			// INV-queue-17 -> INV-execution-18: demand data to the NAMED
			// entry's idle runtime only (opaque ids compared, never
			// interpreted — INV-config-5). An entry this plane does not serve
			// is counted, never blanket-delivered (failures.md Root 11).
			if rt := p.idle[d.Entry]; rt != nil {
				rt.Demand(d)
				// 2026-10-29 final-wire: the same rows are the cold gate's
				// projected evidence (the fallback-demand half + the lease-id
				// busy proofs ride the frame).
				p.noteColdEvidence(d)
				return
			}
			p.router.noteDrop(wire.EventProfileDemand)
		},
		// The Device-A lifecycle verbs' device-control resolver (review 2026-12-11 blocker 1): wired INTO
		// the router at construction — the same p.ctlMu-protected per-entry
		// registry the switch wiring and the wake-recover seam use (one device
		// pack instance per profiled entry, never a second). An entry without
		// one (a local card) reads nil and the router answers its named
		// refusal. This is the router's OWN resolver (the duplicate Plane.ctlFor
		// field is deleted): the lifecycle verbs never reach a nil field.
		func(entry string) lifecycle.DeviceControl {
			p.ctlMu.Lock()
			defer p.ctlMu.Unlock()
			return p.ctl[entry]
		},
		// The config-driven resident restart demand: the lifecycle Manager's Restart
		// verb — drain at the job boundary, restore the card's CONFIGURED resident
		// under ONE host-lock acquisition. The verb runs in the seam's own goroutine
		// (it may take up to the drain bound — never on the stream receive loop) and
		// the CORRELATED result rides the plane's sender so the control side reads
		// restored or the named refusal instead of only a submission receipt.
		func(d wire.RuntimeRestart) {
			res, err := manager.Restart(p.runContext(), d.Entry, d.Unit, d.Epoch)
			out := wire.RestartResult{Entry: d.Entry, Unit: d.Unit, Epoch: d.Epoch}
			if err != nil {
				out.OK = false
				out.Reason = lifecycle.RestartUnitFailed
				out.Detail = err.Error()
			} else {
				out.OK = res.OK
				out.Reason = res.Reason
				out.Detail = res.Detail
			}
			if err := p.sender.Send(out); err != nil {
				logger.Printf("restart_result_send_failed entry=%s epoch=%d: %v", d.Entry, d.Epoch, err)
			}
		},
		remotes)

	type spec struct {
		entry  string
		card   string
		key    string
		client slot.ExecutionClient
		lease  slot.LeaseAPI
		probe  func(context.Context) bool
		// idleGrace is the entry's configured idle-grace window (INV-
		// execution-12/17; the registry's slots.<entry>.idle_grace_seconds
		// reader — 0 for a local card, whose resident is fixed config).
		idleGrace time.Duration
		// profileEval marks the entries whose INV-execution-12 profile policy
		// is evaluated at the idle-wait tick (remote slots).
		profileEval bool
		// remote is the registry's remote-slot entry (nil for a local card):
		// the switch wiring's config source (registered profiles,
		// switch_backoff_secs).
		remote *config.Slot
		// reach is the endpoint reachability probe (INV-execution-10's
		// Reachable evidence for remote entries' cold-start gate; for local
		// card entries it is the residency truth of the flip's _unit_active
		// gate — loaded "however it was started", P1's endpoint probe).
		reach lifecycle.Probe
		// loaded is a local card's identity seam for the profile report: the
		// runtime materialized on the card now (cardClient.Loaded; nil for a
		// remote slot, whose identity the endpoint probe observes).
		loaded func(context.Context) (string, bool)
	}
	var specs []spec

	// The local entries' endpoint probes: the resident model's own unit
	// endpoint (models.json `unit`, CO-14 — every local model names its unit).
	localUnits := reg.ManagedUnits()

	// Local card entries: one serial actor per registered card (the chain
	// entry id IS the registry key — the arbiter's governed id, INV-config-6).
	for _, entry := range reg.Cards() {
		card, ok := reg.Card(entry)
		if !ok {
			return nil, &buildError{Field: entry, Msg: "card disappeared from the registry"}
		}
		key := card.ResidentModelKey()
		if key == "" {
			return nil, &buildError{Field: entry + ".resident_model_key",
				Msg: "the card names no resident model key: its entry cannot be wired (never defaulted)"}
		}
		if _, ok := reg.Model(key); !ok {
			return nil, &buildError{Field: entry + ".resident_model_key",
				Msg: fmt.Sprintf("resident model %q is not a registered model", key)}
		}
		// The entry's serve set: the resident plus its swappable peers
		// (config truth — the retired swappable_peer_units law; membership is
		// config.Card.ServeSet, the ONE definition the queue's named-model
		// hold shares — INV-queue-14's serve-set release). A peer that
		// is not a registered model is a named wiring error, never a silent
		// drop (a "served" set the config disagrees with would answer busy
		// to work the operator configured).
		serve := map[string]bool{}
		for _, m := range card.ServeSet() {
			if _, ok := reg.Model(m); !ok {
				field := entry + ".swappable_model_keys"
				if m == card.ResidentModelKey() {
					field = entry + ".resident_model_key"
				}
				return nil, &buildError{Field: field,
					Msg: fmt.Sprintf("serve-set model %q is not a registered model", m)}
			}
			serve[m] = true
		}
		lease := opts.LeaseFor(entry)
		if lease == nil {
			return nil, &buildError{Field: entry + ".lease",
				Msg: "local card entry has no lease API: a leaseless generation is never admitted (INV-execution-1)"}
		}
		cc := &cardClient{entry: entry, card: entry, key: key, serve: serve, target: key, mgr: manager, log: func(line string) { logger.Print(line) }}
		p.slotGroup[entry] = []string{entry}
		p.cardClients[entry] = cc
		var reach lifecycle.Probe
		if u, ok := localUnits[key]; ok {
			// The endpoint probe (the ported HTTPProbes factory) is the
			// residency truth for the flip gate: it reports the resident
			// LOADED whenever its endpoint serves, whoever started it.
			reach = lifecycle.HTTPProbes(lifecycle.StartSpec{ModelKey: key, Endpoint: u.Endpoint()})
		}
		// probe is the entry's PRESENCE seam (the flip gate's _unit_active
		// semantics — active includes starting): the materialized child or
		// the configured resident unit's is-active (cardClient.Present).
		specs = append(specs, spec{entry: entry, card: entry, key: key, client: cc, lease: lease, probe: cc.Present, reach: reach, loaded: cc.Loaded})
	}

	// Remote slot entries: one serial actor per enabled remote slot (the
	// chain entry id is the registry's slot key, `remote-<name>`).
	names := make([]string, 0, len(reg.Slots()))
	for name := range reg.Slots() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s, _ := reg.Slot(name)
		if !s.Enabled() {
			continue // the route is inactive: no actor serves it (offers are answered refused by the router)
		}
		entry := s.Name()
		rs := lifecycle.NewRemoteSlot(entry, s)
		p.slotGroup[entry] = []string{entry} // a remote slot holds no local card; it is its own slot
		specs = append(specs, spec{
			entry: entry, card: "", key: rs.Key(), client: rs, lease: nil, probe: rs.Readiness,
			// INV-execution-12/17: the idle-grace window is the registry's
			// validated slots.<entry>.idle_grace_seconds (its one named
			// reader); the anchor is the entry's declared registered runtime
			// — the profile chat binds to on this entry.
			idleGrace:   time.Duration(s.IdleGraceSeconds()) * time.Second,
			profileEval: true,
			remote:      s,
			reach:       &lifecycle.HTTPProbe{ModelsURL: rs.ProbeURL(), ModelKey: rs.Key()},
		})
	}

	if len(specs) == 0 {
		return nil, &buildError{Msg: "plane: the registry wires no entries (no cards, no enabled remote slots)"}
	}

	for _, sp := range specs {
		entry := sp.entry
		// The entry's idle/demand runtime (INV-execution-17/18): the actor's
		// activity observations feed its real-work clock and the demand route
		// feeds its named-profile demand rows. The policy values are config
		// (the anchor is the entry's declared registered runtime; the grace
		// is the registry's validated idle_grace_seconds).
		idle, err := lifecycle.NewIdleRuntime(
			lifecycle.ProfilePolicy{Anchor: sp.key, IdleGrace: sp.idleGrace},
			demandPreempt, time.Now,
			func(line string) { logger.Print(line) },
		)
		if err != nil {
			return nil, &buildError{Field: entry + ".idle_runtime", Msg: err.Error()}
		}
		p.idle[entry] = idle
		p.idleEval[entry] = sp.profileEval
		// The profiled remote entry's device control channel is resolved ONCE
		// here and shared by ALL THREE consumers — the actor's wake-recover
		// seam, the entry's switch wiring below AND the Device-A lifecycle route
		// family's ctlFor read (one device pack instance per entry, never a
		// second Control). A profiled entry without one FAILS the composition
		// (never a silent no-switcher).
		profiled := sp.remote != nil && len(sp.remote.Profiles()) > 0
		var ctl lifecycle.DeviceControl
		if profiled {
			if opts.SwitchControlFor != nil {
				ctl = opts.SwitchControlFor(entry)
			}
			if ctl == nil {
				return nil, &buildError{Field: entry + ".switch_control",
					Msg: "profiled remote entry has no device control channel (Options.SwitchControlFor): its switch path cannot be wired"}
			}
			p.ctlMu.Lock()
			p.ctl[entry] = ctl
			p.ctlMu.Unlock()
		}
		// INV-execution-10's wake-recover executor (the actor's
		// Options.Recover seam) over that same control channel — entries
		// without one (local cards) stay probe-only. The 60s attempt cooldown
		// is the demand-path pacing; wakerecover.go records the original's 600s
		// watchdog divergence. Its typed `wake_recover …` outcome line is the
		// relaunch's evidence (the cold-path `cold_start … outcome=allowed`
		// only means "gate allowed + wake published").
		var recover func(context.Context) error
		if ctl != nil {
			recover = lifecycle.NewWakeRecover(ctl, lifecycle.DefaultWakeRecoverCooldown,
				func(line string) { logger.Print(line) })
		}
		actor, err := slot.New(entry, sp.card, sp.client, slot.Options{
			Lease:     sp.lease,
			Recover:   recover,
			Heartbeat: heartbeat,
			// G3's warm-window park: the job boundary holds the lease for the
			// job's persona idle_hold_secs (the config value verbatim —
			// INV-config-6; 0 = never park, the render policy). Follow-up
			// work joins the held lease instead of the per-job
			// acquire/start/release cycle that flipped the model per job.
			IdleHoldFor: func(persona string) time.Duration {
				if p, ok := reg.Persona(persona); ok {
					return time.Duration(p.IdleHoldSecs()) * time.Second
				}
				return 0 // unknown persona: never park (fail safe to release)
			},
			// The park's same-priority grace is the card's managed idle-flip
			// threshold through the one reader the arbiter's idle flip uses,
			// default included (INV-execution-20, CO-63): a card without the
			// field gets the same grace on both sides.
			IdleGrace: func() time.Duration {
				b, _ := reg.CardArbiterBounds(sp.card)
				return b.ManagedIdleFlip()
			},
			// INV-execution-14: the job wall-clock bound is config-driven
			// (INV-config-13's queue.job_wall_clock_seconds, the registry's
			// one named reader) and enforced at the slot run boundary. The
			// clock is injected (banned idiom 7); the typed deadline notice
			// logs on the plane's stderr logger.
			JobWallClock: time.Duration(reg.JobWallClockSeconds()) * time.Second,
			Now:          time.Now,
			Log: func(n slot.DeadlineNotice) {
				logger.Printf("%s job=%s bound=%s elapsed=%s",
					n.Code, n.JobID, n.Bound, n.Elapsed)
			},
			// D2: the cooperative-cancel confirmation budget — the resolved
			// knob value (knobs.go): the registry reader's value verbatim, so
			// a configured 0 disables the acceptance (the conservative-only
			// path); see Options.CancelAbortBudget.
			CancelAbortBudget: cancelBudget,
			// INV-execution-17: the actor's activity observations feed the
			// entry's real-work activity clock (the typed evidence lines
			// `idle_clock_refresh=real|phantom-ignored` render there).
			Activity: idle.Observe,
			// D1/D2: the typed cooperative-abort evidence
			// (`cancel_abort_accepted` / `deadline_abort`).
			AbortLog: func(n slot.AbortNotice) {
				logger.Printf("%s", n.Line())
			},
			// INV-execution-15/16: the classified-failure / pending-observation
			// evidence line (`refusal_class=hard|transient|pending` — one
			// greppable line per observation).
			RefusalLog: func(n slot.RefusalNotice) {
				logger.Printf("%s", n.Line())
			},
			WakeAuth: opts.WakeAuth,
			Entry:    entry,
			Select:   p.selector,
			// The old-incarnation guard (review 2026-12-11 blocker 2): the
			// actor's slot.state reports carry this process's epoch so the
			// control ignores a report of a dead execution process. Empty reads
			// no epoch (the guard is inert — the legacy behavior).
			ControlEpoch: p.epoch,
			// INV-execution-1 as amended: the slot's concurrent-generation
			// capacity is the resident model's max_concurrent_jobs (models.json),
			// read through the config registry — a general config-driven property
			// any model can declare, never a per-model constant in code. The
			// runtime key is the model the job resolves to (INV-execution-8); a
			// model that declares none reads the serial floor (capacity 1), the
			// actor's existing behavior unchanged. The no-pin runtime ("current",
			// whatever is loaded) names no registered model and reads the floor.
			Capacity: func(runtimeKey string) int {
				if runtimeKey == "" || runtimeKey == config.ModelCurrent {
					return 1
				}
				if m, ok := reg.Model(runtimeKey); ok {
					return m.MaxConcurrentJobs()
				}
				return 1
			},
			Quiescence: func(jobID string) (slot.QuiescenceProof, error) {
				return p.quiescenceFor(entry)
			},
			Completing: func(jobID string, sig slot.CompletionSignal) error {
				return p.router.complete(jobID, sig)
			},
			Failing: func(jobID, code, msg, incidentID string) error {
				return p.router.fail(jobID, code, msg, incidentID)
			},
			OfferAck:  p.router.offerAck,
			Chunk:     p.router.chunk,
			CancelAck: p.router.cancelAck,
			StateOut:  stateOut,
			// The L311 disclosed wire exposure (slot.state): the actor's phase
			// snapshot rides the plane's sender on its emit cadence
			// (state-change driven, never per tick) so the control's
			// slot-idle sink reconciles zombie running rows. The state JSON
			// (stateOut) stays the plane's own floor beside it.
			StateSink: func(st wire.SlotState) {
				if err := p.sender.Send(st); err != nil {
					logger.Printf("slot_state_send_failed entry=%s phase=%s: %v",
						st.Entry, st.Phase, err)
				}
			},
			// The Device-A lifecycle verbs' CORRELATED result (review 2026-12-11 blocker 1): the actor's device
			// transition's drain proof or named refusal rides the plane's sender
			// (wire.LifecycleResult) so the control side reads stopped/started or
			// switch_not_idle instead of only a submission receipt. A failed send
			// is the plane's own drop evidence, never a fake result.
			LifecycleResult: func(res wire.LifecycleResult) {
				if err := p.sender.Send(res); err != nil {
					logger.Printf("lifecycle_result_send_failed entry=%s verb=%s: %v",
						res.Entry, res.Verb, err)
				}
			},
		})
		if err != nil {
			return nil, &buildError{Field: entry, Msg: err.Error()}
		}
		p.actors[entry] = actor
		p.entryKey[entry] = sp.key
		p.router.bind(entry, sp.key, actor)
		// The reach-probe set of the drain's reach-gated abort: the remote
		// entries' endpoint probes (a local card entry's presence seam is not
		// an endpoint probe and is never recorded here — the drain probes and
		// aborts remote entries only).
		if remotes[entry] && sp.reach != nil {
			p.reaches[entry] = sp.reach
		}
		p.profile.add(entry, entryProfile(sp.key, sp.remote, sp.reach, sp.loaded))
		if profiled {
			// The profiled entry's switch path (P5): one INV-execution-19
			// Switcher per entry, constructed here — construction binds it to
			// this entry's serial actor identity (ownership is a construction
			// invariant, not only the Run-time check). The device control
			// channel is the composition seam resolved above (the same
			// instance the actor's wake-recover seam uses).
			w, err := buildEntrySwitch(entrySwitchSpec{
				entry:   entry,
				slot:    sp.remote,
				idle:    idle,
				control: ctl,
				reach:   sp.reach,
				claims:  func() (string, []string) { return p.router.entryClaims(entry) },
				wake:    func() error { return actor.Wake(opts.WakeAuth) },
				report: func(e, prof string) {
					p.profile.setLoaded(e, prof)
					p.PublishProfile()
				},
				log:   func(line string) { logger.Print(line) },
				now:   time.Now,
				cards: reg.Cards(),
				// 2026-10-29 final-wire: the cold gate's two projected
				// producers (the same seam shape as claims) — the queue's
				// proven fallback demand and the arbiter's lease-id busy
				// proofs, both refreshed by the profile.demand stream.
				fallbackDemand:  func() lifecycle.DemandRow { return p.coldFallbackFor(entry) },
				localCardLeases: p.coldLeasesFor,
			})
			if err != nil {
				return nil, &buildError{Field: entry + ".switch", Msg: err.Error()}
			}
			p.switches[entry] = w
		}
		p.entries = append(p.entries, entry)
	}
	sort.Strings(p.entries)
	return p, nil
}

// Entries returns the chain-entry ids this plane serves (sorted).
func (p *Plane) Entries() []string {
	return append([]string(nil), p.entries...)
}

// Start runs the slot actors and the profile-state loop. ctx binds the actors'
// runs (cancelling it is part of shutdown).
func (p *Plane) Start(ctx context.Context) {
	// No lease survives a restart of this process, so a managed unit still up
	// has no owner: unload it before any actor can admit work beside it.
	p.manager.DrainOrphanUnits(ctx)
	runCtx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.cancel = cancel
	p.runCtx = runCtx
	actors := make([]*slot.Actor, 0, len(p.actors))
	for _, a := range p.actors {
		actors = append(actors, a)
	}
	p.mu.Unlock()
	// The boot-residency gate (operator's 2026-12-10 policy): the configured
	// residents are warmed AUTONOMOUSLY only when the queue is proven empty;
	// queued work is served first. It runs ASIDE the actors — the queue must be
	// served immediately, and a warm never gates an offer.
	go p.bootResidency(runCtx)
	for _, a := range actors {
		p.wg.Add(1)
		go func(a *slot.Actor) {
			defer p.wg.Done()
			a.Run(runCtx)
		}(a)
	}
	p.profile.setReady(true)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.profileLoop(runCtx)
	}()
	// The truthful boot state: actors running, nothing materialized yet.
	p.PublishProfile()
}

// OnEvent routes one control -> execution stream event (the wire client's
// handler).
func (p *Plane) OnEvent(ev wire.Event) {
	p.router.handleEvent(ev)
}

// OnConnect re-sends the profile-state snapshot after every (re)connect: a
// reconnecting control plane must never sit on stale profile fiction.
func (p *Plane) OnConnect() {
	p.PublishProfile()
}

// ProfileState is the plane's state truth: readiness plus the registered
// profiles positively verified loaded right now (an unloaded entry is absent).
func (p *Plane) ProfileState() wire.ProfileState {
	return p.profile.snapshot()
}

// PublishProfile sends the profile-state snapshot (fire-and-forget: the stream
// client retains it for retransmit and the next connect re-sends it).
func (p *Plane) PublishProfile() {
	if err := p.sender.Send(p.ProfileState()); err != nil {
		p.router.noteDrop(wire.EventProfileState)
	}
}

// ChildCount is the number of materialized model backends (each a local
// model's unit; zero is healthy: backends materialize on demand).
func (p *Plane) ChildCount() int {
	n := 0
	for _, c := range p.cardClients {
		if c.live() {
			n++
		}
	}
	return n
}

// Drain stops offers and waits (bounded by ctx) for the in-flight generations
// to reach their job boundaries — their receipts land while the stream is up.
// On completion (or timeout) it releases execution ownership at the control
// plane (job.quiescent release-all). A timeout is an error naming the count
// still in flight; shutdown then proceeds to the documented bounded stop.
//
// The reach-gated remote abort (operator 2026-12-10): a remote run's only
// bound is the run context, cancelled in Stop — AFTER the drain bound. A
// black-holing endpoint never reaches a job boundary, so one unreachable
// remote entry would gate the whole plane's shutdown to the timeout. While
// the drain waits, every 1 s the remote entries with running jobs are probed
// (2 s bounded ctx, in parallel across entries); after 3 consecutive probe
// failures an entry's running generations are aborted through the existing
// cooperative seam (actor.Cancel → stepCancel → runCancel drops the stuck
// POST → typed terminal receipt → router.finish clears the record). A local
// card entry is never probed or aborted here: its generations reach their
// job boundary on their own.
func (p *Plane) Drain(ctx context.Context) error {
	p.router.stopOffers()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	probeTicker := time.NewTicker(drainProbeInterval)
	defer probeTicker.Stop()
	// The consecutive-probe failure count per remote entry, local to this
	// drain (a reachable answer clears it; an aborted entry stops being
	// probed — its running record clears when the terminal receipt lands).
	failures := map[string]int{}
	for {
		if n := p.router.runningCount(); n == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("plane: drain timed out with %d generation(s) still in flight", p.router.runningCount())
		case <-ticker.C:
		case <-probeTicker.C:
			p.drainProbeRemote(ctx, failures)
		}
	}
	// INV-gateway-8 rule 5: a dead stream never releases generation
	// ownership — release it explicitly at the graceful boundary.
	_ = p.sender.Send(wire.Quiescent{Capability: ""}) // release-all (the listener's documented empty-capability contract)
	return nil
}

// drainProbeInterval is the drain's reach-probe cadence; the abort threshold
// is 3 consecutive probe failures (~3 s) at this cadence.
const drainProbeInterval = 1 * time.Second

// drainAbortProbes is the consecutive-failure count that aborts one remote
// entry's running generations through the cooperative cancel seam.
const drainAbortProbes = 3

// drainProbeRemote is one drain tick's reach pass: every remote entry with
// running jobs is probed with a 2 s bounded ctx, in parallel across entries.
// A positive probe clears the entry's failure count; a failure (transport
// error or Reachable=false) raises it, and at drainAbortProbes consecutive
// failures the entry's running generations are aborted through the
// cooperative seam with the named drain_abort line.
func (p *Plane) drainProbeRemote(ctx context.Context, failures map[string]int) {
	running := p.router.runningOnRemote()
	if len(running) == 0 {
		return
	}
	entries := make([]string, 0, len(running))
	for entry := range running {
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		failed  = map[string]bool{}
	)
	for _, entry := range entries {
		probe := p.reaches[entry]
		if probe == nil {
			continue // no endpoint probe wired (tests): never probed, never aborted
		}
		wg.Add(1)
		go func(entry string, probe lifecycle.Probe) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, drainProbeBound)
			res, err := probe.Probe(probeCtx)
			cancel()
			if err == nil && res.Reachable {
				return
			}
			mu.Lock()
			failed[entry] = true
			mu.Unlock()
		}(entry, probe)
	}
	wg.Wait()
	for _, entry := range entries {
		if !failed[entry] {
			failures[entry] = 0
			continue
		}
		failures[entry]++
		if failures[entry] < drainAbortProbes {
			continue
		}
		p.drainAbort(entry, running[entry])
		failures[entry] = 0
	}
}

// drainProbeBound bounds one drain reach probe.
const drainProbeBound = 2 * time.Second

// drainAbort aborts one remote entry's running generations through the
// existing cooperative seam: actor.Cancel routes the cancelEvent → stepCancel
// cancels the run context (the stuck POST drops at the transport boundary) →
// the typed terminal receipt lands → router.finish clears the running record.
// Each job names its abort (drain_abort … reason=endpoint_unreachable).
func (p *Plane) drainAbort(entry string, jobIDs []string) {
	actor := p.router.routeFor(entry).actor
	for _, jobID := range jobIDs {
		if err := actor.Cancel(jobID); err != nil {
			log.Printf("drain_abort entry=%s job=%s reason=endpoint_unreachable probes=%d: cancel not delivered: %v",
				entry, jobID, drainAbortProbes, err)
			continue
		}
		log.Printf("drain_abort entry=%s job=%s reason=endpoint_unreachable probes=%d",
			entry, jobID, drainAbortProbes)
	}
}

// Stop stops the slot actors and lets go of every card (cardClient.shutdown).
// Model units outlive this process and stay loaded for the next plane to adopt;
// only a host-RAM-excluded runtime is drained, through the sanctioned unit stop
// (INV-execution-5/6, lifecycle.Manager.OutlivesPlane). An unproven drain is
// reported, never swallowed.
func (p *Plane) Stop(ctx context.Context) error {
	p.mu.Lock()
	cancel := p.cancel
	actors := make([]*slot.Actor, 0, len(p.actors))
	for _, a := range p.actors {
		actors = append(actors, a)
	}
	p.mu.Unlock()
	p.profile.setReady(false)
	for _, a := range actors {
		a.Stop()
	}
	if cancel != nil {
		cancel()
	}
	p.wg.Wait()

	var errs []error
	for _, e := range p.entries {
		if c := p.cardClients[e]; c != nil {
			if err := c.shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("entry %s: %w", e, err))
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// profileLoop re-probes the entries' loaded profiles on the cadence and
// publishes the snapshot when the truth changed (never on a timer for its own
// sake). The same tick is the idle-wait tick (INV-execution-12/17/18/19): the
// profile-policy entries' idle runtimes decide — the pure policy's idle-return
// and the named-demand preemption fire there, with their typed evidence — and
// the decision's switch target is consumed by the INV-execution-19 switch
// transaction (tickProfiles: Decide -> Switcher.Run, P5's wiring).
func (p *Plane) profileLoop(ctx context.Context) {
	ticker := time.NewTicker(p.profileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if p.profile.refresh(ctx) {
				p.PublishProfile()
			}
			// The boot-residency gate's deferred path (operator's 2026-12-10
			// policy): while the boot warm is deferred, the queue's emptying
			// warms the residents — once, on this existing cadence.
			p.deferredBootResidency(ctx)
			p.tickProfiles(ctx)
		}
	}
}

// quiescenceFor builds the positive quiescence proof for one slot (INV-
// execution-4): every slot on its card positively idle and nothing active.
// This composition runs exactly one serial actor per card entry, so the card's
// slot set is that entry; a multi-slot card would need the lifecycle proof
// producer (core/execution/TODO.md item 5 — disclosed, not invented here).
// The proof still FAILS CLOSED: a sibling slot on the same card with a live
// generation makes the proof non-positive and the boundary retries.
func (p *Plane) quiescenceFor(slotID string) (slot.QuiescenceProof, error) {
	slots := p.slotGroup[slotID]
	if len(slots) == 0 {
		slots = []string{slotID}
	}
	active := []string{}
	for _, s := range slots {
		if s != slotID && p.router.runningOn(s) {
			active = append(active, s)
		}
	}
	if len(active) > 0 {
		return slot.QuiescenceProof{}, fmt.Errorf("plane: slot %s has active sibling slot(s) %v on its card", slotID, active)
	}
	return slot.QuiescenceProof{Quiescent: true, IdleSlots: append([]string(nil), slots...), Active: nil}, nil
}
