package adapt

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// A queued row carries the queue's advisory earliest start (INV-queue-16) so
// the pane can count down a held row; a running row and a row the route named
// no window for stay at the absence marker (StartsIn < 0). The wall never
// computes a start itself.
func TestFromQueueCarriesTheAdvisoryStart(t *testing.T) {
	t.Parallel()
	s := gwmon.Snapshot{
		Rows: []gwmon.Row{
			{JobID: "j1", Status: "queued", Persona: "root", Priority: 4, Hold: "capacity_held"},
			{JobID: "j2", Status: "running", Persona: "guard", Priority: 1},
			{JobID: "j3", Status: "queued", Persona: "desk-mind", Priority: 5},
		},
		Windows: []gwmon.JobWindow{
			{JobID: "j1", StartsIn: gwmon.Window{EarliestSecs: 185.4}},
			{JobID: "j2", StartsIn: gwmon.Window{EarliestSecs: 0}},
			// j3: no window named (unknown stays unknown on the wire).
		},
	}
	q := FromQueue(s, renderCards)
	if len(q.Items) != 3 {
		t.Fatalf("items = %+v, want three", q.Items)
	}
	if q.Items[0].JobID != "j1" || q.Items[0].StartsIn != 185.4 {
		t.Errorf("queued row = %+v, want StartsIn 185.4", q.Items[0])
	}
	if q.Items[1].JobID != "j2" || q.Items[1].StartsIn >= 0 {
		t.Errorf("running row = %+v, want the absence marker", q.Items[1])
	}
	if q.Items[2].JobID != "j3" || q.Items[2].StartsIn >= 0 {
		t.Errorf("unwindowed row = %+v, want the absence marker", q.Items[2])
	}
	// The absence marker is Go's zero: explicit, so a projection that drops
	// the field never reads 0 as a real bound.
	var zero state.QueueItem
	if zero.StartsIn != 0 {
		t.Fatalf("schema changed: zero QueueItem.StartsIn = %v, update the sentinel", zero.StartsIn)
	}
}

// The overview's reserved queue_lock field (docs/plans/CARD_LOCK.md decision 1)
// is the one definition of a lock's visibility: the table carries the lock's
// word when one stands and the empty string when none does — the banner beside
// the DRAIN countdown shows it, the wall never fabricates one.
func TestFromQueueCarriesTheLockWord(t *testing.T) {
	t.Parallel()
	word := "ENGINE-LOCK"
	q := FromQueue(gwmon.Snapshot{QueueLock: &word}, renderCards)
	if q.LockWord != "ENGINE-LOCK" {
		t.Errorf("lock word = %q, want ENGINE-LOCK", q.LockWord)
	}
	q = FromQueue(gwmon.Snapshot{}, renderCards)
	if q.LockWord != "" {
		t.Errorf("unlocked lock word = %q, want empty", q.LockWord)
	}
}

// The overview's cards[].frees_in (INV-queue-16) is the grace a running row
// fades against: the table carries it on the running row whose entry the
// gateway named, and a running row the overview named no window for stays at
// the absence marker (< 0) — the wall never fabricates a bound. A foreign
// lease holder carries its card's bound too.
func TestFromQueueCarriesTheCardGrace(t *testing.T) {
	t.Parallel()
	s := gwmon.Snapshot{
		Rows: []gwmon.Row{
			{JobID: "j1", Status: "running", Persona: "guard", Priority: 1, Entry: "card-GPU-080d"},
			{JobID: "j2", Status: "running", Persona: "drift", Priority: 5, Entry: "remote-slot-a"},
		},
		CardFrees: []gwmon.CardWindow{
			{Entry: "card-GPU-080d", FreesIn: gwmon.Window{EarliestSecs: 294.5}},
			// remote-slot-a: no window named (unknown stays unknown on the wire).
		},
	}
	q := FromQueue(s, renderCards)
	if len(q.Items) != 2 {
		t.Fatalf("items = %+v, want two running rows", q.Items)
	}
	if q.Items[0].JobID != "j1" || q.Items[0].FreesIn != 294.5 {
		t.Errorf("running row = %+v, want FreesIn 294.5", q.Items[0])
	}
	if q.Items[1].JobID != "j2" || q.Items[1].FreesIn >= 0 {
		t.Errorf("unwindowed running row = %+v, want the absence marker", q.Items[1])
	}
}

// A foreign lease holder (a job the queue never admitted, say worker's own)
// carries its card's grace bound when the overview named one, and the absence
// marker when it did not.
func TestFromQueueCarriesTheForeignGrace(t *testing.T) {
	t.Parallel()
	s := gwmon.Snapshot{
		Leases: []gwmon.Lease{
			{LeaseID: "render:r1", Card: "card-GPU-43ae43e7-3f09-9469-fcc5-1985ddba6200",
				ActiveJobID: "render:r1", Phase: "active"},
		},
		CardFrees: []gwmon.CardWindow{
			{Entry: "card-GPU-43ae43e7-3f09-9469-fcc5-1985ddba6200", FreesIn: gwmon.Window{EarliestSecs: 316.5}},
		},
	}
	q := FromQueue(s, renderCards)
	if len(q.Items) != 1 || q.Items[0].FreesIn != 316.5 {
		t.Fatalf("foreign holder = %+v, want FreesIn 316.5", q.Items)
	}
	// No window named: the absence marker, never a fabricated bound.
	q = FromQueue(gwmon.Snapshot{Leases: s.Leases}, renderCards)
	if q.Items[0].FreesIn >= 0 {
		t.Errorf("unwindowed foreign holder = %+v, want the absence marker", q.Items[0])
	}
}
