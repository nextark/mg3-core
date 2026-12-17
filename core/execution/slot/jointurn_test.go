package slot

// A join that changes the runtime turns the park (CO-18d, HANDOVER §5.3). A
// renewal names no runtime, so a parked lease that took a job for another
// runtime swapped it in unseen: beside an excluded runtime's host lock a parked `card-a-q5`
// lease could take a `card-a-q6` job and empty the card-1 (CO-18c closed the
// acquire). The park now ends and the job's own acquire names its runtime; a
// job for the park's runtime still joins. The rig's card serves A (the
// resident, `card-a-q5`) and B (its peer, `card-a-q6`).

import (
	"encoding/json"
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// spareLease answers as the arbiter does beside the host lock: a renewal holds,
// since it names no runtime; an acquire is granted off the lock, and beside it
// only for the runtime the card has loaded (INV-arbiter-12's spare); any other
// is refused `host_lock`, a busy answer naming no holder.
type spareLease struct {
	arbiterLease
	locked bool
	loaded func() string
	named  []string
}

func (l *spareLease) DisclosesRuntime(string) bool { return false }

func (l *spareLease) AcquireRuntime(job string, p int, k string, payload json.RawMessage) (LeaseOutcome, error) {
	l.named = append(l.named, k)
	if l.locked && k != l.loaded() {
		return LeaseOutcome{Outcome: wire.OfferOutcomeBusy}, nil
	}
	return l.Acquire(job, p, payload)
}

// spareRig runs one A job on the grace rig over a spareLease and parks it.
func spareRig(t *testing.T, locked bool) (*graceRig, *spareLease) {
	t.Helper()
	r := newGraceRig(t, 0)
	l := &spareLease{arbiterLease: arbiterLease{renewal: Renewal{Held: true}, acquire: wire.OfferOutcomeAccepted}}
	l.loaded = func() string { loaded, _, _ := r.c.snapshot(); return loaded }
	r.a.lease = l
	r.run(t, "q5-1", "pa", 2)
	if !r.parked() || l.acquires != 1 {
		t.Fatalf("parked=%v acquires=%d, want the q5-1 lease parked", r.parked(), l.acquires)
	}
	l.locked, l.renewed = locked, nil
	return r, l
}

func TestAJoinThatChangesTheRuntimeTurnsThePark(t *testing.T) {
	t.Parallel()

	t.Run("beside the host lock it is refused and the loaded runtime stays", func(t *testing.T) {
		t.Parallel()
		r, l := spareRig(t, true)
		if r.offer("q6-1", "pb", 1, "") || r.lastAck(t) != wire.OfferOutcomeBusy {
			t.Fatalf("phase %s ack %s, want the B job answered busy", r.st.phase, r.lastAck(t))
		}
		if loaded, la, lb := r.c.snapshot(); loaded != "A" || la != 1 || lb != 0 {
			t.Fatalf("loaded=%s loadsA=%d loadsB=%d, want A kept and no swap", loaded, la, lb)
		}
		if len(l.named) != 2 || l.named[1] != "B" || l.releases != 1 || len(l.renewed) != 0 {
			t.Fatalf("acquires named %v releases=%d renewals %v, want the park ended and an acquire naming B",
				l.named, l.releases, l.renewed)
		}
	})

	t.Run("off the lock it turns the park and runs", func(t *testing.T) {
		t.Parallel()
		r, l := spareRig(t, false)
		if !r.offer("q6-1", "pb", 1, "") {
			t.Fatalf("phase %s, want the B job admitted", r.st.phase)
		}
		if loaded, _, lb := r.c.snapshot(); loaded != "B" || lb != 1 {
			t.Fatalf("loaded=%s loadsB=%d, want B swapped in", loaded, lb)
		}
		if len(l.named) != 2 || l.named[1] != "B" || l.releases != 1 || r.st.leaseRuntime != "B" {
			t.Fatalf("acquires named %v releases=%d lease runtime %q, want the park turned into a lease for B",
				l.named, l.releases, r.st.leaseRuntime)
		}
	})

	t.Run("a job for the park's runtime joins as before", func(t *testing.T) {
		t.Parallel()
		r, l := spareRig(t, true)
		if !r.offer("q5-2", "pa", 2, "") {
			t.Fatalf("phase %s, want the A job joined", r.st.phase)
		}
		if len(l.renewed) != 1 || l.renewed[0] != "q5-2" || l.acquires != 1 || l.releases != 0 {
			t.Fatalf("renewals %v acquires=%d releases=%d, want one renewal naming q5-2 and no turn",
				l.renewed, l.acquires, l.releases)
		}
		if _, la, _ := r.c.snapshot(); la != 1 {
			t.Fatalf("loads of A = %d, want the warm runtime kept", la)
		}
	})
}
