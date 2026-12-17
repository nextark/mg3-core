package queue

import (
	"database/sql"
	"math"

	"github.com/nextark/mg3-core/core/wire"
)

// Estimator cost model (INV-queue-16, D20 §3.3-§3.5): the telemetry-derived
// rates, the bimodal startup cost, the KV class inference and the duration
// windows. The INV-execution-13 telemetry store (telemetry.go) is the
// AUTHORITATIVE rate source — per (model, card) group, newest first. A
// present record's unreported numeric reads 0 (the store's documented
// convention), so zero durations/rates are skipped as unreported, never
// averaged in (estimator_stats never turns an absent measurement into a zero
// sample).
//
// Rate-window rule (the honesty mechanism of every cost term):
//
//   - OBSERVED terms bound both sides (min/max over the observed rows);
//   - UNOBSERVED terms contribute their measured prior to the EARLIEST side
//     only and leave the latest side unknown (an unobserved cost is not
//     bounded by its prior — "the window says so", D20 §3.5 / U6).
//
// KV class inference for a waiting job is exactly D20 §3.3 and is ALWAYS
// labeled inference (KVClassSourceInferred; U1: no ground truth exists for
// "the session's KV is in the RAM pool"):
//
//	warm   = continuation within the tool-gap/continuation grace on the same
//	         model (the continuation Snapshot's grace_remaining_seconds is the
//	         fact);
//	parked = same model as that (model, card)'s last generation with
//	         cached_tokens > 0 and no observed eviction pressure since, card
//	         still hosting the model;
//	cold   = everything else. DEFAULT = COLD.

// RateEWMAAlpha is the EWMA weight of the newest observation for the
// per-(model, card) rate estimates (D20 §3.2). Named so the weighting is not
// a hidden constant; the tests pin the direction and the single-sample case.
const RateEWMAAlpha = 0.3

// CompletionHistoryWindow is how many completed generations feed the
// per-persona duration windows and the observed average (D20 §2 averages its
// last 50 recorded jobs). It bounds estimation detail only — never behavior —
// and is far below the store's TelemetryRetentionPerGroup, so pruning can
// never trim the estimation window.
const CompletionHistoryWindow = 50

// groupStat is the rolling per-(model, card) view of one telemetry group.
type groupStat struct {
	// rows is the count of usable (reported) measurements seen.
	rows int
	// decodeEWMA is the decode-rate estimate (tokens/sec); 0 = unobserved.
	decodeEWMA float64
	// switchSecs bounds observed model-switch cost; known=false = unobserved.
	switchLo, switchHi float64
	switchKnown        bool
	// prefillSecs bounds observed uncached prefill cost
	// ((prompt - cached) / prefill_tps per row); known=false = unobserved.
	prefillLo, prefillHi float64
	prefillKnown         bool
}

// groupStat rolls one (model, card) telemetry group into rate/cost windows.
// model and card are opaque recorded identities (compared, never interpreted —
// INV-config-5): the chain-entry id and the recorded card identity must be the
// same opaque value for a join to exist; a mismatched identity reports
// unobserved and the window fails open, never a guess.
func (e *Estimator) groupStat(model, card string) groupStat {
	e.fresh()
	key := [2]string{model, card}
	if st, ok := e.groupM[key]; ok {
		return st
	}
	st := e.groupStatRead(model, card)
	if e.groupM == nil {
		e.groupM = map[[2]string]groupStat{}
	}
	e.groupM[key] = st
	return st
}

func (e *Estimator) groupStatRead(model, card string) groupStat {
	e.storeReads++
	rows, err := e.q.store.recentTelemetry(model, card)
	if err != nil {
		return groupStat{} // fail open: unreadable store => unobserved
	}
	var st groupStat
	// Newest first from the store; the EWMA folds oldest -> newest so the
	// newest sample carries weight RateEWMAAlpha.
	for i := len(rows) - 1; i >= 0; i-- {
		t := rows[i].Timings
		if t == nil {
			continue // the unknown record: no measurement, never a zero sample
		}
		if t.DecodeTPS > 0 {
			if st.decodeEWMA == 0 {
				st.decodeEWMA = t.DecodeTPS
			} else {
				st.decodeEWMA = RateEWMAAlpha*t.DecodeTPS + (1-RateEWMAAlpha)*st.decodeEWMA
			}
			st.rows++
		}
		if t.SwitchMs > 0 {
			s := t.SwitchMs / 1000.0
			if !st.switchKnown {
				st.switchLo, st.switchHi, st.switchKnown = s, s, true
			} else {
				st.switchLo = math.Min(st.switchLo, s)
				st.switchHi = math.Max(st.switchHi, s)
			}
			st.rows++
		}
		// Observed uncached prefill cost: the spec's own formula
		// (prompt - cached) / prefill_tps per row. A row without a usable
		// rate or prompt count is not an observation (its zeros read as
		// unreported).
		if t.PrefillTPS > 0 && t.PromptTokens > 0 {
			p := float64(t.PromptTokens-t.CachedTokens) / t.PrefillTPS
			if !st.prefillKnown {
				st.prefillLo, st.prefillHi, st.prefillKnown = p, p, true
			} else {
				st.prefillLo = math.Min(st.prefillLo, p)
				st.prefillHi = math.Max(st.prefillHi, p)
			}
			st.rows++
		}
	}
	return st
}

// cardRows returns the stored generations recorded for one entry's card
// identity (any model), newest first — the residency evidence the KV
// inference reads. It is defined here (the E2 packet's owned surface) and
// reuses the store's frozen column order and row scanner; it adds no schema.
func (s *store) telemetryForCard(card string) ([]TelemetryRecord, error) {
	// The ledger follows its own revision (telemRev, A4c, K6): only a
	// telemetry write or the retention prune moves it, never a job-row write.
	g := s.telemRev.Load()
	s.mu.Lock()
	if s.telemGen == g {
		if out, ok := s.telemCards[card]; ok {
			s.mu.Unlock()
			return out, nil
		}
	}
	s.mu.Unlock()
	out, err := s.telemetryForCardRead(card)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.telemGen != g || s.telemCards == nil {
		s.telemGen, s.telemCards = g, map[string][]TelemetryRecord{}
	}
	s.telemCards[card] = out
	s.mu.Unlock()
	return out, nil
}

func (s *store) telemetryForCardRead(card string) ([]TelemetryRecord, error) {
	rows, err := s.db.Query(`SELECT `+telemetryColumns+` FROM job_telemetry
		WHERE card IS ? ORDER BY rowid DESC`, nullStringArg(card))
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

// cardRows reads the entry's generations newest first (measurements only).
func (e *Estimator) cardRows(entry string) []TelemetryRecord {
	e.fresh()
	if out, ok := e.cardRowsM[entry]; ok {
		return out
	}
	e.storeReads++
	rows, err := e.q.store.telemetryForCard(entry)
	var out []TelemetryRecord
	if err == nil { // fail open: unknown residency => default cold
		out = make([]TelemetryRecord, 0, len(rows))
		for _, r := range rows {
			if r.Timings != nil {
				out = append(out, r)
			}
		}
	}
	if e.cardRowsM == nil {
		e.cardRowsM = map[string][]TelemetryRecord{}
	}
	e.cardRowsM[entry] = out
	return out
}

// modelOf resolves the job's model identity: the explicit named model
// (INV-queue-14) or the persona's model binding (config data, never a
// hardcoded label).
func (e *Estimator) modelOf(j Job) string {
	if j.NamedModel != "" {
		return j.NamedModel
	}
	if p, ok := e.q.reg.Persona(j.Persona); ok {
		return p.Model()
	}
	return ""
}

// inferKV infers the waiting job's KV class on one entry (D20 §3.3). It is
// ALWAYS inference — the returned source is KVClassSourceInferred and the UI
// must show it as such. Default = cold.
func (e *Estimator) inferKV(j Job, entry string) (class, source string) {
	source = KVClassSourceInferred
	model := e.modelOf(j)
	if model == "" || entry == "" {
		// No model identity, or no entry to infer residency ON (a legacy
		// chainless job): default cold. A missing identity must never join
		// the no-identity telemetry group by accident.
		return wire.KVClassCold, source
	}
	// A job whose runtime on the entry is not the one reported loaded there
	// has no cache there: the card swaps before it runs, so it is cold
	// whatever the entry served last. The telemetry below cannot see an
	// external grant and a restore of the resident between its newest
	// generation and now (INV-queue-23: the KV class must not lift the last
	// served runtime's job over the loaded runtime's work once per such
	// event). Nothing reported loaded, or a job that runs whatever is loaded,
	// leaves the inference to the telemetry.
	if loaded := e.q.order.profiles.EntryProfile(entry); loaded != "" && e.q.order.runtimeOn != nil {
		if rt := e.q.order.runtimeOn(j, entry); rt != "" && rt != loaded {
			return wire.KVClassCold, source
		}
	}
	rows := e.cardRows(entry)
	if len(rows) == 0 {
		return wire.KVClassCold, source // default cold: no residency evidence
	}
	// warm: a continuation expectation is live within its grace and the
	// entry's last generation served the same model. The grace is a FACT
	// (the continuation Snapshot's grace_remaining_seconds); the estimator
	// never extends it.
	g := e.grace()
	if g.Known && g.ToolFollowupExpected && g.GraceRemainingSecs > 0 && rows[0].Timings.Model == model {
		return wire.KVClassWarm, source
	}
	// parked: the entry's newest cached-token generation (the RAM-pool
	// restore evidence) is the job's model, nothing newer shows eviction
	// pressure (a cold start) or a different model (the card switched away),
	// and that generation had cached_tokens > 0.
	for i, r := range rows {
		if r.Timings.CachedTokens <= 0 {
			continue
		}
		if r.Timings.Model != model {
			return wire.KVClassCold, source
		}
		for _, newer := range rows[:i] {
			if newer.Timings.KVClassAtStart == wire.KVClassCold || newer.Timings.Model != model {
				return wire.KVClassCold, source
			}
		}
		return wire.KVClassParked, source
	}
	return wire.KVClassCold, source
}

// startup is the BIMODAL startup cost window for one (job, entry) pair
// (D20 §3.5): warm -> 0-3 s; parked -> 1-5 s; cold/cross-model ->
// switch_ms + (prompt - cached)/prefill_tps, from observations where they
// exist and from the measured priors (earliest side only) where they do not.
// A startup needing a RAM reload (parked/cold) additionally serializes
// behind the global host-RAM mutex remainder the arbiter seam reports
// (INV-arbiter-12, D20 §3.4) — modeled as an additive [0, r] widening.
func (e *Estimator) startup(j Job, entry string) Window {
	class, _ := e.inferKV(j, entry)
	f := e.claimable(entry)
	switch class {
	case wire.KVClassWarm:
		return KnownWindow(WarmStartupMinSecs, WarmStartupMaxSecs)
	case wire.KVClassParked:
		w := KnownWindow(ParkedStartupMinSecs, ParkedStartupMaxSecs)
		if f.Known {
			w = w.WidenBy(f.HostRAMBusySecs)
		}
		return w
	default: // cold / cross-model
		st := e.groupStat(e.modelOf(j), entry)
		w := KnownWindow(0, 0)
		// switch term
		if st.switchKnown {
			w = w.Add(KnownWindow(st.switchLo, st.switchHi))
		} else {
			w = w.AddUnobserved(e.params.SwitchCostMs / 1000.0)
		}
		// prefill term
		if st.prefillKnown {
			w = w.Add(KnownWindow(st.prefillLo, st.prefillHi))
		} else {
			w = w.AddUnobserved(e.params.UncachedPromptTokensPrior / e.params.PrefillTPSPrior)
		}
		if f.Known {
			w = w.WidenBy(f.HostRAMBusySecs)
		}
		return w
	}
}

// estDuration is the duration window of one job (D20 §3.5):
//
//   - running: generated_so_far / decode_tps (live facts; a degenerate window
//     because every input is a measured live number). Unobserved progress
//     widens to the persona's completion history and then to unknown.
//   - queued: a WINDOW from the persona's completion history clamped to
//     max_tokens (U6: no pre-execution budget exists — the clamp is a
//     ceiling, not knowledge). No history and no basis = unknown.
//
// entry selects the rate group the job would run against.
func (e *Estimator) estDuration(j Job, entry string) Window {
	if j.Status == StatusRunning {
		p := e.progress(j.JobID)
		if p.Known {
			st := e.groupStat(e.modelOf(j), entry)
			if st.decodeEWMA > 0 {
				v := float64(p.GeneratedTokens) / st.decodeEWMA
				return KnownWindow(v, v)
			}
			// Rate unobserved: the measured card range seeds the earliest
			// side only (fastest measured rate); no observed bound exists
			// for the latest side.
			return Window{
				Earliest:    float64(p.GeneratedTokens) / e.params.DecodeTPSMeasuredMax,
				LatestKnown: false,
			}
		}
		// No live progress: fall through to the persona history (a widening).
	}
	return e.personaDuration(j, entry)
}

// --- P1 measured-residency cost feed (plan §P1, "the big economic win") ---
//
// The RESIDENCY concept (decision O21 carry-forward,
// /tmp/opencode/audits/D5-mg3-lease-ownership.md): mg3 split
// RESERVATION (the actor-owned lease) from RESIDENCY — system-owned warm/KV
// state that intentionally survives lease end ("expiring queue ownership does
// not unload healthy idle residency", the original arbiter:686-695).
// The incumbent this feed measures is the RESIDENCY (the session whose KV
// context the entry last served and whose expected re-prefill a displacement
// would trigger), never a lease row. mg3 conflates reservation and residency
// in its lease; the queue's P1 rank/defer reads this residency notion.
//
// This surface is MEASURED FACT, not prediction: the expected re-prefill cost
// of displacing one session's resident context is its prompt size at its own
// EWMA prefill rate, both read from the INV-execution-13 telemetry ledger (the
// authoritative rate source). It is NOT one of the estimator's windows and not
// an estimate of any queued job's duration: the INV-queue-16 advisory rule
// keeps those out of dispatch (the T2 purity pins), while the ordering reads
// this measured residency cost directly, below affinity (ordering.go's
// residency tier; the INV-queue-16 amendment in docs/contracts/queue.md).
//
// Every value fails open: no measurement, no identity, or an unreadable store
// reads UNKNOWN — the rank term goes neutral and no policy hold fires. There
// is no prior and no default cost (failures.md root 4: a default that hides
// failure would silently invent displacement economics).
//
// The measured asymmetry this feed exists for (2026-11-01 audit,
// /tmp/opencode/audits/kv-canary-watch.log): a displaced-prompt swap costs
// ≈1.3 ms per prompt token — a 21-29K-token resume measured 27-30s of prefill
// against 0.5-1.6s for a 40-759-token resume, and one active eviction (17,591
// tok, cached=0) cost 16.5s full recompute.

// ResidencyCost is one session's measured expected re-prefill cost — the
// re-prefill its displaced prompt would trigger on the next resume.
type ResidencyCost struct {
	// Session is the resident session identity ("" = unidentifiable).
	Session string
	// PromptTokens is the session's newest measured prompt size: its current
	// resident context (contexts grow per turn; the newest observation is the
	// size a displacement would throw away).
	PromptTokens int64
	// PrefillTPSEWMA is the session's per-session EWMA prefill rate
	// (RateEWMAAlpha = 0.3, folded oldest -> newest over its measured
	// generations so the newest sample carries the alpha weight).
	PrefillTPSEWMA float64
	// CostMs is the expected re-prefill of the displaced prompt in
	// milliseconds: prompt_tokens / prefill_tps * 1000 — the ms-per-token
	// rate (1000/prefill_tps) times the resident prompt size. The plan's
	// "measured prefill_tps × prompt_tokens" reads in these units: 25,000
	// tok at ~925 tok/s ≈ 27,000 ms, the measured 27s class.
	CostMs float64
	// Known false = no usable measurement (rate or size unobserved, or the
	// identity unresolvable): the cost is UNKNOWN — never a zero, never a
	// prior, never a magic default.
	Known bool
	// Priority is the incumbent session's strongest admitted priority
	// (numerically lowest across its job rows; 0 = unknown) — an identity
	// fact from the jobs ledger, not a measurement: the sole-P1 chain hold
	// (ordering.go residencyDeferred, operator rule 2026-11-01) reads it.
	Priority int
	// LastActive is the incumbent session's latest job activity (queued or
	// finished, unix seconds; 0 = unknown) — the chain-liveness signal for
	// the same hold: a sole P1 chain keeps its KV hot the entire run.
	LastActive float64
}

// sessionResidency folds one session's measured generations into its expected
// re-prefill cost. rows must be OLDEST FIRST (telemetryForSession's order):
// the EWMA folds in observation order so the newest sample carries
// RateEWMAAlpha. The prompt size is the NEWEST measured size (rows are oldest
// first, so the last seen wins). Rows without measurements (the unknown
// record, Timings nil) and unreported rates (PrefillTPS <= 0) are skipped as
// unreported — never averaged in as zeros (the groupStat convention).
func sessionResidency(rows []TelemetryRecord) ResidencyCost {
	var out ResidencyCost
	for i := range rows {
		t := rows[i].Timings
		if t == nil {
			continue // the unknown record: no measurement, never a zero sample
		}
		if t.PrefillTPS > 0 {
			if out.PrefillTPSEWMA == 0 {
				out.PrefillTPSEWMA = t.PrefillTPS // single sample seeds the EWMA
			} else {
				out.PrefillTPSEWMA = RateEWMAAlpha*t.PrefillTPS + (1-RateEWMAAlpha)*out.PrefillTPSEWMA
			}
		}
		if t.PromptTokens > 0 {
			out.PromptTokens = t.PromptTokens
		}
	}
	if out.PrefillTPSEWMA <= 0 || out.PromptTokens <= 0 {
		return ResidencyCost{PromptTokens: out.PromptTokens, PrefillTPSEWMA: out.PrefillTPSEWMA}
	}
	out.Known = true
	out.CostMs = float64(out.PromptTokens) / out.PrefillTPSEWMA * 1000
	return out
}

// telemetryForSession returns one session's measured generations OLDEST FIRST
// (the EWMA fold order) — the minimal read-side addition P1 needs. The
// job_telemetry rows carry no session column; the jobs row does, joined here
// on the job_id primary key (a telemetry row whose job row has aged out of the
// finished-row retention simply contributes nothing — the caller reads the
// gap as unknown). It reuses the store's frozen column order and row scanner
// (telemetryColumns / scanTelemetry) and adds no schema. A NULL/empty session
// selects exactly the no-identity group's rows — callers must never join an
// identified session to it (the inferKV rule).
func (s *store) telemetryForSession(session string) ([]TelemetryRecord, error) {
	rows, err := s.db.Query(`SELECT `+telemetryColumns+` FROM job_telemetry
		WHERE job_id IN (SELECT job_id FROM jobs WHERE session_id IS ?)
		ORDER BY rowid ASC`, nullStringArg(session))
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

// measuredPromptOf returns one session's MEASURED prompt size from its newest
// recorded generation (the shadow budget gate's charge source): the session's
// newest measured prompt_tokens across its recorded generations. ok is false
// on ANY unknown — no recorded generation, no measurement — and the caller
// falls back to the persona ceiling (the fail-safe direction the fit gate
// uses: unknown never gates). The lookup is memoized per session on the
// telemetry revision (the card cache's own revision): between telemetry
// writes the ledger is unchanged and the read is a map hit. An identified
// session never joins the no-identity group (the inferKV rule).
func (s *store) measuredPromptOf(sess string) (int64, bool) {
	if sess == "" {
		return 0, false
	}
	g := s.telemRev.Load()
	s.mu.Lock()
	if s.measGen == g {
		if v, ok := s.measOK[sess]; ok {
			out := s.measPrompt[sess]
			s.mu.Unlock()
			return out, v
		}
		s.mu.Unlock()
	} else {
		s.mu.Unlock()
	}
	srows, err := s.telemetryForSession(sess)
	if err != nil {
		return 0, false
	}
	var measured int64
	for i := range srows { // OLDEST FIRST: the last measurement wins (the newest prompt size)
		t := srows[i].Timings
		if t == nil || t.PromptTokens <= 0 {
			continue
		}
		measured = t.PromptTokens
	}
	ok := measured > 0
	s.mu.Lock()
	if s.measGen != g || s.measPrompt == nil {
		s.measGen, s.measPrompt, s.measOK = g, map[string]int64{}, map[string]bool{}
	}
	s.measPrompt[sess], s.measOK[sess] = measured, ok
	s.mu.Unlock()
	return measured, ok
}

// sessionForJob returns the session recorded for one job row. ok is false when
// the row is gone (terminal retention may prune a finished job while its
// telemetry row survives): an unresolvable identity reads UNKNOWN, never "" as
// a real session.
func (s *store) sessionForJob(jobID string) (sess string, ok bool, err error) {
	var n sql.NullString
	if err := s.db.QueryRow(`SELECT session_id FROM jobs WHERE job_id=?`, jobID).Scan(&n); err != nil {
		if err == sql.ErrNoRows {
			return "", false, nil
		}
		return "", false, err
	}
	return nullString(n), true, nil
}

// residencyForEntry measures one chain entry's incumbent RESIDENCY: the
// session of the entry's newest recorded generation (the residency evidence
// the KV inference reads — telemetryForCard) and that session's expected
// re-prefill cost. Fail open at every step: no recorded generation, an
// unidentifiable incumbent (session-less job row, pruned job row), or an
// unmeasured cost reads an unknown ResidencyCost — the ordering then ranks
// neutral and never defers on it.
func (s *store) residencyForEntry(entry string) ResidencyCost {
	rows, err := s.telemetryForCard(entry)
	if err != nil || len(rows) == 0 {
		return ResidencyCost{} // no residency evidence at all
	}
	sess, ok, err := s.sessionForJob(rows[0].JobID)
	if err != nil || !ok || sess == "" {
		// Unknown identity: a missing identity must never join the
		// no-identity group by accident (the inferKV rule).
		return ResidencyCost{}
	}
	srows, err := s.telemetryForSession(sess)
	if err != nil {
		return ResidencyCost{}
	}
	out := sessionResidency(srows)
	out.Session = sess
	// The sole-P1 chain's liveness (operator rule 2026-11-01): priority and
	// last activity are jobs-ledger identity facts and populate the cost
	// surface even when no cost measurement exists.
	if p, la, ok := s.sessionActivity(sess); ok {
		out.Priority = p
		out.LastActive = la
		// The hold protects THIS entry's warm model: its liveness is the session's
		// latest activity HERE. Operator 2026-11-26 ("mg3 will not block card-2
		// over a card-1 job"): an OpenCode session that last used the card-2 at 11:39
		// and then worked on the card-1 kept the card-2's queue held for 20+ minutes,
		// because any activity of the session, on any card, counted.
		if laHere, ok := s.sessionActivityOn(sess, entry); ok {
			out.LastActive = laHere
		}
	}
	return out
}

// sessionActivity returns the session's strongest admitted priority
// (numerically lowest — P1 beats P2) and its latest job activity (the newest
// COALESCE(finished_ts, queued_ts), unix seconds). Identity facts from the
// jobs ledger; ok is false when the session has no job rows.
func (s *store) sessionActivity(session string) (prio int, lastActive float64, ok bool) {
	var p sql.NullInt64
	var la sql.NullFloat64
	err := s.db.QueryRow(`SELECT MIN(priority), MAX(COALESCE(finished_ts, queued_ts, updated_at))
		FROM jobs WHERE session_id IS ?`, nullStringArg(session)).Scan(&p, &la)
	if err != nil || !p.Valid || !la.Valid {
		return 0, 0, false
	}
	return int(p.Int64), la.Float64, true
}

// sessionActivityOn is the session's latest job activity on one entry (the
// newest COALESCE(finished_ts, queued_ts, updated_at) of its jobs that ran
// there); ok is false when none of its jobs ran on that entry.
func (s *store) sessionActivityOn(session, entry string) (lastActive float64, ok bool) {
	var la sql.NullFloat64
	err := s.db.QueryRow(`SELECT MAX(COALESCE(finished_ts, queued_ts, updated_at))
		FROM jobs WHERE session_id IS ? AND executed_entry = ?`, nullStringArg(session), entry).Scan(&la)
	if err != nil || !la.Valid {
		return 0, false
	}
	return la.Float64, true
}

// personaDuration is the queued-job duration window: the persona's recent
// completion history [min, max], with the upper bound clamped to
// MaxOutputTokens / decode_tps when a rate is observed (the budget clamp;
// U6). Unobserved rate leaves the upper bound unknown.
func (e *Estimator) personaDuration(j Job, entry string) Window {
	if _, seen := e.durOK[j.Persona]; !seen {
		rows, _ := e.rows()
		durs := completedDurations(rows, j.Persona)
		lo, hi := math.Inf(1), 0.0
		for _, d := range durs {
			lo = math.Min(lo, d)
			hi = math.Max(hi, d)
		}
		if e.durOK == nil {
			e.durOK, e.durM = map[string]bool{}, map[string][2]float64{}
		}
		e.durOK[j.Persona], e.durM[j.Persona] = len(durs) > 0, [2]float64{lo, hi}
	}
	if !e.durOK[j.Persona] {
		return UnknownWindow()
	}
	lo, hi := e.durM[j.Persona][0], e.durM[j.Persona][1]
	st := e.groupStat(e.modelOf(j), entry)
	if st.decodeEWMA <= 0 {
		// Unobserved rate: history bounds the earliest side only.
		return Window{Earliest: lo, LatestKnown: false}
	}
	clamp := float64(e.params.MaxOutputTokens) / st.decodeEWMA
	if hi > clamp {
		hi = clamp
	}
	return KnownWindow(lo, hi)
}
