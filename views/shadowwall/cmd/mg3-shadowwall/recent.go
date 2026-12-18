package main

import (
	"strconv"
	"sync"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fulfillmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/webmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// recentTracker accrues the RECENT // ORDERS & PAYMENTS list. The live
// order feed exposes only next_order_ref (wall_status.json has no
// per-order rows — verified against the live file 2026-10-29): each new
// ref value is a real new order and the wall observes rows as refs
// rotate. Payment rows come from webmon's real lines. Nothing is
// fabricated: absent rows show as absent.
type recentTracker struct {
	mu        sync.Mutex
	seen      *SeenStore
	orders    [12]orderEntry
	norders   int
	orderSeen map[string]bool
	payKey    [12][48]byte
	payKeyN   [12]int
	npay      int
	shownAt   map[string]time.Time // ref → first display time (NEW window)
	payAt     map[string]time.Time
	// The order feed's aggregate: both observers publish the whole list, and a
	// payments read knows nothing about it.
	summary      string
	open, groups int64
	oldestOpen   time.Time
}

type orderEntry struct {
	ref     [40]byte
	refN    int
	firstAt time.Time // when the wall first saw it: its NEW window
	openAt  time.Time // when the order opened, by the feed: its age
}

func newRecentTracker(seen *SeenStore) *recentTracker {
	return &recentTracker{seen: seen, orderSeen: map[string]bool{},
		shownAt: map[string]time.Time{}, payAt: map[string]time.Time{}}
}

// ObserveFulfill folds one order-feed sample into the recent list.
func (t *recentTracker) ObserveFulfill(s fulfillmon.Snapshot, now time.Time) state.Recent {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s.NextOrderRef != "" && !t.orderSeen[s.NextOrderRef] {
		t.orderSeen[s.NextOrderRef] = true
		// Newest first: shift the ring right and put the ref at the head.
		if t.norders < len(t.orders) {
			copy(t.orders[1:t.norders+1], t.orders[:t.norders])
			t.norders++
		} else {
			copy(t.orders[1:], t.orders[:len(t.orders)-1])
		}
		n := copy(t.orders[0].ref[:], s.NextOrderRef)
		t.orders[0].refN = n
		t.orders[0].firstAt = now
		t.orders[0].openAt = now
		// The next ref is the oldest open order: the feed knows its real age, so a
		// restart never shows an old order as 0s.
		if !s.OldestOpenAt.IsZero() && s.OldestOpenAt.Before(now) {
			t.orders[0].openAt = s.OldestOpenAt
		}
	}
	// Track display time for NEW-badge lifecycle.
	for i := 0; i < t.norders; i++ {
		ref := string(t.orders[i].ref[:t.orders[i].refN])
		if _, ok := t.shownAt[ref]; !ok {
			t.shownAt[ref] = now
		}
	}
	t.open, t.groups, t.oldestOpen = s.OpenOrders, s.OpenGroups, s.OldestOpenAt
	t.summary = itoa64(s.OpenOrders) + " OPEN \u00b7 " + itoa64(s.OpenGroups) + " GROUPS"
	if s.FeedError {
		t.summary = "FEED ERROR"
	}
	return t.buildLocked(now)
}

// ObserveWeb folds webmon payment lines into the recent list.
func (t *recentTracker) ObserveWeb(s webmon.Snapshot, now time.Time) state.Recent {
	t.mu.Lock()
	defer t.mu.Unlock()
	add := func(amount, country string, age time.Duration) {
		key := amount + "|" + country
		for i := 0; i < t.npay; i++ {
			if string(t.payKey[i][:t.payKeyN[i]]) == key {
				return
			}
		}
		if t.npay < len(t.payKey) {
			copy(t.payKey[1:t.npay+1], t.payKey[:t.npay])
			copy(t.payKeyN[1:t.npay+1], t.payKeyN[:t.npay])
			t.npay++
		} else {
			copy(t.payKey[1:], t.payKey[:len(t.payKey)-1])
			copy(t.payKeyN[1:], t.payKeyN[:len(t.payKeyN)-1])
		}
		n := copy(t.payKey[0][:], key)
		t.payKeyN[0] = n
		t.payAt[key] = now.Add(-age)
	}
	if s.Payments.Last != nil {
		add(s.Payments.Last.Amount, s.Payments.Last.Country, s.Payments.Last.Age)
	}
	for _, l := range s.Payments.Lines {
		add(l.Amount, l.Country, l.Age)
	}
	return t.buildLocked(now)
}

func (t *recentTracker) buildLocked(now time.Time) state.Recent {
	out := state.Recent{OpenOrders: t.open, OpenGroups: t.groups, FeedSummary: t.summary}
	if !t.oldestOpen.IsZero() {
		out.OldestOpenTS = float64(t.oldestOpen.UnixNano()) / 1e9
	}
	for i := 0; i < t.norders; i++ {
		ref := string(t.orders[i].ref[:t.orders[i].refN])
		age := now.Sub(t.orders[i].firstAt)
		out.Orders = append(out.Orders, state.OrderRow{
			Ref:    ref,
			AgeS:   now.Sub(t.orders[i].openAt).Seconds(),
			Unseen: t.seen.IsNew(ref, age, now),
		})
		t.seen.Observe(ref, age, now.Sub(t.shownAt[ref]), now)
	}
	for i := 0; i < t.npay; i++ {
		key := string(t.payKey[i][:t.payKeyN[i]])
		amt, country := key, ""
		if j := indexByte(key, '|'); j >= 0 {
			amt, country = key[:j], key[j+1:]
		}
		since := t.payAt[key]
		age := now.Sub(since)
		out.Payments = append(out.Payments, state.PaymentRow{
			Amount:  amt,
			Country: country,
			AgeS:    age.Seconds(),
			Unseen:  t.seen.IsNew(key, age, now),
		})
		t.seen.Observe(key, age, now.Sub(since), now)
	}
	return out
}

func itoa64(v int64) string { return strconv.FormatInt(v, 10) }

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
