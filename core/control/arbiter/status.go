package arbiter

// Read-only lease-status enumeration (the switch's idle-boundary source,
// an internal design note §2(c) / docs/contracts/gateway.md Wire "GPU status").
//
// OpenLeases is strictly side-effect-free like Claimable (claimable.go): it
// takes no lease, writes no row, purges no claim and changes no decision. It
// enumerates the arbiter's OWN persisted lease rows (lease_state, INV-arbiter-9:
// exactly one row per owner) and reports each open one as data.
//
// Honesty rules (the same discipline as ClaimableReport — failures.md Root 4:
// a fallback value must be distinguishable from a legitimate one):
//
//   - "open" means a lease the arbiter still holds: every persisted row that
//     is NOT a released one. A released row persists only as the flip-hold
//     anchor (INV-arbiter-5) and is no longer a live lease by the arbiter's
//     own rule (holder.leaseLive — a live PID alone cannot keep it alive), so
//     it is not reported as an open lease and cannot fake "busy" at the idle
//     gate. An expired-but-unreleased row IS reported: expiry is not proof
//     the job stopped (INV-arbiter-9 bounds the grant; the row is authority
//     until release or reap).
//   - OwnerProven is true only when the row's RECORDED owner identity (PID +
//     start-ticks, INV-arbiter-1) verifies against the kernel THIS cycle. An
//     unproven owner is flagged false and the row is still reported — an
//     unreaped row with an unverified owner is exactly the state where
//     idleness cannot be proven, so it is never hidden and never assumed dead.
//   - The recorded priority rides UNCHANGED (INV-queue-4): the read reports
//     what the row records and never re-ranks, defaults or clamps it.
//   - A store read that fails is an ERROR, never a fabricated empty list: the
//     caller must fail closed (the idle gate refuses `leases-unverified`), the
//     same way a claimable read reports unreported rather than guessed zeros.

import (
	"fmt"
	"time"
)

// OpenLease is one open (non-released) lease row's read-only status
// projection. It is DATA, not a decision: GET /api/gpu/status projects these
// fields (docs/contracts/gateway.md), and the gateway owns that wire shape
// (lease.go's "the gateway is a thin pass-through that owns the WIRE FORM and
// nothing else" applied to the status read).
type OpenLease struct {
	// LeaseID is the lease identity the row is keyed by (the owner id — the
	// same identity acquire/renew/release address it as).
	LeaseID string
	// Card is the exact card id the row occupies (INV-arbiter-10: no aliasing).
	Card string
	// Role is the row's recorded role/unit hint (the arbiter's host-RAM
	// exclusion lookup key), reported verbatim as recorded.
	Role string
	// ActiveJobID is the in-flight job the lease backs ("" when the row names
	// none).
	ActiveJobID string
	// Priority is the row's recorded admitted priority, unchanged.
	Priority int
	// OwnerProven is the INV-arbiter-1 live-owner proof for this row: the
	// recorded owner identity (PID + start-ticks) verified live this cycle.
	// False is "unproven", never "dead": the read never invents liveness.
	OwnerProven bool
	// IdleSince is when the arbiter observed this holder idle — not in an
	// active job, holding the card as its warm park (zero while active).
	// ActiveJobID then names the LAST job: a reader that sees a terminal job
	// under a proven owner is looking at a park, not a stuck lease
	// (2026-11-02: persona_a read exactly that as a liveness defect).
	IdleSince time.Time
}

// OpenLeases enumerates every open lease row on every card the store holds
// (rows on cards outside the governed set are still rows and are still
// reported — a hidden row would be a fabricated idle). Deterministic order:
// card, then grant start. Any store error fails the whole read (never a
// partial list that could look like "almost idle").
func (a *Arbiter) OpenLeases() ([]OpenLease, error) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	rows, err := a.store.statusLeaseRows()
	if err != nil {
		return nil, err
	}
	now := a.now()
	out := make([]OpenLease, 0, len(rows))
	for _, row := range rows {
		if row.released {
			// INV-arbiter-5: a released row is the flip-hold anchor residue,
			// not a held lease (see the honesty rules above).
			continue
		}
		h := holderFromRow(row, row.cardID, a.liveness, a.hostram, now)
		out = append(out, OpenLease{
			LeaseID:     row.ownerID,
			Card:        row.cardID,
			Role:        row.role,
			ActiveJobID: row.jobID,
			Priority:    row.priority,
			OwnerProven: h.liveNow(a.checkerFor(row.cardID)),
			IdleSince:   a.idleSince[row.ownerID],
		})
	}
	return out, nil
}

// statusLeaseRows enumerates every persisted lease row (every card), ordered
// by card then grant start so the status read is deterministic. It does not
// filter by liveness or phase; the caller applies the open/leased rule.
func (s *store) statusLeaseRows() ([]leaseRow, error) {
	rows, err := s.db.Query(`
		SELECT owner_id, card_id, role, priority, job_id, job_cap, start, expiry,
			last_heartbeat, created_at, updated_at, flip_anchor_id, flip_anchor_ts,
			flip_hold_until, yielded, yield_until,
			vram_avail_mb, wait_start, withdrawn, owner_pid, owner_start_ticks, released, host_ram_bytes
			FROM lease_state ORDER BY card_id ASC, start ASC`)
	if err != nil {
		return nil, fmt.Errorf("arbiter: read lease rows: %w", err)
	}
	defer rows.Close()
	var out []leaseRow
	for rows.Next() {
		var row leaseRow
		if err := row.scan(rows); err != nil {
			return nil, fmt.Errorf("arbiter: scan lease row: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("arbiter: iterate lease rows: %w", err)
	}
	return out, nil
}

// External claim states: an external requester either holds the card (an
// open lease row) or stands waiting for it (a live waiting claim, which holds
// no lease — a grant deletes the claim).
const (
	ExternalHolding = "holding"
	ExternalWaiting = "waiting"
)

// ExternalClaim is one external requester's standing claim on a card, read
// from the arbiter's own rows (SE-11). "External" is the arbiter's own class:
// a row that names no unit (the YIELD LAW's unit-less requester, decision.go)
// — the arbiter never asks who the requester is. DATA, not a decision: the
// gateway's status read projects it so a report can show what holds or
// awaits a card outside the queue.
type ExternalClaim struct {
	// Card is the exact card id the claim is on (INV-arbiter-10).
	Card string
	// Holder is the requester's lease identity (the row's owner id).
	Holder string
	// State is ExternalHolding or ExternalWaiting.
	State string
	// Priority is the recorded priority, unchanged (INV-queue-4).
	Priority int
	// Since is the anchor the arbiter itself keeps for the claim: a holding
	// lease's first take of the card (created_at, the external turn bound's
	// anchor — a renewal never re-stamps it), a waiting claim's original
	// arrival (created_at, the band window's anchor — a refresh never
	// re-stamps it).
	Since time.Time
}

// ExternalClaims enumerates every external claim, holding then waiting, each
// in card order. Side-effect-free like OpenLeases: a waiting claim past its
// card's refusal-freshness window is not live and is not reported (the fence
// reads apply the same window), but nothing is purged. A withdrawn claim is
// terminal and is not reported. Any store error fails the whole read.
func (a *Arbiter) ExternalClaims() ([]ExternalClaim, error) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	rows, err := a.store.statusLeaseRows()
	if err != nil {
		return nil, err
	}
	out := []ExternalClaim{}
	for _, row := range rows {
		if row.released || row.role != "" {
			continue
		}
		out = append(out, ExternalClaim{Card: row.cardID, Holder: row.ownerID,
			State: ExternalHolding, Priority: row.priority, Since: row.createdAt})
	}
	cards, err := a.store.claimCards()
	if err != nil {
		return nil, err
	}
	now := a.now()
	for _, card := range cards {
		claims, err := a.store.waitClaimsView(card, now, a.claimFresh(card))
		if err != nil {
			return nil, err
		}
		for _, c := range claims {
			if c.Withdrawn || c.Unit != "" {
				continue
			}
			out = append(out, ExternalClaim{Card: card, Holder: c.OwnerID,
				State: ExternalWaiting, Priority: c.Priority, Since: c.CreatedAt})
		}
	}
	return out, nil
}
