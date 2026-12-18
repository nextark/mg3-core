package gwmon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The routes' real shapes: the status body is the live gateway's, recorded
// 2026-11-03 (two foreign leases, two remote slots, no local model loaded).
const (
	rowsBody = `{"rows":[
		{"job_id":"j1","status":"running","priority":1,"subject":"coder","capability":"","named_model":"model-a-q5","persona":"coder.q5","queued_ts":100.5,"started_ts":104.25},
		{"job_id":"j2","status":"queued","priority":3,"subject":"root","capability":"chat","named_model":"","persona":"","queued_ts":110,"started_ts":0}],
		"live_decode_tps":{"card-GPU-080d":172.5},
		"recent_generations":[{"job_id":"j0","model":"model-a-q5","card":"card-GPU-080d","decode_tps":47.6,"generated_tokens":412,"finished_ts":99}]}`
	statusBody = `{"ok":true,"leases":[
		{"lease_id":"gpu-worker-0fdce83886e4","card":"card-GPU-080d","role":"","priority":1,"active_job_id":"69669","owner_proven":true,"phase":"active","idle_secs":0},
		{"lease_id":"opaque-owner","card":"card-GPU-43ae","role":"chat.q4","priority":2,"active_job_id":"","owner_proven":false,"phase":"parked","idle_secs":61.5}],
		"profiles":{"reported":true,"ready":true,
		"entries":[{"entry":"remote-slot-c","profile":"model-c"},{"entry":"remote-slot-a","profile":"model-b-q4"}],
		"models":[{"model_key":"model-b-q4","resident":true},{"model_key":"model-a-q5","resident":false}]}}`
	queueBody = `{"queue_depth":1,"queued_depth":1,"running_job_id":"","running_priority":0,"avg_job_secs":100,"avg_job_secs_known":true,"queue_lock":null,"jobs":[],"cards":[],"execution_scheduler":{"continuation":null,"stages":{}}}`
)

// metricsBody is the metrics read (shared/spec/job-queue-metrics.json): the
// card-b reloaded twice in the hour and sits idle with a job past the alarm.
const metricsBody = `{"since":1795600000,"idle_with_work_alarm_secs":120,
	"entries":[{"entry":"card-GPU-43ae","loaded":"model-b-alt","switches_1h":2,"switches_24h":9,"switch_secs_24h":1260,
		"load_ms_median":{"model-b-alt":75600},"switch_secs_median_24h":95,"idle_with_work_secs_24h":200,
		"idle_with_work_now":{"since":1795603000,"secs":190,"job_id":"j2","priority":3,"hold":"none"}},
	{"entry":"remote-slot-c","loaded":"","switches_1h":1,"switches_24h":1,"switch_secs_24h":0,"load_ms_median":{},
		"switch_secs_median_24h":0,"idle_with_work_secs_24h":0,"idle_with_work_now":null}],
	"bands":[],"render":{"slots_waiting":0,"running":0,"stalled_24h":0}}`

// serve answers the five routes with the given bodies (the metrics read with
// metricsBody, the drain with no freeze standing); "" is a 404.
func serve(t *testing.T, rows, status, queue string) *Collector {
	return serveAll(t, rows, status, queue, metricsBody)
}

// serveAll is serve with the metrics and drain reads' bodies too.
func serveAll(t *testing.T, rows, status, queue, metrics string) *Collector {
	return serveWithDrain(t, rows, status, queue, metrics, `{"drain":null}`)
}

// serveWithDrain is serveAll with the drain route's body.
func serveWithDrain(t *testing.T, rows, status, queue, metrics, drain string) *Collector {
	t.Helper()
	bodies := map[string]string{EndpointRows: rows, EndpointStatus: status, EndpointQueue: queue,
		EndpointMetrics: metrics, EndpointDrain: drain}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if body := bodies[r.URL.Path]; body != "" {
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.BaseURL = srv.URL
	return c
}

func TestFetchTheFourRoutes(t *testing.T) {
	t.Parallel()
	snap, err := serve(t, rowsBody, statusBody, queueBody).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Rows) != 2 || snap.Rows[0].Persona != "coder.q5" || snap.Rows[1].Capability != "chat" {
		t.Errorf("rows = %+v", snap.Rows)
	}
	if got := snap.LiveDecodeTPS["card-GPU-080d"]; got != 172.5 {
		t.Errorf("live decode = %v, want 172.5", got)
	}
	if len(snap.Generations) != 1 || snap.Generations[0].DecodeTPS != 47.6 || snap.Generations[0].Card != "card-GPU-080d" {
		t.Errorf("generations = %+v", snap.Generations)
	}
	if !snap.Reported || len(snap.Entries) != 2 || snap.Entries[0].Profile != "model-c" {
		t.Errorf("profiles = reported %v %+v", snap.Reported, snap.Entries)
	}
	if !snap.AvgJobKnown || snap.AvgJobSecs != 100 || snap.At.IsZero() {
		t.Errorf("avg = %d/%v at %v", snap.AvgJobSecs, snap.AvgJobKnown, snap.At)
	}
	if len(snap.Leases) != 2 || snap.Leases[1].Phase != "parked" || snap.Leases[1].IdleSecs != 61.5 {
		t.Errorf("leases = %+v", snap.Leases)
	}
	if got := snap.Leases[0].Holder(); got != "worker" {
		t.Errorf("minted handle holder = %q", got)
	}
	if got := snap.Leases[1].Holder(); got != "chat.q4" {
		t.Errorf("opaque handle must fall back to the role, got %q", got)
	}
	if snap.IdleAlarmSecs != 120 || len(snap.Metrics) != 2 || snap.Metrics[0].Switches1h != 2 ||
		snap.Metrics[0].IdleNow == nil || snap.Metrics[0].IdleNow.JobID != "j2" || snap.Metrics[1].IdleNow != nil {
		t.Errorf("metrics = alarm %d %+v", snap.IdleAlarmSecs, snap.Metrics)
	}
	// No freeze stands: the drain reads null, never a fabricated deadline.
	if snap.Drain != nil {
		t.Errorf("drain = %+v, want none standing", snap.Drain)
	}
}

// The drain route is part of the sample (INV-queue-24): a standing freeze's
// view carries through; its absence (an older gateway) goes stale whole rather
// than read as no freeze.
func TestFetchCarriesTheDrain(t *testing.T) {
	t.Parallel()
	const drain = `{"drain":{"since_unix":1795600000,"until_unix":1795601800,"reason":"mgctl deploy","freeze_all":true}}`
	snap, err := serveWithDrain(t, rowsBody, statusBody, queueBody, metricsBody, drain).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Drain == nil || snap.Drain.UntilUnix != 1795601800 || snap.Drain.Reason != "mgctl deploy" || !snap.Drain.FreezeAll {
		t.Errorf("drain = %+v", snap.Drain)
	}
	// The route's body without its key is malformed, never a silent absence.
	_, err = serveWithDrain(t, rowsBody, statusBody, queueBody, metricsBody, `{}`).Fetch(context.Background())
	if !IsKind(err, KindMalformed) {
		t.Errorf("drain without key = %v, want malformed", err)
	}
}

// The overview carries the queued jobs' advisory start windows (shared/spec
// job-queue-overview.json requires jobs): the collector reads them so a held
// row can count down, and a body without the key is malformed, not a windowless
// queue (the route's contract, never a silent absence).
func TestFetchCarriesTheStartWindows(t *testing.T) {
	t.Parallel()
	const queue = `{"queue_depth":1,"queued_depth":1,"running_job_id":"","running_priority":0,"avg_job_secs":0,"avg_job_secs_known":false,"queue_lock":null,` +
		`"jobs":[{"job_id":"j2","starts_in":{"earliest_secs":185.4,"latest_secs":null}}],` +
		`"cards":[],"execution_scheduler":{"continuation":null,"stages":{}}}`
	snap, err := serve(t, rowsBody, statusBody, queue).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Windows) != 1 || snap.Windows[0].JobID != "j2" || snap.Windows[0].StartsIn.EarliestSecs != 185.4 || snap.Windows[0].StartsIn.LatestSecs != nil {
		t.Errorf("windows = %+v, want j2 at 185.4s with latest unknown", snap.Windows)
	}
	snap, err = serve(t, rowsBody, statusBody,
		`{"queue_depth":0,"queued_depth":0,"running_job_id":"","running_priority":0,"avg_job_secs":0,"avg_job_secs_known":false,"queue_lock":null,"jobs":[],"cards":[],"execution_scheduler":{"continuation":null,"stages":{}}}`).Fetch(context.Background())
	if err != nil || len(snap.Windows) != 0 {
		t.Errorf("empty queue = %+v %v, want no windows", snap, err)
	}
	_, err = serve(t, rowsBody, statusBody,
		`{"queue_depth":0,"queued_depth":0,"running_job_id":"","running_priority":0,"avg_job_secs":0,"avg_job_secs_known":false,"queue_lock":null,"execution_scheduler":{"continuation":null,"stages":{}}}`).Fetch(context.Background())
	if !IsKind(err, KindMalformed) {
		t.Errorf("overview without jobs = %v, want malformed", err)
	}
}

// The overview's reserved queue_lock field (docs/plans/CARD_LOCK.md decision 1)
// carries the standing card lock's word: the overview's one definition of a
// lock's visibility. A lock standing reads its <ENGINE>-LOCK reason; null reads
// no lock (the banner stays calm), never a fabricated word.
func TestFetchCarriesTheQueueLock(t *testing.T) {
	t.Parallel()
	const locked = `{"queue_depth":1,"queued_depth":1,"running_job_id":"","running_priority":0,"avg_job_secs":0,"avg_job_secs_known":false,"queue_lock":"ENGINE-LOCK","jobs":[],"cards":[],"execution_scheduler":{"continuation":null,"stages":{}}}`
	snap, err := serve(t, rowsBody, statusBody, locked).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.QueueLock == nil || *snap.QueueLock != "ENGINE-LOCK" {
		t.Errorf("queue_lock = %v, want ENGINE-LOCK", snap.QueueLock)
	}
	// No lock stands: the field reads null, never a word.
	if snap, err = serve(t, rowsBody, statusBody, queueBody).Fetch(context.Background()); err != nil || snap.QueueLock != nil {
		t.Errorf("unlocked overview = %+v %v, want nil", snap, err)
	}
}

// The overview's cards[].frees_in (INV-queue-16) is the grace a running row
// fades against: the collector carries every card's advisory free window into
// the sample. A windowless card stays absent (the fade has no bound to count),
// never a fabricated bound.
func TestFetchCarriesTheCardFreeWindows(t *testing.T) {
	t.Parallel()
	const withCards = `{"queue_depth":0,"queued_depth":0,"running_job_id":"","running_priority":0,"avg_job_secs":0,"avg_job_secs_known":false,"queue_lock":null,"jobs":[],"cards":[
		{"entry":"card-GPU-080d","frees_in":{"earliest_secs":294.5,"latest_secs":354.0}},
		{"entry":"remote-slot-c","frees_in":{"earliest_secs":206.5,"latest_secs":null}}],
		"execution_scheduler":{"continuation":null,"stages":{}}}`
	snap, err := serve(t, rowsBody, statusBody, withCards).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.CardFrees) != 2 {
		t.Fatalf("card windows = %+v, want two", snap.CardFrees)
	}
	if snap.CardFrees[0].Entry != "card-GPU-080d" || snap.CardFrees[0].FreesIn.EarliestSecs != 294.5 {
		t.Errorf("first card window = %+v", snap.CardFrees[0])
	}
	if snap.CardFrees[1].FreesIn.LatestSecs != nil {
		t.Errorf("unknown latest = %v, want nil", *snap.CardFrees[1].FreesIn.LatestSecs)
	}
	// The default overview names no cards: the fade simply has no bound.
	if snap, err = serve(t, rowsBody, statusBody, queueBody).Fetch(context.Background()); err != nil || len(snap.CardFrees) != 0 {
		t.Errorf("overview without cards = %+v %v, want none", snap, err)
	}
}

// The collector reads the overview's jobs list as the queued jobs' advisory
// start windows (shared/spec/job-queue-overview.json requires the key): a body
// without it is malformed, never a silently windowless queue. The fixture's
// minimal overview body therefore names jobs: [].
func TestFetchValidEmpty(t *testing.T) {
	t.Parallel()
	snap, err := serve(t, `{"rows":[],"recent_generations":[]}`,
		`{"ok":true,"leases":[],"profiles":{"reported":false,"ready":false,"entries":[],"models":[]}}`,
		`{"avg_job_secs":0,"avg_job_secs_known":false,"jobs":[]}`).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Rows)+len(snap.Leases)+len(snap.Entries) != 0 || snap.Reported || snap.AvgJobKnown {
		t.Errorf("snapshot = %+v", snap)
	}
}

// A blind wall goes stale: every failing route is typed and nothing partial
// comes back, including the deploy window where the rows route is not there yet.
func TestFetchFailuresAreTyped(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rows, status, queue string
		kind                ErrorKind
	}{
		"rows route absent":   {"", statusBody, queueBody, KindBadStatus},
		"status route absent": {rowsBody, "", queueBody, KindBadStatus},
		"not json":            {"nope", statusBody, queueBody, KindMalformed},
		"missing key":         {`{"rows":[]}`, statusBody, queueBody, KindMalformed},
		"wrong type":          {`{"rows":5,"recent_generations":[]}`, statusBody, queueBody, KindMalformed},
		"foreign body":        {rowsBody, `{"code":"not_found"}`, queueBody, KindMalformed},
		"too large":           {`{"pad":"` + strings.Repeat("x", maxResponseBytes) + `"}`, statusBody, queueBody, KindTooLarge},
	} {
		snap, err := serve(t, tc.rows, tc.status, tc.queue).Fetch(context.Background())
		if snap != nil || !IsKind(err, tc.kind) {
			t.Errorf("%s: got (%v, %v), want nil + %s", name, snap, err, tc.kind)
		}
	}
	// The metrics read is part of the sample: absent (a gateway older than
	// it) or without its alarm, the queue goes stale rather than read idle-free.
	for name, tc := range map[string]struct {
		metrics string
		kind    ErrorKind
	}{
		"metrics route absent":  {"", KindBadStatus},
		"metrics without alarm": {`{"entries":[]}`, KindMalformed},
	} {
		snap, err := serveAll(t, rowsBody, statusBody, queueBody, tc.metrics).Fetch(context.Background())
		if snap != nil || !IsKind(err, tc.kind) {
			t.Errorf("%s: got (%v, %v), want nil + %s", name, snap, err, tc.kind)
		}
	}
}

func TestFetchUnreachable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := New()
	c.BaseURL = url
	if snap, err := c.Fetch(context.Background()); snap != nil || !IsKind(err, KindUnreachable) {
		t.Fatalf("got (%v, %v), want nil + unreachable", snap, err)
	}
}

func TestFetchTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	c := New()
	c.BaseURL = srv.URL
	c.Timeout = 20 * time.Millisecond
	if snap, err := c.Fetch(context.Background()); snap != nil || !IsKind(err, KindTimeout) {
		t.Fatalf("got (%v, %v), want nil + timeout", snap, err)
	}
}

func TestFetchCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if snap, err := New().Fetch(ctx); snap != nil || !IsKind(err, KindTimeout) {
		t.Fatalf("got (%v, %v), want nil + timeout", snap, err)
	}
}
