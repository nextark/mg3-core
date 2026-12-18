package adapt

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// maxEvents is the feed's memory: enough to crawl through, bounded for a wall
// that runs for weeks.
const maxEvents = 64

// EventTracker turns successive snapshots into the wall's event stream. It is the
// one place that knows what counts as something having happened; panes only draw
// the result. A domain's first publication is its baseline, never an event: a
// restart must not replay the world as news. Pure: the instant comes from the view.
type EventTracker struct {
	items []state.Event
	seq   uint64
	base  map[state.Domain]bool
	start time.Time // when the wall started: a source silent since is stale past its grace

	jobs      map[string]bool
	gens      map[string]bool
	sessions  map[string]state.RosterSession
	orders    map[string]bool
	payments  map[string]bool
	alerts    map[string]bool
	incidents map[string]bool
	hosts     map[string]state.HostCard
	desk      state.Desk
	field     state.FieldHero
	inquiries int
	lost      map[state.Domain]bool
	standing  map[string]time.Time // what is wrong now (Desk, a stale source), and since when
	closures  []state.Closure      // the garland's log: the newest real closures, newest first
}

// NewEventTracker returns a tracker whose stream opens with the wall starting.
func NewEventTracker(now time.Time) *EventTracker {
	t := &EventTracker{
		start:     now,
		base:      map[state.Domain]bool{},
		jobs:      map[string]bool{},
		gens:      map[string]bool{},
		sessions:  map[string]state.RosterSession{},
		orders:    map[string]bool{},
		payments:  map[string]bool{},
		alerts:    map[string]bool{},
		incidents: map[string]bool{},
		hosts:     map[string]state.HostCard{},
		lost:      map[state.Domain]bool{},
		standing:  map[string]time.Time{},
	}
	t.emit("wall", state.SeverityInfo, now, "WALL STARTED")
	return t
}

// Observe folds one snapshot in and returns the list to publish.
func (t *EventTracker) Observe(v state.View) state.Events {
	t.observeQueue(v)
	t.observeGenerations(v)
	t.observeClosures(v)
	t.observeSessions(v)
	t.observeOrders(v)
	t.observeAlerts(v)
	t.observeHosts(v)
	t.observeDesk(v)
	t.observeField(v)
	t.observeInquiries(v)
	t.observeSources(v)
	return state.Events{Items: t.withStanding(v), Seq: t.seq}
}

// standingDesk names what is wrong with Desk right now. It stays on the wall
// until it clears, because a Desk that dies unseen stays dead: operator,
// 2026-11-05, after one that did ("in RED at the top of my Event list"). Only
// DOWN stands; a degraded answer or an old mirror is news when it begins.
func standingDesk(m state.Desk, now time.Time) []state.Event {
	if m.Hero != state.DeskHealthDown {
		return nil
	}
	since := now.Add(-time.Duration(m.HealthDownS * float64(time.Second)))
	return []state.Event{{Key: "desk:standing", Severity: state.SeverityBad, At: since, Text: "DESK DOWN", Count: 1}}
}

// StandingIdle names every entry the queue reports idle with work past its
// alarm (core/control/queue/PLAN.md R9): an entry free while a job that could run on it
// waits is wrong now, so it stands warn-toned until the entry takes work, dated
// from the spell's start so the row's age is how long it has sat idle. The
// text is the entry, the waiting job's persona and band, and the hold that
// keeps it (NONE: nothing in the queue explains it).
func StandingIdle(q state.QueueTable) []state.Event {
	rows := make([]state.Event, 0, len(q.IdleWithWork))
	for _, w := range q.IdleWithWork {
		text := strings.ToUpper(w.Entry) + " IDLE WITH WORK"
		who := strings.ToUpper(w.Persona)
		if w.Priority > 0 {
			who = strings.TrimSpace(who + " P" + strconv.Itoa(w.Priority))
		}
		if who != "" {
			text += " \u00b7 " + who
		}
		if w.Hold != "" {
			text += " \u00b7 " + strings.ToUpper(strings.ReplaceAll(w.Hold, "_", " "))
		}
		rows = append(rows, state.Event{Key: "idle:" + w.Entry, Severity: state.SeverityWarn,
			At: time.Unix(0, int64(w.Since*1e9)), Text: text, Count: 1})
	}
	return rows
}

// FeedName is what the wall calls a source's feed on a row: the pane's own word where
// the pane is named for something other than the domain, else the domain upper-cased.
func FeedName(d state.Domain) string {
	switch d {
	case state.DomainSystem:
		return "SYS"
	case state.DomainCommand:
		return "MG3"
	case state.DomainRoster:
		return "SESSIONS"
	case state.DomainMarket:
		return "Desk DESK"
	case state.DomainRecent:
		return "ORDERS"
	}
	return strings.ToUpper(string(d))
}

// FeedStaleText is a stale source's standing row: the feed named, never a count.
func FeedStaleText(d state.Domain) string { return FeedName(d) + " FEED STALE" }

// standingSources names every source that is not fresh now (WARN or BAD), in the
// schema's order, warn-toned, each dated from its last good read. A source that has
// never published is named once the wall has run past the BAD age without it, so a
// starting wall does not list the world before the first reads land. The feed's own
// domain is the tracker's and never stale to itself. This is the one place a stale
// source is named outside its pane (operator 2026-11-25: no count without a name).
//
// MOTD is exempt: Root's message of the day is a daily choice, not a live feed —
// a day without a line is Root's choice ("no MOTD today"), not a broken source,
// and the band simply falls back to the Drift drift. Naming it stale would cry
// wolf every morning.
func (t *EventTracker) standingSources(v state.View) []state.Event {
	var rows []state.Event
	for _, d := range state.Domains {
		if d == state.DomainEvents || d == state.DomainClosures || d == state.DomainMOTD || v.Status(v.Now, d).Level == state.LevelFresh {
			continue
		}
		since := v.Fresh.For(d).LastOK
		if since.IsZero() {
			if v.Now.Sub(t.start) < state.DomainBadAfter {
				continue
			}
			since = t.start
		}
		rows = append(rows, state.Event{Key: "source:" + string(d), Severity: state.SeverityWarn,
			At: since, Text: FeedStaleText(d), Count: 1})
	}
	return rows
}

// withStanding is the list to publish: the standing rows hold the head above the
// stream, which is otherwise newest first and would push them off the column: Desk's
// failures in red, then the entries idle with work, then the stale sources. They are state, not news, so the baseline
// rule does not apply and a restart cannot lose one. Each keeps the instant it first
// appeared, and its own row in the stream steps aside while it stands. A row appearing
// or clearing is a change of the list.
func (t *EventTracker) withStanding(v state.View) []state.Event {
	var rows []state.Event
	if !v.Fresh.For(state.DomainDesk).LastOK.IsZero() {
		rows = standingDesk(v.Desk, v.Now)
	}
	// An idle spell read from a queue sample that is no longer fresh is not
	// "now": the stale source's own row says the queue is not being read.
	if v.Status(v.Now, state.DomainQueue).Level == state.LevelFresh {
		rows = append(rows, StandingIdle(v.Queue)...)
	}
	rows = append(rows, t.standingSources(v)...)
	shown := make(map[string]bool, len(rows))
	for i := range rows {
		shown[rows[i].Text] = true
		if since, known := t.standing[rows[i].Text]; known {
			rows[i].At = since
		} else {
			t.standing[rows[i].Text] = rows[i].At
			t.seq++
		}
	}
	for text := range t.standing {
		if !shown[text] {
			delete(t.standing, text)
			t.seq++
		}
	}
	for _, it := range t.items {
		if !shown[it.Text] {
			rows = append(rows, it)
		}
	}
	return rows
}

// emit puts one event at the head; the same subject again folds into the head row.
func (t *EventTracker) emit(key string, sev state.Severity, at time.Time, text string) {
	t.seq++
	if len(t.items) > 0 && t.items[0].Key == key && t.items[0].Text == text {
		t.items[0].At = at
		t.items[0].Count++
		return
	}
	t.items = slices.Insert(t.items, 0, state.Event{Key: key, Severity: sev, At: at, Text: text, Count: 1})
	if len(t.items) > maxEvents {
		t.items = t.items[:maxEvents]
	}
}

// baseline reports whether domain d should be diffed: published, and not on the
// publication that sets its baseline. The caller records its state either way.
func (t *EventTracker) baseline(v state.View, d state.Domain) (published, news bool) {
	if v.Fresh.For(d).LastOK.IsZero() {
		return false, false
	}
	news = t.base[d]
	t.base[d] = true
	return true, news
}

func (t *EventTracker) observeQueue(v state.View) {
	published, news := t.baseline(v, state.DomainQueue)
	if !published {
		return
	}
	running := map[string]bool{}
	for _, q := range v.Queue.Items {
		// A row with no queue time is a foreign lease: the holder event says it.
		if !q.Running || q.QueuedAt == 0 {
			continue
		}
		running[q.JobID] = true
		if news && !t.jobs[q.JobID] {
			what := q.NamedModel
			if what == "" {
				what = q.Capability
			}
			text := "JOB " + q.Subject
			if what != "" {
				text += " \u00b7 " + what
			}
			t.emit("job:"+q.Subject+":"+what, state.SeverityInfo, v.Now, text)
		}
	}
	t.jobs = running
}

// observeGenerations follows the measured generations: each one is an event with its
// real finish time, so a restart shows the recent answers where they belong, like the
// incidents. A generation the plane gave no time for is news only once seen live. The
// plane's window is short, so what left it is forgotten: a job never returns.
func (t *EventTracker) observeGenerations(v state.View) {
	published, news := t.baseline(v, state.DomainCommand)
	if !published {
		return
	}
	seen := make(map[string]bool, len(v.Command.Recent))
	gens := v.Command.Recent
	for i := len(gens) - 1; i >= 0; i-- { // oldest first, so the newest ends at the head
		g := gens[i]
		seen[g.JobID] = true
		if t.gens[g.JobID] {
			continue
		}
		at := g.At
		if at.IsZero() {
			if !news {
				continue
			}
			at = v.Now
		}
		t.emit("gen:"+g.JobID, state.SeverityInfo, at, generationLine(g, v.GPU.Cards))
	}
	t.gens = seen
}

// observeClosures follows the measured generations as the board's closures:
// each finished generation is one real closure, named by what it was (Root's
// gimmick, 2026-12-11: "Each light one real closure on the board, palette-hued
// by project, and the dark ones stay dark. Computed once per refresh, not per
// frame"). The closures domain is the garland's log: the newest closures,
// newest first, bounded to the garland's light count. The baseline rule holds
// (a restart shows the recent closures where they belong, like the incidents).
func (t *EventTracker) observeClosures(v state.View) {
	published, news := t.baseline(v, state.DomainCommand)
	if !published {
		return
	}
	seen := make(map[string]bool, len(v.Command.Recent))
	gens := v.Command.Recent
	var out []state.Closure
	// The gateway's Recent is newest first (gwmon contract), so the first
	// unseen generation IS the newest closure: walk forward, append.
	for _, g := range gens {
		seen[g.JobID] = true
		if t.gens[g.JobID] {
			continue
		}
		at := g.At
		if at.IsZero() {
			if !news {
				continue
			}
			at = v.Now
		}
		out = append(out, state.Closure{
			Subject: closureSubject(g),
			Project: closureProject(g),
			At:      at,
		})
	}
	t.gens = seen
	if len(out) == 0 {
		return
	}
	// Bounded to the garland's budget (the rail's light count).
	if len(out) > maxClosureLights {
		out = out[:maxClosureLights]
	}
	merged := append(out, t.closures...)
	if len(merged) > maxClosureLights {
		merged = merged[:maxClosureLights]
	}
	t.closures = merged
}

// maxClosureLights is the garland's light budget: the closures domain never
// grows past the string of lights that carries it.
const maxClosureLights = 41

// Closures returns the garland's log: the newest real closures, newest first,
// bounded to the light budget. The events tracker computes it once per refresh
// (Root's gimmick, 2026-12-11: "Computed once per refresh, not per frame").
func (t *EventTracker) Closures() []state.Closure {
	return t.closures
}

// closureSubject names the closure by what it was for: the model that answered,
// else the job's subject, else the capability.
func closureSubject(g state.Generation) string {
	if g.Model != "" {
		return g.Model
	}
	if g.Executor != "" {
		return g.Executor
	}
	return "ANSWERED"
}

// closureProject is the closure's palette family: the card it ran on is the
// project (card-a cool, card-b cool-silver, the room's own otherwise). The garland
// hues its lights by it; the dark ones stay dark.
func closureProject(g state.Generation) string {
	if g.Card != "" {
		return g.Card
	}
	return ""
}

// generationLine is a generation's row: an LLM generation's generationText, a
// render generation's card, executor, model, steps and rate:
// card-b · WORKER · RENDER-MODEL · 30 STEPS · 1.8 IT/S (core/control/queue/PLAN.md C.6).
func generationLine(g state.Generation, cards []state.GPUCard) string {
	if !g.Render {
		return generationText(g)
	}
	var parts []string
	if card := cardLabel(g.Card, cards); card != "" {
		parts = append(parts, strings.ToUpper(card))
	}
	if g.Executor != "" {
		parts = append(parts, strings.ToUpper(g.Executor))
	}
	parts = append(parts, strings.ToUpper(g.Model))
	if g.Steps > 0 {
		parts = append(parts, strconv.FormatInt(g.Steps, 10)+"\u00a0STEPS")
	}
	if g.Rate > 0 && g.RateUnit != "" {
		parts = append(parts, strconv.FormatFloat(g.Rate, 'f', 1, 64)+"\u00a0"+strings.ToUpper(g.RateUnit))
	}
	return strings.Join(parts, " \u00b7 ")
}

// generationText is a generation's row: what answered, how much, how fast. A number
// and its unit are bound by a no-break space, so a row that wraps never strands a unit.
func generationText(g state.Generation) string {
	text := strings.ToUpper(g.Model)
	if text == "" {
		text = "ANSWERED"
	}
	text += " \u00b7 " + strconv.FormatInt(g.Tokens, 10) + "\u00a0TOK"
	if g.TPS > 0 {
		text += " \u00b7 " + strconv.FormatFloat(g.TPS, 'f', 0, 64) + "\u00a0T/S"
	}
	return text
}

// sessionLabel names a session on a row.
func sessionLabel(s state.RosterSession) string {
	if s.Workspace == "" {
		return s.Session
	}
	return s.Workspace + " \u00b7 " + s.Session
}

func (t *EventTracker) observeSessions(v state.View) {
	published, news := t.baseline(v, state.DomainRoster)
	if !published {
		return
	}
	now := map[string]state.RosterSession{}
	for _, s := range v.ROSTER.Sessions {
		now[s.Key] = s
		prev, known := t.sessions[s.Key]
		switch {
		case !news:
		case !known:
			t.emit("session:"+s.Key, state.SeverityInfo, v.Now, "SESSION "+sessionLabel(s))
		case prev.State == s.State:
		case s.State == state.SessionBlocked:
			t.emit("session:"+s.Key, state.SeverityWarn, v.Now, "BLOCKED "+sessionLabel(s))
		case s.State == state.SessionWorking:
			t.emit("session:"+s.Key, state.SeverityInfo, v.Now, "WORKING "+sessionLabel(s))
		case prev.State == state.SessionWorking:
			t.emit("session:"+s.Key, state.SeverityInfo, v.Now, "FINISHED "+sessionLabel(s))
		}
	}
	if news {
		for key, s := range t.sessions {
			if _, alive := now[key]; !alive {
				t.emit("session:"+key, state.SeverityInfo, v.Now, "ENDED "+sessionLabel(s))
			}
		}
	}
	t.sessions = now
}

func (t *EventTracker) observeOrders(v state.View) {
	published, news := t.baseline(v, state.DomainRecent)
	if !published {
		return
	}
	for _, o := range v.Recent.Orders {
		if news && !t.orders[o.Ref] {
			t.emit("order:"+o.Ref, state.SeverityNotable, v.Now, "NEW ORDER "+o.Ref)
		}
		t.orders[o.Ref] = true
	}
	for _, p := range v.Recent.Payments {
		key := p.Amount + "|" + p.Country
		if news && !t.payments[key] {
			t.emit("payment:"+key, state.SeverityNotable, v.Now, "PAYMENT "+p.Amount+" \u00b7 "+p.Country)
		}
		t.payments[key] = true
	}
}

// observeAlerts follows the alert set and the kernel incidents. An alert that
// only repeats an incident's headline is the same news, and an incident carries
// its real age, so a restart shows the boot's incidents where they belong.
func (t *EventTracker) observeAlerts(v state.View) {
	if published, _ := t.baseline(v, state.DomainIncidents); published {
		for _, in := range v.Incidents {
			if !t.incidents[in.Headline] {
				at := v.Now.Add(-time.Duration(in.AgeS * float64(time.Second)))
				t.emit("incident:"+in.Headline, in.Severity, at, in.Headline)
				t.incidents[in.Headline] = true
			}
		}
	}
	published, news := t.baseline(v, state.DomainAlerts)
	if !published {
		return
	}
	now := map[string]bool{}
	for _, a := range v.Alerts.Items {
		now[a.Headline] = true
		if news && !t.alerts[a.Headline] && !t.incidents[a.Headline] {
			t.emit("alert:"+a.Headline, a.Severity, v.Now, a.Headline)
		}
	}
	if news {
		for h := range t.alerts {
			if !now[h] && !t.incidents[h] {
				t.emit("alert:"+h, state.SeverityInfo, v.Now, "CLEARED "+h)
			}
		}
	}
	t.alerts = now
}

func (t *EventTracker) observeHosts(v state.View) {
	published, news := t.baseline(v, state.DomainHosts)
	if !published {
		return
	}
	now := map[string]state.HostCard{}
	for _, h := range v.Hosts.Cards {
		now[h.ID] = h
		if !news {
			continue
		}
		prev := t.hosts[h.ID]
		id := strings.ToUpper(h.ID)
		switch {
		case h.Model != "" && h.Model != prev.Model:
			t.emit("host:"+h.ID, state.SeverityInfo, v.Now, id+" LOADED "+h.Model)
		case h.Model == "" && prev.Model != "":
			t.emit("host:"+h.ID, state.SeverityInfo, v.Now, id+" UNLOADED "+prev.Model)
		}
		switch {
		case h.Holder != "" && h.Holder != prev.Holder:
			t.emit("holder:"+h.ID, state.SeverityInfo, v.Now,
				id+" HELD BY "+strings.ToUpper(h.Holder)+" P"+strconv.Itoa(h.Priority))
		case h.Holder == "" && prev.Holder != "":
			t.emit("holder:"+h.ID, state.SeverityInfo, v.Now, id+" RELEASED")
		}
	}
	if news {
		for id, prev := range t.hosts {
			if _, alive := now[id]; !alive && prev.Model != "" {
				t.emit("host:"+id, state.SeverityInfo, v.Now, strings.ToUpper(id)+" UNLOADED "+prev.Model)
			}
		}
	}
	t.hosts = now
}

func (t *EventTracker) observeDesk(v state.View) {
	published, news := t.baseline(v, state.DomainDesk)
	if !published {
		return
	}
	m, prev := v.Desk, t.desk
	t.desk = m
	if !news {
		return
	}
	if m.Hero != prev.Hero {
		switch m.Hero {
		case state.DeskHealthDown:
			t.emit("desk", state.SeverityBad, v.Now, "DESK DOWN")
		case state.DeskHealthDegraded:
			t.emit("desk", state.SeverityWarn, v.Now, "DESK DEGRADED")
		case state.DeskMirrorStale:
			t.emit("desk", state.SeverityWarn, v.Now, "DESK MIRROR STALE")
		case state.DeskRegime:
			t.emit("desk", state.SeverityInfo, v.Now, "DESK BACK")
		}
	}
	if m.RegimeKnown && m.RegimePhase != prev.RegimePhase {
		t.emit("desk:regime", state.SeverityInfo, v.Now, "DESK REGIME "+m.RegimePhase)
	}
	if m.LastDeepReadS > 0 && prev.LastDeepReadS > 0 && m.LastDeepReadS < prev.LastDeepReadS {
		t.emit("desk:read", state.SeverityInfo, v.Now, "DESK DEEP READ")
	}
}

func (t *EventTracker) observeField(v state.View) {
	published, news := t.baseline(v, state.DomainField)
	if !published {
		return
	}
	hero := v.Field.Hero
	if news && hero != t.field {
		switch hero {
		case state.FieldNeedsAttention:
			t.emit("field", state.SeverityBad, v.Now, "FIELD NEEDS ATTENTION")
		case state.FieldPhoneCaptureActive:
			t.emit("field", state.SeverityInfo, v.Now, "FIELD PHONE CAPTURE")
		case state.FieldPhoneLabActive:
			t.emit("field", state.SeverityInfo, v.Now, "FIELD PHONE LAB")
		case state.FieldIdle:
			t.emit("field", state.SeverityInfo, v.Now, "FIELD IDLE")
		}
	}
	t.field = hero
}

func (t *EventTracker) observeInquiries(v state.View) {
	published, news := t.baseline(v, state.DomainInquiries)
	if !published || v.Inquiries.State != state.InqOK || !v.Inquiries.Complete {
		return
	}
	if news && v.Inquiries.Total > t.inquiries {
		t.emit("inquiry", state.SeverityNotable, v.Now, "NEW INQUIRY \u00b7 "+strconv.Itoa(v.Inquiries.Total)+" TOTAL")
	}
	t.inquiries = v.Inquiries.Total
}

// observeSources reports a source coming back after it went past BAD. Its going
// stale is not news but state: the standing row names it while it lasts
// (standingSources). A blip that never reached BAD clears without a row.
// MOTD is exempt for the same reason standingSources exempts it: a daily choice
// is not a feed, and its coming back is not news.
func (t *EventTracker) observeSources(v state.View) {
	for _, d := range state.Domains {
		if d == state.DomainEvents || d == state.DomainClosures || d == state.DomainMOTD || v.Fresh.For(d).LastOK.IsZero() {
			continue
		}
		level := v.Status(v.Now, d).Level
		if level == state.LevelFresh && t.lost[d] {
			t.emit("source:"+string(d), state.SeverityInfo, v.Now, FeedName(d)+" FEED BACK")
		}
		switch level {
		case state.LevelBad:
			t.lost[d] = true
		case state.LevelFresh:
			t.lost[d] = false
		}
	}
}
