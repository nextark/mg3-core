package gateway

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// CO-65 (INV-gateway-8's restart case): a job that is still running survives a
// control restart even when another job of the same capability finished on
// another entry before it. The finished job's job.quiescent releases exactly
// that job; the running job's durable generation row stays unreleased, so boot
// recovery re-adopts it and its result lands through the stream path. The old
// capability-wide release marked the running job released and the boot
// terminalized it as execution_lost_result.

const reattachCompletion = `{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`

// routeEvent feeds one execution->control event through the listener's own
// frame path (wire.DecodePayload included), as the read loop does.
func routeEvent(t *testing.T, sl *StreamListener, ev wire.Event) {
	t.Helper()
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal %s: %v", ev.Kind(), err)
	}
	if err := sl.routeFrame(wire.Frame{Seq: 1, Kind: ev.Kind(), Payload: b}); err != nil {
		t.Fatalf("route %s: %v", ev.Kind(), err)
	}
}

func TestRunningJobSurvivesControlRestartAfterASiblingFinishes(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	const capability = "llm.chat"
	finished, genFinished := f.runningJob(false)
	running, genRunning := f.runningJob(false)
	for entry, id := range map[string]string{"card-GPU-test": finished, "remote-device-a": running} {
		f.sl.recordOwned(id)
		f.sl.markEntryBusy(entry, id)
	}

	routeEvent(t, f.sl, wire.Result{JobID: finished, Payload: json.RawMessage(reattachCompletion)})
	routeEvent(t, f.sl, wire.Quiescent{JobID: finished, Capability: capability})

	if g, ok := f.sl.GenerationState(genFinished); !ok || !g.Released {
		t.Fatalf("finished generation = (%+v,%v), want released", g, ok)
	}
	if g, ok := f.sl.GenerationState(genRunning); !ok || g.Released {
		t.Fatalf("running generation = (%+v,%v), want unreleased (only the finished job went quiescent)", g, ok)
	}
	if job, busy := f.sl.EntryJob("remote-device-a"); !busy || job != running {
		t.Fatalf("entry remote-device-a = (%q,%v), want still busy with %s", job, busy, running)
	}

	// Control restarts: a new queue and listener over the same durable stores.
	f.sl.Stop()
	if err := f.q.Close(); err != nil {
		t.Fatalf("close queue: %v", err)
	}
	q, err := queue.New(f.reg, queue.Options{Path: filepath.Join(f.dir, "queue.sqlite3"), Clock: f.clk})
	if err != nil {
		t.Fatalf("reopen queue: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	sl, err := NewStreamListener(q, StreamOptions{
		GenStorePath: filepath.Join(f.dir, "generations.sqlite3"),
		Conn:         unboundListener{},
		Clock:        f.clk,
	})
	if err != nil {
		t.Fatalf("restart listener: %v", err)
	}
	t.Cleanup(sl.Stop)

	// The execution process that runs the job is still live (its epoch
	// predates the job's start).
	rep, err := sl.BootRecover(BootRecoveryEvidence{ExecEpochStart: f.clk.now.Add(-time.Hour), ExecEpochKnown: true})
	if err != nil {
		t.Fatalf("BootRecover: %v", err)
	}
	if len(rep.Readopted) != 1 || rep.Readopted[0] != running || len(rep.LostResult)+len(rep.LostRestart) != 0 {
		t.Fatalf("boot recovery = %+v, want only %s re-adopted", rep, running)
	}

	// The re-attached run lands its result and then its own release.
	routeEvent(t, sl, wire.Result{JobID: running, Payload: json.RawMessage(reattachCompletion)})
	routeEvent(t, sl, wire.Quiescent{JobID: running, Capability: capability})
	if j, err := q.Get(running); err != nil || j.Status != queue.StatusDone {
		t.Fatalf("re-attached job = (%+v,%v), want done", j, err)
	}
	if g, ok := sl.GenerationState(genRunning); !ok || g.Result != reattachCompletion || !g.Released {
		t.Fatalf("re-attached generation = (%+v,%v), want its result stored and released", g, ok)
	}
}

// TestQuiescentWithoutJobReleasesNothing: a capability-only job.quiescent (an
// execution peer from before CO-65) names no job that is over, so it releases
// no generation and frees no entry; it is counted, never silent. The empty
// frame stays the release-all.
func TestQuiescentWithoutJobReleasesNothing(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	jobID, genID := f.runningJob(false)
	f.sl.recordOwned(jobID)
	f.sl.markEntryBusy("card-GPU-test", jobID)

	routeEvent(t, f.sl, wire.Quiescent{Capability: "llm.chat"})
	if g, ok := f.sl.GenerationState(genID); !ok || g.Released {
		t.Fatalf("generation = (%+v,%v), want unreleased", g, ok)
	}
	if _, busy := f.sl.EntryJob("card-GPU-test"); !busy {
		t.Fatalf("entry freed by a frame that names no job")
	}
	if n := f.sl.UnroutedFrames()[wire.EventQuiescent]; n != 1 {
		t.Fatalf("unrouted job.quiescent = %d, want 1", n)
	}

	routeEvent(t, f.sl, wire.Quiescent{})
	if g, ok := f.sl.GenerationState(genID); !ok || !g.Released {
		t.Fatalf("generation after release-all = (%+v,%v), want released", g, ok)
	}
	if _, busy := f.sl.EntryJob("card-GPU-test"); busy {
		t.Fatalf("entry still busy after release-all")
	}
}
