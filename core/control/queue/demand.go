package queue

import "time"

// Host-RAM exclusion-class waiting demand (INV-arbiter-12 / INV-execution-6:
// "The queue publishes the exclusion class's waiting demand as a typed row
// (resident unit + job id + live owner proof) in the card's demand ledger;
// unknown or unproven demand is not authority.").

// DemandRow is one typed waiting-demand row: the resident unit (the registered
// model key the waiting job needs), the job id driving the demand, and the
// live owner proof of the demand's holder. It mirrors
// core/execution/lifecycle.DemandRow's contract (the queue imports no
// execution code, D15): a row is authority only when Proven() — unknown or
// unproven demand is never published and never counted.
type DemandRow struct {
	// Unit is the resident unit the demand belongs to (a registered model key).
	Unit string
	// JobID is the waiting job driving the demand.
	JobID string
	// LiveOwnerProof is the live owner proof of the demand's holder (opaque
	// data, compared never interpreted — INV-config-5).
	LiveOwnerProof string
}

// Proven reports whether the row is proven demand: resident unit + job id +
// live owner proof all present (the lifecycle.DemandRow.Proven mirror).
func (d DemandRow) Proven() bool {
	return d.Unit != "" && d.JobID != "" && d.LiveOwnerProof != ""
}

// DemandLedger is the card's demand-ledger seam (INV-arbiter-12, D15): the
// queue publishes the exclusion class's waiting demand through it and withdraws
// a row the moment its job stops waiting. The seam implementation (the control
// wiring's lease client) carries the rows to the arbiter's demand ledger; the
// queue never imports the arbiter or execution package. A seam implementation
// must not call back into the Queue (the tracker lock is held across the calls).
type DemandLedger interface {
	// LiveOwnerProof resolves the live owner proof behind a waiting job's
	// demand. Empty means unproven demand: the row is never published
	// ("unknown or unproven demand is not authority").
	LiveOwnerProof(j Job) string
	// PublishDemand publishes the proven typed rows for jobs waiting on the
	// exclusion-class resident unit served by chain entry. A failed delivery
	// reports an error and NONE of the batch is recorded as published — the
	// next reconciliation retries it (a demand row is never silently lost).
	PublishDemand(entry string, rows []DemandRow) error
	// WithdrawDemand withdraws the rows of jobs that stopped waiting on entry.
	// A failed withdrawal reports an error and the rows stay published (the
	// next reconciliation retries; the ledger never pretends demand vanished).
	WithdrawDemand(entry string, jobIDs []string) error
	// SignalWait publishes/refreshes ONE queued job's general waiting demand
	// on entry (the original's signal_demand — _lease_wait.py publish_demand ->
	// arbiter.signal_demand: a renewable waiting claim per (client, job),
	// refreshed while the work waits, independent of any acquire attempt).
	// This is the demand class the handoff fence reads: it needs no
	// live-owner proof (it is queue-owned demand, not the exclusion class's
	// lease-holder row) and its liveness is the queue's refresh cadence.
	SignalWait(entry, jobID string, priority int, unit string) error
	// WithdrawWait removes the waiting demand of jobs that stopped waiting on
	// entry (the original's withdraw_demand -> waiters.without: the row is
	// removed, so a requeued job's demand comes alive again).
	WithdrawWait(entry string, jobIDs []string) error
}

// demandPublished is one job's published demand row and the entry it was
// published on (so a withdrawal names the same ledger).
type demandPublished struct {
	entry string
	row   DemandRow
}

// demandUnit resolves the resident unit a waiting job demands and whether that
// unit is in the configured host-RAM exclusion class (INV-arbiter-12 /
// INV-execution-6: the class is a config fact — models.json
// `host_ram_exclusion` via config.Model.HostRAMExclusion(); absent the config
// entry the class does not exist and nothing is published). The unit is the
// job's required model: the registered model it names (INV-queue-14) when it
// names one, else what its persona runs on that chain entry (the entry's
// `card@model` pin, else the bound model, INV-config-10/12) — never a
// hardcoded label.
func (q *Queue) demandUnit(j Job, entry string) (string, bool) {
	if j.NamedModel != "" {
		if m, ok := q.reg.Model(j.NamedModel); ok {
			return j.NamedModel, m.HostRAMExclusion()
		}
	}
	m, ok := q.reg.ModelForPersonaOn(j.Persona, entry)
	if !ok {
		return "", false
	}
	return m.ID(), m.HostRAMExclusion()
}

// waitingDemandRows computes the PROVEN waiting-demand rows for the exclusion
// class: one row per queued (waiting) job whose resident unit is host-RAM
// excluded, carrying the job's chain entry (the ledger it belongs to). An
// unreadable queue state publishes nothing (fail-safe); an unproven row (no
// live owner proof) is never returned (unknown or unproven demand is not
// authority).
func (q *Queue) waitingDemandRows() (map[string]demandPublished, error) {
	rows, err := q.store.listQueued()
	if err != nil {
		return nil, err
	}
	out := make(map[string]demandPublished)
	for _, j := range rows {
		if j.Status != StatusQueued {
			continue // only a WAITING job is waiting demand
		}
		entry := q.order.slotFor(j)
		unit, excluded := q.demandUnit(j, entry)
		if !excluded {
			continue // the exclusion class is a config fact; other demand is not this ledger
		}
		row := DemandRow{Unit: unit, JobID: j.JobID}
		if q.demand != nil {
			row.LiveOwnerProof = q.demand.LiveOwnerProof(j)
		}
		if !row.Proven() {
			continue // unknown or unproven demand is not authority
		}
		out[j.JobID] = demandPublished{entry: entry, row: row}
	}
	return out, nil
}

// syncDemand reconciles the published demand set with the queue's current
// waiting exclusion-class demand (INV-arbiter-12): newly waiting proven rows
// are published, rows whose job stopped waiting are withdrawn (the row's life
// is the job's wait — no demand history survives a job leaving the queue). It
// is idempotent and runs after every mutation of the queued set; an unwired
// seam makes it a no-op. It is also the queued-set-mutation trigger point for
// the INV-queue-17 profile-demand publisher (profiledemand.go), which rides
// the same trigger and keeps its own retry discipline.
// waitSignalRefresh is the queue-owned demand refresh cadence (the original's
// signal_demand republishes continuously — _lease_wait.py's 1s boundary poll;
// here the dispatch pump's pass IS the cadence and this interval bounds how
// stale a claim's freshness clock may get). It is well inside the arbiter's
// REFUSAL_FRESH_SECS=300 claim window (arbiter.py:413), so a waiting job's
// demand never lapses between refreshes however long its job parks.
const waitSignalRefresh = 60 * time.Second

// waitKey identifies one published waiting-claim signal: one queued job's
// demand on one chain entry.
type waitKey struct {
	entry string
	jobID string
}

// waitSigState is one signal's tracker row (delta + refresh bookkeeping).
type waitSigState struct {
	priority int
	at       time.Time
}

func (q *Queue) syncDemand() {
	_ = q.syncProfileDemand() // INV-queue-17 publisher: same trigger, its own tracker
	q.syncWaitClaims()        // THE signal_demand port: every queued job's demand
	if q.demand == nil {
		return
	}
	q.demandMu.Lock()
	defer q.demandMu.Unlock()
	current, err := q.waitingDemandRows()
	if err != nil {
		// Unreadable queue state: keep the last published set (a withdrawal on
		// unreadable state would lie about demand that may still be waiting).
		return
	}
	prev := q.demandPublished
	type batch struct {
		entry string
		rows  []DemandRow
	}
	publish := map[string]*batch{}
	withdraw := map[string][]string{}
	for id, p := range current {
		if old, ok := q.demandPublished[id]; ok && old == p {
			continue
		}
		b := publish[p.entry]
		if b == nil {
			b = &batch{entry: p.entry}
			publish[p.entry] = b
		}
		b.rows = append(b.rows, p.row)
	}
	for id, p := range q.demandPublished {
		if _, ok := current[id]; ok {
			continue
		}
		withdraw[p.entry] = append(withdraw[p.entry], id)
	}
	q.demandPublished = current
	for _, b := range publish {
		if err := q.demand.PublishDemand(b.entry, b.rows); err != nil {
			// Failed delivery (failures.md Root 4/11: never swallow it): the
			// un-delivered rows stay unpublished in the tracker so the next
			// reconciliation retries them.
			for _, r := range b.rows {
				delete(q.demandPublished, r.JobID)
			}
		}
	}
	for entry, ids := range withdraw {
		if err := q.demand.WithdrawDemand(entry, ids); err != nil {
			// A failed withdrawal keeps the rows published: the ledger never
			// pretends demand vanished that is still standing.
			for _, id := range ids {
				if p, ok := prev[id]; ok {
					q.demandPublished[id] = p
				}
			}
		}
	}
}

// syncWaitClaims reconciles the queue-owned waiting-claim signals with the
// queued set (the original's signal_demand port — queuedemand.go's provenance).
// Every queued job's demand is published on EVERY entry of its declared chain
// (the job will occupy one of them) and refreshed on the waitSignalRefresh
// cadence; jobs that stop waiting are withdrawn. The entry set is opaque
// config data (INV-config-5): the seam implementation decides which entries
// name a card. An unreadable queue state keeps the last published set (the
// exclusion-class publisher's rule — a withdrawal on unreadable state would
// lie about demand that may still be waiting).
func (q *Queue) syncWaitClaims() {
	if q.demand == nil {
		return
	}
	q.demandMu.Lock()
	defer q.demandMu.Unlock()
	rows, err := q.store.listQueued()
	if err != nil {
		return
	}
	now := q.clock.Now()
	units := map[waitKey]string{}
	desired := map[waitKey]waitSigState{}
	for _, j := range rows {
		if j.Status != StatusQueued {
			continue // only a WAITING job is waiting demand
		}
		if j.IsRender() {
			// A render job's claim is the render lane's own, made when an
			// executor slot waits for it (owner render:<job_id>, QUEUE_PLAN
			// C.4): a render job with no slot to run it is no demand on a card.
			continue
		}
		for _, entry := range q.order.chainsFor(j) {
			key := waitKey{entry: entry, jobID: j.JobID}
			units[key], _ = q.demandUnit(j, entry)
			desired[key] = waitSigState{priority: j.Priority}
		}
	}
	if q.waitSig == nil {
		q.waitSig = map[waitKey]waitSigState{}
	}
	// Publish new and changed rows, and refresh stale ones (the original's
	// renewable claim: ts renews while the work waits).
	for key, want := range desired {
		have, ok := q.waitSig[key]
		if ok && have.priority == want.priority && now.Sub(have.at) < waitSignalRefresh {
			continue
		}
		if err := q.demand.SignalWait(key.entry, key.jobID, want.priority, units[key]); err != nil {
			continue // retried on the next pass (a demand row is never silently lost)
		}
		q.waitSig[key] = waitSigState{priority: want.priority, at: now}
	}
	// Withdraw rows whose job stopped waiting (the delta's terminal half).
	for key := range q.waitSig {
		if _, ok := desired[key]; ok {
			continue
		}
		if err := q.demand.WithdrawWait(key.entry, []string{key.jobID}); err != nil {
			continue // the ledger keeps the row; the next reconciliation retries
		}
		delete(q.waitSig, key)
	}
}
