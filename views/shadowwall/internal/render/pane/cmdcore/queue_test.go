package cmdcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// A row names who the job is for, its priority band and its card; the routing
// capability (llm.chat) is no part of it. Absent fields are absences: they render as
// designed empties at the pane.
func TestMapQueueRowColumns(t *testing.T) {
	t.Parallel()
	const now = 1_000_000.0
	cases := []struct {
		name  string
		item  state.QueueItem
		wantW string
		wantP string
	}{
		{"queued caller", state.QueueItem{Subject: "root", Capability: "llm.chat", Priority: 1}, "root", "P1"},
		{"no caller", state.QueueItem{Capability: "llm.chat", Priority: 3}, "", "P3"},
		{"the declared caller wins the persona", state.QueueItem{Subject: "council:model-a-q6", Persona: "model-a-q6", Running: true, Priority: 5}, "council:model-a-q6", "P5"},
		{"no caller falls back to the persona", state.QueueItem{Persona: "root-work", Running: true, Priority: 5}, "root-work", "P5"},
		{"running without persona", state.QueueItem{Subject: "worker", Card: "card-b", Running: true, Priority: 1}, "worker", "P1"},
		{"no caller and no persona is a designed empty", state.QueueItem{Running: true, Priority: 1}, "", "P1"},
		{"priority clamps high", state.QueueItem{Subject: "root", Priority: 9}, "root", "P5"},
		{"priority absent", state.QueueItem{Subject: "root"}, "root", ""},
	}
	for _, tc := range cases {
		got := MapQueueRow(tc.item, now)
		if got.Who != tc.wantW || got.Priority != tc.wantP {
			t.Errorf("%s: who %q prio %q, want %q %q", tc.name, got.Who, got.Priority, tc.wantW, tc.wantP)
		}
		if got.Card != strings.ToUpper(tc.item.Card) {
			t.Errorf("%s: card = %q", tc.name, got.Card)
		}
	}
}

// Every row says who it is for: the declared caller (subject) wins the persona
// (2026-11-24 flip: a job that declares a caller label IS that caller — the
// council lanes pin persona=model, so the persona there is a model alias),
// and a row with no declared label falls back to its persona (2026-11-17: the
// gateway carries the persona on waiting rows too; the wall's waiting rows
// read "—" before that).
func TestMapQueueRowSaysWhoWaits(t *testing.T) {
	t.Parallel()
	declared := MapQueueRow(state.QueueItem{Persona: "MG3", Subject: "coder", Priority: 1, QueuedAt: 5}, 10)
	if declared.Who != "coder" || declared.Running {
		t.Fatalf("a waiting row that declares a caller shows the caller, got %q running=%v", declared.Who, declared.Running)
	}
	fallback := MapQueueRow(state.QueueItem{Persona: "MG3", Priority: 1, QueuedAt: 5}, 10)
	if fallback.Who != "MG3" {
		t.Fatalf("a row with no declared caller shows its persona, got %q", fallback.Who)
	}
}

// Ages: running rows age from started_ts, queued rows from queued_ts; a missing
// timestamp is absence (AgeS < 0), never a zero age.
func TestMapQueueRowAges(t *testing.T) {
	t.Parallel()
	const now = 1_000_000.0
	r := MapQueueRow(state.QueueItem{Subject: "coder", Running: true, StartedAt: now - 95}, now)
	if r.AgeS < 94.9 || r.AgeS > 95.1 {
		t.Errorf("running age = %v, want ~95", r.AgeS)
	}
	q := MapQueueRow(state.QueueItem{Subject: "root", QueuedAt: now - 240}, now)
	if q.AgeS < 239.9 || q.AgeS > 240.1 {
		t.Errorf("queued age = %v, want ~240", q.AgeS)
	}
	if a := MapQueueRow(state.QueueItem{Subject: "root"}, now); a.AgeS >= 0 {
		t.Errorf("absent timestamps must read as absence, got age %v", a.AgeS)
	}
}

// The running jobs come first whatever order the gateway listed them in; the
// state column names WHERE the job is (operator 2026-12-15: "show there what
// model it routed to", NOT the word "RUNNING"): a running row's state is the model
// it routed to (or the card when the gateway reported none), a finished ghost's is
// GRACE, a waiting row's is its hold word or WAITING. A running row's who column
// carries the persona/subject; a waiting row's who carries the persona/subject.
func TestComposeQueueRowsRunningFirst(t *testing.T) {
	t.Parallel()
	k := NewCore("c", nil, nil)
	k.clock = time.Unix(1000, 0)
	k.queue = []state.QueueItem{
		{JobID: "w1", Priority: 4, QueuedAt: 900, Hold: "unreachable", HoldOn: "card-c"},
		{JobID: "r1", Priority: 5, Running: true, Persona: "root-work", Card: "card-c", StartedAt: 800},
		{JobID: "w2", Priority: 4, QueuedAt: 950},
		{JobID: "r2", Priority: 2, Running: true, Persona: "guard", Card: "card-a", Model: "model-a-35b", StartedAt: 990},
	}
	k.composeQueueRows()
	// Running rows keep the gateway's order (r1 before r2). The state column is the
	// model it routed to (r2) or the card when the gateway reported none (r1's
	// entry); the who column keeps the persona. The waiting ones read the hold the
	// queue names or WAITING.
	wantState := []string{"CARD-C", "MODEL-A-35B", "CARD-C OFFLINE", "WAITING"}
	if len(k.qrows) != len(wantState) {
		t.Fatalf("rows = %+v", k.qrows)
	}
	for i, w := range wantState {
		if k.qrows[i].state != w {
			t.Errorf("row %d state = %q, want %q", i, k.qrows[i].state, w)
		}
	}
	// A running row's who is its persona (the model is the state); a waiting row's
	// who is the persona/subject or the designed empty.
	if k.qrows[0].who != "root-work" || k.qrows[1].who != "guard" || k.qrows[2].who != "—" {
		t.Errorf("who = %q %q %q", k.qrows[0].who, k.qrows[1].who, k.qrows[2].who)
	}
}

// Every hold the queue's rows read can carry (shared/spec/job-queue-rows.json)
// has words on the wall. An unknown word still shows as itself, so a hold the
// core adds is visible at once; this holds the wall to giving it plain words.
func TestEveryHoldOfTheRowsReadHasWallWords(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "shared", "spec", "job-queue-rows.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	holds := spec.Defs["QueueRow"].Properties["hold"].Enum
	if len(holds) < 2 {
		t.Fatalf("the rows spec names %d holds; the test reads the wrong place", len(holds))
	}
	for _, hold := range holds {
		words := holdWords(hold, "card-c")
		if hold == "" {
			if words != "" {
				t.Errorf("no hold reads %q, want nothing", words)
			}
			continue
		}
		if words == "" || words == strings.ToUpper(hold) {
			t.Errorf("hold %q reads %q on the wall: it has no plain words", hold, words)
		}
	}
}
