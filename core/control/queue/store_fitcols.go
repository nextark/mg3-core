package queue

import "database/sql"

// The context-fit columns (store schema v11; INV-queue-15's fit clause,
// fit.go; operator 2026-12-01 "skip if doesn't fit").
//
// prompt_estimate is the payload's prompt size by the core's one estimator
// (wire.EstimatePromptTokens) and max_output_tokens the completion budget the
// request declares (wire.DeclaredOutputTokens), both computed once at
// admission. The dispatch scan carries no payload, so the walk's fit gate
// reads these. Both are nullable INTEGER: NULL (a row from before v11, or an
// unreadable payload) is unknown, and an unknown estimate is never gated —
// the gate does not guess.

// fitColumns are the fit columns, in the order fitScan reads them.
const fitColumns = `prompt_estimate, max_output_tokens`

// fitScan holds one row's fit columns while it scans.
type fitScan struct {
	prompt, maxOut sql.NullInt64
}

// dest is the scan destinations, in fitColumns order.
func (f *fitScan) dest() []any { return []any{&f.prompt, &f.maxOut} }

// apply sets the fit facts on j (NULL reads 0, unknown).
func (f *fitScan) apply(j *Job) {
	j.PromptEstimate = int(f.prompt.Int64)
	j.MaxOutputTokens = int(f.maxOut.Int64)
}

// fitArgs are the insert arguments of j's fit columns: 0 stores NULL.
func fitArgs(j Job) []any {
	return []any{nullPositive(j.PromptEstimate), nullPositive(j.MaxOutputTokens)}
}

// nullPositive stores a positive count, else NULL.
func nullPositive(n int) any {
	if n <= 0 {
		return nil
	}
	return n
}

// v11Migration is the v10 -> v11 rebuild: the fit columns land BEFORE the
// blobs (after interactive), so a blob-less scan still stops at the end of
// the main row page (the TestJobsTableLayoutBlobsLast invariant; a bare
// ALTER TABLE ADD COLUMN would append after result). The copy names every
// v10 column and keeps each rowid (the admission order, Job.Seq); the new
// columns read NULL. One transaction (the caller's migrateTx).
var v11Migration = []string{
	`CREATE TABLE jobs_new (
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
  min_vram_mb INTEGER NOT NULL DEFAULT 0,
  host_ram_bytes INTEGER NOT NULL DEFAULT 0,
  interactive INTEGER NOT NULL DEFAULT 0,
  prompt_estimate INTEGER,
  max_output_tokens INTEGER,
  updated_at REAL NOT NULL,
  payload    TEXT,
  error      TEXT,
  result     TEXT
)`,
	`INSERT INTO jobs_new (rowid, job_id, subject, role, capability, priority, status,
	 queued_ts, started_ts, finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, kind, executor, external_ref, render_model, media, workflow,
	 chain_json, min_vram_mb, host_ram_bytes, interactive, updated_at, payload, error, result)
	 SELECT rowid, job_id, subject, role, capability, priority, status,
	 queued_ts, started_ts, finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, kind, executor, external_ref, render_model, media, workflow,
	 chain_json, min_vram_mb, host_ram_bytes, interactive, updated_at, payload, error, result
	 FROM jobs`,
	`DROP TABLE jobs`,
	`ALTER TABLE jobs_new RENAME TO jobs`,
	`CREATE INDEX jobs_status ON jobs(status)`,
	`CREATE UNIQUE INDEX jobs_render_ref ON jobs(executor, external_ref) WHERE kind = 'render'`,
}
