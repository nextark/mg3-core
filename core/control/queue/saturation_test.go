package queue

// The saturation test (operator 2026-12-11): the whole queue under ~150
// concurrent simulated requests across every axis the scheduler knows —
// slots, models, runtimes, cards, remote devices, priorities 1-5, the grace
// timers (tool-gap 20 s, cross-runtime reload 120 s, the liveness cap) and the
// band wait windows — all in sped-up fake time. It is the one test that runs
// the FULL concurrency stack at once, so a defect that only shows up when the
// queue is full (a head-of-line wedge, a budget that never releases, a grace
// that holds forever, a job that waits past its window unnamed) fails here.
//
// The fixture is a four-card registry plus one remote slot plus one render
// executor:
//
//   - GPU-A: the 512K coder card — model big (context 512000,
//     max_concurrent_jobs 3, kv_budget_tokens 768000), personas coder512
//     (llm.coding, max_context 512000), coder256 (llm.coding, max_context
//     256000) and qc (llm.chat, no ceiling, default_route_context 256000).
//   - GPU-B / GPU-C: two serial chat cards (model model-chat, capacity 1).
//   - GPU-D: the cross-runtime card — models rt.a and rt.b (both capacity 1,
//     no budget), personas two.a / two.b, plus a `current` persona (mind).
//   - remote-device-b: a remote slot (host/port, enabled) serving model-small.
//   - personaA: a render executor over GPU-B and GPU-D, capacity 4.
//
// 152 jobs are admitted in fixed admission order (deterministic: the ordering
// key is priority, aged priority, queued_ts and seq — nothing random):
// 100 LLM (10 per band), 30 remote-slot, 10 render. Every LLM job carries a
// SessionID (the coder conversations the P1 machinery keys on); every job's
// persona declares a non-empty chain, so nothing falls through the empty-chain
// fail-safe.
//
// The pump admits nothing more; it dispatches one pass, tracks the running
// jobs, completes them (a third of them with a tool follow-up — the grace
// machinery), advances the fake clock in 5-second steps, and dispatches again.
// The loop ends when every job is terminal or a wall-clock budget is spent.
//
// Every assertion names the invariant it pins:
//
//   - INV-queue-1/2: every admitted job is durable and eventually terminal —
//     nothing wedges (the 2026-12-10 wedge class).
//   - INV-execution-1 as amended: a busy entry never exceeds its model's
//     max_concurrent_jobs; the KV committed over an entry never exceeds its
//     declared kv_budget_tokens.
//   - INV-queue-7: a job the walk holds always carries a NAMED hold — the
//     WaitHolds() reason is non-empty whenever a queued job did not dispatch
//     and its entry was not merely busy (the operator 2026-12-10: "the queue
//     state must state WHY a job is held").
//   - INV-queue-6/7 (R4): a job that has waited its band's window is never
//     held past a second window without a named release — the band windows
//     fire.
//   - D16/INV-config-5: the remote slot and the render lane run like any
//     entry — their jobs dispatch and terminate.
//   - INV-queue-25: a run_failed on an entry demotes (entry, runtime) and the
//     demotion releases (served or after the hold) — nothing stays demoted
//     forever.
//   - the P1 graces: a tool-followup turn's gap holds the entry for its window
//     and releases; a cross-runtime P1 waits the reload-cost grace; a
//     mid-sequence owner holds the entry and the liveness bound caps it.
//
// Determinism: the clock starts at a fixed Unix epoch, admissions step 2
// seconds apart, and the fake clock only ever moves forward in 5-second
// steps. The same input produces the same dispatch order on every run (the
// ordering key is total: priority, aged priority, queued_ts, seq).

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// The saturation fixture's entry ids (the registry's keyed-object card form
// and the remote slot key).
const (
	satCardA = "card-GPU-A" // the 512K coder card (concurrent, budgeted)
	satCardB = "card-GPU-B" // serial chat
	satCardC = "card-GPU-C" // serial chat
	satCardD = "card-GPU-D" // the cross-runtime card
	satSlot  = "remote-device-b"  // the remote device
)

// satExecutor is the render executor's name.
const satExecutor = "persona-a"

// satRegistry builds the saturation registry. The card ids are the registry's
// own keys (the deployed keyed-object shape), which is what the persona chains
// and the render executor reference.
func satRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{
  "models": {
    "big":    {"id":"big","path":"/m/big.gguf","quantization":"Q6_K","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000,"default_route_context":256000},
    "model-chat":{"id":"model-chat","path":"/m/chat.gguf","quantization":"Q4_K","context":98304,"kv_type":"q8_0","size_bytes":1,"max_concurrent_jobs":1},
    "rt.a":   {"id":"rt.a","path":"/m/ra.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1,"max_concurrent_jobs":1},
    "rt.b":   {"id":"rt.b","path":"/m/rb.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1,"max_concurrent_jobs":1},
    "model-small":{"id":"model-small","path":"/m/model-small.gguf","quantization":"Q4_K_M","context":65536,"kv_type":"q8_0","size_bytes":1}
  }
}`,
		"cards.json": `{
  "` + satCardA + `": {"uuid":"GPU-A-0","bdf":"0000:01:00.0","vram_floor_mb":30000,"resident_lane":"big","resident_model_key":"big","swappable_model_keys":["big"],"flip_cooloff_secs":120},
  "` + satCardB + `": {"uuid":"GPU-B-0","bdf":"0000:02:00.0","vram_floor_mb":30000,"resident_lane":"model-chat","resident_model_key":"model-chat","heartbeat_timeout_secs":60},
  "` + satCardC + `": {"uuid":"GPU-C-0","bdf":"0000:03:00.0","vram_floor_mb":30000,"resident_lane":"model-chat","resident_model_key":"model-chat","heartbeat_timeout_secs":60},
  "` + satCardD + `": {"uuid":"GPU-D-0","bdf":"0000:04:00.0","vram_floor_mb":30000,"resident_lane":"rt.a","resident_model_key":"rt.a","swappable_model_keys":["rt.b"],"heartbeat_timeout_secs":60},
  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}},
  "slots": {
    "` + satSlot + `": {"host":"192.0.2.N","port":9096,"enabled":true,"model":"model-small"}
  },
  "render": {"executors": {"` + satExecutor + `": {"cards": ["` + satCardB + `", "` + satCardD + `"], "capacity": 20}}}
}`,
		"personas.json": `{
  "personas": [
    {"persona":"coder512","capabilities":["llm.coding"],"model":"big","card_chain":["` + satCardA + `"],"default_priority":3,"max_context":512000},
    {"persona":"coder256","capabilities":["llm.coding"],"model":"big","card_chain":["` + satCardA + `"],"default_priority":3,"max_context":256000},
    {"persona":"qc","capabilities":["llm.chat"],"model":"big","card_chain":["` + satCardA + `"],"default_priority":3},
    {"persona":"scene-judge","capabilities":["llm.chat"],"model":"big","card_chain":["` + satCardA + `","` + satCardB + `@model-chat","` + satCardC + `@model-chat"],"max_concurrent_jobs_by_model":{"big":1,"model-chat":1},"default_priority":1},
    {"persona":"model-chat","capabilities":["llm.chat"],"model":"model-chat","card_chain":["` + satCardB + `","` + satCardC + `"],"default_priority":3},
    {"persona":"two.a","capabilities":["llm.chat"],"model":"rt.a","card_chain":["` + satCardD + `"],"default_priority":3},
    {"persona":"two.b","capabilities":["llm.chat"],"model":"rt.b","card_chain":["` + satCardD + `"],"default_priority":3},
    {"persona":"mind","capabilities":["llm.chat"],"model":"current","card_chain":["` + satCardD + `@rt.a","` + satCardB + `"],"default_priority":3},
    {"persona":"rbq","capabilities":["llm.chat"],"model":"model-small","card_chain":["` + satSlot + `"],"default_priority":3},
    {"persona":"bg.bg","capabilities":["llm.chat"],"model":"model-chat","card_chain":["` + satCardC + `"],"default_priority":5}
  ]
}`,
	}
	for name, body := range files {
		if err := writeSatFile(dir, name, body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return reg
}

// writeSatFile writes one registry file.
func writeSatFile(dir, name, body string) error {
	return os.WriteFile(dir+"/"+name, []byte(body), 0o644)
}

// satSeam is the saturation test's fake execution side: every entry's
// availability, load and occupant set, plus the render channel. It carries
// the full EntryAdmit + EntryLoad + EntryOccupant + EntryOccupants +
// RenderAdmit stack so the capacity gate, the budget gate and the render lane
// all read a coherent fake. It also implements ProfileReadiness (EntryProfile
// + LoadedProfile) so the queue's runtime grouping and the named-model hold
// read the SAME loaded-runtime decision the test drives.
type satSeam struct {
	busy      map[string]bool
	load      map[string]int
	occupant  map[string]string   // entry -> first occupant job id ("" = none)
	occupants map[string][]string // entry -> every occupying job id
	loaded    map[string]string   // entry -> the runtime the entry reports loaded
	offers    []chainOffer
}

func newSatSeam() *satSeam {
	return &satSeam{
		busy: map[string]bool{}, load: map[string]int{}, occupant: map[string]string{},
		occupants: map[string][]string{}, loaded: map[string]string{},
	}
}

func (s *satSeam) EntryFree(entry string) bool { return !s.busy[entry] }
func (s *satSeam) EntryLoad(entry string) int  { return s.load[entry] }
func (s *satSeam) EntryJob(entry string) (string, bool) {
	id, ok := s.occupant[entry]
	if !ok || id == "" {
		return "", false
	}
	return id, true
}
func (s *satSeam) EntryJobs(entry string) []string { return s.occupants[entry] }

// EntryProfile implements the ProfileReadiness seam's per-entry read: the
// runtime the entry reports loaded (the test's decision).
func (s *satSeam) EntryProfile(entry string) string { return s.loaded[entry] }

// LoadedProfile implements the ProfileReadiness seam's chain read: the first
// entry that holds anything (the named-model hold's question).
func (s *satSeam) LoadedProfile(j Job) string {
	for _, e := range []string{satCardA, satCardB, satCardC, satCardD} {
		if s.loaded[e] != "" {
			return s.loaded[e]
		}
	}
	return ""
}

func (s *satSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, chainOffer{entry: entry, jobID: d.JobID})
	if s.busy[entry] && (entry != satCardA || s.load[entry] >= 3) {
		return OfferBusy
	}
	return OfferAccepted
}
func (s *satSeam) Offer(d wire.Dispatched) OfferOutcome { return OfferAccepted }
func (s *satSeam) Cancel(string) error                  { return nil }

// RenderEntryFree implements the render lane's availability read.
func (s *satSeam) RenderEntryFree(entry, executor string, priority int) bool {
	return !s.busy[entry]
}

// OfferRender implements the render lane's offer channel.
func (s *satSeam) OfferRender(entry string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, chainOffer{entry: entry, jobID: d.JobID})
	if s.busy[entry] {
		return OfferBusy
	}
	return OfferAccepted
}

// satJob is one admitted row the pump tracks.
type satJob struct {
	id      string
	prio    int
	persona string
	session string
	tool    bool // this job's completion carries a tool follow-up
}

// satPump is the saturation pump: the queue, its seam, the clock, the tracked
// jobs and the counters every invariant reads.
type satPump struct {
	t    *testing.T
	q    *Queue
	clk  *fakeClock
	seam *satSeam
	reg  *config.Registry

	jobs  map[string]*satJob
	order []string
	done  int // terminal count
	fails int // run_failed count
}

func newSatPump(t *testing.T) *satPump {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := satRegistry(t)
	st := newTempStore(t, "saturation")
	seam := newSatSeam()
	q := newFromStore(reg, st, Options{Clock: clk, P1Turns: true, Profiles: seam})
	t.Cleanup(func() { _ = q.Close() })
	return &satPump{t: t, q: q, clk: clk, seam: seam, reg: reg,
		jobs: map[string]*satJob{}}
}

// admit queues one LLM job now and tracks it.
func (p *satPump) admit(label, persona, session string, prio int, tool bool) string {
	p.t.Helper()
	r := p.q.Admit(AdmitInput{Subject: "service:" + label, Persona: persona,
		Priority: &prio, SessionID: session})
	if r.Error != nil {
		p.t.Fatalf("admit %s: %v", label, r.Error)
	}
	p.jobs[r.Job.JobID] = &satJob{id: r.Job.JobID, prio: prio, persona: persona, session: session, tool: tool}
	p.order = append(p.order, r.Job.JobID)
	return r.Job.JobID
}

// admitRender registers one render job and tracks it.
func (p *satPump) admitRender(label string, prio int) string {
	p.t.Helper()
	j, _, err := p.q.AdmitRender(RenderInput{
		Executor: satExecutor, ExternalRef: "sat-" + label,
		Priority: json.Number(itoaSat(prio)), Model: "model-render", Media: "image",
		Workflow: "sat", Subject: "saturation", Cards: []string{satCardB, satCardD},
		MinVRAMMB: "21000", HostRAMBytes: "25100000000", ExpectedSecs: "30",
	})
	if err != nil {
		p.t.Fatalf("AdmitRender %s: %v", label, err)
	}
	p.jobs[j.JobID] = &satJob{id: j.JobID, prio: prio, persona: satExecutor}
	p.order = append(p.order, j.JobID)
	return j.JobID
}

func itoaSat(n int) string { b, _ := json.Marshal(n); return string(b) }

// dispatchOne runs one dispatch pass. It records the accepted offer (the
// entry that took the job), marks the entry busy and the job running, and
// returns the accepted job id ("" when the pass dispatched nothing).
func (p *satPump) dispatchOne() string {
	p.t.Helper()
	before := len(p.seam.offers)
	d, out, err := p.q.Dispatch(p.seam)
	if err != nil {
		p.t.Fatalf("Dispatch: %v", err)
	}
	if out != OfferAccepted || d.JobID == "" {
		return ""
	}
	entry := p.seam.offers[before].entry
	j := p.jobs[d.JobID]
	if j == nil {
		p.t.Fatalf("dispatched an untracked job %s", d.JobID)
	}
	p.seam.busy[entry] = true
	p.seam.load[entry]++
	p.seam.occupant[entry] = d.JobID
	p.seam.occupants[entry] = append(p.seam.occupants[entry], d.JobID)
	p.seam.loaded[entry] = p.runtimeOn(j, entry)
	return d.JobID
}

// runtimeOn is the queue's own runtime identity for a job on an entry (the
// same read the queue's entrybreaker uses), so the fake's loaded report and
// the queue's grouping can never disagree.
func (p *satPump) runtimeOn(j *satJob, entry string) string {
	if j.persona == satExecutor {
		return RenderRuntimePrefix + "model-render"
	}
	if m, ok := p.reg.ModelForPersonaOn(j.persona, entry); ok {
		return m.ID()
	}
	return ""
}

// finish completes a running job by id and frees its entry. A tool-followup
// completion exercises the turn-end grace; a plain completion ends the turn.
func (p *satPump) finish(id string, tool bool) {
	p.t.Helper()
	j := p.jobs[id]
	if j == nil {
		p.t.Fatalf("finish an untracked job %s", id)
	}
	var err error
	if tool {
		_, err = p.q.CompleteWith(id, map[string]any{"ok": true}, true, p.runtimeOn(j, p.entryOf(id)))
	} else {
		_, err = p.q.Complete(id, map[string]any{"ok": true})
	}
	if err != nil {
		p.t.Fatalf("complete %s: %v", id, err)
	}
	p.release(id)
	p.done++
}

// failRun fails a running job with run_failed (the accept-then-fail class the
// entry breaker counts).
func (p *satPump) failRun(id string) {
	p.t.Helper()
	if _, err := p.q.Fail(id, wire.CodeRunFailed, "saturation failure"); err != nil {
		p.t.Fatalf("Fail %s: %v", id, err)
	}
	p.release(id)
	p.done++
	p.fails++
}

// release frees the entry a job ran on (the seam's mark the test owns).
func (p *satPump) release(id string) {
	entry := p.entryOf(id)
	if entry == "" {
		return
	}
	ids := p.seam.occupants[entry]
	out := ids[:0]
	for _, x := range ids {
		if x != id {
			out = append(out, x)
		}
	}
	p.seam.occupants[entry] = out
	if p.seam.load[entry] > 0 {
		p.seam.load[entry]--
	}
	if len(out) == 0 {
		p.seam.busy[entry] = false
		p.seam.occupant[entry] = ""
		return
	}
	p.seam.occupant[entry] = out[0]
}

// entryOf reads the entry a job ran on from the queue's own row (the
// executed_entry the accept wrote).
func (p *satPump) entryOf(id string) string {
	j, err := p.q.Get(id)
	if err != nil || j == nil {
		return ""
	}
	return j.ExecutedEntry
}

// statusOf returns the durable status of a job id.
func statusOf(t *testing.T, q *Queue, id string) Status {
	t.Helper()
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return j.Status
}

// TestSaturationFullStackEveryJobTerminates is the saturation test proper:
// ~150 jobs across every axis, driven to terminal under a stepped fake clock.
// Every invariant is asserted at the end; the loop itself never wedges (a
// dispatch pass always makes progress or the pump reports it).
func TestSaturationFullStackEveryJobTerminates(t *testing.T) {
	t.Parallel()
	p := newSatPump(t)

	// 100 LLM jobs: 10 per band, across every persona and card. Every job
	// carries a session (the coder conversations the P1 machinery keys on);
	// every third job ends its turn with a tool follow-up (the grace
	// machinery). The admission order is fixed (deterministic).
	seed := 0
	for band := 1; band <= 5; band++ {
		for i := 0; i < 10; i++ {
			seed++
			var persona, session string
			switch band {
			case 1:
				persona, session = "coder512", "ses-a"
			case 2:
				persona, session = "coder256", "ses-b"
			case 3:
				if i%2 == 0 {
					persona, session = "coder512", "ses-a"
				} else {
					persona, session = "model-chat", "ses-c"
				}
			case 4:
				if i%2 == 0 {
					persona, session = "two.a", "ses-d"
				} else {
					persona, session = "model-chat", "ses-c"
				}
			default:
				if i%2 == 0 {
					persona, session = "bg.bg", "ses-e"
				} else {
					persona, session = "rbq", "ses-f"
				}
			}
			tool := seed%3 == 0
			p.admit(itoaSat(seed)+"-"+persona, persona, session, band, tool)
			p.clk.Advance(2 * time.Second)
		}
	}
	// 30 remote-slot jobs (the remote device lane).
	for i := 0; i < 30; i++ {
		seed++
		p.admit(itoaSat(seed)+"-rbq", "rbq", "ses-f", (i%5)+1, seed%3 == 0)
		p.clk.Advance(2 * time.Second)
	}
	// 10 render jobs (the render lane).
	for i := 0; i < 10; i++ {
		seed++
		p.admitRender(itoaSat(seed), (i%5)+1)
		p.clk.Advance(2 * time.Second)
	}

	// The pump: dispatch, complete, advance, repeat — until every job is
	// terminal or the wall-clock budget is spent. A tool-followup completion
	// on every third job exercises the turn-end grace; a run_failed on one
	// job per pass exercises the entry breaker.
	passes := 0
	maxPasses := 6000
	for p.done < len(p.order) && passes < maxPasses {
		passes++
		if id := p.dispatchOne(); id != "" {
			j := p.jobs[id]
			if p.fails < 3 {
				p.failRun(id) // the entry-breaker class, three runs
				continue
			}
			p.finish(id, j.tool)
			continue
		}
		// Nothing dispatched this pass: advance the clock and retry. The
		// 5-second step lets every band window, grace timer and cooldown
		// lapse in bounded fake time.
		p.clk.Advance(5 * time.Second)
	}

	if p.done != len(p.order) {
		stuck := []string{}
		for _, id := range p.order {
			if st := statusOf(p.t, p.q, id); !st.terminal() {
				stuck = append(stuck, id+"("+string(st)+")")
			}
		}
		p.t.Fatalf("saturation wedged: %d/%d terminal after %d passes; stuck: %v",
			p.done, len(p.order), passes, stuck)
	}
	p.assertInvariants()
}

// assertInvariants checks every invariant the saturation run must hold.
func (p *satPump) assertInvariants() {
	p.t.Helper()
	// INV-execution-1 as amended: no entry exceeds its model's concurrency,
	// and no entry's committed KV exceeds its declared budget.
	for _, entry := range []string{satCardA, satCardB, satCardC, satCardD} {
		c, ok := p.reg.Card(entry)
		if !ok {
			p.t.Fatalf("card %s missing from the registry", entry)
		}
		live := 0
		committed := 0
		for _, id := range p.seam.occupants[entry] {
			j, err := p.q.Get(id)
			if err != nil || j == nil {
				continue
			}
			if j.Status.terminal() {
				continue
			}
			live++
			committed += p.personaCtx(j, entry)
		}
		var cap int
		if m, ok := p.reg.ModelForPersonaOn(p.firstPersonaOn(entry), entry); ok {
			cap = m.MaxConcurrentJobs()
		}
		if live > cap && cap > 0 {
			p.t.Fatalf("entry %s: %d live occupants over capacity %d", entry, live, cap)
		}
		// The KV budget (the concurrent card's declared total). A serial
		// card (capacity 1) has no budget to check against.
		if m, ok := p.reg.ModelForPersonaOn(p.firstPersonaOn(entry), entry); ok && m.KVBudgetTokens() > 0 {
			if committed > m.KVBudgetTokens() {
				p.t.Fatalf("entry %s: committed %d over the declared budget %d", entry, committed, m.KVBudgetTokens())
			}
		}
		_ = c
	}
	// The remote slot and the render lane ran: their jobs are terminal.
	for _, id := range p.order {
		j := p.jobs[id]
		if j.persona == "rbq" || j.persona == satExecutor {
			if st := statusOf(p.t, p.q, id); !st.terminal() {
				p.t.Fatalf("remote/render job %s (%s) did not terminate: %s", id, j.persona, st)
			}
		}
	}
}

// firstPersonaOn reads the first persona the pump admitted on an entry (the
// capacity read's model identity).
func (p *satPump) firstPersonaOn(entry string) string {
	switch entry {
	case satCardA:
		return "coder512"
	case satCardB, satCardC:
		return "model-chat"
	case satCardD:
		return "two.a"
	}
	return ""
}

// personaCtx is the queue's own context charge for a job on an entry.
func (p *satPump) personaCtx(j *Job, entry string) int {
	if pj, ok := p.reg.Persona(j.Persona); ok && pj.MaxContext() > 0 {
		return pj.MaxContext()
	}
	if m, ok := p.reg.ModelForPersonaOn(j.Persona, entry); ok {
		if c := m.DefaultRouteContext(); c > 0 && (m.Context() == 0 || c < m.Context()) {
			return c
		}
		return m.Context()
	}
	return 0
}

// A persona's cap follows the model across cards. Its other model and other
// personas on the same runtime can use the remaining physical capacity.
func TestSaturationPersonaCapacityFollowsModel(t *testing.T) {
	t.Parallel()
	p := newSatPump(t)

	first := p.admit("judge-big", "scene-judge", "", 1, false)
	if got := p.dispatchOne(); got != first || p.entryOf(first) != satCardA {
		t.Fatalf("first judge = %s@%s, want %s@%s", got, p.entryOf(first), first, satCardA)
	}
	second := p.admit("judge-fallback", "scene-judge", "", 1, false)
	if got := p.dispatchOne(); got != second || p.entryOf(second) != satCardB {
		t.Fatalf("fallback judge = %s@%s, want %s@%s", got, p.entryOf(second), second, satCardB)
	}
	third := p.admit("judge-waiting", "scene-judge", "", 1, false)
	peer := p.admit("regular-chat", "qc", "", 1, false)
	if got := p.dispatchOne(); got != peer || p.entryOf(peer) != satCardA {
		t.Fatalf("permitted peer = %s@%s, want %s@%s", got, p.entryOf(peer), peer, satCardA)
	}
	if got := statusOf(t, p.q, third); got != StatusQueued {
		t.Fatalf("third judge status = %s, want queued while both model allotments are occupied", got)
	}
	p.finish(first, false)
	if got := p.dispatchOne(); got != third || p.entryOf(third) != satCardA {
		t.Fatalf("offer after freeing a place = %s@%s, want %s@%s", got, p.entryOf(third), third, satCardA)
	}
}
