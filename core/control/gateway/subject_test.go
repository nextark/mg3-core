package gateway

// The chat body's `subject` (the queue's Subject, an opaque caller label
// carried through untouched — routing/display only) lands on the durable
// queue row and is revealed by the queue-rows read: the queue viewer shows
// the CALLER, not the model alias the persona names (2026-11-24). The
// stored payload keeps the raw body verbatim (INV-gateway-5 binds the raw
// bytes), so decoding the field adds nothing to the identity digest.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSubjectLandsOnTheQueueRow proves the pass-through end to end: a body
// that declares `subject` admits a row whose durable Subject is that label
// (a non-declaring body keeps the absent label, never a lie).
func TestSubjectLandsOnTheQueueRow(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	f.s.cancelSink = func(string, string) error { return nil }

	declare := func(subject string) string {
		body := `{"model":"chat.t","messages":[{"role":"user","content":"x"}]`
		if subject != "" {
			body += `,"subject":"` + subject + `"`
		}
		body += `}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions/async",
			strings.NewReader(body))
		rec := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("admit %q = http %d, want 202 (%s)", subject, rec.Code, rec.Body.String())
		}
		var receipt struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &receipt); err != nil {
			t.Fatalf("receipt: %v", err)
		}
		return receipt.JobID
	}

	declared := declare("panel:card-a-q6")
	j, err := f.q.Get(declared)
	if err != nil {
		t.Fatalf("Get(%s): %v", declared, err)
	}
	if j.Subject != "panel:card-a-q6" {
		t.Errorf("declared row Subject = %q, want %q (the label is carried through untouched)", j.Subject, "panel:card-a-q6")
	}

	absent := declare("")
	j2, err := f.q.Get(absent)
	if err != nil {
		t.Fatalf("Get(%s): %v", absent, err)
	}
	if j2.Subject != "" {
		t.Errorf("non-declaring row Subject = %q, want absent (empty)", j2.Subject)
	}
}
