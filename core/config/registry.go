package config

import (
	"sort"
	"strings"
)

// Registry holds the loaded and validated config registry. It exposes every
// value only through the accessors below; each accessor is the one and only
// reader of its field (INV-config-6). Scheduler code references personas and
// capabilities only, never a model name or a card number (INV-config-5).
type Registry struct {
	models   map[string]*Model
	cards    map[string]*Card
	personas map[string]*Persona
	slots    map[string]*Slot

	// launcherNames is the registered launcher profile name set read from
	// launchers.json (INV-system-5's identity keys, INV-config-5 — see
	// launchers.go; the argv knobs keep their one named reader in
	// host supervision). Empty when no launcher registry is loaded.
	launcherNames []string
	// units are the managed-unit run specs by model key (ParseManagedUnits).
	units map[string]*ManagedUnit

	capabilities map[string]bool

	// bandWait is W(0)..W(5), the per-band wait windows (docs/QUEUE_PLAN.md R2;
	// band 0 = the P0 root lane, optional key, default 0 = never due —
	// INV-queue-3 as amended 2026-12-14).
	bandWait [6]int

	jobWallClock int

	// The queue-block policy knobs (INV-config-11 as amended): the pending-
	// observation hold (INV-execution-16), the doomed-source circuit
	// breaker pair (INV-queue-18) and the entry breaker pair (INV-queue-25).
	observationHold          int
	sourceBreakerConsecutive int
	sourceBreakerHold        int
	entryBreakerConsecutive  int
	entryBreakerHold         int
	// idleWithWorkAlarm is queue.idle_with_work_alarm_secs (INV-queue-27).
	idleWithWorkAlarm int
	// launchRetryLimit is queue.launch_retry_limit (CORE_REQUESTS 2026-12-12):
	// the bounded per-job launch re-queue count.
	launchRetryLimit int

	// The execution-block policy knobs (INV-config-15): the named-demand
	// preemption bound (INV-execution-18) and the cooperative-cancel
	// confirmation budget (D2).
	demandPreemption  int
	cancelAbortBudget int

	// The cards.json `host` block (INV-arbiter-13): the host-RAM reserve for
	// what nobody declares, and whether the file carries it.
	hostRAMReserve    int64
	hostRAMReserveSet bool

	// interactivePersonas is the R1 "his chat" list (docs/BATCH_RELEASE_PLAN.md
	// item 1, R6): the persona names whose requests count as INTERACTIVE.
	// Absent / empty means no persona is chat-interactive (only a native or
	// fork session is) — the R2 fail-safe direction (a misread-interactive job
	// would earn a warm hold its end does not need). The queue block carries
	// the key; the registry is its one named reader (INV-config-6).
	interactivePersonas map[string]bool

	// rootLanePersonas is the P0 root-lane allowlist (operator 2026-12-14,
	// INV-queue-3 as amended): the persona names whose requests may DECLARE
	// priority 0 — the operator's own interactive lane. Absent / empty means no
	// persona may declare 0 (Admit's named refusal governs; a persona default
	// can never be 0). The queue block carries the key; the registry is its one
	// named reader (INV-config-6).
	rootLanePersonas map[string]bool

	// renderExecutors is the cards.json `render` block (QUEUE_PLAN C.1):
	// executor name -> its cards and capacity (render.go).
	renderExecutors map[string]RenderExecutor

	unknownTopLevel int
	unknownKeys     map[string]bool
}

// Load is the registry constructor: read, validate and return the registry.
// The three files are models.json, cards.json and personas.json in dir. See
// the package doc for the file contract. It is defined in load.go.

// ModelCount is the number of loaded models.
func (r *Registry) ModelCount() int { return len(r.models) }

// CardCount is the number of loaded cards.
func (r *Registry) CardCount() int { return len(r.cards) }

// Cards returns every registered card id (the registry keys — the namespace
// persona chains and the arbiter's governed set agree on), sorted for
// deterministic enumeration. It is the one reader of the card id SET: a
// consumer enumerating card identity reads it here and never re-derives the
// set by walking subjects→personas→chains (a chain walk silently drops a card
// no persona references).
func (r *Registry) Cards() []string {
	ids := make([]string, 0, len(r.cards))
	for id := range r.cards {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ModelKeys returns every registered model key, sorted: the one reader of the
// model id SET, for a consumer that must see every artifact the registry
// declares (a model on no card included).
func (r *Registry) ModelKeys() []string {
	ids := make([]string, 0, len(r.models))
	for id := range r.models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// PersonaCount is the number of loaded personas.
func (r *Registry) PersonaCount() int { return len(r.personas) }

// UnknownTopLevel is the number of unrecognized top-level keys counted across
// the three files. They are counted, not dropped (INV-config: counted).
func (r *Registry) UnknownTopLevel() int { return r.unknownTopLevel }

// UnknownKeys returns the set of unrecognized top-level key names.
func (r *Registry) UnknownKeys() map[string]bool { return r.unknownKeys }

// Model returns the model with the given id, and whether it exists.
func (r *Registry) Model(id string) (*Model, bool) {
	m, ok := r.models[id]
	return m, ok
}

// ManagedUnits returns the managed-unit run specs by model key.
func (r *Registry) ManagedUnits() map[string]*ManagedUnit { return r.units }

// Card returns the card with the given id, and whether it exists.
func (r *Registry) Card(id string) (*Card, bool) {
	c, ok := r.cards[id]
	return c, ok
}

// Persona returns the persona with the given name, and whether it exists.
func (r *Registry) Persona(name string) (*Persona, bool) {
	p, ok := r.personas[name]
	return p, ok
}

// PersonaNames returns every registered persona name, sorted for deterministic
// enumeration. It is the one reader of the persona name SET (the selector
// vocabulary the wire contract names in its rejection messages).
func (r *Registry) PersonaNames() []string {
	names := make([]string, 0, len(r.personas))
	for name := range r.personas {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ModelForPersona is the registry lookup used at dispatch: it resolves the
// persona's model binding (INV-config-10) to the registered Model. It returns
// false when the persona is unknown or its binding is unset — an unset binding
// is never defaulted to another model.
func (r *Registry) ModelForPersona(name string) (*Model, bool) {
	p, ok := r.personas[name]
	if !ok || p.model == "" {
		return nil, false
	}
	m, ok := r.models[p.model]
	return m, ok
}

// ModelForPersonaOn is ModelForPersona for one chain entry: the entry's
// `card@model` pin when it carries one, else the persona's binding. A bare
// entry of a `current` persona resolves to nothing, exactly like
// ModelForPersona.
func (r *Registry) ModelForPersonaOn(name, entry string) (*Model, bool) {
	p, ok := r.personas[name]
	if !ok {
		return nil, false
	}
	if pin, pinned := p.chainModels[entry]; pinned {
		m, ok := r.models[pin]
		return m, ok
	}
	return r.ModelForPersona(name)
}

// Slots returns every loaded remote slot keyed by name (INV-config-8).
func (r *Registry) Slots() map[string]*Slot { return r.slots }

// Slot returns the remote slot with the given name, and whether it exists.
func (r *Registry) Slot(name string) (*Slot, bool) {
	slot, ok := r.slots[name]
	return slot, ok
}

// NamedModel resolves an opaque named_model identity in INV-queue-14's
// exact-name hold namespace: a registered model key or a registered
// remote-slot profile name (INV-config-8 `profiles`, INV-config-14).
// Identities are opaque data, exact lookup, never interpreted (INV-config-5),
// so the names this accepts are exactly the names the queue's hold compares.
// It is a membership READER only — the gateway's registry-membership gate on
// `named_model` was dropped by the 2026-10-28 operator ruling (the wire
// carries the name through opaque). An unknown or empty name is not
// registered.
func (r *Registry) NamedModel(name string) bool {
	if _, ok := r.models[name]; ok {
		return true
	}
	for _, s := range r.slots {
		if _, ok := s.profiles[name]; ok {
			return true
		}
	}
	return false
}

// CardByBDF returns the card whose short or long BDF matches (case-insensitive),
// and whether one exists.
func (r *Registry) CardByBDF(bdf string) (*Card, bool) {
	for _, c := range r.cards {
		if strings.EqualFold(strings.TrimSpace(c.shortBDF), bdf) ||
			strings.EqualFold(strings.TrimSpace(c.longBDF), bdf) {
			return c, true
		}
	}
	return nil, false
}

// CardArbiterBounds returns the per-card arbiter bounds for the named card,
// and whether the card exists. The bounds come from cards.json (INV-config-2);
// they are the reader INV-arbiter-5/8/9/11 key on at install time.
func (r *Registry) CardArbiterBounds(card string) (ArbiterBounds, bool) {
	c, ok := r.cards[card]
	if !ok {
		return ArbiterBounds{}, false
	}
	return c.ArbiterBounds()
}

// BandWaitSecs is the single owner of the per-band wait windows (INV-queue-6,
// docs/QUEUE_PLAN.md R2): W(band) in seconds, band clamped to 0..5 (band 0 =
// the P0 root lane: W(0) defaults 0 = never due — INV-queue-3 as amended
// 2026-12-14).
func (r *Registry) BandWaitSecs(band int) int {
	if band <= 0 {
		return r.bandWait[0]
	}
	band = min(band, len(r.bandWait)-1)
	return r.bandWait[band]
}

// BandWaits is the whole window table W(0)..W(5) (W(0) = the P0 root lane,
// default 0 = never due), for display lines.
func (r *Registry) BandWaits() [6]int { return r.bandWait }

// InteractivePersonas is the one reader of the queue block's
// `interactive_personas` key (docs/BATCH_RELEASE_PLAN.md item 1, R1/R6): the
// persona names that count as INTERACTIVE — HIS chat UI, the requests whose
// next message is expected after tool time and thinking and earn the warm
// holds (the flip cool-off, the idle-flip window, the restore grace, the flip
// hold). Every other persona is BATCH. Absent key = no persona listed (only a
// session makes a request interactive), the R2 fail-safe direction. Sorted
// for deterministic enumeration.
func (r *Registry) InteractivePersonas() []string {
	names := make([]string, 0, len(r.interactivePersonas))
	for name := range r.interactivePersonas {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// IsInteractivePersona reports whether the persona is on the R1 "his chat"
// list (Registry.InteractivePersonas's membership reader). An unknown or
// unlisted persona is batch.
func (r *Registry) IsInteractivePersona(name string) bool {
	return r.interactivePersonas[name]
}

// RootLanePersonas is the one reader of the queue block's
// `root_lane_personas` key (the P0 root lane, operator 2026-12-14, INV-queue-3
// as amended): the persona names whose requests may DECLARE priority 0 — the
// operator's own interactive lane. Absent key = no persona listed (no declared
// 0 is admitted). Sorted for deterministic enumeration.
func (r *Registry) RootLanePersonas() []string {
	names := make([]string, 0, len(r.rootLanePersonas))
	for name := range r.rootLanePersonas {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// IsRootLanePersona reports whether the persona is on the root-lane allowlist
// (Registry.RootLanePersonas's membership reader): only a listed persona's
// request may declare priority 0. An unknown or unlisted persona may not.
func (r *Registry) IsRootLanePersona(name string) bool {
	return r.rootLanePersonas[name]
}

// JobWallClockSeconds is the single owner of the job wall-clock bound
// (INV-config-13): the seconds one job's run may take at the slot boundary
// (INV-execution-14). 0 disables the bound; the value is validated at load.
func (r *Registry) JobWallClockSeconds() int { return r.jobWallClock }

// ObservationHoldSeconds is the one reader of queue.observation_hold_secs
// (INV-config-11 as amended, INV-execution-16): the hold duration of a
// PENDING readiness observation before it re-observes. Absent = the documented
// default (1); 0 re-observes at the next tick; the value is validated at load
// (0..300).
func (r *Registry) ObservationHoldSeconds() int { return r.observationHold }

// SourceBreakerConsecutive is the one reader of
// queue.source_breaker_consecutive (INV-config-11 as amended, INV-queue-18):
// the number of consecutive hard context refusals one submitter source
// produces before its jobs are held. Absent = the documented default (5);
// the value is validated at load (1..100).
func (r *Registry) SourceBreakerConsecutive() int { return r.sourceBreakerConsecutive }

// SourceBreakerHoldSeconds is the one reader of
// queue.source_breaker_hold_seconds (INV-config-11 as amended, INV-queue-18):
// the safety-net cooldown of a tripped source's hold. Absent = the documented
// default (86400); ZERO OR LESS = explicit-release-only (the hold survives
// until ReleaseSource / ReleaseAllSources); the value is validated at load
// (-604800..604800).
func (r *Registry) SourceBreakerHoldSeconds() int { return r.sourceBreakerHold }

// EntryBreakerConsecutive is the one reader of queue.entry_breaker_consecutive
// (INV-config-11 as amended, INV-queue-25): the number of consecutive
// accept-then-fail runs one (chain entry, runtime) produces before the chain
// walk demotes it. Absent = the documented default (3); validated at load
// (1..100).
func (r *Registry) EntryBreakerConsecutive() int { return r.entryBreakerConsecutive }

// EntryBreakerHoldSeconds is the one reader of
// queue.entry_breaker_hold_seconds (INV-config-11 as amended, INV-queue-25):
// how long a demoted (chain entry, runtime) stays out of the walk before one
// job may probe it. Absent = the documented default (300); validated at load
// (1..86400 — a demotion always ends).
func (r *Registry) EntryBreakerHoldSeconds() int { return r.entryBreakerHold }

// IdleWithWorkAlarmSecs is the one reader of queue.idle_with_work_alarm_secs
// (INV-config-11 as amended, INV-queue-27): how long a chain entry may stay
// free while eligible work in no correctness hold waits before the spell is an
// alarm. Absent = the documented default (120); validated at load (30..3600).
func (r *Registry) IdleWithWorkAlarmSecs() int { return r.idleWithWorkAlarm }

// LaunchRetryLimit is the one reader of queue.launch_retry_limit
// (CORE_REQUESTS 2026-12-12): the bounded per-job launch re-queue count.
// Absent = the documented default (3); validated at load (1..100).
func (r *Registry) LaunchRetryLimit() int { return r.launchRetryLimit }

// DemandPreemptionSeconds is the one reader of
// execution.demand_preemption_seconds (INV-config-15, INV-execution-18): the
// bounded delay after which a continuous unmet named-profile demand preempts
// the idle grace. Absent = the documented default (75); a present 0 DISABLES
// preemption and is read through as 0 — never folded into the default; the
// value is validated at load (0..3600).
func (r *Registry) DemandPreemptionSeconds() int { return r.demandPreemption }

// CancelAbortBudgetSeconds is the one reader of
// execution.cancel_abort_budget_seconds (INV-config-15, D2): the bounded
// confirmation budget of a cooperative cancel. Absent = the documented default
// (30); a present 0 disables the abort acceptance and is read through as 0;
// the value is validated at load (0..3600).
func (r *Registry) CancelAbortBudgetSeconds() int { return r.cancelAbortBudget }

// CapabilityUniverse is the set of capabilities the loaded models provide. A
// persona's required capabilities must all be in this set (INV-config-3/4).
func (r *Registry) CapabilityUniverse() map[string]bool { return r.capabilities }

// Version reports the schema version the loaded files carried. It is empty when
// none of the files carried a version field.
func (r *Registry) Version() string { return "" }
