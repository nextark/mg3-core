// Package gwmon is the read-only client of the mg3 gateway's read routes, the
// wall's one source for what the LLM side is doing:
//
//	GET /v1/queue/rows     the live rows and the newest measured generations
//	GET /api/gpu/status    the open leases and the reported loaded profiles
//	GET /v1/queue          the observed average job time and the standing card lock
//	GET /v1/queue/metrics  each entry's reloads and idle-with-work spell
//	GET /v1/queue/drain    the standing deploy freeze
//
// The shapes are the frozen contracts (docs/contracts/gateway.md,
// shared/spec/job-queue-rows.json, shared/spec/job-queue-metrics.json). A body that does not carry a route's keys is
// typed malformed rather than read as zero values: a blind wall must go stale,
// never claim an empty queue. Unknown keys are tolerated, so a contract's
// additive change never blanks a display.
package gwmon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindUnreachable: transport failure (refused, reset).
	KindUnreachable ErrorKind = "unreachable"
	// KindTimeout: the bounded request ran out of time.
	KindTimeout ErrorKind = "timeout"
	// KindBadStatus: the route answered with a non-2xx status.
	KindBadStatus ErrorKind = "bad_status"
	// KindMalformed: 2xx body that does not carry the route's shape.
	KindMalformed ErrorKind = "malformed"
	// KindTooLarge: response body exceeded maxResponseBytes.
	KindTooLarge ErrorKind = "too_large"
)

// Error is a typed gwmon failure. StatusCode is set for KindBadStatus; Err
// carries the underlying cause for errors.Is/As.
type Error struct {
	Kind       ErrorKind
	Op         string
	StatusCode int
	Err        error
}

func (e *Error) Error() string {
	base := "gwmon: " + e.Op + ": " + string(e.Kind)
	if e.StatusCode != 0 {
		base += fmt.Sprintf(" (http %d)", e.StatusCode)
	}
	if e.Err != nil {
		base += ": " + e.Err.Error()
	}
	return base
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is (or joins) a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Row is one live queue row (labels opaque). Entry is the chain entry a running
// row was accepted on, or the entry a queued row's hold names; Hold is the
// queue's own word for why a queued row waits ("" = next in order).
type Row struct {
	JobID      string  `json:"job_id"`
	Status     string  `json:"status"`
	Priority   int     `json:"priority"`
	Subject    string  `json:"subject"`
	Capability string  `json:"capability"`
	NamedModel string  `json:"named_model"`
	Persona    string  `json:"persona"`
	QueuedTS   float64 `json:"queued_ts"`
	StartedTS  float64 `json:"started_ts"`
	Entry      string  `json:"entry"`
	Hold       string  `json:"hold"`
	// A render row (core/control/queue/PLAN.md C.6): Kind render, its executor as
	// Persona, its model and media, and while it runs its executor's last
	// progress report (nil otherwise).
	Kind        string    `json:"kind"`
	RenderModel string    `json:"render_model"`
	Media       string    `json:"media"`
	Progress    *Progress `json:"progress"`
}

// KindRender is a render row's and a render generation's kind.
const KindRender = "render"

// renderLeasePrefix opens the render lane's lease ids (render:<job_id>).
const renderLeasePrefix = "render:"

// IsRender reports whether the row is a render job.
func (r Row) IsRender() bool { return r.Kind == KindRender }

// Progress is a running render job's last progress report: its phase, its step
// of steps and its rate in Unit (it/s or s/it).
type Progress struct {
	Phase     string  `json:"phase"`
	Step      int64   `json:"step"`
	Steps     int64   `json:"steps"`
	Rate      float64 `json:"rate"`
	Unit      string  `json:"unit"`
	UpdatedTS float64 `json:"updated_ts"`
}

// JobWindow is one queued job's advisory start window (GET /v1/queue's jobs
// list; the queue's own estimator, INV-queue-16, renders it — the wall never
// computes a start itself). StartsIn is the job's window: EarliestSecs is the
// earliest seconds from the sample until the job could start; a nil LatestSecs
// leaves latest unknown on the wire (unknown stays unknown, never a
// fabricated bound).
type JobWindow struct {
	JobID    string `json:"job_id"`
	StartsIn Window `json:"starts_in"`
}

// CardWindow is one chain entry's advisory FREE window (GET /v1/queue's cards
// list; INV-queue-16's other half): EarliestSecs is the earliest seconds from
// the sample until the entry has room for the next job, the bound the grace
// countdown reads. The queue's own estimator named it — the wall never computes
// a free instant itself (docs/GRACE.md §3: the grace is the card's own bounded
// window, and the estimator is its one reader). A nil LatestSecs leaves latest
// unknown on the wire, never a fabricated bound.
type CardWindow struct {
	Entry   string `json:"entry"`
	FreesIn Window `json:"frees_in"`
}

// Window is one INV-queue-16 window on the wire.
type Window struct {
	EarliestSecs float64  `json:"earliest_secs"`
	LatestSecs   *float64 `json:"latest_secs"`
}

// Generation is one measured generation. Card is the chain entry it ran on
// (card-GPU-... or remote-<name>), Model the runtime key that served it.
type Generation struct {
	JobID           string  `json:"job_id"`
	Model           string  `json:"model"`
	Card            string  `json:"card"`
	DecodeTPS       float64 `json:"decode_tps"`
	GeneratedTokens int64   `json:"generated_tokens"`
	FinishedTS      float64 `json:"finished_ts"`
	// A render generation: Kind render, its executor, its sampling steps and
	// its rate in RateUnit (it/s or s/it); Model is its runtime render:<model>.
	Kind     string  `json:"kind"`
	Executor string  `json:"executor"`
	Steps    int64   `json:"steps"`
	Rate     float64 `json:"rate"`
	RateUnit string  `json:"rate_unit"`
}

// Lease is one open lease. Card is its chain entry; Phase is active or parked.
type Lease struct {
	LeaseID     string  `json:"lease_id"`
	Card        string  `json:"card"`
	Role        string  `json:"role"`
	Priority    int     `json:"priority"`
	ActiveJobID string  `json:"active_job_id"`
	OwnerProven bool    `json:"owner_proven"`
	Phase       string  `json:"phase"`
	IdleSecs    float64 `json:"idle_secs"`
}

// Holder names who holds the lease: the client of a minted handle
// (gpu-<client>-<12hex>, the arbiter's own format), else the recorded role.
func (l Lease) Holder() string {
	if client, ok := l.client(); ok {
		return client
	}
	return l.Role
}

// ClientHeld reports a lease minted to an outside client (worker, a coder): its id is
// the arbiter's handle format. Any other lease is the arbiter's own, held for the
// runtime it names in its role: the card serves that runtime's model.
func (l Lease) ClientHeld() bool {
	_, ok := l.client()
	return ok
}

func (l Lease) client() (string, bool) {
	// The render lane's claim (render:<job_id>, core/control/queue/PLAN.md C.4) holds
	// the card for a render executor, an outside client like a minted handle.
	if strings.HasPrefix(l.LeaseID, renderLeasePrefix) {
		return "render", true
	}
	if rest, ok := strings.CutPrefix(l.LeaseID, "gpu-"); ok {
		if i := strings.LastIndex(rest, "-"); i > 0 && len(rest)-i-1 == 12 {
			return rest[:i], true
		}
	}
	return "", false
}

// Entry is one chain entry's positively reported loaded profile.
type Entry struct {
	Entry   string `json:"entry"`
	Profile string `json:"profile"`
}

// EntryMetrics is one chain entry's part of the metrics read: its runtime
// switches in the last hour and its standing idle-with-work spell (nil when
// none).
type EntryMetrics struct {
	Entry      string     `json:"entry"`
	Switches1h int        `json:"switches_1h"`
	IdleNow    *IdleSpell `json:"idle_with_work_now"`
}

// IdleSpell is an entry free while work that could run on it waits: since
// when, how long at the read, the best waiting job, its band and the queue's
// word for its hold ("none": nothing names it).
type IdleSpell struct {
	Since    float64 `json:"since"`
	Secs     int64   `json:"secs"`
	JobID    string  `json:"job_id"`
	Priority int     `json:"priority"`
	Hold     string  `json:"hold"`
}

// Queue drain (GET /v1/queue/drain; INV-queue-24, docs/contracts/gateway.md):
// the deploy's freeze view, nil when no freeze stands. The wall never computes
// a deadline itself.
type DrainView struct {
	SinceUnix float64 `json:"since_unix"`
	UntilUnix float64 `json:"until_unix"`
	Reason    string  `json:"reason"`
	FreezeAll bool    `json:"freeze_all"`
}

// Snapshot is one sample of the five routes.
type Snapshot struct {
	At            time.Time
	Rows          []Row
	Generations   []Generation       // newest first
	LiveDecodeTPS map[string]float64 // trailing per-entry aggregate from the gateway
	Leases        []Lease
	// Reported is false when the execution plane has reported nothing at all
	// (boot, departed peer): Entries then says nothing about what is loaded.
	Reported    bool
	Entries     []Entry
	AvgJobSecs  int
	AvgJobKnown bool
	// Metrics is the metrics read's entries; IdleAlarmSecs the alarm the
	// queue weighs a spell against.
	Metrics       []EntryMetrics
	IdleAlarmSecs int
	// Windows is the queue's advisory start windows per queued job (GET
	// /v1/queue's jobs list; INV-queue-16): the countdown a held row's word
	// carries. Empty when the queue has nothing queued.
	Windows []JobWindow
	// CardFrees is the queue's advisory free windows per chain entry (GET
	// /v1/queue's cards list; INV-queue-16): the grace countdown a running
	// row's card fades against — the card's own bounded window, read from the
	// gateway's estimator, never computed here. Empty when the overview named
	// none (an older gateway: the fade simply has no bound to count).
	CardFrees []CardWindow
	// QueueLock is the standing card lock's word (the overview's reserved
	// queue_lock field, docs/plans/CARD_LOCK.md): the lock's <ENGINE>-LOCK
	// reason while one stands ("ENGINE-LOCK"), nil when no lock stands. The
	// wall renders it as the banner beside the DRAIN countdown.
	QueueLock *string
	// Drain is the standing deploy drain's view (GET /v1/queue/drain), nil
	// when no freeze stands.
	Drain *DrainView
}

// DefaultBaseURL is the mg3 gateway's single ingress.
const DefaultBaseURL = "http://127.0.0.1:9090"

// The read routes.
const (
	EndpointRows    = "/v1/queue/rows"
	EndpointStatus  = "/api/gpu/status"
	EndpointQueue   = "/v1/queue"
	EndpointMetrics = "/v1/queue/metrics"
	EndpointDrain   = "/v1/queue/drain"
)

// maxResponseBytes bounds one response body.
const maxResponseBytes = 512 << 10

// Collector GETs the gateway's read routes. Zero value is not usable; call New.
type Collector struct {
	BaseURL string
	Client  *http.Client
	// Timeout bounds one Fetch.
	Timeout time.Duration
	Now     func() time.Time
}

// New returns a live collector against the gateway ingress.
func New() *Collector {
	return &Collector{
		BaseURL: DefaultBaseURL,
		Client:  &http.Client{},
		Timeout: 3 * time.Second,
		Now:     time.Now,
	}
}

// Fetch samples the five routes concurrently. Any failure is typed and yields
// a nil snapshot: half a view must not read as an idle system.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Op: "fetch", Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()

	var rows struct {
		Rows          []Row              `json:"rows"`
		Generations   []Generation       `json:"recent_generations"`
		LiveDecodeTPS map[string]float64 `json:"live_decode_tps"`
	}
	var status struct {
		Leases   []Lease `json:"leases"`
		Profiles struct {
			Reported bool    `json:"reported"`
			Entries  []Entry `json:"entries"`
		} `json:"profiles"`
	}
	var queue struct {
		AvgJobSecs  int          `json:"avg_job_secs"`
		AvgJobKnown bool         `json:"avg_job_secs_known"`
		Jobs        []JobWindow  `json:"jobs"`
		Cards       []CardWindow `json:"cards"`
		QueueLock   *string      `json:"queue_lock"`
	}
	var metrics struct {
		Alarm   int            `json:"idle_with_work_alarm_secs"`
		Entries []EntryMetrics `json:"entries"`
	}
	var drain struct {
		Drain *DrainView `json:"drain"`
	}
	var errs [5]error
	var wg sync.WaitGroup
	for i, read := range []struct {
		path string
		keys []string
		dst  any
	}{
		{EndpointRows, []string{"rows", "recent_generations"}, &rows},
		{EndpointStatus, []string{"leases", "profiles"}, &status},
		{EndpointQueue, []string{"avg_job_secs", "avg_job_secs_known", "jobs"}, &queue},
		{EndpointMetrics, []string{"entries", "idle_with_work_alarm_secs"}, &metrics},
		{EndpointDrain, []string{"drain"}, &drain},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = c.get(ctx, read.path, read.keys, read.dst)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		return nil, err
	}
	return &Snapshot{
		At:            c.Now(),
		Rows:          rows.Rows,
		Generations:   rows.Generations,
		LiveDecodeTPS: rows.LiveDecodeTPS,
		Leases:        status.Leases,
		Reported:      status.Profiles.Reported,
		Entries:       status.Profiles.Entries,
		AvgJobSecs:    queue.AvgJobSecs,
		AvgJobKnown:   queue.AvgJobKnown,
		Windows:       queue.Jobs,
		QueueLock:     queue.QueueLock,
		CardFrees:     queue.Cards,

		Metrics:       metrics.Entries,
		IdleAlarmSecs: metrics.Alarm,
		Drain:         drain.Drain,
	}, nil
}

// get performs one bounded GET and decodes the body into dst, requiring keys.
func (c *Collector) get(ctx context.Context, path string, keys []string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return &Error{Kind: KindMalformed, Op: "get " + path, Err: err}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		kind := KindUnreachable
		if errors.Is(err, context.DeadlineExceeded) {
			kind = KindTimeout
		}
		return &Error{Kind: kind, Op: "get " + path, Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return &Error{Kind: KindUnreachable, Op: "get " + path, Err: err}
	}
	if len(body) > maxResponseBytes {
		return &Error{Kind: KindTooLarge, Op: "get " + path, Err: errors.New("body exceeds cap")}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &Error{Kind: KindBadStatus, Op: "get " + path, StatusCode: resp.StatusCode}
	}
	var present map[string]json.RawMessage
	if err := json.Unmarshal(body, &present); err != nil {
		return &Error{Kind: KindMalformed, Op: "get " + path, Err: err}
	}
	for _, key := range keys {
		if _, ok := present[key]; !ok {
			return &Error{Kind: KindMalformed, Op: "get " + path, Err: fmt.Errorf("no %q key", key)}
		}
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return &Error{Kind: KindMalformed, Op: "get " + path, Err: err}
	}
	return nil
}
