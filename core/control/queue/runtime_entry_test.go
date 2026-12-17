package queue

// INV-queue-23 on a multi-entry chain: the runtime grouping reads each chain
// entry for itself. Every case runs the real Queue over a registry with two
// cards; the fake execution side reports per entry what it holds, answers
// per entry whether it is free, and records where each job ran.

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// entryOrder is the fake's fixed entry order, the one every chain below
// declares its entries in (the old chain resolution's walk).
var entryOrder = []string{"GPU-A", "GPU-B", "GPU-C"}

// entryCard is the fake execution side of two cards: per-entry loaded
// runtime and free state, an optional busy answer at the offer (a refused
// lease acquire), and the record of every accepted offer.
type entryCard struct {
	loaded   map[string]string
	busy     map[string]bool // EntryFree reads false
	refuse   map[string]bool // OfferEntry answers busy (the lease acquire refused)
	ran      []string        // job ids, in dispatch order
	ranEntry map[string]string
}

func newEntryCard() *entryCard {
	return &entryCard{loaded: map[string]string{}, busy: map[string]bool{}, refuse: map[string]bool{}, ranEntry: map[string]string{}}
}

// LoadedProfile is the chain resolution the named-model hold reads: the first
// entry that holds anything (the gateway provider's rule for a job without a
// named model).
func (c *entryCard) LoadedProfile(Job) string {
	for _, e := range entryOrder {
		if c.loaded[e] != "" {
			return c.loaded[e]
		}
	}
	return ""
}
func (c *entryCard) EntryProfile(entry string) string { return c.loaded[entry] }
func (c *entryCard) EntryFree(entry string) bool      { return !c.busy[entry] }
func (c *entryCard) Cancel(string) error              { return nil }
func (c *entryCard) Offer(wire.Dispatched) OfferOutcome {
	return OfferRefused
}
func (c *entryCard) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	if c.refuse[entry] {
		return OfferBusy
	}
	c.ran = append(c.ran, d.JobID)
	c.ranEntry[d.JobID] = entry
	return OfferAccepted
}

// everyEntry is the availability test of a pass in which every entry is free
// for every job: the gate's own rules are then all that decide.
func everyEntry(Job, string) bool { return true }

// entryFixture is one queue over the two-card registry, its clock and card.
type entryFixture struct {
	t     *testing.T
	q     *Queue
	clk   *fakeClock
	card  *entryCard
	label map[string]string
}

// newEntryFixture builds the registry. GPU-A and GPU-B serve all three
// runtimes, GPU-C serves rt.b. "two.a"/"two.b" run rt.a/rt.b on the chain
// GPU-A, GPU-B; "mind" is a `current` persona pinned rt.a on GPU-A and rt.b
// on GPU-B (the pinned-chain fall-through shape), "mind.c" the same with
// GPU-C (rt.b) last; "solo.b"/"solo.c" run rt.b/rt.c on GPU-B only.
func newEntryFixture(t *testing.T) *entryFixture {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
		  "rt.a": {"id":"rt.a","path":"/m/a.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.b": {"id":"rt.b","path":"/m/b.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.c": {"id":"rt.c","path":"/m/c.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000}}}`,
		"cards.json": `{
		  "GPU-A": {"uuid":"GPU-A-0","bdf":"0000:01:00.0","vram_floor_mb":100,"resident_lane":"rt.a",
		    "resident_model_key":"rt.a","swappable_model_keys":["rt.b","rt.c"]},
		  "GPU-B": {"uuid":"GPU-B-0","bdf":"0000:02:00.0","vram_floor_mb":100,"resident_lane":"rt.c",
		    "resident_model_key":"rt.c","swappable_model_keys":["rt.a","rt.b"]},
		  "GPU-C": {"uuid":"GPU-C-0","bdf":"0000:03:00.0","vram_floor_mb":100,"resident_lane":"rt.b",
		    "resident_model_key":"rt.b"},
		  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
		  {"persona":"two.a","capabilities":["llm.chat"],"model":"rt.a","card_chain":["GPU-A","GPU-B"],"default_priority":3},
		  {"persona":"two.b","capabilities":["llm.chat"],"model":"rt.b","card_chain":["GPU-A","GPU-B"],"default_priority":3},
		  {"persona":"mind","capabilities":["llm.chat"],"model":"current","card_chain":["GPU-A@rt.a","GPU-B@rt.b"],"default_priority":3},
		  {"persona":"mind.c","capabilities":["llm.chat"],"model":"current","card_chain":["GPU-A@rt.a","GPU-B@rt.b","GPU-C@rt.b"],"default_priority":3},
		  {"persona":"solo.b","capabilities":["llm.chat"],"model":"rt.b","card_chain":["GPU-B"],"default_priority":3},
		  {"persona":"solo.c","capabilities":["llm.chat"],"model":"rt.c","card_chain":["GPU-B"],"default_priority":3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	card := newEntryCard()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "entry"), Options{Clock: clk, Profiles: card})
	t.Cleanup(func() { _ = q.Close() })
	return &entryFixture{t: t, q: q, clk: clk, card: card, label: map[string]string{}}
}

// admit queues one job now and names it.
func (f *entryFixture) admit(label, persona string, band int, session string) string {
	f.t.Helper()
	r := f.q.Admit(AdmitInput{Subject: "s:" + label, Persona: persona, Priority: &band, SessionID: session})
	if r.Error != nil {
		f.t.Fatalf("admit %s: %v", label, r.Error)
	}
	f.label[r.Job.JobID] = label
	return r.Job.JobID
}

// next runs one dispatch pass and returns "label@entry" of the job it
// started, "" when it started nothing. The job keeps running.
func (f *entryFixture) next() string {
	f.t.Helper()
	d, out, err := f.q.Dispatch(f.card)
	if err != nil {
		f.t.Fatalf("Dispatch: %v", err)
	}
	if out != OfferAccepted {
		return ""
	}
	return f.label[d.JobID] + "@" + f.card.ranEntry[d.JobID]
}

// finish completes a running job by label.
func (f *entryFixture) finish(label string) {
	f.t.Helper()
	for id, l := range f.label {
		if l == label {
			if _, err := f.q.Complete(id, map[string]string{"ok": "1"}); err != nil {
				f.t.Fatalf("complete %s: %v", label, err)
			}
			return
		}
	}
	f.t.Fatalf("no job %s", label)
}

// TestRuntimeGroupingReadsTheSlotsOwnEntry: an empty first entry is nothing
// loaded, whatever a later entry holds. The rank is then neutral and FIFO
// decides; the old chain resolution read the later entry's runtime for the
// first and put the newer job for it ahead.
func TestRuntimeGroupingReadsTheSlotsOwnEntry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, firstHolds, want string
	}{
		{"first entry empty, the later one holds rt.a", "", "B@GPU-A"},
		{"first entry holds rt.a", "rt.a", "A@GPU-A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			f.card.loaded["GPU-A"] = tc.firstHolds
			f.card.loaded["GPU-B"] = "rt.a"
			f.card.busy["GPU-B"] = true
			f.admit("B", "two.b", 3, "")
			f.clk.Advance(time.Second)
			f.admit("A", "two.a", 3, "")
			if got := f.next(); got != tc.want {
				t.Fatalf("dispatched %q, want %q", got, tc.want)
			}
		})
	}
}

// pinnedShape is the pinned-chain fall-through: "mind" runs rt.a on GPU-A
// and rt.b on GPU-B; GPU-A is busy, GPU-B holds rt.c, and two "solo.c" jobs
// (rt.c on GPU-B only) are queued gap after the mind job.
func pinnedShape(t *testing.T, mindBand, batchBand int, gap time.Duration) *entryFixture {
	t.Helper()
	f := newEntryFixture(t)
	f.card.loaded["GPU-A"] = "rt.a"
	f.card.loaded["GPU-B"] = "rt.c"
	f.card.busy["GPU-A"] = true
	f.admit("M", "mind", mindBand, "")
	f.clk.Advance(gap)
	f.admit("S1", "solo.c", batchBand, "")
	f.admit("S2", "solo.c", batchBand, "")
	return f
}

// run dispatches one job, wants it to be label@entry, and finishes it.
func (f *entryFixture) run(label, entry string) {
	f.t.Helper()
	if got := f.next(); got != label+"@"+entry {
		f.t.Fatalf("dispatched %q, want %q", got, label+"@"+entry)
	}
	f.finish(label)
}

// TestRuntimeGroupingHoldsOnTheEntryAJobFallsTo: the older mind job is not
// offered GPU-B while the batch for the runtime GPU-B holds stands: it would
// swap the card inside a band. It goes once the batch is gone, at once from
// a stronger band, once due (its window W(band) on that entry), and to its own
// first entry when that frees.
func TestRuntimeGroupingHoldsOnTheEntryAJobFallsTo(t *testing.T) {
	t.Parallel()
	t.Run("the batch goes first, then the faller", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 3, 3, time.Second)
		f.run("S1", "GPU-B")
		f.run("S2", "GPU-B")
		f.run("M", "GPU-B")
	})
	t.Run("a stronger band goes at once", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 2, 3, time.Second)
		f.run("M", "GPU-B")
	})
	t.Run("a due faller goes", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 2, 2, 899*time.Second) // band 2 never ages; its window W(2) is 900s
		f.run("S1", "GPU-B")
		f.clk.Advance(time.Second)
		f.run("M", "GPU-B")
	})
	t.Run("a batch in a correctness hold keeps nobody waiting", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 3, 3, time.Second)
		rows, err := f.q.store.listQueued()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if f.label[r.JobID] == "M" {
				continue
			}
			for !f.q.order.breaker.held(r, f.clk.Now()) {
				f.q.order.breaker.recordHard(r, f.clk.Now()) // the source trips
			}
		}
		f.run("M", "GPU-B")
	})
	t.Run("the walk offers the next entry past the batch's", func(t *testing.T) {
		t.Parallel()
		f := newEntryFixture(t)
		f.card.loaded["GPU-A"] = "rt.a"
		f.card.loaded["GPU-B"] = "rt.c"
		f.card.loaded["GPU-C"] = "rt.b"
		f.card.busy["GPU-A"] = true
		f.admit("T", "mind.c", 3, "") // its chain: GPU-A (busy), GPU-B (the batch), GPU-C
		f.clk.Advance(time.Second)
		f.admit("S", "solo.c", 3, "")
		f.run("T", "GPU-C")
	})
	t.Run("a band-1 coder turn goes past its window", func(t *testing.T) {
		t.Parallel()
		f := newEntryFixture(t)
		f.card.loaded["GPU-A"] = "rt.a"
		f.card.loaded["GPU-B"] = "rt.c"
		f.card.busy["GPU-A"] = true
		f.admit("M", "mind", 1, "ses-coder")
		f.admit("S1", "solo.c", 1, "")
		f.admit("S2", "solo.c", 1, "")
		f.run("S1", "GPU-B") // the pass that observes GPU-B: the window's anchor
		f.clk.Advance(14 * time.Second)
		f.run("S2", "GPU-B")
		f.admit("S3", "solo.c", 1, "")
		f.clk.Advance(time.Second) // 15s after the anchor
		f.run("M", "GPU-B")
	})
	t.Run("its own first entry frees", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 3, 3, time.Second)
		f.run("S1", "GPU-B")
		f.card.busy["GPU-A"] = false
		f.run("M", "GPU-A")
	})
}

// TestFallThroughIsNotDeferredForAHeldBatch (docs/QUEUE_PLAN.md A.2-9, R9):
// the loaded runtime's batch on a fall-through entry counts only work that
// could dispatch there this pass. A batch sitting out its refusal cooldown or
// held by the deploy drain keeps nobody waiting: the faller takes the entry.
// Contrast: the same batch, not held, defers it.
func TestFallThroughIsNotDeferredForAHeldBatch(t *testing.T) {
	t.Parallel()
	gated := func(f *entryFixture) bool {
		t.Helper()
		rows, err := f.q.store.listQueued()
		if err != nil {
			t.Fatal(err)
		}
		g := f.q.order.newEntryGate(rows, float64(f.clk.Now().Unix()), everyEntry, nil)
		for _, r := range rows {
			if f.label[r.JobID] == "M" {
				return g.runtimeGroupDeferred(r, "GPU-B")
			}
		}
		t.Fatal("no M row")
		return false
	}
	batch := func(f *entryFixture) []string {
		var ids []string
		for id, l := range f.label {
			if l != "M" {
				ids = append(ids, id)
			}
		}
		return ids
	}
	t.Run("a batch that is not held defers the faller", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 3, 3, time.Second)
		if !gated(f) {
			t.Fatal("the faller is not deferred by a dispatchable batch")
		}
	})
	t.Run("a batch in its refusal cooldown", func(t *testing.T) {
		t.Parallel()
		f := pinnedShape(t, 3, 3, time.Second)
		until := float64(f.clk.Now().Add(time.Minute).Unix())
		for _, id := range batch(f) {
			f.q.order.noteRefused(id, until)
		}
		if gated(f) {
			t.Fatal("a batch sitting out its cooldown deferred the faller")
		}
		f.run("M", "GPU-B")
	})
	t.Run("a batch held by the deploy drain", func(t *testing.T) {
		t.Parallel()
		// The drain holds the faller too (band 3); the gate's batch is what
		// is under test: drained work is no batch.
		f := pinnedShape(t, 3, 3, time.Second)
		if _, err := f.q.Drain(f.clk.Now().Add(5*time.Minute), "deploy"); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if gated(f) {
			t.Fatal("a drained batch deferred the faller")
		}
	})
}

// TestRuntimeGroupingGateLeavesTheFirstEntryToTheRank: the gate acts on a
// fall-through entry only; on a job's first entry the rank decides, so a
// single-entry job is exactly as before.
func TestRuntimeGroupingGateLeavesTheFirstEntryToTheRank(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.card.loaded["GPU-A"] = "rt.a"
	f.card.loaded["GPU-B"] = "rt.c"
	b := f.admit("B", "solo.b", 3, "")
	m := f.admit("M", "mind", 3, "")
	f.admit("S", "solo.c", 3, "")
	rows, err := f.q.store.listQueued()
	if err != nil {
		t.Fatal(err)
	}
	g := f.q.order.newEntryGate(rows, float64(f.clk.Now().Unix()), everyEntry, nil)
	jobs := map[string]Job{}
	for _, r := range rows {
		jobs[r.JobID] = r
	}
	if g.runtimeGroupDeferred(jobs[b], "GPU-B") {
		t.Error("a single-entry job is gated on its own first entry; the rank owns it")
	}
	if !g.runtimeGroupDeferred(jobs[m], "GPU-B") {
		t.Error("the faller is not gated on the entry whose batch it would swap out")
	}
	if g.runtimeGroupDeferred(jobs[m], "GPU-A") {
		t.Error("the faller is gated on its own first entry")
	}
	// The rank alone puts the loaded runtime's S before the older B.
	f.card.busy["GPU-A"] = true
	f.run("S", "GPU-B")
}

// TestRuntimeGroupingHoldIsNamed: a job the grouping keeps off every free
// entry shows as a named hold in the journal ("why did this wait").
// Serial: it captures the process log.
func TestRuntimeGroupingHoldIsNamed(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	f := pinnedShape(t, 3, 3, time.Second)
	f.run("S1", "GPU-B")
	var m string
	for id, l := range f.label {
		if l == "M" {
			m = id
		}
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "dispatch_hold job="+m+" ") {
			if !strings.Contains(line, "runtime_group_deferred=true") {
				t.Fatalf("hold line does not name the grouping: %s", line)
			}
			return
		}
	}
	t.Fatalf("no dispatch_hold line for the held job in:\n%s", buf.String())
}

// A batch whose runtime the entry breaker demoted on an entry cannot dispatch
// there, so it keeps no fall-through job off that entry (QUEUE_PLAN A.2-9,
// INV-queue-25; 2026-12-01: the job that would have swapped the dead runtime
// out was runtime_group_deferred off a free card for its band's window).
func TestADemotedBatchDefersNoFallThroughJob(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.card.loaded["GPU-A"] = "rt.a"
	f.card.loaded["GPU-B"] = "rt.b"
	f.card.busy["GPU-A"] = true
	f.admit("K", "two.b", 3, "") // rt.b on GPU-B: the loaded runtime's work there
	f.clk.Advance(time.Second)
	f.admit("J", "two.a", 3, "") // rt.a on GPU-B would switch it
	if got := f.next(); got != "K@GPU-B" {
		t.Fatalf("a batch that can run keeps the entry: dispatched %q, want K@GPU-B", got)
	}
	f.finish("K")
	f.admit("K2", "two.b", 3, "")
	for i := 0; i < f.q.reg.EntryBreakerConsecutive(); i++ {
		f.q.order.entries.recordRunFailed(entryKey{entry: "GPU-B", runtime: "rt.b"}, f.clk.Now())
	}
	if got := f.next(); got != "J@GPU-B" {
		t.Fatalf("GPU-B is free and its batch is demoted there: dispatched %q, want J@GPU-B (waits %v)", got, f.q.WaitHolds())
	}
}

// A P1 job that can run nowhere (it names a model nothing serves) is no lane
// demand, so a weaker job takes the free entry at once (INV-queue-19, R9).
func TestAP1JobThatCannotRunKeepsNoWeakerJobOffAFreeEntry(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.card.loaded["GPU-B"] = "rt.b"
	one := 1
	if r := f.q.Admit(AdmitInput{Subject: "s:P", Persona: "solo.b", Priority: &one, NamedModel: "nope"}); r.Error != nil {
		t.Fatal(r.Error)
	}
	f.clk.Advance(time.Second)
	f.admit("S", "solo.b", 3, "")
	if got := f.next(); got != "S@GPU-B" {
		t.Fatalf("GPU-B is free and S may run: dispatched %q (waits %v, idle %v)", got, f.q.WaitHolds(), f.q.IdleWithWork())
	}
}

// An entry's canary is the conversation whose job it accepted (INV-queue-22
// CO-7). A session's job that fell through to its second entry leaves its
// turn-gap window on that entry, where its KV is: another session's
// same-band job waits there, the conversation's own follow-up goes there,
// and the first entry holds nothing for a conversation it never ran.
func TestTheCanaryStandsOnTheEntryThatAcceptedTheTurn(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.card.loaded["GPU-A"] = "rt.a"
	f.card.loaded["GPU-B"] = "rt.a"
	f.card.busy["GPU-A"] = true
	f.admit("S1", "two.a", 3, "ses-1")
	if got := f.next(); got != "S1@GPU-B" {
		t.Fatalf("fixture: S1 falls through to GPU-B, got %q", got)
	}
	f.clk.Advance(2 * time.Second)
	f.finish("S1")
	f.q.order.rankMu.Lock()
	onA, onB := f.q.order.canarySession["GPU-A"], f.q.order.canarySession["GPU-B"]
	f.q.order.rankMu.Unlock()
	if onA != "" || onB != "ses-1" {
		t.Fatalf("canary on GPU-A %q, on GPU-B %q; want none and ses-1", onA, onB)
	}
	f.clk.Advance(time.Second) // inside the turn-end window
	f.admit("X", "two.a", 3, "ses-2")
	if got := f.next(); got != "" {
		t.Fatalf("another session's same-band job took GPU-B inside ses-1's turn gap: %q", got)
	}
	f.admit("S2", "two.a", 3, "ses-1")
	if got := f.next(); got != "S2@GPU-B" {
		t.Fatalf("the conversation's own follow-up goes to the entry that holds it: %q (waits %v)", got, f.q.WaitHolds())
	}
}
