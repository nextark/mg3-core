package slot

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// disclosingLease discloses exactly one runtime and records which acquire ran.
type disclosingLease struct {
	LeaseAPI
	own      string
	acquired string
}

func (l *disclosingLease) DisclosesRuntime(k string) bool { return k == l.own }

func (l *disclosingLease) AcquireRuntime(_ string, _ int, k string, _ json.RawMessage) (LeaseOutcome, error) {
	l.acquired = k
	return LeaseOutcome{}, nil
}

func (l *disclosingLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	l.acquired = "resident"
	return LeaseOutcome{}, nil
}

func TestAHeldLeaseNeverCarriesAnotherRuntime(t *testing.T) {
	t.Parallel()
	a := &Actor{lease: &disclosingLease{own: "excluded"}, client: &wakeTestClient{}}
	for _, tc := range []struct {
		held, offered string
		turn          bool
	}{
		{"resident", "excluded", true},
		{"excluded", "resident", true},
		{"excluded", "excluded", false},
		{"resident", "peer", true}, // CO-18d: a renewal names no runtime
		{"peer", "", false},        // a job naming none runs what is loaded
		{"excluded", "", true},
	} {
		if got := a.leaseMustTurn(tc.held, tc.offered); got != tc.turn {
			t.Errorf("leaseMustTurn(%q, %q) = %v, want %v", tc.held, tc.offered, got, tc.turn)
		}
	}
}

func TestAPlainLeaseAPINeverTurns(t *testing.T) {
	t.Parallel()
	a := &Actor{lease: nil, client: &wakeTestClient{}}
	if a.leaseMustTurn("a", "b") {
		t.Fatal("a lease API without the capability must keep the warm join")
	}
}

// TestAcquireNamesTheJobsRuntime is CO-18c (2026-11-13 13:28:49): a job for a
// runtime that needs no lease of its own acquired as the entry's resident, and
// the host-lock spare admitted a swap beside an excluded runtime. Every acquire names the
// runtime the job loads; a job naming none acquires as the entry's own unit.
func TestAcquireNamesTheJobsRuntime(t *testing.T) {
	t.Parallel()
	l := &disclosingLease{own: "excluded"}
	a := &Actor{lease: l, client: &wakeTestClient{}}
	for _, tc := range []struct{ runtime, want string }{
		{"excluded", "excluded"},
		{"card-a-q6", "card-a-q6"},
		{"", "resident"},
	} {
		if _, _ = a.acquireLease(&offerEvent{runtime: tc.runtime}); l.acquired != tc.want {
			t.Errorf("a job for %q acquired naming %q, want %q", tc.runtime, l.acquired, tc.want)
		}
	}
}

// drainingClient records drains and can refuse one.
type drainingClient struct {
	wakeTestClient
	drained []string
	err     error
}

func (c *drainingClient) DrainRuntime(_ context.Context, k string) error {
	c.drained = append(c.drained, k)
	return c.err
}

// releaseRecordingLease records the order of its releases.
type releaseRecordingLease struct {
	disclosingLease
	released []string
}

func (l *releaseRecordingLease) Release(job string) error {
	l.released = append(l.released, job)
	return nil
}

func TestALeaseEndsOnlyAfterItsRuntimeIsProvenUnloaded(t *testing.T) {
	t.Parallel()
	l := &releaseRecordingLease{disclosingLease: disclosingLease{own: "excluded"}}
	c := &drainingClient{err: errors.New("still stopping")}
	a := &Actor{lease: l, client: c}
	st := &state{leaseRuntime: "excluded"}

	if err := a.endLease(st, "job"); err == nil {
		t.Fatal("a failed drain must keep the lease")
	}
	if len(l.released) != 0 {
		t.Fatalf("released %v before the drain was proven", l.released)
	}
	c.err = nil
	if err := a.endLease(st, "job"); err != nil {
		t.Fatal(err)
	}
	if len(c.drained) != 2 || len(l.released) != 1 {
		t.Fatalf("drained %v released %v", c.drained, l.released)
	}
}

func TestAnOrdinaryLeaseNeverDrains(t *testing.T) {
	t.Parallel()
	l := &releaseRecordingLease{disclosingLease: disclosingLease{own: "excluded"}}
	c := &drainingClient{}
	a := &Actor{lease: l, client: c}
	if err := a.endLease(&state{leaseRuntime: "resident"}, "job"); err != nil {
		t.Fatal(err)
	}
	if len(c.drained) != 0 || len(l.released) != 1 {
		t.Fatalf("drained %v released %v: warm residency must survive an ordinary release", c.drained, l.released)
	}
}
