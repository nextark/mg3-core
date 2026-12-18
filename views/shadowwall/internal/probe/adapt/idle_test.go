package adapt

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The queue's metrics on the wall (core/control/queue/PLAN.md §7 Packet E): the
// reloads of the last hour summed over every entry for the QUEUE title row,
// and one standing EVENTS row per entry idle with work past the queue's own
// alarm, named as the wall names the card, with the waiting job's persona,
// band and hold.

func TestQueueCarriesReloadsAndTheSpellsPastTheAlarm(t *testing.T) {
	t.Parallel()
	cards := []state.GPUCard{{ID: "card-b", UUID: "GPU-43ae"}}
	snap := gwmon.Snapshot{
		Rows:          []gwmon.Row{{JobID: "j2", Status: "queued", Priority: 3, Persona: "guard"}},
		IdleAlarmSecs: 120,
		Metrics: []gwmon.EntryMetrics{
			{Entry: "card-GPU-43ae", Switches1h: 2,
				IdleNow: &gwmon.IdleSpell{Since: 1000, Secs: 190, JobID: "j2", Priority: 3, Hold: "cooldown_held"}},
			{Entry: "remote-slot-c", Switches1h: 1,
				IdleNow: &gwmon.IdleSpell{Since: 1100, Secs: 119, JobID: "j9", Priority: 5, Hold: "none"}},
		},
	}
	q := FromQueue(snap, cards)
	if q.Reloads1h != 3 {
		t.Fatalf("reloads = %d, want 3 across both entries", q.Reloads1h)
	}
	if len(q.IdleWithWork) != 1 {
		t.Fatalf("idle = %+v, want only the spell past the alarm", q.IdleWithWork)
	}
	if w := q.IdleWithWork[0]; w.Entry != "card-b" || w.Persona != "guard" || w.Priority != 3 || w.Hold != "cooldown_held" || w.Since != 1000 {
		t.Fatalf("idle = %+v, want the card-b named with guard P3 cooldown_held", w)
	}
}

func TestEventsStandingIdleWithWork(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	tr.Observe(live(s, evtT0))
	since := evtT0.Add(-3 * time.Minute)
	s.Queue.IdleWithWork = []state.IdleWithWork{{Entry: "card-b", Since: float64(since.Unix()), Persona: "guard",
		Priority: 3, Hold: "none"}}
	ev := tr.Observe(live(s, evtT0.Add(time.Second)))
	head := ev.Items[0]
	if head.Text != "CARD-B IDLE WITH WORK · GUARD P3 · NONE" || head.Severity != state.SeverityWarn || !head.At.Equal(since) {
		t.Fatalf("head = %+v, want the standing warn row dated from the spell's start", head)
	}

	// A stale queue sample says nothing about now: the row steps down.
	stale := live(s, evtT0.Add(time.Hour))
	stale.Fresh.Queue = state.DomainFreshness{LastOK: evtT0}
	if got := texts(tr.Observe(stale)); strings.Contains(got, "IDLE WITH WORK") {
		t.Fatalf("a stale queue keeps the idle row: %s", got)
	}

	// The entry took work: the row is gone.
	s.Queue.IdleWithWork = nil
	if got := texts(tr.Observe(live(s, evtT0.Add(2*time.Hour)))); strings.Contains(got, "IDLE WITH WORK") {
		t.Fatalf("the row outlives its spell: %s", got)
	}
}
