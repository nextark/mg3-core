package slot

// The parked lease and the same-priority grace (operator 2026-11-11: "STILL NO
// FIFO - always group the loaded model of same prio"; "even if submitted one by
// one ... there should have not happened an unload"; "same prio e.g. P1 to p1
// just has a smaller grace"). An offer at the park incumbent's priority for
// ANOTHER runtime is answered busy until the park has been idle for the card's
// managed_idle_flip_secs; a stronger offer, a coder turn and a same-runtime offer
// join at once; a weaker offer waits the hold out.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

const parkGrace = 30 * time.Second

// graceClient serves runtimes A (the resident) and B and counts every load of
// either: a swap is a load of the runtime that was not loaded.
type graceClient struct {
	mu     sync.Mutex
	loaded string
	loads  map[string]int
}

func (c *graceClient) Key() string                    { return "A" }
func (c *graceClient) Card() string                   { return "card-g" }
func (c *graceClient) Readiness(context.Context) bool { return true }
func (c *graceClient) Release() (DrainProof, error)   { return DrainProof{Proven: true}, nil }
func (c *graceClient) Serves(k string) bool           { return k == "A" || k == "B" }

func (c *graceClient) Complete(context.Context, string, json.RawMessage, string) (ClientResult, error) {
	return ClientResult{Payload: json.RawMessage(`{"ok":true}`)}, nil
}

func (c *graceClient) EnsureRuntime(_ context.Context, k string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded != k {
		c.loads[k]++
		c.loaded = k
	}
	return true
}

func (c *graceClient) DrainRuntime(_ context.Context, k string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded == k {
		c.loaded = ""
	}
	return nil
}

func (c *graceClient) snapshot() (loaded string, a, b int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loaded, c.loads["A"], c.loads["B"]
}

// graceLease grants every acquire.
type graceLease struct{ acquires, releases int }

func (l *graceLease) Renew(string) Renewal { return Renewal{Held: true} }
func (l *graceLease) Release(string) error { l.releases++; return nil }
func (l *graceLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	l.acquires++
	return LeaseOutcome{Outcome: wire.OfferOutcomeAccepted, LeaseID: "lease-g"}, nil
}

// personaRuntime binds persona "pa" to runtime A, "pb" to runtime B and "pc"
// to runtime C, which the card does not serve.
type personaRuntime struct{}

func (personaRuntime) Select(persona, capability string) (string, bool) {
	return map[string]string{"pa": "A", "pb": "B", "pc": "C"}[persona], true
}

type graceRig struct {
	a    *Actor
	st   *state
	c    *graceClient
	l    *graceLease
	now  *time.Time
	acks []wire.OfferAck
	acts []ActivityNotice
	mu   sync.Mutex
}

func newGraceRig(t *testing.T, grace time.Duration) *graceRig {
	t.Helper()
	start := time.Unix(1_800_000_000, 0)
	r := &graceRig{c: &graceClient{loads: map[string]int{}}, l: &graceLease{}, now: &start}
	a, err := New("slot-g", "card-g", r.c, Options{
		Lease:       r.l,
		IdleHoldFor: func(string) time.Duration { return 300 * time.Second },
		IdleGrace:   func() time.Duration { return grace },
		Heartbeat:   time.Second,
		Now:         func() time.Time { return *r.now },
		Log:         func(DeadlineNotice) {},
		Activity: func(n ActivityNotice) {
			r.mu.Lock()
			r.acts = append(r.acts, n)
			r.mu.Unlock()
		},
		AbortLog: func(AbortNotice) {},
		OfferAck: func(k wire.OfferAck) {
			r.mu.Lock()
			r.acks = append(r.acks, k)
			r.mu.Unlock()
		},
		CancelAck: func(wire.CancelAck) {},
		StateOut:  func(string) {},
		Select:    personaRuntime{},
		Quiescence: func(string) (QuiescenceProof, error) {
			return QuiescenceProof{Quiescent: true, IdleSlots: []string{"slot-g"}}, nil
		},
		Completing: func(string, CompletionSignal) error { return nil },
		Failing:    func(string, string, string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.a, r.st = a, &state{card: "card-g", phase: PhaseIdle}
	return r
}

// offer steps one offer and reports whether it was admitted (running).
func (r *graceRig) offer(job, persona string, prio int, session string) bool {
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: job, Persona: persona, Priority: prio, SessionID: session}))
	return r.st.phase == PhaseRunning && r.st.runningJobID == job
}

// finish drives the admitted job's boundary (parking the lease).
func (r *graceRig) finish(t *testing.T, job string) {
	t.Helper()
	select {
	case ev := <-r.a.events:
		r.a.step(r.st, ev)
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: the run posted no completion", job)
	}
	if r.st.phase != PhaseIdle {
		t.Fatalf("%s: phase %s after the boundary, want idle", job, r.st.phase)
	}
}

// run admits one job and drives it through its boundary.
func (r *graceRig) run(t *testing.T, job, persona string, prio int) {
	t.Helper()
	if !r.offer(job, persona, prio, "") {
		t.Fatalf("%s: not admitted", job)
	}
	r.finish(t, job)
}

func (r *graceRig) lastAck(t *testing.T) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.acks) == 0 {
		t.Fatal("no offer ack")
	}
	return r.acks[len(r.acks)-1].Outcome
}

func (r *graceRig) parked() bool { return r.st.leaseAcquired && !r.st.parkUntil.IsZero() }

func TestEqualPriorityOtherRuntimeWaitsOutTheIdleGrace(t *testing.T) {
	t.Parallel()

	t.Run("inside the grace the offer is busy and the park stands", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, parkGrace)
		r.run(t, "a1", "pa", 2)
		*r.now = r.now.Add(parkGrace - time.Second)
		if r.offer("b1", "pb", 2, "") || r.lastAck(t) != wire.OfferOutcomeBusy {
			t.Fatalf("phase %s ack %v, want the equal-priority B offer answered busy", r.st.phase, r.lastAck(t))
		}
		loaded, la, lb := r.c.snapshot()
		if loaded != "A" || la != 1 || lb != 0 || r.l.acquires != 1 || r.l.releases != 0 || !r.parked() {
			t.Fatalf("loaded=%s loadsA=%d loadsB=%d acquires=%d releases=%d parked=%v, want A loaded once, the lease parked untouched",
				loaded, la, lb, r.l.acquires, r.l.releases, r.parked())
		}
	})

	t.Run("after the grace it joins and swaps", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, parkGrace)
		r.run(t, "a1", "pa", 2)
		*r.now = r.now.Add(parkGrace + time.Second)
		if !r.offer("b1", "pb", 2, "") {
			t.Fatalf("phase %s, want the B offer admitted after the grace", r.st.phase)
		}
		if loaded, _, lb := r.c.snapshot(); loaded != "B" || lb != 1 || r.l.acquires != 1 {
			t.Fatalf("loaded=%s loadsB=%d acquires=%d, want a swap to B on the held lease", loaded, lb, r.l.acquires)
		}
	})

	t.Run("the same runtime warm-joins inside the grace", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, parkGrace)
		r.run(t, "a1", "pa", 2)
		*r.now = r.now.Add(time.Second)
		if !r.offer("a2", "pa", 2, "") {
			t.Fatalf("phase %s, want the A offer admitted", r.st.phase)
		}
		if _, la, _ := r.c.snapshot(); la != 1 || r.l.acquires != 1 {
			t.Fatalf("loadsA=%d acquires=%d, want no second acquire and no load", la, r.l.acquires)
		}
	})

	t.Run("a stronger offer joins at once", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, parkGrace)
		r.run(t, "a1", "pa", 2)
		*r.now = r.now.Add(time.Second)
		if !r.offer("b1", "pb", 1, "") {
			t.Fatalf("phase %s, want the stronger B offer admitted at once", r.st.phase)
		}
		if loaded, _, _ := r.c.snapshot(); loaded != "B" {
			t.Fatalf("loaded=%s, want B", loaded)
		}
	})

	t.Run("a weaker offer still waits the hold out", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, parkGrace)
		r.run(t, "a1", "pa", 2)
		*r.now = r.now.Add(parkGrace + time.Second)
		if r.offer("b1", "pb", 3, "") || r.lastAck(t) != wire.OfferOutcomeBusy || !r.parked() {
			t.Fatalf("phase %s ack %v parked=%v, want the weaker B offer busy behind the hold", r.st.phase, r.lastAck(t), r.parked())
		}
	})

	t.Run("an equal-priority coder turn joins at once", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, parkGrace)
		r.run(t, "a1", "pa", 1)
		*r.now = r.now.Add(time.Second)
		if !r.offer("b1", "pb", 1, "session-1") {
			t.Fatalf("phase %s, want the session-carrying B offer admitted at once", r.st.phase)
		}
		if loaded, _, _ := r.c.snapshot(); loaded != "B" {
			t.Fatalf("loaded=%s, want B", loaded)
		}
	})

	t.Run("a card without a grace joins at once", func(t *testing.T) {
		t.Parallel()
		r := newGraceRig(t, 0)
		r.run(t, "a1", "pa", 2)
		if !r.offer("b1", "pb", 2, "") {
			t.Fatalf("phase %s, want the offer admitted when the card carries no grace", r.st.phase)
		}
	})
}

// TestASerialSubmitterKeepsItsModelLoaded: the submitter sends one A job at a
// time (the next one 15 s after the last ended). A B job of the same band is
// offered in between, finds nothing queued behind the A job, and must not
// swap the model out from under the A stream.
func TestASerialSubmitterKeepsItsModelLoaded(t *testing.T) {
	t.Parallel()
	r := newGraceRig(t, parkGrace)

	r.run(t, "a1", "pa", 2)
	*r.now = r.now.Add(5 * time.Second)
	if r.offer("b1", "pb", 2, "") {
		t.Fatal("the B offer was admitted between two A jobs")
	}
	*r.now = r.now.Add(10 * time.Second)
	r.run(t, "a2", "pa", 2)

	loaded, la, lb := r.c.snapshot()
	if loaded != "A" || la != 1 || lb != 0 || r.l.acquires != 1 {
		t.Fatalf("loaded=%s loadsA=%d loadsB=%d acquires=%d, want one load of A and no swap", loaded, la, lb, r.l.acquires)
	}

	// A's work is gone: the B offer is re-offered, and joins once the park has
	// been idle for the grace (measured from a2's boundary).
	*r.now = r.now.Add(parkGrace - time.Second)
	if r.offer("b1", "pb", 2, "") {
		t.Fatal("the B offer joined before the grace had run")
	}
	*r.now = r.now.Add(2 * time.Second)
	if !r.offer("b1", "pb", 2, "") {
		t.Fatalf("phase %s, want the B offer admitted after the grace", r.st.phase)
	}
	if loaded, _, lb := r.c.snapshot(); loaded != "B" || lb != 1 {
		t.Fatalf("loaded=%s loadsB=%d, want one swap to B", loaded, lb)
	}
	r.finish(t, "b1")
}
