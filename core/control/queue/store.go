package queue

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// The durable store: one SQLite file owns every job row. It is schema-versioned
// (PRAGMA user_version, bumped atomically with the schema) and single-writer.
// modernc.org/sqlite is a pure-Go driver (no cgo); it is a frozen dep.
//
// Every write is a conditional (compare-and-swap) update whose rowcount proves
// the precondition held, so the state-machine transitions are enforced by the
// store, not by trusting in-memory state. A missing/incorrect precondition
// returns a named error rather than a silent no-op.

// Status is the job state (INV-queue-2 lifecycle:
// prepared -> queued -> running -> done | error | cancelled). It is a typed
// string so control flow switches on the enum, never a raw literal (banned
// idiom §3.3): the string read from the database is converted here at the
// boundary and never switched on as a bare string.
type Status string

const (
	StatusPrepared  Status = "prepared"
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusDone      Status = "done"
	StatusError     Status = "error"
	StatusCancelled Status = "cancelled"
)

// terminal reports whether s is a terminal state (done, error, cancelled).
func (s Status) terminal() bool {
	switch s {
	case StatusDone, StatusError, StatusCancelled:
		return true
	}
	return false
}

// readyStates are the states a job may transition out of on completion: a job
// that is queued or running (or was just released from prepared) is terminal-able.
const readyStates = "('queued','running','prepared')"

// Job is one durable job row, as a queryable receipt (INV-queue-1). Timestamps
// are fractional Unix seconds; a zero value means the column is NULL (e.g. a
// missing queued_ts reads as age 0, INV-queue-5).
type Job struct {
	JobID string `json:"job_id"`
	// Subject is an opaque caller-supplied label carried through untouched
	// (routing/display only). Since the 2026-10-28 operator ruling there is no
	// authentication: nothing keys on this field, it is never a scope or an
	// ownership fact, and the idempotency identity is the uid alone.
	Subject string `json:"subject,omitempty"`
	// Persona is the admitted persona name (the "role" vocabulary is dead):
	// identity, capability and card-chain routing read it. The persisted
	// column keeps its legacy `role` name (store schema v4); renaming it is a
	// schema migration, not this rename.
	Persona    string  `json:"persona,omitempty"`
	Capability string  `json:"capability,omitempty"`
	Priority   int     `json:"priority"`
	Status     Status  `json:"status"`
	QueuedAt   float64 `json:"queued_ts"`
	// Seq is the admission sequence (the store's rowid): the deterministic
	// FIFO tiebreak for same-second rows. It is an internal ordering fact
	// (the rowid is not receipt data), populated by every scan and never
	// written by hand. Same-second ordering is seq FIFO — never the job id
	// (a uid-derived hash is a coin flip as a tiebreak).
	Seq             int64           `json:"-"`
	StartedAt       float64         `json:"started_ts"`
	FinishedAt      float64         `json:"finished_ts"`
	SessionID       string          `json:"session_id,omitempty"`
	JobClass        string          `json:"job_class,omitempty"`
	NativeSession   string          `json:"native_session,omitempty"`
	Repository      string          `json:"repository,omitempty"`
	NamedModel      string          `json:"named_model,omitempty"`
	ToolFollowup    bool            `json:"tool_followup,omitempty"`
	ExecutedRuntime string          `json:"executed_runtime,omitempty"`
	Payload         json.RawMessage `json:"payload,omitempty"`
	Error           string          `json:"error,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	UpdatedAt       float64         `json:"updated_at"`
	// ExecutedEntry is the chain entry (card or remote slot id) that ran the
	// job, recorded at completion from the D15 job.result (SE-9): the device.
	// ExecutedRuntime names the runtime key only, and one key can be served
	// by more than one entry (INV-execution-8). Empty for a row that has not
	// completed, or that completed before store schema v7.
	ExecutedEntry string `json:"executed_entry,omitempty"`
	// The render job's facts (docs/QUEUE_PLAN.md R8, C.2; store schema v8).
	// Kind is KindLLM or KindRender (every pre-v8 row reads llm). A render row
	// stores the executor as its persona (the role column) and the
	// registration's subject; Chain is its declared cards in preference order
	// (the row's own chain, never a persona's), and the rest are the
	// executor's own figures, carried to the lane's claim.
	Kind         string   `json:"kind"`
	Executor     string   `json:"executor,omitempty"`
	ExternalRef  string   `json:"external_ref,omitempty"`
	RenderModel  string   `json:"render_model,omitempty"`
	Media        string   `json:"media,omitempty"`
	Workflow     string   `json:"workflow,omitempty"`
	Chain        []string `json:"chain,omitempty"`
	MinVRAMMB    int      `json:"min_vram_mb,omitempty"`
	HostRAMBytes int64    `json:"host_ram_bytes,omitempty"`
	// Interactive is the job's classification under docs/BATCH_RELEASE_PLAN.md
	// R1 (item 1; store schema v10): true only for HIS coding (a job carrying
	// a native session) or his chat (a configured `interactive_personas`
	// persona); every other job is BATCH. The arbiter's warm holds (the flip
	// cool-off, the idle-flip window, the restore grace, the flip hold) stand
	// for an interactive job whose next request is expected, and are skipped
	// for a batch job whose end is known (R2). Set once at admission (the
	// gateway's buildAdmitInput computes R1 for the admitted job) and carried
	// on the durable row so recovery and the arbiter's holder view read the
	// SAME fact. Rows predating schema v10 read as batch: the fail-safe
	// direction (a batch job misread interactive would earn a warm hold its
	// end does not need; the reverse costs one model load — the accepted
	// cost). Render rows are always batch (their admission does not compute
	// R1).
	Interactive bool `json:"interactive,omitempty"`
	// PromptEstimate and MaxOutputTokens are the job's context-fit facts
	// (INV-queue-15's fit clause, fit.go; store schema v11), computed ONCE
	// at admission from the payload: the core's one prompt estimator
	// (wire.EstimatePromptTokens) and the completion budget the request
	// declares (wire.DeclaredOutputTokens). The scan rows carry no payload,
	// so the dispatch walk reads these. 0 is unknown / undeclared: a row
	// predating schema v11 has no estimate and is never fit-gated.
	PromptEstimate  int `json:"prompt_estimate,omitempty"`
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
}

// The job kinds (QUEUE_PLAN C.2): an LLM job runs on the execution plane, a
// render job on a render executor's slot (the gateway's RenderLane).
const (
	KindLLM    = "llm"
	KindRender = "render"
)

// IsRender reports whether the row is a render job.
func (j Job) IsRender() bool { return j.Kind == KindRender }

// configError is a named, ConfigError-style error: a durable-state failure the
// caller can distinguish and, for corruption, fail loud on.
type configError struct {
	Field   string
	Message string
}

func (e configError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return e.Field + ": " + e.Message
}

func newConfigError(field, msg string) configError { return configError{Field: field, Message: msg} }

// ErrEmptyResult is returned when a completion carries no retained result: a
// done receipt without a retained result is not a usable completion.
var ErrEmptyResult = newConfigError("complete", "cannot complete a job without a retained result")

// ErrNotFound is returned when a job id has no durable row.
var ErrNotFound = newConfigError("get", "no job with that id")

// ErrStateMismatch is what a queue verb answers when its transition's
// precondition did not hold (the row was in a different state): the job is
// already past the state the caller assumed, so the caller adopts the row the
// verb returns with it rather than re-running. The store's cas reports that
// case as changed=false with no error; the verbs name it.
var ErrStateMismatch = newConfigError("cas", "job is not in the expected state")

// ErrHeapUnreadable is returned by liveHeap.snapshot when the dispatch-heap
// liveness cannot be read (INV-queue-12). Recover treats it as a fail-closed
// signal: every row is read as live, nothing is released, and the slot stays
// fenced. It is a named configError so callers can distinguish an unreadable
// heap from a store error or a corrupt row.
var ErrHeapUnreadable = newConfigError("heap", "dispatch-heap liveness is unreadable")

// ErrInjectedStore is the injected store-write failure of the failCasOnce test
// seam (review 2026-12-11 blocker 2, CORE_REQUESTS 2026-12-11 L322): the
// slot-idle reconcile must treat a TRANSIENT store error on its attempt-scoped
// terminalize as retryable (keep the mark for the next report), never as a
// silent loss. It is a plain error so a caller can distinguish an injected
// transport failure from a state mismatch (ErrStateMismatch).
var ErrInjectedStore = errors.New("queue: injected store failure")

// store is the durable SQLite layer.
type store struct {
	db   *sql.DB
	path string
	// rows cache: mutators bump rowsRev and listAllCached serves the last rows
	// for the current revision. The estimator's call graph reaches listAll
	// once per job/entry/occupant — uncached that is O(N^2) full-table scans
	// per view (the /v1/queue display and the dispatch poll both hot-loop it).
	// A revision means "the rows a cache holds are stale"; a write that
	// changed no job row bumps it by nothing (A4, K6).
	rowsRev    atomic.Uint64
	mu         sync.Mutex
	cacheGen   uint64
	cacheRows  []Job
	cacheOK    bool
	queuedGen  uint64
	queuedRows []Job
	queuedOK   bool
	// telemetry-per-card cache, following ITS OWN revision (telemRev, A4c,
	// K6): the dispatch pass's residency and KV inference read one card's
	// ledger per pass; between ledger writes the ledger is unchanged and the
	// scan is free. Only a telemetry write (insertTelemetry) or the
	// retention prune moves it — a job-row write no longer throws both
	// cards' ledgers away (before A4c every job write bumped the one shared
	// revision, so the ledgers were re-scanned after every job write).
	telemRev   atomic.Uint64
	telemGen   uint64
	telemCards map[string][]TelemetryRecord
	// measured-prompt memo (budget_shadow.go, the shadow gate's per-occupant
	// read): the session's newest measured prompt size, keyed by session,
	// following the SAME telemetry revision the card cache follows. The
	// shadow's budget evaluation reads one occupant's measurement per pass;
	// between telemetry writes the ledger is unchanged and the lookup is a
	// map read. A job-row write (the session_id column) moves rowsRev, not
	// telemRev, so the memo keys on telemRev alone — a session whose row
	// changed identity re-reads on the next telemetry write, the same
	// staleness window the card cache already carries.
	measGen    uint64
	measPrompt map[string]int64
	measOK     map[string]bool
	// fullRowReads counts the FULL-row reads (findByID: the row with its
	// payload, error and result blobs). The display pins (A3,
	// the savings review) use it: a read route must pay for a full row
	// only when it needs the row's blobs, never to test one field of it.
	fullRowReads atomic.Int64
	// failCasOnce is a TEST SEAM (same-package or the exported seam below,
	// review 2026-12-11 blocker 2, CORE_REQUESTS 2026-12-11 L322): when
	// set, the next cas write fails once with ErrInjectedStore (a TRANSIENT
	// store error) and the flag clears — so a test can prove the slot-idle
	// reconcile keeps its mark for a retryable reconcile instead of silently
	// losing it. It exists ONLY to exercise the retryable-error path; the
	// production path never sets it. Guarded by the store's mu.
	failCasOnce bool
	// failRunningCASOnce is the TARGETED form of failCasOnce (review
	// 2026-12-11 blocker 2): when set, the next cas write whose query is the
	// attempt-scoped running terminalize (FailRunning's
	// `status='running' AND executed_entry=?`) fails once with ErrInjectedStore
	// and the flag clears — so a test injects the transient failure on EXACTLY the
	// reconcile's terminalize, never on an unrelated accept's markRunning. The
	// production path never sets it. Guarded by the store's mu.
	failRunningCASOnce bool
}

// storeColumns is the column order the SELECTs and scans rely on. Keep the
// column list and scanRow in lock-step. The leading `rowid` is the admission
// sequence (Job.Seq — the same-second FIFO tiebreak; the rowid is assigned in
// insert order and survives restarts and retention pruning of older rows).
const storeColumns = `rowid, job_id, subject, role, capability, priority, status,
		queued_ts, started_ts, finished_ts, session_id, job_class,
		native_session, repository, named_model, tool_followup, executed_runtime,
		executed_entry, ` + renderColumns + `, interactive, ` + fitColumns + `, updated_at, payload, error, result`

// renderColumns are the render job's columns (schema v8, QUEUE_PLAN C.2), in
// the order scanRender reads them.
const renderColumns = `kind, executor, external_ref, render_model, media, workflow,
		chain_json, min_vram_mb, host_ram_bytes`

// scanColumns is the projection the SCANNING paths read (dispatch ordering,
// demand, gates, the overview): every fact EXCEPT the payload/error/result
// blobs. The blobs dwarf the row facts (2026-10-30: ~2.9MB of blob mass on
// 359 rows) and the dispatch pump scans the whole table per pass —
// materializing them per pass was the mg3-control CPU/GC burn (10ms poll ×
// full-blob scan × pure-Go sqlite). A caller that needs a row's blobs fetches
// THAT row (findByID): one small read per picked job, never per scan. Keep it
// in lock-step with scanLight. Since schema 9 the table itself puts the three
// blobs LAST (after updated_at), so a scan projection that names no blob
// stops at the end of the main row page and never walks a blob's overflow
// page chain; the layout test in store_layout_test.go keeps it that way —
// the moment someone adds a column with ALTER TABLE, the blobs are no longer
// the last three and that test names the fix (rebuild, like v9Migration).
const scanColumns = `rowid, job_id, subject, role, capability, priority, status,
		queued_ts, started_ts, finished_ts, session_id, job_class,
		native_session, repository, named_model, tool_followup, executed_runtime,
		executed_entry, ` + renderColumns + `, interactive, ` + fitColumns + `, updated_at`

// Open opens (creating if necessary) the store at path and migrates it to the
// current schema. It is the only constructor: the path is injectable (default
// /var/lib/mg3/queue.sqlite3).
func Open(path string) (*store, error) {
	if path == "" {
		return nil, newConfigError("open", "store path is required")
	}
	// busy_timeout(10000) is the old system's exact store-open pragma
	// (runtime_plane/core/gateway/__main__.py: `PRAGMA busy_timeout=10000`):
	// a burst of writers on one store file (coder sessions + probes +
	// boot-recovery writes) queues on the write lock instead of failing with
	// SQLITE_BUSY. The bounded busyRetry below is the belt above it — never a
	// wider wait used to hide a failure (2026-10-29 wiring-audit decision).
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, newConfigError("open", err.Error())
	}
	s := &store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	// The dispatch scans read by status (listQueued): the index is idempotent
	// schema, outside the version ladder.
	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status)`,
		`CREATE INDEX IF NOT EXISTS job_telemetry_card ON job_telemetry(card)`,
		`CREATE INDEX IF NOT EXISTS job_telemetry_model_card ON job_telemetry(model, card)`,
	} {
		if _, err := s.db.Exec(idx); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	// Finished-state retention runs at boot too: a table that grew unbounded
	// before this policy existed is healed at the first open (the reference's
	// keep-trim semantics).
	if err := s.pruneTerminalRetention(0); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *store) Close() error { return s.db.Close() }

// ddl is the single schema, version 1. It uses plain CREATE TABLE (not
// IF NOT EXISTS) under a schema-version check in migrate, so a live table that
// predates the code cannot be silently re-used with the wrong shape (banned
// idiom §3.2).
//
// It keeps the v7 column order (updated_at after the blobs) ON PURPOSE: a
// fresh store is stamped user_version=7 and then walks the same ladder the
// live store walks — the v8 render step and the v9 rebuild (v9Migration) in
// their one shared definition below. A fresh store reaches the current shape
// through exactly the same steps as a migrated one; nothing is ever built in
// its final shape directly. (The table's column order is the v9 rebuild's
// job; see v9Migration.)
const ddl = `CREATE TABLE jobs (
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
  payload    TEXT,
  error      TEXT,
  result     TEXT,
  updated_at REAL NOT NULL
)`

// telemetryDDL is the job_telemetry table (INV-execution-13, D20 §3.1; store
// schema v5): one row per accepted generation, keyed by job_id. Every column
// except the key and kv_class_at_start is nullable because the unknown record
// stores NULL measurements — never fabricated zeros. The writer and readers
// live in telemetry.go.
const telemetryDDL = `CREATE TABLE job_telemetry (
  job_id            TEXT PRIMARY KEY,
  prompt_tokens     INTEGER,
  cached_tokens     INTEGER,
  generated_tokens  INTEGER,
  ttft_ms           REAL,
  prefill_ms        REAL,
  decode_ms         REAL,
  decode_tps        REAL,
  prefill_tps       REAL,
  switch_ms         REAL,
  kv_class_at_start TEXT NOT NULL,
  model             TEXT,
  card              TEXT,
  started_at        REAL,
  finished_at       REAL
)`

// schemaVersion is the current schema revision (PRAGMA user_version).
const schemaVersion = 11

// v8Migration is the v7 -> v8 step, the plan's DDL as written
// (docs/QUEUE_PLAN.md C.2): the jobs table's render columns (every existing
// row reads kind 'llm'), one registration per (executor, external_ref), the
// render job's live progress (one row per job, deleted with it by the
// retention sweep) and the telemetry ledger's render columns.
var v8Migration = []string{
	`ALTER TABLE jobs ADD COLUMN kind TEXT NOT NULL DEFAULT 'llm'`,
	`ALTER TABLE jobs ADD COLUMN executor TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN external_ref TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN render_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN media TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN workflow TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN chain_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN min_vram_mb INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE jobs ADD COLUMN host_ram_bytes INTEGER NOT NULL DEFAULT 0`,
	`CREATE UNIQUE INDEX IF NOT EXISTS jobs_render_ref ON jobs(executor, external_ref) WHERE kind = 'render'`,
	`CREATE TABLE IF NOT EXISTS job_progress (
  job_id TEXT PRIMARY KEY, phase TEXT NOT NULL, step INTEGER NOT NULL, steps INTEGER NOT NULL,
  rate REAL NOT NULL, unit TEXT NOT NULL, updated_ts REAL NOT NULL)`,
	`ALTER TABLE job_telemetry ADD COLUMN kind TEXT NOT NULL DEFAULT 'llm'`,
	`ALTER TABLE job_telemetry ADD COLUMN steps INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE job_telemetry ADD COLUMN rate REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE job_telemetry ADD COLUMN rate_unit TEXT NOT NULL DEFAULT ''`,
}

// v9Migration is the v8 -> v9 step :
// the jobs table is REBUILT so that its three blob columns (payload, error,
// result) are its LAST three columns, behind updated_at.
//
// Why: every ALTER TABLE since v7 appended its columns after the blobs in the
// row (the nine v8 render columns, and on live stores the v2-v6 additions sit
// behind the blobs too). SQLite keeps a large value in a chain of overflow
// pages and must walk that chain to reach ANY column declared after it, so a
// "light" scan that selects no blob still paid for every blob on every row.
// Measured 2026-11-25 offline: 110 rows of 60 KB payloads scanned in 2.9 ms
// against 0.21 ms when the scan's columns lie in front of the blobs; 25 rows
// of 2.4 MB (image jobs) in 14.5 ms against 0.04 ms. Both row caches are
// re-read after every store write, by the overview and by the dispatch pump
// (16 passes a second), so the cost repeats on every write.
//
// The rebuild copies every row by an explicit column list and by its rowid
// (the admission order, Job.Seq, the same-second tiebreak): a rebuild that
// lets SQLite renumber the rows would reorder the queue. Every column and
// index is recreated, the old table is dropped and the new one renamed, so
// the column names and every query are untouched.
// v9Migration is the A1 rebuild, and v10Migration the
// docs/BATCH_RELEASE_PLAN.md item 1 (R1) step that adds the interactivity
// column (see the migrate ladder above). Each runs in one transaction (the
// caller's migrateTx): a half-applied step must never leave a stale version
// stamp over a partly-new shape.
var v9Migration = []string{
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
  updated_at REAL NOT NULL,
  payload    TEXT,
  error      TEXT,
  result     TEXT
)`,
	`INSERT INTO jobs_new (rowid, job_id, subject, role, capability, priority, status,
	 queued_ts, started_ts, finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, kind, executor, external_ref, render_model, media, workflow,
	 chain_json, min_vram_mb, host_ram_bytes, updated_at, payload, error, result)
	 SELECT rowid, job_id, subject, role, capability, priority, status,
	 queued_ts, started_ts, finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, kind, executor, external_ref, render_model, media, workflow,
	 chain_json, min_vram_mb, host_ram_bytes, updated_at, payload, error, result
	 FROM jobs`,
	`DROP TABLE jobs`,
	`ALTER TABLE jobs_new RENAME TO jobs`,
	`CREATE INDEX jobs_status ON jobs(status)`,
	`CREATE UNIQUE INDEX jobs_render_ref ON jobs(executor, external_ref) WHERE kind = 'render'`,
}

// v10Migration is the docs/BATCH_RELEASE_PLAN.md item 1 (R1) rebuild: the
// jobs table gains the interactivity classification column.
//
// The column is INTEGER 0/1 (not TEXT) and NOT NULL DEFAULT 0: a pre-existing
// row reads as NOT interactive — batch, the R2 fail-safe direction (a
// misread-as-interactive job would earn a warm hold its end does not need;
// a misread-as-batch job only pays one model load the operator accepted:
// "A switch still pays the model load. That is the accepted cost").
//
// It lands BEFORE the blobs (after host_ram_bytes), so a blob-less scan
// (scanColumns) still stops at the end of the main row page and never walks
// a blob's overflow page chain — the blobs stay the last three columns
// (the TestJobsTableLayoutBlobsLast invariant), which a bare ALTER TABLE ADD
// COLUMN could not do (it would append after result). One transaction: the
// copy names every v9 column, and the drop and the rename stand only with it.
var v10Migration = []string{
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
  updated_at REAL NOT NULL,
  payload    TEXT,
  error      TEXT,
  result     TEXT
)`,
	`INSERT INTO jobs_new (rowid, job_id, subject, role, capability, priority, status,
	 queued_ts, started_ts, finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, kind, executor, external_ref, render_model, media, workflow,
	 chain_json, min_vram_mb, host_ram_bytes, updated_at, payload, error, result)
	 SELECT rowid, job_id, subject, role, capability, priority, status,
	 queued_ts, started_ts, finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, kind, executor, external_ref, render_model, media, workflow,
	 chain_json, min_vram_mb, host_ram_bytes, updated_at, payload, error, result
	 FROM jobs`,
	`DROP TABLE jobs`,
	`ALTER TABLE jobs_new RENAME TO jobs`,
	`CREATE INDEX jobs_status ON jobs(status)`,
	`CREATE UNIQUE INDEX jobs_render_ref ON jobs(executor, external_ref) WHERE kind = 'render'`,
}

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
	schemaV8 = 8
	schemaV9 = 9
)

// schemaV10 is the interactive-column schema (the v10 -> v11 step's start).
const schemaV10 = 10

// migrate brings the store to the current schema version, completing every
// pending step in one Open (a store the code can query is the only useful
// post-condition; an upgrade must not need a second process start). It reads
// user_version and applies:
//
//   - 0   -> fresh: create the tables in their v7 shape, set user_version=7
//     (the v7 step below then brings them to the current shape: one
//     definition of the render additions, never a second copy in the DDL).
//   - 1   -> v1: add the declarative subject_class column (INV-queue-11) so the
//     per-slot delegate-cap can read it at dispatch and recovery, set
//     user_version=2.
//   - 2   -> v2: add the INV-queue-13 continuation-identity columns
//     (native_session, repository, tool_followup, executed_runtime), set
//     user_version=3. All nullable; pre-existing rows read as no continuation
//     identity (the preference is fail-safe off).
//   - 3   -> v3: add the declarative named_model column (INV-queue-14) so the
//     named-model hold survives recovery and a restart never dispatches a
//     named-model job to the wrong profile, set user_version=4. Nullable: a
//     pre-existing row reads as naming no model (unaffected).
//   - 4   -> v4: create the job_telemetry table (INV-execution-13), the
//     bounded per-(model, card) generation-rate ledger, set user_version=5.
//     A pre-existing store records no generations yet; its jobs rows are
//     untouched.
//   - 5   -> v5: drop the subject_class column (operator ruling 2026-10-28:
//     INV-queue-11's SubjectClass dies with the delegate cap — the column is
//     added at v1 and dropped again here), set user_version=6. Rows keep
//     working; every other column is untouched.
//   - 6   -> v6: add the nullable executed_entry column (SE-9: the chain
//     entry that ran the job, recorded at completion beside the runtime
//     key), set user_version=7. Pre-existing rows read as no recorded entry.
//   - 7   -> v7: the render job (docs/QUEUE_PLAN.md C.2, v8Migration), in one
//     transaction, set user_version=8. Every existing row reads kind 'llm'.
//   - 8   -> v8: the v9Migration rebuild : the
//     jobs table's blob columns (payload, error, result) become its last
//     three columns, so a scan that names no blob never walks a blob's
//     overflow pages, in one transaction, set user_version=9. A failure
//     leaves the v8 store untouched (the step is rolled back as a whole).
//   - 9   -> v10: the v10Migration rebuild (docs/BATCH_RELEASE_PLAN.md item
//     1, R1): the jobs table gains the interactive classification column
//     (before the blobs — the blobs stay the last three), in one
//     transaction, set user_version=10. Pre-existing rows read as NOT
//     interactive (batch; the R2 fail-safe direction). A failure leaves the
//     v9 store untouched.
//   - 10  -> v11: the v11Migration rebuild (store_fitcols.go, INV-queue-15's
//     fit clause, operator 2026-12-01): the jobs table gains the
//     admission-time prompt_estimate and max_output_tokens columns before
//     the blobs, in one transaction, set user_version=11. Pre-existing rows
//     read NULL (unknown: never fit-gated). A failure leaves schema 10.
//   - schemaVersion -> current: nothing to do.
//   - other -> reject loudly; never alter a live table's shape on the fly.
func (s *store) migrate() error {
	for {
		var v int
		if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
			return newConfigError("schema", "cannot read schema version: "+err.Error())
		}
		switch v {
		case schemaV0:
			if _, err := s.db.Exec(ddl); err != nil {
				return newConfigError("schema", "cannot create jobs table: "+err.Error())
			}
			if _, err := s.db.Exec(telemetryDDL); err != nil {
				return newConfigError("schema", "cannot create job_telemetry table: "+err.Error())
			}
			if _, err := s.db.Exec(`PRAGMA user_version=` + fmt.Sprintf("%d", schemaV7)); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV1:
			// INV-queue-11: carry the declarative subject class so the per-slot
			// delegate-cap reads it at dispatch and recovery. The column is nullable,
			// so pre-existing rows read as the zero value (a delegate, fail-safe).
			if _, err := s.db.Exec(`ALTER TABLE jobs ADD COLUMN subject_class TEXT`); err != nil {
				return newConfigError("schema", "cannot add subject_class: "+err.Error())
			}
			if _, err := s.db.Exec(`PRAGMA user_version=2`); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV2:
			// INV-queue-13: carry the continuation identity. native_session /
			// repository are admitted at admission (INV-gateway-9); tool_followup /
			// executed_runtime are recorded at completion (INV-execution-11).
			// Nullable: a row with all four NULL has no continuation preference.
			for _, col := range []string{
				`ALTER TABLE jobs ADD COLUMN native_session TEXT`,
				`ALTER TABLE jobs ADD COLUMN repository TEXT`,
				`ALTER TABLE jobs ADD COLUMN tool_followup INTEGER`,
				`ALTER TABLE jobs ADD COLUMN executed_runtime TEXT`,
			} {
				if _, err := s.db.Exec(col); err != nil {
					return newConfigError("schema", "continuation migration: "+err.Error())
				}
			}
			if _, err := s.db.Exec(`PRAGMA user_version=3`); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV3:
			// INV-queue-14: carry the declarative named model so the named-model
			// hold re-derives after recovery. Nullable: a pre-existing row reads as
			// naming no model (unaffected by the hold).
			if _, err := s.db.Exec(`ALTER TABLE jobs ADD COLUMN named_model TEXT`); err != nil {
				return newConfigError("schema", "cannot add named_model: "+err.Error())
			}
			if _, err := s.db.Exec(`PRAGMA user_version=4`); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV4:
			// INV-execution-13: create the generation telemetry ledger (new
			// table, no jobs-table shape change). A pre-existing store records
			// no generations yet and its jobs rows are untouched.
			if _, err := s.db.Exec(telemetryDDL); err != nil {
				return newConfigError("schema", "cannot create job_telemetry table: "+err.Error())
			}
			if _, err := s.db.Exec(`PRAGMA user_version=5`); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV5:
			// Operator ruling 2026-10-28: the declarative subject class dies
			// with the per-slot delegate cap (INV-queue-11). Drop the column;
			// every row keeps working.
			if _, err := s.db.Exec(`ALTER TABLE jobs DROP COLUMN subject_class`); err != nil {
				return newConfigError("schema", "cannot drop subject_class: "+err.Error())
			}
			if _, err := s.db.Exec(`PRAGMA user_version=6`); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV6:
			// SE-9: record the device that ran the job (the chain entry)
			// beside the runtime key. Nullable: a pre-existing row reads as
			// no recorded entry, never a guessed one.
			if _, err := s.db.Exec(`ALTER TABLE jobs ADD COLUMN executed_entry TEXT`); err != nil {
				return newConfigError("schema", "cannot add executed_entry: "+err.Error())
			}
			if _, err := s.db.Exec(`PRAGMA user_version=7`); err != nil {
				return newConfigError("schema", "cannot set schema version: "+err.Error())
			}
		case schemaV7:
			// QUEUE_PLAN C.2: the render job, in one transaction (a step that
			// half-applied would leave a v7 stamp over a partly v8 shape).
			if err := s.migrateTx(v8Migration, `PRAGMA user_version=8`); err != nil {
				return newConfigError("schema", "render migration: "+err.Error())
			}
		case schemaV8:
			// A1: the v9 rebuild (blob columns last),
			// in one transaction. A step that half-applied would leave a v8
			// stamp over a partly v9 shape, so the drop and the rename only
			// stand together with the copy.
			if err := s.migrateTx(v9Migration, `PRAGMA user_version=9`); err != nil {
				return newConfigError("schema", "blob-last rebuild: "+err.Error())
			}
		case schemaV9:
			// docs/BATCH_RELEASE_PLAN.md item 1 (R1): carry the job's
			// interactivity classification (interactive = his coding or chat;
			// everything else is batch) so it survives recovery. A v9 store
			// rebuilds into the v10 shape with the new column before the blobs
			// (the blobs stay the last three — the layout test's invariant);
			// pre-existing rows read as NOT interactive (batch — the R2
			// direction, fail-safe for warm holds), one transaction.
			if err := s.migrateTx(v10Migration, `PRAGMA user_version=10`); err != nil {
				return newConfigError("schema", "interactive-column rebuild: "+err.Error())
			}
		case schemaV10:
			// INV-queue-15's fit clause (operator 2026-12-01): the job's
			// admission-time prompt estimate and declared completion budget,
			// before the blobs (store_fitcols.go). Pre-existing rows read
			// NULL = unknown: never fit-gated. One transaction.
			if err := s.migrateTx(v11Migration, `PRAGMA user_version=11`); err != nil {
				return newConfigError("schema", "fit-columns rebuild: "+err.Error())
			}
		case schemaVersion:
			return nil
		default:
			return newConfigError("schema",
				"unsupported schema version "+fmt.Sprintf("%d", v)+"; expected "+fmt.Sprintf("%d", schemaVersion))
		}
	}
}

// migrateTx runs one migration step's statements and its version stamp in
// one transaction.
func (s *store) migrateTx(stmts []string, stamp string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for _, stmt := range append(stmts, stamp) {
		if _, err := tx.Exec(stmt); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// renderScan holds one row's render columns (renderColumns) while it scans.
type renderScan struct {
	kind, executor, ref, model, media, workflow, chain string
	minVRAM                                            int64
	hostRAM                                            int64
}

// dest is the scan destinations, in renderColumns order.
func (r *renderScan) dest() []any {
	return []any{&r.kind, &r.executor, &r.ref, &r.model, &r.media, &r.workflow, &r.chain, &r.minVRAM, &r.hostRAM}
}

// apply sets the render facts on j. A chain that does not decode is a corrupt
// row (recovery's strict validation names it): it reads as no chain here.
func (r *renderScan) apply(j *Job) {
	j.Kind = r.kind
	j.Executor, j.ExternalRef, j.RenderModel = r.executor, r.ref, r.model
	j.Media, j.Workflow = r.media, r.workflow
	j.MinVRAMMB, j.HostRAMBytes = int(r.minVRAM), r.hostRAM
	j.Chain = nil
	if r.chain != "" {
		_ = json.Unmarshal([]byte(r.chain), &j.Chain)
	}
}

// renderArgs are the insert arguments of j's render columns, in
// renderColumns order. An LLM row stores the column defaults.
func renderArgs(j Job) ([]any, error) {
	kind := j.Kind
	if kind == "" {
		kind = KindLLM
	}
	chain := ""
	if len(j.Chain) > 0 {
		b, err := json.Marshal(j.Chain)
		if err != nil {
			return nil, err
		}
		chain = string(b)
	}
	return []any{kind, j.Executor, j.ExternalRef, j.RenderModel, j.Media, j.Workflow, chain, j.MinVRAMMB, j.HostRAMBytes}, nil
}

// scan maps a row to a Job, converting the typed string columns at the
// boundary. A NULL queued_ts / started_ts / finished_ts scans as 0.
func (s *store) scan(row rowScanner) (Job, error) {
	var (
		j        Job
		queued   sql.NullFloat64
		started  sql.NullFloat64
		finished sql.NullFloat64
		payload  sql.NullString
		errcol   sql.NullString
		result   sql.NullString
		status   string
		// [mg3-queue-bugfix] session_id/job_class are nullable columns and must
		// scan into NullString like payload/error/result, not a bare *string;
		// scanning NULL into *string fails with "converting NULL to string".
		// subject/persona/capability are nullable too (no auth since the
		// 2026-10-28 ruling; a prepared row may carry no persona).
		subject    sql.NullString
		persona    sql.NullString
		capability sql.NullString
		session    sql.NullString
		cls        sql.NullString
		native     sql.NullString
		repo       sql.NullString
		named      sql.NullString
		toolF      sql.NullInt64
		execRt     sql.NullString
		execEntry  sql.NullString
		interF     sql.NullInt64
		rs         renderScan
		fs         fitScan
	)
	dest := []any{&j.Seq, &j.JobID, &subject, &persona, &capability, &j.Priority,
		&status, &queued, &started, &finished, &session, &cls,
		&native, &repo, &named, &toolF, &execRt, &execEntry}
	// storeColumns puts the blobs last (the v9 rebuild): the interactive
	// classification (schema v10), the fit facts (v11) and updated_at before
	// them, matching the projection.
	dest = append(append(append(dest, rs.dest()...), &interF), fs.dest()...)
	dest = append(dest, &j.UpdatedAt, &payload, &errcol, &result)
	if err := row.Scan(dest...); err != nil {
		return Job{}, err
	}
	rs.apply(&j)
	fs.apply(&j)
	j.Subject = nullString(subject)
	j.Persona = nullString(persona)
	j.Capability = nullString(capability)
	j.Status = Status(status)
	j.SessionID = nullString(session)
	j.JobClass = nullString(cls)
	j.NativeSession = nullString(native)
	j.Repository = nullString(repo)
	j.NamedModel = nullString(named)
	j.ToolFollowup = toolF.Valid && toolF.Int64 == 1
	j.ExecutedRuntime = nullString(execRt)
	j.ExecutedEntry = nullString(execEntry)
	j.Interactive = interF.Valid && interF.Int64 == 1
	j.QueuedAt = nullFloat64(queued)
	j.StartedAt = nullFloat64(started)
	j.FinishedAt = nullFloat64(finished)
	j.Error = nullString(errcol)
	if payload.Valid {
		j.Payload = json.RawMessage(payload.String)
	}
	if result.Valid {
		j.Result = json.RawMessage(result.String)
	}
	return j, nil
}

// rowScanner is the subset of *sql.Row used by scan.
type rowScanner interface {
	Scan(dest ...any) error
}

func nullFloat64(f sql.NullFloat64) float64 {
	if !f.Valid {
		return 0
	}
	return f.Float64
}

func nullString(s sql.NullString) string {
	if !s.Valid {
		return ""
	}
	return s.String
}

// retainFinishedRows is the finished-state retention cap: the newest N
// terminal rows (done/error/cancelled) keep their durable receipt and
// result; older terminal rows are pruned. It is the reference's
// DEFAULT_QUEUE_STATE_RETAIN_FINISHED (queue/_persistence.py:34 —
// `keep = max(100, retain_finished or 1000)`), pinned at its default 1000.
const retainFinishedRows = 1000

// pruneTerminalRetention applies the reference's finished-state lifecycle
// (queue/_persistence.py keep-trim + queue/_retention.py
// delete_terminal_payload) to the terminal rows:
//
//   - the REQUEST PAYLOAD of every terminal row is dropped — the payload is
//     dispatch-time work and a terminal row never dispatches. The big bytes
//     (vision base64 image bodies) must not accumulate on dead rows: this is
//     the unbounded growth that OOMed the host (the rows cache below pins
//     one full-table snapshot in RAM);
//   - terminal rows older than the newest retainFinishedRows are deleted
//     (row and result age out together — the reference's finished-state
//     retention).
//
// Active (queued/running/prepared) rows are never touched, and the delete
// keeps every row tied with the cutoff timestamp (a completion burst within
// one clock second can never evict the row it just wrote). It is a safety
// net as well as a policy: rows that went terminal before this retention
// existed are healed on the next pass (which also runs at Open).
func (s *store) pruneTerminalRetention(keep int) error {
	if keep < 1 {
		keep = retainFinishedRows
	}
	cutoff := keep - 1
	// A prune that changes no row is a no-op for the caches: the payload-nulling
	// already happened (the terminal write nulls its own payload), the deletion
	// stayed under the cap, and the ledgers age out with nothing new to drop.
	// Such a pass must not move the revisions — a write that changed nothing the
	// caches hold leaves them standing (A4b, K6, the cas's own rule): a steady
	// terminal write at the cap would otherwise throw away the rows cache, the
	// queued scan cache and the residency/chain/estimator memos (they key on the
	// revisions) for a prune that touched 0 rows.
	changed := 0
	err := busyRetry(func() error {
		res, err := s.db.Exec(`UPDATE jobs SET payload=NULL WHERE payload IS NOT NULL
			AND status IN ('done','error','cancelled')`)
		if err != nil {
			return err
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			changed += int(n)
		}
		res, err = s.db.Exec(`DELETE FROM jobs WHERE status IN ('done','error','cancelled')
			AND updated_at < (SELECT cutoff FROM (SELECT updated_at AS cutoff FROM jobs
				WHERE status IN ('done','error','cancelled')
				ORDER BY updated_at DESC LIMIT 1 OFFSET ?) AS t)`, cutoff)
		if err != nil {
			return err
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			changed += int(n)
		}
		// The telemetry ledger ages out with its jobs: a record whose job row
		// is gone is residency evidence older than every retained job (the
		// estimator reads newest-first), and an unbounded ledger was a
		// full-table read per inference (2026-11-02).
		res, err = s.db.Exec(`DELETE FROM job_telemetry WHERE job_id NOT IN (SELECT job_id FROM jobs)`)
		if err != nil {
			return err
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			changed += int(n)
		}
		// A render job's progress row goes with its job (QUEUE_PLAN C.2).
		res, err = s.db.Exec(`DELETE FROM job_progress WHERE job_id NOT IN (SELECT job_id FROM jobs)`)
		if err != nil {
			return err
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			changed += int(n)
		}
		return err
	})
	if err == nil && changed > 0 {
		s.rowsRev.Add(1)  // the job rows changed (payloads nulled, terminal rows pruned)
		s.telemRev.Add(1) // the telemetry ledger was pruned with the jobs
	}
	return err
}

// findByID returns the row for a job id, and whether it exists.
func (s *store) findByID(jobID string) (Job, bool, error) {
	s.fullRowReads.Add(1)
	row := s.db.QueryRow(`SELECT `+storeColumns+` FROM jobs WHERE job_id=?`, jobID)
	j, err := s.scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, err
	}
	return j, true, nil
}

// findLightByID is findByID without the blobs: the row through scanColumns
// (payload/error/result stay nil — a light row must never be read as if its
// blobs were data). The cas transition re-read uses it: the transition is
// the caller's OWN write, so the caller already holds the facts it just
// wrote (the offer's payload, the completion's result) or answers the
// receipt from the light fields (status, priority, the source identity the
// breaker keys on); a receipt that needs a blob takes the full read (Get).
func (s *store) findLightByID(jobID string) (Job, bool, error) {
	row := s.db.QueryRow(`SELECT `+scanColumns+` FROM jobs WHERE job_id=?`, jobID)
	j, err := s.scanLight(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, err
	}
	return j, true, nil
}

// listAll returns every row, oldest queued first (FULL rows including the
// blobs — recovery and receipt surfaces only; the hot scanning paths use
// listScan).
func (s *store) listAll() ([]Job, error) {
	rows, err := s.db.Query(`SELECT ` + storeColumns + ` FROM jobs ORDER BY queued_ts ASC, rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// listScan returns every row's SCAN projection (scanColumns — the blobs are
// absent, never empty-minted: a scan row's Payload/Error/Result stay nil and
// nobody may read them as data). Oldest queued first.
func (s *store) listScan() ([]Job, error) {
	return s.listLight(`SELECT ` + scanColumns + ` FROM jobs ORDER BY queued_ts ASC, rowid ASC`)
}

// listQueued is the dispatch-side scan: the QUEUED rows only, in admission
// order, through the jobs_status index. Every ranking, demand and gate pass
// filtered listScan down to status == queued in Go — on a table that keeps its
// terminal rows (933 done rows on 2026-11-02) that was a full-table read per
// pass per lane, dozens a second, and the mg3-control CPU burn (1.4 cores)
// that starved the stream reader behind the live-delta flood.
func (s *store) listQueued() ([]Job, error) {
	rows, _, err := s.listQueuedAt()
	return rows, err
}

// listQueuedAt is listQueued with the jobs revision its rows are at least as
// new as: the revision read before the rows were. A memo built from the rows
// is stamped with that revision. Stamped with a later read of the revision,
// a memo built from rows a write had already outdated passed for current
// until the next write (2026-12-01).
func (s *store) listQueuedAt() ([]Job, uint64, error) {
	g := s.rowsRev.Load()
	s.mu.Lock()
	if s.queuedOK && s.queuedGen == g {
		rows := append([]Job(nil), s.queuedRows...)
		s.mu.Unlock()
		return rows, g, nil
	}
	s.mu.Unlock()
	rows, err := s.listLight(`SELECT ` + scanColumns + ` FROM jobs WHERE status = 'queued' ORDER BY queued_ts ASC, rowid ASC`)
	if err != nil {
		return nil, 0, err
	}
	s.mu.Lock()
	s.queuedGen, s.queuedRows, s.queuedOK = g, rows, true
	s.mu.Unlock()
	return append([]Job(nil), rows...), g, nil
}

func (s *store) listLight(query string, args ...any) ([]Job, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := s.scanLight(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// scanLight reads one scanColumns row (the shared fact mapping of `scan`
// minus the blob columns — one owner for the mapping, never a divergent copy).
func (s *store) scanLight(row rowScanner) (Job, error) {
	var (
		j        Job
		queued   sql.NullFloat64
		started  sql.NullFloat64
		finished sql.NullFloat64
		status   string
		// session_id/job_class/subject/persona/capability are nullable
		// columns (see `scan`'s note) and scan into NullString.
		subject    sql.NullString
		persona    sql.NullString
		capability sql.NullString
		session    sql.NullString
		cls        sql.NullString
		native     sql.NullString
		repo       sql.NullString
		named      sql.NullString
		toolF      sql.NullInt64
		execRt     sql.NullString
		execEntry  sql.NullString
		interF     sql.NullInt64
		rs         renderScan
		fs         fitScan
	)
	dest := []any{&j.Seq, &j.JobID, &subject, &persona, &capability, &j.Priority,
		&status, &queued, &started, &finished, &session, &cls,
		&native, &repo, &named, &toolF, &execRt, &execEntry}
	// scanColumns names the interactive classification (schema v10) and the
	// fit facts (v11) before updated_at and no blob: the blob-less projection.
	dest = append(append(append(dest, rs.dest()...), &interF), fs.dest()...)
	dest = append(dest, &j.UpdatedAt)
	if err := row.Scan(dest...); err != nil {
		return Job{}, err
	}
	rs.apply(&j)
	fs.apply(&j)
	j.Subject = nullString(subject)
	j.Persona = nullString(persona)
	j.Capability = nullString(capability)
	j.Status = Status(status)
	j.SessionID = nullString(session)
	j.JobClass = nullString(cls)
	j.NativeSession = nullString(native)
	j.Repository = nullString(repo)
	j.NamedModel = nullString(named)
	j.ToolFollowup = toolF.Valid && toolF.Int64 == 1
	j.ExecutedRuntime = nullString(execRt)
	j.ExecutedEntry = nullString(execEntry)
	j.Interactive = interF.Valid && interF.Int64 == 1
	j.QueuedAt = nullFloat64(queued)
	j.StartedAt = nullFloat64(started)
	j.FinishedAt = nullFloat64(finished)
	return j, nil
}

// countHoldable returns the number of LLM rows the queue holds (queued +
// prepared). Running (in-flight) rows are excluded: they are live work, so
// they reserve headroom and never count against the capacity cap (queue
// Capacity bullet). Render rows have their executor's own capacity
// (countRenderLive, QUEUE_PLAN C.1) and never count here.
// countHoldableAtOrAbove is the capacity count: the LLM rows the queue holds at
// priority prio or stronger (numerically lower or equal). Weaker rows never
// count against a stronger admission.
func (s *store) countHoldableAtOrAbove(prio int) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status IN ('queued','prepared') AND kind <> 'render'
		AND priority <= ?`, prio).Scan(&n)
	return n, err
}

// insert inserts a fresh job row. It is the single path for new identities.
// listAllCached is listAll behind the generation cache: a write invalidates
// (gen bumps), a stable generation serves one scan however many estimator
// windows ask. A cached snapshot is identical to a fresh read taken when no
// write interleaved — the estimator is a view, not a decision path.
func (s *store) listAllCached() ([]Job, error) {
	g := s.rowsRev.Load()
	s.mu.Lock()
	if s.cacheOK && s.cacheGen == g {
		rows := s.cacheRows
		s.mu.Unlock()
		return rows, nil
	}
	s.mu.Unlock()
	rows, err := s.listScan()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cacheGen, s.cacheRows, s.cacheOK = g, rows, true
	s.mu.Unlock()
	return rows, nil
}

func (s *store) insert(j Job, now float64) error {
	render, err := renderArgs(j)
	if err != nil {
		return err
	}
	args := []any{j.JobID, nullStringArg(j.Subject), nullStringArg(j.Persona), nullStringArg(j.Capability),
		j.Priority, j.Status, realOrZero(j.QueuedAt), realOrZero(j.StartedAt),
		realOrZero(j.FinishedAt), nullStringArg(j.SessionID), nullStringArg(j.JobClass),
		nullStringArg(j.NativeSession), nullStringArg(j.Repository), nullStringArg(j.NamedModel),
		boolZero(j.ToolFollowup), nullStringArg(j.ExecutedRuntime), nullStringArg(j.ExecutedEntry)}
	// The interactive classification (schema v10) is NOT NULL DEFAULT 0, so
	// every insert names it explicitly (0 for batch — the R2 fail-safe):
	// after the render columns, before the blobs, matching the table.
	args = append(append(args, render...), boolZero(j.Interactive))
	// The fit facts (schema v11): 0 = unknown, stored NULL.
	args = append(append(args, fitArgs(j)...), rawOrZero(j.Payload), strOrZero(j.Error), rawOrZero(j.Result), now)
	err = busyRetry(func() error {
		_, err := s.db.Exec(`INSERT INTO jobs
	(job_id, subject, role, capability, priority, status, queued_ts, started_ts,
	 finished_ts, session_id, job_class,
	 native_session, repository, named_model, tool_followup, executed_runtime,
	 executed_entry, `+renderColumns+`, interactive, `+fitColumns+`, payload, error, result, updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, args...)
		return err
	})
	if err == nil {
		s.rowsRev.Add(1) // a job row changed: the rows cache must observe it
	}
	return err
}

// isBusyErr reports whether err is SQLite's busy/locked condition
// (`database is locked (5) (SQLITE_BUSY)`) — the canonical RETRYABLE store
// condition (2026-10-29 wiring-audit decision): contention between burst
// writers on one store file is transient, never a permanent rejection. The
// driver names the condition in the message; matching the name keeps the
// check driver-version-proof.
func isBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database is busy")
}

// busyRetry runs one store write with the bounded busy backoff: a busy/locked
// failure retries twice (25ms, 50ms) and then reports the failure — never an
// unbounded wait, never a silent loss. The connection pragma
// busy_timeout(10000) (Open — the old system's exact value) is the primary
// gate; this is the bounded belt above it.
func busyRetry(op func() error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = op(); err == nil || !isBusyErr(err) {
			return err
		}
		if attempt < 2 {
			time.Sleep(time.Duration(1<<attempt) * 25 * time.Millisecond)
		}
	}
	return err
}

// cas runs a conditional update whose rowcount proves the precondition, and
// re-reads the transitioned row. It returns the resulting Job and whether the
// transition happened (rowcount 1). A rowcount of 0 is changed=false with a
// nil error: the precondition did not hold, and the caller adopts the row as
// it stands (its verb answers ErrStateMismatch). An error is a store failure
// and nothing else — until 2026-12-01 the lost race came back as an error,
// which every caller's failure branch caught first: the terminal verbs
// answered no row, a late accept of a running row was logged as failed, boot
// recovery stopped at a row another transition had already taken. The revision is
// bumped ONLY when a row actually changed (A4b, K6): a failed transition
// changed nothing the caches hold, so the revision stays put and the caches
// are not thrown away for a no-op write.
//
// The re-read is LIGHT (findLightByID, the scanColumns row, no blobs): every
// caller uses only light fields of the returned row (status, the source
// identity the breaker keys on, the turn-end and entry-outcome anchors, the
// prepared receipt's job id / status / priority). A receipt whose caller reads
// a blob takes the full read (Get, INV-queue-1's one durable receipt); the
// terminal writers (the done/error/cancelled verbs) mirror the value their
// OWN transition just wrote into the light receipt (resultView and the
// INV-queue-20 contract read the result/error back off the returned row — the
// rowcount proved the write, so no second read of the blob). The blobs are
// the row's heaviest bytes (a megabyte-class request payload, 2 ms to read
// where a light row costs 0.04 ms) and the terminal writers' blobs are
// written by the very transition that just proved itself in the rowcount — a
// re-read of them is work nobody uses (W4). A row that vanished between the
// update and the re-read reports ErrNotFound exactly as the full re-read did
// (the only writer that deletes is the retention prune, and it touches
// terminal rows only after this same function already pruned them).
func (s *store) cas(jobID, query string, args ...any) (Job, bool, error) {
	// The injected transient write failure (the failCasOnce test seam, Reviewer
	// review 2026-12-11 blocker 2): the next cas write fails ONCE with
	// ErrInjectedStore so a test proves the caller treats a store error as
	// retryable. The flag clears BEFORE the error so a retry (or the next
	// reconcile) writes for real — never a permanently broken store.
	s.mu.Lock()
	// The targeted running-CAS seam fires ONLY on the attempt-scoped running
	// terminalize (FailRunning's query), never on an unrelated accept's markRunning
	// or a queued CAS. The generic failCasOnce fires on the next CAS of any shape.
	inject := s.failCasOnce
	if inject {
		s.failCasOnce = false
	}
	if s.failRunningCASOnce && strings.Contains(query, "status='running' AND executed_entry=?") {
		s.failRunningCASOnce = false
		inject = true
	}
	s.mu.Unlock()
	if inject {
		return Job{}, false, ErrInjectedStore
	}
	var res sql.Result
	err := busyRetry(func() error {
		var err error
		res, err = s.db.Exec(query, args...)
		return err
	})
	if err != nil {
		return Job{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Job{}, false, err
	}
	if n == 0 {
		return Job{}, false, nil
	}
	s.rowsRev.Add(1) // a row changed: the rows cache must re-read
	j, ok, err := s.findLightByID(jobID)
	if err != nil {
		return Job{}, false, err
	}
	if !ok {
		return Job{}, false, ErrNotFound
	}
	if j.Status.terminal() {
		// The reference runs its finished-state keep-trim at the terminal
		// write (queue/_persistence.py); a trim failure is loud but never
		// rewrites history — the terminal transition already stands and the
		// next pass (or the next open) retries.
		if err := s.pruneTerminalRetention(0); err != nil {
			log.Printf("queue store: terminal retention pass failed job=%s: %v", jobID, err)
		}
	}
	return j, true, nil
}

// nullStringArg returns nil for the empty string so the NULL column stays NULL.
func nullStringArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// boolZero encodes a boolean flag as 0/1. tool_followup is meaningful only on
// a completed row (INV-execution-11); on an uncompleted row 0 and NULL read
// the same (no continuation expectation), so a plain 0/1 is lossless here.
func boolZero(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// strOrZero encodes a string/json field as TEXT or NULL, and 0 for zero
// timestamps. A zero queued_ts is "missing" (age 0), so it round-trips as NULL.
func strOrZero(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// rawOrZero encodes a json.RawMessage payload as TEXT or NULL.
func rawOrZero(r json.RawMessage) any {
	if len(r) == 0 {
		return nil
	}
	return string(r)
}

func realOrZero(f float64) any {
	if f == 0 {
		return nil
	}
	return f
}
