package state

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe"
)

func TestTypedPublishAndView(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	s := NewStore(func() time.Time { return clock })

	s.SetSystem(SystemVitals{CPUPct: 23, Load1: 1.25, MemUsed: 8 << 30, MemTotal: 32 << 30})
	s.SetGPU(GPUStats{Cards: []GPUCard{{ID: "card-a", TempC: 61, HasModel: true}}})
	s.SetCommand(CommandCore{Hero: CommandAnswering, Persona: "MG3", WaitingTurns: 3})
	s.SetRoster(Roster{Sessions: []RosterSession{{Agent: "a", State: SessionWorking}}})
	s.SetDesk(Desk{Hero: DeskRegime, ResearchQueue: 8})
	s.SetMarket(Market{Quotes: []MarketQuote{{Symbol: "BTC", Price: 59711}}})
	s.SetField(Field{Hero: FieldIdle, WebUI: "UP"})
	s.SetIncidents([]Incident{{Severity: SeverityWarn, Headline: "x"}})
	s.SetAlerts(Alerts{Items: []Alert{{Severity: SeverityBad, Headline: "y"}}, Anomalies: 3})
	s.SetWeb(Web{Sites: []WebSite{{ID: "all", Name: "ALL", OK: true, Views24h: 19}}})
	s.SetRecent(Recent{Orders: []OrderRow{{Ref: "X-1", AgeS: 60, Unseen: true}}, OpenOrders: 1})
	s.SetQueue(QueueTable{Items: []QueueItem{{Subject: "root", Capability: "chat", Priority: 1, Running: true, Persona: "MG3"}}})
	s.SetHosts(HostRoster{Cards: []HostCard{{ID: "card-c"}}})
	s.SetInquiries(Inquiries{State: InqOK, Total: 2, Received: 1, Completed: 1, Complete: true})
	s.SetInbox(InboxWatchers{Lanes: []InboxWatch{{Name: "SITE-B", Display: "WATCHING"}}})
	s.SetEvents(Events{Seq: 1, Items: []Event{{Text: "WALL STARTED"}}})
	s.SetWatch(Watch{Open: 1})
	s.SetMOTD(MOTD{Text: "THE TORCH STAYS", By: "root"})
	s.SetClosures([]Closure{{Subject: "model-demo", Project: "card-a", At: clock}})

	v := s.View()
	if v.System.Load1 != 1.25 || v.System.MemTotal != 32<<30 {
		t.Fatalf("system = %+v", v.System)
	}
	if len(v.GPU.Cards) != 1 || v.GPU.Cards[0].TempC != 61 {
		t.Fatalf("gpu = %+v", v.GPU)
	}
	if v.Command.WaitingTurns != 3 || v.ROSTER.Sessions[0].Agent != "a" {
		t.Fatalf("command/roster = %+v %+v", v.Command, v.ROSTER)
	}
	if v.Desk.ResearchQueue != 8 || v.Field.WebUI != "UP" {
		t.Fatalf("desk/field = %+v %+v", v.Desk, v.Field)
	}
	if v.Alerts.Anomalies != 3 {
		t.Fatalf("alerts = %+v", v.Alerts)
	}
	if len(v.Web.Sites) != 1 || v.Web.Sites[0].Views24h != 19 {
		t.Fatalf("web = %+v", v.Web)
	}
	if len(v.Recent.Orders) != 1 || !v.Recent.Orders[0].Unseen {
		t.Fatalf("recent = %+v", v.Recent)
	}
	if len(v.Queue.Items) != 1 || v.Queue.Items[0].Persona != "MG3" {
		t.Fatalf("queue = %+v", v.Queue)
	}
	if len(v.Hosts.Cards) != 1 || v.Hosts.Cards[0].ID != "card-c" {
		t.Fatalf("hosts = %+v", v.Hosts)
	}
	if v.Inquiries.Total != 2 || v.Inquiries.State != InqOK {
		t.Fatalf("inquiries = %+v", v.Inquiries)
	}
	if v.Inbox.Watch("SITE-B") != "WATCHING" || v.Inbox.Watch("SITE-C") != "" {
		t.Fatalf("inbox = %+v", v.Inbox)
	}
	if v.MOTD.Text != "THE TORCH STAYS" || v.MOTD.By != "root" {
		t.Fatalf("motd = %+v", v.MOTD)
	}
	if len(v.Closures.Items) != 1 || v.Closures.Items[0].Project != "card-a" {
		t.Fatalf("closures = %+v", v.Closures)
	}
	for _, d := range Domains {
		st := v.Status(v.Now, d)
		if st.Level != LevelFresh || st.Age != 0 {
			t.Fatalf("domain %s = %+v, want fresh", d, st)
		}
	}
}

// A slow source is late when it misses its own beat: a 60 s collector stays
// fresh between publishes and still goes stale when it stops.
func TestFreshnessFollowsTheDeclaredCadence(t *testing.T) {
	t.Parallel()
	clock := time.Unix(1_800_000_000, 0)
	s := NewStore(func() time.Time { return clock })
	s.Expect(DomainRecent, time.Minute)
	s.SetRecent(Recent{})
	for _, tc := range []struct {
		after time.Duration
		want  Level
	}{
		{59 * time.Second, LevelFresh},
		{179 * time.Second, LevelFresh},
		{180 * time.Second, LevelWarn},
		{360 * time.Second, LevelBad},
	} {
		now := clock.Add(tc.after)
		if got := s.View().Status(now, DomainRecent).Level; got != tc.want {
			t.Errorf("after %s: level = %v, want %v", tc.after, got, tc.want)
		}
	}
	// The floors still hold for a fast source, and a publish keeps the cadence.
	s.Expect(DomainGPU, 2*time.Second)
	s.SetGPU(GPUStats{})
	if got := s.View().Status(clock.Add(14*time.Second), DomainGPU).Level; got != LevelFresh {
		t.Errorf("fast source at 14s = %v", got)
	}
	if got := s.View().Status(clock.Add(15*time.Second), DomainGPU).Level; got != LevelWarn {
		t.Errorf("fast source at 15s = %v", got)
	}
	// An error still degrades at once, whatever the cadence.
	s.Fail(DomainRecent, errors.New("gone"))
	if got := s.View().Status(clock.Add(time.Second), DomainRecent).Level; got != LevelWarn {
		t.Errorf("failed slow source = %v", got)
	}
}

func TestFreshnessWarnBadThresholds(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	s := NewStore(func() time.Time { return clock })
	s.SetDesk(Desk{Hero: DeskRegime})

	clock = clock.Add(14 * time.Second)
	if got := s.View().Status(clock, DomainDesk); got.Level != LevelFresh {
		t.Fatalf("14s: %+v", got)
	}
	clock = clock.Add(2 * time.Second) // 16 s
	got := s.View().Status(clock, DomainDesk)
	if got.Level != LevelWarn || got.Age != 16*time.Second {
		t.Fatalf("16s: %+v", got)
	}
	clock = clock.Add(45 * time.Second) // 61 s
	if got := s.View().Status(clock, DomainDesk); got.Level != LevelBad {
		t.Fatalf("61s: %+v", got)
	}
}

func TestFailDegradesImmediately(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	s := NewStore(func() time.Time { return clock })
	s.SetField(Field{Hero: FieldIdle})
	s.Fail(DomainField, errors.New("socket died"))

	v := s.View()
	st := v.Status(v.Now, DomainField)
	if st.Level != LevelWarn || st.LastError != "socket died" {
		t.Fatalf("after fail: %+v", st)
	}
	// Age keeps growing from the last success even with errors.
	clock = clock.Add(61 * time.Second)
	if st := s.View().Status(clock, DomainField); st.Level != LevelBad {
		t.Fatalf("aged fail: %+v", st)
	}
}

// Zero-value (never published) must be distinguishable from valid-empty
// (published, zero items): BAD/Age==0 vs Fresh with empty slice.
func TestZeroValueVsValidEmpty(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	s := NewStore(func() time.Time { return clock })
	v := s.View()
	never := v.Status(v.Now, DomainRoster)
	if never.Level != LevelBad || never.Age != 0 {
		t.Fatalf("never published: %+v", never)
	}

	s.SetRoster(Roster{Sessions: nil})
	v = s.View()
	empty := v.Status(v.Now, DomainRoster)
	if empty.Level != LevelFresh || len(v.ROSTER.Sessions) != 0 {
		t.Fatalf("valid empty: %+v", empty)
	}
	if never == empty {
		t.Fatal("zero-value and valid-empty are indistinguishable")
	}
}

func TestSnapshotsAreImmutable(t *testing.T) {
	s := NewStore(nil)
	s.SetRoster(Roster{Sessions: []RosterSession{{Agent: "one"}}})
	v1 := s.View()
	s.SetRoster(Roster{Sessions: []RosterSession{{Agent: "two"}}})
	if v1.ROSTER.Sessions[0].Agent != "one" {
		t.Fatal("later publish mutated an earlier view")
	}
	if s.View().ROSTER.Sessions[0].Agent != "two" {
		t.Fatal("publish did not take")
	}
}

func TestSchemaJSONRoundTrip(t *testing.T) {
	snap := Snapshot{
		System:  SystemVitals{CPUPct: 1, Load1: 2, MemUsed: 3, MemTotal: 4, SwapUsed: 5, SwapTotal: 6, CPUTempC: 7},
		GPU:     GPUStats{Cards: []GPUCard{{ID: "card-a", TokPerSec: 47.6, HasModel: true}}},
		Command: CommandCore{Hero: CommandQueued, Persona: "p"},
		Desk:    Desk{Hero: DeskHealthDown, HealthDownS: 12},
		Field:   Field{Hero: FieldNeedsAttention, WebUI: "DOWN"},
	}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var back Snapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, snap) {
		t.Fatalf("round trip mismatch:\n%+v\n%+v", back, snap)
	}
}

func TestLegacyApplyMapsSystem(t *testing.T) {
	s := NewStore(nil)
	s.Apply("sys", 2*time.Second, []probe.Signal{
		{Name: probe.SignalLoad1, Value: 1.5},
		{Name: probe.SignalCPUPct, Value: 33},
		{Name: probe.SignalMemTotalBytes, Value: 1024},
	}, nil)
	v := s.View()
	if v.System.Load1 != 1.5 || v.System.CPUPct != 33 || v.System.MemTotal != 1024 {
		t.Fatalf("mapped = %+v", v.System)
	}
	s.Apply("sys", 2*time.Second, nil, errors.New("boom"))
	v2 := s.View()
	if st := v2.Status(v2.Now, DomainSystem); st.Level != LevelWarn {
		t.Fatalf("apply error did not degrade: %+v", st)
	}
}

type flakyProbe struct{ n int }

func (f *flakyProbe) ID() string              { return "flaky" }
func (f *flakyProbe) Interval() time.Duration { return 5 * time.Millisecond }

// Collect panics on its first call and succeeds afterwards: proves a
// panicking probe is contained and its domain recovers (D8).
func (f *flakyProbe) Collect(ctx context.Context) ([]probe.Signal, error) {
	f.n++
	if f.n == 1 {
		panic("boom")
	}
	return []probe.Signal{{Name: probe.SignalLoad1, Value: 0.25}}, nil
}

func TestRunProbeContainsPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewStore(nil)
	go RunProbe(ctx, &flakyProbe{}, s)

	deadline := time.After(2 * time.Second)
	for {
		v := s.View()
		if v.System.Load1 == 0.25 {
			if st := v.Status(v.Now, DomainSystem); st.Level != LevelFresh {
				t.Fatalf("domain still stale after recovery: %+v", st)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("probe never recovered after panic: %+v", s.View().System)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
