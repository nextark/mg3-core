package queue

// A3, the K7 fact (recorded in
// core/control/gateway/TODO.md as [?]): a job that is running and has no
// result yet has NO telemetry row. job_telemetry is written by ONE path —
// CompleteResult (the queue's job.result handler; the render lane's record
// at the finish) — so a running generation's "generated so far" has no
// stored source: the estimator's progress seam answers unknown for it and
// widens to the persona history. The operator's decision (a live
// generated-tokens source) stays open.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// TestARunningJobWithNoResultYetHasNoTelemetryRow proves the K7 source
// question before the A3 change relies on it: a freshly accepted job is
// running and carries no telemetry record (the accept does not write one);
// the record exists only after the completion — its single writer.
func TestARunningJobWithNoResultYetHasNoTelemetryRow(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// A fresh accept: the row is running, no result yet.
	adm := q.Admit(AdmitInput{Subject: "service:run", Persona: "model-coding", Priority: ptrP(1), NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	if _, out, err := q.Dispatch(&recordingSeam{}); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	if rec, ok, err := q.TelemetryForJob(adm.Job.JobID); err != nil || ok {
		t.Fatalf("telemetry of the running job = %+v ok=%v (%v), want none yet (the row is written by CompleteResult, not the accept)", rec, ok, err)
	}

	// The completion is the row's single writer: after it, the record stands.
	clk.Advance(10 * time.Second)
	ev := wire.Result{JobID: adm.Job.JobID, Payload: json.RawMessage(`{"ok":true}`),
		Timings: costTimings(wire.KVClassCold, 0)}
	if _, err := q.CompleteResult(ev); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if rec, ok, err := q.TelemetryForJob(adm.Job.JobID); err != nil || !ok {
		t.Fatalf("telemetry after the completion = %+v ok=%v (%v), want the stored record (the generated-tokens fact a re-run's progress seam reads)", rec, ok, err)
	}
}
