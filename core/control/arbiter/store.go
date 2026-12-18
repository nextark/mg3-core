package arbiter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// errInjectedStore is the injected insert failure of the failInsertOnce test
// seam (store struct): the atomic-persist case pins that a failed lease-row
// write rolls the grant's own handoff back and erases no prior obligation.
var errInjectedStore = errors.New("injected store failure")

// store persists the arbiter's own lease row per owner (INV-arbiter-9: exactly
// one row per owner, owner PK) plus the durable waiting-claim rows
// (INV-arbiter-11). It owns its own database file and never touches any other
// component's store.
type store struct {
	db *sql.DB
	// lapsed hears every waiting claim the store purges for age
	// (INV-arbiter-11): the end of a claim's life is a change the journal
	// names (external.go noteClaimLapsed). nil hears nothing.
	lapsed func(card string, c waitClaim, fresh time.Duration)

	// ownerStateReads counts the owner-row point reads (ownerState). The
	// claimable view's pin  counts these: the
	// view must read each distinct claim owner's row once per view, not once
	// per standing claim.
	ownerStateReads atomic.Int64

	// holdersOnCardReads counts the per-card holder-row scans (holdersOnCard).
	// The claimable view's pin  counts these:
	// the view's host-lock scan reuses the card holder rows the view loop
	// just read in the same hold, instead of re-reading them.
	holdersOnCardReads atomic.Int64

	// claimReads counts the waiting-claim reads (waitClaims and
	// waitClaimsView, both through readClaims). The claimable view's pin
	//  counts these: the view's flip aspect
	// must answer its demand-pressure question from the view's own claim
	// read, not a second (purging) read of a set already in hand.
	claimReads atomic.Int64

	// failInsertOnce is a TEST SEAM (same-package, review 2026-12-11
	// blocker 4): when set, the next insert() answers an injected error once
	// (the atomic-persist case: a failed lease-row write must erase no prior
	// obligation). Production never sets it.
	failInsertOnce bool

	// failClaimReadOnce is a TEST SEAM (same-package): when set, the next
	// waiting-claim read (waitClaims / waitClaimsView through readClaims)
	// answers an injected error once, so a test can prove a claim-gated
	// decision fails CLOSED (no flip on an unreadable claim set) rather than
	// acting on a guess. Production never sets it.
	failClaimReadOnce bool
}

// newStore opens (creating if absent) a SQLite database at path with the
// arbiter's schema, or an in-memory store when path is empty (tests).
func newStore(path string) (*store, error) {
	var (
		db  *sql.DB
		err error
	)
	if path == "" {
		db, err = sql.Open("sqlite", ":memory:")
	} else {
		db, err = sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	}
	if err != nil {
		return nil, fmt.Errorf("arbiter: open store %q: %w", path, err)
	}
	// SQLite serializes writers; a single arbiter owns this file.
	db.SetMaxOpenConns(1)
	if err := db.PingContext(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("arbiter: ping store %q: %w", path, err)
	}
	s := &store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// createSchema creates the lease_state and wait_claims tables (idempotent). It
// is always preceded by the mandatory schema-version check in migrate
// (REWRITE §3.2). Note there is no refusal_kind/refusal_until column: the
// durable refusal evidence is the waiting claim (INV-arbiter-11, schema v4).
func (s *store) createSchema() error {
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS lease_state ( -- mg3-idiom: idempotent create behind migrate()'s schema-version check (REWRITE and HARDENING 3.2); the version switch above owns the gate owner=arbiter
			owner_id         TEXT PRIMARY KEY,
			card_id          TEXT NOT NULL,
			role             TEXT NOT NULL DEFAULT '',
			priority         INTEGER NOT NULL DEFAULT 0,
			job_id           TEXT NOT NULL DEFAULT '',
			job_cap          TEXT NOT NULL DEFAULT '',
			start            TEXT NOT NULL,
			expiry           TEXT NOT NULL,
			last_heartbeat   TEXT NOT NULL,
			created_at       TEXT NOT NULL,
			updated_at       TEXT NOT NULL,
			flip_anchor_id   TEXT NOT NULL DEFAULT '',
			flip_anchor_ts   TEXT NOT NULL,
			flip_hold_until  TEXT NOT NULL,
			yielded          INTEGER NOT NULL DEFAULT 0,
			yield_until      TEXT NOT NULL,
			vram_avail_mb    INTEGER NOT NULL DEFAULT 0,
			wait_start       TEXT NOT NULL DEFAULT '',
			withdrawn        INTEGER NOT NULL DEFAULT 0,
			owner_pid        INTEGER NOT NULL DEFAULT 0,
			owner_start_ticks INTEGER NOT NULL DEFAULT 0,
			released         INTEGER NOT NULL DEFAULT 0,
			host_ram_bytes   INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
		s.db.Close()
		return fmt.Errorf("arbiter: create lease_state: %w", err)
	}
	// INV-arbiter-11: the durable waiting-claim row. claim_id is a per-card
	// sequence so the same client/job on one card has one durable claim; a grant
	// consumes the matching claim, and a verified death or explicit withdrawal
	// removes it.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS wait_claims ( -- mg3-idiom: idempotent create behind migrate()'s schema-version check (REWRITE and HARDENING 3.2); the version switch above owns the gate owner=arbiter
			card_id       TEXT NOT NULL,
			claim_id      TEXT NOT NULL,
			owner_id      TEXT NOT NULL,
			client_id     TEXT NOT NULL DEFAULT '',
			job_id        TEXT NOT NULL DEFAULT '',
			unit          TEXT NOT NULL DEFAULT '',
			created_at    TEXT NOT NULL,
			priority      INTEGER NOT NULL DEFAULT 0,
			wait_start    TEXT NOT NULL,
			withdrawn     INTEGER NOT NULL DEFAULT 0,
			host_ram_bytes INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (card_id, claim_id)
		)`); err != nil {
		s.db.Close()
		return fmt.Errorf("arbiter: create wait_claims: %w", err)
	}
	return nil
}

// leaseRow is the arbiter's own persisted lease row: the internal holder state
// the arbiter owns, not the wire.Lease envelope (which carries no card, role,
// priority, job, anchor, identity or flip-hold fields).
type leaseRow struct {
	ownerID       string
	cardID        string
	role          string
	priority      int
	jobID         string
	jobCap        string
	start         time.Time
	expiry        time.Time
	lastHeartbeat time.Time
	createdAt     time.Time
	updatedAt     time.Time
	flipAnchorID  string // reserved handle column (written empty — the anchor's one source of truth is flipAnchorTS; see insert)
	flipAnchorTS  time.Time
	flipHoldUntil time.Time
	yielded       bool
	yieldUntil    time.Time
	vramAvailMB   int
	waitStart     time.Time
	withdrawn     bool
	ownerPID      int
	ownerStart    int64
	// released marks the lease RELEASED (the borrower's Release landed) while
	// the row persists as the flip-hold anchor (INV-arbiter-5 deferred
	// restore). A released row is no longer a live lease: a live PID alone
	// cannot keep it as one (INV-arbiter-11's withdrawal rule applied to the
	// holder), so it never holds the host-RAM lock (INV-arbiter-12).
	released bool
	// hostRAMBytes is the external borrower's declared host-RAM need the lease
	// was granted with (INV-arbiter-13); 0 = undeclared.
	hostRAMBytes int64
}

// scan decodes one row into a leaseRow. Every TEXT-stored time column is read
// as a string and parsed with parseStoreTime (INV-arbiter-9), matching the
// RFC3339Nano encoding insert applies — a raw time.Time cannot round-trip across
// the TEXT affinity of those columns.
func (r *leaseRow) scan(scanner interface{ Scan(dest ...any) error }) error {
	var (
		priority      int
		yielded       int
		flipAnchorTS  string
		anchorID      sql.NullString
		waitStart     sql.NullString
		withdrawn     int
		ownerPID      int
		ownerStart    int64
		released      int
		start         string
		expiry        string
		lastHeartbeat string
		createdAt     string
		updatedAt     string
		flipHoldUntil string
		yieldUntil    string
	)
	err := scanner.Scan(
		&r.ownerID, &r.cardID, &r.role, &priority, &r.jobID, &r.jobCap,
		&start, &expiry, &lastHeartbeat, &createdAt, &updatedAt,
		&anchorID, &flipAnchorTS, &flipHoldUntil,
		&yielded, &yieldUntil, &r.vramAvailMB,
		&waitStart, &withdrawn,
		&ownerPID, &ownerStart,
		&released, &r.hostRAMBytes,
	)
	if err != nil {
		return err
	}
	r.priority = priority
	r.yielded = yielded != 0
	r.flipAnchorID = anchorID.String
	if r.flipAnchorTS, err = parseStoreTime(flipAnchorTS); err != nil {
		return err
	}
	if r.start, err = parseStoreTime(start); err != nil {
		return err
	}
	if r.expiry, err = parseStoreTime(expiry); err != nil {
		return err
	}
	if r.lastHeartbeat, err = parseStoreTime(lastHeartbeat); err != nil {
		return err
	}
	if r.createdAt, err = parseStoreTime(createdAt); err != nil {
		return err
	}
	if r.updatedAt, err = parseStoreTime(updatedAt); err != nil {
		return err
	}
	if r.flipHoldUntil, err = parseStoreTime(flipHoldUntil); err != nil {
		return err
	}
	if r.yieldUntil, err = parseStoreTime(yieldUntil); err != nil {
		return err
	}
	if waitStart.Valid {
		r.waitStart, err = parseStoreTime(waitStart.String)
		if err != nil {
			return err
		}
	}
	r.withdrawn = withdrawn != 0
	r.ownerPID = ownerPID
	r.ownerStart = ownerStart
	r.released = released != 0
	return nil
}

// store encodes a time for SQLite storage (INV-arbiter-9).
func parseStoreTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// insert persists a holder's own lease row (INV-arbiter-9: one row per owner).
// Every stored time column is encoded as RFC3339Nano so scan's parseStoreTime
// round-trips it (INV-arbiter-9); a zero time encodes as ” via formatTime.
//
// The flip-anchor pair (flip_anchor_id, flip_anchor_ts) writes the anchor TIME
// into flip_anchor_ts and nothing into flip_anchor_id: the anchor ts is the one
// source of truth (INV-arbiter-5's inherited flip anchor and the release-side
// restore-or-defer fallback), and flip_anchor_id stays a reserved handle. The
// 2026-11-01 column-swap defect wrote formatTime(flipAnchorTS) into the ID
// column and ” into the TS column, so the anchor never survived a store
// round-trip: every renewal re-anchored the 600s hysteresis clock and the owed
// restore debt was dropped at reap (lane-a D2).
//
// created_at is the first take of the row's CURRENT job: written at the
// INSERT (from the grant's start) and re-stamped by the conflict UPDATE only
// when the write names another job (CO-66b) — no renewal, re-grant or
// release-write of the same job ever re-stamps it (the external turn bound's
// unevadable anchor, renew.go).
func (s *store) insert(h *holder, card string) error {
	if s.failInsertOnce {
		s.failInsertOnce = false
		return fmt.Errorf("arbiter: write lease row: %w", errInjectedStore)
	}
	now := formatTime(time.Now().UTC())
	_, err := s.db.Exec(`
		INSERT INTO lease_state
			(owner_id, card_id, role, priority, job_id, job_cap,
			 start, expiry, last_heartbeat, created_at, updated_at,
			 flip_anchor_id, flip_anchor_ts, flip_hold_until,
			 yielded, yield_until, vram_avail_mb,
			 wait_start, withdrawn, owner_pid, owner_start_ticks, released, host_ram_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(owner_id) DO UPDATE SET
			card_id = excluded.card_id,
			role = excluded.role,
			priority = excluded.priority,
			created_at = CASE WHEN lease_state.job_id = excluded.job_id
				THEN lease_state.created_at ELSE excluded.created_at END,
			job_id = excluded.job_id,
			job_cap = excluded.job_cap,
			start = excluded.start,
			expiry = excluded.expiry,
			last_heartbeat = excluded.last_heartbeat,
			updated_at = excluded.updated_at,
			flip_anchor_id = excluded.flip_anchor_id,
			flip_anchor_ts = excluded.flip_anchor_ts,
			flip_hold_until = excluded.flip_hold_until,
			yielded = excluded.yielded,
			yield_until = excluded.yield_until,
			vram_avail_mb = excluded.vram_avail_mb,
			wait_start = excluded.wait_start,
			withdrawn = excluded.withdrawn,
			owner_pid = excluded.owner_pid,
			owner_start_ticks = excluded.owner_start_ticks,
			released = excluded.released,
			host_ram_bytes = excluded.host_ram_bytes`,
		h.id, card, h.role, h.priority, h.jobID, h.jobCap,
		formatTime(h.start), formatTime(h.expiry), formatTime(h.lastHB),
		formatTime(h.start), now,
		"", formatTime(h.flipAnchorTS),
		formatTime(h.flipHoldUntil),
		// the yielded mark persists WITH its yield window (yield_until was
		// already written; the hardcoded 0 left the routing's `onWinner.yielded`
		// permanently blind — the 2026-11-01 boundary-yield finding).
		boolToInt(h.yielded), formatTime(h.yieldUntil), h.vramAvailMB,
		waitStartToStore(h.waitStart), boolToInt(h.withdrawn),
		h.claimedPID, h.claimedStartTicks, boolToInt(h.released), h.hostRAMBytes,
	)
	if err != nil {
		return fmt.Errorf("arbiter: write lease row: %w", err)
	}
	return nil
}

// formatTime encodes a stored time column as RFC3339Nano, or ” for a zero time.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// waitStartToStore encodes the wait-start anchor for storage. A zero anchor
// round-trips as ” (a holder that is not waiting), never NULL against the
// NOT NULL column.
func waitStartToStore(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// boolToInt encodes a bool as 0/1 for a NOT NULL INTEGER column.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ownerState loads the persisted lease row for one owner (INV-arbiter-9: the
// owner's row, or a zero value with no rows when the owner is new).
func (s *store) ownerState(id string) (leaseRow, bool, error) {
	s.ownerStateReads.Add(1)
	var row leaseRow
	var exist bool
	err := row.scan(s.db.QueryRow(
		`SELECT owner_id, card_id, role, priority, job_id, job_cap, start, expiry,
			last_heartbeat, created_at, updated_at, flip_anchor_id, flip_anchor_ts,
			flip_hold_until, yielded, yield_until,
			vram_avail_mb, wait_start, withdrawn, owner_pid, owner_start_ticks, released, host_ram_bytes
			FROM lease_state WHERE owner_id = ?1`, id))
	if err == sql.ErrNoRows {
		return leaseRow{}, false, nil
	}
	if err != nil {
		return leaseRow{}, true, fmt.Errorf("arbiter: read lease row: %w", err)
	}
	exist = true
	return row, exist, nil
}

// holdersOnCard enumerates the persisted lease rows on one card (INV-arbiter-1,
// INV-arbiter-5: the full card view drives equal-priority and flip decisions).
// It does not filter by liveness; the caller reconstructs and verifies each
// holder's live identity before using it.
func (s *store) holdersOnCard(card string) ([]leaseRow, error) {
	s.holdersOnCardReads.Add(1)
	rows, err := s.db.Query(`
		SELECT owner_id, card_id, role, priority, job_id, job_cap, start, expiry,
			last_heartbeat, created_at, updated_at, flip_anchor_id, flip_anchor_ts,
			flip_hold_until, yielded, yield_until,
			vram_avail_mb, wait_start, withdrawn, owner_pid, owner_start_ticks, released, host_ram_bytes
			FROM lease_state WHERE card_id = ?1 ORDER BY start ASC`, card)
	if err != nil {
		return nil, fmt.Errorf("arbiter: read card holders: %w", err)
	}
	defer rows.Close()
	var out []leaseRow
	for rows.Next() {
		var row leaseRow
		if err := row.scan(rows); err != nil {
			return nil, fmt.Errorf("arbiter: scan holder: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// delete removes an owner's row (INV-arbiter-11: a withdrawn claim disappears).
func (s *store) delete(id string) error {
	if _, err := s.db.Exec(`DELETE FROM lease_state WHERE owner_id = ?1`, id); err != nil {
		return fmt.Errorf("arbiter: delete lease row: %w", err)
	}
	if _, err := s.db.Exec(`DELETE FROM wait_claims WHERE owner_id = ?1`, id); err != nil {
		return fmt.Errorf("arbiter: delete wait claims: %w", err)
	}
	return nil
}
