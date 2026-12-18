package arbiter

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// Arbiter owns the exclusive, switchable lease on each physical card (INV-arbiter-1
// through INV-arbiter-12). It is the only component that may stop or start a
// resident model, decides who may touch which card right now from live owner
// identity (PID + start-ticks, never a heartbeat alone), cooperatively yields
// at job boundaries, enforces flip hysteresis with anchor inheritance, proves
// positive exact-card VRAM/drain before load, reaps dead holders with drain
// proof, and fences unknown authority.
//
// The Arbiter is NOT a service: it has no goroutine, no accept loop. It is a
// decision core driven by a caller-supplied clock (the control process's cycle)
// and injected liveness/vram/hostram views, so it is fully testable without a
// kernel or nvml.
type Arbiter struct {
	reg   *config.Registry
	cards []string

	// mu serializes the decision core's exported entry points (Acquire/
	// Renew/Release/RecordDemand/Claimable/LegacyLease/ReapSweep/...). The
	// core owns shared per-card state (flip trackers, residency, pending
	// restores, idle-since) and is driven CONCURRENTLY by the HTTP lease
	// surface and — since the G1 periodic sweep — the reaper goroutine
	// (2026-10-30: the sweep made the latent single-caller assumption
	// concurrent for real). One lock, held for one whole decision.
	mu sync.Mutex

	// livenessSource reads kernel identity for a PID (INV-arbiter-1). It is
	// stored so per-card checks share one source.
	liveness livenessSource

	// resident tracks each card's resident-runtime armed state — the flip's
	// gate (resident_flip.go): a resident arms only under the arbiter's own
	// grant family (grant-gated starts), so an unmanaged VRAM hog is never
	// "flipped", it is fenced.
	resident map[string]bool
	// residency reports whether a card has a managed runtime of its serve set
	// loaded (the runtime plane's D15 report feed) — the flip's _unit_active
	// gate. loadedRuntime names which one (model key), so the flip can stop a
	// swappable peer that no lease row names (PLAN.md F8).
	residency     func(card string) bool
	loadedRuntime func(card string) string

	// per-card flip trackers (INV-arbiter-5).
	flips map[string]*flipTracker

	// cardLocks is the operator card lock's standing state (cardlock.go): one
	// in-memory pin per card, set and cleared only by the operator route. It
	// is enforcement state, not a lease (no PID, no TTL, no job; never in
	// OpenLeases) and ends at a control restart (like the standing drain). All
	// reads and writes are under a.mu — no new lock.
	cardLocks map[string]*cardLock

	// stoppedUnits is the arbiter's OWN stop record (the stop-record design note,
	// stoprecord.go): per card, per unit the arbiter stopped, the grant
	// that drove it and the mint moment. The job-terminal seam (release.go
	// ReleaseJob) consults it: a finished job whose unit the arbiter STOPPED
	// releases at its terminal without D5's isDead guard (the stop ended the
	// lease's raison d'être); a finished job whose unit was NOT stopped keeps the
	// guard verbatim (the plain failed run's warm-park lease stands). Bounded
	// state: cleared at the unit's next grant on the card, expired at
	// stopRecordTTL. All reads and writes under a.mu.
	stoppedUnits map[string]map[string]stoppedUnitRecord

	// restartWindows is the arbiter's bounded restart record (restart.go): per
	// card, per unit a config-driven resident restart demand named, the window's
	// epoch and mint moment. The grant path's ONE gate reads it (grant.go — a
	// model-changing demand is refused restart_pending while a window stands; a
	// demand for the restarting unit's own model passes to the warm adopt). The
	// window is minted at the demand arrival and cleared at the correlated result,
	// the TTL or a positive peer-model report — NEVER at "unit inactive" (the
	// stoprecord law's own warning: a plain stop carries no demand and releases the
	// hold exactly as today). Bounded state, all reads and writes under a.mu.
	restartWindows map[string]map[string]restartWindow

	// extOutcome is the last logged decision per external requester on a
	// card (noteExternal): the decision log names every CHANGE of outcome,
	// never every poll. A claim's lapse forgets its requester's entry
	// (noteClaimLapsed), so the first poll of its next wait is a change.
	extOutcome map[string]string

	// managedOutcome is the last logged refusal per managed requester on a
	// card (managedlog.go): job, outcome and why. A grant ends the wait.
	managedOutcome map[string]string

	// yieldNoted is the last yield a renewal reported per lease (yieldlog.go):
	// the journal names every CHANGE of the yield, never every heartbeat. One
	// entry per lease that still has a row.
	yieldNoted map[string]string
	// fenceNoted is the last VRAM-probe fence logged per (event, card, owner)
	// (fencelog.go): a fenced reap or grant is named once per spell, never
	// once per poll. A real reading ends the spell.
	fenceNoted map[string]string
	// logf writes the lease-event trace; nil is the process log (tests capture
	// one arbiter's lines without touching the global logger).
	logf func(format string, args ...any)
	// holdEnded hears each end of a hold on a card (holdended.go, CO-9).
	holdEnded holdEndedHook

	// store persists exactly one lease row per owner (INV-arbiter-9).
	store *store

	// vram proves exact-card free VRAM before load (INV-arbiter-6). A nil
	// probe is treated as unproven (fenced) per INV-arbiter-6 — the
	// composition must pass its production probe explicitly.
	vram vramProbe

	// pendingRestore is the owed resident restore per card (restore.go) —
	// the original's recorded deferred restore (`_defer_restore`).
	pendingRestore map[string]string
	// restoreFreedAt is when each card's last debt-bearing holder left: the
	// owed restore waits the card's restore grace from it (restore.go).
	restoreFreedAt map[string]time.Time
	// heldEmptying names, per held card, the excluded requester (its claim id)
	// whose stop of that card's loaded runtime shipped (heldcards.go): nobody
	// else rides the card while that claim stands, as with a flip in flight.
	heldEmptying map[string]string

	// blockingProcs counts REAL GPU work processes on a card (the original's gpu_blocking_procs): non-exempt, non-backend
	// processes holding more than DRAIN_SLACK_MB. It is the activity truth for
	// EXTERNAL/unit-less holders (persona_a's gpuctl window holds) — "for persona_a
	// we don't use a grace period" (operator ruling 2026-10-31): a renewal is
	// not activity; only the GPU actually working is. nil = unobservable:
	// never reap blind (the original's fail-open).
	blockingProcs func(card string) (int, error)
	// coderTurn reports whether a job is a coder turn (coderturn.go).
	coderTurn func(jobID string) bool
	// excludedResidency reports the host-RAM-excluded runtime whose unit is not
	// positively stopped ("" = none, an error = unknown). A lease can end while
	// its unit still holds the RAM (hostlock.go).
	excludedResidency func() (string, error)

	// ownerLiveMemo caches each DISTINCT host owner's live-proof result (keyed
	// by owner id) for the current lock hold (A5/K1:
	// the queue's claims on a card all have one owner, so reading that owner's
	// row and process once per hold — not once per standing claim — is the
	// same answer). It is touched only under a.mu (the display read path) and
	// cleared at every take of the lock, so a holder that dies between holds
	// is re-proven fresh. An error is remembered like an answer: an unreadable
	// owner stays not-live for the hold.
	ownerLiveMemo map[string]bool

	// ownerRowMemo caches each DISTINCT claim owner's LEASE-ROW read for the
	// current lock hold : the store holds one
	// row per owner (INV-arbiter-9), so the row — the row-read half of A5's
	// "read that owner's row and process once" — is the same pure fact for
	// every one of that owner's standing claims. It is touched only under
	// a.mu (the display read path, beside ownerLiveMemo) and cleared at the
	// take of a.mu alongside it; an error is remembered like an answer (an
	// unreadable owner stays unknown for the hold).
	ownerRowMemo map[string]ownerRowState

	// hostMemo is the DECISION path's one-answer-per-hold record for the host
	// probes : inside one lock hold the arbiter
	// never changes the host (it only decides; a stop runs in its own
	// goroutine after the lock is released, evict), so a host fact has one
	// answer per hold, and asking twice can only produce two different
	// pictures of the same moment. Every decision-path probe (the residency
	// probe, the external-runtime up probe, the per-card eviction probe, the
	// GPU-work probe, the VRAM probe, the RAM ledger's readers) is asked at
	// most ONCE per key (the card or unit where the probe takes one) per
	// hold; the A5 claimable probe runs outside the lock and keeps asking the
	// raw probe. An error is remembered like an answer: an unreadable fact
	// stays unreadable for the hold. Cleared at every take of a.mu
	// (beginHold), so a hold that starts after the host changed never sees a
	// stale answer.
	hostMemo *hostMemo

	// holdCounter observes every lock hold opened (A7's measurement seam; nil
	// in production — an unobserved arbiter pays nothing for it).
	holdCounter func()
	// externalEviction shuts an unleased warm external runtime down for an
	// excluded admission (hostlock.go); nil means there is none to shut down.
	externalUp   func() (bool, error)
	externalStop func()
	// externalOn / externalStopOn are the per-card half (SetCardEviction): the
	// external runtime's services computing on given cards, and their stop.
	// nil means no per-card eviction: a card it holds then refuses.
	externalOn     func(cards []string) (bool, error)
	externalStopOn func(cards []string)
	// evicting holds external admissions off while that stop runs, so a fresh
	// lease can never start work on a process about to be stopped.
	evicting bool
	// ramProbe is the host-RAM ledger's measured truth (ledger.go,
	// INV-arbiter-13); nil means this composition has no ledger.
	ramProbe *HostRAMProbe

	// idleSince is the G2 abandoned-idle countdown (the original's _abandoned `idle_since` —, ABANDONED_IDLE_SECS=420):
	// a LIVE holder whose lease shows no backed GPU work for 420 s is
	// abandoned even with a live process ("a worker stuck between jobs with a
	// live process but no GPU work pins the card to TTL"). The anchor is
	// cleared by observed work (a renewal/acquire naming its backed job —
	// the slot actor's activity clock is the natural source) and set at the
	// first idle observation (the original's "never reap blind" rule).
	idleSince map[string]time.Time

	// residentActivity records, per card and per priority band, the last
	// lease activity for the card's RESIDENT unit (the flip cool-off,
	// helpers.go cardFlipCooloff). Per band, so weaker work on the hot model
	// never erases a stronger band's cool-off (2026-11-17, R1-b).
	residentActivity map[string]map[int]time.Time

	// coderActivity is the same record for coder turns only (jobs that carry
	// a conversation session, coderturn.go): the cool-off an EXTERNAL
	// requester waits out. The cool-off's ruling is the coder's (2026-10-29:
	// "a P1 coding job should not yield to a P2 persona_a"); a job with no
	// session finishes and hands the card over at its boundary, as it does
	// for an equal external waiter (2026-11-18: after two P1 market reads
	// with no session the cool-off held Persona-A's P2 claim and the resident's
	// P5 work ran past it for 3.6 minutes).
	coderActivity map[string]map[int]time.Time

	// unitActivity records, per card and runtime key, the last INTERACTIVE
	// grant/release for that exact runtime — the cross-runtime handoff grace's
	// anchor (helpers.go crossRuntimeGrace). The flip cool-off
	// (residentActivity/coderActivity) is per-band on the RESIDENT unit only;
	// this is the runtime-granular record an equal-priority cross-runtime flip
	// waits out (operator 2026-12-09: "this should require a grace period high
	// enough to justify it ... the same should apply to any cross runtime").
	// The band is carried on the entry so the 2026-10-29 per-band rule holds:
	// weaker work on the hot model never erases a stronger band's evidence.
	unitActivity map[string]map[string]unitActivityEntry

	// boundarySince records, per live managed holder, the moment of its most
	// recent JOB BOUNDARY — the renewal that named no job (the park between
	// two jobs) or a NEW job (the previous one ended). It is the anchor of
	// the persona_a boundary grace (llmbatch.go managedBoundaryDemand, operator
	// 2026-12-13): an equal external claim may take a managed holder's card
	// only when this window has run its length. A renewal naming the SAME
	// in-flight job is a mid-job heartbeat: it CLEARS a standing anchor (the
	// job is running, the holder is no longer at its boundary). The anchor is
	// DELETED when the holder's lease ends (release/reap/grant) — one entry
	// per live holder, the same bounded-state shape as idleSince. A holder
	// that NEVER hit a boundary (granted, released without a boundary
	// renewal) has NO anchor, and a persona_a claim never takes its card through
	// this path: the grace is a BOUNDARY grace, and a card that never reached
	// a boundary is weighed by the acquire-side rules instead.
	boundarySince map[string]time.Time

	// releasedExternalUntil carries a managed holder's boundary grace across lease
	// release — the standard hand-off wait from when the job FINISHES (operator
	// 2026-12-14). One deadline per card, independent of the released row's
	// restore debt; it records the ORIGINAL boundary timestamp (the carry never
	// extends the window the holder's own boundary started, bounded.go).
	releasedExternalUntil map[string]time.Time
	// releasedExternalBand is the priority band of the released holder the carry
	// above belongs to. The acquire decision weighs the requester's priority
	// against it (releaseGraceHolds, llmbatch.go): a LOWER band waits the window,
	// an equal-or-higher band is the zero-wait exception (the coder-at-once and
	// model-switch rulings). One band per card, carried with the deadline.
	releasedExternalBand map[string]int

	// rootLaneHoldUntil is the P0 root lane's post-turn keep-warm window
	// (operator 2026-12-14, docs/design/GRACE.md §3.1): after the operator's P0 (rank 0)
	// turn finishes, one deadline per card — the card stays warm 180 s (default)
	// for the operator's follow-up and nobody else takes it. It REPLACES the
	// persona_a boundary carry for a P0 release (release.go: rank 0 is never weaker
	// than anyone, so the rank carry after a P0 release is inert anyway — the
	// root window is stricter and longer). P0 requesters (rank 0) are NEVER held
	// by it (the operator's follow-up takes the card at once); a grant on the
	// card clears it; the operator's explicit early-release verb wires
	// ReleaseRootLaneHold (follow-up).
	rootLaneHoldUntil map[string]time.Time

	// batchMore is the batch hint's live more-gap holds (R3): per card, per lane model, the end of the last `more: true` batch job's
	// gap window with its band. A live entry keeps the card's model warm against
	// a WEAKER waiter until its end; a stronger (or equal) waiter ships at once
	// (more never outranks it). Armed by the release of a job whose hint said
	// more: true (release.go, from batchMoreReq); a release for a model whose
	// latest hint was not more clears the model's entry (R2 applies at the
	// boundary). Read by the flip gate's more-gap check (grant.go).
	batchMore map[string]map[string]batchMoreState

	// batchMoreReq records, per card and per lane model, whether the LAST granted
	// job for that model carried the batch hint's more: true
	// ("keep the latest more per (card, model)"). The release side reads it to arm or clear the model's
	// more-gap hold (release.go). A later job's grant supersedes the earlier
	// record for the same model; nothing is keyed on the hint's id (opaque,
	// display/log only).
	batchMoreReq map[string]map[string]bool

	// batchLeaver marks, per card, that the card's most recent holder left as a
	// BATCH leaver (R2): its last job was
	// batch and its model had no queued work when it left. While it stands,
	// the warm-hold timers that assume the model's next request is coming do
	// not delay the card's handoff to a waiting claim: the release-side
	// flip-hold defer (release.go) and the restore grace (restore.go
	// takePendingRestore) skip, and the grant-side flip hold does not bar the
	// switch (grant.go). It is set at a batch leaver's release (live or
	// dead-reap) and cleared by the card's next grant (applyGrant) — the
	// switch is complete, and the warm-hold question now belongs to the new
	// holder.
	batchLeaver map[string]string

	// hostram is the host-RAM exclusion view (INV-arbiter-12).
	hostram hostRAMExclusion

	// now is the cycle anchor. clock is the default injected clock;
	// clockOver, when set (tests), overrides it so a test can advance time
	// deterministically (INV-arbiter-1 clock seam).
	clock     func() time.Time
	clockOver func() time.Time

	// The host-RAM exclusion lock (INV-arbiter-12) is DERIVED state (see
	// hostlock.go): held exactly while a live exclusion-class lease exists.
	// It is deliberately NOT a field — a latched held flag had no clear path
	// and refused admission forever after one excluded grant.
}

// hostMemo is one lock hold's picture of the host: each probe's answer and
// its error, by the key the probe takes (the card, the card-set string, the
// unit). Inside one hold the arbiter never changes the host (it only decides;
// a stop runs in its own goroutine after the lock is released, evict), so a
// host fact has one answer per hold and asking twice can only produce two
// different pictures of the same moment . The
// memo is owned by the hold (beginHold), never shared across holds; a nil memo
// computes and forgets (the one path that reaches a probe before beginHold —
// none today — behaves exactly like the old code). An error is remembered like
// an answer: an unreadable fact stays unreadable for the hold.
type hostMemo struct {
	residenceAsked bool
	residence      string
	residenceErr   error

	extUpAsked bool
	extUp      bool
	extUpErr   error

	onCardsAsked map[string]bool
	onCards      map[string]bool
	onCardsErr   map[string]error

	procsAsked map[string]bool
	procs      map[string]int
	procsErr   map[string]error

	vramAsked map[string]bool
	vram      map[string]int
	vramErr   map[string]error

	ramAvailAsked bool
	ramAvail      int64
	ramAvailErr   error

	anonAsked map[string]bool
	anon      map[string]int64
	anonErr   map[string]error

	extAnonAsked bool
	extAnon      int64
	extAnonErr   error
}

// askResidence answers the residency probe once per hold (the A5 claimable
// path runs it outside the lock and keeps the raw seam; this is the DECISION
// path's one ask).
func (m *hostMemo) askResidence(fn func() (string, error)) (string, error) {
	if m == nil {
		return fn()
	}
	if !m.residenceAsked {
		m.residence, m.residenceErr = fn()
		m.residenceAsked = true
	}
	return m.residence, m.residenceErr
}

// askExternalUp answers the external-runtime up probe once per hold.
func (m *hostMemo) askExternalUp(fn func() (bool, error)) (bool, error) {
	if m == nil {
		return fn()
	}
	if !m.extUpAsked {
		m.extUp, m.extUpErr = fn()
		m.extUpAsked = true
	}
	return m.extUp, m.extUpErr
}

// askOnCards answers the per-card-set eviction probe once per hold per SET
// (the key is the joined card list: a hold that needs {A,B} twice pays once).
func (m *hostMemo) askOnCards(key string, fn func() (bool, error)) (bool, error) {
	if m == nil {
		return fn()
	}
	if !m.onCardsAsked[key] {
		if m.onCardsAsked == nil {
			m.onCardsAsked = map[string]bool{}
			m.onCards = map[string]bool{}
			m.onCardsErr = map[string]error{}
		}
		m.onCards[key], m.onCardsErr[key] = fn()
		m.onCardsAsked[key] = true
	}
	return m.onCards[key], m.onCardsErr[key]
}

// askProcs answers the GPU-work probe once per hold per card.
func (m *hostMemo) askProcs(card string, fn func() (int, error)) (int, error) {
	if m == nil {
		return fn()
	}
	if !m.procsAsked[card] {
		if m.procsAsked == nil {
			m.procsAsked = map[string]bool{}
			m.procs = map[string]int{}
			m.procsErr = map[string]error{}
		}
		m.procs[card], m.procsErr[card] = fn()
		m.procsAsked[card] = true
	}
	return m.procs[card], m.procsErr[card]
}

// askVram answers the exact-card VRAM probe once per hold per card. The
// reading is live at call time (the production probe ignores `now`), so the
// memo is the same picture of the one moment the hold decides on — and the
// flip's re-proof, taken after the stop has shipped, is a different moment,
// so it asks freshly (a nil memo, or the next hold's).
func (m *hostMemo) askVram(card string, now time.Time, fn func(card string, now time.Time) (int, error)) (int, error) {
	if m == nil {
		return fn(card, now)
	}
	if !m.vramAsked[card] {
		if m.vramAsked == nil {
			m.vramAsked = map[string]bool{}
			m.vram = map[string]int{}
			m.vramErr = map[string]error{}
		}
		m.vram[card], m.vramErr[card] = fn(card, now)
		m.vramAsked[card] = true
	}
	return m.vram[card], m.vramErr[card]
}

// askRamAvailable answers the MemAvailable reader once per hold.
func (m *hostMemo) askRamAvailable(fn func() (int64, error)) (int64, error) {
	if m == nil {
		return fn()
	}
	if !m.ramAvailAsked {
		m.ramAvail, m.ramAvailErr = fn()
		m.ramAvailAsked = true
	}
	return m.ramAvail, m.ramAvailErr
}

// askAnon answers one unit's cgroup-anon reader once per hold per unit.
func (m *hostMemo) askAnon(unit string, fn func(unit string) (int64, error)) (int64, error) {
	if m == nil {
		return fn(unit)
	}
	if !m.anonAsked[unit] {
		if m.anonAsked == nil {
			m.anonAsked = map[string]bool{}
			m.anon = map[string]int64{}
			m.anonErr = map[string]error{}
		}
		m.anon[unit], m.anonErr[unit] = fn(unit)
		m.anonAsked[unit] = true
	}
	return m.anon[unit], m.anonErr[unit]
}

// askExternalAnon answers the external-runtime anon reader once per hold.
func (m *hostMemo) askExternalAnon(fn func() (int64, error)) (int64, error) {
	if m == nil {
		return fn()
	}
	if !m.extAnonAsked {
		m.extAnon, m.extAnonErr = fn()
		m.extAnonAsked = true
	}
	return m.extAnon, m.extAnonErr
}

// beginHold opens the hold's host picture (A6): it is called at EVERY take of
// a.mu, so a hold that starts after the host changed — or after a flip's stop
// has shipped and the VRAM has to be re-proven — never sees a stale answer.
func (a *Arbiter) beginHold() {
	a.hostMemo = &hostMemo{}
	if a.holdCounter != nil {
		a.holdCounter()
	}
}

// SetHoldCounter wires an observer that is called once per lock hold opened
// (A7's measurement seam: counting the holds one request takes, without the
// counter touching the decision's behavior — it is called before the hold
// does anything, and a nil observer is a no-op).
func (a *Arbiter) SetHoldCounter(fn func()) {
	a.holdCounter = fn
}

// New builds the Arbiter over the loaded registry, governing the given card ids.
// stateDir is the directory for the arbiter's SQLite file; an empty one is
// the default /var/lib/mg3 (tests pass their own directory, or use
// NewWithDeps for an in-memory store). vram is the
// exact-card free-VRAM measurement seam (INV-arbiter-6): the production
// composition passes its nvidia-smi probe (core/cmd/mg3-control/wiring.go) and nil
// is the explicit unproven choice — every grant is then fenced
// insufficient_vram. It returns only an error; success means the decision core
// is ready.
func New(reg *config.Registry, cards []string, stateDir string, vram vramProbe) (*Arbiter, error) {
	if reg == nil {
		return nil, fmt.Errorf("arbiter: registry is required")
	}
	path := stateDir
	if path == "" {
		path = "/var/lib/mg3"
	}
	st, err := newStore(path)
	if err != nil {
		return nil, err
	}
	return newArbiter(reg, cards, st, newProcLiveness(), vram, newRegistryHostram(reg)), nil
}

// NewWithDeps builds an Arbiter with injected dependencies for tests. The
// liveness source, vram probe and hostram view are the seams tests exercise;
// path "" yields an in-memory store.
func NewWithDeps(
	reg *config.Registry,
	cards []string,
	st *store,
	src livenessSource,
	vram vramProbe,
	hostram hostRAMExclusion,
	path string,
) (*Arbiter, error) {
	if reg == nil {
		return nil, fmt.Errorf("arbiter: registry is required")
	}
	if st == nil {
		s, err := newStore(path)
		if err != nil {
			return nil, err
		}
		st = s
	}
	return newArbiter(reg, cards, st, src, vram, hostram), nil
}

// newArbiter is the shared constructor used by New and NewWithDeps.
func newArbiter(
	reg *config.Registry,
	cards []string,
	st *store,
	src livenessSource,
	vram vramProbe,
	hostram hostRAMExclusion,
) *Arbiter {
	sorted := make([]string, len(cards))
	copy(sorted, cards)
	sort.Strings(sorted)
	a := &Arbiter{
		reg:          reg,
		cards:        sorted,
		liveness:     src,
		flips:        make(map[string]*flipTracker),
		cardLocks:    make(map[string]*cardLock),
		store:        st,
		vram:         vram,
		hostram:      hostram,
		clock:        time.Now,
		unitActivity: make(map[string]map[string]unitActivityEntry),
	}
	st.lapsed = a.noteClaimLapsed
	return a
}

// readyCards returns the governed card ids.
func (a *Arbiter) readyCards() []string { return a.cards }

// now returns the cycle's time anchor. clockOver, when set (tests), overrides
// the injected clock so a test can advance time deterministically.
func (a *Arbiter) now() time.Time {
	if a.clockOver != nil {
		return a.clockOver()
	}
	return a.clock()
}

// SetClockOver installs a test clock seam: when set, it overrides the arbiter's
// injected clock so a test can advance time deterministically (the INV-arbiter-1
// clock seam). It is for tests in other packages (the gateway's legacy lease
// tests advance past the keep-warm carry window); production never sets it.
func (a *Arbiter) SetClockOver(fn func() time.Time) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	a.clockOver = fn
}

// checkerFor returns the liveness checker for a card, wired with that card's
// resident-lane heartbeat bound (INV-arbiter-1). The bound is per-card.
func (a *Arbiter) checkerFor(card string) *livenessChecker {
	bounds, ok := a.reg.CardArbiterBounds(card)
	timeout := 0
	if ok {
		timeout = bounds.HeartbeatTimeout
	}
	return newLivenessChecker(a.liveness, timeout)
}

// ensure wire is referenced for the lease vocabulary.
var _ = wire.LeaseAccepted
