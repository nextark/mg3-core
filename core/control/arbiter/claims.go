package arbiter

import (
	"database/sql"
	"fmt"
	"time"
)

// waitClaim is the durable waiting-claim row (INV-arbiter-11).
type waitClaim struct {
	ClaimID   string
	OwnerID   string
	ClientID  string
	JobID     string
	Unit      string // the demand's resident unit (the resident-model class; schema v6)
	Priority  int
	CreatedAt time.Time
	WaitStart time.Time
	Withdrawn bool
	// HostRAMBytes is an external claim's declared host-RAM need (schema v7,
	// INV-arbiter-13); 0 = undeclared. A managed claim's need is its unit's.
	HostRAMBytes int64
}

// claimID builds the durable per-card claim id for a client/job (INV-arbiter-11):
// one claim per (client, job) on a card. An empty job key scopes to the client.
func claimID(client, job string) string {
	if job != "" {
		return "c:" + client + ":" + job
	}
	return "c:" + client
}

// insertClaim persists a fresh waiting-claim row (INV-arbiter-11). A repeat
// refusal by the same client/job is that borrower REFRESHING while waiting: the
// upsert retargets the claim's wait-start anchor to the refresh instant and
// updates priority/owner, while created_at (the original arrival) is kept —
// the refresh extends the claim's life under the refusal-freshness window
// ("borrowers refresh while waiting"). The upsert never touches a WITHDRAWN
// claim: a withdrawn claim is terminal for this (client, job) and a live PID
// alone — a still-running borrower's refresh loop — cannot keep it alive
// (INV-arbiter-11). The guarded upsert records nothing in that case; the
// caller (Arbiter.refuse) still answers with the named card-state refusal.
func (s *store) insertClaim(card string, c waitClaim) error {
	_, err := s.db.Exec(`
		INSERT INTO wait_claims
			(card_id, claim_id, owner_id, client_id, job_id, unit, created_at, priority, wait_start, withdrawn, host_ram_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(card_id, claim_id) DO UPDATE SET
			owner_id = excluded.owner_id,
			unit = excluded.unit,
			host_ram_bytes = excluded.host_ram_bytes,
			priority = excluded.priority,
			wait_start = excluded.wait_start
		WHERE wait_claims.withdrawn = 0`,
		card, c.ClaimID, c.OwnerID, c.ClientID, c.JobID, c.Unit,
		c.CreatedAt.UTC().Format(time.RFC3339Nano), c.Priority,
		waitStartToStore(c.WaitStart), boolToInt(c.Withdrawn), c.HostRAMBytes)
	if err != nil {
		return fmt.Errorf("arbiter: write wait claim: %w", err)
	}
	return nil
}

// waitClaims loads the card's durable waiting claims still live at now: not
// withdrawn, and not past the refusal-freshness window (INV-arbiter-11). Claims
// aged past the window are removed and skipped. Ordering is the scheduling
// law's pure priority (1-5, lower first) with the wait-start as the aging
// tiebreak: the waitlist is the GPU turn queue — enter with your priority, get
// served in turn (2026-10-29 operator design; never FIFO).
func (s *store) waitClaims(card string, now time.Time, fresh time.Duration) ([]waitClaim, error) {
	return s.readClaims(card, now, fresh, true)
}

// waitClaimsView is the SIDE-EFFECT-FREE variant of waitClaims (the report
// paths): it filters expired claims exactly like the fence reads (INV-arbiter-11
// tells the same truth it enforces) but never deletes rows.
func (s *store) waitClaimsView(card string, now time.Time, fresh time.Duration) ([]waitClaim, error) {
	return s.readClaims(card, now, fresh, false)
}

func (s *store) readClaims(card string, now time.Time, fresh time.Duration, purge bool) ([]waitClaim, error) {
	s.claimReads.Add(1)
	// THE TEST SEAM (failClaimReadOnce, store.go): the next claim read answers an
	// injected error once, so a claim-gated decision's fail-closed branch is
	// reachable. Production never sets it.
	if s.failClaimReadOnce {
		s.failClaimReadOnce = false
		return nil, fmt.Errorf("arbiter: read wait claims: %w", errInjectedStore)
	}
	rows, err := s.db.Query(`
		SELECT claim_id, owner_id, client_id, job_id, unit, priority, created_at, wait_start, withdrawn, host_ram_bytes
		FROM wait_claims WHERE card_id = ?1 ORDER BY priority ASC, wait_start ASC`, card)
	if err != nil {
		return nil, fmt.Errorf("arbiter: read wait claims: %w", err)
	}
	defer rows.Close()
	// Drain every row into a slice first; an aged claim is removed afterwards,
	// after the rows are closed. The single-connection SQLite pool
	// (SetMaxOpenConns(1)) would otherwise block forever on that Exec while the
	// Query's rows still hold the only connection.
	var out []waitClaim
	var aged []waitClaim
	for rows.Next() {
		var (
			c         waitClaim
			createdAt sql.NullString
			waitStart sql.NullString
			withdrawn int
		)
		if err := rows.Scan(&c.ClaimID, &c.OwnerID, &c.ClientID, &c.JobID, &c.Unit,
			&c.Priority, &createdAt, &waitStart, &withdrawn, &c.HostRAMBytes); err != nil {
			return nil, fmt.Errorf("arbiter: scan wait claim: %w", err)
		}
		c.CreatedAt, err = parseStoreTime(createdAt.String)
		if err != nil {
			return nil, fmt.Errorf("arbiter: parse created_at: %w", err)
		}
		c.WaitStart, err = parseStoreTime(waitStart.String)
		if err != nil {
			return nil, fmt.Errorf("arbiter: parse wait_start: %w", err)
		}
		c.Withdrawn = withdrawn != 0
		// INV-arbiter-11: a claim that has aged past the refusal-freshness window
		// is expired and is removed (it no longer blocks admission).
		if fresh > 0 && !c.WaitStart.IsZero() && !now.Before(c.WaitStart.Add(fresh)) {
			aged = append(aged, c)
			continue
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if purge {
		for _, c := range aged {
			if err := s.deleteClaim(card, c.ClaimID); err != nil {
				return nil, err
			}
			if s.lapsed != nil {
				s.lapsed(card, c, fresh)
			}
		}
	}
	return out, nil
}

// claimCards lists the cards that carry any waiting-claim row, in card order
// (the status read's enumeration; freshness is the per-card read's rule).
func (s *store) claimCards() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT card_id FROM wait_claims ORDER BY card_id`)
	if err != nil {
		return nil, fmt.Errorf("arbiter: read wait claim cards: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var card string
		if err := rows.Scan(&card); err != nil {
			return nil, fmt.Errorf("arbiter: scan wait claim card: %w", err)
		}
		out = append(out, card)
	}
	return out, rows.Err()
}

// deleteClaim removes a durable waiting-claim row (INV-arbiter-11).
func (s *store) deleteClaim(card, claimID string) error {
	if _, err := s.db.Exec(`DELETE FROM wait_claims WHERE card_id = ?1 AND claim_id = ?2`, card, claimID); err != nil {
		return fmt.Errorf("arbiter: delete wait claim: %w", err)
	}
	return nil
}

// deleteJobClaims removes every claim row of one job on card, whoever recorded
// it (WithdrawQueueDemand: the job stopped waiting).
func (s *store) deleteJobClaims(card, jobID string) error {
	if _, err := s.db.Exec(`DELETE FROM wait_claims WHERE card_id = ?1 AND job_id = ?2`, card, jobID); err != nil {
		return fmt.Errorf("arbiter: delete job claims: %w", err)
	}
	return nil
}

// setClaimWithdrawn flips a waiting-claim row to its withdrawal tombstone
// (INV-arbiter-11: "withdraw on cancel" — withdrawClaim, shared by Release's
// cancel and WithdrawDemand). The row stays as the record that the claim
// disappeared on explicit withdrawal; every reader skips it, and insertClaim's
// guarded upsert never resurrects it — a live PID alone cannot keep a withdrawn
// claim alive.
func (s *store) setClaimWithdrawn(card, claimID string) error {
	if _, err := s.db.Exec(`UPDATE wait_claims SET withdrawn = 1 WHERE card_id = ?1 AND claim_id = ?2`, card, claimID); err != nil {
		return fmt.Errorf("arbiter: withdraw wait claim: %w", err)
	}
	return nil
}

// claimExists reports whether a live (non-withdrawn) (client, job) claim is on
// the card (INV-arbiter-11): a withdrawn claim has disappeared and is not a
// claim a caller can withdraw again.
func (s *store) claimExists(card, claim string) (bool, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM wait_claims WHERE card_id = ?1 AND claim_id = ?2 AND withdrawn = 0`, card, claim).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("arbiter: claim exists: %w", err)
	}
	return n > 0, nil
}

// close releases the database handle.
func (s *store) close() error { return s.db.Close() }
