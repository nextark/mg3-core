package queue

import (
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Accept-then-fail entry demotion (INV-queue-25).
//
// The chain walk (INV-queue-15) advances at OFFER time only: an entry that is
// busy or refuses is skipped, one that accepts runs the job. An entry whose
// backend accepts and then dies inside every run never answers busy while it
// is idle, so every next job walked onto it again (2026-11-24, the card-1 OOM
// window: a trial backend was OOM-killed and never reloaded; 13 jobs were each
// accepted and then failed `run_failed` three minutes later, the entry was
// never demoted, and no fallback was ever tried).
//
// The breaker keys on (chain entry, runtime): the entry that ACCEPTED the job
// (the row's executed_entry, written at the accept) and the runtime the walk
// reads for the job there (runtimeOn). A card serves more than one runtime;
// one dead backend must not demote the card's other runtimes.
//
// What counts is decided from the typed terminal code alone, never from the
// message:
//
//   - `run_failed` (wire.CodeRunFailed) on a job an entry accepted counts: it
//     is the transient class of INV-execution-15 — backend readiness, a
//     bounded launch failure, transport, a non-hard error answer, an in-band
//     stream error. The backend failed under the job.
//   - a done terminal (a usable completion — the gateway turns a non-answer
//     into result_invalid first) on the key resets the streak and clears a
//     demotion: the backend served.
//   - everything else leaves the key untouched: a cancel (the caller's), a
//     `context_length_exceeded` refusal or a `dispatch_payload_too_large`
//     envelope (the job's own), `result_invalid` (an answer that is not one —
//     job or backend, undecidable), the job's wall-clock bound (the job's own
//     budget), `worker_restarted` / `execution_lost_result` (our own
//     restart's recovery), and any failure of a job no entry accepted.
//
// A key whose consecutive run_failed streak reaches
// queue.entry_breaker_consecutive is DEMOTED: the walk reads it not eligible
// for jobs of that runtime, like a busy entry, so the job takes its next chain
// entry or, with none left, stays queued (never failed, never a correctness
// hold; it keeps its place, age and due rank). The demotion ends at the
// first done terminal on the key or when queue.entry_breaker_hold_seconds
// lapse (strictly positive: it always ends). A lapse is half-open: the streak
// stays one short of the threshold, so one probe that fails again demotes the
// key for another hold and one that serves clears it. The state is in-memory
// (a queue restart clears it). Owner: core/control/queue.

// entryKey is one (chain entry, runtime) the breaker counts. The values are
// opaque identities, compared never interpreted (INV-config-5).
type entryKey struct {
	entry   string
	runtime string
}

// EntryBreakerNotice is the typed evidence of one demotion: exactly one line
// per demotion (a half-open probe that fails again demotes and logs again).
type EntryBreakerNotice struct {
	Entry       string
	Runtime     string
	RunFailed   int
	HoldSeconds int
}

// Line renders the greppable evidence line:
// `entry_breaker demoted entry=card-GPU-… runtime=nanbeige-exl3-card-1 consecutive_run_failed=3 release=served_or_after_s=300`.
func (n EntryBreakerNotice) Line() string {
	return fmt.Sprintf("entry_breaker demoted entry=%s runtime=%s consecutive_%s=%d release=served_or_after_s=%d",
		n.Entry, n.Runtime, wire.CodeRunFailed, n.RunFailed, n.HoldSeconds)
}

// entryBreakerPolicy is the breaker's config seam (INV-config-6 readers):
// *config.Registry implements it.
type entryBreakerPolicy interface {
	// EntryBreakerConsecutive is queue.entry_breaker_consecutive.
	EntryBreakerConsecutive() int
	// EntryBreakerHoldSeconds is queue.entry_breaker_hold_seconds.
	EntryBreakerHoldSeconds() int
}

// burstCollapseWindow is the measurement fact of the terminal storm (CORE-
// REQUESTS 2026-12-06 L140): one backend interruption manifests as N
// concurrent `run_failed` terminals seconds apart (the 2026-12-06 Model-B
// restart: three live generations died, three terminals landed the same
// second, and the breaker demoted the card THREE times for ONE restart), so
// one restart = one count. The window is not a tunable (the row asks for the
// semantics, and a config knob is not requested): it is the terminal storm's
// shape, measured. A terminal strictly inside the window of the key's
// counted interruption is ABORBED into it when the key is ALREADY DEMOTED
// (recordRunFailed's absorb gate): the interruption is already counted and
// standing, the remaining storm terminals reconfirm it without moving the
// streak — the key's streak reads the threshold, never 3× — and no notice
// fires. The window never silences a failure on a key whose demotion has not
// landed: the consecutive-run contract (three accept-then-fail runs demote,
// INV-queue-25) and the row's own class (c) — three SEPARATED independent
// failures still trip — both need every terminal counted until the key falls.
const burstCollapseWindow = 60 * time.Second

// entryBreaker is the in-memory per-key streak and demotion state. It is safe
// for concurrent use; a nil *entryBreaker counts nothing and demotes nothing.
type entryBreaker struct {
	limit int
	hold  time.Duration

	mu      sync.Mutex
	streaks map[entryKey]int
	demoted map[entryKey]time.Time
	// lastInterruption is the key's last COUNTED run_failed terminal (the burst-collapse window's anchor): a
	// terminal inside burstCollapseWindow of it is absorbed into the
	// in-progress interruption instead of counting. recordServed clears it
	// with the streak (a served terminal starts the count over).
	lastInterruption map[entryKey]time.Time
	// lastIncident is the key's last COUNTED incident identity (the queue-fixes
	// design note): the execution owner's interruption ID (the arbiter
	// stop-grant ID, carried on the terminal as wire.Err.IncidentID). A
	// terminal whose incident id EQUALS the key's last counted id is ABORBED
	// regardless of when it lands — no 60 s window, no demotion gate: the id
	// IS the proof it is the same event (one arbiter-stop killing N jobs is
	// ONE count, at any spacing). A terminal with a NEW id, or no id, counts
	// normally: the unknown-cause class keeps per-attempt counting plus the
	// existing 60 s post-demotion absorb (the timestamp fallback stands for
	// the class the review says to retain per-attempt). recordServed clears
	// it with the streak (a served terminal starts the count over).
	lastIncident map[entryKey]string
}

// newEntryBreaker builds the breaker from the validated registry values
// (INV-config-11: out-of-range values never reach here — the load fails
// naming the field).
func newEntryBreaker(policy entryBreakerPolicy) *entryBreaker {
	return &entryBreaker{
		limit:            policy.EntryBreakerConsecutive(),
		hold:             time.Duration(policy.EntryBreakerHoldSeconds()) * time.Second,
		streaks:          map[entryKey]int{},
		demoted:          map[entryKey]time.Time{},
		lastInterruption: map[entryKey]time.Time{},
		lastIncident:     map[entryKey]string{},
	}
}

// recordRunFailed counts one accept-then-fail run on the key and reports the
// notice when this failure demotes it. One backend interruption counts ONCE
// two ways (the queue-fixes design note (L140 + L337)):
//
//   - IDENTIFIED (incidentID != ""): a terminal whose incident id equals the
//     key's last COUNTED id is ABORBED regardless of when it lands (no 60 s
//     window, no demotion gate — the id IS the proof it is the same event);
//     a new id counts and becomes the key's last counted incident. One
//     arbiter-stop killing N jobs is ONE count at any spacing.
//   - UNKNOWN (incidentID == ""): the CURRENT behavior stands unchanged —
//     per-attempt count; once the key's demotion stands, every terminal
//     strictly inside the key's burstCollapseWindow (60 s) is ABORBED into
//     the in-progress interruption.
//
// A terminal on a key whose demotion has NOT landed always counts (no absorb
// without an identity match): the consecutive-run contract (three
// accept-then-fail runs demote) and the row's class (c) — three SEPARATED
// independent failures still trip — both need every terminal counted until
// the key falls.
func (b *entryBreaker) recordRunFailed(k entryKey, now time.Time, incidentID string) (EntryBreakerNotice, bool) {
	if b == nil {
		return EntryBreakerNotice{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if incidentID != "" {
		// The identity absorb: the id IS the proof it is the same event —
		// timestamp-independent, demotion-gate-independent.
		if last, ok := b.lastIncident[k]; ok && last == incidentID {
			return EntryBreakerNotice{}, false
		}
		b.lastIncident[k] = incidentID
	} else if last, ok := b.lastInterruption[k]; ok {
		if elapsed := now.Sub(last); elapsed > 0 && elapsed < burstCollapseWindow {
			if _, demoted := b.demoted[k]; demoted {
				// Absorbed: the interruption is already counted and its
				// demotion stands; the storm's remaining terminals
				// reconfirm it without moving the streak.
				return EntryBreakerNotice{}, false
			}
		}
	}
	b.lastInterruption[k] = now
	b.streaks[k]++
	n := b.streaks[k]
	if n < b.limit {
		return EntryBreakerNotice{}, false
	}
	if _, already := b.demoted[k]; already {
		return EntryBreakerNotice{}, false
	}
	b.demoted[k] = now
	return EntryBreakerNotice{Entry: k.entry, Runtime: k.runtime, RunFailed: n,
		HoldSeconds: int(b.hold / time.Second)}, true
}

// recordServed resets the key on a done terminal and reports whether it
// cleared a demotion. The burst-collapse anchor clears with the streak (the
// row: "served terminal resets").
func (b *entryBreaker) recordServed(k entryKey) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.streaks, k)
	delete(b.lastInterruption, k)
	delete(b.lastIncident, k)
	_, was := b.demoted[k]
	delete(b.demoted, k)
	return was
}

// isDemoted reports whether the walk skips the key now. A demotion past its
// hold lapses here (half-open: the streak stays one short of the threshold)
// and reports lapsed so the caller logs it once.
func (b *entryBreaker) isDemoted(k entryKey, now time.Time) (demoted, lapsed bool) {
	if b == nil {
		return false, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	at, ok := b.demoted[k]
	if !ok {
		return false, false
	}
	if now.Sub(at) < b.hold {
		return true, false
	}
	delete(b.demoted, k)
	b.streaks[k] = b.limit - 1
	return false, true
}

// entryKeyOf is the key of job j on entry: the walk's own runtime read, so
// the key a terminal counts on is the key the walk skips.
func (o *priorityOrderer) entryKeyOf(j Job, entry string) entryKey {
	k := entryKey{entry: entry}
	if o.runtimeOn != nil {
		k.runtime = o.runtimeOn(j, entry)
	}
	return k
}

// entryDemoted is the walk's read: whether job j may not take entry because
// the (entry, runtime) is demoted.
func (o *priorityOrderer) entryDemoted(j Job, entry string) bool {
	k := o.entryKeyOf(j, entry)
	demoted, lapsed := o.entries.isDemoted(k, o.clock.Now())
	if lapsed {
		log.Printf("entry_breaker half_open entry=%s runtime=%s event=hold_lapsed", k.entry, k.runtime)
	}
	return demoted
}

// chainAllDemoted reports whether every entry of job j's chain the caller's
// eligibility test would let it take is demoted for j's runtime (the walk's
// demotion gate, INV-queue-25, read outside the walk closure). It is the
// row's read of "the only entries the job could take are demoted" (CORE-
// REQUESTS 2026-12-06 L140): the walk skips the demoted entry inside its
// closure, so the gate's `why` never knows about the demotion and the row's
// hold read empty — this names it. An empty chain reads false (nothing is
// demoted on it; the job's hold is its own).
func (o *priorityOrderer) chainAllDemoted(j Job, eligible func(j Job, entry string) bool) bool {
	if eligible == nil {
		return false
	}
	entries := o.chainsFor(j)
	if len(entries) == 0 {
		return false
	}
	// A demotion must be POSITIVELY observed: a chain that is entirely busy
	// (no entry the job could take) is behind work, not demoted — the
	// vacuous "every eligible entry is demoted" reading named the 2026-12-12
	// rows contract's plain-busy case entry_breaker_held.
	sawDemoted := false
	for _, e := range entries {
		if !eligible(j, e) {
			continue // busy or otherwise unavailable: not a demotion
		}
		if !o.entryDemoted(j, e) {
			return false // a free, non-demoted entry: the job may take it
		}
		sawDemoted = true
	}
	return sawDemoted
}

// breakerHoldDetail names the demotion's substance beside the hold reason:
// the demoted entry, the runtime the walk reads for the job there, and the
// demotion's release condition (the notice's own vocabulary: a served
// terminal or the hold lapse). The first demoted eligible entry names it —
// chain order, the walk's own order.
func (o *priorityOrderer) breakerHoldDetail(j Job) string {
	for _, e := range o.chainsFor(j) {
		if o.entryDemoted(j, e) {
			k := o.entryKeyOf(j, e)
			return fmt.Sprintf("entry=%s runtime=%s release=served_or_lapse", k.entry, k.runtime)
		}
	}
	return "release=served_or_lapse"
}

// noteEntryOutcome feeds one successful terminal write to the breaker: code
// is the error terminal's typed code, "" for a done terminal; incidentID is
// the terminal's interruption identity (wire.Err.IncidentID — the execution
// owner's stop-grant ID, the queue-fixes design note), "" for an unknown-
// cause terminal. Only a row an entry accepted (executed_entry) is counted.
func (q *Queue) noteEntryOutcome(j Job, code, incidentID string) {
	if j.ExecutedEntry == "" {
		return
	}
	k := q.order.entryKeyOf(j, j.ExecutedEntry)
	switch code {
	case "":
		if q.order.entries.recordServed(k) {
			log.Printf("entry_breaker cleared entry=%s runtime=%s event=served job=%s", k.entry, k.runtime, j.JobID)
			q.notifyWakes()
		}
	case wire.CodeRunFailed, wire.CodeLaunchBudgetExceeded:
		// INV-queue-25: every launch expiry — requeued or terminal — counts on
		// the entry that launched it, so a genuinely
		// broken entry is still demoted. The mid-run death (run_failed) and the
		// launch-phase expiry (launch_budget_exceeded) are the two transient
		// codes the breaker counts; both name the (entry, runtime) that accepted.
		// An IDENTIFIED incident (the execution owner's stop-grant ID) is
		// absorbed by identity, timestamp-independent; an unknown-cause terminal
		// keeps per-attempt counting plus the 60 s post-demotion absorb.
		if notice, demoted := q.order.entries.recordRunFailed(k, q.clock.Now(), incidentID); demoted {
			log.Print(notice.Line())
		}
	}
}
