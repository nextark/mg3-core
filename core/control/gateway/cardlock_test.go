package gateway

// The operator card lock's gateway surface (docs/contracts/gateway.md "Card
// lock"): the three verbs over /v1/card/lock and the overview's queue_lock
// field. The arbiter ENFORCES a lock (its own cardlock_test.go proves the
// gates); this file proves the gateway's read/set/clear door and the queue
// overview's visible word.
//
//   - GET  /v1/card/lock            -> {"locks":[...]} (all cards), "lock": null
//   - GET  /v1/card/lock?card=<id>  -> {"lock": <view>|null} (per card)
//   - POST /v1/card/lock            -> {"lock": {...}}; 400 named codes
//   - DELETE /v1/card/lock?card=<id>-> {"lock": null, "released": <bool>}
//   - GET  /v1/queue                -> queue_lock carries the lock's reason
//     (null when none stands).
//
// Serial: it asserts overview JSON that the queue store also serves.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// lockView is the wire shape of one standing lock (mirrors
// arbiter.CardLockView).
type lockView struct {
	Card      string  `json:"card"`
	Unit      string  `json:"unit"`
	Reason    string  `json:"reason"`
	SinceUnix float64 `json:"since_unix"`
}

// cardLockRouteAnswer mirrors the gateway's cardLockAnswer.
type cardLockRouteAnswer struct {
	Locks    *[]lockView `json:"locks"`
	Lock     *lockView   `json:"lock"`
	Released *bool       `json:"released"`
}

func TestCardLockRouteSetClearAndOverview(t *testing.T) {
	_, s := drainFixture(t)
	const lockCard = "GPU-test"

	// GET all: no locks stand. The answer always carries "lock": null (no
	// omitempty on Lock) and an empty locks list.
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/card/lock", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET all = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var ans cardLockRouteAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatalf("decode GET all: %v: %s", err, rec.Body.String())
	}
	if ans.Locks == nil || len(*ans.Locks) != 0 {
		t.Fatalf("GET all: want empty locks, got %s", rec.Body.String())
	}
	if ans.Lock != nil {
		t.Fatalf("GET all: want lock null, got %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"lock":null`) {
		t.Fatalf("GET all body must carry lock:null: %s", rec.Body.String())
	}

	// POST with a missing field -> 400 missing_field.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/card/lock",
		strings.NewReader(`{"card":"GPU-test","model_key":"chat.t"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST missing reason = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"missing_field"`) {
		t.Fatalf("POST missing reason: want missing_field, got %s", rec.Body.String())
	}

	// POST an unknown card -> 400 unknown_card.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/card/lock",
		strings.NewReader(`{"card":"GPU-nosuch","model_key":"chat.t","reason":"MODEL-Q-LOCK"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST unknown card = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"unknown_card"`) {
		t.Fatalf("POST unknown card: want unknown_card, got %s", rec.Body.String())
	}

	// POST an unknown model -> 400 unknown_model.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/card/lock",
		strings.NewReader(`{"card":"GPU-test","model_key":"no.t","reason":"MODEL-Q-LOCK"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST unknown model = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"unknown_model"`) {
		t.Fatalf("POST unknown model: want unknown_model, got %s", rec.Body.String())
	}

	// POST a malformed body (unknown field) -> 400 invalid_card_lock_request.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/card/lock",
		strings.NewReader(`{"card":"GPU-test","model_key":"chat.t","reason":"MODEL-Q-LOCK","extra":1}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST unknown field = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"invalid_card_lock_request"`) {
		t.Fatalf("POST unknown field: want invalid_card_lock_request, got %s", rec.Body.String())
	}

	// POST a valid lock -> 200 with the standing lock.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/card/lock",
		strings.NewReader(`{"card":"GPU-test","model_key":"chat.t","reason":"MODEL-Q-LOCK"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST lock = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	ans = cardLockRouteAnswer{}
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatalf("decode POST: %v: %s", err, rec.Body.String())
	}
	if ans.Lock == nil || ans.Lock.Card != lockCard || ans.Lock.Unit != "chat.t" ||
		ans.Lock.Reason != "MODEL-Q-LOCK" {
		t.Fatalf("POST lock: want the standing lock, got %s", rec.Body.String())
	}

	// The overview now carries the standing word.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET overview = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"queue_lock":"MODEL-Q-LOCK"`) {
		t.Fatalf("overview: want queue_lock MODEL-Q-LOCK, got %s", rec.Body.String())
	}

	// GET per card -> the lock; GET all -> one lock.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/card/lock?card=GPU-test", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET per card = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	ans = cardLockRouteAnswer{}
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatalf("decode GET per card: %v: %s", err, rec.Body.String())
	}
	if ans.Lock == nil || ans.Lock.Card != lockCard || ans.Lock.Unit != "chat.t" {
		t.Fatalf("GET per card: want the standing lock, got %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/card/lock", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET all with a lock = %d, want 200", rec.Code)
	}
	ans = cardLockRouteAnswer{}
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatalf("decode GET all with a lock: %v: %s", err, rec.Body.String())
	}
	if ans.Locks == nil || len(*ans.Locks) != 1 || (*ans.Locks)[0].Reason != "MODEL-Q-LOCK" {
		t.Fatalf("GET all: want one lock, got %s", rec.Body.String())
	}

	// DELETE without a card -> 400 missing_field; unknown card -> 400 unknown_card.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/card/lock", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE no card = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"missing_field"`) {
		t.Fatalf("DELETE no card: want missing_field, got %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/card/lock?card=GPU-nosuch", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE unknown card = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"unknown_card"`) {
		t.Fatalf("DELETE unknown card: want unknown_card, got %s", rec.Body.String())
	}

	// DELETE the standing lock -> released:true, and the overview is null again.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/card/lock?card=GPU-test", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"released":true`) {
		t.Fatalf("DELETE: want released:true, got %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"queue_lock":null`) {
		t.Fatalf("overview after unlock = %d %s, want queue_lock null", rec.Code, rec.Body.String())
	}

	// DELETE again -> the idempotent released:false (the drain's released
	// semantics: an unlock of an unlocked card is a no-op).
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/card/lock?card=GPU-test", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE twice = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"released":false`) {
		t.Fatalf("DELETE twice: want released:false, got %s", rec.Body.String())
	}

	// GET per card with no lock -> {"lock": null} (not {}).
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/card/lock?card=GPU-test", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET per card unlocked = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"lock":null`) {
		t.Fatalf("GET per card unlocked: want lock:null, got %s", rec.Body.String())
	}
}
