// Package state is the shadow-wall's typed snapshot store: probes publish
// typed signal structs here; the render loop reads one immutable View per
// frame. Plain structs only — no reflection (PLAN.md Architecture).
//
// Schema contract (M3): the structs below are THE data contract for the
// probe lane and every pane. Each struct belongs to one Domain; freshness
// is tracked per domain, not per field (the store stamps it at publish
// time, so collectors never touch a clock). Domain staleness levels follow
// the old collector: WARN at 15 s, BAD at 60 s without a fresh publish.
package state

import "time"

// Level is a domain's staleness level (WARN@15s, BAD@60s).
type Level int

const (
	LevelFresh Level = iota // published within DomainWarnAfter
	LevelWarn               // age >= 15 s, or an error was reported
	LevelBad                // age >= 60 s, or never published
)

// DomainFreshness thresholds: the old collector's WARN/BAD ages, stretched for a
// slower source by the cadence its collector declares. A source is late when it
// has missed its own beat, not when it is simply slower than the fastest one.
const (
	DomainWarnAfter = 15 * time.Second
	DomainBadAfter  = 60 * time.Second

	warnBeats = 3
	badBeats  = 6
)

// Domain names a freshness region of the schema.
type Domain string

const (
	DomainSystem    Domain = "system"
	DomainGPU       Domain = "gpu"
	DomainCommand   Domain = "command"
	DomainRoster    Domain = "roster"
	DomainDesk      Domain = "desk"
	DomainMarket    Domain = "market"
	DomainField     Domain = "field"
	DomainIncidents Domain = "incidents"
	DomainAlerts    Domain = "alerts"
	DomainWeb       Domain = "web"
	DomainRecent    Domain = "recent"
	DomainHosts     Domain = "hosts"
	DomainQueue     Domain = "queue"
	DomainInquiries Domain = "inquiries"
	DomainInbox     Domain = "inbox"
	DomainEvents    Domain = "events"
	DomainWatch     Domain = "watch"
	DomainMOTD      Domain = "motd"
	DomainClosures  Domain = "closures"
)

// Domains lists every schema domain in display order.
var Domains = []Domain{
	DomainSystem, DomainGPU, DomainCommand, DomainRoster, DomainDesk, DomainMarket,
	DomainField, DomainIncidents, DomainAlerts, DomainWeb,
	DomainRecent, DomainHosts, DomainQueue, DomainInquiries, DomainInbox,
	DomainEvents, DomainWatch, DomainMOTD, DomainClosures,
}

// DomainFreshness is one domain's publish record. LastOK zero means the
// domain was never published (distinct from a published-but-empty value).
type DomainFreshness struct {
	LastOK    time.Time     `json:"last_ok"`
	LastError string        `json:"last_error,omitempty"`
	Every     time.Duration `json:"every,omitempty"` // declared cadence (0 = none)
}

// DomainStatus is the resolved staleness of one domain at a given instant.
type DomainStatus struct {
	Age       time.Duration `json:"age"`
	Level     Level         `json:"level"`
	LastError string        `json:"last_error,omitempty"`
}

// Status resolves freshness against now. An explicit error degrades the
// domain to WARN immediately (D8: a failing source dims its pane) and age
// escalates to BAD. Never-published domains are BAD.
func (f DomainFreshness) Status(now time.Time) DomainStatus {
	if f.LastOK.IsZero() {
		return DomainStatus{Level: LevelBad, LastError: f.LastError}
	}
	age := now.Sub(f.LastOK)
	switch {
	case age >= max(DomainBadAfter, badBeats*f.Every):
		return DomainStatus{Age: age, Level: LevelBad, LastError: f.LastError}
	case age >= max(DomainWarnAfter, warnBeats*f.Every):
		return DomainStatus{Age: age, Level: LevelWarn, LastError: f.LastError}
	case f.LastError != "":
		return DomainStatus{Age: age, Level: LevelWarn, LastError: f.LastError}
	default:
		return DomainStatus{Age: age, Level: LevelFresh}
	}
}

// ---- signal structs (the schema) ----

// SystemVitals is domain "system": the host's glance numbers.
type SystemVitals struct {
	CPUPct      float64 `json:"cpu_pct"`
	Load1       float64 `json:"load1"`
	Load5       float64 `json:"load5"`
	Load15      float64 `json:"load15"`
	MemUsed     uint64  `json:"mem_used_bytes"`
	MemTotal    uint64  `json:"mem_total_bytes"`
	SwapUsed    uint64  `json:"swap_used_bytes"`
	SwapTotal   uint64  `json:"swap_total_bytes"`
	CPUTempC    float64 `json:"cpu_temp_c"`
	CPUTempName string  `json:"cpu_temp_name"` // sensor label ("TCTL", "PACKAGE", ...)
}

// GPUProc is one GPU-resident process row (flank process list). Label is
// the classifier's display label — never a raw PID.
type GPUProc struct {
	Label      string `json:"label"`
	UsedMemMiB int64  `json:"used_mem_mib"`
	Kind       string `json:"kind"` // "C", "G", "C+G" when the driver reports it
}

// GPUCard is one GPU's telemetry plus its attributed model rate. Occupant
// is a classified label (model/worker/service) — never a raw PID.
type GPUCard struct {
	ID        string    `json:"id"`   // stable card id, e.g. "card-a"
	UUID      string    `json:"uuid"` // driver identity, the gateway's join key
	Name      string    `json:"name"` // e.g. "NVIDIA GeForce RTX card-a"
	UtilPct   float64   `json:"util_pct"`
	MemUsed   uint64    `json:"mem_used_bytes"`
	MemTotal  uint64    `json:"mem_total_bytes"`
	TempC     float64   `json:"temp_c"`
	PowerW    float64   `json:"power_w"`
	TokPerSec float64   `json:"tok_per_sec"`  // per-slot completed-call rate
	CallAvg   float64   `json:"call_avg"`     // avg over completed calls
	CallsDone int       `json:"calls_done"`   // completed calls in window
	CallsWin  int       `json:"calls_window"` // window size (10)
	Occupant  string    `json:"occupant"`
	HasModel  bool      `json:"has_model"` // false → "-- TOK/S / NO MODEL RATE"
	Proc      []GPUProc `json:"proc"`      // heaviest-first process rows (may be empty)
}

// GPUStats is domain "gpu": every card, in display order.
type GPUStats struct {
	Cards []GPUCard `json:"cards"`
}

// CommandHero is the command core's hero state.
type CommandHero string

const (
	CommandAnswering CommandHero = "answering" // MG3 ANSWERING
	CommandQueued    CommandHero = "queued"    // MG3 QUEUED
	CommandListening CommandHero = "listening" // MG3 LISTENING
	CommandOffline   CommandHero = "offline"   // NO MODEL ACTIVE
)

// Generation is one measured generation: what answered, how much and how fast,
// and when it finished. The feed carries each one (the system's pulse).
type Generation struct {
	JobID  string    `json:"job_id"`
	Model  string    `json:"model"` // the runtime key that served it
	Tokens int64     `json:"tokens"`
	TPS    float64   `json:"tps"`
	At     time.Time `json:"at"` // zero when the plane gave no finish time
	// A render generation (core/control/queue/PLAN.md C.6): Card is the chain entry it
	// ran on, Executor who rendered it, Steps its steps and Rate its rate in
	// RateUnit (it/s or s/it); Model is render:<model>.
	Render   bool    `json:"render"`
	Card     string  `json:"card"`
	Executor string  `json:"executor"`
	Steps    int64   `json:"steps"`
	Rate     float64 `json:"rate"`
	RateUnit string  `json:"rate_unit"`
}

// CommandCore is domain "command": who is talking to the operator's
// systems right now, plus the pace/queue metrics.
type CommandCore struct {
	Hero          CommandHero  `json:"hero"`
	Persona       string       `json:"persona"` // the running row's persona ('' = none running)
	Model         string       `json:"model"`   // what runs, else every loaded profile
	WaitingTurns  int          `json:"waiting_turns"`
	PaceTokPerSec float64      `json:"pace_tok_per_sec"` // newest measured generation
	AvgJobS       float64      `json:"avg_job_s"`        // observed average job time
	AvgJobKnown   bool         `json:"avg_job_known"`    // false: nothing measured yet
	BackendOnline bool         `json:"backend_online"`
	Recent        []Generation `json:"recent"` // the newest measured generations, newest first
}

// SessionState is a ROSTER session's status.
type SessionState string

const (
	SessionBlocked SessionState = "blocked"
	SessionWorking SessionState = "working"
	SessionIdle    SessionState = "idle"
	SessionDone    SessionState = "done"
	SessionUnknown SessionState = "unknown"
)

// RosterSession is one coder session slot.
type RosterSession struct {
	Key       string       `json:"key"` // opaque stable identity
	Agent     string       `json:"agent"`
	Workspace string       `json:"workspace"` // ROSTER workspace label ('' = none)
	Session   string       `json:"session"`
	State     SessionState `json:"state"`
	Focus     string       `json:"focus"`
}

// Roster is domain "roster": every session, most urgent first.
type Roster struct {
	Sessions []RosterSession `json:"sessions"`
}

// DeskHero is the Desk console's hero state.
type DeskHero string

const (
	DeskRegime         DeskHero = "regime"          // REGIME <PHASE>
	DeskMirrorStale    DeskHero = "mirror_stale"    // MIRROR STALE
	DeskHealthDegraded DeskHero = "health_degraded" // DEGRADED
	DeskHealthDown     DeskHero = "health_down"     // DOWN
)

// Desk is domain "desk": Desk runs on host-a and the wall reads its health answer
// and host-c's mirror of it. Counts, ages, the regime phase and reachability only.
// HealthDownS is the seconds since the desk's page last answered (0 while it answers);
// MirrorAgeS is the age of the newest mirrored file (0 = none).
type Desk struct {
	Hero          DeskHero `json:"hero"`
	HealthDownS   float64  `json:"health_down_s"`
	MirrorAgeS    float64  `json:"mirror_age_s"`
	RegimeKnown   bool     `json:"regime_known"`
	RegimePhase   string   `json:"regime_phase"`
	RollingHit    float64  `json:"rolling_hit"`
	LastEpisodeS  float64  `json:"last_episode_s"`
	PaperKnown    bool     `json:"paper_known"`
	PaperOpen     int      `json:"paper_open"`
	PaperAgeS     float64  `json:"paper_age_s"`
	ResearchQueue int      `json:"research_queue"`
	DeepReads24h  int      `json:"deep_reads_24h"`
	LastDeepReadS float64  `json:"last_deep_read_s"`
}

// FieldHero is the Field console's hero state.
type FieldHero string

const (
	FieldPhoneCaptureActive FieldHero = "phone_capture_active" // PHONE CAPTURE ACTIVE
	FieldPhoneLabActive     FieldHero = "phone_lab_active"     // PHONE LAB ACTIVE
	FieldIdle               FieldHero = "idle"                 // Field IDLE
	FieldNeedsAttention     FieldHero = "needs_attention"      // NEEDS ATTENTION
)

// Field is domain "field": hero + VM/capture/tunnel/web UI.
type Field struct {
	Hero    FieldHero `json:"hero"`
	VM      string    `json:"vm"`      // VM state label ("ON"/"OFF"/"BOOTING")
	Capture string    `json:"capture"` // capture state label
	Tunnel  string    `json:"tunnel"`  // tunnel state label
	WebUI   string    `json:"web_ui"`  // web-UI state label
}

// Severity ranks incidents and alerts, and colors the feed's rows.
type Severity string

const (
	SeverityInfo    Severity = "info"
	SeverityNotable Severity = "notable" // good news worth the eye (an order, a payment): the accent, never an alert
	SeverityWarn    Severity = "warn"
	SeverityBad     Severity = "bad"
)

// Incident is one bounded incident-log line.
type Incident struct {
	Severity Severity `json:"severity"`
	Headline string   `json:"headline"`
	AgeS     float64  `json:"age_s"`
}

// Alert is one active WARN/BAD alert with its evidence billboards.
type Alert struct {
	Severity Severity `json:"severity"`
	Headline string   `json:"headline"`
	Evidence []string `json:"evidence"`
}

// Alerts is domain "alerts": the alert band's content.
type Alerts struct {
	Items     []Alert `json:"items"`
	Anomalies int     `json:"active_anomalies"`
}

// Freshness is the per-domain publish record of one snapshot.
type Freshness struct {
	System    DomainFreshness `json:"system"`
	GPU       DomainFreshness `json:"gpu"`
	Command   DomainFreshness `json:"command"`
	ROSTER    DomainFreshness `json:"roster"`
	Desk      DomainFreshness `json:"desk"`
	Market    DomainFreshness `json:"market"`
	Field     DomainFreshness `json:"field"`
	Incidents DomainFreshness `json:"incidents"`
	Alerts    DomainFreshness `json:"alerts"`
	Web       DomainFreshness `json:"web"`
	Recent    DomainFreshness `json:"recent"`
	Hosts     DomainFreshness `json:"hosts"`
	Queue     DomainFreshness `json:"queue"`
	Inquiries DomainFreshness `json:"inquiries"`
	Inbox     DomainFreshness `json:"inbox"`
	Events    DomainFreshness `json:"events"`
	Watch     DomainFreshness `json:"watch"`
	MOTD      DomainFreshness `json:"motd"`
	Closures  DomainFreshness `json:"closures"`
}

// For returns one domain's freshness record.
func (f Freshness) For(d Domain) DomainFreshness {
	switch d {
	case DomainSystem:
		return f.System
	case DomainGPU:
		return f.GPU
	case DomainCommand:
		return f.Command
	case DomainRoster:
		return f.ROSTER
	case DomainDesk:
		return f.Desk
	case DomainMarket:
		return f.Market
	case DomainField:
		return f.Field
	case DomainIncidents:
		return f.Incidents
	case DomainAlerts:
		return f.Alerts
	case DomainWeb:
		return f.Web
	case DomainRecent:
		return f.Recent
	case DomainHosts:
		return f.Hosts
	case DomainQueue:
		return f.Queue
	case DomainInquiries:
		return f.Inquiries
	case DomainInbox:
		return f.Inbox
	case DomainEvents:
		return f.Events
	case DomainWatch:
		return f.Watch
	case DomainMOTD:
		return f.MOTD
	case DomainClosures:
		return f.Closures
	}
	return DomainFreshness{}
}

// Snapshot is one immutable frame of everything the wall shows. Panes read
// it; only the store ever produces new ones (copy-on-publish).
type Snapshot struct {
	System    SystemVitals  `json:"system"`
	GPU       GPUStats      `json:"gpu"`
	Command   CommandCore   `json:"command"`
	ROSTER    Roster        `json:"roster"`
	Desk      Desk          `json:"desk"`
	Market    Market        `json:"market"`
	Field     Field         `json:"field"`
	Incidents []Incident    `json:"incidents"`
	Alerts    Alerts        `json:"alerts"`
	Web       Web           `json:"web"`
	Recent    Recent        `json:"recent"`
	Queue     QueueTable    `json:"queue"`
	Hosts     HostRoster    `json:"hosts"`
	Inquiries Inquiries     `json:"inquiries"`
	Inbox     InboxWatchers `json:"inbox"`
	Events    Events        `json:"events"`
	Watch     Watch         `json:"watch"`
	MOTD      MOTD          `json:"motd"`
	Closures  Closures      `json:"closures"`
	Fresh     Freshness     `json:"fresh"`
}

// Closure is one real closure on the board: a job that finished, named by what
// it was. Root's gimmick (2026-12-11): "Each light one real closure on the
// board, palette-hued by project, and the dark ones stay dark." The garland's
// lights ARE the closure log — computed once per refresh (the events domain's
// cadence), never per frame, nothing resident.
type Closure struct {
	Subject string    `json:"subject"` // who it was for (the queue row's subject)
	Project string    `json:"project"` // the palette family it belongs to ('' = the room's own)
	At      time.Time `json:"at"`      // when it closed
}

// Closures is domain "closures": the newest closures, newest first, bounded.
type Closures struct {
	Items []Closure `json:"items"`
}

// MOTD is domain "motd": the message of the day Root (the operator's Root
// agent) chooses. Root writes one line per day to the handoff file
// (views/shadowwall/internal/probe/motdmon); the wall reads it as it reads
// every other source — the band shows Root's line while it stands, and falls
// back to the Drift drift when Root has written nothing. A day-old line is
// Root's choice, not a stale source: MOTD has no staleness discipline of its
// own, only the file's.
type MOTD struct {
	Text string `json:"text"` // Root's line for today ('' = nothing published)
	By   string `json:"by"`   // who wrote it ('root'), for the wall's honesty
}

// Watch is domain "watch": Guard's tripwire incidents as the sentinel serves
// them (system/sentinel over mg3-system's door). Open counts the incidents
// standing on the wall; each is one bad row of the alert band (domain
// "alerts"), and this domain's freshness is what says the sentinel was read.
type Watch struct {
	Open int `json:"open"`
}

// OrderRow is one observed order/group reference (the live feed exposes
// only next_order_ref — rows accrue as refs rotate; never fabricated).
type OrderRow struct {
	Ref    string  `json:"ref"`
	AgeS   float64 `json:"age_s"`  // age since first observed by the wall
	Unseen bool    `json:"unseen"` // NEW badge: not yet seen/aged
}

// PaymentRow is one donation/payment line (from webmon's real rows).
type PaymentRow struct {
	Amount  string  `json:"amount"`
	Country string  `json:"country"`
	AgeS    float64 `json:"age_s"`
	Unseen  bool    `json:"unseen"`
}

// Recent is domain "recent": the newest-first orders & payments list for
// the RECENT page (the operator's top signal: new orders).
type Recent struct {
	Orders     []OrderRow   `json:"orders"`
	Payments   []PaymentRow `json:"payments"`
	OpenOrders int64        `json:"open_orders"`
	OpenGroups int64        `json:"open_groups"`
	// OldestOpenTS is when the oldest open order opened, unix seconds (0 = the feed
	// gave none): the pane's age of the open orders, true between feed reads.
	OldestOpenTS float64 `json:"oldest_open_ts"`
	FeedSummary  string  `json:"feed_summary"` // dim one-line aggregate
}

// QueueItem is one queue-table row (round 9, operator's exact design).
// Raw projection of the queue store's Job shape (control/queue store.go)
// through the gateway's /v1/queue items list; the column mapping
// (SUBJECT | QUALIFIER | PRIORITY) lives at the pane.
type QueueItem struct {
	JobID      string  `json:"job_id"` // the row's identity (a lease's, on a foreign holder row)
	Subject    string  `json:"subject"`
	Capability string  `json:"capability"`  // root rows
	NamedModel string  `json:"named_model"` // coder rows
	Card       string  `json:"card"`        // lease card (worker rows)
	Model      string  `json:"model"`       // the card's loaded backend model (the header's source), '' = unknown
	Priority   int     `json:"priority"`    // 1..5
	Persona    string  `json:"persona"`     // the row's persona, waiting or running
	Running    bool    `json:"running"`
	QueuedAt   float64 `json:"queued_ts"`  // fractional unix s (0 = unknown)
	StartedAt  float64 `json:"started_ts"` // fractional unix s (0 = unknown)
	// Hold is the queue's word for why a waiting row waits ('' = next in
	// order); HoldOn the card its hold names, as Card labels it ('' = none).
	Hold   string `json:"hold"`
	HoldOn string `json:"hold_on"`
	// StartsIn is the queue's advisory earliest start for a waiting row, in
	// seconds from the gateway's own sample (the estimator's window,
	// INV-queue-16); < 0 = no window named for the job (not queued on the
	// route, or absence), 0 = the window says it could start now. A positive
	// bound is the only case the pane counts down; the wall never computes a
	// start itself.
	StartsIn float64 `json:"starts_in"`
	// FreesIn is the card's advisory free window at the running row, in
	// seconds from the gateway's own sample (the overview's cards[].frees_in,
	// INV-queue-16): the bound the running row's grace fade counts down
	// against. < 0 = the overview named no window for the card (absence; the
	// row shows no countdown). Only a running row carries one; the wall never
	// computes a free instant itself.
	FreesIn float64 `json:"frees_in"`
	// A render row (core/control/queue/PLAN.md C.6): its model, and while it runs its
	// step of steps (HasSteps false before its first progress report).
	Render      bool   `json:"render"`
	RenderModel string `json:"render_model"`
	Step        int64  `json:"step"`
	Steps       int64  `json:"steps"`
	HasSteps    bool   `json:"has_steps"`
}

// QueueDrain is the standing deploy drain's view (GET /v1/queue/drain;
// INV-queue-24, docs/contracts/gateway.md): a deploy's freeze holds every
// queued job below band 1 until its deadline. A nil *QueueDrain on the table
// says no freeze stands; the wall never computes a deadline itself.
type QueueDrain struct {
	SinceUnix float64 `json:"since_unix"` // when the freeze was posted
	UntilUnix float64 `json:"until_unix"` // the freeze's deadline
	Reason    string  `json:"reason"`     // who posted it
	FreezeAll bool    `json:"freeze_all"` // the stronger barrier: no new offers anywhere
}

// QueueTable is domain "queue": the ordered job rows the left section
// bottom shows (empty = the designed quiet state), the runtime reloads of the
// last hour across every entry, the entries idle with work past the
// queue's alarm (core/control/queue/PLAN.md R9, GET /v1/queue/metrics), the standing
// deploy drain (nil = none) and the standing card lock's word ("" = none).
type QueueTable struct {
	Items        []QueueItem    `json:"items"`
	Reloads1h    int            `json:"reloads_1h"`
	IdleWithWork []IdleWithWork `json:"idle_with_work"`
	Drain        *QueueDrain    `json:"drain"`
	// LockWord is the standing card lock's word (the overview's reserved
	// queue_lock field, docs/plans/CARD_LOCK.md): the lock's <ENGINE>-LOCK
	// reason ("ENGINE-LOCK") while one stands, "" when no lock stands. The
	// wall renders it as the banner beside the DRAIN countdown.
	LockWord string `json:"lock_word"`
}

// IdleWithWork is one entry free past the queue's idle-with-work alarm while a
// job that could run on it waits: the entry as the wall names it, since when,
// the job's persona and band, and the queue's word for the hold that keeps it
// ("none": nothing names it, a scheduler defect).
type IdleWithWork struct {
	Entry    string  `json:"entry"`
	Since    float64 `json:"since"` // fractional unix s
	Persona  string  `json:"persona"`
	Priority int     `json:"priority"`
	Hold     string  `json:"hold"`
}

// HostCard is one serving backend's gateway facts (a local card or a remote
// slot). VRAM and occupant come from the GPU domain, joined on ID by the pane.
type HostCard struct {
	ID        string  `json:"id"`          // card-a | card-b | card-c | host-b ...
	Model     string  `json:"model"`       // reported loaded profile ('' = none)
	Online    bool    `json:"online"`      // the entry reported a profile
	Holder    string  `json:"holder"`      // lease holder ('' = no lease)
	Priority  int     `json:"priority"`    // the lease's priority
	Phase     string  `json:"phase"`       // active | parked
	IdleS     float64 `json:"idle_s"`      // the park's age
	TokPerSec float64 `json:"tok_per_sec"` // measured rate of what is loaded
	HasPace   bool    `json:"has_pace"`    // false: no measurement of it
	// Answers is the model that last answered on the card (the newest generation
	// under the runtime-lease rule), which is what the card really serves: the plane
	// reported model-a-q5 loaded while every answer came from model-a-q6. Empty while
	// nothing has answered. AnsweredAt is that answer's finish, unix seconds (0 = none).
	Answers    string  `json:"answers"`
	AnsweredAt float64 `json:"answered_at"`
	// Render is a render job running on the card (core/control/queue/PLAN.md C.6):
	// Holder is then its executor, Model its render model, and the pace its
	// progress rate in RateUnit (it/s or s/it) instead of tokens per second.
	Render   bool   `json:"render"`
	RateUnit string `json:"rate_unit"`
}

// HostRoster is domain "hosts": the backends the gateway knows of.
type HostRoster struct {
	Cards []HostCard `json:"cards"`
}

// Event is one thing that happened, for the feed. Key identifies its subject:
// a repeat on the same key updates the newest row instead of adding one.
// Severity is the row's color: info reads as text, warn in the accent (worth the
// eye, an order as much as a warning), bad in red.
type Event struct {
	Key      string    `json:"key"`
	Severity Severity  `json:"severity"`
	At       time.Time `json:"at"`
	Text     string    `json:"text"`
	Count    int       `json:"count"` // repeats folded into this row
}

// Events is domain "events": newest first. Seq advances when the list changes.
type Events struct {
	Items []Event `json:"items"`
	Seq   uint64  `json:"seq"`
}

// Status resolves one domain's staleness inside this snapshot.
func (s *Snapshot) Status(now time.Time, d Domain) DomainStatus {
	return s.Fresh.For(d).Status(now)
}
