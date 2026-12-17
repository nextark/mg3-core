package queue

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// Context fit (INV-queue-15's fit clause; operator 2026-12-01 "skip if
// doesn't fit").
//
// Measured 2026-12-01: persona-m-mind's chain ends on remote-device-b (model-d, a 32768
// window) and its prompts run to ~180k tokens with no max_tokens. In 24 h device-b
// served 74 of its jobs and produced ONE useful answer: 43 ran into the end
// of the window (finish_reason length, empty content), 28 failed at the
// execution side's context check, 2 were empty tool calls. The walk offered
// every free entry whatever the job's size.
//
// The invariant: a chain entry is offered a job only if the job FITS it,
//
//	need(j) = prompt_estimate(j) + output_reserve(j) <= context(j, entry)
//
// A non-fitting entry is skipped like any per-entry deferral (the walk goes
// on; the job keeps its place and age) and named `context_fit_deferred`.
// When prompt + reserve fits no entry even at the chain's largest context, the
// reserve (a measured preference) yields: the job goes only to the largest
// window. A job whose PROMPT alone exceeds every entry's largest registered
// context can never run: it fails at once with the typed
// `context_length_exceeded` error naming the figures, never waits forever.
//
//   - prompt_estimate: wire.EstimatePromptTokens at admission, on the row
//     (Job.PromptEstimate). 0 (a legacy row, an unreadable payload) is
//     unknown: the job is never gated.
//   - output_reserve: the request's declared max_completion_tokens /
//     max_tokens (Job.MaxOutputTokens), else the MAX generated_tokens of the
//     persona's completion-history window (recentCompleted, the rows the
//     duration windows read; their job_telemetry rows). No history reserves
//     0: the fit is prompt-only.
//   - context(j, entry): a card runs the job's runtime there (runtimeOn: the
//     named model, the chain pin, the persona's binding) at that model's
//     context; a job that runs whatever is loaded reads the loaded model,
//     else the resident. A remote slot serves the job's named profile if the
//     slot registers it, else the profile it reports loaded, else its
//     declared one. Its largest ("can it ever fit") is the same for a fixed
//     runtime, else the max over the card's serve set / the slot's profiles.
//     An unknown context (0) is never gated and never proves "never fits".
//
// A fit-skip is not an offer and not a run outcome: it never reaches the
// INV-queue-18 source breaker or the INV-queue-25 entry breaker. The prompt
// failure for a job that fits nowhere is the typed hard refusal and counts
// there exactly like the execution side's own context refusal.

// fitContexts answers the job's context on an entry now (given what the
// entry reports loaded) and the largest it could ever be served there.
type fitContexts func(j Job, entry, loaded string) (now, ever int)

// fitGate is the queue's fit state: the context seam and the memoized
// per-persona output reserve.
type fitGate struct {
	st       *store
	contexts fitContexts
	mu       sync.Mutex
	key      [2]uint64 // (rowsRev, telemRev) the memo was built at
	reserves map[string]int
}

func newFitGate(st *store, contexts fitContexts) *fitGate {
	return &fitGate{st: st, contexts: contexts}
}

// registryContexts is the production context seam: config truth only.
func registryContexts(reg *config.Registry, runtimeOn func(Job, string) string) fitContexts {
	modelCtx := func(key string) int {
		if m, ok := reg.Model(key); ok {
			return m.Context()
		}
		return 0
	}
	// The job's persona hard context ceiling (operator 2026-12-05): when the
	// persona declares max_context, IT is the admission cap — a session needing
	// more is refused by this same gate (INV-queue-15), never run. Two personas
	// on one model carry different ceilings (a 512K lane and a 256K lane over
	// the same engine), so the cap is a persona fact read here, not a model one.
	// Absent (0) = not set: the runtime's default route ceiling is the cap, else
	// the model's own context, exactly as before.
	personaCap := func(j Job) int {
		if p, ok := reg.Persona(j.Persona); ok {
			return p.MaxContext()
		}
		return 0
	}
	// The runtime's default route ceiling (operator 2026-12-06): when a runtime
	// reserves its top context for one canonical coder (the 512K Model-Q4 lane), it
	// declares default_route_context, and EVERY route that omits max_context is
	// capped at it instead of inheriting the full context. The canonical coder
	// keeps its ceiling by declaring max_context; it is never capped by this.
	// Absent (0) = no runtime-level cap: the model's own context is the cap.
	defaultRouteCap := func(key string) int {
		if m, ok := reg.Model(key); ok {
			return m.DefaultRouteContext()
		}
		return 0
	}
	// capped is the model's context, lowered to the job's persona ceiling when
	// the persona declares one, else to the runtime's default route ceiling when
	// the runtime declares one. Both figures of a card entry go through it, so
	// the fit gate and the "can it ever fit" refusal both honour the cap.
	capped := func(j Job, key string) int {
		n := modelCtx(key)
		cap := personaCap(j)
		if cap == 0 {
			cap = defaultRouteCap(key)
		}
		if cap > 0 && (n == 0 || cap < n) {
			return cap
		}
		return n
	}
	return func(j Job, entry, loaded string) (int, int) {
		if c, ok := reg.Card(entry); ok {
			if rt := runtimeOn(j, entry); rt != "" {
				n := capped(j, rt)
				return n, n
			}
			ever := 0
			for _, k := range c.ServeSet() {
				ever = max(ever, capped(j, k))
			}
			now := capped(j, loaded)
			if now == 0 {
				now = capped(j, c.ResidentModelKey())
			}
			return now, ever
		}
		s, ok := reg.Slot(entry)
		if !ok {
			return 0, 0
		}
		profiles := s.Profiles()
		if len(profiles) == 0 {
			n := capped(j, s.Model())
			return n, n
		}
		if p, ok := profiles[j.NamedModel]; ok {
			n := p.ContextTokens()
			if cap := personaCap(j); cap > 0 && (n == 0 || cap < n) {
				n = cap
			}
			return n, n
		}
		ever := 0
		for _, p := range profiles {
			ever = max(ever, p.ContextTokens())
		}
		if cap := personaCap(j); cap > 0 && (ever == 0 || cap < ever) {
			ever = cap
		}
		p, ok := profiles[loaded]
		if !ok {
			p, ok = profiles[s.Model()]
		}
		if !ok {
			return 0, ever
		}
		n := p.ContextTokens()
		if cap := personaCap(j); cap > 0 && (n == 0 || cap < n) {
			n = cap
		}
		return n, ever
	}
}

// reserve is the job's output reserve: its declared budget, else the
// persona's largest observed completion in the history window, else 0.
func (f *fitGate) reserve(j Job) int {
	if j.MaxOutputTokens > 0 {
		return j.MaxOutputTokens
	}
	key := [2]uint64{f.st.rowsRev.Load(), f.st.telemRev.Load()}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reserves == nil || f.key != key {
		f.key, f.reserves = key, map[string]int{}
	}
	if r, ok := f.reserves[j.Persona]; ok {
		return r
	}
	r := 0
	rows, err := f.st.listAllCached()
	if err == nil {
		gen, gerr := f.st.generatedTokens(recentCompleted(rows, j.Persona))
		if gerr == nil {
			for _, g := range gen {
				r = max(r, g)
			}
		}
	}
	f.reserves[j.Persona] = r
	return r
}

// generatedTokens reads the recorded generated_tokens of the given jobs
// (a NULL — the unknown record — is no observation).
func (s *store) generatedTokens(jobs []Job) ([]int, error) {
	if len(jobs) == 0 {
		return nil, nil
	}
	ids := make([]any, len(jobs))
	for i, j := range jobs {
		ids[i] = j.JobID
	}
	rows, err := s.db.Query(`SELECT generated_tokens FROM job_telemetry
		WHERE generated_tokens IS NOT NULL AND job_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// fitNeed is the job's need (estimate + reserve) and reserve; ok is false
// when the job has no estimate (never gated).
func (o *priorityOrderer) fitNeed(j Job) (need, reserve int, ok bool) {
	if o.fit == nil || j.PromptEstimate <= 0 {
		return 0, 0, false
	}
	reserve = o.fit.reserve(j)
	return j.PromptEstimate + reserve, reserve, true
}

// fitsOn reports whether the job fits the entry now. Unknown estimate or
// unknown context: it fits (the gate does not guess).
//
// The prompt is a hard bound, the reserve a measured preference: when
// prompt + reserve fits no entry of the chain even at its largest context
// (one runaway completion in the history can set that reserve), the reserve
// yields to the room there is — the job goes only to an entry serving the
// chain's largest context, never to the first entry that merely holds the
// prompt (that is the device-b failure this gate exists for).
func (o *priorityOrderer) fitsOn(j Job, entry string) bool {
	need, _, ok := o.fitNeed(j)
	if !ok {
		return true
	}
	now, _ := o.fit.contexts(j, entry, o.profiles.EntryProfile(entry))
	if now <= 0 || need <= now {
		return true
	}
	largest, known := o.largestContext(j)
	return known && need > largest && now == largest && j.PromptEstimate <= now
}

// largestContext is the largest context any entry of the job's chain could
// serve it at; known is false when an entry's context is unknown or the
// chain is empty.
func (o *priorityOrderer) largestContext(j Job) (largest int, known bool) {
	entries := o.chainsFor(j)
	for _, e := range entries {
		_, ever := o.fit.contexts(j, e, "")
		if ever <= 0 {
			return 0, false
		}
		largest = max(largest, ever)
	}
	return largest, len(entries) > 0
}

// unfitJob is a job that fits no entry of its chain at any context it could
// be served at: the pass fails it.
type unfitJob struct {
	job                    Job
	need, reserve, largest int
}

// neverFits reports whether the job can never run on its chain: its PROMPT
// alone exceeds every entry's largest context (the reserve never fails a
// job — fitsOn lets it yield). Every entry's largest context must be known.
func (o *priorityOrderer) neverFits(j Job) (unfitJob, bool) {
	need, reserve, ok := o.fitNeed(j)
	if !ok {
		return unfitJob{}, false
	}
	largest, known := o.largestContext(j)
	if !known || j.PromptEstimate <= largest {
		return unfitJob{}, false
	}
	return unfitJob{job: j, need: need, reserve: reserve, largest: largest}, true
}

// failUnfit fails each job the pass proved can never fit, under its claim
// (a peer lane offering it at the same moment keeps it). A lost terminal
// race is not an error: the row already moved.
func (q *Queue) failUnfit(unfit []unfitJob) {
	for _, u := range unfit {
		if !q.claimJob(u.job.JobID) {
			continue
		}
		msg := fmt.Sprintf("prompt estimate %d tokens exceeds the largest context %d of every chain entry (output reserve %d not counted)",
			u.job.PromptEstimate, u.largest, u.reserve)
		if _, err := q.Fail(u.job.JobID, wire.CodeContextLength, msg); err == nil {
			log.Printf("dispatch_fit_fail job=%s persona=%s estimate=%d reserve=%d largest_context=%d",
				u.job.JobID, u.job.Persona, u.job.PromptEstimate, u.reserve, u.largest)
		}
		q.releaseClaim(u.job.JobID)
	}
}
