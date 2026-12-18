package main

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/adapt"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/deskmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fieldmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fulfillmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gpumon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/inquiriesmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/journalmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/marketmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/motdmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/rostermon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/sentinelmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/siteinboxmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/webmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Live wiring (PLAN.md data flow): one independent collector loop per
// domain, each on its own interval → adapt mapper → store.SetX. A failed
// fetch marks that domain stale (store.Fail) and nothing else; a panicking
// collector is contained the same way; the wall never dies for a source.

// fetcher is one domain's publish step: collect + adapt + store.SetX.
type fetcher func(ctx context.Context) error

// collectTask is one domain's live loop.
type collectTask struct {
	name     string
	domain   state.Domain
	also     []state.Domain // other domains one fetch publishes
	interval time.Duration
	fetch    fetcher
}

// fetchOnce runs one publish step: an error or a contained panic marks the
// domain stale and comes back to the caller (D8).
func fetchOnce(ctx context.Context, store *state.Store, t collectTask) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panicked: %v", t.name, r)
		}
		if err != nil {
			store.Fail(t.domain, err)
			for _, d := range t.also {
				store.Fail(d, err)
			}
		}
	}()
	return t.fetch(ctx)
}

// failLog journals a collector's health transitions: a new failure text and
// the recovery, never one line per tick. Without it a dead source leaves its
// only evidence on the screen.
type failLog struct {
	name string
	last string
	logf func(format string, args ...any)
}

func (l *failLog) observe(err error) {
	switch {
	case err == nil && l.last != "":
		l.logf("collector %s: recovered", l.name)
		l.last = ""
	case err != nil && err.Error() != l.last:
		l.last = err.Error()
		l.logf("collector %s: %s", l.name, l.last)
	}
}

// runCollector drives t until ctx ends: one fetch immediately, then one
// per tick. Errors and panics mark the domain stale, reach the journal once
// per transition, and keep the loop alive (D8). Returns when ctx is done.
func runCollector(ctx context.Context, store *state.Store, t collectTask) {
	health := failLog{name: t.name, logf: log.Printf}
	health.observe(fetchOnce(ctx, store, t))
	tick := time.NewTicker(t.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			health.observe(fetchOnce(ctx, store, t))
		}
	}
}

// startCollectors launches every live task as its own goroutine and
// returns a WaitGroup that drains when ctx is cancelled (clean shutdown
// with the render teardown).
func startCollectors(ctx context.Context, store *state.Store, tasks []collectTask) *sync.WaitGroup {
	var wg sync.WaitGroup
	for _, t := range tasks {
		store.Expect(t.domain, t.interval)
		for _, d := range t.also {
			store.Expect(d, t.interval)
		}
		wg.Add(1)
		go func(t collectTask) {
			defer wg.Done()
			runCollector(ctx, store, t)
		}(t)
	}
	return &wg
}

// liveTasks builds the production task set.
// seenPath is the NEW-badge persistence file (service-writable dir).
var seenPath = "/var/lib/mg3/shadowwall/seen.json"

func liveTasks(store *state.Store, seen *SeenStore) []collectTask {
	sys := probe.NewSysInfo()
	gpu := gpumon.New()
	roster := rostermon.NewReader()
	gw := gwmon.New()
	desk := deskmon.New()
	market := marketmon.New()
	field := fieldmon.New()
	journal := journalmon.New()
	fulfill := fulfillmon.New()
	web := webmon.New()
	inq := inquiriesmon.New()
	inbox := siteinboxmon.New()
	motd := motdmon.NewReader()
	sentinel := sentinelmon.New()
	var lastWatch sentinelmon.Snapshot
	cls := gpumon.NewClassifier()
	alerts := newAlertMerger(store)
	recent := newRecentTracker(seen)
	tracker := adapt.NewEventTracker(time.Now())

	return []collectTask{
		{
			name: "sysinfo", domain: state.DomainSystem, interval: time.Second,
			fetch: func(ctx context.Context) error {
				sigs, err := sys.Collect(ctx)
				if err != nil {
					return err
				}
				v := adapt.FromSysinfo(sigs)
				if t, label, ok := readCPUTemp("/sys/class/hwmon"); ok {
					v.CPUTempC, v.CPUTempName = t, label
				} else if t, label, ok := readCPUTemp("/sys/class/thermal"); ok {
					v.CPUTempC, v.CPUTempName = t, label
				}
				store.SetSystem(v)
				return nil
			},
		},
		{
			name: "gpumon", domain: state.DomainGPU, interval: 2 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := gpu.Fetch(ctx)
				if err != nil {
					return err
				}
				stats := adapt.FromGPUMon(*snap)
				overrideOccupants(&stats, snap, cls) // wire-layer label upgrade
				attachPace(&stats, store.View().Hosts)
				store.SetGPU(stats)
				return nil
			},
		},
		{
			name: "rostermon", domain: state.DomainRoster, interval: rostermon.PublishEvery,
			fetch: func(ctx context.Context) error {
				snap, err := roster.Fetch(ctx)
				if err != nil {
					return err
				}
				store.SetRoster(adapt.FromRoster(*snap))
				return nil
			},
		},
		{
			// One sample of the gateway's read routes serves three domains.
			// The queue pane is the operator's live view of dispatch; the read
			// is four local GETs (~0.5 ms), so it samples at 1 s, not 2 s.
			name: "gwmon", domain: state.DomainCommand, interval: time.Second,
			also: []state.Domain{state.DomainQueue, state.DomainHosts},
			fetch: func(ctx context.Context) error {
				snap, err := gw.Fetch(ctx)
				if err != nil {
					return err
				}
				cards := store.View().GPU.Cards
				store.SetCommand(adapt.FromGW(*snap))
				store.SetQueue(adapt.FromQueue(*snap, cards))
				store.SetHosts(adapt.FromBackends(*snap, cards))
				return nil
			},
		},
		{
			// Desk's own desk-watch asks its page each minute; a faster read would see nothing new.
			name: "deskmon", domain: state.DomainDesk, interval: time.Minute,
			fetch: func(ctx context.Context) error {
				snap, err := desk.Fetch(ctx)
				if err != nil {
					return err
				}
				store.SetDesk(adapt.FromDesk(*snap))
				return nil
			},
		},
		{
			// The prices and Desk's read for the Desk pane (2026-11-24): a price
			// is worth reading every few seconds; the read changes every half hour.
			name: "marketmon", domain: state.DomainMarket, interval: 5 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := market.Fetch(ctx)
				if err != nil {
					return err
				}
				store.SetMarket(adapt.FromMarket(*snap))
				return nil
			},
		},
		{
			name: "fieldmon", domain: state.DomainField, interval: 5 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := field.Fetch(ctx)
				if err != nil {
					return err
				}
				store.SetField(adapt.FromField(*snap))
				return nil
			},
		},
		{
			name: "journalmon", domain: state.DomainIncidents, interval: 30 * time.Second,
			fetch: func(ctx context.Context) error {
				// A partial sample still publishes (one command failing must
				// not hide what the other read); the error still marks stale.
				snap, err := journal.Fetch(ctx)
				if snap == nil {
					return err
				}
				incidents, ja := adapt.FromJournal(*snap)
				store.SetIncidents(incidents)
				alerts.setJournal(ja.Items) // merged publish covers domain "alerts"
				return err
			},
		},
		{
			name: "fulfillmon", domain: state.DomainAlerts, interval: 60 * time.Second,
			also: []state.Domain{state.DomainRecent},
			fetch: func(ctx context.Context) error {
				snap, err := fulfill.Fetch(ctx)
				if err != nil {
					return err
				}
				alerts.setFulfill(adapt.FromFulfill(snap))
				store.SetRecent(recent.ObserveFulfill(snap, time.Now()))
				return nil
			},
		},
		{
			// 60 s: ten external GETs over the pinned LAN route.
			name: "webmon", domain: state.DomainWeb, interval: 60 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := web.Fetch(ctx)
				if err != nil {
					return err
				}
				store.SetWeb(mapWeb(snap))
				store.SetRecent(recent.ObserveWeb(*snap, time.Now()))
				return nil
			},
		},
		{
			// 60 s: one local file read (the site-b-tours inquiries report).
			// The lane's explicit state (ok/stale/unavailable/offline/
			// feed_error) rides the snapshot even on a failed read, so the
			// wall renders the true condition instead of zeros — the error
			// still marks the domain stale (D8) and the alert lane carries
			// the honesty headline.
			name: "inquiriesmon", domain: state.DomainInquiries, interval: 60 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := inq.Fetch(ctx)
				store.SetInquiries(adapt.FromInquiries(snap))
				alerts.setInquiries(adapt.InquiriesAlerts(snap))
				return err
			},
		},
		{
			// 30 s, journalmon's cadence: Guard's tripwire incidents from the
			// sentinel (a tripwire is told to her room the moment it fires;
			// the wall is where it stands). A failed read keeps the rows it
			// last saw, adds the WATCH NOT CHECKED row and marks the domain
			// stale (D8): never a quiet band over an unread source.
			name: "sentinelmon", domain: state.DomainWatch, interval: 30 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := sentinel.Fetch(ctx)
				if err != nil {
					lastWatch.At = time.Now()
					_, rows := adapt.FromSentinel(lastWatch)
					alerts.setWatch(append(rows, adapt.SentinelNotChecked(err)))
					return err
				}
				lastWatch = *snap
				watch, rows := adapt.FromSentinel(*snap)
				store.SetWatch(watch)
				alerts.setWatch(rows)
				return nil
			},
		},
		{
			// Root's message of the day (operator 2026-12-11: "let root put
			// MOTD every day as she chooses"). Root writes one line to the
			// handoff file as her account; the wall reads it once a minute —
			// a daily choice needs no faster read. An absent file is not an
			// error (no MOTD today: the band falls back to the Drift drift).
			name: "motdmon", domain: state.DomainMOTD, interval: motdmon.ReadEvery,
			fetch: func(ctx context.Context) error {
				snap, err := motd.Fetch()
				if err != nil {
					return err
				}
				store.SetMOTD(state.MOTD{Text: snap.Text, By: snap.By})
				return nil
			},
		},
		{
			// The feed: what changed across the other domains' snapshots. It
			// folds the store's view in memory (no external read), so it keeps
			// pace with the fastest probe at 1 s.
			name: "events", domain: state.DomainEvents, interval: time.Second,
			also: []state.Domain{state.DomainClosures},
			fetch: func(context.Context) error {
				store.SetEvents(tracker.Observe(store.View()))
				store.SetClosures(tracker.Closures())
				return nil
			},
		},
		{
			// 60 s: the shared-website mail-relay watcher state (SITE-B and
			// SITE-C lanes) — availability only, mailbox content stays
			// private.
			name: "siteinboxmon", domain: state.DomainInbox, interval: 60 * time.Second,
			fetch: func(ctx context.Context) error {
				snap, err := inbox.Fetch(ctx)
				if err != nil {
					return err
				}
				store.SetInbox(adapt.FromSiteInbox(*snap))
				return nil
			},
		},
	}
}

// attachPace gives each card the measured rate of what it has loaded now.
func attachPace(stats *state.GPUStats, hosts state.HostRoster) {
	for i := range stats.Cards {
		for _, h := range hosts.Cards {
			if h.ID == stats.Cards[i].ID && h.HasPace {
				stats.Cards[i].TokPerSec, stats.Cards[i].HasModel = h.TokPerSec, true
			}
		}
	}
}

// alertMerger merges the alert sources into ONE state.Alerts — the wire
// layer's job per the adapter lane: Guard's tripwire incidents + journal
// items + fulfillment items + inquiry-feed items, worst-first (a tripwire
// heads its severity), Anomalies recomputed as the total item count.
type alertMerger struct {
	mu      sync.Mutex
	store   *state.Store
	watch   []state.Alert
	journal []state.Alert
	fulfill []state.Alert
	inq     []state.Alert
}

func (m *alertMerger) setWatch(items []state.Alert) {
	m.mu.Lock()
	m.watch = items
	m.publishLocked()
	m.mu.Unlock()
}

func newAlertMerger(store *state.Store) *alertMerger {
	return &alertMerger{store: store}
}

func (m *alertMerger) setJournal(items []state.Alert) {
	m.mu.Lock()
	m.journal = items
	m.publishLocked()
	m.mu.Unlock()
}

func (m *alertMerger) setFulfill(items []state.Alert) {
	m.mu.Lock()
	m.fulfill = items
	m.publishLocked()
	m.mu.Unlock()
}

func (m *alertMerger) setInquiries(items []state.Alert) {
	m.mu.Lock()
	m.inq = items
	m.publishLocked()
	m.mu.Unlock()
}

func (m *alertMerger) publishLocked() {
	m.store.SetAlerts(m.mergedLocked())
}

func (m *alertMerger) mergedLocked() state.Alerts {
	items := make([]state.Alert, 0, len(m.watch)+len(m.journal)+len(m.fulfill)+len(m.inq))
	items = append(items, m.watch...)
	items = append(items, m.journal...)
	items = append(items, m.fulfill...)
	items = append(items, m.inq...)
	// Worst-first (the band headlines items[0]); stable within severity.
	sort.SliceStable(items, func(a, b int) bool {
		return sevRank(items[a].Severity) < sevRank(items[b].Severity)
	})
	return state.Alerts{Items: items, Anomalies: len(items)}
}

func sevRank(s state.Severity) int {
	switch s {
	case state.SeverityBad:
		return 0
	case state.SeverityWarn:
		return 1
	}
	return 2
}

// overrideOccupants upgrades FromGPUMon's heaviest-process name with the
// classifier's display label (model/worker/service, never a raw PID).
// I/O is fine here: this is the wire layer, off the render path. The
// mapper's label is kept when the classifier cannot resolve anything
// meaningful.
func overrideOccupants(stats *state.GPUStats, snap *gpumon.Snapshot, cls *gpumon.Classifier) {
	for i := range snap.GPUs {
		if i >= len(stats.Cards) {
			return
		}
		g := snap.GPUs[i]
		if !g.ProcessesKnown || len(g.Processes) == 0 {
			continue
		}
		// Heaviest first per the collector contract, but the mapper's
		// selection scans by used memory — mirror that exactly.
		best := -1
		bestMem := int64(-1)
		for j, p := range g.Processes {
			mem := int64(-1)
			if p.UsedMemMiB != nil && *p.UsedMemMiB > 0 {
				mem = *p.UsedMemMiB
			}
			if mem > bestMem {
				best, bestMem = j, mem
			}
		}
		if best < 0 {
			continue
		}
		if label := cls.Label(g.Processes[best].PID); label != "" && label != "UNKNOWN" {
			stats.Cards[i].Occupant = label
		}
	}
}
