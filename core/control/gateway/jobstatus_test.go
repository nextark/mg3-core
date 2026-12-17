package gateway

// Job-status `resumed_as` surfacing (display-only recovery, additive): a poll
// of an interrupted generation names its durable successor id so client
// wrappers follow the live run instead of polling the cancelled corpse. This
// file pins ONLY the additive read — INV-gateway-8 (the durable interruption +
// deterministic successor) and the ESC contract (cancel-on-disconnect,
// operator law 2026-10-30) are unchanged and unpinned here.
//
//   (a) interrupted generation + successor + cancelled row -> resumed_as present;
//   (b) no successor minted -> the member is ABSENT (omitempty, never a lie);
//   (c) unknown id -> the minimal not_found body is byte-unchanged;
//   (d) a reattached generation's self-referencing successor marker is not a
//       pointer to follow -> never surfaced (no poll loop).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/control/queue"
)

// jobStatusGet polls GET /v1/jobs/{id} through the status handler and returns
// the HTTP code, the raw body and the parsed JSON object.
func jobStatusGet(t *testing.T, s *Server, id string) (int, string, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleJobStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/jobs/"+id, nil))
	body := rec.Body.Bytes()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("status body is not a JSON object: %v (%s)", err, body)
	}
	return rec.Code, string(body), m
}

// admitGen admits one queued chat job and binds its generation row in the
// production first-admit shape (the generation id IS the queue job id,
// admission.go's mint; writes go through the same store methods production
// uses). It returns the shared id.
func admitGen(t *testing.T, f *clearFixture, state, successor string) string {
	t.Helper()
	adm := f.q.Admit(queue.AdmitInput{
		Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	now := float64(f.clk.now.Unix())
	if err := f.s.gen.upsert(Generation{
		GenID: adm.Job.JobID, QueueJobID: adm.Job.JobID, Persona: "chat.t",
		State: state, SuccessorID: successor, CreatedTS: now, UpdatedTS: now,
	}, now); err != nil {
		t.Fatalf("gen upsert: %v", err)
	}
	return adm.Job.JobID
}

// (a) The gap fix: an interrupted generation with a minted successor, its
// queue row cancelled by the disconnect, surfaces `resumed_as` — and every
// pre-existing field keeps its shape.
func TestJobStatusSurfacesResumedAsOnInterruptedGeneration(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	f.s.cancelSink = func(jobID, reason string) error { return nil }

	jobID := admitGen(t, f, "admitted", "")
	now := float64(f.clk.now.Unix())
	// The disconnect-cancel pair exactly as the wait path records it
	// (admission.go: requestJobCancel then markInterrupted).
	f.s.requestJobCancel(jobID, cancelReasonClientGone)
	if err := f.s.gen.markInterrupted(jobID, "itest-successor-1", now); err != nil {
		t.Fatalf("markInterrupted: %v", err)
	}
	if j, err := f.q.Get(jobID); err != nil || j.Status != queue.StatusCancelled {
		t.Fatalf("queue row = (%v,%v), want cancelled", j, err)
	}

	code, body, m := jobStatusGet(t, f.s, jobID)
	if code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200 (%s)", code, body)
	}
	if m["resumed_as"] != "itest-successor-1" {
		t.Fatalf("resumed_as = %v, want itest-successor-1 (%s)", m["resumed_as"], body)
	}
	if !strings.Contains(body, `"resumed_as":"itest-successor-1"`) {
		t.Fatalf("wire key missing from body: %s", body)
	}
	if m["status"] != "cancelled" || m["job_id"] != jobID {
		t.Fatalf("status/job_id = %v/%v, want cancelled/%s (%s)", m["status"], m["job_id"], jobID, body)
	}
	for _, k := range []string{"priority", "queue", "execution"} {
		if _, ok := m[k]; !ok {
			t.Errorf("unchanged field %q missing: %s", k, body)
		}
	}
}

// (b) omitempty proven at the wire: a generation with no minted successor
// carries NO resumed_as key at all — even in the interrupted state the member
// never fabricates a pointer.
func TestJobStatusOmitsResumedAsWithoutSuccessor(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	jobID := admitGen(t, f, "interrupted", "")

	code, body, m := jobStatusGet(t, f.s, jobID)
	if code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200 (%s)", code, body)
	}
	if _, ok := m["resumed_as"]; ok {
		t.Fatalf("resumed_as present with no successor minted: %s", body)
	}
	if strings.Contains(body, "resumed_as") {
		t.Fatalf("resumed_as key leaked into body: %s", body)
	}
	if m["status"] != "queued" || m["job_id"] != jobID {
		t.Fatalf("status/job_id = %v/%v, want queued/%s (%s)", m["status"], m["job_id"], jobID, body)
	}
}

// (c) The unknown-id read is byte-unchanged: HTTP 200 present-but-absent with
// the minimal {status, job_id} body — no priority, no resumed_as.
func TestJobStatusNotFoundMinimalBodyUnchanged(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)

	code, body, m := jobStatusGet(t, f.s, "itest-no-such-id")
	if code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200 present-but-absent (%s)", code, body)
	}
	if m["status"] != "not_found" || m["job_id"] != "itest-no-such-id" {
		t.Fatalf("not_found body = %s", body)
	}
	if len(m) != 2 {
		t.Fatalf("not_found body is not the minimal {status, job_id} read: %s", body)
	}
}

// (d) The self-reference guard: the resume path's successor row (stream.go
// handleResume) stores its OWN id as its successor marker. Surfacing it would
// make a wrapper follow resumed_as to the very id it is polling — the
// corpse-poll loop in a new disguise.
func TestJobStatusOmitsReattachedSelfSuccessor(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	adm := f.q.Admit(queue.AdmitInput{
		Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	now := float64(f.clk.now.Unix())
	succ := "itest-successor-1"
	if err := f.s.gen.upsert(Generation{
		GenID: succ, QueueJobID: adm.Job.JobID, Persona: "chat.t",
		State: "reattached", Owner: succ, SuccessorID: succ,
		CreatedTS: now, UpdatedTS: now,
	}, now); err != nil {
		t.Fatalf("gen upsert: %v", err)
	}

	code, body, m := jobStatusGet(t, f.s, succ)
	if code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200 (%s)", code, body)
	}
	if _, ok := m["resumed_as"]; ok || strings.Contains(body, "resumed_as") {
		t.Fatalf("self-referencing successor surfaced as resumed_as: %s", body)
	}
	if m["status"] != "queued" || m["job_id"] != adm.Job.JobID {
		t.Fatalf("status/job_id = %v/%v, want queued/%s (%s)",
			m["status"], m["job_id"], adm.Job.JobID, body)
	}
}
