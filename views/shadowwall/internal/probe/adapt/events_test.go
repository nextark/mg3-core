package adapt

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

var evtT0 = time.Unix(1_800_000_000, 0)

// world is a snapshot with every domain published.
func world() *state.Snapshot {
	f := state.DomainFreshness{LastOK: evtT0}
	s := &state.Snapshot{}
	s.Fresh = state.Freshness{System: f, GPU: f, Command: f, ROSTER: f, Desk: f, Market: f, Field: f,
		Incidents: f, Alerts: f, Web: f, Recent: f, Hosts: f, Queue: f, Inquiries: f, Inbox: f,
		Events: f, Watch: f}
	s.Inquiries = state.Inquiries{State: state.InqOK, Complete: true}
	return s
}

// live is the view at now of a world whose sources all just published: every domain
// that has published reads fresh at now (one left unpublished stays so), so a test
// about news is not also a test about staleness.
func live(s *state.Snapshot, now time.Time) state.View {
	c := *s
	for _, f := range []*state.DomainFreshness{&c.Fresh.System, &c.Fresh.GPU, &c.Fresh.Command,
		&c.Fresh.ROSTER, &c.Fresh.Desk, &c.Fresh.Market, &c.Fresh.Field, &c.Fresh.Incidents,
		&c.Fresh.Alerts, &c.Fresh.Web, &c.Fresh.Recent, &c.Fresh.Hosts, &c.Fresh.Queue,
		&c.Fresh.Inquiries, &c.Fresh.Inbox, &c.Fresh.Events, &c.Fresh.Watch} {
		if !f.LastOK.IsZero() {
			f.LastOK = now
		}
	}
	return state.View{Snapshot: &c, Now: now}
}

func texts(e state.Events) string {
	var out []string
	for _, it := range e.Items {
		out = append(out, it.Text)
	}
	return strings.Join(out, " | ")
}

// Identical snapshots are silent, and a first publication is a baseline: a restart
// must not replay the world as news.
func TestEventsBaselineIsSilent(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.Queue.Items = []state.QueueItem{{JobID: "j1", Subject: "coder", NamedModel: "q5", Running: true, QueuedAt: 1}}
	s.ROSTER.Sessions = []state.RosterSession{{Key: "a", Workspace: "MG3", Session: "S", State: state.SessionWorking}}
	s.Recent.Orders = []state.OrderRow{{Ref: "R1"}}
	s.Alerts.Items = []state.Alert{{Severity: state.SeverityWarn, Headline: "FAIL x"}}
	s.Hosts.Cards = []state.HostCard{{ID: "card-c", Model: "model-c"}}
	s.Desk = state.Desk{Hero: state.DeskMirrorStale}
	s.Field.Hero = state.FieldIdle
	s.Inquiries.Total = 12

	first := tr.Observe(live(s, evtT0))
	if got := texts(first); got != "WALL STARTED" {
		t.Fatalf("first observe = %q", got)
	}
	again := tr.Observe(live(s, evtT0.Add(time.Second)))
	if got := texts(again); got != "WALL STARTED" || again.Seq != first.Seq {
		t.Fatalf("identical snapshot = %q (seq %d -> %d)", got, first.Seq, again.Seq)
	}
}

func TestEventsNamedTransitions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		before, after func(*state.Snapshot)
		want          string
		sev           state.Severity
	}{
		{"job starts", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Queue.Items = []state.QueueItem{{JobID: "j", Subject: "coder", NamedModel: "model-a-q5", Running: true, QueuedAt: 1}}
		}, "JOB coder \u00b7 model-a-q5", state.SeverityInfo},
		{"a foreign lease row is the holder event's", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Queue.Items = []state.QueueItem{{JobID: "gpu-worker-1", Subject: "worker", Running: true}}
		}, "", ""},
		{"session blocks", func(s *state.Snapshot) {
			s.ROSTER.Sessions = []state.RosterSession{{Key: "a", Workspace: "MG3", Session: "S", State: state.SessionWorking}}
		}, func(s *state.Snapshot) {
			s.ROSTER.Sessions = []state.RosterSession{{Key: "a", Workspace: "MG3", Session: "S", State: state.SessionBlocked}}
		}, "BLOCKED MG3 \u00b7 S", state.SeverityWarn},
		{"session finishes", func(s *state.Snapshot) {
			s.ROSTER.Sessions = []state.RosterSession{{Key: "a", Session: "S", State: state.SessionWorking}}
		}, func(s *state.Snapshot) {
			s.ROSTER.Sessions = []state.RosterSession{{Key: "a", Session: "S", State: state.SessionIdle}}
		}, "FINISHED S", state.SeverityInfo},
		{"session ends", func(s *state.Snapshot) {
			s.ROSTER.Sessions = []state.RosterSession{{Key: "a", Workspace: "Field", Session: "S"}}
		}, func(s *state.Snapshot) { s.ROSTER.Sessions = nil }, "ENDED Field \u00b7 S", state.SeverityInfo},
		{"new order", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Recent.Orders = []state.OrderRow{{Ref: "SITE-A-AE20"}}
		}, "NEW ORDER SITE-A-AE20", state.SeverityNotable},
		{"payment", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Recent.Payments = []state.PaymentRow{{Amount: "25 USDT", Country: "US"}}
		}, "PAYMENT 25 USDT \u00b7 US", state.SeverityNotable},
		{"alert raised", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Alerts.Items = []state.Alert{{Severity: state.SeverityBad, Headline: "FAIL worker"}}
		}, "FAIL worker", state.SeverityBad},
		{"alert cleared", func(s *state.Snapshot) {
			s.Alerts.Items = []state.Alert{{Severity: state.SeverityBad, Headline: "FAIL worker"}}
		}, func(s *state.Snapshot) { s.Alerts.Items = nil }, "CLEARED FAIL worker", state.SeverityInfo},
		{"model loads", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Hosts.Cards = []state.HostCard{{ID: "card-a", Model: "model-a-q5"}}
		}, "CARD-A LOADED model-a-q5", state.SeverityInfo},
		{"remote slot goes away", func(s *state.Snapshot) {
			s.Hosts.Cards = []state.HostCard{{ID: "card-c", Model: "model-c"}}
		}, func(s *state.Snapshot) { s.Hosts.Cards = nil }, "CARD-C UNLOADED model-c", state.SeverityInfo},
		{"a holder takes the card", func(*state.Snapshot) {}, func(s *state.Snapshot) {
			s.Hosts.Cards = []state.HostCard{{ID: "card-b", Holder: "worker", Priority: 1}}
		}, "CARD-B HELD BY WORKER P1", state.SeverityInfo},
		{"desk down", func(s *state.Snapshot) { s.Desk.Hero = state.DeskRegime }, func(s *state.Snapshot) {
			s.Desk.Hero = state.DeskHealthDown
		}, "DESK DOWN", state.SeverityBad},
		{"desk degraded", func(s *state.Snapshot) { s.Desk.Hero = state.DeskRegime }, func(s *state.Snapshot) {
			s.Desk.Hero = state.DeskHealthDegraded
		}, "DESK DEGRADED", state.SeverityWarn},
		{"desk mirror stale", func(s *state.Snapshot) { s.Desk.Hero = state.DeskRegime }, func(s *state.Snapshot) {
			s.Desk.Hero = state.DeskMirrorStale
		}, "DESK MIRROR STALE", state.SeverityWarn},
		{"regime turns", func(s *state.Snapshot) {
			s.Desk = state.Desk{Hero: state.DeskRegime, RegimeKnown: true, RegimePhase: "A"}
		}, func(s *state.Snapshot) {
			s.Desk = state.Desk{Hero: state.DeskRegime, RegimeKnown: true, RegimePhase: "B"}
		}, "DESK REGIME B", state.SeverityInfo},
		{"a new deep read", func(s *state.Snapshot) { s.Desk.LastDeepReadS = 900 }, func(s *state.Snapshot) {
			s.Desk.LastDeepReadS = 30
		}, "DESK DEEP READ", state.SeverityInfo},
		{"field needs attention", func(s *state.Snapshot) { s.Field.Hero = state.FieldIdle }, func(s *state.Snapshot) {
			s.Field.Hero = state.FieldNeedsAttention
		}, "FIELD NEEDS ATTENTION", state.SeverityBad},
		{"new inquiry", func(s *state.Snapshot) { s.Inquiries.Total = 2 }, func(s *state.Snapshot) {
			s.Inquiries.Total = 3
		}, "NEW INQUIRY \u00b7 3 TOTAL", state.SeverityNotable},
		{"a feed outage is not an inquiry count", func(s *state.Snapshot) { s.Inquiries.Total = 2 }, func(s *state.Snapshot) {
			s.Inquiries = state.Inquiries{State: state.InqOffline, Total: 9}
		}, "", ""},
	} {
		tr := NewEventTracker(evtT0)
		s := world()
		tc.before(s)
		tr.Observe(live(s, evtT0))
		s2 := world()
		tc.before(s2)
		tc.after(s2)
		got := tr.Observe(live(s2, evtT0.Add(time.Second)))
		if tc.want == "" {
			if len(got.Items) != 1 {
				t.Errorf("%s: emitted %q, want nothing", tc.name, texts(got))
			}
			continue
		}
		if got.Items[0].Text != tc.want || got.Items[0].Severity != tc.sev {
			t.Errorf("%s: head = %+v, want %q/%s", tc.name, got.Items[0], tc.want, tc.sev)
		}
	}
}

// A standing Desk failure holds the head in red under later news, keeps its first
// instant, appears once, and goes back into the stream when it clears.
func TestEventsStandingDeskHoldsTheHead(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.Desk.Hero = state.DeskRegime
	tr.Observe(live(s, evtT0))

	down := world()
	down.Desk = state.Desk{Hero: state.DeskHealthDown, HealthDownS: 600}
	at := evtT0.Add(time.Minute)
	got := tr.Observe(live(down, at))
	if got.Items[0].Text != "DESK DOWN" || got.Items[0].Severity != state.SeverityBad {
		t.Fatalf("head = %+v", got.Items[0])
	}
	began, seq := got.Items[0].At, got.Seq
	if !began.Equal(at.Add(-10 * time.Minute)) {
		t.Errorf("down began %v, want ten minutes before %v", began, at)
	}

	for i := 1; i <= 5; i++ {
		down.Inquiries.Total = i
		later := at.Add(time.Duration(i) * time.Hour)
		down.Desk.HealthDownS = 600 + later.Sub(at).Seconds()
		got = tr.Observe(live(down, later))
	}
	if got.Items[0].Text != "DESK DOWN" {
		t.Fatalf("later news took the head: %q", texts(got))
	}
	if !got.Items[0].At.Equal(began) {
		t.Errorf("the down row moved from %v to %v", began, got.Items[0].At)
	}
	if n := strings.Count(texts(got), "DESK DOWN"); n != 1 {
		t.Errorf("down shown %d times: %q", n, texts(got))
	}
	if got.Seq <= seq {
		t.Errorf("seq did not move with the news: %d then %d", seq, got.Seq)
	}

	seq = got.Seq
	up := world()
	up.Desk.Hero = state.DeskRegime
	up.Inquiries.Total = 5
	got = tr.Observe(live(up, at.Add(6*time.Hour)))
	if got.Items[0].Severity == state.SeverityBad {
		t.Errorf("a cleared failure still holds the head: %q", texts(got))
	}
	for _, want := range []string{"DESK BACK", "DESK DOWN"} {
		if !strings.Contains(texts(got), want) {
			t.Errorf("%q missing after the clear: %q", want, texts(got))
		}
	}
	if got.Seq <= seq {
		t.Errorf("clearing did not change the list: seq %d then %d", seq, got.Seq)
	}
}

// A restart cannot lose a standing failure: it is state, not replayed news.
func TestEventsStandingDeskSurvivesARestart(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.Desk = state.Desk{Hero: state.DeskHealthDown}
	got := tr.Observe(live(s, evtT0))
	if want := "DESK DOWN | WALL STARTED"; texts(got) != want {
		t.Errorf("first observe = %q, want %q", texts(got), want)
	}
}

// Nothing stands before Desk's state has been read once, and an amber state (a
// degraded answer, an old mirror) never takes the head.
func TestEventsStandingDeskNeedsAReadAndARealFailure(t *testing.T) {
	t.Parallel()
	unread := world()
	unread.Fresh.Desk = state.DomainFreshness{}
	unread.Desk = state.Desk{Hero: state.DeskHealthDown}
	got := NewEventTracker(evtT0).Observe(live(unread, evtT0))
	if texts(got) != "WALL STARTED" {
		t.Errorf("unread record = %q", texts(got))
	}
	for _, hero := range []state.DeskHero{state.DeskMirrorStale, state.DeskHealthDegraded} {
		amber := world()
		amber.Desk = state.Desk{Hero: hero}
		got = NewEventTracker(evtT0).Observe(live(amber, evtT0))
		if texts(got) != "WALL STARTED" {
			t.Errorf("%s = %q", hero, texts(got))
		}
	}
}

// A tool loop on one model is one row counting up, not a screen of the same line.
func TestEventsFoldRepeats(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	tr.Observe(live(s, evtT0))
	var got state.Events
	for i, id := range []string{"j1", "j2", "j3"} {
		next := world()
		next.Queue.Items = []state.QueueItem{{JobID: id, Subject: "coder", NamedModel: "q5", Running: true, QueuedAt: 1}}
		got = tr.Observe(live(next, evtT0.Add(time.Duration(i+1)*time.Second)))
	}
	if len(got.Items) != 2 || got.Items[0].Count != 3 || !got.Items[0].At.Equal(evtT0.Add(3*time.Second)) {
		t.Fatalf("items = %+v", got.Items)
	}
}

// The boot's incidents show at their real age, once, even on the baseline; an
// alert repeating an incident adds no second row.
func TestEventsIncidentsKeepTheirAge(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.Incidents = []state.Incident{{Severity: state.SeverityBad, Headline: "HOST OOM", AgeS: 600}}
	s.Alerts.Items = []state.Alert{{Severity: state.SeverityBad, Headline: "HOST OOM"}}
	tr.Observe(live(s, evtT0))
	got := tr.Observe(live(s, evtT0.Add(time.Second)))
	if len(got.Items) != 2 || got.Items[0].Text != "HOST OOM" || !got.Items[0].At.Equal(evtT0.Add(-10*time.Minute)) {
		t.Fatalf("items = %+v", got.Items)
	}
}

// A stale source is named, never counted: while it is not fresh a warn row names its
// feed at the head, dated from its last good read; coming back after BAD is one row of
// news; a blip that never reached BAD clears without one.
func TestEventsStaleSourceIsNamed(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	tr.Observe(live(s, evtT0.Add(time.Second)))

	lost := state.View{Snapshot: world(), Now: evtT0.Add(time.Second)}
	at := evtT0.Add(41 * time.Minute)
	for _, f := range []*state.DomainFreshness{&lost.Fresh.System, &lost.Fresh.GPU, &lost.Fresh.Command,
		&lost.Fresh.ROSTER, &lost.Fresh.Market, &lost.Fresh.Field, &lost.Fresh.Incidents, &lost.Fresh.Alerts,
		&lost.Fresh.Web, &lost.Fresh.Recent, &lost.Fresh.Hosts, &lost.Fresh.Queue, &lost.Fresh.Inquiries,
		&lost.Fresh.Inbox, &lost.Fresh.Events, &lost.Fresh.Watch} {
		f.LastOK = at // every source but desk is live
	}
	lost.Now = at
	got := tr.Observe(lost)
	head := got.Items[0]
	if head.Text != "DESK FEED STALE" || head.Severity != state.SeverityWarn || !head.At.Equal(evtT0) {
		t.Fatalf("head = %+v, want DESK FEED STALE (warn) since its last read: %s", head, texts(got))
	}
	if n := strings.Count(texts(got), "FEED STALE"); n != 1 {
		t.Errorf("%d stale rows, want the one stale source: %s", n, texts(got))
	}

	back := tr.Observe(live(world(), at.Add(time.Second)))
	if strings.Contains(texts(back), "FEED STALE") || !strings.Contains(texts(back), "DESK FEED BACK") {
		t.Fatalf("after the read came back: %s", texts(back))
	}

	blip := world()
	blip.Fresh.Web.LastError = "timeout" // WARN at once, never BAD
	got = tr.Observe(live(blip, at.Add(2*time.Second)))
	if !strings.Contains(texts(got), "WEB FEED STALE") {
		t.Fatalf("a failed read not named: %s", texts(got))
	}
	got = tr.Observe(live(world(), at.Add(3*time.Second)))
	if strings.Contains(texts(got), "WEB FEED") {
		t.Errorf("a blip left a row: %s", texts(got))
	}
}

// A source that never published is named only once the wall has run past the BAD age
// without it: a starting wall does not list the world before its first reads.
func TestEventsUnpublishedSourceWaitsForItsGrace(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.Fresh.Watch = state.DomainFreshness{}
	if got := tr.Observe(live(s, evtT0.Add(time.Second))); strings.Contains(texts(got), "STALE") {
		t.Errorf("named during the grace: %s", texts(got))
	}
	got := tr.Observe(live(s, evtT0.Add(state.DomainBadAfter)))
	if got.Items[0].Text != "WATCH FEED STALE" || !got.Items[0].At.Equal(evtT0) {
		t.Errorf("past the grace head = %+v: %s", got.Items[0], texts(got))
	}
}

// The stream stays bounded for a wall that runs for weeks.
func TestEventsBounded(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	for i := 0; i < maxEvents*2; i++ {
		tr.emit(strings.Repeat("k", i+1), state.SeverityInfo, evtT0, "E")
	}
	if len(tr.items) != maxEvents {
		t.Fatalf("items = %d", len(tr.items))
	}
}

// Generations are the feed's pulse: at the baseline the ones with a real finish time
// are replayed where they belong (a restart does not lose the recent answers), a
// timeless one waits to be seen live, and a new one later is news once.
func TestEventsGenerations(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.Fresh.Command = state.DomainFreshness{LastOK: evtT0}
	s.Command.Recent = []state.Generation{
		{JobID: "j2", Model: "model-a-q6", Tokens: 312, TPS: 60.1, At: evtT0.Add(-20 * time.Second)},
		{JobID: "j1", Model: "model-a-q6", Tokens: 40, TPS: 58, At: evtT0.Add(-90 * time.Second)},
		{JobID: "j0", Model: "model-c", Tokens: 9},
	}
	first := tr.Observe(live(s, evtT0))
	if got := texts(first); got != "MODEL-A-Q6 · 312 TOK · 60 T/S | MODEL-A-Q6 · 40 TOK · 58 T/S | WALL STARTED" {
		t.Fatalf("baseline = %q", got)
	}
	if first.Items[0].At != evtT0.Add(-20*time.Second) || first.Items[1].At != evtT0.Add(-90*time.Second) {
		t.Errorf("replayed times = %v, %v", first.Items[0].At, first.Items[1].At)
	}
	again := tr.Observe(live(s, evtT0.Add(time.Second)))
	if again.Seq != first.Seq {
		t.Fatalf("an unchanged window is not news: %q", texts(again))
	}
	// Later: a new timed one and a new timeless one are news; the timeless one that
	// was there at the baseline stays silent (it happened before the wall looked).
	s2 := world()
	s2.Fresh.Command = s.Fresh.Command
	s2.Command.Recent = []state.Generation{
		{JobID: "j4", Model: "model-c", Tokens: 12},
		{JobID: "j3", Model: "model-a-q6", Tokens: 100, TPS: 61, At: evtT0.Add(5 * time.Second)},
		{JobID: "j0", Model: "model-c", Tokens: 9},
		s.Command.Recent[0],
	}
	next := tr.Observe(live(s2, evtT0.Add(6*time.Second)))
	if got := texts(next); !strings.HasPrefix(got, "MODEL-C · 12 TOK | MODEL-A-Q6 · 100 TOK · 61 T/S | MODEL-A-Q6 · 312 TOK") {
		t.Fatalf("later window = %q", got)
	}
	if next.Items[0].At != evtT0.Add(6*time.Second) {
		t.Errorf("a timeless generation seen live takes the instant: %v", next.Items[0].At)
	}
}
