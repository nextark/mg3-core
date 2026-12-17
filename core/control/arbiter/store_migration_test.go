package arbiter

// Store schema migration (INV-arbiter-9/11 schema discipline): the v3 -> v4
// step drops the dead refusal_kind/refusal_until columns from lease_state (the
// durable refusal evidence is the waiting claim in wait_claims, not a
// per-holder refusal stamp), and older stores migrate forward through every
// pending step. Style follows core/control/queue/store_migration_test.go:
// the old shape is built with raw SQL and stamped with its user_version, the
// store is opened through newStore (which runs migrate), and the schema is
// introspected with PRAGMA table_info so the migration is observable, not
// assumed. Every step PRESERVES pre-existing rows.
//
// POS+NEG pairs:
//   - v3 -> v4 drops the refusal columns (POS) and keeps every other column
//     and row (POS) — a foreign/unknown version is rejected (NEG), a fresh
//     store never creates the dead columns (NEG).

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// legacyLeaseStateDDL is the lease_state shape at schema v3: it carries the
// refusal_kind/refusal_until columns the v4 migration drops. The v1/v2
// fixtures are derived from it by dropping the columns those versions lacked
// (see seedLegacyStore).
const legacyLeaseStateDDL = `CREATE TABLE lease_state (
	owner_id          TEXT PRIMARY KEY,
	card_id           TEXT NOT NULL,
	role              TEXT NOT NULL DEFAULT '',
	priority          INTEGER NOT NULL DEFAULT 0,
	job_id            TEXT NOT NULL DEFAULT '',
	job_cap           TEXT NOT NULL DEFAULT '',
	start             TEXT NOT NULL,
	expiry            TEXT NOT NULL,
	last_heartbeat    TEXT NOT NULL,
	created_at        TEXT NOT NULL,
	updated_at        TEXT NOT NULL,
	flip_anchor_id    TEXT NOT NULL DEFAULT '',
	flip_anchor_ts    TEXT NOT NULL,
	flip_hold_until   TEXT NOT NULL,
	refusal_kind      TEXT NOT NULL DEFAULT '',
	refusal_until     TEXT NOT NULL,
	yielded           INTEGER NOT NULL DEFAULT 0,
	yield_until       TEXT NOT NULL,
	vram_avail_mb     INTEGER NOT NULL DEFAULT 0,
	wait_start        TEXT NOT NULL DEFAULT '',
	withdrawn         INTEGER NOT NULL DEFAULT 0,
	owner_pid         INTEGER NOT NULL DEFAULT 0,
	owner_start_ticks INTEGER NOT NULL DEFAULT 0
)`

// legacyWaitClaimsDDL is the wait_claims shape at schema v2+ (unchanged by v4).
const legacyWaitClaimsDDL = `CREATE TABLE wait_claims (
	card_id       TEXT NOT NULL,
	claim_id      TEXT NOT NULL,
	owner_id      TEXT NOT NULL,
	client_id     TEXT NOT NULL DEFAULT '',
	job_id        TEXT NOT NULL DEFAULT '',
	created_at    TEXT NOT NULL,
	priority      INTEGER NOT NULL DEFAULT 0,
	wait_start    TEXT NOT NULL,
	withdrawn     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (card_id, claim_id)
)`

// seedLegacyStore builds a pre-existing arbiter store at the given schema
// version carrying durable rows: one lease row (populated with the refusal
// stamp an old store could record) and, from v2 on, one durable waiting claim.
func seedLegacyStore(t *testing.T, path string, version int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(legacyLeaseStateDDL); err != nil {
		t.Fatalf("create legacy lease_state: %v", err)
	}
	if version >= 2 {
		if _, err := db.Exec(legacyWaitClaimsDDL); err != nil {
			t.Fatalf("create legacy wait_claims: %v", err)
		}
	}
	ts := func(sec int64) string {
		return time.Unix(sec, 0).UTC().Format(time.RFC3339Nano)
	}
	if _, err := db.Exec(`
		INSERT INTO lease_state
			(owner_id, card_id, role, priority, job_id, job_cap,
			 start, expiry, last_heartbeat, created_at, updated_at,
			 flip_anchor_id, flip_anchor_ts, flip_hold_until,
			 refusal_kind, refusal_until, yielded, yield_until, vram_avail_mb,
			 wait_start, withdrawn, owner_pid, owner_start_ticks)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"legacy-owner", "GPU-legacy", "model-coding", 2, "job-legacy", "cap-x",
		ts(1_730_000_000), ts(1_730_000_900), ts(1_730_000_100), ts(1_730_000_000), ts(1_730_000_100),
		"anchor", "", "",
		"priority_low", ts(1_730_000_120), 0, "", 32100,
		ts(1_730_000_010), 0, 4242, 777); err != nil {
		t.Fatalf("seed legacy lease row: %v", err)
	}
	if version >= 2 {
		if _, err := db.Exec(`
			INSERT INTO wait_claims
				(card_id, claim_id, owner_id, client_id, job_id, created_at, priority, wait_start, withdrawn)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"GPU-legacy", "c:waiter:job-waiter", "waiter", "waiter", "job-waiter",
			ts(1_730_000_020), 1, ts(1_730_000_020), 0); err != nil {
			t.Fatalf("seed legacy wait claim: %v", err)
		}
	}
	if version < 3 {
		for _, col := range []string{"owner_pid", "owner_start_ticks"} {
			if _, err := db.Exec(`ALTER TABLE lease_state DROP COLUMN ` + col); err != nil {
				t.Fatalf("shape v%d: drop %s: %v", version, col, err)
			}
		}
	}
	if version < 2 {
		for _, col := range []string{"wait_start", "withdrawn"} {
			if _, err := db.Exec(`ALTER TABLE lease_state DROP COLUMN ` + col); err != nil {
				t.Fatalf("shape v%d: drop %s: %v", version, col, err)
			}
		}
	}
	// The refusal stamp existed from v1 and was dropped at v4: a v4 fixture
	// is the v3 shape without those two columns.
	if version == 4 {
		for _, col := range []string{"refusal_kind", "refusal_until"} {
			if _, err := db.Exec(`ALTER TABLE lease_state DROP COLUMN ` + col); err != nil {
				t.Fatalf("shape v%d: drop %s: %v", version, col, err)
			}
		}
	}
	if _, err := db.Exec(sprintf("PRAGMA user_version=%d", version)); err != nil {
		t.Fatalf("stamp user_version=%d: %v", version, err)
	}
}

// readUserVersion returns the store file's PRAGMA user_version.
func readUserVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open for version read: %v", err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	return v
}

// tableColumns returns the set of column names on the named table.
func tableColumns(t *testing.T, path, table string) map[string]bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open for introspection: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		t.Fatalf("pragma table_info(%s): %v", table, err)
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			t.Fatalf("scan column info: %v", err)
		}
		set[name] = true
	}
	return set
}

// TestStoreMigrationV3ToV4DropsRefusalStampPreservesRows is the v3 -> v4
// POS: the dead refusal-stamp columns are dropped (observable via
// table_info), every other column stays, and the pre-existing lease row and
// waiting claim survive the migration intact.
func TestStoreMigrationV3ToV4DropsRefusalStampPreservesRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arb.sqlite")
	seedLegacyStore(t, path, 3)
	if v := readUserVersion(t, path); v != 3 {
		t.Fatalf("pre-migrate user_version = %d, want 3", v)
	}
	pre := tableColumns(t, path, "lease_state")
	if !pre["refusal_kind"] || !pre["refusal_until"] {
		t.Fatalf("pre-migrate fixture must carry the refusal columns, got %+v", pre)
	}

	st, err := newStore(path)
	if err != nil {
		t.Fatalf("newStore migrate: %v", err)
	}
	defer st.close()

	cols := tableColumns(t, path, "lease_state")
	for _, c := range []string{"refusal_kind", "refusal_until"} {
		if cols[c] {
			t.Fatalf("post-migrate lease_state still carries dead column %s", c)
		}
	}
	for _, c := range []string{"owner_id", "card_id", "role", "priority", "job_id", "start", "expiry",
		"last_heartbeat", "flip_hold_until", "wait_start", "withdrawn", "owner_pid", "owner_start_ticks", "released"} {
		if !cols[c] {
			t.Fatalf("post-migrate lease_state missing column %s", c)
		}
	}
	if v := readUserVersion(t, path); v != storeSchemaVersion {
		t.Fatalf("post-migrate user_version = %d, want %d", v, storeSchemaVersion)
	}

	// Rows preserved: the lease row round-trips every surviving field.
	row, ok, err := st.ownerState("legacy-owner")
	if err != nil || !ok {
		t.Fatalf("legacy lease row lost after migration: ok=%v err=%v", ok, err)
	}
	if row.cardID != "GPU-legacy" || row.role != "model-coding" || row.priority != 2 ||
		row.jobID != "job-legacy" || row.jobCap != "cap-x" || row.vramAvailMB != 32100 {
		t.Fatalf("migrated lease row changed: %+v", row)
	}
	if !row.start.Equal(time.Unix(1_730_000_000, 0).UTC()) || !row.expiry.Equal(time.Unix(1_730_000_900, 0).UTC()) {
		t.Fatalf("migrated lease row times changed: start=%s expiry=%s", row.start, row.expiry)
	}
	if !row.waitStart.Equal(time.Unix(1_730_000_010, 0).UTC()) ||
		row.ownerPID != 4242 || row.ownerStart != 777 {
		t.Fatalf("migrated lease row identity/wait anchor changed: %+v", row)
	}

	// Rows preserved: the durable waiting claim round-trips.
	claims, err := st.waitClaims("GPU-legacy", time.Unix(1_730_000_500, 0), 0)
	if err != nil || len(claims) != 1 {
		t.Fatalf("legacy wait claim lost after migration: %d (err %v)", len(claims), err)
	}
	c := claims[0]
	if c.ClaimID != "c:waiter:job-waiter" || c.OwnerID != "waiter" || c.JobID != "job-waiter" ||
		c.Priority != 1 || c.Withdrawn {
		t.Fatalf("migrated wait claim changed: %+v", c)
	}
	if !c.WaitStart.Equal(time.Unix(1_730_000_020, 0).UTC()) {
		t.Fatalf("migrated wait claim anchor changed: %s", c.WaitStart)
	}
}

// TestStoreMigrationV4ToV5AddsReleasedFlagPreservesRows is the v4 -> v5 pair:
// the lease RELEASED marker is added (POS: observable via table_info) reading
// the zero value for pre-existing rows ("not released" — the fail-safe
// direction for the host lock), and the pre-existing lease row and waiting
// claim survive intact. NEG: the pre-v5 fixture never carried the column.
func TestStoreMigrationV4ToV5AddsReleasedFlagPreservesRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arb.sqlite")
	seedLegacyStore(t, path, 4)
	pre := tableColumns(t, path, "lease_state")
	if pre["released"] {
		t.Fatalf("pre-migrate v4 fixture must not carry the released column, got %+v", pre)
	}
	if pre["refusal_kind"] {
		t.Fatalf("pre-migrate v4 fixture must not carry the dead refusal columns, got %+v", pre)
	}

	st, err := newStore(path)
	if err != nil {
		t.Fatalf("newStore migrate: %v", err)
	}
	defer st.close()

	cols := tableColumns(t, path, "lease_state")
	if !cols["released"] {
		t.Fatalf("post-migrate lease_state missing the released marker: %+v", cols)
	}
	if v := readUserVersion(t, path); v != storeSchemaVersion {
		t.Fatalf("post-migrate user_version = %d, want %d", v, storeSchemaVersion)
	}

	// Rows preserved, and the pre-existing row reads released=false (the
	// fail-safe direction: an unmarked row may hold the host lock, never a
	// released one).
	row, ok, err := st.ownerState("legacy-owner")
	if err != nil || !ok {
		t.Fatalf("legacy lease row lost after migration: ok=%v err=%v", ok, err)
	}
	if row.released {
		t.Fatalf("a pre-v5 row must read released=false (fail-safe), got %+v", row)
	}
	if row.cardID != "GPU-legacy" || row.jobID != "job-legacy" {
		t.Fatalf("migrated lease row changed: %+v", row)
	}
	claims, err := st.waitClaims("GPU-legacy", time.Unix(1_730_000_500, 0), 0)
	if err != nil || len(claims) != 1 {
		t.Fatalf("legacy wait claim lost after migration: %d (err %v)", len(claims), err)
	}
}

// TestStoreMigrationChainsOlderVersions is the paired POS for the full chain:
// a v1 or v2 store migrates through every pending step to the current schema,
// gains the wait/identity columns (reading the zero value — fail-safe), and
// keeps its rows.
func TestStoreMigrationChainsOlderVersions(t *testing.T) {
	for _, version := range []int{1, 2} {
		path := filepath.Join(t.TempDir(), "arb.sqlite")
		seedLegacyStore(t, path, version)

		st, err := newStore(path)
		if err != nil {
			t.Fatalf("v%d newStore migrate: %v", version, err)
		}
		cols := tableColumns(t, path, "lease_state")
		if cols["refusal_kind"] || cols["refusal_until"] {
			t.Fatalf("v%d: post-migrate lease_state still carries the dead columns", version)
		}
		for _, c := range []string{"wait_start", "withdrawn", "owner_pid", "owner_start_ticks", "released"} {
			if !cols[c] {
				t.Fatalf("v%d: post-migrate lease_state missing column %s", version, c)
			}
		}
		if v := readUserVersion(t, path); v != storeSchemaVersion {
			t.Fatalf("v%d: post-migrate user_version = %d, want %d", version, v, storeSchemaVersion)
		}
		row, ok, err := st.ownerState("legacy-owner")
		if err != nil || !ok {
			t.Fatalf("v%d: legacy lease row lost: ok=%v err=%v", version, ok, err)
		}
		if row.cardID != "GPU-legacy" || row.jobID != "job-legacy" {
			t.Fatalf("v%d: migrated lease row changed: %+v", version, row)
		}
		if row.ownerPID != 0 || row.ownerStart != 0 {
			t.Fatalf("v%d: pre-identity row must read the zero identity (fail-safe fence), got %+v", version, row)
		}
		claims, err := st.waitClaims("GPU-legacy", time.Unix(1_730_000_500, 0), 0)
		if err != nil {
			t.Fatalf("v%d: waitClaims: %v", version, err)
		}
		if version >= 2 && len(claims) != 1 {
			t.Fatalf("v%d: legacy wait claim lost: %+v", version, claims)
		}
		if version < 2 && len(claims) != 0 {
			t.Fatalf("v%d: no wait_claims rows exist at that version, got %+v", version, claims)
		}
		st.close()
	}
}

// TestStoreFreshNeverCreatesRefusalColumns is the NEG: a fresh store is born
// at the current schema and never creates the dead columns.
func TestStoreFreshNeverCreatesRefusalColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arb.sqlite")
	st, err := newStore(path)
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	defer st.close()
	if v := readUserVersion(t, path); v != storeSchemaVersion {
		t.Fatalf("fresh user_version = %d, want %d", v, storeSchemaVersion)
	}
	cols := tableColumns(t, path, "lease_state")
	if cols["refusal_kind"] || cols["refusal_until"] {
		t.Fatalf("fresh store created the dead refusal columns: %+v", cols)
	}
	if !cols["owner_pid"] || !cols["wait_start"] || !cols["released"] {
		t.Fatalf("fresh store missing current columns: %+v", cols)
	}
}

// TestStoreRejectsForeignVersion is the NEG: a store at a version the code
// does not own is refused outright — never adopted, never silently migrated.
func TestStoreRejectsForeignVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arb.sqlite")
	seedLegacyStore(t, path, 3)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`PRAGMA user_version=99`); err != nil {
		t.Fatalf("stamp foreign version: %v", err)
	}
	db.Close()

	st, err := newStore(path)
	if err == nil {
		st.close()
		t.Fatalf("a foreign store version must be refused")
	}
	if !strings.Contains(err.Error(), "do not reuse a foreign store") {
		t.Fatalf("foreign-version refusal must name the condition, got: %v", err)
	}
}
