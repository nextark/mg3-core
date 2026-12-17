package queue

import (
	"math"
	"sort"

	"github.com/nextark/mg3-core/core/wire"
)

// Turnaround estimator (INV-queue-16, D20 §3.2-§3.6): THE single owner of
// free-time prediction. Every consumer reads its WINDOWS here; a second
// predictor exists nowhere. This module is ADVISORY ONLY — it never decides
// rank, priority floors, hold release, or eligibility, it never owns or
// extends lease/canary/grace state, and it is structurally unable to affect
// dispatch: nothing in the dispatch path calls into it (proven by the T2
// mutation tests: ordering.go/purepriority_test.go and the estimator purity
// test fail the moment placement consults estimates for RANK).
//
// Outputs are WINDOWS [earliest, latest] in seconds from query time, never
// fake points. The window shape is the honesty mechanism:
//
//   - a term bounded by OBSERVATIONS (telemetry store, live progress) bounds
//     both sides;
//   - a term whose cost is UNOBSERVED contributes its measured prior to the
//     earliest side only and leaves the latest side unknown (no observed
//     bound exists — "the window says so", D20 §3.5 / U6);
//   - beyond the dispatch horizon (top-K, DefaultHorizonK) the latest bound
//     is unknown, never a point (T6);
//   - prediction failure fails open: missing data widens the window or
//     reports unknown, and dispatch continues exactly per INV-queue-15.
//
// SPEC AMBIGUITY, RESOLVED (recorded here and in the packet return): D20
// §3.6 use 2 ("chain placement: among busy chain entries prefer the soonest
// EFFECTIVE start") is read as DISPLAY + POLICY HINT ONLY. The estimator does
// NOT change which chain entry is chosen: INV-queue-15's declared-order
// preference (the first free entry) stands untouched. The windows may inform
// a future policy owner; this module never routes.
//
// Live facts (INV-queue-13 continuation reorders, tool-gap grace holds,
// warm-batch peers, starvation aging) are read fresh on every call through
// the queue's own ordering projection and the facts seams below — recomputed,
// never extrapolated.

// Window is an [earliest, latest] bound in seconds from the query time.
// LatestKnown false means the latest bound is UNKNOWN (missing data or beyond
// the horizon): Latest is then meaningless and must never be rendered as a
// point. A degenerate window (Earliest == Latest) is only ever produced from
// fully observed live arithmetic — it is still a window, and the horizon and
// unknown rules above govern its honesty.
type Window struct {
	Earliest    float64 `json:"earliest_secs"`
	Latest      float64 `json:"latest_secs"`
	LatestKnown bool    `json:"latest_known"`
}

// UnknownWindow is the honest no-data window: no lower bound beyond zero and
// no upper bound at all.
func UnknownWindow() Window { return Window{Earliest: 0, Latest: 0, LatestKnown: false} }

// KnownWindow builds a bounded window.
func KnownWindow(earliest, latest float64) Window {
	return Window{Earliest: earliest, Latest: latest, LatestKnown: true}
}

// Add sums two windows: earliest adds, and the latest adds only when both
// upper bounds are known (an unknown anywhere makes the sum's upper bound
// unknown — fail open).
func (w Window) Add(o Window) Window {
	out := Window{Earliest: w.Earliest + o.Earliest}
	if w.LatestKnown && o.LatestKnown {
		out.Latest = w.Latest + o.Latest
		out.LatestKnown = true
	}
	return out
}

// AddUnobserved adds an UNOBSERVED cost term: its measured prior seeds the
// earliest bound, and the latest bound becomes unknown (an unobserved cost is
// not bounded by its prior). lo is the prior's earliest-side value.
func (w Window) AddUnobserved(lo float64) Window {
	return w.Add(Window{Earliest: lo, LatestKnown: false})
}

// WidenBy adds a bounded slack [0, secs] (a reported remainder that defers
// the event by up to its value).
func (w Window) WidenBy(secs float64) Window {
	if secs <= 0 {
		return w
	}
	return w.Add(KnownWindow(0, secs))
}

// WidenByUnknown makes the latest bound unknown while keeping the earliest.
func (w Window) WidenByUnknown() Window { return w.Add(Window{LatestKnown: false}) }

// EstimatorParams carries the D20 §4 configurable knobs. Every value is a
// NAMED default (failures.md: no unowned magic constants, no hidden caps):
// the measured cost priors from the discovery report
// (/tmp/opencode/mg3-eta-kv-discovery.md, 2026-10-25), overridable when the
// config registry lands the §4 switch-cost lane. Telemetry observations
// override every prior once data exists (estimator_stats.go).
type EstimatorParams struct {
	// HorizonK is the dispatch horizon (DefaultHorizonK): only the top-K jobs
	// ranked ahead enter a start sum; beyond it the latest bound is unknown.
	// It bounds PREDICTION DETAIL, never behavior — dispatch is untouched.
	HorizonK int
	// MaxOutputTokens is the stand-in generation cap the queued-job duration
	// window is clamped to (D20 §3.5 "clamped to max_tokens"). U6: no
	// pre-execution token budget exists for a queued job, so this clamp is a
	// ceiling, not knowledge — the window shape says so (its upper bound is
	// never rendered as a point estimate of job size).
	MaxOutputTokens int64
	// SwitchCostMs is the cold/cross-model model-load prior (~19 s load,
	// discovery §2).
	SwitchCostMs float64
	// PrefillTPSPrior is the cold re-prefill rate prior (~1150 tok/s).
	PrefillTPSPrior float64
	// UncachedPromptTokensPrior is the cold re-prefill size prior (the 171K
	// prompt of the measured cold scenario: 19 + 171000/1150 ≈ 168 s).
	UncachedPromptTokensPrior float64
	// DecodeTPSMeasuredMin/Max bound the measured per-card decode range
	// (39-61 t/s): used only on the earliest side when no rate is observed.
	DecodeTPSMeasuredMin float64
	DecodeTPSMeasuredMax float64
}

// DefaultHorizonK is the spec's dispatch horizon (D20 §3.5, default top-3).
const DefaultHorizonK = 3

// Spec-fixed startup bounds (D20 §3.5: warm 0-3 s, parked 1-5 s). These are
// the spec's own bounded windows, not observations.
const (
	WarmStartupMinSecs   = 0.0
	WarmStartupMaxSecs   = 3.0
	ParkedStartupMinSecs = 1.0
	ParkedStartupMaxSecs = 5.0
)

// Measured cost priors (discovery report §2; D20 §4 config may override):
// cold/cross-model ≈ 168 s = a 19 s model load + a full re-prefill of the
// 171K measured prompt at ~1150 tok/s; per-card decode runs 39-61 t/s.
const (
	DefaultSwitchCostMs              = 19000.0
	DefaultPrefillTPSPrior           = 1150.0
	DefaultUncachedPromptTokensPrior = 171000.0
	DecodeTPSMeasuredMin             = 39.0
	DecodeTPSMeasuredMax             = 61.0
)

// DefaultMaxOutputTokens is the named stand-in generation cap for the queued
// duration clamp (EstimatorParams.MaxOutputTokens). It exists because no
// per-job budget does (U6); a config lane may set it per persona/model later.
const DefaultMaxOutputTokens int64 = 32768

// DefaultEstimatorParams returns the measured-prior defaults.
func DefaultEstimatorParams() EstimatorParams {
	return EstimatorParams{
		HorizonK:                  DefaultHorizonK,
		MaxOutputTokens:           DefaultMaxOutputTokens,
		SwitchCostMs:              DefaultSwitchCostMs,
		PrefillTPSPrior:           DefaultPrefillTPSPrior,
		UncachedPromptTokensPrior: DefaultUncachedPromptTokensPrior,
		DecodeTPSMeasuredMin:      DecodeTPSMeasuredMin,
		DecodeTPSMeasuredMax:      DecodeTPSMeasuredMax,
	}
}

// ClaimableFacts is the read-only claimable-free state one chain entry's
// ARBITER SEAM reports (D20 §3.4). The estimator projects these remainders
// into its windows; it never owns, extends or invents lease state (the
// INV-arbiter invariants stay sole owner). Known false = the seam has no
// report: the estimator fails open (the window's latest bound is unknown).
type ClaimableFacts struct {
	CooloffRemainderSecs         float64
	MaintenanceRemainderSecs     float64
	FlipHysteresisRemainderSecs  float64
	DeferredRestoreRemainderSecs float64
	// HostRAMBusySecs is the global host-RAM mutex remainder (INV-arbiter-12):
	// a startup needing a RAM reload serializes behind it. It is modeled as an
	// additive remainder here, not as a full shared-queue simulator.
	HostRAMBusySecs float64
	Known           bool
}

// Sum returns the entry's total reported non-busy remainder.
func (f ClaimableFacts) Sum() float64 {
	return f.CooloffRemainderSecs + f.MaintenanceRemainderSecs +
		f.FlipHysteresisRemainderSecs + f.DeferredRestoreRemainderSecs
}

// ProgressFacts is the read-only live-generation state the EXECUTION SEAM
// reports for one running job (D20 §3.2 "elapsed + generated so far"; elapsed
// comes from the durable row, generated so far from here). Known false = no
// report: the estimator falls back to the persona's completion history
// (widening) and then to unknown.
type ProgressFacts struct {
	GeneratedTokens int64
	Known           bool
}

// GraceFacts is the tool-gap/continuation grace state. It is a FACT slot on
// the estimator seam: when a provider reports a live grace hold, its remaining
// seconds IS the fact (D20 §3.3) and the estimator never extends or shortens
// it. The continuation engine that once produced the fact was deleted by the
// 2026-10-28 operator ruling, so the production provider reports it unknown —
// Known false = no report: no warm inference and no grace widening.
type GraceFacts struct {
	ToolFollowupExpected bool
	GraceRemainingSecs   float64
	Known                bool
}

// EstimatorFacts is the read-only arbiter/execution state seam set
// (INV-queue-16). Nil facts read everything unknown. A non-nil provider
// overrides all three.
// The policy owners (INV-queue-14 hold visibility, INV-execution-12
// idle-return) consume the resulting windows through PolicyHints and decide
// for themselves; this seam never routes a decision.
type EstimatorFacts interface {
	// Claimable reports one entry's claimable-free remainders (arbiter seam).
	Claimable(entry string) ClaimableFacts
	// Progress reports one running job's live generated-token count
	// (execution seam).
	Progress(jobID string) ProgressFacts
	// ContinuationGrace reports the live tool-gap/continuation grace.
	ContinuationGrace() GraceFacts
}

// noEstimatorFacts is the fail-open default: no arbiter/execution report.
type noEstimatorFacts struct{}

func (noEstimatorFacts) Claimable(string) ClaimableFacts { return ClaimableFacts{} }
func (noEstimatorFacts) Progress(string) ProgressFacts   { return ProgressFacts{} }
func (noEstimatorFacts) ContinuationGrace() GraceFacts   { return GraceFacts{} }

// KVClassSourceInferred marks every waiting-job KV class the estimator emits.
// The class is INFERRED (U1: no ground truth for "the session's KV is in the
// RAM pool"), and the UI must show inference as inference (D20 §3.3).
const KVClassSourceInferred = "inferred"

// Estimator computes the INV-queue-16 windows over one queue. Construct with
// NewEstimator. It holds only read-only references: every call re-reads the
// durable rows, the ordering projection, the telemetry store and the facts
// seams; the estimator mutates nothing.
type Estimator struct {
	q      *Queue
	facts  EstimatorFacts
	params EstimatorParams

	// Per-instance memos. An estimator is a VIEW built for one dispatch pass
	// or one overview request; every store fact it reads is read once per
	// instance and never per (job, entry) pair. Before this (2026-11-02) one
	// overview of 48 queued jobs × 3 chain entries re-read the rank and the
	// card telemetry hundreds of times — the 1.4-core burn that starved the
	// control plane's stream reader. storeReads counts the real reads (the
	// pin's evidence).
	// The memos are valid for one (store revision, clock second): a write
	// to the store or a later second (aging moves the rank) starts a fresh
	// view, so an estimator held across changes stays truthful.
	memoAt memoKey
	// pinned holds one snapshot for the duration of one public call (view):
	// fresh() does not reset while it is set.
	pinned     bool
	rank       []Job
	rankOK     bool
	cardRowsM  map[string][]TelemetryRecord
	groupM     map[[2]string]groupStat
	claimM     map[string]ClaimableFacts
	rowsM      []Job
	rowsErr    error
	rowsOK     bool
	freeM      map[string]Window
	startM     map[[2]string]Window
	durM       map[string][2]float64
	durOK      map[string]bool
	progM      map[string]ProgressFacts
	storeReads int
	// rowsReads counts the store's rows reads (listAllCached): one per (store
	// revision, clock second) by design; the overview pin (A2) proves a
	// request's view reads them once, not once per fact it needs from them.
	rowsReads int
	// rankCalls counts the dispatch-order reads (sortedAged): one per view;
	// the A2 pin proves the overview request never re-runs the rank.
	rankCalls int
}

// claimable is the arbiter's per-entry claimable fact, read once per view:
// the production seam is a sqlite read of the arbiter store, and startFor
// asked it per (job, entry) — 144 reads per overview of 48 jobs.
func (e *Estimator) claimable(entry string) ClaimableFacts {
	e.fresh()
	if f, ok := e.claimM[entry]; ok {
		return f
	}
	f := e.facts.Claimable(entry)
	if e.claimM == nil {
		e.claimM = map[string]ClaimableFacts{}
	}
	e.claimM[entry] = f
	return f
}

type memoKey struct {
	rowsRev  uint64
	telemRev uint64
	sec      int64
}

// fresh resets the store memos when a store revision or the clock second
// moved. A write that changed the job rows moves rowsRev; a telemetry write or
// prune moves telemRev; either re-reads the memos it feeds (the estimator reads
// both the rows and the card telemetry), exactly as the one pre-A4 revision did.
// The arbiter's claimable facts (claimM) are NOT reset: they are read
// once per entry for the estimator's whole life (one view). Each read takes the
// arbiter's lock, and on a busy queue the revision moves between rows, so a
// reset here re-read them per (job, entry): 2026-11-25 18:17-19:06, ~270
// overview requests queued on that lock starved every grant (both cards idle).
func (e *Estimator) fresh() {
	if e.pinned {
		return
	}
	k := memoKey{rowsRev: e.q.store.rowsRev.Load(), telemRev: e.q.store.telemRev.Load(), sec: e.q.clock.Now().Unix()}
	if k != e.memoAt {
		e.memoAt = k
		e.rank, e.rankOK = nil, false
		e.cardRowsM, e.groupM = nil, nil
		e.rowsM, e.rowsErr, e.rowsOK = nil, nil, false
		e.freeM, e.startM, e.durM, e.durOK, e.progM = nil, nil, nil, nil, nil
	}
}

// view pins one snapshot for a public call: the memos are refreshed once at
// its start and hold until it returns, however much the store churns or the
// clock moves meanwhile. Without it (until 2026-11-25) a busy queue reset the
// memos between rows, so one overview re-read the rank, the telemetry and the
// arbiter's facts (under its lock) per (job, entry). A nested call joins the
// outer view.
func (e *Estimator) view() (end func()) {
	if e.pinned {
		return func() {}
	}
	e.fresh()
	e.pinned = true
	return func() { e.pinned = false }
}

// rows is the store's rows, read once per view. An unreadable store reports
// the error (it must stay an error, never an empty queue) and holds that
// verdict for the rest of this (revision, second) memo: the same read answer
// while nothing moves.
func (e *Estimator) rows() ([]Job, error) {
	e.fresh()
	if !e.rowsOK {
		e.rowsReads++
		e.rowsM, e.rowsErr = e.q.store.listAllCached()
		e.rowsOK = true
	}
	return e.rowsM, e.rowsErr
}

func (e *Estimator) progress(jobID string) ProgressFacts {
	e.fresh()
	if p, ok := e.progM[jobID]; ok {
		return p
	}
	p := e.facts.Progress(jobID)
	if e.progM == nil {
		e.progM = map[string]ProgressFacts{}
	}
	e.progM[jobID] = p
	return p
}

// ranked is the queue's own dispatch-order projection (sortedAged), read once
// per view.
func (e *Estimator) ranked() []Job {
	e.fresh()
	if !e.rankOK {
		e.rankCalls++
		e.rank, e.rankOK = e.q.order.sortedAged(), true
		e.storeReads++
	}
	return e.rank
}

// NewEstimator builds the estimator over q. facts may be nil (fail-open: the
// arbiter/execution seams read unknown; the continuation grace still reads
// the queue's live Snapshot). params is normalized so a zero value is usable.
func NewEstimator(q *Queue, facts EstimatorFacts, params EstimatorParams) *Estimator {
	if facts == nil {
		facts = noEstimatorFacts{}
	}
	def := DefaultEstimatorParams()
	if params.HorizonK <= 0 {
		params.HorizonK = def.HorizonK
	}
	if params.MaxOutputTokens <= 0 {
		params.MaxOutputTokens = def.MaxOutputTokens
	}
	if params.SwitchCostMs <= 0 {
		params.SwitchCostMs = def.SwitchCostMs
	}
	if params.PrefillTPSPrior <= 0 {
		params.PrefillTPSPrior = def.PrefillTPSPrior
	}
	if params.UncachedPromptTokensPrior <= 0 {
		params.UncachedPromptTokensPrior = def.UncachedPromptTokensPrior
	}
	if params.DecodeTPSMeasuredMin <= 0 {
		params.DecodeTPSMeasuredMin = def.DecodeTPSMeasuredMin
	}
	if params.DecodeTPSMeasuredMax <= params.DecodeTPSMeasuredMin {
		params.DecodeTPSMeasuredMax = def.DecodeTPSMeasuredMax
	}
	return &Estimator{q: q, facts: facts, params: params}
}

// CardFreeWindow returns when the entry (card / remote slot) becomes
// CLAIMABLE-free: physical free (the running jobs that may occupy it) plus
// the cooloff / maintenance / flip-hysteresis / deferred-restore remainders
// the arbiter seam reports (D20 §3.4). Unknown occupant progress widens;
// unreported remainders leave the latest bound unknown.
func (e *Estimator) CardFreeWindow(entry string) Window {
	defer e.view()()
	if w, ok := e.freeM[entry]; ok {
		return w
	}
	w := e.cardFree(entry)
	if e.freeM == nil {
		e.freeM = map[string]Window{}
	}
	e.freeM[entry] = w
	return w
}

func (e *Estimator) cardFree(entry string) Window {
	w := KnownWindow(0, 0) // physically free now: 0 (a known zero, not unknown)
	// Physical busy: the running jobs eligible for this entry (INV-queue-15).
	// With several possible occupants the true occupant is ambiguous, so the
	// window widens (the smallest remaining keeps earliest honest, the
	// largest keeps latest honest).
	occupants := e.runningEligible(entry)
	if len(occupants) == 1 {
		w = w.Add(e.estDuration(occupants[0], entry))
	} else if len(occupants) > 1 {
		var lo, hi float64 = math.Inf(1), 0
		known := false
		for _, r := range occupants {
			d := e.estDuration(r, entry)
			if d.Earliest < lo {
				lo = d.Earliest
			}
			if d.LatestKnown {
				known = true
				if d.Latest > hi {
					hi = d.Latest
				}
			}
		}
		if known {
			w = w.Add(KnownWindow(lo, hi))
		} else {
			w = w.Add(Window{Earliest: lo, LatestKnown: false})
		}
	}
	// Arbiter remainders, as reported (the estimator never invents them).
	f := e.claimable(entry)
	if f.Known {
		w = w.Add(KnownWindow(f.Sum(), f.Sum()))
	} else {
		w = w.WidenByUnknown()
	}
	return w
}

// EffectiveStartWindow returns the advisory start window for a queued job:
// across its persona card chain (INV-queue-15), over the jobs ranked ahead
// within the horizon (D20 §3.5):
//
//	start(J,c) = claimable_free(c) + startup(J,c)
//	           + Σ over jobs R ranked ahead of J, eligible for c, top-K:
//	                 est_duration(R) + startup(R,c)
//
// The chain window is the union bound: earliest is the earliest any entry
// could serve the job; latest is the best known upper bound across entries
// (the job takes whichever entry frees first — the ESTIMATOR does not choose
// the entry; dispatch still takes the first free entry in declared order).
// A job with no chain (legacy dispatch, unknown entry) reports unknown.
// ErrNotFound is returned for an unknown job id.
func (e *Estimator) EffectiveStartWindow(jobID string) (Window, error) {
	defer e.view()()
	j, ok, err := e.q.store.findByID(jobID)
	if err != nil {
		return UnknownWindow(), err
	}
	if !ok {
		return UnknownWindow(), ErrNotFound
	}
	return e.effectiveStart(j), nil
}

func (e *Estimator) effectiveStart(j Job) Window {
	if j.Status == StatusRunning {
		// It already started; the advisory "starts in" is zero.
		return KnownWindow(0, 0)
	}
	if j.Status != StatusQueued {
		// Prepared work is not yet runnable (INV-queue-2); terminal work is
		// done starting. Both read unknown rather than a fabricated zero.
		return UnknownWindow()
	}
	entries := e.q.order.chainsFor(j)
	if len(entries) == 0 {
		// Legacy dispatch: the entry is the execution side's choice, so no
		// entry-scoped window exists. Fail open: unknown.
		return UnknownWindow()
	}
	out := UnknownWindow()
	out.Earliest = math.Inf(1)
	latestKnown := false
	latest := 0.0
	for _, entry := range entries {
		w := e.startFor(j, entry)
		if w.Earliest < out.Earliest {
			out.Earliest = w.Earliest
		}
		if w.LatestKnown && (!latestKnown || w.Latest < latest) {
			latest, latestKnown = w.Latest, true
		}
	}
	if out.Earliest == math.Inf(1) {
		out.Earliest = 0
	}
	out.Latest = latest
	out.LatestKnown = latestKnown
	return out
}

// startFor is the D20 §3.5 formula for one (job, entry) pair.
func (e *Estimator) startFor(j Job, entry string) Window {
	k := [2]string{j.JobID, entry}
	if w, ok := e.startM[k]; ok {
		return w
	}
	w := e.startForRead(j, entry)
	if e.startM == nil {
		e.startM = map[[2]string]Window{}
	}
	e.startM[k] = w
	return w
}

func (e *Estimator) startForRead(j Job, entry string) Window {
	w := e.CardFreeWindow(entry)
	class, _ := e.inferKV(j, entry)
	// Tool-gap-grace slot hold (INV-queue-13), read as a live fact: the slot
	// defers ordinary dispatch up to the remaining grace. The continuation
	// itself (inferred warm) is the dispatch the hold serves, so it does not
	// pay it. The estimator never extends or shortens the grace.
	if class != wire.KVClassWarm {
		w = w.WidenBy(e.graceDeferral())
	}
	w = w.Add(e.startup(j, entry))
	ahead, beyond := e.aheadOf(j, entry)
	for _, r := range ahead {
		w = w.Add(e.estDuration(r, entry))
		w = w.Add(e.startup(r, entry))
	}
	if beyond {
		// T6 horizon honesty: beyond top-K the latest bound is unknown, never
		// a point. The earliest bound keeps only the horizon's contribution.
		w = w.WidenByUnknown()
	}
	return w
}

// aheadOf returns the jobs ranked ahead of j that are eligible for entry
// (the first HorizonK of them) and whether eligible ranked-ahead work exists
// beyond the horizon. Rank is the queue's OWN dispatch order projection
// (sortedAged: aged priority then FIFO) — the estimator reads the ordering,
// it never defines one (INV-queue-16 advisory rule; the T2 mutation tests
// pin this).
func (e *Estimator) aheadOf(j Job, entry string) (ahead []Job, beyond bool) {
	rank := e.ranked()
	for _, r := range rank {
		if r.JobID == j.JobID {
			break
		}
		if !e.eligibleFor(r, entry) {
			continue
		}
		if len(ahead) < e.params.HorizonK {
			ahead = append(ahead, r)
		} else {
			beyond = true
		}
	}
	return ahead, beyond
}

// eligibleFor reports whether the job may run on the entry: the entry is one
// of its persona chain's entries, or its chain is empty (legacy dispatch:
// unconstrained — a config gap must never hold a job's estimate hostage).
func (e *Estimator) eligibleFor(j Job, entry string) bool {
	entries := e.q.order.chainsFor(j)
	if len(entries) == 0 {
		return true
	}
	for _, c := range entries {
		if c == entry {
			return true
		}
	}
	return false
}

// runningEligible returns the live running jobs that may occupy the entry.
func (e *Estimator) runningEligible(entry string) []Job {
	rows, _ := e.rows()
	var out []Job
	for i := range rows {
		if rows[i].Status == StatusRunning && e.eligibleFor(rows[i], entry) {
			out = append(out, rows[i])
		}
	}
	return out
}

// graceDeferral is the live tool-gap-grace slot-hold remainder (a [0, r]
// widening), or 0 when no hold is active.
func (e *Estimator) graceDeferral() float64 {
	g := e.grace()
	if !g.Known || !g.ToolFollowupExpected || g.GraceRemainingSecs <= 0 {
		return 0
	}
	return g.GraceRemainingSecs
}

// grace reads the continuation grace as a fact (D20 §3.3) from the injected
// facts provider. The continuation engine behind the grace was deleted by the
// 2026-10-28 operator ruling, so the production provider reports the fact
// unknown — and unknown reads as no warm inference and no grace widening.
func (e *Estimator) grace() GraceFacts {
	if _, isDefault := e.facts.(noEstimatorFacts); !isDefault {
		return e.facts.ContinuationGrace()
	}
	return GraceFacts{}
}

// EntryWindow is one chain entry's advisory view inside a PolicyHint.
type EntryWindow struct {
	Entry         string
	Start         Window
	KVClass       string
	KVClassSource string
}

// PolicyHint is the read-only advisory input for the policy owners that may
// consume the windows (INV-queue-14 named-model hold visibility and
// INV-execution-12 idle-return). Advisory only: the policy owners decide;
// this accessor wires no decision.
type PolicyHint struct {
	Start         Window
	KVClass       string
	KVClassSource string
	Entries       []EntryWindow
}

// PolicyHints returns the advisory windows for one job (see PolicyHint).
func (e *Estimator) PolicyHints(jobID string) (PolicyHint, error) {
	defer e.view()()
	j, ok, err := e.q.store.findByID(jobID)
	if err != nil {
		return PolicyHint{}, err
	}
	if !ok {
		return PolicyHint{}, ErrNotFound
	}
	hint := PolicyHint{Start: e.effectiveStart(j), KVClass: wire.KVClassCold, KVClassSource: KVClassSourceInferred}
	for _, entry := range e.q.order.chainsFor(j) {
		class, source := e.inferKV(j, entry)
		hint.Entries = append(hint.Entries, EntryWindow{
			Entry:         entry,
			Start:         e.startFor(j, entry),
			KVClass:       class,
			KVClassSource: source,
		})
	}
	if len(hint.Entries) > 0 {
		hint.KVClass = hint.Entries[0].KVClass
		hint.KVClassSource = hint.Entries[0].KVClassSource
	}
	return hint, nil
}

// JobWindow is one queued job's advisory start window (display projection).
type JobWindow struct {
	JobID         string
	Start         Window
	KVClass       string
	KVClassSource string
}

// CardWindow is one chain entry's advisory free window (display projection).
type CardWindow struct {
	Entry string
	Free  Window
}

// QueueWindows is the composed advisory projection over the live queue: one
// start window per queued job (rank order) and one free window per chain
// entry touched by queued or running work (first-seen chain order).
//
// It is the queue overview's ONE estimator view: it also carries the
// overview's own facts (the queued count, the longest-running row, the
// observed average) read from the SAME snapshot the windows use, so a
// request that wants them never re-runs the rank or re-reads the rows
// (2026-11-25: the overview handler ranked the queue twice and read the rows
// a third time for the average).
type QueueWindows struct {
	Jobs  []JobWindow
	Cards []CardWindow
	// QueuedCount is the queued work: the queued plus prepared rows
	// (prepared rows wait on their release; they count against the depth).
	QueuedCount int
	// RunningJobID / RunningPriority / RunningSince name the longest-running
	// row (several lanes run at once; the earliest start). Empty when none.
	RunningJobID    string
	RunningPriority int
	RunningSince    float64
	// AvgJobSecs is the store-backed observed average job duration (the
	// overview's avg_job_secs); a fact about completed generations, never a
	// prediction. AvgJobSecsKnown false = no completed generation yet: the
	// value is the zero placeholder, never a claim.
	AvgJobSecs      int
	AvgJobSecsKnown bool
	// RowsUnreadable is true when the rows read for this view failed: the
	// windows above are empty but the caller must report the queue
	// unreadable, not an idle queue (a deploy preflight reads "idle" from
	// that route; the 503 stays).
	RowsUnreadable bool
}

// QueueWindows computes the composed display projection in one pass (each
// window recomputed from the same live reads; never extrapolated).
func (e *Estimator) QueueWindows() QueueWindows {
	defer e.view()()
	var out QueueWindows
	seen := map[string]bool{}
	cardOrder := []string{}
	rows, err := e.rows()
	if err != nil {
		out.RowsUnreadable = true // an unreadable store is never an empty queue
		return out
	}
	// The overview's own facts, from this one snapshot (the handler used to
	// rank again and read the rows a third time for the average).
	avg, avgKnown := observedAverageFrom(rows)
	out.AvgJobSecs, out.AvgJobSecsKnown = int(avg), avgKnown
	for i := range rows {
		switch rows[i].Status {
		case StatusQueued, StatusPrepared:
			out.QueuedCount++
		case StatusRunning:
			// Several lanes can run at once; the single field names the
			// longest-running row (earliest start).
			if out.RunningJobID == "" || rows[i].StartedAt < out.RunningSince {
				out.RunningJobID = rows[i].JobID
				out.RunningPriority = rows[i].Priority
				out.RunningSince = rows[i].StartedAt
			}
		}
	}
	// Cards: every entry touched by live work, in declared chain order.
	touch := func(j Job) {
		for _, entry := range e.q.order.chainsFor(j) {
			if !seen[entry] {
				seen[entry] = true
				cardOrder = append(cardOrder, entry)
			}
		}
	}
	for i := range rows {
		if rows[i].Status == StatusQueued || rows[i].Status == StatusRunning {
			touch(rows[i])
		}
	}
	for _, entry := range cardOrder {
		out.Cards = append(out.Cards, CardWindow{Entry: entry, Free: e.CardFreeWindow(entry)})
	}
	// Jobs: queued work in the queue's own rank order.
	for _, j := range e.ranked() {
		class, source := e.inferKV(j, e.preferenceEntry(j))
		out.Jobs = append(out.Jobs, JobWindow{
			JobID:         j.JobID,
			Start:         e.effectiveStart(j),
			KVClass:       class,
			KVClassSource: source,
		})
	}
	return out
}

// preferenceEntry is the entry the display's per-job KV class reports: the
// chain entry whose earliest start defines the job's effective window
// (tie: the first declared entry — INV-queue-15's declared-order preference
// stands). The class is inference either way.
func (e *Estimator) preferenceEntry(j Job) string {
	entries := e.q.order.chainsFor(j)
	best := ""
	bestEarliest := math.Inf(1)
	for _, entry := range entries {
		w := e.startFor(j, entry)
		if w.Earliest < bestEarliest {
			best, bestEarliest = entry, w.Earliest
		}
	}
	if best == "" && len(entries) > 0 {
		best = entries[0]
	}
	return best
}

// ObservedAverageJobSeconds is the store-backed OBSERVED average duration of
// the most recent CompletionHistoryWindow completed jobs (D20 §3.6 use 1:
// the gateway overview's AvgJobSecs becomes store-backed). It is a FACT about
// the past, never a prediction — the windows above are the only predictions
// (INV-queue-16: no second predictor). ok is false when no completed job
// exists yet: the caller must render the value as unknown, not as zero.
func (q *Queue) ObservedAverageJobSeconds() (float64, bool) {
	rows, err := q.store.listAllCached()
	if err != nil {
		return 0, false
	}
	return observedAverageFrom(rows)
}

// observedAverageFrom is the same observed average over one row snapshot (the
// estimator's one view reads it with the rows it already holds, so an
// overview request never re-reads them for the number).
func observedAverageFrom(rows []Job) (float64, bool) {
	durs := completedDurations(rows, "")
	if len(durs) == 0 {
		return 0, false
	}
	sum := 0.0
	for _, d := range durs {
		sum += d
	}
	return sum / float64(len(durs)), true
}

// completedDurations returns the newest-first durations (finished-started,
// seconds) of up to CompletionHistoryWindow completed jobs of one persona
// ("" = every persona), or of every completed job when persona is "". Only
// rows with a usable started/finished pair are counted: a completion without
// timestamps is no observation and is skipped, never zero-filled.
func completedDurations(rows []Job, persona string) []float64 {
	done := recentCompleted(rows, persona)
	out := make([]float64, 0, len(done))
	for _, r := range done {
		out = append(out, r.FinishedAt-r.StartedAt)
	}
	return out
}

// recentCompleted is the completion-history window every per-persona reader
// shares: up to CompletionHistoryWindow done rows of one persona ("" = every
// LLM persona), newest finish first, each with a usable started/finished pair.
// The duration windows above and the fit gate's output reserve (fit.go) read
// the same rows.
func recentCompleted(rows []Job, persona string) []Job {
	var all []Job
	for i := range rows {
		r := rows[i]
		if persona != "" && r.Persona != persona {
			continue
		}
		if persona == "" && r.IsRender() {
			// The every-persona average is the LLM job time (the overview's
			// avg_job_secs): a render job's minutes are its executor's, read
			// by persona (QUEUE_PLAN C.3: a render row's persona is its
			// executor).
			continue
		}
		if r.Status != StatusDone || r.StartedAt <= 0 || r.FinishedAt <= r.StartedAt {
			continue
		}
		all = append(all, r)
	}
	sort.SliceStable(all, func(a, b int) bool { return all[a].FinishedAt > all[b].FinishedAt })
	if len(all) > CompletionHistoryWindow {
		all = all[:CompletionHistoryWindow]
	}
	return all
}
