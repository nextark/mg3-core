package gateway

// The deploy drain surface's journal (INV-queue-24): every POST and DELETE
// journal-lines an entry line and an outcome line with the queue call's
// elapsed_ms. A freeze POST or a named DELETE that times out or fails leaves no
// record without these lines, and the cause then stays unproven — the entry
// line is what a hang inside the queue names itself by (received, never
// returned), and the outcome line names the rest (a start, a refusal with the
// queue's code, an error, or a named release's released true/false). GET stays
// line-free (the deploy tooling polls it; a line per poll is journal noise).
//
// Serial: the test captures the process log (the standard logger is
// process-global).

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
)

// drainFixture builds the smallest registry/queue/arbiter/server set the drain
// route needs: one governed card, one chat persona, a fake clock.
func drainFixture(t *testing.T) (*queue.Queue, *Server) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {"chat.t": {"id": "chat.t",
			"path": "/var/lib/mg3/models/chat.t.gguf", "quantization": "Q6_K_M",
			"context": 4096, "kv_type": "Q8_K", "size_bytes": 1000}}}`,
		"cards.json": `{"cards": [{"uuid": "GPU-test", "bdf": "00000000:01:00.0",
			"vram_floor_mb": 3000, "resident_lane": "chat.t", "resident_model_key": "chat.t",
			"refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200}],
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"],
			"model": "chat.t", "card_chain": ["GPU-test"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := writeFile(dir+"/"+name, body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: dir + "/queue.sqlite3", Clock: clk})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	arb, err := arbiter.New(reg, reg.Cards(), dir+"/arbiter.sqlite3", stubVRAM{})
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	s, err := New(reg, q, arb, Options{
		GenStorePath: dir + "/generations.sqlite3",
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return q, s
}

// TestQueueDrainJournalLinesEveryOutcome pins the entry+outcome pair on every
// write verb: a POST freeze, a refused POST under the freeze, a DELETE naming
// another reason (409), a DELETE naming the freeze's reason (released=true), a
// DELETE with nothing standing (released=false), and GET asserted line-free.
func TestQueueDrainJournalLinesEveryOutcome(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() { log.SetOutput(oldOut) })

	_, s := drainFixture(t)

	// POST freeze -> an entry line and a start line (the queue's own
	// "queue_drain start" line appears too; the gateway lines are the ones
	// this test pins). The entry line is what a HANG in the queue names
	// itself by: received, never returned.
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/queue/drain",
		strings.NewReader(`{"until_unix": 1730000600, "reason": "deploy X", "freeze_all": true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST freeze = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	assertJournalLine(t, &buf, `queue_drain method=POST reason="deploy X" freeze_all=true until=`)
	assertJournalOrdered(t, &buf, `method=POST reason="deploy X" freeze_all=true until=`, `method=POST reason="deploy X" freeze_all=true outcome=start `)
	buf.Reset()

	// POST drain under the freeze -> a refused line (the queue refuses in
	// memory; without this line the refusal was invisible).
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/queue/drain",
		strings.NewReader(`{"until_unix": 1730000600, "reason": "deploy Y"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST drain under freeze = %d, want 400", rec.Code)
	}
	assertJournalLine(t, &buf, `queue_drain method=POST reason="deploy Y" freeze_all=false outcome=refused code=drain_freeze_active `)
	buf.Reset()

	// DELETE naming ANOTHER reason -> 409 and an error line (previously a
	// silent refusal path at the queue, now journaled at the route).
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/queue/drain?reason=deploy%20Y", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE other reason = %d, want 409", rec.Code)
	}
	assertJournalLine(t, &buf, `queue_drain method=DELETE reason="deploy Y" outcome=error `)
	buf.Reset()

	// DELETE naming the freeze's reason -> released=true line.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/queue/drain?reason=deploy%20X", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"released":true`) {
		t.Fatalf("DELETE own reason = %d %s, want 200 released=true", rec.Code, rec.Body.String())
	}
	assertJournalLine(t, &buf, `queue_drain method=DELETE reason="deploy X" released=true `)
	buf.Reset()

	// DELETE naming a reason with nothing standing -> released=false line
	// (a named release that found nothing).
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/queue/drain?reason=deploy%20X", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"released":false`) {
		t.Fatalf("DELETE with nothing standing = %d %s, want 200 released=false", rec.Code, rec.Body.String())
	}
	assertJournalLine(t, &buf, `queue_drain method=DELETE reason="deploy X" released=false `)
	buf.Reset()

	// GET stays line-free (the deploy tooling polls it; a line per poll would
	// be journal noise) — and a second GET is the proof.
	for i := 0; i < 2; i++ {
		rec = httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/queue/drain", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET = %d, want 200", rec.Code)
		}
	}
	if strings.Contains(buf.String(), "queue_drain method=") {
		t.Fatalf("GET left journal lines (it must stay line-free): %s", buf.String())
	}
}

// assertJournalLine fails the test unless the captured log contains a line
// holding the needle.
func assertJournalLine(t *testing.T, buf *bytes.Buffer, needle string) {
	t.Helper()
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, needle) {
			return
		}
	}
	t.Fatalf("journal has no line %q; got:\n%s", needle, buf.String())
}

// assertJournalOrdered fails the test unless the journal holds a first line and
// a second line both carrying their needles, first before second (the entry
// line always precedes the request's outcome line).
func assertJournalOrdered(t *testing.T, buf *bytes.Buffer, first, second string) {
	t.Helper()
	idx := -1
	lines := strings.Split(buf.String(), "\n")
	for i, line := range lines {
		if idx < 0 && strings.Contains(line, first) {
			idx = i
		} else if idx >= 0 && strings.Contains(line, second) {
			return
		}
	}
	t.Fatalf("journal has no line %q after a line %q; got:\n%s", second, first, buf.String())
}
