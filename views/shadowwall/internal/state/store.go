package state

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe"
)

// Store is the copy-on-publish snapshot store. Writers (probe goroutines,
// mock feeders) take the mutex and swap in a fresh immutable Snapshot;
// readers pull a View per frame with zero allocations — the steady-state
// per-frame budget (PLAN.md) includes this read.
type Store struct {
	now  func() time.Time
	mu   sync.Mutex
	snap atomic.Pointer[Snapshot]
}

// NewStore returns an empty store. now is injectable for tests; nil means
// time.Now (monotonic-stamped, so freshness ages never jump backwards).
func NewStore(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	s := &Store{now: now}
	s.snap.Store(&Snapshot{})
	return s
}

// View is one frame's read: the immutable snapshot plus the instant to
// resolve freshness against. Everything is read-only to the caller.
type View struct {
	*Snapshot
	Now time.Time
}

// View returns the current snapshot for drawing. Allocation-free.
func (s *Store) View() View {
	return View{Snapshot: s.snap.Load(), Now: s.now()}
}

// clone returns a mutable copy of the current snapshot for publishing.
// Slices are copied so published snapshots never share backing arrays
// with later edits.
func (s *Store) clone() *Snapshot {
	cur := s.snap.Load()
	c := *cur // shallow: plain structs + slices below
	c.GPU.Cards = append([]GPUCard(nil), cur.GPU.Cards...)
	for i := range c.GPU.Cards {
		c.GPU.Cards[i].Proc = append([]GPUProc(nil), cur.GPU.Cards[i].Proc...)
	}
	c.ROSTER.Sessions = append([]RosterSession(nil), cur.ROSTER.Sessions...)
	c.Incidents = append([]Incident(nil), cur.Incidents...)
	c.Web.Sites = append([]WebSite(nil), cur.Web.Sites...)
	c.Recent.Orders = append([]OrderRow(nil), cur.Recent.Orders...)
	c.Recent.Payments = append([]PaymentRow(nil), cur.Recent.Payments...)
	c.Queue.Items = append([]QueueItem(nil), cur.Queue.Items...)
	c.Hosts.Cards = append([]HostCard(nil), cur.Hosts.Cards...)
	c.Inbox.Lanes = append([]InboxWatch(nil), cur.Inbox.Lanes...)
	c.Web.Geo.TopCountries = append([]WebCountry(nil), cur.Web.Geo.TopCountries...)
	items := append([]Alert(nil), cur.Alerts.Items...)
	for i := range items {
		items[i].Evidence = append([]string(nil), items[i].Evidence...)
	}
	c.Alerts.Items = items
	return &c
}

func (s *Store) publish(mutate func(*Snapshot), d Domain) {
	s.mu.Lock()
	c := s.clone()
	mutate(c)
	f := c.Fresh.For(d)
	f.LastOK = s.now()
	f.LastError = ""
	setFresh(&c.Fresh, d, f)
	s.snap.Store(c)
	s.mu.Unlock()
}

func setFresh(f *Freshness, d Domain, v DomainFreshness) {
	switch d {
	case DomainSystem:
		f.System = v
	case DomainGPU:
		f.GPU = v
	case DomainCommand:
		f.Command = v
	case DomainRoster:
		f.ROSTER = v
	case DomainDesk:
		f.Desk = v
	case DomainMarket:
		f.Market = v
	case DomainField:
		f.Field = v
	case DomainIncidents:
		f.Incidents = v
	case DomainAlerts:
		f.Alerts = v
	case DomainWeb:
		f.Web = v
	case DomainRecent:
		f.Recent = v
	case DomainHosts:
		f.Hosts = v
	case DomainQueue:
		f.Queue = v
	case DomainInquiries:
		f.Inquiries = v
	case DomainInbox:
		f.Inbox = v
	case DomainEvents:
		f.Events = v
	case DomainWatch:
		f.Watch = v
	case DomainMOTD:
		f.MOTD = v
	case DomainClosures:
		f.Closures = v
	}
}

// ---- typed publish API (the probe lane's contract) ----

// SetSystem publishes domain "system".
func (s *Store) SetSystem(v SystemVitals) {
	s.publish(func(c *Snapshot) { c.System = v }, DomainSystem)
}

// SetGPU publishes domain "gpu".
func (s *Store) SetGPU(v GPUStats) {
	s.publish(func(c *Snapshot) { c.GPU = v }, DomainGPU)
}

// SetCommand publishes domain "command".
func (s *Store) SetCommand(v CommandCore) {
	s.publish(func(c *Snapshot) { c.Command = v }, DomainCommand)
}

// SetRoster publishes domain "roster".
func (s *Store) SetRoster(v Roster) {
	s.publish(func(c *Snapshot) { c.ROSTER = v }, DomainRoster)
}

// SetDesk publishes domain "desk".
func (s *Store) SetDesk(v Desk) {
	s.publish(func(c *Snapshot) { c.Desk = v }, DomainDesk)
}

// SetMarket publishes domain "market".
func (s *Store) SetMarket(v Market) {
	s.publish(func(c *Snapshot) { c.Market = v }, DomainMarket)
}

// SetField publishes domain "field".
func (s *Store) SetField(v Field) {
	s.publish(func(c *Snapshot) { c.Field = v }, DomainField)
}

// SetIncidents publishes domain "incidents".
func (s *Store) SetIncidents(v []Incident) {
	s.publish(func(c *Snapshot) { c.Incidents = v }, DomainIncidents)
}

// SetWatch publishes domain "watch" (the sentinel read).
func (s *Store) SetWatch(v Watch) {
	s.publish(func(c *Snapshot) { c.Watch = v }, DomainWatch)
}

// SetMOTD publishes domain "motd": Root's message of the day.
func (s *Store) SetMOTD(v MOTD) {
	s.publish(func(c *Snapshot) { c.MOTD = v }, DomainMOTD)
}

// SetClosures publishes domain "closures": the newest real closures, newest
// first (the garland's log). Computed once per refresh by the events tracker.
func (s *Store) SetClosures(items []Closure) {
	s.publish(func(c *Snapshot) { c.Closures = Closures{Items: items} }, DomainClosures)
}

// SetAlerts publishes domain "alerts".
func (s *Store) SetAlerts(v Alerts) {
	s.publish(func(c *Snapshot) { c.Alerts = v }, DomainAlerts)
}

// SetQueue publishes the queue table rows (round 9), the hour's reloads, the
// entries idle with work, the standing deploy drain (nil = none) and the
// standing card lock's word ("" = none).
func (s *Store) SetQueue(v QueueTable) {
	s.publish(func(c *Snapshot) {
		c.Queue.Items = append([]QueueItem(nil), v.Items...)
		c.Queue.Reloads1h = v.Reloads1h
		c.Queue.IdleWithWork = append([]IdleWithWork(nil), v.IdleWithWork...)
		c.Queue.Drain = v.Drain
		c.Queue.LockWord = v.LockWord
	}, DomainQueue)
}

// SetHosts publishes the four backend host cards (round 9).
func (s *Store) SetHosts(v HostRoster) {
	s.publish(func(c *Snapshot) {
		c.Hosts.Cards = append([]HostCard(nil), v.Cards...)
	}, DomainHosts)
}

// SetRecent publishes domain "recent" (RECENT // ORDERS & PAYMENTS).
func (s *Store) SetRecent(v Recent) {
	s.publish(func(c *Snapshot) { c.Recent = v }, DomainRecent)
}

// SetWeb publishes domain "web" (the WORLD deck).
func (s *Store) SetWeb(v Web) {
	s.publish(func(c *Snapshot) { c.Web = v }, DomainWeb)
}

// SetInquiries publishes domain "inquiries" (the site-b-tours inquiry lane).
func (s *Store) SetInquiries(v Inquiries) {
	s.publish(func(c *Snapshot) { c.Inquiries = v }, DomainInquiries)
}

// SetInbox publishes the mail-relay watcher lanes (domain "inbox").
func (s *Store) SetInbox(v InboxWatchers) {
	s.publish(func(c *Snapshot) {
		c.Inbox.Lanes = append([]InboxWatch(nil), v.Lanes...)
	}, DomainInbox)
}

// SetEvents publishes the event feed's list (domain "events").
func (s *Store) SetEvents(v Events) {
	s.publish(func(c *Snapshot) { c.Events = v }, DomainEvents)
}

// Expect declares a domain's publish cadence, so its staleness is judged against
// its own beat (DomainFreshness.Status).
func (s *Store) Expect(d Domain, every time.Duration) {
	s.mu.Lock()
	c := s.clone()
	f := c.Fresh.For(d)
	f.Every = every
	setFresh(&c.Fresh, d, f)
	s.snap.Store(c)
	s.mu.Unlock()
}

// Fail records a collection failure for a domain without refreshing it:
// the domain degrades to WARN at once and BAD as its age passes 60 s
// (D8: a failing probe dims its pane and never crashes the wall).
func (s *Store) Fail(d Domain, err error) {
	s.mu.Lock()
	c := s.clone()
	f := c.Fresh.For(d)
	if err != nil {
		f.LastError = err.Error()
	} else {
		f.LastError = "publish failed"
	}
	setFresh(&c.Fresh, d, f)
	s.snap.Store(c)
	s.mu.Unlock()
}

// ---- legacy generic path (frozen probe.Signal interface) ----

// Apply publishes one run of the generic Signal probe into domain
// "system". Kept for the frozen probe.Probe/Signal contract; new
// collectors publish through the typed setters above.
func (s *Store) Apply(srcID string, interval time.Duration, sigs []probe.Signal, err error) {
	_ = srcID
	_ = interval
	if err != nil {
		s.Fail(DomainSystem, err)
		return
	}
	v := s.snap.Load().System
	for _, sig := range sigs {
		switch sig.Name {
		case probe.SignalLoad1:
			v.Load1 = sig.Value
		case probe.SignalLoad5:
			v.Load5 = sig.Value
		case probe.SignalLoad15:
			v.Load15 = sig.Value
		case probe.SignalMemTotalBytes:
			v.MemTotal = uint64(sig.Value)
		case probe.SignalMemUsedBytes:
			v.MemUsed = uint64(sig.Value)
		case probe.SignalCPUPct:
			v.CPUPct = sig.Value
		}
	}
	s.SetSystem(v)
}

// RunProbe drives one probe on its interval until ctx is done, publishing
// every run into the store. A panicking probe is contained: the domain
// goes stale and the loop keeps running (D8).
func RunProbe(ctx context.Context, p probe.Probe, s *Store) {
	interval := p.Interval()
	if interval <= 0 {
		interval = 2 * time.Second
	}
	for {
		collectOne(ctx, p, s, interval)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func collectOne(ctx context.Context, p probe.Probe, s *Store, interval time.Duration) {
	var (
		sigs []probe.Signal
		err  error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				sigs = nil
				err = fmt.Errorf("probe %s panicked: %v", p.ID(), r)
			}
		}()
		sigs, err = p.Collect(ctx)
	}()
	s.Apply(p.ID(), interval, sigs, err)
}
