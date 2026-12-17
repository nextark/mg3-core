package queue

// The context budget (operator 2026-12-05): a lane's KV is a shared physical
// budget, so a busy-but-capable entry takes another job only while the committed
// context of ALL live occupants + the incoming job stays within the entry's
// DECLARED total budget (models.json kv_budget_tokens). Each occupant is charged
// its persona's hard ceiling (max_context, the worst case a session can grow to)
// — a 512K lane + a 256K lane = 768K; a job whose committed total would exceed
// the budget is refused (queued), never run. The budget is the capacity gate's
// third clause: same model, spare concurrency, AND room in the KV budget.
//
// The budget is DECLARED, never derived from context × capacity: those coincide
// when every occupant charges the full context, and the operator's budget (768K
// total = 3×256K or 512K+256K) is LOWER than 3×512K. The occupant SET
// (queue.EntryOccupants) is what makes the charge visible: the old single-
// occupant read (EntryJob) cannot see a 2nd occupant's charge.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// budgetSeam is the fake EntryAdmit + EntryLoad + EntryOccupant + EntryOccupants
// seam: busy marks the entry, load reports the entry's live occupancy, occupant
// reports the entry's first occupant, occupants reports EVERY live occupant
// (the budget's read), reg resolves each job's model capacity and persona cap.
type budgetSeam struct {
	busy      map[string]bool
	load      map[string]int
	occupant  map[string]string   // entry -> first occupying jobID ("" = none)
	occupants map[string][]string // entry -> every occupying jobID
	reg       *config.Registry
	offers    []chainOffer
}

func (s *budgetSeam) EntryFree(entry string) bool { return !s.busy[entry] }
func (s *budgetSeam) EntryLoad(entry string) int  { return s.load[entry] }
func (s *budgetSeam) EntryJob(entry string) (string, bool) {
	id, ok := s.occupant[entry]
	if !ok || id == "" {
		return "", false
	}
	return id, true
}
func (s *budgetSeam) EntryJobs(entry string) []string { return s.occupants[entry] }
func (s *budgetSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, chainOffer{entry: entry, jobID: d.JobID})
	if !s.busy[entry] {
		return OfferAccepted
	}
	cap := s.capacityOf(d.Persona)
	if cap > 1 && s.load[entry] < cap {
		return OfferAccepted
	}
	return OfferBusy
}
func (s *budgetSeam) Offer(d wire.Dispatched) OfferOutcome { return OfferAccepted }
func (s *budgetSeam) Cancel(jobID string) error             { return nil }

func (s *budgetSeam) capacityOf(persona string) int {
	if s.reg == nil {
		return 1
	}
	if m, ok := s.reg.ModelForPersona(persona); ok {
		return m.MaxConcurrentJobs()
	}
	return 1
}

// dispatchBudget runs one dispatch pass against the budget seam and returns the
// picked job id ("" when nothing dispatched) and the outcome.
func dispatchBudget(t *testing.T, q *Queue, s *budgetSeam) (string, OfferOutcome) {
	t.Helper()
	d, out, err := q.Dispatch(s)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out
}

// budgetCardsJSON: the card fixture whose resident_model_key is the budget
// registry's own model (model-b), so the card resolves cleanly.
const budgetCardsJSON = `{
  "card-GPU-11111111-2222-3333-4444-555555555555": {
    "uuid": "GPU-11111111-2222-3333-4444-555555555555",
    "bdf": "00000000:01:00.0",
    "vram_floor_mb": 30000,
    "resident_lane": "model-b",
    "resident_model_key": "model-b"
  },
  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}
}`

// budgetRegistry: one model (model-b) with context 512000, capacity 3 and a
// DECLARED total budget of 768000 (the operator's 512+256 lane). Two personas
// over it — a 512K lane (max_context 512000) and a 256K lane (max_context
// 256000). The budget admits 512K + 256K = 768K (two sessions) but refuses a
// 3rd (768K + 256K = 1M > 768K) even though capacity 3 has spare room.
func budgetRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000}}}`,
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":512000},
			{"persona":"small","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":256000}
		]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return reg
}

// budgetHarness: one busy entry carrying `occupantPersonas` live jobs, load =
// the occupant count. Returns the queue and the seam.
func budgetHarness(t *testing.T, storeName string, occupantPersonas []string) (*Queue, *budgetSeam) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, storeName)
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &budgetSeam{
		busy:      map[string]bool{entry: len(occupantPersonas) > 0},
		load:      map[string]int{entry: len(occupantPersonas)},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	var ids []string
	for i, persona := range occupantPersonas {
		id := admitQueued(t, q, "service:occ"+string(rune('a'+i)), persona, 3)
		if _, err := q.markRunning(id, entry); err != nil {
			t.Fatalf("markRunning occupant %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		seam.occupant[entry] = ids[0]
		seam.occupants[entry] = ids
	}
	return q, seam
}

// TestBudgetAdmitsAFitUnderTheDeclaredCeiling: a 512K + a 256K occupant commit
// 768K = the declared budget. A 2nd 256K would commit 1M > 768K: REFUSED even
// though capacity 3 has spare room (load 2 < 3). This is the budget's unique
// power — capacity alone would admit it.
func TestBudgetAdmitsAFitUnderTheDeclaredCeiling(t *testing.T) {
	t.Parallel()
	occ := []string{"big", "small"} // 512K + 256K = 768K = budget
	q, seam := budgetHarness(t, "budget-fit", occ)

	// A 3rd job (small, +256K) would commit 1M > 768K: refused.
	incoming := admitQueued(t, q, "service:incoming", "small", 3)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch over the budget = accepted, want refused (768K committed + 256K > 768K budget)")
	}
	if got := status(t, q, incoming); got != StatusQueued {
		t.Fatalf("status over the budget = %v, want queued (never failed/held-forever)", got)
	}
}

// TestBudgetRefusesASecondBigOverTheCeiling: a 512K occupant commits 512K. A
// 2nd 512K would commit 1M > 768K: REFUSED even though capacity 3 has spare
// room (load 1 < 3). This is the operator's "no two 512K at once" rule.
func TestBudgetRefusesASecondBigOverTheCeiling(t *testing.T) {
	t.Parallel()
	occ := []string{"big"} // 512K
	q, seam := budgetHarness(t, "budget-second-big", occ)

	incoming := admitQueued(t, q, "service:incoming", "big", 3)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch a 2nd 512K = accepted, want refused (512K + 512K > 768K budget)")
	}
	if got := status(t, q, incoming); got != StatusQueued {
		t.Fatalf("status = %v, want queued", got)
	}
}

// TestBudgetAdmitsThreeSmallsAtTheCeiling: three 256K occupants commit 768K =
// the budget. With capacity 3 and load 3, the capacity gate is already at its
// ceiling, so a 4th is refused by capacity. But the budget must ALSO agree:
// 768K + 256K = 1M > 768K. This pins the budget at the 3×256K ceiling.
func TestBudgetAdmitsThreeSmallsAtTheCeiling(t *testing.T) {
	t.Parallel()
	occ := []string{"small", "small", "small"} // 3 × 256K = 768K = budget
	q, seam := budgetHarness(t, "budget-three-smalls", occ)

	// A 4th small: capacity 3 is full (load 3), so capacity refuses. The budget
	// would also refuse (1M > 768K). Both agree.
	fourth := admitQueued(t, q, "service:incoming", "small", 3)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch a 4th small = accepted, want refused (capacity full AND over budget)")
	}
	if got := status(t, q, fourth); got != StatusQueued {
		t.Fatalf("4th small status = %v, want queued", got)
	}
}

// TestBudgetNeverSelfBlocksASConversation: a conversation's OWN running turn
// must not be charged against its own queued turn. The self-block froze a
// conversation against itself: a 512K persona's own occupant (512K) + its own
// incoming turn (512K) = 1M > the 768K budget, so every follow-up turn was
// refused while the conversation's own prior turn ran (operator 2026-12-06:
// the coder froze against itself, 18 turns stacked). The same-conversation
// occupant is skipped; a DIFFERENT conversation's occupant still counts.
func TestBudgetNeverSelfBlocksASConversation(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, "budget-self")
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	v := 3

	// Admit the occupant WITH its session id so the store row carries it
	// (budgetRoom reads occupants via q.Get -> the durable row).
	occRes := q.Admit(AdmitInput{Subject: "service:occ", Persona: "big", Priority: &v, SessionID: "self-session"})
	if occRes.Error != nil {
		t.Fatalf("admit occupant: %v", occRes.Error)
	}
	if _, err := q.markRunning(occRes.Job.JobID, entry); err != nil {
		t.Fatalf("markRunning occupant: %v", err)
	}
	seam := &budgetSeam{
		busy:      map[string]bool{entry: true},
		load:      map[string]int{entry: 1},
		occupant:  map[string]string{entry: occRes.Job.JobID},
		occupants: map[string][]string{entry: {occRes.Job.JobID}},
		reg:       reg,
	}

	// The incoming turn carries the SAME session: it must NOT be self-blocked.
	in := q.Admit(AdmitInput{Subject: "service:self", Persona: "big", Priority: &v, SessionID: "self-session"})
	if in.Error != nil {
		t.Fatalf("admit: %v", in.Error)
	}
	if _, out := dispatchBudget(t, q, seam); out != OfferAccepted {
		t.Fatalf("a conversation's own follow-up turn = %v, want accepted (own occupant must not self-block)", out)
	}

	// A DIFFERENT conversation's turn is still budget-gated: the self-session
	// occupant is NOT skipped for it (other != self), so 512 + 512 = 1M > 768K.
	in2 := q.Admit(AdmitInput{Subject: "service:other", Persona: "big", Priority: &v, SessionID: "other-session"})
	if in2.Error != nil {
		t.Fatalf("admit other: %v", in2.Error)
	}
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("a different conversation = accepted, want refused (the budget still gates cross-conversation)")
	}
}

// TestBudgetOffWhenNoBudgetDeclared: a model with NO kv_budget_tokens keeps the
// old capacity gate exactly — capacity 3 admits a 3rd same-model job regardless
// of context. This pins that the budget is opt-in (absent = no budget).
func TestBudgetOffWhenNoBudgetDeclared(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3}}}`,
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":512000}
		]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	store := newTempStore(t, "budget-off")
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// Two big occupants (1M committed, no budget declared). A 3rd big: capacity
	// 3 has spare room (load 2 < 3), no budget -> ACCEPTED (the old gate).
	var ids []string
	for i := range 2 {
		id := admitQueued(t, q, "service:occ"+string(rune('a'+i)), "big", 3)
		if _, err := q.markRunning(id, entry); err != nil {
			t.Fatalf("markRunning: %v", err)
		}
		ids = append(ids, id)
	}
	seam := &budgetSeam{
		busy:      map[string]bool{entry: true},
		load:      map[string]int{entry: 2},
		occupant:  map[string]string{entry: ids[0]},
		occupants: map[string][]string{entry: ids},
		reg:       reg,
	}
	incoming := admitQueued(t, q, "service:incoming", "big", 3)
	if id, out := dispatchBudget(t, q, seam); out != OfferAccepted || id != incoming {
		t.Fatalf("no-budget dispatch = (%s,%v), want (%s, OfferAccepted) — capacity 3 with spare room and no budget admits it", id, out, incoming)
	}
}

// ---------------------------------------------------------------------------
// The runtime-level default ceiling (operator 2026-12-06): a runtime that
// reserves its top context for one canonical coder declares
// default_route_context, and EVERY route that omits max_context is capped at it
// instead of inheriting the full context. This is the fix for the "3×256K
// isn't working" case: a vision/Persona-A persona with no max_context used to
// inherit 512K and blow the 768K budget (256K + 256K + 512K = 1M > 768K),
// refusing the 3rd job. With the cap, every non-canonical route charges 256K,
// so 3×256K = 768K fits exactly.
// ---------------------------------------------------------------------------

// defaultCapRegistry: one model (model-b) with context 512000, capacity 3, a
// declared budget of 768000, AND default_route_context 256000 (the runtime
// reserves its 512K ceiling for the canonical coder). Three personas over it:
// the canonical 512K coder (max_context 512000), a 256K coder (max_context
// 256000), and a vision persona with NO max_context (the Persona-A/QC shape).
func defaultCapRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000,"default_route_context":256000,"vision":true}}}`,
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"coder512","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":512000},
			{"persona":"coder256","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":256000},
			{"persona":"vision","capabilities":["llm.vision"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3}
		]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return reg
}

// defaultCapHarness: like budgetHarness but over defaultCapRegistry.
func defaultCapHarness(t *testing.T, storeName string, occupantPersonas []string) (*Queue, *budgetSeam) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := defaultCapRegistry(t)
	store := newTempStore(t, storeName)
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &budgetSeam{
		busy:      map[string]bool{entry: len(occupantPersonas) > 0},
		load:      map[string]int{entry: len(occupantPersonas)},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	var ids []string
	for i, persona := range occupantPersonas {
		id := admitQueued(t, q, "service:occ"+string(rune('a'+i)), persona, 3)
		if _, err := q.markRunning(id, entry); err != nil {
			t.Fatalf("markRunning occupant %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		seam.occupant[entry] = ids[0]
		seam.occupants[entry] = ids
	}
	return q, seam
}

// TestDefaultCapChargesTheVisionPersonaAtTheRuntimeCeiling: a vision persona
// with no max_context charges the runtime's default_route_context (256K), NOT
// the model's full context (512K). This is the figure the budget gate reads.
func TestDefaultCapChargesTheVisionPersonaAtTheRuntimeCeiling(t *testing.T) {
	t.Parallel()
	reg := defaultCapRegistry(t)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "default-cap-charge"), Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The vision persona (no max_context) must charge 256K, not 512K.
	visionID := admitQueued(t, q, "service:vision", "vision", 3)
	vision, err := q.Get(visionID)
	if err != nil {
		t.Fatalf("get vision job: %v", err)
	}
	if got := q.personaContext(*vision, entry); got != 256000 {
		t.Fatalf("vision persona context = %d, want 256000 (the runtime's default_route_context, not the model's 512000)", got)
	}
	// The canonical 512K coder (max_context 512000) keeps its declared ceiling.
	coder512ID := admitQueued(t, q, "service:coder512", "coder512", 3)
	coder512, err := q.Get(coder512ID)
	if err != nil {
		t.Fatalf("get coder512 job: %v", err)
	}
	if got := q.personaContext(*coder512, entry); got != 512000 {
		t.Fatalf("coder512 persona context = %d, want 512000 (its declared max_context, never capped by the default)", got)
	}
	// The 256K coder (max_context 256000) keeps its declared ceiling.
	coder256ID := admitQueued(t, q, "service:coder256", "coder256", 3)
	coder256, err := q.Get(coder256ID)
	if err != nil {
		t.Fatalf("get coder256 job: %v", err)
	}
	if got := q.personaContext(*coder256, entry); got != 256000 {
		t.Fatalf("coder256 persona context = %d, want 256000 (its declared max_context)", got)
	}
}

// TestDefaultCapMakesThree256KFit: the operator's "3×256K isn't working" case.
// Two 256K coders + one vision persona (no max_context, capped at 256K) commit
// 768K = the declared budget. The 3rd job FITS. Without the cap the vision
// persona would charge 512K (256+256+512 = 1M > 768K) and be refused.
func TestDefaultCapMakesThree256KFit(t *testing.T) {
	t.Parallel()
	occ := []string{"coder256", "coder256"} // 2 × 256K = 512K committed
	q, seam := defaultCapHarness(t, "default-cap-three", occ)

	// A 3rd job (vision, +256K capped) would commit 768K = the budget: ACCEPTED.
	incoming := admitQueued(t, q, "service:incoming", "vision", 3)
	if id, out := dispatchBudget(t, q, seam); out != OfferAccepted || id != incoming {
		t.Fatalf("3rd 256K-equivalent dispatch = (%s,%v), want (%s, OfferAccepted) — 2×256K + capped-vision = 768K fits the budget", id, out, incoming)
	}
}

func TestDispatchFitUsesExplicitContextBeforeRouteDefault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		persona string
		wantFit bool
	}{
		{persona: "coder512", wantFit: true},
		{persona: "coder256"},
		{persona: "vision"},
	} {
		t.Run(tc.persona, func(t *testing.T) {
			t.Parallel()
			q, seam := defaultCapHarness(t, "route-context-fit", nil)
			result := q.Admit(AdmitInput{
				Subject: "service:fit", Persona: tc.persona, Payload: fitPayload(260000, 1000),
				NativeSession: fixtureIdentity(q, tc.persona),
			})
			if result.Error != nil {
				t.Fatalf("admit: %v", result.Error)
			}
			id := result.Job.JobID
			dispatched, outcome := dispatchBudget(t, q, seam)
			if tc.wantFit {
				if outcome != OfferAccepted || dispatched != id {
					t.Fatalf("dispatch = (%s, %v), want (%s, OfferAccepted)", dispatched, outcome, id)
				}
				return
			}
			if outcome == OfferAccepted {
				t.Fatalf("dispatch accepted prompt above route limit for %s", tc.persona)
			}
			job, err := q.Get(id)
			if err != nil {
				t.Fatalf("get job: %v", err)
			}
			if job.Status != StatusError || !strings.HasPrefix(job.Error, wire.CodeContextLength+":") {
				t.Fatalf("status %s, error %q, want error %s", job.Status, job.Error, wire.CodeContextLength)
			}
		})
	}
}

// TestDefaultCapRefusesAFourth256KOverTheBudget: three 256K occupants commit
// 768K = the budget. A 4th (vision, +256K) would commit 1M > 768K: REFUSED.
// This pins that the cap does NOT open the budget — it only fixes the
// inheritance bug, the budget gate still refuses an over-budget 4th job.
func TestDefaultCapRefusesAFourth256KOverTheBudget(t *testing.T) {
	t.Parallel()
	occ := []string{"coder256", "coder256", "vision"} // 3 × 256K = 768K = budget
	q, seam := defaultCapHarness(t, "default-cap-fourth", occ)

	fourth := admitQueued(t, q, "service:incoming", "vision", 3)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch a 4th 256K-equivalent = accepted, want refused (768K committed + 256K > 768K budget)")
	}
	if got := status(t, q, fourth); got != StatusQueued {
		t.Fatalf("4th job status = %v, want queued (never failed/held-forever)", got)
	}
}

// TestDefaultCapAbsentKeepsTheModelContext: a runtime that declares NO
// default_route_context keeps the old behavior — a persona with no max_context
// charges the model's full context. This pins that the cap is opt-in.
func TestDefaultCapAbsentKeepsTheModelContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000,"vision":true}}}`,
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"vision","capabilities":["llm.vision"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3}
		]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "default-cap-absent"), Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	visionID := admitQueued(t, q, "service:vision", "vision", 3)
	vision, err := q.Get(visionID)
	if err != nil {
		t.Fatalf("get vision job: %v", err)
	}
	if got := q.personaContext(*vision, entry); got != 512000 {
		t.Fatalf("no-cap vision persona context = %d, want 512000 (the model's context, the old behavior)", got)
	}
}
