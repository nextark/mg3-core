package queue

// INV-queue-15's fit clause (fit.go; operator 2026-12-01 "skip if doesn't
// fit"): the walk offers a job only to an entry whose context holds its
// prompt estimate plus output reserve, and a job that fits no entry fails at
// once with context_length_exceeded. Every case runs the real Queue over a
// registry of two cards and one remote slot with two profiles.

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// The fixture's contexts: GPU-A runs rt.small (2048), GPU-B rt.big (8192),
// remote-x serves p.small (1024) or p.mid (4096). The largest anywhere is
// 8192.
const fitRemote = "remote-x"

func newFitFixture(t *testing.T) *entryFixture {
	t.Helper()
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	profile := func(name string, ctx string) string {
		return `"` + name + `": {"model": "/m/` + name + `.gguf", "context_tokens": ` + ctx +
			`, "gpu_kv": true, "sha256": "` + digest + `"}`
	}
	reg := loadFixture(t, map[string]string{
		"models.json": `{"models":{
		  "rt.small": {"id":"rt.small","path":"/m/s.gguf","quantization":"Q4_K","context":2048,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.big":   {"id":"rt.big","path":"/m/b.gguf","quantization":"Q4_K","context":8192,"kv_type":"q8_0","size_bytes":1000000}}}`,
		"cards.json": `{
		  "GPU-A": {"uuid":"GPU-A-0","bdf":"0000:01:00.0","vram_floor_mb":100,"resident_lane":"rt.small","resident_model_key":"rt.small"},
		  "GPU-B": {"uuid":"GPU-B-0","bdf":"0000:02:00.0","vram_floor_mb":100,"resident_lane":"rt.big","resident_model_key":"rt.big"},
		  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}},
		  "slots": {"` + fitRemote + `": {"host":"192.0.2.N","port":9096,"enabled":true,"model":"p.small",
		    "profiles": {` + profile("p.small", "1024") + `, ` + profile("p.mid", "4096") + `}}}}`,
		"personas.json": `{"personas":[
		  {"persona":"fit","capabilities":["llm.chat"],"model":"current",
		   "card_chain":["GPU-A@rt.small","GPU-B@rt.big","` + fitRemote + `"],"default_priority":3}]}`,
	})
	card := newEntryCard()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "fit"), Options{Clock: clk, Profiles: card})
	t.Cleanup(func() { _ = q.Close() })
	return &entryFixture{t: t, q: q, clk: clk, card: card, label: map[string]string{}}
}

// fitPayload is a chat payload the shared estimator reads as `tokens`
// prompt tokens, declaring maxTokens (0 = none).
func fitPayload(tokens, maxTokens int) json.RawMessage {
	body := map[string]any{"messages": []map[string]any{{"role": "user", "content": strings.Repeat("x", tokens*4)}}}
	if maxTokens > 0 {
		body["max_tokens"] = maxTokens
	}
	b, _ := json.Marshal(body)
	return b
}

// admitFit queues one "fit" job of the given size.
func (f *entryFixture) admitFit(label string, tokens, maxTokens int) string {
	f.t.Helper()
	r := f.q.Admit(AdmitInput{Subject: "s:" + label, Persona: "fit", Payload: fitPayload(tokens, maxTokens)})
	if r.Error != nil {
		f.t.Fatalf("admit %s: %v", label, r.Error)
	}
	if r.Job.PromptEstimate != tokens {
		f.t.Fatalf("admit %s: prompt estimate %d, want %d", label, r.Job.PromptEstimate, tokens)
	}
	f.label[r.Job.JobID] = label
	return r.Job.JobID
}

// history records one completed "fit" generation of `generated` tokens.
func (f *entryFixture) history(id string, generated int64) {
	f.t.Helper()
	now := float64(f.clk.Now().Unix())
	done := Job{JobID: id, Persona: "fit", Priority: 3, Status: StatusDone, QueuedAt: now - 20, StartedAt: now - 10, FinishedAt: now}
	if err := f.q.store.insert(done, now); err != nil {
		f.t.Fatalf("insert history: %v", err)
	}
	if err := f.q.store.recordTelemetry(id, &wire.Timings{GeneratedTokens: generated, KVClassAtStart: wire.KVClassCold}); err != nil {
		f.t.Fatalf("record history: %v", err)
	}
}

// TestFitOffersOnlyAnEntryTheJobFits: a job larger than the first entry's
// context runs on the next entry it fits, never on the first; a small job
// still takes the first.
func TestFitOffersOnlyAnEntryTheJobFits(t *testing.T) {
	t.Parallel()
	f := newFitFixture(t)
	f.admitFit("big", 3000, 0)
	if got := f.next(); got != "big@GPU-B" {
		t.Fatalf("dispatched %q, want big@GPU-B (3000 tokens never on GPU-A's 2048)", got)
	}
	f.admitFit("small", 100, 0)
	if got := f.next(); got != "small@GPU-A" {
		t.Fatalf("dispatched %q, want small@GPU-A", got)
	}
}

// TestFitRemoteSlotReadsItsLoadedProfile: on a remote slot the job is served
// on the profile the slot reports, so it fits p.mid and not p.small; a free
// entry it does not fit names the context_fit_deferred hold.
func TestFitRemoteSlotReadsItsLoadedProfile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ loaded, want string }{{"p.small", ""}, {"p.mid", "j@" + fitRemote}} {
		t.Run(tc.loaded, func(t *testing.T) {
			t.Parallel()
			f := newFitFixture(t)
			f.card.busy["GPU-B"] = true
			f.card.loaded[fitRemote] = tc.loaded
			id := f.admitFit("j", 3000, 0)
			if got := f.next(); got != tc.want {
				t.Fatalf("dispatched %q, want %q", got, tc.want)
			}
			if tc.want == "" {
				if h := f.q.WaitHolds()[id]; h.Reason != string(ContextFitDeferred) {
					t.Fatalf("wait hold %q, want %q", h.Reason, ContextFitDeferred)
				}
			}
		})
	}
}

// TestFitFailsAJobThatFitsNoEntry: a job larger than every entry's largest
// context fails in the first pass with the typed code and the figures, and
// is offered nowhere.
func TestFitFailsAJobThatFitsNoEntry(t *testing.T) {
	t.Parallel()
	f := newFitFixture(t)
	id := f.admitFit("huge", 9000, 0)
	if got := f.next(); got != "" {
		t.Fatalf("dispatched %q, want nothing", got)
	}
	j, err := f.q.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusError || !strings.HasPrefix(j.Error, wire.CodeContextLength+":") {
		t.Fatalf("status %s error %q, want error %s", j.Status, j.Error, wire.CodeContextLength)
	}
	for _, fig := range []string{"9000", "8192"} {
		if !strings.Contains(j.Error, fig) {
			t.Errorf("error %q does not name %s", j.Error, fig)
		}
	}
	if len(f.card.ran) != 0 {
		t.Fatalf("offered %v, want no offer", f.card.ran)
	}
}

// TestFitOutputReserve: the reserve is the declared budget when the request
// has one, else the persona's largest observed completion, else nothing.
func TestFitOutputReserve(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		history   int64 // 0 = no history
		tokens    int
		maxTokens int
		want      string
	}{
		{"no history: prompt-only fit", 0, 2000, 0, "j@GPU-A"},
		{"history reserve pushes past the first entry", 5000, 1000, 0, "j@GPU-B"},
		{"declared max_tokens overrides history", 5000, 1000, 500, "j@GPU-A"},
		// prompt+reserve fits nowhere (largest 8192): the reserve yields, but
		// only to the largest window, never to GPU-A where the prompt fits.
		{"an outlier reserve yields to the largest entry", 100000, 1000, 0, "j@GPU-B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFitFixture(t)
			if tc.history > 0 {
				f.history("h-1", 200)
				f.history("h-2", tc.history)
			}
			f.admitFit("j", tc.tokens, tc.maxTokens)
			if got := f.next(); got != tc.want {
				t.Fatalf("dispatched %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFitLegacyRowIsNeverGated: a row with no estimate (written before the
// fit columns) is not gated and not failed, whatever its payload.
func TestFitLegacyRowIsNeverGated(t *testing.T) {
	t.Parallel()
	f := newFitFixture(t)
	now := float64(f.clk.Now().Unix())
	legacy := Job{JobID: "legacy-1", Persona: "fit", Priority: 3, Status: StatusQueued, QueuedAt: now,
		Payload: fitPayload(9000, 0), UpdatedAt: now}
	if err := f.q.store.insert(legacy, now); err != nil {
		t.Fatal(err)
	}
	f.label["legacy-1"] = "legacy"
	if got := f.next(); got != "legacy@GPU-A" {
		t.Fatalf("dispatched %q, want legacy@GPU-A (no estimate: no gate)", got)
	}
}

// TestFitSkipIsNotARefusal: passes that skip the only free entry for fit
// trip neither the source breaker nor a refusal cooldown; the job runs the
// moment an entry it fits frees.
func TestFitSkipIsNotARefusal(t *testing.T) {
	t.Parallel()
	f := newFitFixture(t)
	f.card.busy["GPU-B"] = true
	id := f.admitFit("j", 3000, 0)
	for range 20 {
		if got := f.next(); got != "" {
			t.Fatalf("dispatched %q while only too-small entries were free", got)
		}
	}
	j, _ := f.q.Get(id)
	if f.q.breaker.held(*j, f.clk.Now()) {
		t.Fatal("fit-skips tripped the source breaker")
	}
	f.card.busy["GPU-B"] = false
	if got := f.next(); got != "j@GPU-B" {
		t.Fatalf("dispatched %q, want j@GPU-B at once", got)
	}
}

// TestMigrationV10ToV11FitColumns: a schema 10 store gains the fit columns
// before the blobs; its rows read no estimate (never gated) and a new row
// keeps both facts.
func TestMigrationV10ToV11FitColumns(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/queue.sqlite3"
	buildV8Store(t, path)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range append(append(append([]string{}, v9Migration...), v10Migration...), `PRAGMA user_version=10`) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("build v10 store: %v", err)
		}
	}
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrate: %v", err)
	}
	defer st.Close()
	if v, err := readVersion(t, path); err != nil || v != 11 {
		t.Fatalf("user_version = %d (%v), want 11", v, err)
	}
	old, ok, err := st.findByID("q-big")
	if err != nil || !ok {
		t.Fatalf("q-big lost: %v", err)
	}
	if old.PromptEstimate != 0 || old.MaxOutputTokens != 0 {
		t.Fatalf("pre-v11 row reads estimate %d / max %d, want 0 / 0 (unknown)", old.PromptEstimate, old.MaxOutputTokens)
	}
	fresh := Job{JobID: "n-1", Persona: "fit", Priority: 3, Status: StatusQueued, QueuedAt: 1, PromptEstimate: 1234, MaxOutputTokens: 56}
	if err := st.insert(fresh, 1); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.findLightByID("n-1")
	if err != nil || got.PromptEstimate != 1234 || got.MaxOutputTokens != 56 {
		t.Fatalf("new row reads %d / %d (%v), want 1234 / 56", got.PromptEstimate, got.MaxOutputTokens, err)
	}
	cols := jobColumns(t, path)
	if tail := strings.Join(cols[len(cols)-3:], ","); tail != "payload,error,result" {
		t.Fatalf("last columns %s, want the blobs last", tail)
	}
}
