package slot

// Every busy answer names its branch on the phantom activity evidence
// (FINISH_PLAN CO-9): the queue's refused offers are counted per cause from
// `idle_clock_refresh=phantom-ignored job=… phase=busy_*` before any pacing is
// placed at that cause's owner.

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// turnLease discloses runtime B (it needs its own lease) and refuses every
// release, so a parked lease can never turn to B.
type turnLease struct{ graceLease }

func (l *turnLease) DisclosesRuntime(k string) bool { return k == "B" }
func (l *turnLease) Release(string) error           { return errors.New("release refused") }

func (l *turnLease) AcquireRuntime(job string, p int, _ string, payload json.RawMessage) (LeaseOutcome, error) {
	return l.Acquire(job, p, payload)
}

func TestEachBusyAnswerNamesItsBranch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		phase string
		drive func(t *testing.T, r *graceRig) string
	}{
		{"running", PhaseActivityBusyRunning, func(t *testing.T, r *graceRig) string {
			if !r.offer("a1", "pa", 2, "") {
				t.Fatal("a1: not admitted")
			}
			// a1's completion waits on the actor's queue: the slot is still running.
			r.offer("b1", "pb", 1, "")
			return "b1"
		}},
		{"unservable", PhaseActivityBusyUnservable, func(t *testing.T, r *graceRig) string {
			r.offer("c1", "pc", 1, "")
			return "c1"
		}},
		{"park", PhaseActivityBusyPark, func(t *testing.T, r *graceRig) string {
			r.run(t, "a1", "pa", 2)
			r.offer("b1", "pb", 3, "")
			return "b1"
		}},
		{"grace", PhaseActivityBusyGrace, func(t *testing.T, r *graceRig) string {
			r.run(t, "a1", "pa", 2)
			*r.now = r.now.Add(time.Second)
			r.offer("b1", "pb", 2, "")
			return "b1"
		}},
		{"lease turn", PhaseActivityBusyLeaseTurn, func(t *testing.T, r *graceRig) string {
			r.a.lease = &turnLease{}
			r.run(t, "a1", "pa", 2)
			r.offer("b1", "pb", 1, "")
			return "b1"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newGraceRig(t, parkGrace)
			job := tc.drive(t, r)
			if got := r.lastAck(t); got != wire.OfferOutcomeBusy {
				t.Fatalf("%s: ack %q, want busy", job, got)
			}
			r.mu.Lock()
			last := r.acts[len(r.acts)-1]
			r.mu.Unlock()
			if last.JobID != job || last.Kind != ActivityPhantom || last.Phase != tc.phase {
				t.Fatalf("evidence %q, want job=%s phase=%s", last.Line(), job, tc.phase)
			}
		})
	}
}

// heldLease refuses every acquire busy, naming a holder or not.
type heldLease struct {
	graceLease
	out LeaseOutcome
}

func (l *heldLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) { return l.out, nil }

// TestLeaseRefusalNamingAHolderCarriesItsCause (CO-9): a preflight death whose
// lease answer named a live holder is answered busy with the cause and the
// arbiter's hint (the queue holds the entry until the cause can have changed);
// a busy lease answer naming no holder carries neither (the ladder paces it).
func TestLeaseRefusalNamingAHolderCarriesItsCause(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		out   LeaseOutcome
		cause string
		retry int
	}{
		{"holder", LeaseOutcome{Outcome: wire.OfferOutcomeBusy, Held: true, RetryAfterSecs: 30}, wire.OfferCauseLeaseHeld, 30},
		{"no holder", LeaseOutcome{Outcome: wire.OfferOutcomeBusy}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newGraceRig(t, parkGrace)
			r.a.lease = &heldLease{out: tc.out}
			if r.offer("j1", "pa", 3, "") {
				t.Fatal("j1 admitted without a lease")
			}
			r.mu.Lock()
			ack := r.acks[len(r.acks)-1]
			r.mu.Unlock()
			if ack.Outcome != wire.OfferOutcomeBusy || ack.Cause != tc.cause || ack.RetryAfterSecs != tc.retry {
				t.Fatalf("ack %+v, want busy cause=%q retry=%d", ack, tc.cause, tc.retry)
			}
			if err := ack.Validate(); err != nil {
				t.Fatalf("ack %+v does not validate: %v", ack, err)
			}
		})
	}
}
