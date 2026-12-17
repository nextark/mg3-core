package gateway

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

// TestReconcileRunningClearsOnlyRowsADeadExecutionAccepted pins the reconnect
// pass (recovery.go reconcileRunning): a running row accepted before the
// oldest live execution process started fails `worker_restarted` through the
// stream's own path (row retained, generation terminal); a row accepted under
// the live process stays running; an unmeasured epoch clears nothing.
func TestReconcileRunningClearsOnlyRowsADeadExecutionAccepted(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)

	dead, deadGen := f.runningJob(false)
	f.clk.advance(30 * time.Second)
	restart := f.clk.now // the execution process that answers the reconnect started here
	f.clk.advance(2 * time.Second)
	live, liveGen := f.runningJob(false)

	// Unmeasured: nothing clears.
	f.sl.execEpoch = func() (time.Time, bool) { return restart, false }
	f.sl.reconcileRunning()
	for _, id := range []string{dead, live} {
		if j, err := f.q.Get(id); err != nil || j.Status != queue.StatusRunning {
			t.Fatalf("row %s = (%v,%v) on an unmeasured epoch, want running", id, j, err)
		}
	}

	f.sl.execEpoch = func() (time.Time, bool) { return restart, true }
	f.sl.reconcileRunning()

	j, err := f.q.Get(dead)
	if err != nil || j.Status != queue.StatusError || j.Error != bootRestartCode+":"+bootRestartMsg {
		t.Fatalf("pre-restart row = (%+v,%v), want error %s", j, err, bootRestartCode)
	}
	if g, ok := f.sl.GenerationState(deadGen); !ok || !g.Terminal {
		t.Errorf("pre-restart generation = (%+v,%v), want terminal", g, ok)
	}
	if j, err := f.q.Get(live); err != nil || j.Status != queue.StatusRunning {
		t.Fatalf("row accepted under the live process = (%v,%v), want running", j, err)
	}
	if g, ok := f.sl.GenerationState(liveGen); !ok || g.Terminal {
		t.Errorf("live generation = (%+v,%v), want non-terminal", g, ok)
	}
}

// TestStartedBeforeIsSubSecondExact: a row accepted 0.3 s before its
// successor process started (the same wall-clock second) predates it.
func TestStartedBeforeIsSubSecondExact(t *testing.T) {
	t.Parallel()
	epoch := time.Unix(1_730_000_011, 700_000_000)
	if !startedBefore(queue.Job{StartedAt: 1_730_000_011.4}, epoch) {
		t.Error("a row accepted at .4 of the same second as an epoch at .7 must predate it")
	}
	if startedBefore(queue.Job{StartedAt: 1_730_000_011.8}, epoch) {
		t.Error("a row accepted after the epoch must not predate it")
	}
}
