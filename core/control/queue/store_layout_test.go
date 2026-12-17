package queue

// A1 (2026-11-25): schema 9 rebuilds the jobs table so
// its blob columns (payload, error, result) are its LAST three columns, behind
// updated_at. A "light" scan that selects no blob then stops at the end of the
// main row page instead of walking every blob's overflow page chain to reach
// the columns declared after the blobs (measured there: 25 rows of 2.4 MB
// payloads scanned in 14.5 ms as v8, 0.04 ms with the blobs last). The
// rebuild must keep every row, column, rowid and index; the layout test below
// is a pin that fails the moment someone adds a column with ALTER TABLE again.

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// buildV8Store writes the durable state a schema-8 control hands to a
// schema-9 build: the v8 jobs shape (the render columns ALTER-added behind the
// blobs, as every live v8 store has them), the v8 telemetry and job_progress
// tables, and rows in every state — a queued row with a big payload, a
// running row, an error row with payload, error and result, a render row with
// its registration and blobs, a cancelled row — with NULLs kept NULL.
func buildV8Store(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open v8 db: %v", err)
	}
	for _, stmt := range []string{ddl, telemetryDDL} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build v8 base (%s): %v", stmt[:20], err)
		}
	}
	for _, stmt := range v8Migration {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build v8 migration (%s): %v", stmt[:40], err)
		}
	}
	// q-big's payload is a 5000-byte request body: a blob large enough to sit
	// in an overflow page chain behind the row's main page in the v8 layout.
	big := `{"prompt":"` + strings.Repeat("x", 5000) + `"}`
	_, err = db.Exec(`INSERT INTO jobs (job_id, role, capability, priority, status, queued_ts, payload, updated_at)
		 VALUES('q-big','model-chat-6','llm.coding',1,'queued',1730000000.1,?,1730000000.1)`, big)
	if err != nil {
		t.Fatalf("build v8 store (q-big): %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO jobs (job_id, subject, role, capability, priority, status, queued_ts, started_ts, session_id, job_class, payload, updated_at)
		 VALUES('r-live','service:coder','model-coding','llm.coding',2,'running',1730000000.2,1730000001,'sess-1','coding','{"job":"run"}',1730000001)`,
		`INSERT INTO jobs (job_id, subject, role, capability, priority, status, queued_ts, started_ts, finished_ts,
		 native_session, repository, named_model, tool_followup, executed_runtime, executed_entry,
		 payload, error, result, updated_at)
		 VALUES('d-err','service:x','model-chat','llm.chat',3,'error',1730000000.3,1730000002,1730000003,
		 'ns-1','repo-1','model-coder/v2:q4',1,'card-a-q6','card-card-1',
		 '{"prompt":"heavy"}','out of memory','{"note":"kept"}',1730000003)`,
		`INSERT INTO jobs (job_id, role, capability, priority, status, queued_ts,
		 kind, executor, external_ref, render_model, media, workflow, chain_json, min_vram_mb, host_ram_bytes,
		 payload, result, updated_at)
		 VALUES('x-render','persona-a','llm.render',4,'queued',1730000000.4,
		 'render','persona-a','ext-7','model-render','video','model-render','["card-x"]',8000,16106127360,
		 '{"prompt":"render big"}','{"ref":"ext-7"}',1730000000.4)`,
		`INSERT INTO jobs (job_id, role, capability, priority, status, queued_ts, updated_at)
		 VALUES('c-cancel','chat','llm.chat',5,'cancelled',1730000000.5,1730000004)`,
		`INSERT INTO job_progress VALUES('x-render', 'sampling', 1, 2, 1.5, 'it/s', 1730000000.9)`,
		`PRAGMA user_version=8`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build v8 store (%s...): %v", stmt[:40], err)
		}
	}
	_ = db.Close()
}

// jobColumns returns the jobs table's column names in row order.
func jobColumns(t *testing.T, path string) []string {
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
	var cols []string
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
		cols = append(cols, name)
	}
	return cols
}

// jobDump reads every jobs row as its raw values per column, keyed by rowid.
// A NULL column reads as a nil value; everything else as its driver type.
func jobDump(t *testing.T, path string) map[int64]map[string]any {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for dump: %v", err)
	}
	defer db.Close()
	cols := append([]string{"rowid"}, jobColumns(t, path)...)
	q := `SELECT ` + strings.Join(cols, ", ") + ` FROM jobs ORDER BY rowid`
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("dump query: %v", err)
	}
	defer rows.Close()
	anyCols := make([]any, len(cols))
	out := map[int64]map[string]any{}
	for rows.Next() {
		values := make([]any, len(cols))
		for i := range values {
			values[i] = &anyCols[i]
		}
		if err := rows.Scan(values...); err != nil {
			t.Fatalf("dump scan: %v", err)
		}
		m := map[string]any{}
		for i, c := range cols {
			m[c] = anyCols[i]
			anyCols[i] = nil // next row's NULLs must not inherit this one's
		}
		out[m["rowid"].(int64)] = m
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("dump rows: %v", err)
	}
	return out
}

func jobIndexExists(t *testing.T, path, index string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open for introspection: %v", err)
	}
	defer db.Close()
	var name string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&name)
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		t.Fatalf("introspect index %s: %v", index, err)
	}
	return true
}

// TestMigrationV8ToV9RebuildKeepsEveryRow: a schema 8 store with rows in
// every state (payloads, a result, an error, a render row, NULL columns)
// rebuilds into the current schema (v9 blob-last, then v10's interactive
// column, then v11's fit columns); after the open every row, column for
// column, and its rowid are equal, both indexes exist, user_version is the
// current schemaVersion, and a second open changes nothing. (The v8-era v9-only assertion is superseded by the v10 step.)
func TestMigrationV8ToV9RebuildKeepsEveryRow(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/queue.sqlite3"
	buildV8Store(t, path)
	before := jobDump(t, path)
	if len(before) != 5 {
		t.Fatalf("fixture rows = %d, want 5", len(before))
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	st.Close()
	if v, err := readVersion(t, path); err != nil || v != schemaVersion {
		t.Fatalf("post-migrate user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	// Open also runs the finished-state retention sweep: terminal rows lose
	// their payload (dispatch-time work) but keep error and result. Expect
	// exactly that, and nothing else, to differ from the pre-migration dump.
	expected := map[int64]map[string]any{}
	for rowid, cols := range before {
		c := map[string]any{}
		for k, v := range cols {
			c[k] = v
		}
		if status, ok := c["status"].(string); ok && (status == "error" || status == "cancelled") {
			c["payload"] = nil
		}
		expected[rowid] = c
	}
	after := jobDump(t, path)
	if len(after) != len(expected) {
		t.Fatalf("rows after rebuild = %d, want %d", len(after), len(expected))
	}
	for rowid, expCols := range expected {
		gotCols, ok := after[rowid]
		if !ok {
			t.Fatalf("rowid %d lost by the rebuild", rowid)
		}
		for col, ev := range expCols {
			gv := gotCols[col]
			if fmt.Sprint(ev) != fmt.Sprint(gv) {
				t.Errorf("rowid %d column %s = %v after rebuild, want %v", rowid, col, gv, ev)
			}
		}
	}
	if !jobIndexExists(t, path, "jobs_status") {
		t.Error("jobs_status index missing after the rebuild")
	}
	if !jobIndexExists(t, path, "jobs_render_ref") {
		t.Error("jobs_render_ref index missing after the rebuild")
	}
	// The render registration's unique index still refuses a duplicate ref.
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	dup := Job{JobID: "x-render-dup", Kind: KindRender, Executor: "persona-a", ExternalRef: "ext-7",
		Persona: "persona-a", Priority: 4, Status: StatusQueued, QueuedAt: 1730000005, Chain: []string{"card-x"}}
	if err := st2.insert(dup, 1730000005); err == nil {
		t.Error("a second row for the same (executor, external_ref) was accepted; want the rebuilt unique index to refuse it")
	}
	st2.Close()
	// The step is idempotent: a second open lands where the first left it.
	if v, err := readVersion(t, path); err != nil || v != schemaVersion {
		t.Fatalf("user_version after the second open = %d (%v), want %d (unchanged)", v, err, schemaVersion)
	}
	if again := jobDump(t, path); len(again) != len(expected) {
		t.Fatalf("rows after the second open = %d, want %d", len(again), len(expected))
	}
}

// TestJobsTableLayoutBlobsLast pins the v9 layout: the jobs table's LAST
// THREE columns are payload, error and result. It fails for whoever next adds
// a column with ALTER TABLE (that column lands before the blobs and a
// blob-less scan walks the blob chains again — A1's cost): the fix is a
// rebuild into the new order, like v9Migration did.
func TestJobsTableLayoutBlobsLast(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/queue.sqlite3"
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open fresh store: %v", err)
	}
	st.Close()
	cols := jobColumns(t, path)
	if len(cols) < 3 {
		t.Fatalf("jobs table has %d columns, want at least 3", len(cols))
	}
	last := []string{cols[len(cols)-3], cols[len(cols)-2], cols[len(cols)-1]}
	want := []string{"payload", "error", "result"}
	for i, c := range last {
		if c != want[i] {
			t.Fatalf("jobs table's last three columns are %v, want %v: a column added with "+
				"ALTER TABLE lands before the blobs and makes a blob-less scan walk the blob "+
				"chains again  — rebuild the table into the new "+
				"order, like v9Migration did", last, want)
		}
	}
}

// TestMigrationV8ToV9FailureLeavesTheStoreUntouched proves the rebuild is one
// transaction: a v8 store whose rebuild cannot run (its jobs table is missing
// a column the copy names) fails the start with a named schema error and
// leaves schema 8 untouched — the old table still stands and user_version is
// still 8 — as the ladder's other steps do.
func TestMigrationV8ToV9FailureLeavesTheStoreUntouched(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/queue.sqlite3"
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// A v8 jobs table that LACKS the host_ram_bytes column the rebuild's copy
	// names: the INSERT ... SELECT fails inside the transaction.
	ddlV8Broken := `CREATE TABLE jobs (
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
  native_session TEXT,
  repository TEXT,
  named_model TEXT,
  tool_followup INTEGER,
  executed_runtime TEXT,
  executed_entry TEXT,
  kind TEXT NOT NULL DEFAULT 'llm',
  executor TEXT NOT NULL DEFAULT '',
  external_ref TEXT NOT NULL DEFAULT '',
  render_model TEXT NOT NULL DEFAULT '',
  media TEXT NOT NULL DEFAULT '',
  workflow TEXT NOT NULL DEFAULT '',
  chain_json TEXT NOT NULL DEFAULT '',
  updated_at REAL NOT NULL
)`
	for _, stmt := range []string{ddlV8Broken, telemetryDDL,
		`INSERT INTO jobs (job_id, role, priority, status, queued_ts, updated_at)
		 VALUES('kept','chat',3,'queued',1730000000,1730000000)`,
		`PRAGMA user_version=8`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build broken v8 store: %v", err)
		}
	}
	_ = db.Close()

	if _, err := Open(path); err == nil {
		t.Fatal("Open of the broken v8 store succeeded, want the named schema error")
	} else if !strings.Contains(err.Error(), "schema") {
		t.Fatalf("Open error = %v, want a named schema error", err)
	}
	if v, err := readVersion(t, path); err != nil || v != 8 {
		t.Fatalf("user_version after the failed open = %d (%v), want 8 (untouched)", v, err)
	}
	if !tableExists(t, path, "jobs") {
		t.Fatal("the old jobs table is gone after a failed rebuild; the step must leave v8 untouched")
	}
}
