package gateway

// The render lane (docs/QUEUE_PLAN.md C.4-C.5, INV-queue-26) over the real
// queue and the real arbiter: a card parks between two render jobs of one
// executor and is released at once for LLM work; a job that stops reporting
// fails render_stalled and frees its card; a cancel reaches the executor
// through its progress answer; backend_failed counts on the entry breaker; a
// slot's second poll replaces its first and a busy slot is refused; and one
// job keeps one arbiter claim however often it is retried.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

const (
	laneCardA = "card-GPU-aaaaaaaa-0000-0000-0000-00000000000a"
	laneCardB = "card-GPU-bbbbbbbb-0000-0000-0000-00000000000b"
)

// laneClock is a manually advanced clock safe across the poll goroutines.
type laneClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *laneClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *laneClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }
func (c *laneClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// laneCall is one recorded arbiter call of the lane.
type laneCall struct {
	action leaseAction
	owner  string
	job    string
	state  string
}

type laneFixture struct {
	t     *testing.T
	s     *Server
	q     *queue.Queue
	arb   *arbiter.Arbiter
	clk   *laneClock
	mu    sync.Mutex
	calls []laneCall
}

func newLaneFixture(t *testing.T) *laneFixture {
	t.Helper()
	return newLaneFixtureBeat(t, 180)
}

// newLaneFixtureBeat is newLaneFixture with the cards' heartbeat timeout the
// test names (seconds).
func newLaneFixtureBeat(t *testing.T, heartbeatTimeout int) *laneFixture {
	t.Helper()
	dir := t.TempDir()
	card := func(uuid, bdf string) string {
		return `{"uuid": "` + uuid + `", "bdf": "` + bdf + `", "vram_floor_mb": 3000,
			"resident_lane": "chat.t", "resident_model_key": "chat.t",
			"flip_hold_secs": 60, "heartbeat_timeout_secs": ` + strconv.Itoa(heartbeatTimeout) + `, "refusal_fresh_secs": 120,
			"managed_idle_flip_secs": 30, "min_ttl_secs": 30, "max_ttl_secs": 7200}`
	}
	files := map[string]string{
		"models.json": `{"models": {"chat.t": {"id": "chat.t", "path": "/m/chat.t.gguf",
			"quantization": "Q6_K_M", "context": 4096, "kv_type": "Q8_K", "size_bytes": 1000}}}`,
		"cards.json": `{"cards": [` + card(laneCardA, "00000000:01:00.0") + `,` + card(laneCardB, "00000000:02:00.0") + `],
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}},
			"render": {"executors": {"persona-a": {"cards": ["` + laneCardA + `", "` + laneCardB + `"], "capacity": 100}}}}`,
		"personas.json": `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"],
			"model": "chat.t", "card_chain": ["` + laneCardA + `"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	clk := &laneClock{now: time.Unix(1_730_000_000, 0)}
	profiles := NewReportedProfiles(reg)
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk, Profiles: profiles})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	arb, err := arbiter.New(reg, reg.Cards(), filepath.Join(dir, "arbiter.sqlite3"), stubVRAM{})
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	s, err := New(reg, q, arb, Options{GenStorePath: filepath.Join(dir, "generations.sqlite3"), Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	profiles.SetRenderRuntime(s.render.RenderRuntime)
	f := &laneFixture{t: t, s: s, q: q, arb: arb, clk: clk}
	orig := s.render.call
	s.render.call = func(a leaseAction, r arbiter.Request) arbiter.Result {
		res := orig(a, r)
		f.mu.Lock()
		f.calls = append(f.calls, laneCall{action: a, owner: r.Owner, job: r.JobID, state: res.State})
		f.mu.Unlock()
		return res
	}
	return f
}

// laneSeam is the pumps' seam reduced to the two channels: the LLM channel
// accepts, the render channel is the lane.
type laneSeam struct{ l *RenderLane }

func (laneSeam) Offer(wire.Dispatched) queue.OfferOutcome { return queue.OfferRefused }
func (laneSeam) Cancel(string) error                      { return nil }
func (s laneSeam) EntryFree(e string) bool {
	_, busy := s.l.RenderBusy(e)
	return !busy
}
func (laneSeam) OfferEntry(string, wire.Dispatched) queue.OfferOutcome { return queue.OfferAccepted }
func (s laneSeam) RenderEntryFree(e, x string, p int) bool             { return s.l.RenderEntryFree(e, x, p) }
func (s laneSeam) OfferRender(e string, d wire.Dispatched) queue.OfferOutcome {
	return s.l.OfferRender(e, d)
}

func (f *laneFixture) register(ref string, prio int, cards ...string) queue.Job {
	f.t.Helper()
	j, _, err := f.q.AdmitRender(queue.RenderInput{Executor: "persona-a", ExternalRef: ref,
		Priority: json.Number(strings.TrimSpace(itoaTest(prio))), Model: "model-render", Media: "video", Cards: cards})
	if err != nil {
		f.t.Fatalf("AdmitRender: %v", err)
	}
	return j
}

func itoaTest(n int) string { b, _ := json.Marshal(n); return string(b) }

// assign registers a slot on card, runs one dispatch pass and answers the
// assignment the slot received (nil when none).
func (f *laneFixture) assign(slot, card string) *renderAssignment {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f.t.Cleanup(cancel)
	s, refusal := f.s.render.register(ctx, "persona-a", slot, []string{card})
	if s == nil {
		f.t.Fatalf("register %s: %s", slot, refusal)
	}
	// Two passes: the arbiter answers the first external claim on a card
	// whose resident it must stop with one busy flip step (the legacy
	// route's client rides it the same way); the next pass after the
	// refusal cooldown takes the card.
	for pass := 0; pass < 2; pass++ {
		if _, _, err := f.q.Dispatch(laneSeam{f.s.render}); err != nil {
			f.t.Fatalf("Dispatch: %v", err)
		}
		select {
		case a := <-s.ch:
			return a
		default:
		}
		f.clk.advance(time.Second)
	}
	f.s.render.leave(s)
	return nil
}

// post sends one body to a route and answers the status and decoded body.
func (f *laneFixture) post(path, body string) (int, map[string]any) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (f *laneFixture) progress(a *renderAssignment) (int, map[string]any) {
	return f.post("/v1/render/jobs/"+a.JobID+"/progress",
		`{"lease_id":"`+a.LeaseID+`","phase":"sampling","step":3,"steps":30,"rate":1.8,"unit":"it/s"}`)
}

func (f *laneFixture) finish(a *renderAssignment, status, code string) (int, map[string]any) {
	body := `{"lease_id":"` + a.LeaseID + `","status":"` + status + `"`
	if code != "" {
		body += `,"code":"` + code + `","message":"comfy died"`
	}
	return f.post("/v1/render/jobs/"+a.JobID+"/finish", body+`,"steps":30,"rate":1.8,"unit":"it/s","load_ms":38000}`)
}

func (f *laneFixture) releases() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.action == leaseRelease {
			n++
		}
	}
	return n
}

func TestHandoverParksForTheNextRenderJob(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	first := f.register("1", 3, laneCardA)
	f.clk.advance(time.Second)
	second := f.register("2", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil || a.JobID != first.JobID || a.LeaseID != renderOwnerPrefix+first.JobID || a.HeartbeatSecs != 30 ||
		a.Card != laneCardA || a.Model != "model-render" || a.Media != "video" {
		t.Fatalf("assignment = %+v, want the first job on card A under render:<job_id>, heartbeat 30 s", a)
	}
	if st, body := f.finish(a, "done", ""); st != http.StatusOK || body["state"] != "done" {
		t.Fatalf("finish = %d %v", st, body)
	}
	if f.releases() != 0 {
		t.Fatal("the lease was released between two render jobs of one executor; want it parked")
	}
	if rt := f.s.render.RenderRuntime(laneCardA); rt != "render:model-render" {
		t.Fatalf("parked runtime = %q, want render:model-render", rt)
	}
	b := f.assign("s1", laneCardA)
	if b == nil || b.JobID != second.JobID || b.LeaseID != a.LeaseID {
		t.Fatalf("second assignment = %+v, want the second job on the parked lease %s", b, a.LeaseID)
	}
	if f.releases() != 0 {
		t.Fatal("a release happened across the handover")
	}
	if j, _ := f.q.Get(first.JobID); j.Status != queue.StatusDone || j.ExecutedEntry != laneCardA || j.ExecutedRuntime != "render:model-render" {
		t.Fatalf("first job = %s on %s runtime %s, want done on A as render:model-render", j.Status, j.ExecutedEntry, j.ExecutedRuntime)
	}
	gens, _ := f.q.RecentGenerations(5)
	if len(gens) != 1 || gens[0].Kind != queue.KindRender || gens[0].Steps != 30 || gens[0].Timings.SwitchMs != 38000 ||
		gens[0].Timings.Model != "render:model-render" || gens[0].Timings.Card != laneCardA {
		t.Fatalf("telemetry = %+v, want one render row (30 steps, load 38000 ms, render:model-render on A)", gens)
	}
}

func TestHandoverReleasesForAnLLMJob(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	f.register("1", 1, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil {
		t.Fatal("no assignment")
	}
	f.register("2", 1, laneCardA) // an available same-model continuation
	p := 1
	if r := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Priority: &p, Payload: json.RawMessage(`{"messages":[]}`)}); r.Error != nil {
		t.Fatalf("Admit: %v", r.Error)
	}
	if st, _ := f.finish(a, "done", ""); st != http.StatusOK {
		t.Fatalf("finish = %d", st)
	}
	if f.releases() != 1 || f.s.render.RenderRuntime(laneCardA) != "" {
		t.Fatalf("releases = %d runtime %q, want the lease released at once for the LLM job", f.releases(), f.s.render.RenderRuntime(laneCardA))
	}
}

func TestStalledJobFailsAndFreesTheCard(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	j := f.register("1", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if st, body := f.progress(a); st != http.StatusOK || body["state"] != "running" {
		t.Fatalf("progress = %d %v, want running", st, body)
	}
	f.clk.advance(179 * time.Second)
	f.s.render.Sweep()
	if got, _ := f.q.Get(j.JobID); got.Status != queue.StatusRunning {
		t.Fatalf("at 179 s the job is %s, want still running (one late beat never kills it)", got.Status)
	}
	f.clk.advance(time.Second)
	f.s.render.Sweep()
	got, _ := f.q.Get(j.JobID)
	if got.Status != queue.StatusError || !strings.HasPrefix(got.Error, queue.RenderStalledCode+":") {
		t.Fatalf("stalled job = %s %q, want error render_stalled", got.Status, got.Error)
	}
	if f.releases() != 1 {
		t.Fatalf("releases = %d, want the card freed", f.releases())
	}
	if _, busy := f.s.render.RenderBusy(laneCardA); busy {
		t.Fatal("the card still reads busy after the stall")
	}
	if st, body := f.progress(a); st != http.StatusGone || body["upstream_code"] != "render_job_finished" {
		t.Fatalf("progress after the stall = %d %v, want 410 render_job_finished", st, body)
	}
	if m := f.s.render.RenderMetrics(); m.Stalled24h != 1 || m.Running != 0 {
		t.Fatalf("metrics = %+v, want one stall and nothing running", m)
	}
}

func TestCancelReachesTheExecutor(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	j := f.register("1", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if st, body := f.post("/v1/jobs/"+j.JobID+"/cancel", ""); st != http.StatusOK || body["status"] != "running" {
		t.Fatalf("cancel = %d %v, want 200 running (the executor stops it)", st, body)
	}
	if st, body := f.progress(a); st != http.StatusOK || body["state"] != "cancel" {
		t.Fatalf("progress after cancel = %d %v, want cancel", st, body)
	}
	if st, _ := f.finish(a, "cancelled", ""); st != http.StatusOK {
		t.Fatalf("finish cancelled = %d", st)
	}
	if got, _ := f.q.Get(j.JobID); got.Status != queue.StatusCancelled {
		t.Fatalf("job = %s, want cancelled", got.Status)
	}
	// A queued render job is cancelled in place.
	queued := f.register("2", 3, laneCardB)
	if st, body := f.post("/v1/jobs/"+queued.JobID+"/cancel", ""); st != http.StatusOK || body["status"] != "cancelled" {
		t.Fatalf("queued cancel = %d %v, want cancelled", st, body)
	}
}

func TestBackendFailedCountsOnTheEntryBreaker(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	for i := 1; i <= 3; i++ {
		j := f.register("bf-"+itoaTest(i), 3, laneCardA)
		a := f.assign("s1", laneCardA)
		if a == nil || a.JobID != j.JobID {
			t.Fatalf("round %d: assignment %+v, want %s", i, a, j.JobID)
		}
		if st, _ := f.finish(a, "error", "backend_failed"); st != http.StatusOK {
			t.Fatalf("finish = %d", st)
		}
		if got, _ := f.q.Get(j.JobID); !strings.HasPrefix(got.Error, wire.CodeRunFailed+":") {
			t.Fatalf("backend_failed error = %q, want run_failed (the entry breaker's code)", got.Error)
		}
	}
	// Three accept-then-fail runs demote (card A, render:model-render): the walk
	// skips it although a slot waits there.
	f.register("after", 3, laneCardA)
	if a := f.assign("s1", laneCardA); a != nil {
		t.Fatalf("assignment %+v on a demoted entry", a)
	}
	// Any other code is a render_error and counts nothing.
	g := newLaneFixture(t)
	j := g.register("x", 3, laneCardA)
	a := g.assign("s1", laneCardA)
	if st, _ := g.finish(a, "error", "oom_in_workflow"); st != http.StatusOK {
		t.Fatalf("finish = %d", st)
	}
	if got, _ := g.q.Get(j.JobID); !strings.HasPrefix(got.Error, queue.RenderErrorCode+":oom_in_workflow: ") {
		t.Fatalf("other error = %q, want render_error:oom_in_workflow: …", got.Error)
	}
}

func TestSlotReplacedAndSlotBusy(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	first := make(chan int, 1)
	go func() {
		st, _ := f.post("/v1/render/next", `{"executor":"persona-a","slot":"s1","cards":["`+laneCardA+`"],"wait_secs":30}`)
		first <- st
	}()
	// Wait for the first poll to be listed, then poll again for the slot.
	deadline := time.Now().Add(5 * time.Second)
	for f.s.render.RenderMetrics().SlotsWaiting == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	j := f.register("1", 3, laneCardA)
	second := make(chan map[string]any, 1)
	go func() {
		_, body := f.post("/v1/render/next", `{"executor":"persona-a","slot":"s1","cards":["`+laneCardA+`"],"wait_secs":30}`)
		second <- body
	}()
	select {
	case st := <-first:
		if st != http.StatusConflict {
			t.Fatalf("replaced poll = %d, want 409 render_slot_replaced", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced poll never answered")
	}
	for f.s.render.RenderMetrics().SlotsWaiting == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, _, err := f.q.Dispatch(laneSeam{f.s.render}); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if body := <-second; body["job_id"] != j.JobID {
		t.Fatalf("second poll = %v, want the assignment", body)
	}
	if st, body := f.post("/v1/render/next", `{"executor":"persona-a","slot":"s1","cards":["`+laneCardA+`"],"wait_secs":1}`); st != http.StatusConflict || body["upstream_code"] != "render_slot_busy" {
		t.Fatalf("poll of a busy slot = %d %v, want 409 render_slot_busy", st, body)
	}
}

func TestStableClaimOwnerAcrossRetries(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	// A stronger external holder keeps card A.
	if res := f.arb.Acquire(arbiter.Request{Card: laneCardA, Owner: "gpu-other-0123456789ab", Priority: 1,
		TTLSeconds: 600, OwnerPID: os.Getpid(), JobID: "held"}); res.State != "granted" {
		t.Fatalf("holder acquire = %s", res.State)
	}
	j := f.register("1", 3, laneCardA)
	for i := 0; i < 3; i++ {
		if a := f.assign("s1", laneCardA); a != nil {
			t.Fatalf("retry %d: assigned %+v while the card is held", i, a)
		}
		f.clk.advance(10 * time.Second) // past the refusal cooldown
	}
	f.mu.Lock()
	owners := map[string]bool{}
	acquires := 0
	for _, c := range f.calls {
		if c.action == leaseAcquire {
			acquires++
			owners[c.owner] = true
		}
	}
	f.mu.Unlock()
	if acquires < 2 || len(owners) != 1 || !owners[renderOwnerPrefix+j.JobID] {
		t.Fatalf("acquires = %d owners %v, want every retry under render:<job_id>", acquires, owners)
	}
	claims, err := f.arb.ExternalClaims()
	if err != nil {
		t.Fatalf("ExternalClaims: %v", err)
	}
	waiting := 0
	for _, c := range claims {
		if c.State == arbiter.ExternalWaiting && c.Card == laneCardA {
			waiting++
			if c.Holder != renderOwnerPrefix+j.JobID {
				t.Fatalf("waiting claim holder = %q, want render:<job_id>", c.Holder)
			}
		}
	}
	if waiting != 1 {
		t.Fatalf("waiting claims on A = %d, want one claim for the job across its retries", waiting)
	}
	if h := f.s.render.RenderHoldCause(laneCardA, "persona-a", 3); h != queue.ExecutorAbsent {
		// no slot waits after the passes: the cause reads executor_absent
		t.Fatalf("hold cause with no slot = %q", h)
	}
}

// TestLegacyStatusNamesTheLaneLeasesExecutor: the legacy status read names a
// render-lane lease's holder by its executor, running and parked, so the
// executor's clock-band watcher proves its own lease (Persona-A's
// tools/gpu_clock_watch.sh reads `client`; QUEUE_PLAN Packet D).
func TestLegacyStatusNamesTheLaneLeasesExecutor(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	f.register("1", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil {
		t.Fatal("no assignment")
	}
	status := func(when string) {
		t.Helper()
		st, body := f.post("/api/gpu/lease", `{"client":"persona-a","action":"status","resource":{"kind":"gpu","device_uuid":"`+laneCardA+`"}}`)
		if st != http.StatusOK || body["leased"] != true || body["client"] != "persona-a" || body["lease_id"] != a.LeaseID {
			t.Fatalf("status %s = %d %v, want leased by persona-a under %s", when, st, body, a.LeaseID)
		}
	}
	status("while the job runs")
	f.clk.advance(time.Second)
	f.register("2", 3, laneCardA) // the finish parks the lease for this job
	if st, _ := f.finish(a, "done", ""); st != http.StatusOK || f.releases() != 0 {
		t.Fatalf("finish = %d, releases %d; want the lease parked", st, f.releases())
	}
	status("while the lease is parked")
}

// A render job answered busy on one card and run on another leaves no claim on
// the first, and none anywhere once it ends: a stale render:<job_id> claim kept
// weaker work off an emptied card for its freshness window (review 2026-11-25).
func TestARenderJobRunningElsewhereWithdrawsItsOtherClaims(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	if res := f.arb.Acquire(arbiter.Request{Card: laneCardA, Owner: "gpu-other-0123456789ab", Priority: 1,
		TTLSeconds: 600, OwnerPID: os.Getpid(), JobID: "held"}); res.State != "granted" {
		t.Fatalf("holder acquire = %s", res.State)
	}
	j := f.register("1", 3, laneCardA, laneCardB)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, refusal := f.s.render.register(ctx, "persona-a", "s1", []string{laneCardA, laneCardB})
	if s == nil {
		t.Fatalf("register: %s", refusal)
	}
	var a *renderAssignment
	for pass := 0; pass < 3 && a == nil; pass++ {
		if _, _, err := f.q.Dispatch(laneSeam{f.s.render}); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		select {
		case a = <-s.ch:
		default:
			f.clk.advance(time.Second)
		}
	}
	if a == nil || a.Card != laneCardB {
		t.Fatalf("assignment = %+v, want the job on card B", a)
	}
	f.mu.Lock()
	triedA := false
	for _, c := range f.calls {
		triedA = triedA || (c.action == leaseAcquire && c.owner == renderOwnerPrefix+j.JobID && c.state != "granted")
	}
	f.mu.Unlock()
	if !triedA {
		t.Fatal("the job was never answered busy on card A: the test proves nothing")
	}
	claimsOf := func() []string {
		claims, err := f.arb.ExternalClaims()
		if err != nil {
			t.Fatalf("ExternalClaims: %v", err)
		}
		var out []string
		for _, c := range claims {
			if c.State == arbiter.ExternalWaiting && c.Holder == renderOwnerPrefix+j.JobID {
				out = append(out, c.Card)
			}
		}
		return out
	}
	if got := claimsOf(); len(got) != 0 {
		t.Fatalf("waiting claims of the running job = %v, want none (it runs on B)", got)
	}
	if code, body := f.finish(a, "done", ""); code != http.StatusOK {
		t.Fatalf("finish = %d %v", code, body)
	}
	if got := claimsOf(); len(got) != 0 {
		t.Fatalf("waiting claims after the job ended = %v, want none", got)
	}
}

// A poll that times out after an offer answered its slot still reads the
// assignment: leave reports the answer in flight, never a 204 that drops a job
// already marked running (review 2026-11-25).
func TestAPollTimingOutAfterItsAssignmentStillReadsIt(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	f.register("1", 3, laneCardA)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, refusal := f.s.render.register(ctx, "persona-a", "s1", []string{laneCardA})
	if s == nil {
		t.Fatalf("register: %s", refusal)
	}
	for pass := 0; pass < 2 && len(s.ch) == 0; pass++ {
		if _, _, err := f.q.Dispatch(laneSeam{f.s.render}); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		f.clk.advance(time.Second)
	}
	if len(s.ch) == 0 {
		t.Fatal("no assignment was offered: the test proves nothing")
	}
	if f.s.render.leave(s) {
		t.Fatal("leave reported the slot finished with its assignment unread: the poll would answer 204 and drop the job")
	}
	if a := <-s.ch; a == nil {
		t.Fatal("the slot's answer is nil, want the assignment")
	}
}

// A refused park renewal that ends in a fresh lease for a slot whose poll is
// already gone releases that fresh lease and never re-parks the released one
// (review 2026-11-25: the fresh lease was orphaned until its TTL).
func TestAGoneSlotAfterARefusedParkRenewalLeaksNoLease(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	first := f.register("1", 3, laneCardA)
	f.clk.advance(time.Second)
	second := f.register("2", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil || a.JobID != first.JobID {
		t.Fatalf("first assignment = %+v", a)
	}
	if st, _ := f.finish(a, "done", ""); st != http.StatusOK {
		t.Fatalf("finish = %d", st)
	}
	if f.s.render.RenderRuntime(laneCardA) == "" {
		t.Fatal("no park after the first job: the test proves nothing")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, refusal := f.s.render.register(ctx, "persona-a", "s1", []string{laneCardA})
	if s == nil {
		t.Fatalf("register: %s", refusal)
	}
	orig := f.s.render.call
	var released []string
	f.s.render.call = func(act leaseAction, r arbiter.Request) arbiter.Result {
		switch {
		case act == leaseRenew:
			return arbiter.Result{State: "refused"}
		case act == leaseAcquire && r.Owner == renderOwnerPrefix+second.JobID:
			cancel() // the poll ends while the fresh claim is granted
			return arbiter.Result{State: "granted"}
		case act == leaseRelease:
			released = append(released, r.Owner)
		}
		return orig(act, r)
	}
	if out := f.s.render.OfferRender(laneCardA, wire.Dispatched{JobID: second.JobID, Executor: "persona-a", Priority: 3}); out != queue.OfferBusy {
		t.Fatalf("offer to a gone slot = %v, want busy", out)
	}
	if rt := f.s.render.RenderRuntime(laneCardA); rt != "" {
		t.Fatalf("parked runtime = %q after its lease was released, want no park", rt)
	}
	freshReleased := false
	for _, o := range released {
		freshReleased = freshReleased || o == renderOwnerPrefix+second.JobID
	}
	if !freshReleased {
		t.Fatalf("releases = %v, want the fresh lease %s released (nobody runs its job)", released, renderOwnerPrefix+second.JobID)
	}
}

// A render job that ended outside the lane frees its lease and slot at the
// executor's next report (410), not at the 180 s stall sweep (review 2026-11-25).
func TestAJobEndedElsewhereFreesItsLeaseAtTheNextReport(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	j := f.register("1", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil {
		t.Fatal("no assignment")
	}
	if _, err := f.q.Fail(j.JobID, "test_ended", "ended outside the lane"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	before := f.releases()
	if st, _ := f.progress(a); st != http.StatusGone {
		t.Fatalf("progress for an ended job = %d, want 410", st)
	}
	if f.s.render.runFor(j.JobID) != nil {
		t.Fatal("the lane still tracks a job that ended")
	}
	if f.releases() == before {
		t.Fatal("the ended job's lease was not released at its 410")
	}
}

// A poll that ends (its deadline, its caller) while the lane is claiming a
// card for it is answered by that offer, whatever the claim's outcome. A
// refused claim used to put the dead slot back in line: the poll's handler,
// told by leave that the offer would resolve the slot, waited on it for
// ever, and every later pass claimed the card for a poll nobody held. The
// test drives the lane exactly as handleRenderNext does at its deadline.
func TestAPollThatEndsDuringARefusedClaimIsAnswered(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	f.register("1", 3, laneCardA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	claiming, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	orig := f.s.render.call
	f.s.render.call = func(a leaseAction, r arbiter.Request) arbiter.Result {
		if a == leaseAcquire {
			once.Do(func() { close(claiming) })
			<-answer
			return arbiter.Result{State: "busy"}
		}
		return orig(a, r)
	}
	slot, refusal := f.s.render.register(ctx, "persona-a", "s1", []string{laneCardA})
	if slot == nil {
		t.Fatalf("register: %s", refusal)
	}
	offered := make(chan error, 1)
	go func() {
		_, _, err := f.q.Dispatch(laneSeam{f.s.render})
		offered <- err
	}()
	<-claiming // the lane claims the card for the slot
	cancel()   // the poll's deadline passes
	if f.s.render.leave(slot) {
		t.Fatal("a slot an offer has claimed is resolved by that offer, not by leave")
	}
	close(answer) // the claim comes back busy
	select {
	case a := <-slot.ch:
		if a != nil {
			t.Fatalf("the ended poll was handed job %s", a.JobID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the poll is never answered: the refused claim put its slot back in line")
	}
	if err := <-offered; err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if m := f.s.render.RenderMetrics(); m.SlotsWaiting != 0 {
		t.Fatalf("slots_waiting = %d after the poll ended, want 0", m.SlotsWaiting)
	}
	if f.s.render.RenderEntryFree(laneCardA, "persona-a", 3) {
		t.Fatal("the entry reads free for a slot nobody polls")
	}
}

// A park whose deadline passes while an offer renews its lease for the next
// job belongs to that job. The sweeper used to drop the lapsed park and
// release its lease after the renewal was granted: the job ran with no lease
// until its next beat, and the arbiter could hand the card to other work.
func TestTheSweeperLeavesAParkAnOfferIsRenewing(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	first := f.register("1", 3, laneCardA)
	f.clk.advance(time.Second)
	second := f.register("2", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil || a.JobID != first.JobID {
		t.Fatalf("first assignment = %+v", a)
	}
	if st, _ := f.finish(a, "done", ""); st != http.StatusOK {
		t.Fatalf("finish = %d", st)
	}
	if f.s.render.RenderRuntime(laneCardA) == "" {
		t.Fatal("fixture: the finished job's lease is not parked for the next one")
	}
	f.clk.advance(31 * time.Second) // past the park's 30 s deadline
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if slot, refusal := f.s.render.register(ctx, "persona-a", "s1", []string{laneCardA}); slot == nil {
		t.Fatalf("register: %s", refusal)
	}
	orig := f.s.render.call
	releasing, renewed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.s.render.call = func(act leaseAction, r arbiter.Request) arbiter.Result {
		switch {
		case act == leaseRenew && r.Owner == a.LeaseID && r.JobID == second.JobID:
			// The sweeper passes while the renewal is in flight. Before the
			// fix it dropped the park and reached its release; now it finds
			// nothing to release and returns.
			swept := make(chan struct{})
			go func() { defer close(swept); f.s.render.Sweep() }()
			select {
			case <-releasing:
			case <-swept:
			}
			res := orig(act, r)
			close(renewed)
			return res
		case act == leaseRelease && r.Owner == a.LeaseID:
			once.Do(func() { close(releasing) })
			<-renewed // the release lands after the renewal was granted
		}
		return orig(act, r)
	}
	if out := f.s.render.OfferRender(laneCardA, wire.Dispatched{JobID: second.JobID, Executor: "persona-a", Priority: 3, RenderModel: "model-render"}); out != queue.OfferAccepted {
		t.Fatalf("offer = %v, want the renewal of the parked lease accepted", out)
	}
	run := f.s.render.runFor(second.JobID)
	if run == nil {
		t.Fatal("no run recorded for the accepted job")
	}
	leases, err := f.arb.OpenLeases()
	if err != nil {
		t.Fatal(err)
	}
	for _, ls := range leases {
		if ls.LeaseID == run.leaseID {
			return
		}
	}
	t.Fatalf("job %s runs on lease %s, which the arbiter no longer holds: the park's lapse released it", second.JobID, run.leaseID)
}

// The async route answers one body and never blocks (docs/contracts/gateway.md).
// A streaming request whose generation is not done gets the receipt at once;
// one that finds it completed gets the replay instead of the receipt.
func TestAsyncStreamAnswersOnceAndNeverWaits(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	post := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions/async",
				strings.NewReader(`{"model":"chat.t","stream":true,"meta":{"idempotency_uid":"`+strings.Repeat("ab", 32)+`"},"messages":[{"role":"user","content":"hi"}]}`)))
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the async route did not answer: it waits for the generation")
		}
		return rec
	}
	first := post()
	var receipt map[string]any
	if first.Code != http.StatusAccepted || json.Unmarshal(first.Body.Bytes(), &receipt) != nil || receipt["job_id"] == nil {
		t.Fatalf("a streaming request whose generation is not done gets the receipt alone: %d %q", first.Code, first.Body.String())
	}
	genID := receipt["job_id"].(string)
	now := float64(f.clk.Now().Unix())
	if err := f.s.gen.setResult(genID, `{"choices":[{"delta":{"content":"done"}}]}`, now); err != nil {
		t.Fatalf("setResult: %v", err)
	}
	if err := f.s.gen.markTerminal(genID, now); err != nil {
		t.Fatalf("markTerminal: %v", err)
	}
	again := post()
	body := again.Body.String()
	if !strings.HasPrefix(body, "data: ") || !strings.Contains(body, "[DONE]") || strings.Contains(body, `"poll_url"`) {
		t.Fatalf("a streaming request that finds its generation completed gets the replay as its one answer: %q", body)
	}
}

// forget empties the lane's memory of its runs, as a control restart does:
// the queue rows and the arbiter's leases stay.
func (f *laneFixture) forget() {
	l := f.s.render
	l.mu.Lock()
	l.running, l.bySlot, l.parked, l.rebuilt = map[string]*renderRun{}, map[slotKey]string{}, map[string]*renderPark{}, false
	l.mu.Unlock()
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

// After a control start the lane tracks every running render row again and
// renews its lease under this process at once: the lease still names the
// process that died, and until the job's next beat the arbiter could reap it
// with the render running on the card.
func TestRebuildAdoptsARunningRenderAndRenewsItsLeaseAtOnce(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	job := f.register("1", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil || a.JobID != job.JobID {
		t.Fatalf("assignment = %+v", a)
	}
	f.forget()
	if err := f.s.render.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	run := f.s.render.runFor(job.JobID)
	if run == nil || run.leaseID != a.LeaseID || run.adopt {
		t.Fatalf("the rebuilt run = %+v, want job %s on its lease %s", run, job.JobID, a.LeaseID)
	}
	f.mu.Lock()
	calls := append([]laneCall(nil), f.calls...)
	f.mu.Unlock()
	if len(calls) == 0 || calls[0].action != leaseRenew || calls[0].owner != a.LeaseID || calls[0].job != job.JobID {
		t.Fatalf("the rebuild's arbiter calls = %+v, want the adopted lease renewed for its job first", calls)
	}
	if f.releases() != 0 {
		t.Fatalf("the rebuild released %d leases; the running job's is its own", f.releases())
	}
	// It is safe to run again: the tracked run stands and nothing is released.
	if err := f.s.render.Rebuild(); err != nil {
		t.Fatalf("second Rebuild: %v", err)
	}
	if again := f.s.render.runFor(job.JobID); again == nil || again.leaseID != a.LeaseID || f.releases() != 0 {
		t.Fatalf("a second rebuild changed the run (%+v) or released a lease (%d)", again, f.releases())
	}
}

// A rebuild that runs later (the sweeper repeats it until it has succeeded
// once) never takes a lease the lane holds: a park between two jobs of an
// executor has no running row and is still the lane's.
func TestALaterRebuildKeepsThePark(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	first := f.register("1", 3, laneCardA)
	f.clk.advance(time.Second)
	f.register("2", 3, laneCardA)
	a := f.assign("s1", laneCardA)
	if a == nil || a.JobID != first.JobID {
		t.Fatalf("first assignment = %+v", a)
	}
	if st, _ := f.finish(a, "done", ""); st != http.StatusOK {
		t.Fatalf("finish = %d", st)
	}
	if f.s.render.RenderRuntime(laneCardA) == "" {
		t.Fatal("fixture: the finished job's lease is not parked for the next one")
	}
	before := f.releases()
	if err := f.s.render.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if f.releases() != before || f.s.render.RenderRuntime(laneCardA) == "" {
		t.Fatalf("a later rebuild released the park (releases %d -> %d)", before, f.releases())
	}
}

// A rebuild that could not read the running rows has not happened: the
// sweeper repeats it. Before 2026-12-01 a failed rebuild was final, the rows
// had no lane record to end them and their executor's reports were refused.
func TestAFailedRebuildIsRepeated(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	if err := f.q.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := f.s.render.Rebuild(); err == nil {
		t.Fatal("Rebuild over a closed store reported success")
	}
	f.s.render.mu.Lock()
	rebuilt := f.s.render.rebuilt
	f.s.render.mu.Unlock()
	if rebuilt {
		t.Fatal("a failed rebuild counts as done: the sweeper will not repeat it")
	}
}

// A card whose heartbeat timeout is shorter than the beats asked per timeout
// still gets a beat interval and a sweep. 5 s over 6 beats rounded to 0: the
// executor was told no interval and the sweeper, whose cadence is the
// shortest interval, never ran, so a stalled render was never ended.
func TestAShortHeartbeatTimeoutStillBeatsAndSweeps(t *testing.T) {
	t.Parallel()
	f := newLaneFixtureBeat(t, renderHeartbeatsPerTimeout-1)
	if got := f.s.render.heartbeatSecs(laneCardA); got != 1 {
		t.Fatalf("beat interval = %d s under a %d s timeout, want 1", got, renderHeartbeatsPerTimeout-1)
	}
	if got := f.s.render.SweepInterval(); got != time.Second {
		t.Fatalf("sweep interval = %s, want 1s: the sweeper would not run", got)
	}
	g := newLaneFixture(t)
	if got, want := g.s.render.heartbeatSecs(laneCardA), 180/renderHeartbeatsPerTimeout; got != want {
		t.Fatalf("beat interval = %d s under the 180 s timeout, want %d", got, want)
	}
}
