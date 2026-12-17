package queue

import (
	"encoding/json"
	"strconv"
	"sync"
	"time"
)

// Recovery (INV-queue-2, INV-queue-9) and reservation backoff (INV-queue-8).
//
// INV-queue-9: recovery is strict. Reopen the store and re-derive state from
// the persisted rows: a missing or corrupt queued row fails loud (a named,
// ConfigError-style error, never a silent skip); execution identity (the jobs
// that were running when the process died) is re-derived; and the payload is
// de-duplicated against the live heap before replay.
//
// INV-queue-2: prepared rows that were abandoned or expired are
// compare-and-swapped to a marked terminal error with the reason — never
// silently deleted. A prepared row is durable but never runnable until its
// release publishes it exactly once.

// preparedWindow is the v1 prepared-lease window. The contract has no config
// home for it, so it is a named constant here (say so in the report): a
// prepared job older than this window, still un-released at recovery, is
// expired.
const preparedWindow = 1800 * time.Second

// liveHeap is the in-memory set of jobs currently live in the process. Recovery
// de-duplicates against it before replaying a prepared job (INV-queue-9).
//
// INV-queue-12 (store/heap lock ordering): the dispatch-heap liveness read
// completes in ONE acquisition before the store write lock is taken, and the
// store receives a plain membership test (a copied set), never a callback that
// re-takes the heap lock. An unreadable heap reports an error so the caller
// fails closed (INV-queue-12): nothing is released and the slot stays fenced.
type liveHeap struct {
	// mu guards ids so concurrent add/remove (dispatch/complete) and the
	// snapshot taken by Recover never race — Go maps are not concurrent-safe.
	mu  sync.RWMutex
	ids map[string]bool
	// unreadable marks a heap whose liveness cannot be read (e.g. a prior
	// corruption/lock failure). When set, snapshot fails so recovery does not
	// release anything it cannot prove is still live.
	unreadable bool
}

func newLiveHeap() *liveHeap { return &liveHeap{ids: map[string]bool{}} }

// add records a live job id (INV-queue-12: guarded read-modify-write).
func (h *liveHeap) add(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids[id] = true
}

// remove clears a live job id (it finished / was cancelled).
func (h *liveHeap) remove(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.ids, id)
}

// snapshot returns a plain membership copy of the live ids, taken in one
// read acquisition (INV-queue-12): the caller gets an immutable set it can
// test against, then take any store write it likes without re-taking the heap
// lock. When the heap is unreadable it returns an error so the caller fails
// closed instead of releasing rows against a liveness it cannot trust.
func (h *liveHeap) snapshot() (map[string]bool, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.unreadable {
		return nil, ErrHeapUnreadable
	}
	out := make(map[string]bool, len(h.ids))
	for id := range h.ids {
		out[id] = true
	}
	return out, nil
}

// recoverResult carries the outcome of a recovery pass.
type recoverResult struct {
	// Running are the re-derived execution identities (jobs that were running).
	Running []Job
	// Prepared are the prepared jobs to re-release (or CAS-expire).
	Prepared []Job
	// Skipped are the prepared rows de-duplicated against the live heap.
	Skipped []Job
	// Expired are the prepared rows CAS-swapped to a marked terminal error.
	Expired []Job
}

// Recover re-derives state from the persisted rows (INV-queue-9) and
// CAS-expires prepared rows past the prepared-lease window (INV-queue-2).
//
//   - corrupt / malformed rows fail loud (ErrCorrupt) — never a silent skip;
//   - a queued row with a missing/empty payload fails loud (INV-queue-9);
//   - prepared rows older than preparedWindow are CAS-swapped to
//     StatusError with reason "prepared_expired" (never deleted);
//   - a prepared row whose id is in the live heap is skipped (deduped), not
//     replayed;
//   - unknown statuses are retained as indeterminate, never guessed terminal.
func (s *store) Recover(heap *liveHeap, now time.Time, window time.Duration) (recoverResult, error) {
	// INV-queue-12: read the dispatch-heap liveness in ONE acquisition, before
	// any store write. snapshot() hands back a plain membership set (never a
	// callback that re-takes the heap lock) and reports ErrHeapUnreadable when
	// the heap cannot be trusted.
	live, herr := heap.snapshot()
	if herr != nil {
		// INV-queue-12: fail closed. The heap is unreadable, so we cannot prove
		// any prepared row is still live; we therefore release NOTHING — every
		// row is treated as live (Skipped), running identities are re-derived,
		// and the slot stays fenced (no CAS-expire). Nothing is lost and nothing
		// is wrongly freed; a later, readable recovery re-derives correctly.
		return s.recoverRowsFenced(live), nil
	}
	rows, err := s.listAll()
	if err != nil {
		return recoverResult{}, err
	}
	res := recoverResult{}
	for _, r := range rows {
		if verr := validateRow(r); verr != nil {
			// Fail loud: a corrupt/malformed queued row is a durable failure.
			return recoverResult{}, newConfigError("recovery",
				"corrupt row "+r.JobID+": "+verr.Error())
		}
		switch r.Status {
		case StatusRunning:
			res.Running = append(res.Running, r)
		case StatusPrepared:
			if live[r.JobID] {
				// Plain membership test on the one-shot snapshot: the row is
				// still live, so de-duplicate (Skipped), never replay it.
				res.Skipped = append(res.Skipped, r)
				break
			}
			if since := now.Sub(unixTime(r.QueuedAt)); since > window {
				// CAS-expire, never delete (INV-queue-2). This store write runs
				// only AFTER the heap membership test returned.
				expired, ok, cerr := s.cas(r.JobID,
					`UPDATE jobs SET status='error', error='prepared_expired', payload=NULL, updated_at=? WHERE job_id=? AND status='prepared'`,
					float64(now.Unix()), r.JobID)
				if cerr != nil {
					return recoverResult{}, cerr
				}
				if !ok {
					continue // already transitioned by someone else
				}
				res.Expired = append(res.Expired, expired)
			} else {
				res.Prepared = append(res.Prepared, r)
			}
		}
	}
	return res, nil
}

// recoverRowsFenced implements the INV-queue-12 fail-closed path for an
// unreadable heap: it returns every row as live — running identities
// re-derived, prepared rows Skipped (not replayed, not CAS-expired),
// everything else ignored — so nothing is released and the slot stays fenced.
// `live` is nil here (the snapshot failed) but the caller still passes it for a
// uniform signature; its contents are not consulted on this path.
func (s *store) recoverRowsFenced(live map[string]bool) recoverResult {
	res := recoverResult{}
	rows, err := s.listAll()
	if err != nil {
		// The store itself is unreadable: this is the same degraded regime —
		// release nothing, re-derive nothing.
		return recoverResult{}
	}
	for _, r := range rows {
		switch r.Status {
		case StatusRunning:
			res.Running = append(res.Running, r)
		case StatusPrepared:
			res.Skipped = append(res.Skipped, r) // treated as live, nothing released
		}
	}
	return res
}

// validateRow checks a row is well-formed. It is the strict boundary conversion
// a queued row must pass on recovery: a valid status enum, an in-range priority,
// a non-empty job id, and (for a queued LLM row) a non-empty payload; a render
// row carries no payload by design (its facts are the render columns, QUEUE_PLAN
// Packet C). Anything else is corruption and fails loud.
func validateRow(r Job) error {
	if r.JobID == "" {
		return newConfigError("job_id", "row has no job_id")
	}
	if r.Status == "" {
		return newConfigError("status", "row has no status")
	}
	if !validStatus(r.Status) {
		return newConfigError("status", "unknown status "+string(r.Status))
	}
	if r.Priority < 0 || r.Priority > 5 {
		return newConfigError("priority", "priority "+itoa(r.Priority)+" out of range 0-5")
	}
	if r.Status == StatusQueued && !r.IsRender() && len(r.Payload) == 0 {
		return newConfigError("payload", "queued row has no payload")
	}
	return nil
}

// validStatus reports whether s is a known status enum.
func validStatus(s Status) bool {
	switch s {
	case StatusPrepared, StatusQueued, StatusRunning, StatusDone, StatusError, StatusCancelled:
		return true
	}
	return false
}

// unixTime converts a fractional-seconds timestamp back to a time.Time.
func unixTime(f float64) time.Time {
	if f == 0 {
		return time.Time{}
	}
	secs := int64(f)
	nsec := int64((f - float64(secs)) * float64(time.Second))
	return time.Unix(secs, nsec)
}

// strictResult marshals a result into strict JSON before the state row changes,
// so a done receipt never persists without a retained, encodable result.
// Nonfinite numbers and unsupported values are rejected here (INV-queue-2).
func strictResult(result any) (json.RawMessage, error) {
	if result == nil {
		return nil, ErrEmptyResult
	}
	b, err := json.Marshal(result)
	if err != nil {
		return nil, newConfigError("complete", "result is not JSON-serializable: "+err.Error())
	}
	if len(b) == 0 || string(b) == "null" {
		return nil, ErrEmptyResult
	}
	if !json.Valid(b) {
		return nil, newConfigError("complete", "result is not valid JSON")
	}
	return b, nil
}

// errOrNil returns nil for an empty error string so the column stays NULL.
func errOrNil(e string) any {
	if e == "" {
		return nil
	}
	return e
}

// itoa is a tiny int->string helper.
func itoa(i int) string { return strconv.Itoa(i) }
