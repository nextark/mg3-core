package gateway

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Boot recovery disposition (INV-queue-9): the INTENDED consumption path of
// Queue.Recover's re-derived running identities — the port of the old worker's
// startup recovery (runtime_plane/core/services/queue/_persistence.py
// mark_unfinished_lost + worker_core/_common.py _recover_lost_jobs_once):
// unfinished rows are re-adopted or terminalized with a NAMED reason, never
// deleted, never laundered into done ("This owner, not a client parsing prose,
// names the interruption").
//
// The clear rule is the original's ("no longer running in the coder" + positive
// release — gateway/idempotent_async.py coder_stream_released): a running row
// is terminalized only on POSITIVE proof its execution attempt cannot still be
// served, and NEVER while the execution plane may still own it (INV-gateway-8
// rule 5: a dead stream alone does not release ownership; a live generation's
// result still lands through the stream paths):
//
//   - execution_lost_result: the generation's execution ownership is
//     POSITIVELY RELEASED (the peer's job.quiescent naming THIS job, or the
//     drained plane's release-all, landed — StreamListener.quiesce) while no
//     terminal result ever landed. The run is over and
//     its completion was lost at the stream boundary.
//   - worker_restarted (the original's own name and reason): the job started
//     before the OLDEST live mg3-execution process, so the actor that accepted
//     it — and its in-memory receipt-retry state — died with a previous
//     execution-plane process. No result can ever land for it.
//
// Everything else is RE-ADOPTED (kept running). Unknown evidence NEVER clears
// (fail-safe on the clear side): an unknown execution epoch keeps every row a
// positive release does not already close.

// BootRecoveryEvidence carries the host facts the disposition cannot read from
// its own stores.
type BootRecoveryEvidence struct {
	// ExecEpochStart is the start time of the oldest LIVE mg3-execution
	// process: a job that started before it cannot be served by any live
	// execution-plane process. Consulted only when ExecEpochKnown.
	ExecEpochStart time.Time
	// ExecEpochKnown reports the epoch could be measured. When false the
	// restart rule never fires (nothing is cleared without proof).
	ExecEpochKnown bool
}

// BootRecoveryReport is one boot recovery pass: what was re-derived and how
// each re-derived running identity was dispositioned (evidence, not a claim).
type BootRecoveryReport struct {
	// Readopted are the running identities kept (they may still be executing).
	Readopted []string
	// LostResult are the identities terminalized with execution_lost_result.
	LostResult []string
	// LostRestart are the identities terminalized with worker_restarted.
	LostRestart []string
	// PreparedExpired counts the prepared rows CAS-expired by Recover
	// (prepared_expired), PreparedKept the un-expired prepared rows left for
	// their caller's release, Deduped the prepared rows de-duplicated against
	// the live heap.
	PreparedExpired int
	PreparedKept    int
	Deduped         int
}

// Summary renders the report as one evidence line.
func (r BootRecoveryReport) Summary() string {
	return fmt.Sprintf("boot_recovery rederived=%d readopted=%d lost_result=%d lost_restart=%d prepared_expired=%d prepared_kept=%d deduped=%d",
		len(r.Readopted)+len(r.LostResult)+len(r.LostRestart),
		len(r.Readopted), len(r.LostResult), len(r.LostRestart),
		r.PreparedExpired, r.PreparedKept, r.Deduped)
}

// LostCodes returns the named terminal reason per dispositioned identity (the
// evidence map for the boot log).
func (r BootRecoveryReport) LostCodes() map[string]string {
	out := make(map[string]string, len(r.LostResult)+len(r.LostRestart))
	for _, id := range r.LostResult {
		out[id] = bootLostResultCode
	}
	for _, id := range r.LostRestart {
		out[id] = bootRestartCode
	}
	return out
}

// Named terminal reasons for the two lost classes (INV-queue-9's strict
// recovery naming; the queue's Fail writes `code:message` to the error column
// and the row is retained — never deleted).
const (
	bootLostResultCode = "execution_lost_result"
	bootLostResultMsg  = "execution released the generation and no terminal result landed"
	bootRestartCode    = "worker_restarted"
	bootRestartMsg     = "worker restarted before job completed; in-memory queue is not replayed"
)

// BootRecover runs the INV-queue-9 recovery and dispositions the re-derived
// running identities (see the file doc). Recover's own strict work runs first:
// corrupt rows fail loud (the boot fails with the named error — never a silent
// skip) and prepared rows past the prepared-lease window CAS-expire to
// `prepared_expired` (INV-queue-2, never deleted).
func (s *StreamListener) BootRecover(ev BootRecoveryEvidence) (BootRecoveryReport, error) {
	res, err := s.q.Recover()
	if err != nil {
		return BootRecoveryReport{}, err
	}
	rep := BootRecoveryReport{
		PreparedExpired: len(res.Expired),
		PreparedKept:    len(res.Prepared),
		Deduped:         len(res.Skipped),
	}
	now := float64(s.clk.Now().Unix())
	// D5 reconcile gate (Packet 2): before the entries reopen to dispatch,
	// recreate the continuation claims of their durable terminal rows whose
	// grace is still open (the recorded deadline — ReconcileClaims' rule).
	// The boot's dispositions below terminalize interrupted rows; the
	// recreation reads the DURABLE rows, so it runs first — a row terminalized
	// here by this pass is terminal either way and its claim (if any) is
	// recreated with the row's own recorded terminal time.
	s.reconcileClaimsEntries(now)
	for _, j := range res.Running {
		if j.IsRender() {
			// A render row runs on its executor, never on mg3-execution
			// (QUEUE_PLAN C.5): the render lane rebuilds it (RenderLane.Rebuild).
			continue
		}
		switch {
		case s.positivelyReleased(j.JobID):
			s.terminalizeInterrupted(j.JobID, bootLostResultCode, bootLostResultMsg, now)
			rep.LostResult = append(rep.LostResult, j.JobID)
		case ev.ExecEpochKnown && startedBefore(j, ev.ExecEpochStart):
			// The serving execution-plane process is gone: its actor and its
			// receipt-retry state died with it, so no terminal can ever land.
			s.terminalizeInterrupted(j.JobID, bootRestartCode, bootRestartMsg, now)
			rep.LostRestart = append(rep.LostRestart, j.JobID)
		default:
			rep.Readopted = append(rep.Readopted, j.JobID)
		}
	}
	return rep, nil
}

// startedBefore reports whether the running row was accepted before the
// execution-plane process that started at epoch (sub-second exact: no live
// process can accept a job before it started, and whole-second truncation
// kept a row an exiting process accepted in the same second as its
// successor's start).
func startedBefore(j queue.Job, epoch time.Time) bool {
	return j.StartedAt < float64(epoch.UnixNano())/1e9
}

// reconcileClaimsEntries is the D5 reconcile gate (Packet 2): before an
// entry's marks reopen to dispatch — the boot recovery and every execution
// stream handshake — the queue recreates the continuation claims of that
// entry's durable terminal rows whose grace is still open, with the RECORDED
// deadline (finished_ts + grace — never now + grace; Queue.ReconcileClaims
// owns the rule, idempotent: a replay never extends a gap and a conversation
// whose claim was consumed is not recreated). The entry is not offerable
// until the recreation returns: a foreign job offered before the gate would
// read a free slot with the claim missing (the 04:40 window at the restart
// scale). Errors are logged, never fatal: a store read failure skips the
// recreation for that entry (the claims stay absent — the fail-safe side is
// the queue's own capacity decision, which counts zero claims, exactly the
// pre-claim behavior).
func (s *StreamListener) reconcileClaimsEntries(now float64) {
	if s.q == nil {
		return
	}
	for _, entry := range s.reconcileEntries() {
		if _, err := s.q.ReconcileClaims(entry, now); err != nil {
			log.Printf("claim_reconcile_skipped entry=%s: %v", entry, err)
			continue
		}
	}
}

// reconcileEntries is the entry set the reconcile gate walks: every chain
// entry the queue's own durable rows name (executed_entry — the entries the
// dispatch actually ran) plus every entry a queued row's chain can reach.
// The listener holds no registry of its own and Packet 2's queue-side surface
// is fixed, so the gate's coverage is the entries a durable row can name: a
// terminal row whose grace is still open can only sit on an entry its own
// row recorded. Errors read empty (the gate skips; the queue's capacity
// decision counts zero claims — the fail-safe side, the pre-claim behavior).
func (s *StreamListener) reconcileEntries() []string {
	rows, err := s.q.Receipts()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range rows {
		if r.ExecutedEntry != "" && !seen[r.ExecutedEntry] {
			seen[r.ExecutedEntry] = true
			out = append(out, r.ExecutedEntry)
		}
	}
	return out
}

// reconcileRunning re-applies the restart rule at every execution-stream
// handshake. Until 2026-11-24 it ran only at control boot, so an execution
// restart AFTER a control restart left the rows the new control had
// re-adopted "running" for good (21:12:41 control restart re-adopted three
// rows, 21:13:11 execution restart, two of them still running 100 min later;
// a cancel for them reached an execution process that never knew them and
// was dropped, CORE_REQUESTS 2026-11-23 and R8). Only the restart rule
// applies here: it is proof by process identity (the dead process's
// retransmit buffer died with it), while a positive release can race a
// result the same process retransmits after a plain stream break. The row
// fails through the stream's own path: entry freed, generation terminal.
func (s *StreamListener) reconcileRunning() {
	if s.execEpoch == nil {
		return
	}
	epoch, known := s.execEpoch()
	if !known {
		return
	}
	rows, err := s.q.LiveRows()
	if err != nil {
		log.Printf("stream_reconcile skipped: live rows: %v", err)
		return
	}
	for _, j := range rows {
		if j.Status != queue.StatusRunning || j.IsRender() || !startedBefore(j, epoch) {
			continue // a render row is its executor's, never execution's (QUEUE_PLAN C.5)
		}
		s.fail(j.JobID, bootRestartCode, bootRestartMsg)
		log.Printf("stream_reconcile terminalized job=%s code=%s started_at=%.3f exec_epoch=%.3f",
			j.JobID, bootRestartCode, j.StartedAt, float64(epoch.UnixNano())/1e9)
	}
}

// positivelyReleased reports whether the job's execution ownership was
// POSITIVELY released (every generation row bound to the job carries the
// release proof) while no terminal landed. Multiple generations bind one queue
// job through the resume successor (INV-gateway-8): the release must hold for
// all of them — a successor that re-claimed ownership (Released=false) means
// the job is not provably idle.
func (s *StreamListener) positivelyReleased(queueJobID string) bool {
	gens, err := s.gen.generationsFor(queueJobID)
	if err != nil || len(gens) == 0 {
		return false // no readable proof: never clear
	}
	for _, g := range gens {
		if !g.Released {
			return false
		}
	}
	return true
}

// reconcileSlotIdle is the L311 reconcile half (slotidle.go's sink trigger),
// made ATTEMPT-SCOPED by review 2026-12-11 blocker 2 (CORE_REQUESTS
// 2026-12-11 L322). An idle slot report names the ONE departed attempt
// (DepartedJobID) whose row it releases; the reconcile terminalizes ONLY that
// attempt's still-running row on that exact entry via Queue.FailRunning's scoped
// CAS — never the entry's whole current mark set. The old behavior walked every
// mark on any idle report and terminalized each with Queue.Fail (which accepts
// queued/running/prepared), so a report could terminalize a job a LATER accept
// had just started (the review's reproduced B-before-ack ordering: B ended in
// error/slot_idle_no_terminal instead of running).
//
// The three guards, in order (the ORDER is the contract — release blocker
// B2, operator 2026-12-12):
//
//   - incarnation (Epoch) FIRST: a report whose Epoch is set and differs from
//     the live peer's names another execution process; it never reconciles the
//     live one's rows, never records a snapshot and NEVER lifts lastSlotRev —
//     a rejected report must not poison the freshness watermark (the old order
//     updated the watermark before the epoch check, so an old-epoch report
//     with a high revision discarded the live peer's lower-revision report
//     forever). An empty epoch (a legacy actor or a plain hello) is inert.
//   - freshness (Revision): a report whose revision does not advance past the
//     entry's last-seen revision is stale or a duplicate delivery and never
//     re-reconciles. The actor's revision is monotonic per process; an actor
//     from before the addition reports 0 and every report reads fresh (legacy).
//     The watermark/snapshot are written ONLY for a passing report.
//   - departed attempt (DepartedJobID): an idle report that names the departed
//     attempt terminalizes EXACTLY that attempt's still-running row on the entry
//     (the scoped CAS). An idle report with NO departed attempt (a genuine
//     missing terminal — the actor went idle without naming a departure, or an
//     actor from before the addition) terminalizes only the entry's STILL-RUNNING
//     rows through the SAME scoped CAS: a queued or prepared row (a later accept
//     whose running CAS has not landed, the review's B-before-ack ordering) is
//     NEVER terminalized, because the CAS is `status='running' AND
//     executed_entry=?`. That is the review's guard: never use age or an
//     entry-only empty snapshot as permission to fail the current set — the
//     permission is a STILL-RUNNING row on the entry, proven by the scoped CAS.
//
// The mark and generation ownership retire ONLY after the durable terminalize
// succeeds (terminalizeScopedInterrupted); a transient store error keeps the mark
// for a retryable reconcile (the next report re-reads it), never a silent loss.
// The trigger is the report itself (not a periodic sweep); the
// boot/reconnect reconcileRunning stays untouched.
func (s *StreamListener) reconcileSlotIdle(st wire.SlotState) {
	// (1) incarnation FIRST: a report of another execution process is never
	// fresh, never recorded, never reconciles — and never lifts lastSlotRev (a
	// rejected report must not poison the freshness watermark — release
	// blocker B2, operator 2026-12-12: the old order wrote the watermark
	// BEFORE the epoch check, so an old-epoch report with a high revision
	// discarded the live peer's lower-revision report forever). Empty epoch
	// either side = inert (legacy).
	s.slotIdleMu.Lock()
	if st.Epoch != "" && s.peerEpoch != "" && st.Epoch != s.peerEpoch {
		s.slotIdleMu.Unlock()
		log.Printf("slot_idle_reconcile_skipped entry=%s reason=stale_incarnation report_epoch=%s peer_epoch=%s",
			st.Entry, st.Epoch, s.peerEpoch)
		return
	}
	// (2) freshness (same-incarnation or legacy): read the watermark, decide
	// fresh, and update the watermark/snapshot ONLY for a passing report.
	last := s.lastSlotRev[st.Entry]
	fresh := st.Revision == 0 || st.Revision > last
	if fresh {
		s.lastSlot[st.Entry] = st
		if st.Revision > last {
			s.lastSlotRev[st.Entry] = st.Revision
		}
	}
	s.slotIdleMu.Unlock()
	if !fresh {
		return // a stale/duplicate delivery within the same incarnation: never re-reconcile
	}
	msg := fmt.Sprintf(slotIdleMsg, st.Entry)
	if st.DepartedJobID != "" {
		// (c) a named departure: terminalize exactly that attempt's row.
		if s.terminalizeScopedInterrupted(st.DepartedJobID, st.Entry, slotIdleCode, msg, st.At) {
			log.Printf("slot_idle_reconcile entry=%s job=%s code=%s at=%.3f",
				st.Entry, st.DepartedJobID, slotIdleCode, st.At)
		}
		return
	}
	// (d) no named departure: the genuine missing-terminal case. Terminalize only
	// the entry's STILL-RUNNING rows through the scoped CAS — a queued/prepared
	// row (a later accept) is never touched (the CAS is running-only).
	for _, m := range s.reconciledMarks(st.Entry) {
		if s.terminalizeScopedInterrupted(m.jobID, st.Entry, slotIdleCode, msg, st.At) {
			log.Printf("slot_idle_reconcile entry=%s job=%s code=%s at=%.3f",
				st.Entry, m.jobID, slotIdleCode, st.At)
		}
	}
}

// terminalizeScopedInterrupted writes the named terminal error ONLY for the
// departed attempt's still-running row on exactly `entry` (Queue.FailRunning's
// scoped CAS — review 2026-12-11 blocker 2). It returns whether the row
// landed, and retires the matching busy mark + generation ownership ONLY on
// durable success: a transient store error keeps the mark for a retryable
// reconcile (the next report re-reads it), never a silent loss. A row that is
// not running-on-that-entry (a later accept, queued, prepared, terminal, or
// running elsewhere) is left untouched (ErrStateMismatch — nothing to retire).
func (s *StreamListener) terminalizeScopedInterrupted(jobID, entry, code, msg string, now float64) bool {
	if _, err := s.q.FailRunning(jobID, entry, code, msg); err != nil {
		if errors.Is(err, queue.ErrStateMismatch) {
			// Not a still-running row on this entry: nothing to retire (a later
			// accept's row, a queued/prepared row, or an already-terminal row is
			// left untouched — exactly-once).
			return false
		}
		// A transient store error: keep the mark for a retryable reconcile.
		log.Printf("slot_idle_reconcile_retry entry=%s job=%s code=%s: %v",
			entry, jobID, code, err)
		return false
	}
	// Durable success: retire the mark and the generation ownership.
	s.clearBusyFor(jobID)
	if gens, err := s.gen.generationsFor(jobID); err == nil {
		for _, g := range gens {
			_ = s.gen.markTerminal(g.GenID, now)
		}
	}
	// The test seam's deterministic terminal observation (nil in production)
	// fires on the durable terminalize's COMPLETION (row terminal + mark and
	// generation retired): it observes a fully-reconciled attempt, never a
	// half-retired one.
	s.slotIdleSinkMu.Lock()
	sink := s.slotIdleTerminalSink
	s.slotIdleSinkMu.Unlock()
	if sink != nil {
		sink(jobID, entry)
	}
	return true
}

// terminalizeInterrupted writes the named terminal error for one interrupted
// identity and marks its generations terminal (the same bounds as the
// stream's own fail path: the row is retained, the generation replays no
// phantom result, and the resume surface answers generation_terminal instead
// of re-attaching a dead run).
func (s *StreamListener) terminalizeInterrupted(jobID, code, msg string, now float64) {
	if _, err := s.q.Fail(jobID, code, msg); err != nil {
		return // ErrStateMismatch: a terminal already landed — exactly-once
	}
	if gens, err := s.gen.generationsFor(jobID); err == nil {
		for _, g := range gens {
			_ = s.gen.markTerminal(g.GenID, now)
		}
	}
}
