package queue

// INV-queue-13: the v2 -> v3 store migration (INV-queue-12 schema discipline).
//
// The store is schema-versioned (PRAGMA user_version). A store that predates
// INV-queue-13 is at v2: the jobs table carries subject_class but not the
// continuation-identity columns (native_session, repository, tool_followup,
// executed_runtime). The v2 -> v3 step adds exactly those four nullable
// columns and bumps user_version to 3; pre-existing rows read as no
// continuation identity (the preference is fail-safe off) because the four
// columns are NULL. Open completes every pending step in one call (see
// TestMigrationV3ToV4 for the INV-queue-14 step), so the version assertion
// below is against the current schemaVersion.

import (
	"database/sql"
	"testing"

	"github.com/nextark/mg3-core/core/wire"
	_ "modernc.org/sqlite"
)

// newV2Store opens a store whose jobs table is the v2 shape (subject_class
// present; the INV-queue-13 continuation columns absent) with user_version=2.
// It is the durable state a v2 mg3 control would hand to a v3 code path.
func newV2Store(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open v2 db: %v", err)
	}
	defer db.Close()
	// v2 schema: the v1 table (which carries subject_class) WITHOUT the
	// continuation-identity columns that the v3 migration adds.
	const v2ddl = `CREATE TABLE jobs (
  job_id     TEXT PRIMARY KEY,
  subject    TEXT,
  role       TEXT,
  capability TEXT,
  priority   INTEGER NOT NULL,
  status     TEXT NOT NULL,
  queued_ts  REAL,
  started_ts REAL,
  finished_ts REAL,
  session_id TEXT,
  job_class  TEXT,
  subject_class TEXT,
  payload    TEXT,
  error      TEXT,
  result     TEXT,
  updated_at REAL NOT NULL
)`
	if _, err := db.Exec(v2ddl); err != nil {
		t.Fatalf("create v2 table: %v", err)
	}
	if _, err := db.Exec(`PRAGMA user_version=2`); err != nil {
		t.Fatalf("set user_version=2: %v", err)
	}
}

// columnSet returns the set of column names on the jobs table (INV-queue-12:
// the schema is introspectable so the migration is observable, not assumed).
func columnSet(t *testing.T, path string) map[string]bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for introspection: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(`PRAGMA table_info(jobs)`)
	if err != nil {
		t.Fatalf("pragma table_info: %v", err)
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

func TestMigrationV2ToV3(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/queue.sqlite3"
	newV2Store(t, path)

	// A store at user_version=2 before migration.
	v, err := readVersion(t, path)
	if err != nil {
		t.Fatalf("read version: %v", err)
	}
	if v != 2 {
		t.Fatalf("pre-migrate user_version = %d, want 2", v)
	}
	v2cols := columnSet(t, path)
	for _, c := range []string{"native_session", "repository", "tool_followup", "executed_runtime"} {
		if v2cols[c] {
			t.Fatalf("pre-migrate table unexpectedly has column %s", c)
		}
	}

	// Open (which runs migrate) completes the upgrade.
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()

	// The continuation columns now exist.
	cols := columnSet(t, path)
	for _, c := range []string{"native_session", "repository", "tool_followup", "executed_runtime"} {
		if !cols[c] {
			t.Fatalf("post-migrate table missing continuation column %s", c)
		}
	}
	vAfter, err := readVersion(t, path)
	if err != nil {
		t.Fatalf("read version after migrate: %v", err)
	}
	// Open completes every pending migration step, so the store lands at the
	// current schema version and is queryable by the current column list.
	if vAfter != schemaVersion {
		t.Fatalf("post-migrate user_version = %d, want %d", vAfter, schemaVersion)
	}
}

// TestMigrationV2ToV3PreservesRows: a pre-existing row survives the migration
// and reads as no continuation identity (the four new columns are NULL), so the
// preference is fail-safe off on a migrated store (INV-queue-13).
func TestMigrationV2ToV3PreservesRows(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/queue.sqlite3"
	newV2Store(t, path)

	// Insert an existing row at v2 (before migration) using the v2 column set.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for insert: %v", err)
	}
	now := float64(1_730_000_000)
	_, err = db.Exec(`INSERT INTO jobs
	(job_id, subject, role, capability, priority, status, queued_ts, updated_at)
 VALUES('legacy-1','service:legacy','model-coding','llm.coding',1,'done', ?, ?)`,
		now, now)
	if err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()

	// The row is preserved and its continuation-identity columns read as none.
	j, ok, err := st.findByID("legacy-1")
	if err != nil {
		t.Fatalf("find legacy row: %v", err)
	}
	if !ok {
		t.Fatalf("legacy row lost after migration")
	}
	if j.NativeSession != "" || j.Repository != "" {
		t.Errorf("migrated legacy row has continuation identity %+v, want empty (NULL)", j)
	}
	if j.ToolFollowup || j.ExecutedRuntime != "" {
		t.Errorf("migrated legacy row has completion signal %+v, want none", j.ToolFollowup)
	}
	// The durable payload/identity that the v2 schema did carry is preserved.
	if j.Subject != "service:legacy" || j.Status != StatusDone {
		t.Errorf("migrated legacy row identity changed: %+v", j)
	}
}

// newV3Store opens a store whose jobs table is the v3 shape (INV-queue-13
// columns present; named_model absent) with user_version=3 — the durable state
// a pre-INV-queue-14 mg3 control hands to the v4 code path.
func newV3Store(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open v3 db: %v", err)
	}
	defer db.Close()
	const v3ddl = `CREATE TABLE jobs (
  job_id     TEXT PRIMARY KEY,
  subject    TEXT,
  role       TEXT,
  capability TEXT,
  priority   INTEGER NOT NULL,
  status     TEXT NOT NULL,
  queued_ts  REAL,
  started_ts REAL,
  finished_ts REAL,
  session_id TEXT,
  job_class  TEXT,
  subject_class TEXT,
  native_session TEXT,
  repository TEXT,
  tool_followup INTEGER,
  executed_runtime TEXT,
  payload    TEXT,
  error      TEXT,
  result     TEXT,
  updated_at REAL NOT NULL
)`
	if _, err := db.Exec(v3ddl); err != nil {
		t.Fatalf("create v3 table: %v", err)
	}
	if _, err := db.Exec(`PRAGMA user_version=3`); err != nil {
		t.Fatalf("set user_version=3: %v", err)
	}
}

// TestMigrationV3ToV4 (INV-queue-14): the v3 -> v4 step adds exactly the
// nullable named_model column and lands at the current schema version.
func TestMigrationV3ToV4(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/queue.sqlite3"
	newV3Store(t, path)

	v, err := readVersion(t, path)
	if err != nil {
		t.Fatalf("read version: %v", err)
	}
	if v != 3 {
		t.Fatalf("pre-migrate user_version = %d, want 3", v)
	}
	if cols := columnSet(t, path); cols["named_model"] {
		t.Fatalf("pre-migrate table unexpectedly has column named_model")
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()

	if cols := columnSet(t, path); !cols["named_model"] {
		t.Fatalf("post-migrate table missing named_model column")
	}
	vAfter, err := readVersion(t, path)
	if err != nil {
		t.Fatalf("read version after migrate: %v", err)
	}
	if vAfter != schemaVersion {
		t.Fatalf("post-migrate user_version = %d, want %d", vAfter, schemaVersion)
	}
}

// TestMigrationV3ToV4PreservesRows: a pre-existing row survives and reads as
// naming no model (NULL -> empty), so the INV-queue-14 hold never fires on a
// migrated row; a named-model row inserted after migration round-trips its
// opaque identity exactly (compared never interpreted).
func TestMigrationV3ToV4PreservesRows(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/queue.sqlite3"
	newV3Store(t, path)

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for insert: %v", err)
	}
	now := float64(1_730_000_000)
	_, err = db.Exec(`INSERT INTO jobs
	(job_id, subject, role, capability, priority, status, queued_ts, updated_at)
 VALUES('legacy-1','service:legacy','model-coding','llm.coding',3,'queued', ?, ?)`,
		now, now)
	if err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()

	j, ok, err := st.findByID("legacy-1")
	if err != nil {
		t.Fatalf("find legacy row: %v", err)
	}
	if !ok {
		t.Fatalf("legacy row lost after migration")
	}
	if j.NamedModel != "" {
		t.Errorf("migrated legacy row named_model = %q, want empty (NULL: names no model, unaffected)", j.NamedModel)
	}
	if j.Subject != "service:legacy" || j.Status != StatusQueued {
		t.Errorf("migrated legacy row identity changed: %+v", j)
	}

	// Round-trip on the migrated store: the opaque named model survives
	// exactly (INV-queue-14 compares keys, never interprets them).
	if err := st.insert(Job{JobID: "named-1", Subject: "service:coder", Persona: "model-coding",
		Capability: "llm.coding", Priority: 3, Status: StatusQueued, QueuedAt: now,
		NamedModel: "model-coder/v2:q6"}, now); err != nil {
		t.Fatalf("insert named row: %v", err)
	}
	got, ok, err := st.findByID("named-1")
	if err != nil || !ok {
		t.Fatalf("find named row: ok=%v err=%v", ok, err)
	}
	if got.NamedModel != "model-coder/v2:q6" {
		t.Fatalf("round-tripped named_model = %q, want %q", got.NamedModel, "model-coder/v2:q6")
	}
}

// newV4Store opens a store whose jobs table is the v4 shape (INV-queue-14
// named_model present; job_telemetry absent) with user_version=4 — the durable
// state a pre-INV-execution-13 mg3 control hands to the v5 code path.
func newV4Store(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open v4 db: %v", err)
	}
	defer db.Close()
	const v4ddl = `CREATE TABLE jobs (
  job_id     TEXT PRIMARY KEY,
  subject    TEXT,
  role       TEXT,
  capability TEXT,
  priority   INTEGER NOT NULL,
  status     TEXT NOT NULL,
  queued_ts  REAL,
  started_ts REAL,
  finished_ts REAL,
  session_id TEXT,
  job_class  TEXT,
  subject_class TEXT,
  native_session TEXT,
  repository TEXT,
  named_model TEXT,
  tool_followup INTEGER,
  executed_runtime TEXT,
  payload    TEXT,
  error      TEXT,
  result     TEXT,
  updated_at REAL NOT NULL
)`
	if _, err := db.Exec(v4ddl); err != nil {
		t.Fatalf("create v4 table: %v", err)
	}
	if _, err := db.Exec(`PRAGMA user_version=4`); err != nil {
		t.Fatalf("set user_version=4: %v", err)
	}
}

// tableExists reports whether a table exists in the store's schema (the
// migration is observable, not assumed).
func tableExists(t *testing.T, path, table string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for introspection: %v", err)
	}
	defer db.Close()
	var name string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		t.Fatalf("introspect table %s: %v", table, err)
	}
	return true
}

// TestMigrationV4ToV5 (INV-execution-13): the v4 -> v5 step creates exactly
// the job_telemetry table (no jobs-table shape change) and lands at the
// current schema version.
func TestMigrationV4ToV5(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/queue.sqlite3"
	newV4Store(t, path)

	v, err := readVersion(t, path)
	if err != nil {
		t.Fatalf("read version: %v", err)
	}
	if v != 4 {
		t.Fatalf("pre-migrate user_version = %d, want 4", v)
	}
	if tableExists(t, path, "job_telemetry") {
		t.Fatal("pre-migrate store unexpectedly has job_telemetry")
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()

	if !tableExists(t, path, "job_telemetry") {
		t.Fatal("post-migrate store missing job_telemetry table")
	}
	vAfter, err := readVersion(t, path)
	if err != nil {
		t.Fatalf("read version after migrate: %v", err)
	}
	if vAfter != schemaVersion {
		t.Fatalf("post-migrate user_version = %d, want %d", vAfter, schemaVersion)
	}
}

// TestMigrationV4ToV5PreservesRows: pre-existing job rows survive the v4 -> v5
// migration untouched, and the migrated store records and reads generation
// telemetry (the new table works on a migrated store, not only a fresh one).
func TestMigrationV4ToV5PreservesRows(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/queue.sqlite3"
	newV4Store(t, path)

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for insert: %v", err)
	}
	now := float64(1_730_000_000)
	if _, err := db.Exec(`INSERT INTO jobs
	(job_id, subject, role, capability, priority, status, queued_ts, updated_at)
 VALUES('legacy-1','service:legacy','model-coding','llm.coding',3,'done', ?, ?)`,
		now, now); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()

	j, ok, err := st.findByID("legacy-1")
	if err != nil {
		t.Fatalf("find legacy row: %v", err)
	}
	if !ok {
		t.Fatal("legacy row lost after migration")
	}
	if j.Subject != "service:legacy" || j.Status != StatusDone {
		t.Errorf("migrated legacy row identity changed: %+v", j)
	}

	// The migrated store's telemetry ledger works end to end.
	tim := &wire.Timings{
		PromptTokens: 10, CachedTokens: 4, GeneratedTokens: 7,
		KVClassAtStart: wire.KVClassWarm, Model: "model-coding", Card: "GPU-1",
	}
	if err := st.recordTelemetry("legacy-1", tim); err != nil {
		t.Fatalf("recordTelemetry on migrated store: %v", err)
	}
	rec, ok, err := st.telemetryForJob("legacy-1")
	if err != nil || !ok {
		t.Fatalf("telemetryForJob on migrated store: ok=%v err=%v", ok, err)
	}
	if rec.Timings == nil || rec.Timings.PromptTokens != 10 || rec.Timings.CachedTokens != 4 {
		t.Fatalf("migrated-store telemetry round-trip = %+v, want the recorded record", rec.Timings)
	}
}

func readVersion(t *testing.T, path string) (int, error) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// TestMigrationV6ToV7RecordsTheExecutedEntry (SE-9): a live v6 store (no
// executed_entry column) migrates in one Open; its pre-existing rows survive
// and read as no recorded entry (never a guessed one), and a completion on the
// migrated store records the entry that ran the job, read back by both the
// full and the light (scanning) projection.
func TestMigrationV6ToV7RecordsTheExecutedEntry(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/queue.sqlite3"
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open v6 db: %v", err)
	}
	const v6ddl = `CREATE TABLE jobs (
  job_id TEXT PRIMARY KEY, subject TEXT, role TEXT, capability TEXT,
  priority INTEGER NOT NULL, status TEXT NOT NULL, queued_ts REAL, started_ts REAL,
  finished_ts REAL, session_id TEXT, job_class TEXT, native_session TEXT,
  repository TEXT, named_model TEXT, tool_followup INTEGER, executed_runtime TEXT,
  payload TEXT, error TEXT, result TEXT, updated_at REAL NOT NULL)`
	for _, stmt := range []string{v6ddl, telemetryDDL,
		`INSERT INTO jobs (job_id, role, priority, status, queued_ts, executed_runtime, updated_at)
		 VALUES('legacy-done','chat',3,'done',1730000000,'card-b-q4',1730000000)`,
		`INSERT INTO jobs (job_id, role, priority, status, queued_ts, started_ts, updated_at)
		 VALUES('live-run','chat',3,'running',1730000000,1730000001,1730000001)`,
		`PRAGMA user_version=6`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build v6 store (%s): %v", stmt, err)
		}
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()
	if v, err := readVersion(t, path); err != nil || v != schemaVersion {
		t.Fatalf("post-migrate user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	legacy, ok, err := st.findByID("legacy-done")
	if err != nil || !ok {
		t.Fatalf("legacy row after migration: ok=%v err=%v", ok, err)
	}
	if legacy.ExecutedRuntime != "card-b-q4" || legacy.ExecutedEntry != "" {
		t.Errorf("legacy row = runtime %q entry %q, want card-b-q4 and no recorded entry",
			legacy.ExecutedRuntime, legacy.ExecutedEntry)
	}
	if _, ok, err := st.cas("live-run",
		`UPDATE jobs SET status='done', executed_runtime=?, executed_entry=?, updated_at=? WHERE job_id=?`,
		"card-b-q4", "remote-device-b", 1730000002.0, "live-run"); err != nil || !ok {
		t.Fatalf("complete on migrated store: ok=%v err=%v", ok, err)
	}
	full, _, err := st.findByID("live-run")
	if err != nil || full.ExecutedEntry != "remote-device-b" {
		t.Errorf("full read entry = %q (%v), want remote-device-b", full.ExecutedEntry, err)
	}
	rows, err := st.listScan()
	if err != nil {
		t.Fatalf("listScan: %v", err)
	}
	for _, j := range rows {
		if j.JobID == "live-run" && j.ExecutedEntry != "remote-device-b" {
			t.Errorf("light scan entry = %q, want remote-device-b", j.ExecutedEntry)
		}
	}
}
