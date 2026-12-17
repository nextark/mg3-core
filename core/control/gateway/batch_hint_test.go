package gateway

// The chat ingress's `batch` object (R3, docs/BATCH_RELEASE_PLAN.md item 4,
// O33): the caller's hint that more of its calls for the same model are
// coming. The admission parses and validates its shape (a named 400, never a
// silent drop — a dropped `more: true` would quietly make the R2 rule apply
// at the job boundary where the caller expected its model to stay warm for
// the gap); the body keeps the key verbatim in the admitted payload, which
// the execution plane's lease acquire reads back (wire.LeaseAcquire.Batch,
// the arbiter's more-gap input). The grammar's one owner is the wire's
// (wire.ValidBatchID — the id is display/log only, never keyed on).

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func batchBody(t *testing.T, batch string) map[string]json.RawMessage {
	t.Helper()
	raw := `{"messages": [{"role": "user", "content": "hi"}]}`
	if batch != "" {
		raw = `{"messages": [{"role": "user", "content": "hi"}], "batch": ` + batch + `}`
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return obj
}

func TestDecodeBatchHint(t *testing.T) {
	t.Parallel()
	t.Run("absent is a no-hint", func(t *testing.T) {
		b, ok := decodeBatchHint(httptest.NewRecorder(), batchBody(t, ""))
		if !ok || b.More || b.ID != "" {
			t.Fatalf("absent batch = %+v ok=%v, want the no-hint default", b, ok)
		}
	})
	t.Run("a well-shaped hint parses", func(t *testing.T) {
		b, ok := decodeBatchHint(httptest.NewRecorder(), batchBody(t, `{"id": "persona-a-mv-104125", "more": true}`))
		if !ok {
			t.Fatal("a well-shaped batch hint was rejected")
		}
		if b.ID != "persona-a-mv-104125" || !b.More {
			t.Fatalf("parsed batch = %+v, want the caller's hint", b)
		}
		// A hint that says no-more parses the same (R2 at the job
		// boundary — but it is the CALLER'S explicit choice, not a drop).
		b2, ok := decodeBatchHint(httptest.NewRecorder(), batchBody(t, `{"more": false}`))
		if !ok || b2.More || b2.ID != "" {
			t.Fatalf("a more:false hint = %+v ok=%v, want no-hint", b2, ok)
		}
	})
	t.Run("a wrong shape is the named rejection", func(t *testing.T) {
		for _, shape := range []string{
			`"persona-a-mv"`,            // a string where the object goes
			`{"id": 7}`,              // a non-string id
			`{"id": "a b"}`,          // an out-of-grammar id (the wire's grammar)
			`{"more": "yes"}`,        // a non-boolean more
			`{"id": "x", "next": 1}`, // a third key (the object is closed)
		} {
			rec := httptest.NewRecorder()
			if _, ok := decodeBatchHint(rec, batchBody(t, shape)); ok {
				t.Errorf("shape %s parsed: a wrong shape is a named 400, never a silent drop", shape)
			}
			body := rec.Body.String()
			if !(strings.Contains(body, "invalid_batch") || strings.Contains(body, "invalid_batch_id")) {
				t.Errorf("shape %s rejection = %s, want the named 400", shape, body)
			}
		}
	})
}
