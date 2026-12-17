package queue

import (
	"errors"
	"testing"
	"time"
)

// A verb whose transition lost (the row is already past the state it
// assumed) answers ErrStateMismatch WITH the row as it stands, so the caller
// adopts it (INV-queue-2, INV-queue-20). The store reports the lost
// transition as "not changed", never as an error: until 2026-12-01 it came
// back as one, the verbs answered no row, a late accept of a running row read
// as a failure and boot recovery stopped at a row that had already moved.
func TestAVerbThatLostItsTransitionAnswersTheRowAsItStands(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	done := func(t *testing.T) (*Queue, string) {
		t.Helper()
		q := newHarness(t, clk)
		adm := q.Admit(AdmitInput{Subject: "service:verbs", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")})
		if adm.Error != nil {
			t.Fatalf("admit: %v", adm.Error)
		}
		if _, err := q.markRunning(adm.Job.JobID, ""); err != nil {
			t.Fatalf("running: %v", err)
		}
		if _, err := q.Complete(adm.Job.JobID, map[string]string{"ok": "1"}); err != nil {
			t.Fatalf("complete: %v", err)
		}
		return q, adm.Job.JobID
	}
	for name, verb := range map[string]func(*Queue, string) (*Job, error){
		"complete": func(q *Queue, id string) (*Job, error) { return q.Complete(id, map[string]string{"ok": "2"}) },
		"fail":     func(q *Queue, id string) (*Job, error) { return q.Fail(id, "run_failed", "late") },
		"cancel":   func(q *Queue, id string) (*Job, error) { return q.Cancel(id) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, id := done(t)
			j, err := verb(q, id)
			if !errors.Is(err, ErrStateMismatch) {
				t.Fatalf("a second terminal answers %v, want ErrStateMismatch", err)
			}
			if j == nil || j.JobID != id || j.Status != StatusDone {
				t.Fatalf("it answers the row as it stands (done), got %+v", j)
			}
		})
	}
	t.Run("a late accept of a row that already runs is not adopted and not a failure", func(t *testing.T) {
		t.Parallel()
		q := newHarness(t, clk)
		adm := q.Admit(AdmitInput{Subject: "service:late", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")})
		if adm.Error != nil {
			t.Fatalf("admit: %v", adm.Error)
		}
		if adopted, err := q.AdoptLateAccept(adm.Job.JobID, ""); err != nil || !adopted {
			t.Fatalf("the first accept adopts the queued row: adopted=%v err=%v", adopted, err)
		}
		if adopted, err := q.AdoptLateAccept(adm.Job.JobID, ""); err != nil || adopted {
			t.Fatalf("a second accept leaves the running row alone: adopted=%v err=%v", adopted, err)
		}
	})
}

// A prepared row's interactive classification is its payload's session fact
// (docs/BATCH_RELEASE_PLAN.md R1). A renewal or a replacement that changes
// the session moves the classification with it: one fact, never two.
func TestAPreparedRowsClassFollowsItsSession(t *testing.T) {
	t.Parallel()
	q := newHarness(t, NewFakeClock(time.Unix(1_730_000_000, 0)))
	facts := func(session string) PreparedFacts {
		return PreparedFacts{Persona: "model-coding", SessionID: session, Priority: ptrP(3)}
	}
	const id = "prepared-class-1"
	class := func(t *testing.T, step string, want bool) {
		t.Helper()
		j, err := q.Get(id)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if j.Interactive != want || (j.SessionID != "") != want {
			t.Fatalf("%s: interactive=%v session=%q, want interactive=%v", step, j.Interactive, j.SessionID, want)
		}
	}
	if r := q.Prepare(PrepareInput{Subject: "s", JobID: id, Payload: []byte(`{"n":1}`), Facts: facts("ses-1")}); r.Kind != PreparedReserved {
		t.Fatalf("reserve: %v %v", r.Kind, r.Err)
	}
	class(t, "reserved with a session", true)
	if r := q.Prepare(PrepareInput{Subject: "s", JobID: id, Payload: []byte(`{"n":2}`), Facts: facts("")}); r.Kind != PreparedRenewed {
		t.Fatalf("renew: %v %v", r.Kind, r.Err)
	}
	class(t, "renewed without one", false)
	if r := q.ReplacePrepared(id, []byte(`{"n":3}`), facts("ses-2")); r.Kind != PreparedReplaced {
		t.Fatalf("replace: %v %v", r.Kind, r.Err)
	}
	class(t, "replaced with a session", true)
}

// The pacing and evidence stamps of a job that left the queue without an
// accept go with it: the maps stay bounded by the queue's depth.
func TestStampsOfAJobThatLeftTheQueueArePruned(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	o := q.order
	gone := admitQueued(t, q, "s-gone", "model-coding", 3)
	kept := admitQueued(t, q, "s-kept", "model-coding", 3)
	now := float64(clk.Now().Unix())
	for _, id := range []string{gone, kept} {
		o.noteRefused(id, now+60)
		o.holdEvidenceDue(id)
	}
	o.refusalMu.Lock()
	o.refStreak[gone], o.refStreak[kept] = 2, 2
	o.refusalMu.Unlock()
	if _, err := q.Cancel(gone); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	o.selectNext(nil) // one pass over the queue as it stands
	o.refusalMu.Lock()
	defer o.refusalMu.Unlock()
	for name, m := range map[string]int{"refused": len(o.refused), "refusedAt": len(o.refusedAt), "holdEv": len(o.holdEv)} {
		if m != 1 {
			t.Errorf("%s holds %d jobs after the pass, want only the queued one", name, m)
		}
	}
	if _, ok := o.refStreak[gone]; ok {
		t.Error("the cancelled job keeps a refusal streak")
	}
	if _, ok := o.refused[kept]; !ok {
		t.Error("the queued job's cooldown was pruned")
	}
}

// A job the pass's KV memo does not know reads the class of every
// uninferred job, cold, never a better one.
func TestAJobOutsideTheKVMemoReadsCold(t *testing.T) {
	t.Parallel()
	q := newHarness(t, NewFakeClock(time.Unix(1_730_000_000, 0)))
	q.order.kvRanker = func() func(Job, string) int { return func(Job, string) int { return 0 } }
	if got := q.order.kvRank(Job{JobID: "not-in-the-memo"}); got != 2 {
		t.Fatalf("kvRank of a job outside the memo = %d, want 2 (cold)", got)
	}
}

// A job's started_ts is the time of its accept, to the sub-second: the
// restart rule compares it with the start of the execution process that runs
// it, and a job that process accepted must never read as accepted before it.
func TestStartedAtIsTheAcceptsOwnTime(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	adm := q.Admit(AdmitInput{Subject: "service:start", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	clk.Advance(5*time.Second + 700*time.Millisecond) // the offer was sent at second 0; the execution process started at 5.2
	execStarted := float64(time.Unix(1_730_000_005, 200_000_000).UnixNano()) / 1e9
	if changed, err := q.markRunning(adm.Job.JobID, ""); err != nil || !changed {
		t.Fatalf("accept: changed=%v err=%v", changed, err)
	}
	j, err := q.Get(adm.Job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.StartedAt <= execStarted {
		t.Fatalf("started_ts %.3f is not after the process start %.3f: the restart rule would fail this running job", j.StartedAt, execStarted)
	}
	if want := float64(clk.Now().UnixNano()) / 1e9; j.StartedAt != want {
		t.Fatalf("started_ts %.3f, want the accept's time %.3f", j.StartedAt, want)
	}
}

// GetLight answers the row's facts without reading its blobs.
func TestGetLightReadsNoBlob(t *testing.T) {
	t.Parallel()
	q := newHarness(t, NewFakeClock(time.Unix(1_730_000_000, 0)))
	adm := q.Admit(AdmitInput{Subject: "service:light", Persona: "model-coding", Priority: ptrP(3),
		SessionID: "ses-1", Interactive: true, Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	before := q.FullRowReads()
	j, err := q.GetLight(adm.Job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if !j.Interactive || !j.CoderTurn() || j.Payload != nil {
		t.Fatalf("light row = interactive %v, coder turn %v, payload %d bytes; want the facts and no payload", j.Interactive, j.CoderTurn(), len(j.Payload))
	}
	if q.FullRowReads() != before {
		t.Fatal("GetLight made a full-row read")
	}
	if _, err := q.GetLight("no-such-job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing row answers %v, want ErrNotFound", err)
	}
}
