package queue

import (
	"database/sql"

	"github.com/nextark/mg3-core/core/wire"
)

// Generation telemetry store (INV-execution-13, D20 §3.1): the job_telemetry
// table (store schema v5) holds exactly one row per accepted generation,
// keyed by job_id, and is the authoritative rate source for the E2 estimator
// (INV-queue-16) and the queue_admin display. The D15 job.result event carries
// the record; this file is its single writer and the two named readers.
//
// Single writer discipline: CompleteResult — the queue's job.result handler —
// is the ONLY path that writes job_telemetry (recordTelemetry is unexported and
// reachable only through it). The insert is keyed by job_id with INSERT OR
// IGNORE, so the actor's at-least-once receipt delivery (the boundary retries a
// published result until it lands) records EXACTLY one row per generation.
//
// Unknown record: a completion whose job.result carried no timings (or no
// usable measurement) is accepted and recorded as the unknown record — one row
// with every measurement column NULL (never a fabricated zero) and
// kv_class_at_start='unknown'. The row still counts the generation.

// TelemetryRetentionPerGroup is the bounded rolling retention of telemetry rows
// per (model, card) group: a write keeps only the newest rows of its group and
// prunes the rest. This is STORAGE policy, not a token or behavior cap: it
// bounds the table while keeping an order of magnitude more samples than the
// estimator's and display's consumption windows (D20 §2 averages its last 50
// generations), so pruning can never trim a live estimation window. At ~200
// bytes a row a full group is ~100 KB; a deployment with a handful of
// model+card combinations stays in the low megabytes no matter how long it
// runs. Rows are kept newest-first by insertion (rowid), which is the arrival
// order of the job.result events.
const TelemetryRetentionPerGroup = 512

// TelemetryRecord is one stored generation record (INV-execution-13).
type TelemetryRecord struct {
	// JobID is the generation's job identity (the row's primary key).
	JobID string
	// Timings is the captured record. Nil is the UNKNOWN record: the
	// generation's job.result carried no timings, so the row's measurement
	// columns are NULL (never zeros) and its kv class is the explicit
	// "unknown". A non-nil record carries the wire fields as captured; a
	// numeric zero there is either a measured zero or a field the backend did
	// not report (the wire record has no per-field unknown), so rate consumers
	// should skip zero durations/rates.
	Timings *wire.Timings
	// Kind is the generation's job kind (KindLLM, KindRender; schema v8).
	// A render record carries no token figures: its Timings hold the model
	// (the render runtime), the card, the load time (switch_ms), started and
	// finished, and Steps/Rate/RateUnit its sampling figures (QUEUE_PLAN C.5).
	Kind     string
	Steps    int64
	Rate     float64
	RateUnit string
}

// telemetryColumns is the column order the telemetry SELECTs and scans rely on.
// Keep it and scanTelemetry in lock-step.
const telemetryColumns = `job_id, prompt_tokens, cached_tokens, generated_tokens,
	ttft_ms, prefill_ms, decode_ms, decode_tps, prefill_tps, switch_ms,
	kv_class_at_start, model, card, started_at, finished_at, kind, steps, rate, rate_unit`

// CompleteResult is the queue's D15 job.result handler (INV-execution-13): it
// completes the job and records exactly one telemetry row for the accepted
// generation — the single writer of job_telemetry. The typed terminal status
// is honored here (INV-queue-20): a result carrying `status:"cancelled"` lands
// as the cancelled terminal, never `done`. The event is validated at this
// boundary first (a MALFORMED timings record is a wire error and writes
// nothing, the same discipline as the INV-execution-11 malformed-signal
// rejection); a MISSING timings record is accepted and stored as the unknown
// record.
//
// Ordering: the telemetry row is written BEFORE the done row, so a write
// failure leaves the result undelivered and the execution side's boundary
// retry re-delivers both (the insert is idempotent by job_id). A result whose
// job the queue does not hold is not an accepted generation: it records
// nothing and reports ErrNotFound. A result that loses the done-row race to an
// earlier terminal (e.g. a cancel) still records its row — the generation ran
// and its numbers are real observations — and a re-delivery for an
// already-terminal job records nothing new and reports ErrStateMismatch (the
// queue's adopt signal, CompleteWith's contract).
func (q *Queue) CompleteResult(ev wire.Result) (*Job, error) {
	if err := ev.Validate(); err != nil {
		return nil, err
	}
	if _, ok, err := q.store.findByID(ev.JobID); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotFound
	}
	if err := q.store.recordTelemetry(ev.JobID, ev.Timings); err != nil {
		return nil, err
	}
	// INV-queue-20: the typed terminal status is honored at the handler — a
	// cancelled result lands as the `cancelled` terminal (never `done`) with
	// the exactly-once terminal semantics. An absent status is the ordinary
	// completion (wire.ResultStatusDone).
	var j *Job
	var err error
	if ev.Status == wire.ResultStatusCancelled {
		j, err = q.cancelWithResult(ev.JobID, ev.Payload, ev.ToolFollowup, ev.ExecutedRuntime, ev.ExecutedEntry)
	} else {
		j, err = q.completeWith(ev.JobID, ev.Payload, ev.ToolFollowup, ev.ExecutedRuntime, ev.ExecutedEntry)
	}
	if err == nil && q.order.p1 != nil {
		traceP1Result(j, ev.Timings)
	}
	return j, err
}

// RecentTelemetry is the ONE named reader for the E2 estimator (INV-queue-16):
// the stored generations of one (model, card) group, newest first. The group is
// bounded by TelemetryRetentionPerGroup (the rolling retention), so the result
// is the estimator's whole observable history for that pair. "model" and "card"
// are the opaque recorded identities (compared, never interpreted —
// INV-config-5); pass "" for the group whose rows record no identity (the
// unknown record, and a remote slot's absent card).
func (q *Queue) RecentTelemetry(model, card string) ([]TelemetryRecord, error) {
	return q.store.recentTelemetry(model, card)
}

// TelemetryForJob is the display reader (queue_admin): the stored record of one
// generation, looked up by job id. ok is false when the generation has no
// stored record (it never carried a job.result through this queue).
func (q *Queue) TelemetryForJob(jobID string) (TelemetryRecord, bool, error) {
	return q.store.telemetryForJob(jobID)
}

// RecentGenerations is the display reader (queue_rows): the newest n measured
// generations across every (model, card) group, newest first. The unknown
// record carries no measurement and is not a generation to show.
func (q *Queue) RecentGenerations(n int) ([]TelemetryRecord, error) {
	return q.store.recentGenerations(n)
}

// recordTelemetry is the ONLY writer of job_telemetry (see CompleteResult). One
// row per generation: INSERT OR IGNORE on the job_id primary key makes the
// at-least-once result delivery exactly-once on disk. Every write also enforces
// the bounded rolling retention of its (model, card) group
// (TelemetryRetentionPerGroup).
func (s *store) recordTelemetry(jobID string, t *wire.Timings) error {
	args := []any{jobID}
	var groupModel, groupCard any
	if t == nil {
		// The unknown record: kv_class_at_start is the explicit "unknown" and
		// every measurement column is NULL (never a fabricated zero).
		args = append(args, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			"unknown", nil, nil, nil, nil, KindLLM, 0, 0, "")
	} else {
		// An empty identity (a remote slot's card) stores NULL, like the jobs
		// table's string columns, so "no identity" is one group.
		groupModel, groupCard = nullStringArg(t.Model), nullStringArg(t.Card)
		args = append(args,
			t.PromptTokens, t.CachedTokens, t.GeneratedTokens,
			t.TTFTMs, t.PrefillMs, t.DecodeMs, t.DecodeTPS, t.PrefillTPS,
			t.SwitchMs, t.KVClassAtStart, groupModel, groupCard, t.StartedAt, t.FinishedAt,
			KindLLM, 0, 0, "")
	}
	return s.insertTelemetry(args, groupModel, groupCard)
}

// insertTelemetry writes one telemetry row (args in telemetryColumns order)
// and enforces its (model, card) group's rolling retention.
func (s *store) insertTelemetry(args []any, groupModel, groupCard any) error {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO job_telemetry (`+telemetryColumns+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, args...); err != nil {
		return newConfigError("telemetry", "record generation: "+err.Error())
	}
	s.telemRev.Add(1) // the ledger changed: its own revision-keyed cache re-reads; the job rows did not change, so the rows revision stays put
	// Bounded rolling retention for the row's (model, card) group.
	if _, err := s.db.Exec(`DELETE FROM job_telemetry
		WHERE (model IS ? AND card IS ?)
		  AND rowid NOT IN (SELECT rowid FROM job_telemetry
		                    WHERE model IS ? AND card IS ?
		                    ORDER BY rowid DESC LIMIT ?)`,
		groupModel, groupCard, groupModel, groupCard, TelemetryRetentionPerGroup); err != nil {
		return newConfigError("telemetry", "retention prune: "+err.Error())
	}
	return nil
}

// telemetryForJob returns one stored generation record (the display reader).
func (s *store) telemetryForJob(jobID string) (TelemetryRecord, bool, error) {
	row := s.db.QueryRow(`SELECT `+telemetryColumns+` FROM job_telemetry WHERE job_id=?`, jobID)
	rec, err := scanTelemetry(row)
	if err == sql.ErrNoRows {
		return TelemetryRecord{}, false, nil
	}
	if err != nil {
		return TelemetryRecord{}, false, err
	}
	return rec, true, nil
}

// recentTelemetry returns one (model, card) group's stored generations, newest
// first (the E2 estimator's one named reader). An empty identity selects the
// group whose rows record no identity (NULL columns — including the unknown
// record).
func (s *store) recentTelemetry(model, card string) ([]TelemetryRecord, error) {
	rows, err := s.db.Query(`SELECT `+telemetryColumns+` FROM job_telemetry
		WHERE model IS ? AND card IS ? ORDER BY rowid DESC`,
		nullStringArg(model), nullStringArg(card))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelemetryRecord
	for rows.Next() {
		rec, err := scanTelemetry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *store) recentGenerations(n int) ([]TelemetryRecord, error) {
	rows, err := s.db.Query(`SELECT `+telemetryColumns+` FROM job_telemetry
		WHERE prompt_tokens IS NOT NULL OR kind = 'render' ORDER BY rowid DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelemetryRecord
	for rows.Next() {
		rec, err := scanTelemetry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// scanTelemetry maps one row to a TelemetryRecord. The writer persists two
// shapes only: a full record (every column set) or the unknown record (only
// job_id and kv_class_at_start='unknown'); a NULL prompt_tokens is the
// discriminator and scans as the unknown record (Timings nil).
func scanTelemetry(row rowScanner) (TelemetryRecord, error) {
	var (
		rec       TelemetryRecord
		prompt    sql.NullInt64
		cached    sql.NullInt64
		generated sql.NullInt64
		ttft      sql.NullFloat64
		prefillMs sql.NullFloat64
		decodeMs  sql.NullFloat64
		decodeTPS sql.NullFloat64
		prefillPS sql.NullFloat64
		switchMs  sql.NullFloat64
		kvClass   string
		model     sql.NullString
		card      sql.NullString
		started   sql.NullFloat64
		finished  sql.NullFloat64
	)
	if err := row.Scan(&rec.JobID, &prompt, &cached, &generated,
		&ttft, &prefillMs, &decodeMs, &decodeTPS, &prefillPS, &switchMs,
		&kvClass, &model, &card, &started, &finished,
		&rec.Kind, &rec.Steps, &rec.Rate, &rec.RateUnit); err != nil {
		return TelemetryRecord{}, err
	}
	if rec.Kind == KindRender {
		// A render record: no token figures, never the unknown record.
		rec.Timings = &wire.Timings{SwitchMs: switchMs.Float64, KVClassAtStart: kvClass,
			Model: nullString(model), Card: nullString(card),
			StartedAt: started.Float64, FinishedAt: finished.Float64}
		return rec, nil
	}
	if !prompt.Valid {
		// The unknown record: no measurements were stored (NULL, never zeros).
		return rec, nil
	}
	rec.Timings = &wire.Timings{
		PromptTokens:    prompt.Int64,
		CachedTokens:    nullInt64(cached),
		GeneratedTokens: nullInt64(generated),
		TTFTMs:          ttft.Float64,
		PrefillMs:       prefillMs.Float64,
		DecodeMs:        decodeMs.Float64,
		DecodeTPS:       decodeTPS.Float64,
		PrefillTPS:      prefillPS.Float64,
		SwitchMs:        switchMs.Float64,
		KVClassAtStart:  kvClass,
		Model:           nullString(model),
		Card:            nullString(card),
		StartedAt:       started.Float64,
		FinishedAt:      finished.Float64,
	}
	return rec, nil
}

// nullInt64 maps a NULL integer column to 0 (only reached on a row the writer
// never writes; kept defensive and explicit).
func nullInt64(v sql.NullInt64) int64 {
	if !v.Valid {
		return 0
	}
	return v.Int64
}
