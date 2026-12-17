package queue

// Named-profile demand publication (INV-queue-17).
//
// INV-queue-17: the queue publishes each entry's named-model hold demand to
// the execution plane as the demand-only `profile.demand` wire event
// (core/wire/profiledemand.go; shared/spec/job-profile-demand.json), so
// the named entry's actor's idle waiter can run the profile switch policy.
// This mirrors the INV-execution-6 demand-ledger precedent (demand.go): the
// queue publishes demand; demand is NEVER authority — the event mints no
// hold, no routing and no switch (the switch transaction is the entry actor's
// own INV-execution-19 decision, and dispatch still requires the INV-queue-14
// hold to clear on the EXACT reported profile).
//
// The published set is the queue's standing named-model hold demand: one row
// per (entry, profile) pair currently demanded by a WAITING job in the
// `named_model_not_loaded` correctness hold (INV-queue-14) whose target chain
// entry is a REGISTERED REMOTE slot (INV-config-8) and whose demanded name is
// a registered PROFILE OF THAT ENTRY (INV-config-8 `profiles`). Local entries
// switch no profile and demand nothing from this feed. Identities are opaque
// data (INV-config-5): the publisher never interprets or special-cases
// profile names — registration is an exact registry-membership lookup
// (config.Slot.Profiles), the same opaque namespace the INV-queue-14 hold
// compares in, and an unregistered name is simply not this feed's demand (the
// hold remains the job's own correctness wait).
// A job that names no model, or whose exact named profile is already loaded
// (not held), demands nothing new.
//
// The queue publishes its demand in PRIORITY ORDER, band 1 first (the head of each pair's
// waiting jobs carries the admitted priority fact — INV-queue-4: the admitted
// priority is carried unchanged, never reclassified by the demand adapter; a
// P0 root-lane head — priority 0, INV-queue-3 as amended 2026-12-14 — publishes
// its priority fact as ABSENT because the wire field is `priority,omitempty`,
// and every consumer reads absent as 0 = strongest: betterDemandTarget ranks it
// first. An explicit 0 is never published on the wire). A row's RELEASE
// (`profile: null`, naming the row by demand_id) comes when the demand stops
// standing: the row's life is the job's wait — no demand history survives a job
// leaving the queue. The operator's explicit selection rides the same event
// (source operator-selection) through SelectProfile: the same demand data, the
// same authority discipline.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// ProfileDemandFeed is the injected seam carrying the profile.demand wire
// rows to the execution plane (the named entry's actor). It is exported
// because callers wire the production transport and tests fake it; the queue
// imports no execution package (D15). A seam implementation must not call
// back into the Queue (the tracker lock is held across the calls — the
// DemandLedger discipline).
type ProfileDemandFeed interface {
	// PublishProfileDemand publishes a batch of profile.demand rows — demand
	// rows and their release rows alike (a release is a row with profile null,
	// wire.ProfileDemand). A failed delivery reports an error and NOTHING in
	// the batch is recorded as published — the next reconciliation retries
	// every un-delivered row (a demand row and its release are never silently
	// lost, and the ledger never pretends demand vanished that is still
	// standing).
	PublishProfileDemand(rows []wire.ProfileDemand) error
}

// profileDemandKey is one standing demand's identity: who demanded which
// profile on which entry. The demand_id is minted deterministically from it,
// so a redelivery or re-publish is idempotent and a release names exactly the
// demand it ends.
type profileDemandKey struct {
	source  string
	entry   string
	profile string
}

// profileDemandID mints the deterministic demand row identity (the event id):
// stable per (source, entry, profile) across reconciliations and restarts, so
// the release row carries the same id as the demand it ends.
func profileDemandID(k profileDemandKey) string {
	sum := sha256.Sum256([]byte(k.source + "\x00" + k.entry + "\x00" + k.profile))
	return "pd-" + hex.EncodeToString(sum[:8])
}

// noteProfileDemand records one waiting job's standing demand on pair
// (entry, profile): the head of the pair is the strongest-demanding job
// (betterDemand), and the pair preempts when this job does. Both demand
// sources — a named-model hold (INV-queue-14) and a `current` persona's
// `card@model` pin (INV-config-12) — feed this one pair table, so a pair's
// head and preempt verdict are chosen among ALL its demanders.
func (q *Queue) noteProfileDemand(head map[profileDemandKey]Job, preempt map[profileDemandKey]bool, j Job, entry, profile string, rows []Job, now time.Time) {
	k := profileDemandKey{source: wire.ProfileDemandSourceQueue, entry: entry, profile: profile}
	if h, ok := head[k]; !ok || betterDemand(j, h) {
		head[k] = j
	}
	if q.demandPreempts(j, entry, rows, now) {
		preempt[k] = true
	}
}

// betterDemand reports whether job a's demand should head pair (entry,
// profile) over job b's: the stronger admitted band first (band 1 is the
// strongest — INV-queue-3/4, the dispatch pick's own direction), then the
// longer wait, then the admission sequence (Job.Seq — never the job id, a
// uid-derived hash). It never reclassifies either priority — it only orders
// the published rows by the admitted facts. The original parity: mg3's
// `_remote_profile_policy._ordered_pending` sorts the same demand by
// (priority, submitted_at, job_id) ascending.
func betterDemand(a, b Job) bool {
	if a.Priority != b.Priority {
		return a.Priority < b.Priority
	}
	if a.QueuedAt != b.QueuedAt {
		return a.QueuedAt < b.QueuedAt
	}
	return a.Seq < b.Seq
}

// profileDemandCurrent computes the standing demand rows in publication
// order: queue-demand rows first, in the queue's priority order over their
// head jobs; then the operator selections (by entry). An unreadable queue
// state reports an error and publishes nothing (fail-safe). Only a WAITING
// job in the named-model hold on a registered remote slot's entry stands.
func (q *Queue) profileDemandCurrent() ([]wire.ProfileDemand, error) {
	rows, err := q.store.listQueued()
	if err != nil {
		return nil, err
	}
	now := q.clock.Now()
	at := float64(now.Unix()) + float64(now.Nanosecond())/1e9

	head := map[profileDemandKey]Job{}
	preempt := map[profileDemandKey]bool{}
	for _, j := range rows {
		if j.Status != StatusQueued {
			continue // only a WAITING job is standing demand
		}
		if j.NamedModel != "" {
			// Named-model hold demand (INV-queue-14): the job's exact named
			// profile on its target entry, while it stands in the hold.
			if !q.order.namedModelHeld(j) {
				continue // its exact profile is loaded: no hold demand
			}
			entry := q.order.slotFor(j)
			if entry == "" {
				continue // no chain entry to demand from
			}
			slot, ok := q.reg.Slot(entry)
			if !ok {
				continue // registered remote slots switch profiles; local entries demand nothing here
			}
			if _, ok := slot.Profiles()[j.NamedModel]; !ok {
				continue // demand exists only for a registered remote PROFILE of the entry (INV-config-8 `profiles`)
			}
			q.noteProfileDemand(head, preempt, j, entry, j.NamedModel, rows, now)
			continue
		}
		// Pin demand (INV-config-12 `card@model`, 2026-12-09): a `current`
		// persona names no model, but every chain entry it PINS names the
		// profile that entry must serve to run it. When that pin is a
		// registered profile of a remote-slot entry and is not loaded now, the
		// waiting job raises the SAME switch demand a named job does — this is
		// what lets the queue switch a remote slot's profile by itself (the
		// work/review lanes pin `remote-device-a@<profile>` and run `current`). The
		// actor's served-identity clause (identityWant: named > pin > binding)
		// already resolves the pin at dispatch, so a loaded pin profile serves
		// the job with no further change. Demand stays data: this mints no hold
		// and no authority (INV-queue-17).
		p, ok := q.reg.Persona(j.Persona)
		if !ok {
			continue
		}
		for _, entry := range q.order.chainsFor(j) {
			if entry == "" {
				continue
			}
			slot, ok := q.reg.Slot(entry)
			if !ok {
				continue // registered remote slots switch profiles; local entries demand nothing here
			}
			pin, pinned := p.ChainModel(entry)
			if !pinned || pin == "" {
				continue // the entry is bare: the persona runs whatever the entry holds (ModelCurrent)
			}
			if _, ok := slot.Profiles()[pin]; !ok {
				continue // the pin is not a registered profile of the entry: no switch demand
			}
			if q.order.profiles.EntryProfile(entry) == pin {
				continue // the pinned profile is loaded now: the job runs, no demand
			}
			q.noteProfileDemand(head, preempt, j, entry, pin, rows, now)
		}
	}

	ordered := make([]profileDemandKey, 0, len(head))
	for k := range head {
		ordered = append(ordered, k)
	}
	sort.Slice(ordered, func(x, y int) bool {
		return betterDemand(head[ordered[x]], head[ordered[y]])
	})

	out := make([]wire.ProfileDemand, 0, len(ordered)+len(q.profileDemandOperators))
	for _, k := range ordered {
		profile := k.profile
		j := head[k]
		row := wire.ProfileDemand{
			DemandID:   profileDemandID(k),
			Entry:      k.entry,
			Profile:    &profile,
			Source:     k.source,
			DemandOnly: true,
			At:         at,
			Priority:   j.Priority,
			// 2026-10-29 final-wire item 4: the demand's chat/coding class
			// rides the PERSONA'S CAPABILITY (llm.coding vs llm.chat — the
			// caller's model name IS the persona), never the HTTP route. A
			// named-model hold demand is switch demand regardless of class.
			Class: q.demandClass(j),
			// 2026-10-29 final-wire item 1: the demand's proven row (the
			// queue/demand.go DemandRow mirror — the cold gate's
			// fallback-demand evidence): resident unit + job id + live owner
			// proof. Unproven rows carry what is known and the gate still
			// adjudicates "unknown or unproven demand is not authority".
			Unit:     q.demandUnitOf(j, k.entry),
			JobID:    j.JobID,
			Eligible: true, // it stands in the entry's named-model hold: eligible fallback demand for the entry
			Preempt:  preempt[k],
		}
		if q.demand != nil {
			row.LiveOwnerProof = q.demand.LiveOwnerProof(j)
			if row.LiveOwnerProof == "" {
				// Switch demand by definition (2026-10-29 decided semantics):
				// whether the job stands in the INV-queue-14 named-model hold
				// or on its `current` persona's `card@model` pin (INV-config-12,
				// 2026-12-09), the wait is the demand's own authority and the
				// claimed active job id is the live backing
				// (PREEMPT_REQUIRE_BACKING's job-id clause) — a held job can
				// hold no lease, so a lease proof must never gate its switch
				// demand (the catch-22 that starved every named switch).
				row.LiveOwnerProof = "job:" + j.JobID
			}
		}
		out = append(out, row)
	}
	entries := make([]string, 0, len(q.profileDemandOperators))
	for e := range q.profileDemandOperators {
		entries = append(entries, e)
	}
	sort.Strings(entries)
	for _, e := range entries {
		profile := q.profileDemandOperators[e]
		k := profileDemandKey{source: wire.ProfileDemandSourceOperator, entry: e, profile: profile}
		out = append(out, wire.ProfileDemand{
			DemandID:   profileDemandID(k),
			Entry:      e,
			Profile:    &profile,
			Source:     k.source,
			DemandOnly: true,
			At:         at,
		})
	}
	return out, nil
}

// demandPreempts is the band-window verdict a demand row carries
// (docs/QUEUE_PLAN.md A.2-11): the demanding job j outweighs the entry's
// loaded runtime's queued work when its aged band there is strictly stronger
// than the strongest aged band of that work, or when j is foreign and due
// there. With no queued work for the loaded runtime it is false: the
// execution side's demand_preemption_seconds and idle grace decide, as
// before. A pair's row preempts when any of its waiting jobs does (the head
// is chosen by admitted band, so a due job of a weaker admitted band may
// stand behind it).
func (q *Queue) demandPreempts(j Job, entry string, rows []Job, now time.Time) bool {
	o := q.order
	at := float64(now.Unix())
	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	loaded := o.loadedRuntime[entry]
	if loaded == "" || o.runtimeOn == nil {
		return false
	}
	batch := 0
	for _, k := range rows {
		if k.Status != StatusQueued || o.runtimeOn(k, entry) != loaded {
			continue
		}
		if b := o.ageOnLocked(k, entry, at); batch == 0 || b < batch {
			batch = b
		}
	}
	if batch == 0 {
		return false
	}
	if o.ageOnLocked(j, entry, at) < batch {
		return true
	}
	_, foreign := o.foreignLocked(j, entry)
	return foreign && o.dueLocked(j, entry, at)
}

// demandClass derives the demand's chat/coding class from the demanding job's
// PERSONA capability set (2026-10-29 final-wire decision item 4: llm.coding vs
// llm.chat — the operator's law: the caller's model name IS the persona; the
// classification rides the capability, never the HTTP route). A persona
// naming llm.coding is the coding class (the stricter identity — a coding
// persona carries llm.chat too); else llm.chat is the chat class; neither
// reads "" (unknown). The two names are the registry's validated capability
// vocabulary (INV-config-3/4), not invented labels.
func (q *Queue) demandClass(j Job) string {
	p, ok := q.reg.Persona(j.Persona)
	if !ok {
		return ""
	}
	caps := p.Capabilities()
	for _, c := range caps {
		if c == "llm.coding" {
			return wire.ProfileDemandClassCoding
		}
	}
	for _, c := range caps {
		if c == "llm.chat" {
			return wire.ProfileDemandClassChat
		}
	}
	return ""
}

// demandUnitOf resolves the demand row's resident unit (demand.go's
// DemandRow.Unit rule: the registered model the job NAMES when it names one,
// else what its persona runs on the entry) — never a hardcoded label.
func (q *Queue) demandUnitOf(j Job, entry string) string {
	unit, _ := q.demandUnit(j, entry)
	if unit != "" {
		return unit
	}
	return j.NamedModel
}

// syncProfileDemand reconciles the published profile-demand set with the
// queue's current standing demand (INV-queue-17, the syncDemand mirror):
// newly standing rows are published in priority order, a standing row whose
// facts sharpened (the pair's head priority) is re-published under the same
// demand_id, rows whose demand stopped standing are released (profile null,
// the row's demand_id), and unchanged rows are never re-published. It is idempotent and runs after every
// mutation of the queued set (through syncDemand) and after every operator
// selection; an unwired seam makes it a no-op. A failed delivery changes
// nothing — the next reconciliation retries the whole un-published delta. It
// reports the delivery error so an explicit caller (SelectProfile) can answer
// the operator honestly; the queued-set trigger ignores it deliberately (the
// retry discipline, never a silent success).
func (q *Queue) syncProfileDemand() error {
	if q.profileDemand == nil {
		return nil
	}
	q.profileDemandMu.Lock()
	defer q.profileDemandMu.Unlock()
	current, err := q.profileDemandCurrent()
	if err != nil {
		// Unreadable queue state: keep the last published set (a release on
		// unreadable state would lie about demand that may still be standing).
		return nil
	}
	type emit struct {
		key profileDemandKey
		row wire.ProfileDemand
	}
	currentKeys := make(map[profileDemandKey]bool, len(current))
	var demands []emit
	for _, row := range current {
		k := profileDemandKey{source: row.Source, entry: row.Entry, profile: *row.Profile}
		currentKeys[k] = true
		if old, ok := q.profileDemandPublished[k]; ok && old.Priority == row.Priority && old.Preempt == row.Preempt {
			continue // standing with unchanged facts: not re-published
		}
		demands = append(demands, emit{k, row})
	}
	var released []profileDemandKey
	for k := range q.profileDemandPublished {
		if !currentKeys[k] {
			released = append(released, k)
		}
	}
	sort.Slice(released, func(x, y int) bool {
		a, b := released[x], released[y]
		if a.source != b.source {
			return a.source < b.source
		}
		if a.entry != b.entry {
			return a.entry < b.entry
		}
		return a.profile < b.profile
	})
	// Releases go before demands in one batch: a re-selection or a head change
	// is never momentarily two standing demands downstream.
	pending := make([]emit, 0, len(demands)+len(released))
	for _, k := range released {
		release := q.profileDemandPublished[k]
		release.Profile = nil // the release is the demand's own row, profile null
		release.Priority = 0
		release.Preempt = false
		pending = append(pending, emit{k, release})
	}
	pending = append(pending, demands...)
	if len(pending) == 0 {
		return nil
	}
	batch := make([]wire.ProfileDemand, 0, len(pending))
	for _, e := range pending {
		batch = append(batch, e.row)
	}
	if err := q.profileDemand.PublishProfileDemand(batch); err != nil {
		// Failed delivery (failures.md Root 4/11: never swallow it silently):
		// nothing is recorded, so the next reconciliation re-emits every
		// un-delivered demand and release.
		return err
	}
	for _, e := range pending {
		if e.row.Profile != nil {
			q.profileDemandPublished[e.key] = e.row
		} else {
			delete(q.profileDemandPublished, e.key)
		}
	}
	return nil
}

// SelectProfile records and publishes the operator's explicit profile
// selection for a chain entry (INV-queue-17's operator source — the
// named-profiles-for-explicit-selection precedent). profile names the
// selected registered profile identity (opaque data, never interpreted — the
// same namespace as a job's named_model); profile "" CLEARS the entry's
// selection (its standing row is released). It is demand data and nothing
// else: no hold, no routing, no switch authority — the named entry's own
// actor decides (INV-execution-19). The entry must be a registered remote
// slot and the profile a registered profile OF THAT ENTRY (INV-config-8
// `profiles`); anything else is refused by name.
func (q *Queue) SelectProfile(entry, profile string) error {
	if entry == "" {
		return errors.New("profile demand: entry is required")
	}
	slot, ok := q.reg.Slot(entry)
	if !ok {
		return errors.New("profile demand: unknown remote entry " + entry)
	}
	if profile != "" {
		if _, ok := slot.Profiles()[profile]; !ok {
			return errors.New("profile demand: unknown profile " + profile + " on entry " + entry)
		}
	}
	q.profileDemandMu.Lock()
	if profile == "" {
		delete(q.profileDemandOperators, entry)
	} else {
		q.profileDemandOperators[entry] = profile
	}
	q.profileDemandMu.Unlock()
	return q.syncProfileDemand()
}
