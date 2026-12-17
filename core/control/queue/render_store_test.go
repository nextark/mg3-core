package queue

// Store schema v8 (docs/QUEUE_PLAN.md C.2): a v7 store opens as v8 with every
// existing row an LLM row, the render schema in place (one registration per
// (executor, external_ref), the job_progress table, the telemetry render
// columns), and the retention sweep takes a job's progress row with its job.

import (
	"database/sql"
	"testing"
)

func TestMigrationV8KeepsRowsAsLLM(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/queue.sqlite3"
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open v7 db: %v", err)
	}
	for _, stmt := range []string{ddl, telemetryDDL,
		`INSERT INTO jobs (job_id, role, priority, status, queued_ts, updated_at)
		 VALUES('legacy-queued','chat',3,'queued',1730000000,1730000000)`,
		`INSERT INTO jobs (job_id, role, priority, status, queued_ts, executed_runtime, executed_entry, updated_at)
		 VALUES('legacy-done','chat',3,'done',1730000000,'card-b-q4','card-x',1730000000)`,
		`INSERT INTO job_telemetry (job_id, kv_class_at_start, model, card) VALUES('legacy-done','cold','card-b-q4','card-x')`,
		`PRAGMA user_version=7`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build v7 store (%s): %v", stmt, err)
		}
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()
	if v, err := readVersion(t, path); err != nil || v != schemaVersion {
		// Open completes every pending step in one call: the v8 render step
		// and the v9 blob-last rebuild (A1) both run, so the store lands at
		// the current schema version, not at the v8 stamp.
		t.Fatalf("post-migrate user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	rows, err := st.listAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows after migration = %d (%v), want 2", len(rows), err)
	}
	for _, j := range rows {
		if j.Kind != KindLLM || j.IsRender() || j.Executor != "" || len(j.Chain) != 0 {
			t.Errorf("row %s = kind %q executor %q chain %v, want an LLM row", j.JobID, j.Kind, j.Executor, j.Chain)
		}
	}
	if rec, ok, err := st.telemetryForJob("legacy-done"); err != nil || !ok || rec.Kind != KindLLM {
		t.Errorf("telemetry after migration = %+v ok=%v (%v), want an llm record", rec, ok, err)
	}
	// The render schema: one registration per (executor, ref).
	render := Job{JobID: "render-a", Kind: KindRender, Executor: "persona-a", ExternalRef: "1", Persona: "persona-a",
		Priority: 3, Status: StatusQueued, QueuedAt: 1730000001, Chain: []string{"card-x"}, RenderModel: "model-render", Media: "video"}
	if err := st.insert(render, 1730000001); err != nil {
		t.Fatalf("insert render row: %v", err)
	}
	dup := render
	dup.JobID = "render-b"
	if err := st.insert(dup, 1730000002); err == nil {
		t.Fatal("a second row for the same (executor, external_ref) was accepted; want the unique index to refuse it")
	}
	got, ok, err := st.findByID("render-a")
	if err != nil || !ok || got.Kind != KindRender || got.Chain[0] != "card-x" || got.RenderModel != "model-render" {
		t.Fatalf("render row = %+v ok=%v (%v)", got, ok, err)
	}
	if !tableExists(t, path, "job_progress") {
		t.Fatal("job_progress table missing after migration")
	}
}

func TestRetentionDropsProgress(t *testing.T) {
	t.Parallel()
	st := newTempStore(t, "progress")
	for i, id := range []string{"old", "new"} {
		j := Job{JobID: id, Kind: KindRender, Executor: "persona-a", ExternalRef: id, Persona: "persona-a",
			Priority: 3, Status: StatusQueued, QueuedAt: float64(1730000000 + i), Chain: []string{"card-x"}}
		if err := st.insert(j, float64(1730000000+i)); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if _, err := st.db.Exec(`INSERT INTO job_progress VALUES(?, 'sampling', 1, 2, 1.5, 'it/s', ?)`, id, float64(1730000000+i)); err != nil {
			t.Fatalf("progress %s: %v", id, err)
		}
		if _, err := st.db.Exec(`UPDATE jobs SET status='done', updated_at=? WHERE job_id=?`, float64(1730000010+i), id); err != nil {
			t.Fatalf("terminal %s: %v", id, err)
		}
	}
	if err := st.pruneTerminalRetention(1); err != nil {
		t.Fatalf("retention: %v", err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM job_progress WHERE job_id='old'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the pruned job's progress rows = %d (%v), want 0", n, err)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM job_progress WHERE job_id='new'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the kept job's progress rows = %d (%v), want 1", n, err)
	}
}
