package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/nextark/mg3-core/core/control/queue"
)

// cancelAnswer is the part of a cancel answer the contract pins: the status
// read's `status`, or the error envelope's flat `upstream_code`.
type cancelAnswer struct {
	Status   string `json:"status"`
	Upstream string `json:"upstream_code"`
}

// cancelVia posts a caller's cancel for one id through the live router.
func cancelVia(f *clearFixture, id string) (int, cancelAnswer) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/jobs/"+id+"/cancel", nil))
	var a cancelAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		f.t.Fatalf("cancel %s: body %q: %v", id, rec.Body.String(), err)
	}
	return rec.Code, a
}

// TestCancelRouteWithdrawsByState pins the caller's cancel
// (docs/contracts/gateway.md "Job cancel"): a queued job is cancelled in place
// and its generation is final, a running one keeps running until the
// execution plane's cancelled result lands, both carry the caller's reason to
// the execution plane, a repeat answers the terminal unchanged and sends
// nothing, and an unknown id is absent.
func TestCancelRouteWithdrawsByState(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	var sent []string
	f.s.cancelSink = func(jobID, reason string) error {
		sent = append(sent, jobID+"|"+reason)
		return nil
	}
	running, runningGen := f.runningJob(false)
	queued := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if queued.Error != nil {
		t.Fatalf("Admit queued: %v", queued.Error)
	}
	qid := queued.Job.JobID
	now := float64(f.clk.now.Unix())
	if err := f.sl.gen.upsert(Generation{GenID: qid, QueueJobID: qid, Persona: "chat.t",
		State: "admitted", Owner: qid, CreatedTS: now, UpdatedTS: now}, now); err != nil {
		t.Fatalf("gen upsert: %v", err)
	}

	if code, a := cancelVia(f, qid); code != http.StatusOK || a.Status != "cancelled" {
		t.Fatalf("queued cancel = (%d,%q), want 200 cancelled", code, a.Status)
	}
	if g, ok := f.sl.GenerationState(qid); !ok || !g.Terminal {
		t.Errorf("queued job's generation = (%+v,%v), want terminal: a deliberate cancel never resumes", g, ok)
	}
	if code, a := cancelVia(f, running); code != http.StatusOK || a.Status != "running" {
		t.Fatalf("running cancel = (%d,%q), want 200 running until the positive release", code, a.Status)
	}
	if g, ok := f.sl.GenerationState(runningGen); !ok || g.Terminal {
		t.Errorf("running job's generation = (%+v,%v), want live until its cancelled result", g, ok)
	}
	if want := []string{qid + "|" + cancelReasonCaller, running + "|" + cancelReasonCaller}; !reflect.DeepEqual(sent, want) {
		t.Errorf("cancel requests = %v, want %v", sent, want)
	}

	if code, a := cancelVia(f, qid); code != http.StatusOK || a.Status != "cancelled" || len(sent) != 2 {
		t.Errorf("repeat cancel = (%d,%q) with %d requests, want the terminal unchanged and nothing sent", code, a.Status, len(sent))
	}
	if code, a := cancelVia(f, "async-v1-unknown"); code != http.StatusNotFound || a.Status != "not_found" {
		t.Errorf("unknown cancel = (%d,%q), want 404 not_found", code, a.Status)
	}
}

// TestCancelRouteReportsUndeliveredAbort: an abort the execution plane never
// received is a 503 naming it, and the row keeps running (never a quiet 200).
func TestCancelRouteReportsUndeliveredAbort(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	f.s.cancelSink = func(string, string) error { return errors.New("execution plane unreachable") }
	running, _ := f.runningJob(false)

	if code, a := cancelVia(f, running); code != http.StatusServiceUnavailable || a.Upstream != "cancel_not_delivered" {
		t.Fatalf("undelivered cancel = (%d,%q), want 503 cancel_not_delivered", code, a.Upstream)
	}
	if j, err := f.q.Get(running); err != nil || j.Status != queue.StatusRunning {
		t.Errorf("row = (%v,%v), want running", j, err)
	}
}
