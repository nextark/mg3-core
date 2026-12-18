package main

import (
	"context"
	"math"
	"sync/atomic"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/adapt"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// mockConfig selects a demo variant for the operator's 3 m review.
type mockConfig struct {
	variant string        // healthy | stale | alert
	skew    *atomic.Int64 // clock skew in seconds (stale variant)
}

// startMock fills the store with plausible synthetic values for every
// schema domain and keeps them MOVING (DESIGN §0: the wall must feel
// alive). Clearly demo data: the footer labels the run MOCK and occupant
// strings carry a demo marker. Healthy/alert keep ticking with drifting
// values and rotating hero states; stale publishes once and ages.
func startMock(ctx context.Context, store *state.Store, cfg mockConfig) {
	tick := 0
	publishMock(store, cfg.variant, tick)
	if cfg.variant == "stale" {
		if cfg.skew != nil {
			cfg.skew.Store(90) // every domain reads 90 s old → BAD
		}
		return
	}
	go func() {
		t := time.NewTicker(1 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				tick++
				publishMock(store, cfg.variant, tick)
			}
		}
	}()
}

// drift is a smooth pseudo-wander in [-1,1] (sum of incommensurate sines —
// deterministic but never obviously periodic at a glance).
func drift(tick, seed float64) float64 {
	return (math.Sin(tick*0.13+seed) +
		0.6*math.Sin(tick*0.37+seed*1.7) +
		0.4*math.Sin(tick*0.71+seed*0.3)) / 2
}

func publishMock(store *state.Store, variant string, tick int) {
	const gib = 1024 * 1024 * 1024
	t := float64(tick)
	now := float64(time.Now().Unix())

	// Queue rows: three run (a persona on a card, worker's render job on the card-b
	// with its step of steps, a lease-less remote job placed by its entry), the
	// others wait, three of them in a hold the queue names (a render job no
	// executor slot waits for among them); the priority band reads P1..P5. The metrics
	// read counts the hour's reloads; in the alert variant host-b sits idle with
	// work past the queue's alarm (core/control/queue/PLAN.md R9).
	// The grace (operator 2026-12-15: "Count from when it is finished, while it
	// is running do the colored vibrating, after you do the fade away"): a running
	// row reads colored and vibrating; the card-a's job FINISHES partway through the
	// demo (it stops being reported running), so the wall carries its row forward
	// as a ghost that fades toward the glass over graceSpan from the finish it
	// observed, then leaves. The card-b and card-c rows keep running (colored and
	// vibrating) so the demo shows both states at once.
	runCardA := tick < 20 // the card-a job finishes at tick 20: it runs, then fades
	queue := state.QueueTable{Reloads1h: 4, Items: []state.QueueItem{
		{JobID: "run-card-a", Subject: "coder", NamedModel: "q6", Priority: 1, Running: runCardA, Card: "card-a",
			Persona: "MG3", StartedAt: now - 95, QueuedAt: now - 130},
		{JobID: "run-card-b", Persona: "worker", Subject: "site-c s3", Priority: 2, Running: true, Card: "card-b", StartedAt: now - 210,
			Render: true, RenderModel: "render-model", Step: int64(12 + tick%18), Steps: 30, HasSteps: true},
		{JobID: "run-card-c", Persona: "guard", Priority: 5, Running: true, Card: "card-c", StartedAt: now - 300, QueuedAt: now - 400},
		{Subject: "root", Capability: "chat", Priority: 1, QueuedAt: now - 240, StartsIn: 185},
		{Subject: "root", Capability: "batch", Priority: 1, QueuedAt: now - 180, Hold: "residency_deferred", StartsIn: 240},
		{Subject: "root", Capability: "research", Priority: 3, QueuedAt: now - 120},
		{Persona: "drift", Priority: 5, QueuedAt: now - 2000, Hold: "unreachable", HoldOn: "host-b"},
		{Subject: "coder", NamedModel: "model-c", Priority: 1, QueuedAt: now - 40, StartsIn: 60},
		{Persona: "worker", Priority: 3, QueuedAt: now - 15, Render: true, RenderModel: "render-model-2",
			Hold: "executor_absent"},
	}}
	// The waiting rows carry advisory start windows (INV-queue-16) so the
	// header's NEXT countdown has something true to count down. Running rows
	// carry their job id so the grace counts from the finish the wall observes
	// (operator 2026-12-15).
	if variant == "alert" {
		queue.IdleWithWork = []state.IdleWithWork{{Entry: "host-b", Since: now - 190, Persona: "drift",
			Priority: 5, Hold: "none"}}
		queue.Drain = &state.QueueDrain{SinceUnix: now - 40, UntilUnix: now + 620, Reason: "mgctl deploy", FreezeAll: true}
	}
	store.SetQueue(queue)

	// The gateway's facts per backend: a coder model on the card-a, worker's render
	// job on the card-b (its executor, its model and its it/s), one remote slot
	// reporting. The host-b row stays
	// unreported, so the pane's designed absence shows too.
	store.SetHosts(state.HostRoster{Cards: []state.HostCard{
		{ID: "card-a", Model: "model-a", Online: true, Holder: "coder", Priority: 1, Phase: "active",
			TokPerSec: 47.6 + 9*drift(t, 12), HasPace: true},
		{ID: "card-b", Model: "RENDER-MODEL", Holder: "WORKER", Priority: 2, Phase: "active",
			Render: true, TokPerSec: 1.8 + 0.2*drift(t, 13), HasPace: true, RateUnit: "it/s"},
		{ID: "card-c", Model: "model-c", Online: true, TokPerSec: 11.2, HasPace: true},
	}})

	store.SetSystem(state.SystemVitals{
		CPUPct:    26 + 16*drift(t, 1),
		Load1:     4.2 + 2.1*drift(t, 2),
		Load5:     5.1 + 1.2*drift(t, 3),
		Load15:    5.8 + 0.6*drift(t, 4),
		MemUsed:   uint64(float64(41*gib) + float64(2*gib)*drift(t, 5)),
		MemTotal:  64 * gib,
		SwapUsed:  uint64(float64(2*gib) + float64(gib/4)*drift(t, 6)),
		SwapTotal: 8 * gib,
		CPUTempC:  55 + 5*drift(t, 7),
	})

	utilCardA := 44 + 26*drift(t, 8)
	if utilCardA < 4 {
		utilCardA = 4
	}
	store.SetGPU(state.GPUStats{Cards: []state.GPUCard{
		{
			ID: "card-a", UUID: "GPU-mock-a", Name: "NVIDIA GeForce RTX card-a",
			UtilPct:   utilCardA,
			MemUsed:   uint64(float64(7.4*gib) + float64(1.2*gib)*drift(t, 9)),
			MemTotal:  32 * gib,
			TempC:     61 + 5*drift(t, 10),
			PowerW:    214 + 48*drift(t, 11),
			TokPerSec: 47.6 + 9*drift(t, 12),
			CallAvg:   44.1 + 3*drift(t, 13),
			CallsDone: 10, CallsWin: 10,
			Occupant: "LLAMA-SERVER",
			HasModel: true,
			Proc: []state.GPUProc{
				{Label: "model-demo", UsedMemMiB: 6120, Kind: "C"},
				{Label: "llama-server", UsedMemMiB: 940, Kind: "C"},
				{Label: "worker-worker", UsedMemMiB: 310, Kind: "G"},
				{Label: "roster-relay", UsedMemMiB: 84, Kind: "C"},
			},
		},
		{
			ID: "card-b", UUID: "GPU-mock-b", Name: "NVIDIA GeForce RTX card-b",
			UtilPct:  3 + 3*abs(drift(t, 14)),
			MemUsed:  uint64(float64(1.2*gib) + float64(gib/3)*abs(drift(t, 15))),
			MemTotal: 24 * gib,
			TempC:    47 + 3*drift(t, 16),
			PowerW:   96 + 14*drift(t, 17),
			Occupant: "worker \u00b7 demo",
			HasModel: false,
			Proc: []state.GPUProc{
				{Label: "model-demo-b", UsedMemMiB: 11800, Kind: "C"},
				{Label: "worker-worker", UsedMemMiB: 420, Kind: "G"},
				{Label: "webmon", UsedMemMiB: 60, Kind: "C"},
			},
		},
	}})

	// Hero states rotate on scripted episodes: one answering burst every
	// ~40 s (14 s answering, 6 s queued, 20 s listening) so the demo
	// stages natural FLOW windows without live personas. The "offline"
	// variant holds NO MODEL ACTIVE — the designed dark-hero state.
	var hero state.CommandHero
	switch phase := int(t) % 40; {
	case phase < 14:
		hero = state.CommandAnswering
	case phase < 20:
		hero = state.CommandQueued
	default:
		hero = state.CommandListening
	}
	online := true
	if variant == "offline" {
		hero, online = state.CommandOffline, false
	}
	store.SetCommand(state.CommandCore{
		Hero:          hero,
		Persona:       "coder.q5",
		Model:         "model-a",
		WaitingTurns:  int(3 + 2.5*abs(drift(t, 18))),
		PaceTokPerSec: 42 + 10*drift(t, 19),
		AvgJobS:       84 + 20*abs(drift(t, 20)),
		AvgJobKnown:   true,
		BackendOnline: online,
		Recent: []state.Generation{
			{JobID: "demo-3", Model: "model-a", Tokens: 312, TPS: 47.6 + 9*drift(t, 12), At: time.Now().Add(-9 * time.Second)},
			{JobID: "demo-2", Model: "model-a", Tokens: 1180, TPS: 44.2, At: time.Now().Add(-70 * time.Second)},
			{JobID: "demo-r1", Model: "render-model", Render: true, Card: "card-b", Executor: "worker",
				Steps: 30, Rate: 1.8, RateUnit: "it/s", At: time.Now().Add(-2 * time.Minute)},
			{JobID: "demo-1", Model: "model-c", Tokens: 96, TPS: 11.2, At: time.Now().Add(-4 * time.Minute)},
		},
	})

	// ROSTER states change over time (one session per ~8 s walks its state).
	walk := []state.SessionState{state.SessionWorking, state.SessionIdle, state.SessionBlocked}
	base := []state.RosterSession{
		{Key: "a", Agent: "CLAUDE", Workspace: "MG3", Session: "SHADOW WALL REWIRE", Focus: "FOCUSED"},
		{Key: "b", Agent: "CLAUDE", Workspace: "MG3", Session: "LEASE REVIEW"},
		{Key: "c", Agent: "OPENCODE", Workspace: "WORKER", Session: "SCENE PACK"},
		{Key: "d", Agent: "CLAUDE", Workspace: "DESK-OLD", Session: "PORT STATUS"},
		{Key: "e", Agent: "CLAUDE", Workspace: "Field", Session: "OCR COORDINATES"},
		{Key: "f", Agent: "OPENCODE", Workspace: "MUSIC", Session: "PROMPT BANK"},
	}
	status := []state.SessionState{state.SessionWorking, state.SessionWorking, state.SessionIdle,
		state.SessionWorking, state.SessionIdle, state.SessionDone}
	status[int(t/8)%len(status)] = walk[int(t/8)%len(walk)]
	for i := range base {
		base[i].State = status[i]
	}
	store.SetRoster(state.Roster{Sessions: base})

	phases := []string{"HARVEST", "ACCUMULATE", "DISTRIBUTE", "SPRING"}
	store.SetMarket(state.Market{
		Quotes: []state.MarketQuote{
			{Symbol: "BTC", Price: 59711.2, Change24h: 1.24, ChangeKnown: true},
		},
		Read: state.MarketRead{
			Known: true, AgeS: 1260, Dir: "down", P: 0.55, PKnown: true, HorizonH: 6,
			Targets: []float64{58900, 57800, 56650},
			Tiers: []state.MarketTier{
				{Label: "W", Dir: "down", Higher: true}, {Label: "D", Dir: "down", Higher: true},
				{Label: "4h", Dir: "down"}, {Label: "1h", Dir: "up"}, {Label: "15m", Dir: "up"},
			},
			Relation: "mixed",
		},
	})
	desk := state.Desk{
		Hero:          state.DeskRegime,
		MirrorAgeS:    1800 + t,
		RegimeKnown:   true,
		RegimePhase:   phases[int(t/21)%len(phases)],
		RollingHit:    0.7 + 0.1*drift(t, 21),
		LastEpisodeS:  7200 + t,
		PaperKnown:    true,
		PaperOpen:     1 + int(2*abs(drift(t, 22))),
		PaperAgeS:     300 + t,
		ResearchQueue: 3,
		DeepReads24h:  9,
		LastDeepReadS: 2940 + t,
	}
	if variant == "alert" {
		// the desk's page has not answered for twelve minutes (Desk's own "down" is ten).
		desk.Hero, desk.HealthDownS = state.DeskHealthDown, 720+t
	}
	store.SetDesk(desk)
	heroes := []state.FieldHero{state.FieldPhoneCaptureActive, state.FieldPhoneLabActive,
		state.FieldIdle}
	store.SetField(state.Field{
		Hero:    heroes[int(t/26)%len(heroes)],
		VM:      "ON",
		Capture: "ON",
		Tunnel:  "UP",
		WebUI:   "UP",
	})

	// RECENT // ORDERS & PAYMENTS: newest-first rows (demo refs).
	ord := func(i int, age float64, unseen bool) state.OrderRow {
		refs := [4]string{"SITE-A-AE20BF29296A378D", "SITE-A-51C0AA83B10D2E44",
			"SITE-A-8FD3B101C22AA931", "SITE-A-C0DE7712B9A03F56"}
		return state.OrderRow{Ref: refs[i%4], AgeS: age, Unseen: unseen}
	}
	store.SetRecent(state.Recent{
		Orders: []state.OrderRow{
			ord(0, 60+t*0.5, true),
			ord(1, 420+t, false),
			ord(2, 1900+t, false),
			ord(3, 5400+t, false),
		},
		Payments: []state.PaymentRow{
			{Amount: "25 USDT", Country: "US", AgeS: 720 + t, Unseen: true},
			{Amount: "10 USDT", Country: "DE", AgeS: 14000 + t, Unseen: false},
		},
		OpenOrders:   1,
		OldestOpenTS: now - 4000,
		OpenGroups:   2,
		FeedSummary:  "1 OPEN \u00b7 2 GROUPS",
	})

	// WORLD deck: web stats in the 19-views/24h class, drifting.
	mkSite := func(id, name string, seed float64, top string) state.WebSite {
		v24 := int64(19 + 8*drift(t, seed))
		if v24 < 1 {
			v24 = 1
		}
		return state.WebSite{
			ID: id, Name: name, OK: true,
			ViewsToday: v24 * 4 / 10,
			Views24h:   v24,
			Views7d:    v24 * 6,
			Views30d:   v24 * 24,
			Uniques24h: v24 * 3 / 4,
			Uniques7d:  v24 * 3,
			Uniques30d: v24 * 9,
			TopPath:    top, TopPathViews: v24 * 2,
		}
	}
	store.SetWeb(state.Web{
		Sites: []state.WebSite{
			mkSite("shop", "SITE-A", 32, "/media"),
			mkSite("site-b-tours", "SITE-TOURS", 9, "/tours"),
			{ID: "site-c", Name: "SITE-C", NoFeed: true},
			mkSite("site-d", "SITE-D", 31, "/gallery"),
			func() state.WebSite { d := mkSite("site-e", "SITE-E", 3, "/vote"); d.Shared = true; return d }(),
			mkSite("site-f", "SITE-F", 33, "/faith"),
		},
		Geo: state.WebGeo{OK: true, TopCountries: []state.WebCountry{
			{Country: "US", PageViews: 210}, {Country: "DE", PageViews: 88},
			{Country: "JP", PageViews: 54},
		}},
		Media: state.WebMedia{OK: true, Plays24h: 34, PlaysAllTime: 1820,
			DownloadsAllTime: 415, TopRelease: "NIGHT RELEASE", TopReleasePlays: 210},
		Payments: state.WebPayments{OK: true, Count: 12, UsdtValue: 418.5, Methods: 2,
			Last: state.WebPaymentLine{Amount: "25 USDT", Country: "US", When: "2H AGO", AgeS: 7200}},
	})

	// INBOXES // OPERATIONS: site-b-tours booking inquiries + mail watcher
	// lanes (demo). Counts and freshness only — mailbox content stays
	// private. The stale/offline variants demonstrate the lane's honest
	// states (stale timestamp / explicit unavailable, never zero-as-data).
	inqState := state.InqOK
	inqGen := time.Now()
	switch variant {
	case "stale":
		inqState = state.InqStale
		inqGen = time.Now().Add(-30 * time.Minute)
	case "offline":
		// The producer's explicit pre-landing state: unavailable feed,
		// no counts (never zero-as-data).
		inqState = state.InqUnavailable
	}
	store.SetInquiries(state.Inquiries{
		State: inqState, Total: 12, Received: 3, InProgress: 2, Completed: 7,
		Complete: true, GeneratedAt: inqGen,
	})
	siteb, sitec := "WATCHING", "WATCHING"
	if variant == "offline" {
		siteb, sitec = "FAILED", "OFFLINE"
	}
	store.SetInbox(state.InboxWatchers{Lanes: []state.InboxWatch{
		{Name: "SITE-B", Display: siteb}, {Name: "SITE-C", Display: sitec},
	}})

	events := mockEvents(tick)
	if variant == "alert" {
		// The standing row adapt.EventTracker holds for a Desk that does not answer.
		// And the one it holds for an entry idle with work past the alarm.
		standing := append([]state.Event{{Key: "desk:standing", Severity: state.SeverityBad,
			At: time.Now().Add(-time.Duration(desk.HealthDownS) * time.Second), Text: "Desk DOWN",
			Count: 1}}, adapt.StandingIdle(queue)...)
		events.Items = append(standing, events.Items...)
	}
	store.SetEvents(events)
	watch := state.Watch{}
	if variant == "alert" {
		watch.Open = 1
	}
	store.SetWatch(watch)
	// Root's MOTD: the mock publishes one so the demo home shows the band as
	// the operator's Root would leave it (the Drift drift is the fallback).
	store.SetMOTD(state.MOTD{Text: "THE TORCH STAYS", By: "root"})
	// The garland's log: the mock publishes closures so the demo home shows
	// the lights as the real board would leave them.
	store.SetClosures([]state.Closure{
		{Subject: "MODEL-A-35B-512K", Project: "card-a", At: time.Now()},
		{Subject: "MODEL-B", Project: "card-b", At: time.Now().Add(-time.Minute)},
		{Subject: "council", Project: "", At: time.Now().Add(-2 * time.Minute)},
	})

	// Incident/alert timeline: an arrival now and then with scan-sweep
	// event motion (DESIGN §0 event motion), clearing back to rest.
	inWindow := func(from, to float64) bool { return t >= from && t < to }
	switch {
	case variant == "alert":
		store.SetIncidents([]state.Incident{
			{Severity: state.SeverityBad, Headline: "desk down", AgeS: 840},
			{Severity: state.SeverityWarn, Headline: "phone phone-a battery hot", AgeS: 960},
			{Severity: state.SeverityInfo, Headline: "qdrant reindex completed", AgeS: 1420},
		})
		store.SetAlerts(state.Alerts{
			Items: []state.Alert{
				{
					// Guard's tripwire heads the band (adapt.FromSentinel's row).
					Severity: state.SeverityBad,
					Headline: "WATCH DECOY USE",
					Evidence: []string{"host-c \u00b7 3m \u00b7 FIRE|decoy D-2026-1001|client="},
				},
				{
					Severity: state.SeverityBad,
					Headline: "Desk DOWN",
					Evidence: []string{
						"hunt feed: last data job 14m ago",
						"autopilot: held, live gate closed",
						"phone phone-a: capture watchdog restart host-b",
						"backup: sync delayed 9m",
					},
				},
				{
					Severity: state.SeverityWarn,
					Headline: "ORDER INBOX STALE",
					Evidence: []string{
						"site-a feed: last group 22m ago",
						"siteb watcher: retrying",
					},
				},
			},
			Anomalies: 4,
		})
	case inWindow(6, 16): // WARN event
		store.SetIncidents([]state.Incident{
			{Severity: state.SeverityWarn, Headline: "order inbox stale", AgeS: t - 6},
			{Severity: state.SeverityInfo, Headline: "qdrant reindex completed", AgeS: 1420},
		})
		store.SetAlerts(state.Alerts{
			Items: []state.Alert{{
				Severity: state.SeverityWarn,
				Headline: "ORDER INBOX STALE",
				Evidence: []string{
					"site-a feed: last group 22m ago",
					"siteb watcher: retrying",
					"payments: 2 groups pending",
				},
			}},
			Anomalies: 1,
		})
	case inWindow(30, 40): // BAD event
		store.SetIncidents([]state.Incident{
			{Severity: state.SeverityBad, Headline: "desk down", AgeS: t - 30},
			{Severity: state.SeverityInfo, Headline: "qdrant reindex completed", AgeS: 1420},
		})
		store.SetAlerts(state.Alerts{
			Items: []state.Alert{{
				Severity: state.SeverityBad,
				Headline: "Desk DOWN",
				Evidence: []string{
					"hunt feed: last data job 14m ago",
					"autopilot: held, live gate closed",
					"phone phone-a: capture watchdog restart host-b",
				},
			}},
			Anomalies: 2,
		})
	default:
		store.SetIncidents([]state.Incident{
			{Severity: state.SeverityInfo, Headline: "qdrant reindex completed", AgeS: 1420},
		})
		store.SetAlerts(state.Alerts{})
	}
}

// mockEvents is a demo stream with a new head row every ~7 s.
func mockEvents(tick int) state.Events {
	now := time.Now()
	heads := []state.Event{
		{Key: "job", Text: "JOB coder \u00b7 model-a", Count: 4},
		{Key: "order", Severity: state.SeverityNotable, Text: "NEW ORDER SITE-A-AE20BF29296A378D", Count: 1},
		{Key: "s", Text: "FINISHED MG3 \u00b7 SHADOW WALL REWIRE", Count: 1},
		{Key: "h", Text: "card-b HELD BY WORKER P1", Count: 1},
		{Key: "m", Text: "Desk REGIME HARVEST", Count: 1},
	}
	rest := []state.Event{
		// A finished render generation (core/control/queue/PLAN.md C.6, adapt.generationLine).
		{Key: "gr", Text: "card-b \u00b7 WORKER \u00b7 RENDER-MODEL \u00b7 30\u00a0STEPS \u00b7 1.8\u00a0IT/S", Count: 1},
		{Key: "g3", Text: "MODEL-A-Q5 \u00b7 312\u00a0TOK \u00b7 48\u00a0T/S", Count: 1},
		{Key: "p", Severity: state.SeverityNotable, Text: "PAYMENT 25 USDT \u00b7 US", Count: 1},
		{Key: "g2", Text: "MODEL-A-Q5 \u00b7 1180\u00a0TOK \u00b7 44\u00a0T/S", Count: 1},
		{Key: "a", Severity: state.SeverityWarn, Text: "FAIL mg3-council-autonomous-digest", Count: 1},
		{Key: "l", Text: "card-a LOADED model-a", Count: 1},
		{Key: "c", Text: "CLEARED FAIL mg3-index-recovery", Count: 1},
		{Key: "w", Text: "WALL STARTED", Count: 1},
	}
	head := heads[(tick/7)%len(heads)]
	head.At = now.Add(-time.Duration(tick%7) * time.Second)
	items := []state.Event{head}
	for i, e := range rest {
		e.At = now.Add(-time.Duration(4+i*i*7) * time.Minute)
		items = append(items, e)
	}
	return state.Events{Items: items, Seq: uint64(tick/7) + 1}
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
