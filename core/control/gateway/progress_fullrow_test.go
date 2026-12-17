package gateway

// A3 (2026-11-25): the overview makes no full-row
// read for a running job. displayFacts.Progress (the production facts seam
// behind the estimator's "generated so far") used to fetch the job's full
// row — payload, error and result blobs — only to test Status; one per
// running job per view (K5, "a big read for a small answer"). It now reads
// only the stored generation record (TelemetryForJob), which for a
// re-started running job is the record of its previous generation (the
// telemetry row is written by CompleteResult at the finish and outlives the
// job row's restart).
//
// The pin drives the real route (GET /v1/queue) against the fixture's real
// queue and counts the store's full-row reads (Queue.FullRowReads, the
// findByID count): the request must make none. It fails on the old code,
// where the running job's Progress call paid for its row's blobs. The K7
// fact (a running job with no result yet has no telemetry row of its own)
// is proved at the queue package (TestARunningJobWithNoResultYetHasNoTelemetryRow).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

func TestOverviewMakesNoFullRowReadForARunningJob(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	clk := f.clk

	// A completed generation of one job: its telemetry row (the stored
	// generated-tokens fact) is written by the completion.
	prev := f.q.Admit(queue.AdmitInput{Subject: "service:prev", Persona: "chat.t"})
	if prev.Error != nil {
		f.t.Fatalf("admit prev: %v", prev.Error)
	}
	if _, out, err := f.q.Dispatch(acceptSeam{}); err != nil || out != queue.OfferAccepted {
		f.t.Fatalf("dispatch prev: out=%v err=%v", out, err)
	}
	clk.advance(10 * time.Second)
	ev := wire.Result{JobID: prev.Job.JobID, Payload: json.RawMessage(`{"ok":true}`),
		Timings: &wire.Timings{PromptTokens: 100, GeneratedTokens: 40,
			KVClassAtStart: wire.KVClassCold, Model: "chat.t", Card: "GPU-test",
			DecodeTPS: 40, SwitchMs: 2000, PrefillTPS: 50}}
	if _, err := f.q.CompleteResult(ev); err != nil {
		f.t.Fatalf("complete prev: %v", err)
	}

	// The running job: a fresh accept, running, no result yet (its own
	// telemetry row does not exist yet — K7). Its Progress seam is
	// exercised by the view (the card window asks the occupant's duration),
	// and it must not pay for the row's blobs.
	run := f.q.Admit(queue.AdmitInput{Subject: "service:run", Persona: "chat.t"})
	if run.Error != nil {
		f.t.Fatalf("admit run: %v", run.Error)
	}
	if _, out, err := f.q.Dispatch(acceptSeam{}); err != nil || out != queue.OfferAccepted {
		f.t.Fatalf("dispatch run: out=%v err=%v", out, err)
	}
	if rec, ok, err := f.q.TelemetryForJob(run.Job.JobID); err != nil || ok {
		f.t.Fatalf("telemetry of the running job = %+v ok=%v (%v), want none yet (K7: the row is written by the completion)", rec, ok, err)
	}
	f.q.Admit(queue.AdmitInput{Subject: "service:queued", Persona: "chat.t"})

	base := f.q.FullRowReads()
	rec := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue", nil))
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET /v1/queue = http %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		RunningJobID string `json:"running_job_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		f.t.Fatalf("overview body: %v", err)
	}
	if body.RunningJobID != run.Job.JobID {
		f.t.Fatalf("overview running_job_id = %q, want %q (the running job)", body.RunningJobID, run.Job.JobID)
	}
	if n := f.q.FullRowReads() - base; n != 0 {
		f.t.Fatalf("the overview made %d full-row read(s) (the row with its blobs) for the running job, want 0 — the Progress seam must read the generation record only", n)
	}
}
