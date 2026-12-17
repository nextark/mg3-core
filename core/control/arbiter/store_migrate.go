package arbiter

import "fmt"

// storeSchemaVersion is the schema the arbiter expects (INV-arbiter-9/11/12:
// owner-identity persistence + wait-claim durability + the lease-release
// marker). A mismatched version is a fatal config error, never a silent
// migration (REWRITE §3: no silent fallback).
//
// v4 removes the dead refusal-stamp columns (refusal_kind / refusal_until) from
// lease_state: the durable object INV-arbiter-11 governs is the waiting claim
// (wait_claims), not a per-holder refusal stamp. The v3 columns were written by
// no production path (only the old test helper seeded them) and read back into
// an unreachable sticky-refusal branch — dead state that made Claimable.Cooloff
// silently report "none" while a refusal cooloff stood (failures.md Root 4).
//
// v7 adds the declared host-RAM need (host_ram_bytes) to the lease row and the
// waiting claim (INV-arbiter-13): an external borrower's figure rides its
// acquire, its grant records it and its claim keeps it, so the ledger can count
// a live lease and weigh a waiting one. Pre-existing rows read 0, undeclared:
// INV-arbiter-12's blanket exclusion, the rule they were granted under.
//
// v5 adds the lease RELEASED marker (released): a live release keeps the row
// only as the flip-hold anchor (INV-arbiter-5 deferred restore), and the host
// lock (INV-arbiter-12) is held while the exclusion-class LEASE is live —
// "a live PID alone cannot keep a withdrawn claim alive" (INV-arbiter-11)
// applied to the holder. Pre-existing rows read released=0 ("not released"),
// the fail-safe direction: an unmarked row may hold the lock, never a released
// one.
const storeSchemaVersion = 7

// The migration ladder's historical schema versions (PRAGMA user_version as
// stamped by each step). Named so the ladder's thresholds are owned — the
// numbers gate behavior and must never be bare (idiom 4).
const (
	schemaV0 = 0
	schemaV1 = 1
	schemaV2 = 2
	schemaV3 = 3
	schemaV4 = 4
	schemaV5 = 5
	schemaV6 = 6
	schemaV7 = 7
)

// migrate ensures the schema matches storeSchemaVersion. It does not downgrade
// or accept a foreign schema — that is a fatal error (INV-arbiter-9). A fresh
// database (user_version 0) is created and stamped, mirroring the queue store's
// migrate (core/control/queue/store.go); only a foreign nonzero version is
// rejected. Older schemas are migrated forward step by step — adding the
// identity/wait columns (nullable/zero-defaulted so pre-existing rows read as
// the zero value: a rehydrated holder with no recorded identity cannot be
// verified and becomes a fence, fail-safe) and dropping the dead refusal-stamp
// columns — and every step preserves pre-existing rows.
func (s *store) migrate() error {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		s.db.Close()
		return fmt.Errorf("arbiter: read schema version: %w", err)
	}
	switch version {
	case schemaV0:
		// Fresh database: create the schema and stamp the version.
		if err := s.createSchema(); err != nil {
			return err
		}
		if err := s.stampVersion(storeSchemaVersion); err != nil {
			return err
		}
		return nil
	case schemaV1, schemaV2, schemaV3, schemaV4, schemaV5, schemaV6:
		// Migrate forward to the current schema, preserving every row.
		if version < schemaV2 {
			// v2: the durable waiting-claim table plus the per-holder
			// wait-start anchor (INV-arbiter-11).
			if err := s.addWaitClaimState(); err != nil {
				return err
			}
		}
		if version < schemaV3 {
			// v3: the recorded owner identity (PID + start-ticks) so a
			// rehydrated holder can be re-verified for liveness (INV-arbiter-1).
			if err := s.addOwnerIdentity(); err != nil {
				return err
			}
		}
		if version < schemaV4 {
			// v4: drop the dead refusal-stamp columns (INV-arbiter-11's durable
			// object is the waiting claim, not a per-holder refusal stamp).
			if err := s.dropRefusalStamp(); err != nil {
				return err
			}
		}
		if version < schemaV5 {
			// v5: the lease RELEASED marker (INV-arbiter-5/12).
			if err := s.addReleasedFlag(); err != nil {
				return err
			}
		}
		if version < schemaV6 {
			// v6: the waiting claim's demand unit (the resident-model class)
			// — the flip-hysteresis's resident_demand source (the original
			// arbiter.py:997-1014 distinguishes resident demand from idle
			// borrower weights; the unit is what classifies a claim).
			if err := s.addClaimUnit(); err != nil {
				return err
			}
		}
		if version < schemaV7 {
			// v7: the declared host-RAM need on the lease row and the
			// waiting claim (INV-arbiter-13).
			if err := s.addHostRAMBytes(); err != nil {
				return err
			}
		}
		return s.stampVersion(storeSchemaVersion)
	case storeSchemaVersion:
		// Already current: ensure the tables exist (idempotent) so a caller that
		// built the DB under an earlier code path still finds the columns.
		return s.createSchema()
	default:
		s.db.Close()
		return fmt.Errorf(
			"arbiter: store at version %d, expected %d; do not reuse a foreign store",
			version, storeSchemaVersion,
		)
	}
}

// addClaimUnit is the v5 -> v6 step: the waiting claim's demand unit (the
// resident-model class; pre-existing rows read empty = unclassified, which the
// flip-hysteresis treats as idle weight — the fail-safe direction).
func (s *store) addClaimUnit() error {
	if _, err := s.db.Exec(`ALTER TABLE wait_claims ADD COLUMN unit TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("arbiter: add wait claim unit: %w", err)
	}
	return nil
}

// addHostRAMBytes is the v6 -> v7 step: the declared host-RAM need on the
// lease row and the waiting claim (INV-arbiter-13). Pre-existing rows read 0,
// undeclared — the rule they were granted under (INV-arbiter-12).
func (s *store) addHostRAMBytes() error {
	for _, table := range []string{"lease_state", "wait_claims"} {
		if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN host_ram_bytes INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("arbiter: add %s.host_ram_bytes: %w", table, err)
		}
	}
	return nil
}

// stampVersion records the schema version the store now has.
func (s *store) stampVersion(v int) error {
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version=%d", v)); err != nil {
		return fmt.Errorf("arbiter: stamp schema version: %w", err)
	}
	return nil
}

// addWaitClaimState is the v1 -> v2 step: the wait_claims table plus the
// per-holder wait-start anchor (INV-arbiter-11). Pre-existing rows read the
// zero value.
func (s *store) addWaitClaimState() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS wait_claims ( -- mg3-idiom: the v2 migration step (gated on the version switch in migrate above); IF NOT EXISTS is the step's retry idempotence owner=arbiter
		card_id        TEXT NOT NULL,
		claim_id       TEXT NOT NULL,
		owner_id       TEXT NOT NULL,
		client_id      TEXT NOT NULL DEFAULT '',
		job_id         TEXT NOT NULL DEFAULT '',
		created_at     TEXT NOT NULL,
		priority       INTEGER NOT NULL DEFAULT 0,
		wait_start     TEXT NOT NULL,
		withdrawn      INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (card_id, claim_id)
	)`); err != nil {
		return fmt.Errorf("arbiter: create wait_claims: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE lease_state ADD COLUMN wait_start TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("arbiter: add wait_start: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE lease_state ADD COLUMN withdrawn INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("arbiter: add withdrawn: %w", err)
	}
	return nil
}

// addOwnerIdentity is the v2 -> v3 step: the recorded owner identity (PID +
// start-ticks). Pre-existing rows read the zero value.
func (s *store) addOwnerIdentity() error {
	if _, err := s.db.Exec(`ALTER TABLE lease_state ADD COLUMN owner_pid INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("arbiter: add owner_pid: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE lease_state ADD COLUMN owner_start_ticks INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("arbiter: add owner_start_ticks: %w", err)
	}
	return nil
}

// dropRefusalStamp is the v3 -> v4 step: the refusal_kind/refusal_until columns
// are dead state (no production writer ever stamped them; the sticky-refusal
// branch that read them was unreachable). Dropping the columns preserves every
// row; the waiting claim in wait_claims is the durable refusal evidence
// (INV-arbiter-11).
func (s *store) dropRefusalStamp() error {
	for _, col := range []string{"refusal_kind", "refusal_until"} {
		if _, err := s.db.Exec(`ALTER TABLE lease_state DROP COLUMN ` + col); err != nil {
			return fmt.Errorf("arbiter: drop lease_state.%s: %w", col, err)
		}
	}
	return nil
}

// addReleasedFlag is the v4 -> v5 step: the lease RELEASED marker (INV-
// arbiter-5/12). Pre-existing rows read the zero value ("not released") — the
// fail-safe direction for the host lock (an unmarked row may hold it, never a
// released one).
func (s *store) addReleasedFlag() error {
	if _, err := s.db.Exec(`ALTER TABLE lease_state ADD COLUMN released INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("arbiter: add released: %w", err)
	}
	return nil
}
