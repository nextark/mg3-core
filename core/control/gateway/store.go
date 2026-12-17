package gateway

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"

	_ "modernc.org/sqlite"
)

// Durable generation state (INV-gateway-8).
//
// The queue store is the single-writer SQLite home for JOB state (INV-queue-1):
// exactly one durable receipt per (subject, idempotency_uid) identity. The
// gateway owns a separate, equally durable and schema-versioned SQLite table
// for the STREAMING generation state, because a generation is not a job:
//
//   - a generation binds a contract-scoped id (what the client sees) to the
//     queue's durable job id (the receipt the queue owns);
//   - a generation carries its published prefix (already-emitted SSE bytes),
//     its durable owner identity, whether execution ownership is released
//     (the Quiescent/Result release signal), and the completed result for
//     replay;
//   - the restart re-attach derives a deterministic successor id from the
//     interrupted generation WITHOUT minting a second queue job (INV-gateway-8).
//
// The gateway owns this table; it does not import the queue's store internals.
// It is schema-versioned (PRAGMA user_version, bumped atomically with the
// schema, REWRITE §3.2): a live table that predates the code cannot be reused
// with the wrong shape.

// errGenerationNotFound is returned when a generation id has no durable row.
var errGenerationNotFound = errors.New("generation not found")

// Generation is one durable generation row (INV-gateway-8).
type Generation struct {
	// GenID is the contract-scoped generation id (the client-facing job id).
	GenID string `json:"gen_id"`
	// QueueJobID is the queue's durable job id this generation binds.
	QueueJobID string `json:"queue_job_id"`
	// Persona is the request's persona selector (display only).
	Persona string `json:"persona"`
	// UID is the idempotency uid (empty for the non-idempotent path). It is
	// the durable identity key (operator ruling 2026-10-28: uid alone).
	UID string `json:"uid,omitempty"`
	// State is the generation lifecycle: admitted | interrupted | reattached | done.
	State string `json:"state"`
	// Owner is the durable generation identity that currently holds it (empty
	// once released).
	Owner string `json:"owner,omitempty"`
	// Released reports execution ownership is released (Quiescent/Result proof).
	Released bool `json:"released"`
	// PublishedPrefix is the already-emitted SSE text (prefix preserved).
	PublishedPrefix string `json:"published_prefix,omitempty"`
	// SuccessorID is the deterministic successor id (restart re-attach).
	SuccessorID string `json:"successor_id,omitempty"`
	// Result is the completed result JSON (for replay). Empty until terminal.
	Result string `json:"result,omitempty"`
	// Terminal marks a terminal (done/error/cancelled) generation.
	Terminal bool `json:"terminal"`
	// CreatedTS / UpdatedTS are fractional Unix seconds.
	CreatedTS float64 `json:"created_ts"`
	UpdatedTS float64 `json:"updated_ts"`
}

// store is the gateway's durable generation layer.
type store struct {
	db   *sql.DB
	path string

	// launchAttempts is the in-memory per-generation launch-budget attempt
	// counter (CORE_REQUESTS 2026-12-12, INV-queue-30): the bounded per-job
	// launch re-queue count the gateway's launchBudget reads. It is the
	// gateway's own bookkeeping (the gen store owns the generation lifecycle),
	// never a durable column — a restarted control loses the count and the job
	// re-queues from zero (bounded, never a livelock: the entry breaker still
	// counts every expiry and demotes a broken entry, and the bounded retry
	// always expires). It is reset on markTerminal.
	launchMu       sync.Mutex
	launchAttempts map[string]int
}

const genColumns = `gen_id, queue_job_id, persona, uid,
		state, owner, released, published_prefix, successor_id,
		result, terminal, created_ts, updated_ts`

// genDDL is the fresh-store shape (schema v2): the subject/role/family/
// payload_digest columns of schema v1 died with authentication and the
// scoped-idempotent family path (operator ruling 2026-10-28) and are dropped
// by the v1->v2 migration below.
const genDDL = `CREATE TABLE generations (
	gen_id        TEXT PRIMARY KEY,
	queue_job_id  TEXT NOT NULL,
	persona     TEXT,
	uid         TEXT,
	state       TEXT NOT NULL,
	owner       TEXT,
	released    INTEGER NOT NULL,
	published_prefix TEXT,
	successor_id TEXT,
	result      TEXT,
	terminal    INTEGER NOT NULL,
	created_ts  REAL NOT NULL,
	updated_ts  REAL NOT NULL
)`

// genSchemaVersion is the current generation-store schema revision.
const genSchemaVersion = 2

// openGenStore opens (or connects to) the gateway generation store at path and
// migrates it to the current schema.
func openGenStore(path string) (*store, error) {
	if path == "" {
		path = "/var/lib/mg3/generations.sqlite3"
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, fmt.Errorf("gen store: open: %w", err)
	}
	s := &store{db: db, path: path, launchAttempts: map[string]int{}}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// attemptsFor reads the generation's launch-budget attempt count (the bounded
// per-job launch re-queue count, CORE_REQUESTS 2026-12-12). Absent reads 0.
func (s *store) attemptsFor(genID string) int {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	return s.launchAttempts[genID]
}

// noteAttempt increments the generation's launch-budget attempt count by one
// (one re-queue). The gateway's launchBudget calls it once per re-queue.
func (s *store) noteAttempt(genID string) {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	s.launchAttempts[genID]++
}

// resetAttempts clears the generation's launch-budget attempt count (called on
// markTerminal — the bounded retry has ended, the count is spent).
func (s *store) resetAttempts(genID string) {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	delete(s.launchAttempts, genID)
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) migrate() error {
	for {
		var v int
		if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
			return fmt.Errorf("gen store: schema: %w", err)
		}
		switch v {
		case 0:
			// Fresh: create the current-shape table and stamp the version.
			if _, err := s.db.Exec(genDDL); err != nil {
				return fmt.Errorf("gen store: create: %w", err)
			}
			if _, err := s.db.Exec(`PRAGMA user_version=2`); err != nil {
				return fmt.Errorf("gen store: version: %w", err)
			}
		case 1:
			// v1 -> v2: drop the subject/role/family/payload_digest columns
			// (operator ruling 2026-10-28: no authentication, no scoped
			// family identities — the rows keep working, no scope checks).
			for _, col := range []string{"subject", "role", "family", "payload_digest"} {
				if _, err := s.db.Exec(`ALTER TABLE generations DROP COLUMN ` + col); err != nil {
					return fmt.Errorf("gen store: drop %s: %w", col, err)
				}
			}
			if _, err := s.db.Exec(`PRAGMA user_version=2`); err != nil {
				return fmt.Errorf("gen store: version: %w", err)
			}
		case genSchemaVersion:
			return nil
		default:
			// Any other value is rejected loudly, so a live table that predates
			// the code cannot be silently reused with the wrong shape
			// (REWRITE §3.2).
			return fmt.Errorf("gen store: unsupported schema version %d", v)
		}
	}
}

func (s *store) scan(row rowScanner) (Generation, error) {
	var g Generation
	var (
		uid       sql.NullString
		released  sql.NullInt64
		terminal  sql.NullInt64
		created   sql.NullFloat64
		updated   sql.NullFloat64
		prefix    sql.NullString
		result    sql.NullString
		owner     sql.NullString
		persona   sql.NullString
		successor sql.NullString
	)
	if err := row.Scan(&g.GenID, &g.QueueJobID, &persona,
		&uid, &g.State, &owner, &released, &prefix, &successor,
		&result, &terminal, &created, &updated); err != nil {
		return Generation{}, err
	}
	g.UID = nullString(uid)
	g.Persona = nullString(persona)
	g.Owner = nullString(owner)
	g.SuccessorID = nullString(successor)
	g.PublishedPrefix = nullString(prefix)
	if result.Valid {
		g.Result = result.String
	}
	g.Released = released.Int64 != 0
	g.Terminal = terminal.Int64 != 0
	g.CreatedTS = nullFloat64(created)
	g.UpdatedTS = nullFloat64(updated)
	return g, nil
}

type rowScanner interface{ Scan(dest ...any) error }

func nullString(s sql.NullString) string {
	if !s.Valid {
		return ""
	}
	return s.String
}

func nullFloat64(f sql.NullFloat64) float64 {
	if !f.Valid {
		return 0
	}
	return f.Float64
}

// get returns the generation row for genID, and whether it exists.
func (s *store) get(genID string) (Generation, bool, error) {
	row := s.db.QueryRow(`SELECT `+genColumns+` FROM generations WHERE gen_id=?`, genID)
	g, err := s.scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Generation{}, false, nil
	}
	if err != nil {
		return Generation{}, false, err
	}
	return g, true, nil
}

// upsert inserts or updates a generation row.
func (s *store) upsert(g Generation, now float64) error {
	_, err := s.db.Exec(`INSERT INTO generations
		(gen_id, queue_job_id, persona, uid,
			state, owner, released, published_prefix, successor_id,
			result, terminal, created_ts, updated_ts)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(gen_id) DO UPDATE SET
			queue_job_id=excluded.queue_job_id,
			persona=excluded.persona,
			uid=excluded.uid,
			state=excluded.state,
			owner=excluded.owner,
			released=excluded.released,
			published_prefix=excluded.published_prefix,
			successor_id=excluded.successor_id,
			result=excluded.result,
			terminal=excluded.terminal,
			updated_ts=excluded.updated_ts`,
		g.GenID, g.QueueJobID, nullStringArg(g.Persona), nullStringArg(g.UID),
		g.State, nullStringArg(g.Owner),
		boolToInt(g.Released), nullStringArg(g.PublishedPrefix), nullStringArg(g.SuccessorID),
		rawOrZeroString(g.Result), boolToInt(g.Terminal), now, now)
	return err
}

// ownerOf returns the current owner of a generation (empty when none).
func (s *store) ownerOf(genID string) (string, bool, error) {
	g, ok, err := s.get(genID)
	if err != nil || !ok {
		return "", ok, err
	}
	return g.Owner, true, nil
}

// genForQueueJob returns the generation id bound to a queue job id, and whether
// one exists. The reverse of resolveQueueJob: the control-side stream listener
// maps a dispatched job back to its generation so it can clear ownership.
func (s *store) genForQueueJob(queueJobID string) (string, bool, error) {
	row := s.db.QueryRow(`SELECT gen_id FROM generations WHERE queue_job_id=?`, queueJobID)
	var genID string
	if err := row.Scan(&genID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return genID, true, nil
}

// generationsFor returns every generation row bound to a queue job id (the
// resume successor binds the SAME queue job as its predecessor, so this is a
// set, not a single row). It is the boot-recovery evidence read (RecoverBoot):
// absent rows and read failures read as "no proof", never as release.
func (s *store) generationsFor(queueJobID string) ([]Generation, error) {
	rows, err := s.db.Query(`SELECT `+genColumns+` FROM generations WHERE queue_job_id=? ORDER BY created_ts, gen_id`, queueJobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Generation
	for rows.Next() {
		g, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// markReleased sets a generation's released flag (INV-gateway-8: execution
// ownership is released by the job.quiescent/Result proof). It never mints or
// deletes a row: a missing id is a no-op.
func (s *store) markReleased(genID string, now float64) error {
	_, err := s.db.Exec(`UPDATE generations SET released=1, updated_ts=? WHERE gen_id=?`, now, genID)
	return err
}

// setResult records the completed result for a generation and marks it terminal
// (INV-gateway-8: the completed answer is stored, already-emitted, for replay).
// A missing id is a no-op; it never mints a row.
// markInterrupted records the lost-work interruption (INV-gateway-8): the
// caller's stream disconnected (the ESC law's cancel) and the generation's
// work may resume under its deterministic successor id. It is the durable
// reason the RETRY reads after a restart — a deliberate cancel never marks
// interrupted and therefore never resumes (the original's
// coder_stream_interrupted semantics, idempotent_async.py:346-351).
func (s *store) markInterrupted(genID, successorID string, now float64) error {
	_, err := s.db.Exec(`UPDATE generations SET state='interrupted', successor_id=?,
		released=1, updated_ts=? WHERE gen_id=?`, successorID, now, genID)
	return err
}

func (s *store) setResult(genID, result string, now float64) error {
	_, err := s.db.Exec(`UPDATE generations SET result=?, terminal=1, updated_ts=? WHERE gen_id=?`, result, now, genID)
	if err == nil {
		s.trimFinished(retainFinishedGenerations)
	}
	return err
}

// markTerminal marks a generation terminal (used by the quiescent/result release
// path and on a terminal error) without changing its result. A missing id is a
// no-op. It also clears the generation's launch-budget attempt count (the
// bounded retry has ended, CORE_REQUESTS 2026-12-12).
func (s *store) markTerminal(genID string, now float64) error {
	_, err := s.db.Exec(`UPDATE generations SET terminal=1, updated_ts=? WHERE gen_id=?`, now, genID)
	if err == nil {
		s.resetAttempts(genID)
		s.trimFinished(retainFinishedGenerations)
	}
	return err
}

// retainFinishedGenerations is the generation store's finished-state
// retention — the same lifecycle as the queue's finished rows (the queue
// package's retainFinishedRows, the reference's
// DEFAULT_QUEUE_STATE_RETAIN_FINISHED). A terminal generation keeps its
// replay result until it ages out of the newest window; older rows are
// deleted so the retained completion bodies cannot accumulate.
const retainFinishedGenerations = 1000

// trimFinished deletes terminal generations older than the newest keep by
// updated_ts (boundary ties kept — a burst within one clock second can never
// evict the row just written). Active (non-terminal) generations are never
// touched. Failures are logged by the caller surface only through the
// returned write's error path; here a trim failure is reported and the
// terminal write stands (the next write retries).
func (s *store) trimFinished(keep int) {
	if keep < 1 {
		keep = retainFinishedGenerations
	}
	_, err := s.db.Exec(`DELETE FROM generations WHERE terminal=1
		AND updated_ts < (SELECT cutoff FROM (SELECT updated_ts AS cutoff FROM generations
			WHERE terminal=1 ORDER BY updated_ts DESC LIMIT 1 OFFSET ?) AS t)`, keep-1)
	if err != nil {
		log.Printf("generation store: finished retention pass failed: %v", err)
	}
}

// rawOrZeroString encodes a string as TEXT or NULL.
func rawOrZeroString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
