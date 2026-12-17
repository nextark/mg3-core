package queue

// INV-queue-23 (operator 2026-11-11): inside a band the loaded runtime's work
// goes first and FIFO decides only among work for the same runtime. His
// example — same priority, arrivals "an excluded runtime, an excluded runtime, Persona-A, an excluded runtime, Persona-A,
// an excluded runtime": "STILL NO FIFO - always group the loaded model of same prio"; "We
// NEVER wanna have FIFO causing ABABABAB queue processing". What still gets a
// waiting job through: a stronger band, aging, the starvation bound, and a
// band-1 coder turn after its 15s window.
//
// Every case runs the real Queue over a registry whose one card serves two
// runtimes: the production runtime identity (the persona's binding) feeds the
// grouping, and each dispatch is a full pass (holds, the chain walk, the
// offer). The card accepts every offer and holds whatever it ran last.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// groupJobSecs is one job's run time in these tests. It is longer than the
// 30s after which a cross-runtime job used to fall back to FIFO, so an order
// that still depends on that clock interleaves the runtimes here.
const groupJobSecs = 40 * time.Second

// groupRuntime is the runtime each fixture persona runs on the card ("" = the
// persona runs whatever the card holds).
var groupRuntime = map[string]string{"work.a": "rt.a", "work.b": "rt.b", "work.any": ""}

// groupCard is the fake execution side of one card serving two runtimes: it
// accepts every offer, switches to the offered job's runtime (a job with no
// runtime of its own switches nothing), and reports what it holds.
type groupCard struct {
	loaded string
	order  []string
}

func (c *groupCard) LoadedProfile(Job) string           { return c.loaded }
func (c *groupCard) EntryProfile(string) string         { return c.loaded }
func (c *groupCard) EntryFree(string) bool              { return true }
func (c *groupCard) Cancel(string) error                { return nil }
func (c *groupCard) Offer(wire.Dispatched) OfferOutcome { return OfferRefused }
func (c *groupCard) OfferEntry(_ string, d wire.Dispatched) OfferOutcome {
	if rt := groupRuntime[d.Persona]; rt != "" {
		c.loaded = rt
	}
	c.order = append(c.order, d.JobID)
	return OfferAccepted
}

// groupFixture is one queue, its clock and its card, with the labels the
// cases name jobs by.
type groupFixture struct {
	t     *testing.T
	q     *Queue
	clk   *fakeClock
	card  *groupCard
	label map[string]string
}

func newGroupFixture(t *testing.T, loaded string) *groupFixture {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
		  "rt.a": {"id":"rt.a","path":"/m/a.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.b": {"id":"rt.b","path":"/m/b.gguf","quantization":"Q3","context":4096,"kv_type":"q8_0","size_bytes":1000000}}}`,
		"cards.json": `{
		  "GPU-A": {"uuid":"GPU-A-0","bdf":"0000:01:00.0","vram_floor_mb":100,"resident_lane":"rt.a",
		    "resident_model_key":"rt.a","swappable_model_keys":["rt.b"]},
		  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
		  {"persona":"work.a","capabilities":["llm.chat"],"model":"rt.a","card_chain":["GPU-A"],"default_priority":3},
		  {"persona":"work.b","capabilities":["llm.chat"],"model":"rt.b","card_chain":["GPU-A"],"default_priority":3},
		  {"persona":"work.any","capabilities":["llm.chat"],"model":"current","card_chain":["GPU-A"],"default_priority":3}]}`,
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
	card := &groupCard{loaded: loaded}
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "group"), Options{Clock: clk, Profiles: card})
	t.Cleanup(func() { _ = q.Close() })
	return &groupFixture{t: t, q: q, clk: clk, card: card, label: map[string]string{}}
}

// admit queues one job now and names it. session "" is a sessionless job.
func (f *groupFixture) admit(label, persona string, band int, session string) {
	f.t.Helper()
	r := f.q.Admit(AdmitInput{Subject: "s:" + label, Persona: persona, Priority: &band, SessionID: session})
	if r.Error != nil {
		f.t.Fatalf("admit %s: %v", label, r.Error)
	}
	f.label[r.Job.JobID] = label
}

// next runs one dispatch pass at the job boundary and finishes the job it
// started; "" when nothing was dispatched.
func (f *groupFixture) next() string {
	f.t.Helper()
	d, out, err := f.q.Dispatch(f.card)
	if err != nil {
		f.t.Fatalf("Dispatch: %v", err)
	}
	if out != OfferAccepted {
		return ""
	}
	if _, err := f.q.Complete(d.JobID, map[string]string{"ok": "1"}); err != nil {
		f.t.Fatalf("complete %s: %v", f.label[d.JobID], err)
	}
	return f.label[d.JobID]
}

// drain dispatches until the queue is empty, one job run apart.
func (f *groupFixture) drain() []string {
	f.t.Helper()
	var got []string
	for {
		l := f.next()
		if l == "" {
			return got
		}
		got = append(got, l)
		f.clk.Advance(groupJobSecs)
	}
}

// want fails unless the next dispatches are exactly these.
func (f *groupFixture) want(why string, labels ...string) {
	f.t.Helper()
	for _, l := range labels {
		if got := f.next(); got != l {
			f.t.Fatalf("%s: dispatched %q, want %q", why, got, l)
		}
	}
}

// TestRuntimeGroupingTheOperatorsExample is his arrival order in every band:
// the loaded runtime's whole batch runs before the other runtime's, whichever
// one is loaded, though each job outlasts the retired 30s window.
func TestRuntimeGroupingTheOperatorsExample(t *testing.T) {
	t.Parallel()
	arrivals := []struct{ label, persona string }{
		{"A1", "work.a"}, {"A2", "work.a"}, {"B3", "work.b"}, {"A4", "work.a"}, {"B5", "work.b"}, {"A6", "work.a"},
	}
	for _, tc := range []struct {
		name, loaded string
		want         []string
	}{
		{"A loaded", "rt.a", []string{"A1", "A2", "A4", "A6", "B3", "B5"}},
		{"B loaded", "rt.b", []string{"B3", "B5", "A1", "A2", "A4", "A6"}},
	} {
		for band := 1; band <= 5; band++ {
			t.Run(tc.name+"/band "+string(rune('0'+band)), func(t *testing.T) {
				t.Parallel()
				f := newGroupFixture(t, tc.loaded)
				for _, a := range arrivals {
					f.admit(a.label, a.persona, band, "")
					f.clk.Advance(time.Second)
				}
				if got := f.drain(); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("dispatch order = %v, want %v (the loaded runtime's batch first, FIFO only inside a runtime)", got, tc.want)
				}
			})
		}
	}
}

// TestRuntimeGroupingLateArrivalStillGoesFirst: a job for the loaded runtime
// that arrives while the other runtime's job has been waiting far longer than
// the retired window still goes first — nothing was unloaded for it.
func TestRuntimeGroupingLateArrivalStillGoesFirst(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("B1", "work.b", 3, "")
	f.clk.Advance(time.Second)
	f.admit("A1", "work.a", 3, "")
	f.want("A is loaded", "A1")
	f.clk.Advance(100 * time.Second)
	f.admit("A2", "work.a", 3, "") // submitted one by one, after A1 ended
	f.want("A is still loaded and has work", "A2")
	f.want("no A work left", "B1")
}

// TestRuntimeGroupingStrongerBandCutsIn: a stronger band always goes first,
// whatever is loaded; the weaker band's batch follows.
func TestRuntimeGroupingStrongerBandCutsIn(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("A1", "work.a", 3, "")
	f.admit("A2", "work.a", 3, "")
	f.clk.Advance(time.Second)
	f.admit("B", "work.b", 2, "")
	f.want("band 2 beats band 3 at once", "B", "A1", "A2")
}

// TestRuntimeGroupingStarvedJobGoesFirst: the band window sits above the
// grouping. Band 2 never ages, so its window W(2) (the due rank) is the only
// thing that can move this job.
func TestRuntimeGroupingStarvedJobGoesFirst(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("B", "work.b", 2, "")
	f.clk.Advance(800 * time.Second)
	f.admit("A1", "work.a", 2, "")
	f.admit("A2", "work.a", 2, "")
	f.clk.Advance(99 * time.Second) // B has waited 899s of the 900s W(2)
	f.want("B is one second short of its window", "A1")
	f.clk.Advance(time.Second)
	f.want("B is due", "B", "A2")
}

// TestRuntimeGroupingAgedJobGoesFirst: a job that has waited its window W(3)
// ages one band, and a stronger aged band goes first.
func TestRuntimeGroupingAgedJobGoesFirst(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("B", "work.b", 3, "")
	f.clk.Advance(1700 * time.Second)
	f.admit("A1", "work.a", 3, "")
	f.admit("A2", "work.a", 3, "")
	f.clk.Advance(99 * time.Second) // B has waited 1799s of the 1800s W(3)
	f.want("B has not aged yet", "A1")
	f.clk.Advance(time.Second)
	f.want("B aged into band 2", "B", "A2")
}

// TestRuntimeGroupingJobWithNoRuntimeOfItsOwn: a persona bound to whatever
// the card holds never switches it, so it is the loaded runtime's work.
func TestRuntimeGroupingJobWithNoRuntimeOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("B", "work.b", 3, "")
	f.clk.Advance(time.Second)
	f.admit("A", "work.a", 3, "")
	f.clk.Advance(time.Second)
	f.admit("any", "work.any", 3, "")
	f.want("A is loaded: its own job, then the job that runs on it", "A", "any", "B")
}

// TestRuntimeGroupingBandOne: band 1 groups like every band. The one work
// that may cut into the loaded runtime's band-1 batch is a coder turn, 15s
// after the runtime switch; a sessionless band-1 job waits for the batch.
func TestRuntimeGroupingBandOne(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, session string
		after         []string
	}{
		{"coder turn gets through after its window", "ses-coder", []string{"B", "A2"}},
		{"sessionless job waits for the batch", "", []string{"A2", "B"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, "rt.a")
			f.admit("A0", "work.a", 1, "")
			f.want("the pass that observes A loaded", "A0") // the window's anchor
			f.clk.Advance(time.Second)
			f.admit("B", "work.b", 1, tc.session)
			f.clk.Advance(time.Second)
			f.admit("A1", "work.a", 1, "")
			f.admit("A2", "work.a", 1, "")
			f.clk.Advance(12 * time.Second) // 14s after the anchor
			f.want("inside the 15s window", "A1")
			f.clk.Advance(time.Second) // 15s after the anchor
			f.want("at the window's end", tc.after...)
		})
	}
}

// TestRuntimeGroupingAfterARestoreTheLoadedRuntimeLeads: the card served B
// last with a cached prefix, then an external grant took it and the
// resident A was restored. B's job has no cache on a card that holds A: it
// reads cold, so the KV class does not lift it over A's older job.
func TestRuntimeGroupingAfterARestoreTheLoadedRuntimeLeads(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.b")
	f.admit("B0", "work.b", 3, "")
	d, out, err := f.q.Dispatch(f.card)
	if err != nil || out != OfferAccepted {
		t.Fatalf("dispatch B0: out=%v err=%v", out, err)
	}
	f.clk.Advance(groupJobSecs)
	end := float64(f.clk.Now().Unix())
	tim := &wire.Timings{PromptTokens: 100, CachedTokens: 80, GeneratedTokens: 10, Model: "rt.b", Card: "GPU-A",
		KVClassAtStart: wire.KVClassParked, StartedAt: end - groupJobSecs.Seconds(), FinishedAt: end}
	if _, err := f.q.CompleteResult(wire.Result{JobID: d.JobID, Payload: json.RawMessage(`{"ok":true}`), Timings: tim}); err != nil {
		t.Fatalf("complete B0: %v", err)
	}
	f.card.loaded = "rt.a" // an external grant ended and the resident came back
	f.admit("A1", "work.a", 3, "")
	f.clk.Advance(time.Second)
	f.admit("B1", "work.b", 3, "")
	f.want("A is loaded: its older job first", "A1", "B1")
}
