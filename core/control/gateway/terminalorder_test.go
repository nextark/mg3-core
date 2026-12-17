package gateway

// Ruling 2026-11-24 (the terminal-race direction, gateway half): the terminal
// row and its turn-end anchor must be durable BEFORE the entry-free wake. The
// measured symptom was the inverse order — freeEntryJob's q.Wake fired first
// (the entry "freed" for the pumps) while the just-ended turn's anchor was not
// yet written, so a pass woken at the free moment decided against a window that
// did not exist yet, and a long turn (>12s, its accept-anchored keep-ahead
// already lapsed) handed the card to the other session at the turn end's +0s.
//
// The observation point is the queue's OnTerminal hook: it fires inside
// completeWith, AFTER the terminal row + recordTurnEnd (the termMu section)
// and BEFORE the listener's post-CompleteResult entry release. So at the hook
// the post-fix shape reads: the job's chain entry is still occupied and no
// entry-free wake is pending (the release is the sole wake source here). The
// pre-fix shape (freeEntryJob first) reads the opposite — the entry already
// freed and the wake already pending — and this pin fails.

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// terminalOrderFixture is the minimal production-shaped composition for the
// terminal ordering pin: registry + queue (with the OnTerminal observation
// hook) + the stream listener over it (the production terminal path).
type terminalOrderFixture struct {
	q  *queue.Queue
	sl *StreamListener
}

func newTerminalOrderFixture(t *testing.T, onTerminal func(jobID string)) *terminalOrderFixture {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json":    `{"models": {"chat.t": {"id": "chat.t", "path": "/var/lib/mg3/models/chat.t.gguf", "quantization": "Q6_K_M", "context": 4096, "kv_type": "Q8_K", "size_bytes": 1000}}}`,
		"cards.json":     `{"cards": [{"uuid": "GPU-test", "bdf": "00000000:01:00.0", "vram_floor_mb": 3000, "resident_lane": "chat.t", "resident_model_key": "chat.t"}], "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json":  `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"], "model": "chat.t", "card_chain": ["GPU-test"], "default_priority": 3}]}`,
		"launchers.json": `{"model-o-chat": {}}`,
	}
	for name, body := range files {
		if err := writeFile(filepath.Join(dir, name), body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk, OnTerminal: onTerminal})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	sl, err := NewStreamListener(q, StreamOptions{GenStorePath: filepath.Join(dir, "generations.sqlite3"), Conn: unboundListener{}, Clock: clk})
	if err != nil {
		t.Fatalf("NewStreamListener: %v", err)
	}
	t.Cleanup(sl.Stop)
	return &terminalOrderFixture{q: q, sl: sl}
}

// TestTerminalRowAndAnchorPrecedeTheEntryFreeWake pins the write-before-signal
// order of complete(): at the OnTerminal hook (inside completeWith, after the
// terminal row + turn-end anchor) the job's chain entry is still occupied and
// no entry-free wake is pending; only after complete() returns is the entry
// freed and the wake fired. Pre-fix (freeEntryJob first) the hook observed the
// entry already freed and the wake already pending — the woken pass decided
// against a not-yet-written anchor (the measured +0s handoff on long turns).
func TestTerminalRowAndAnchorPrecedeTheEntryFreeWake(t *testing.T) {
	t.Parallel()
	var jobID string
	var atHookBusy, atHookWake bool
	var wake <-chan struct{}
	var f *terminalOrderFixture
	f = newTerminalOrderFixture(t, func(id string) {
		if id != jobID {
			return
		}
		f.sl.entryMu.Lock()
		atHookBusy = f.sl.entryOf[jobID] == "GPU-test"
		f.sl.entryMu.Unlock()
		select {
		case <-wake:
			atHookWake = true
		default:
			atHookWake = false
		}
	})

	adm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	if _, out, err := f.q.Dispatch(acceptSeam{}); err != nil || out != queue.OfferAccepted {
		t.Fatalf("Dispatch = (%v,%v), want accepted", out, err)
	}
	jobID = adm.Job.JobID
	wake = f.q.RegisterWake()
	f.sl.markEntryBusy("GPU-test", jobID)

	// The production terminal path: the execution side's job.result for a
	// finished turn (a chat.completion body with a finish reason).
	ev := wire.Result{JobID: jobID,
		Payload: json.RawMessage(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"x"}}]}`)}
	f.sl.complete(ev)

	// The hook's observation (post-fix): the terminal row + anchor are
	// durable while the entry is still occupied and the wake has not fired —
	// the release (the wake's source) runs after completeWith returned.
	if !atHookBusy {
		t.Fatalf("at the terminal hook the entry = free, want STILL OCCUPIED (the write-before-signal order: the release — the wake's source — runs after the terminal write + anchor; pre-fix freeEntryJob ran first and freed the entry before the anchor existed)")
	}
	if atHookWake {
		t.Fatalf("at the terminal hook the entry-free wake = already fired, want none yet (a wake fired before the anchor is the measured race: the woken pass decided against a not-yet-written window)")
	}
	// After complete(): the entry is freed and the wake fired exactly once
	// (the coalescing channel holds one token — the freed entry makes queued
	// work dispatchable now, not at the next poll).
	f.sl.entryMu.Lock()
	freed := len(f.sl.busy) == 0
	f.sl.entryMu.Unlock()
	if !freed {
		t.Fatalf("after complete the entry = still busy, want freed (INV-queue-15: the run reached a terminal result)")
	}
	select {
	case <-wake:
	default:
		t.Fatalf("after complete the entry-free wake = not fired, want fired (the freed entry makes queued work dispatchable now, not at the next poll)")
	}
	select {
	case <-wake:
		t.Fatalf("the entry-free wake fired more than once for one terminal (the wake is coalescing: one token)")
	default:
	}
}
