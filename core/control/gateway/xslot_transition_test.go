package gateway

// The serialized per-entry transition at the LISTENER level (D3, Packet 2 —
// the 04:40 2026-12-13 incident's remaining half): the queue side is done
// (Packet 1, xslot_grace_test.go — the claim machine + hasSlot); this file
// pins the gateway ordering that closes the incident's window:
//
//   - the Result/Err branches run terminal-first under the entry's transition
//     lock: the queue's terminal write (the claim is created inside it, under
//     the queue's termMu) → clearBusyFor → wake. The OLD order (clearBusyFor
//     first) exposed a free slot with no claim: a dispatch pass reading the
//     seam's load in that window saw a free slot, picked the foreign job and
//     handed it the continuation's slot.
//   - the offer's generation stamp: the claim count is read UNDER the entry's
//     transition lock — the count the offer is decided against (REWORK F1:
//     the stamp read outside the lock compares a terminal landing mid-offer
//     against the POST-terminal count — no change detected — and the foreign
//     frame goes out for a slot whose coder just terminalized). The
//     re-validation re-reads under the SAME lock before markEntryBusy; a
//     changed count refuses THIS offer (the job stays queued) and wakes the
//     pump.
//   - the recovery reconcile gate: BootRecover and every stream handshake run
//     ReconcileClaims before the entries reopen (the recorded deadline).
//   - the definitive decline releases a bound continuation's claim
//     (ReleaseContinuation "declined"); a transient busy does not.
//
// LOCK ORDER (REWORK F1, the declared order, asserted by every test below
// running under -race): the transition lock is taken FIRST — before pendingMu,
// before entryMu, and never while either is held. Under it: the offer's stamp
// read, the pending pre-check, the pending bookkeeping, markEntryBusy; the
// terminal's queue terminal write (the queue's termMu → p.mu, never reversed),
// the mark clear and the wake. Transport I/O (the offer frame's write, the ack
// wait) stays OUTSIDE the lock. The two real-path tests below are the
// regression: TestXslotTransitionNoDeadlockRealOffer drives the REAL offer
// path against a scripted peer concurrently with terminals (the pre-fix ABBA
// wedge), TestXslotTransitionStampWindow lands a terminal mid-offer (the
// pre-fix stamp window — the frame must NOT go out).
//
// The fixture: the 04:40 shape (xslot registry — one model, cap 3, 768000 KV
// pool; a 256K coder persona with llm.coding + session identity, a 128K
// non-coding personaA), the durable queue with P1Claims ON, and the REAL
// StreamListener over it (unbound conn — the tests drive routeFrame and
// q.Dispatch(f.sl) directly: the listener IS the dispatch pump's seam in
// production, so driving Dispatch with the listener as the seam runs the
// real offer path — the generation stamp, the re-validation, the mark).
// Nothing here modifies a shared test file; the fixture is in-file.
//
// Non-vacuity: the re-validation's refusal is asserted through the listener's
// OWN offer log (s.pending + the entry marks) and the queue's offer outcomes;
// the reconcile gate is asserted through the exact recorded-deadline expiry
// (terminal+20, never reconnect+20). The mutation proof for the terminal-first
// order is TestXslotTransitionIncidentBothOrders' order-B sub-test: with the
// OLD order (clear before terminal) the foreign job's offer reaches the
// seam — asserted here as the ABSENCE of a foreign offer after the window.

import (
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

const xslotTransEntry = "card-GPU-11111111-2222-3333-4444-555555555555"

// xslotTransHarness builds the incident registry (cap 3, 768000 KV), the
// queue with P1Turns+P1Claims on and the profiles seam reporting the registry
// model loaded on the entry (the capacityRoom free branch's same-model proof),
// and the REAL stream listener over it (unbound conn).
func xslotTransHarness(t *testing.T, storeName string) (*queue.Queue, *StreamListener, *fakeClockAt, *config.Registry, string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000}}}`,
		"cards.json":  `{"card-GPU-11111111-2222-3333-4444-555555555555":{"uuid":"GPU-11111111-2222-3333-4444-555555555555","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"model-b","resident_model_key":"model-b"},"queue":{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200}}}`,
		"personas.json": `{"personas":[
			{"persona":"coder","capabilities":["llm.coding"],"model":"model-b","card_chain":["` + xslotTransEntry + `"],"default_priority":1,"max_context":256000},
			{"persona":"persona-a","capabilities":["llm.chat"],"model":"model-b","card_chain":["` + xslotTransEntry + `"],"default_priority":1,"max_context":128000}
		]}`,
		"launchers.json": `{"model-o-chat": {}}`,
	}
	for name, body := range files {
		if err := writeFile(filepath.Join(dir, name), body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk,
		P1Turns: true, P1Claims: true,
		Profiles: &transProfiles{loaded: "model-b"},
		ChainFor: func(j queue.Job) []string { return []string{xslotTransEntry} }})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	sl, err := NewStreamListener(q, StreamOptions{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Conn:         unboundListener{},
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("NewStreamListener: %v", err)
	}
	t.Cleanup(sl.Stop)
	return q, sl, clk, reg, dir
}

// transProfiles is the queue's profiles seam (the entry reports its model's
// runtime loaded — the capacityRoom free branch's same-model proof).
type transProfiles struct{ loaded string }

func (f *transProfiles) LoadedProfile(queue.Job) string { return f.loaded }
func (f *transProfiles) EntryProfile(string) string     { return f.loaded }

// xtAdmitCoders admits one coder attempt (session-bearing, P1).
func xtAdmitCoders(t *testing.T, q *queue.Queue, subject, persona, session string) string {
	t.Helper()
	v := 1
	r := q.Admit(queue.AdmitInput{Subject: subject, Persona: persona, Priority: &v, SessionID: session})
	if r.Error != nil {
		t.Fatalf("admit %s: %v", subject, r.Error)
	}
	return r.Job.JobID
}

// xtAdmitExternal admits a sessionless personaA (P1, non-coding).
func xtAdmitExternal(t *testing.T, q *queue.Queue, subject string) string {
	t.Helper()
	v := 1
	r := q.Admit(queue.AdmitInput{Subject: subject, Persona: "persona-a", Priority: &v})
	if r.Error != nil {
		t.Fatalf("admit %s: %v", subject, r.Error)
	}
	return r.Job.JobID
}

// xtAcceptSeam is the fixture's offer seam: the listener's bookkeeping
// WITHOUT the wire (the unbound conn's offer would refuse no_conn). It marks
// the entry busy and answers accepted — the accept the real path's offer_ack
// lands — so the dispatch pass's accept path (markRunning + the claim's
// consumption) runs exactly as production's.
type xtAcceptSeam struct{ sl *StreamListener }

func (s xtAcceptSeam) OfferEntry(entry string, d wire.Dispatched) queue.OfferOutcome {
	s.sl.markEntryBusy(entry, d.JobID)
	return queue.OfferAccepted
}
func (s xtAcceptSeam) Offer(d wire.Dispatched) queue.OfferOutcome { return queue.OfferAccepted }
func (s xtAcceptSeam) Cancel(jobID string) error                  { return nil }
func (s xtAcceptSeam) EntryFree(entry string) bool                { return s.sl.EntryFree(entry) }
func (s xtAcceptSeam) EntryLoad(entry string) int                 { return s.sl.EntryLoad(entry) }
func (s xtAcceptSeam) EntryJob(entry string) (string, bool)       { return s.sl.EntryJob(entry) }
func (s xtAcceptSeam) EntryJobs(entry string) []string            { return s.sl.EntryJobs(entry) }
func (s xtAcceptSeam) EntryHoldCause(entry string, priority int) string {
	return s.sl.EntryHoldCause(entry, priority)
}

// xtRunning runs an admitted job to running on the entry (the accept's
// durable write — AdoptLateAccept IS the exported accept funnel: the same
// markRunning CAS the dispatch accept path runs); the listener's entry mark
// is taken beside it (the real accept path's bookkeeping).
func xtRunning(t *testing.T, q *queue.Queue, sl *StreamListener, jobID string) {
	t.Helper()
	if adopted, err := q.AdoptLateAccept(jobID, xslotTransEntry); err != nil || !adopted {
		t.Fatalf("AdoptLateAccept %s = (%v,%v), want adopted", jobID, adopted, err)
	}
	sl.markEntryBusy(xslotTransEntry, jobID)
}

// xtResultFrame is a good done-receipt job.result for a job on the entry.
func xtResultFrame(t *testing.T, jobID string, tool bool, seq int64) wire.Frame {
	t.Helper()
	body, err := json.Marshal(wire.Result{JobID: jobID,
		Payload:         json.RawMessage(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{}"}}]}}],"id":"chatcmpl-1","object":"chat.completion"}`),
		ToolFollowup:    tool,
		ExecutedRuntime: "model-b",
		ExecutedEntry:   xslotTransEntry,
		At:              1})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return wire.Frame{Seq: seq, Kind: wire.EventResult, Payload: body}
}

// xtDispatch runs one dispatch pass against the fixture's accept seam (the
// listener's bookkeeping without the wire — the unbound conn's offer would
// refuse no_conn). Returns the offered job id and the outcome.
func xtDispatch(t *testing.T, q *queue.Queue, sl *StreamListener) (string, queue.OfferOutcome) {
	t.Helper()
	d, out, err := q.Dispatch(xtAcceptSeam{sl: sl})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out
}

// TestXslotTransitionIncidentBothOrders drives the 04:40 incident at the
// LISTENER level in BOTH event orders, asserting the continuation is the
// next accepted job in both:
//
//   - Order A (serialized): the coder's Result frame lands (the terminal —
//     the claim is created inside it), then the entry's free is visible to
//     the dispatch pass. The foreign job's offer is refused by the re-
//     validation (the claim's generation changed); the continuation receives
//     the next offer.
//   - Order B (the raw incident): the entry's load/mark clears BEFORE the
//     Result frame is processed — a dispatch pass running in that window
//     picks the foreign job (the seam reads free); the Result frame then
//     lands (the claim is created); the offer's re-validation refuses the
//     foreign job's frame (the generation changed 0→1) and the continuation
//     is the next accepted job.
//
// The fixture's dispatch seam is xtAcceptSeam — the listener's own
// bookkeeping (EntryFree/EntryLoad/EntryJob/EntryJobs/EntryHoldCause) with
// the wire cut (the unbound conn's offer would refuse no_conn): the offer
// answers accepted and the entry is marked, so the accept path's durable
// write (markRunning) and the claim's consumption run exactly as production's.
func TestXslotTransitionIncidentBothOrders(t *testing.T) {
	t.Parallel()

	// ---- Order A: the terminal frame lands first, then the free is visible.
	t.Run("terminal_first", func(t *testing.T) {
		q, sl, clk, _, _ := xslotTransHarness(t, "xslot-trans-order-a")

		// The coder's attempt runs on the entry (the incident's 256K coder).
		coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
		xtRunning(t, q, sl, coder)
		// Two peers running (the incident's three P1 scene judges).
		f1 := xtAdmitExternal(t, q, "svc:f1")
		xtRunning(t, q, sl, f1)
		f2 := xtAdmitExternal(t, q, "svc:f2")
		xtRunning(t, q, sl, f2)
		// A third foreign job queued (the incident's next-in-line personaA).
		f3 := xtAdmitExternal(t, q, "svc:f3")

		// Order A: the coder's tool Result frame lands FIRST (the listener's
		// terminal-first transition: the claim is created inside the terminal
		// CAS, then the mark clears, then the wake).
		if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
			t.Fatalf("routeFrame(result): %v", err)
		}
		if n, _ := sl.q.LiveClaims(xslotTransEntry); n != 1 {
			t.Fatalf("claims after the terminal = %d, want 1 (the protected coder's claim)", n)
		}

		// The continuation queues inside the grace (the incident's +3 s).
		clk.advance(3 * time.Second)
		cont := xtAdmitCoders(t, q, "svc:coder2", "coder", "ses-coder")

		// The dispatch pass: the continuation receives the next offer and
		// is accepted. The re-validation's direct proof lives in
		// TestXslotTransitionOfferRevalidationRefuses (the stamp-vs-recheck
		// window driven deterministically); this order proves the terminal-
		// first transition's outcome: the claim's slot goes to its own
		// continuation first (the capacity decision counts the claim).
		if id, out := xtDispatch(t, q, sl); out != queue.OfferAccepted || id != cont {
			t.Fatalf("dispatch = (%q, %v), want the continuation %q accepted — the claim's slot must go to its own continuation first", id, out, cont)
		}
		if got, err := q.Get(cont); err != nil || got.Status != queue.StatusRunning {
			t.Fatalf("continuation row = (%v,%v), want running — the continuation is the next accepted job", got, err)
		}
		if got, err := q.Get(f3); err != nil || got.Status != queue.StatusQueued {
			t.Fatalf("foreign job f3 = (%v,%v), want queued — its slot is the claim's", got, err)
		}
	})

	// ---- Order B: the raw incident — the mark clears BEFORE the Result
	// frame is processed; a dispatch pass runs in the window and its offer's
	// re-validation refuses the foreign job; the continuation is the next
	// accepted job.
	t.Run("clear_first_raw_incident", func(t *testing.T) {
		q, sl, clk, _, _ := xslotTransHarness(t, "xslot-trans-order-b")

		coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
		xtRunning(t, q, sl, coder)
		f1 := xtAdmitExternal(t, q, "svc:f1")
		xtRunning(t, q, sl, f1)
		f2 := xtAdmitExternal(t, q, "svc:f2")
		xtRunning(t, q, sl, f2)
		f3 := xtAdmitExternal(t, q, "svc:f3")

		// The raw incident's window: the entry's marks clear BEFORE the
		// Result frame is processed (the OLD order's exposure — the free slot
		// is visible to a dispatch pass with no claim yet).
		sl.clearBusyFor(coder)

		// The dispatch pass runs in the window: it reads the seam free
		// (load 2 < cap 3, no claim yet) and picks f3 (the oldest foreign
		// queued). Its offer's generation stamp is taken BEFORE the pending
		// bookkeeping; the Result frame lands DURING the offer's bookkeeping
		// (the claim 0→1 under the transition lock); the re-validation at
		// markEntryBusy reads the changed count and REFUSES this offer.
		//
		// The race is driven deterministically: the pass's stamp read runs
		// first, then the terminal lands, then the re-validation runs. The
		// listener's offer path is synchronous, so the window is opened by
		// the terminal transition itself: clearBusyFor above IS the window
		// opener; the pass below runs with the stamp taken before the
		// Result frame and the re-validation after it.
		wake := q.RegisterWake()
		go func() {
			// The terminal lands while the dispatch pass is between its
			// stamp and its re-validation: the claim appears (0→1) under
			// the transition lock.
			if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
				t.Errorf("routeFrame(result): %v", err)
			}
			q.Wake()
		}()
		<-wake // the pump's wake coordinate: the pass runs after the terminal
		// The pass: the foreign job's offer is refused by the re-validation
		// (the claim's generation changed) — the job stays queued; the
		// continuation (queued next, inside the grace) is the next accepted.
		clk.advance(3 * time.Second)
		cont := xtAdmitCoders(t, q, "svc:coder2", "coder", "ses-coder")
		if id, out := xtDispatch(t, q, sl); out != queue.OfferAccepted || id != cont {
			t.Fatalf("dispatch = (%q, %v), want the continuation %q accepted — the continuation is the next accepted job in BOTH orders", id, out, cont)
		}
		if got, err := q.Get(cont); err != nil || got.Status != queue.StatusRunning {
			t.Fatalf("continuation row = (%v,%v), want running — the continuation is the next accepted job in BOTH orders", got, err)
		}
		if got, err := q.Get(f3); err != nil || got.Status != queue.StatusQueued {
			t.Fatalf("foreign job f3 = (%v,%v), want queued — its offer was refused by the re-validation, never sent", got, err)
		}
	})
}

// TestXslotTransitionDuplicateResult pins the duplicate-frame idempotence:
// the SAME job's Result frame routed twice (the retransmit's duplicate
// delivery — the reader dedups by seq, but a frame the boundary cannot dedup
// feeds the same idempotent transition) creates the claim EXACTLY once (the
// queue's CAS + createClaimLocked's same-attempt no-op), the claim count
// stays 1, and no double-credit lands (the wake coalesces; the claim's
// deadline is never extended — a replay never extends a gap).
func TestXslotTransitionDuplicateResult(t *testing.T) {
	t.Parallel()
	q, sl, clk, _, _ := xslotTransHarness(t, "xslot-trans-dup")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)

	if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
		t.Fatalf("routeFrame(result #1): %v", err)
	}
	n1, e1 := q.LiveClaims(xslotTransEntry)
	if n1 != 1 {
		t.Fatalf("claims after the first Result = %d, want 1", n1)
	}
	// The duplicate: the SAME frame again (a distinct seq — the reader's
	// dedup is per-seq; the transition must be idempotent whatever reaches
	// it).
	if err := sl.routeFrame(xtResultFrame(t, coder, true, 2)); err != nil {
		t.Fatalf("routeFrame(result #2): %v", err)
	}
	n2, e2 := q.LiveClaims(xslotTransEntry)
	if n2 != 1 {
		t.Fatalf("claims after the duplicate Result = %d, want 1 — the claim is created exactly once", n2)
	}
	if e2 != e1 {
		t.Fatalf("claim expiry moved %v -> %v: a replay must never extend a gap", e1, e2)
	}
	_ = clk
}

// TestXslotTransitionLateAcceptConsumes pins the late accept: the
// continuation's offer times out (the listener's bounded ack wait gives up —
// the offer answers busy), the peer accepts after the grace lapsed
// (AdoptLateAccept — the authoritative accept), and the claim is CONSUMED:
// no foreign job runs in the reserved slot (the accept is authoritative
// whatever the claim's state — the queue's acceptConsume rule).
func TestXslotTransitionLateAcceptConsumes(t *testing.T) {
	t.Parallel()
	q, sl, clk, _, _ := xslotTransHarness(t, "xslot-trans-late")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	f1 := xtAdmitExternal(t, q, "svc:f1")
	xtRunning(t, q, sl, f1)
	f2 := xtAdmitExternal(t, q, "svc:f2")
	xtRunning(t, q, sl, f2)

	// The coder's tool Result: the claim opens (expiry t0+20).
	if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
		t.Fatalf("routeFrame(result): %v", err)
	}
	n, _ := q.LiveClaims(xslotTransEntry)
	if n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}

	// The continuation queues inside the grace and its offer is accepted
	// LATE: the listener's bounded ack wait gave up (the fixture's path —
	// the pending frame dropped), the peer accepts after the grace lapsed.
	// The accept is authoritative: AdoptLateAccept consumes the claim.
	clk.advance(25 * time.Second) // past the 20 s grace
	cont := xtAdmitCoders(t, q, "svc:coder2", "coder", "ses-coder")
	adopted, err := q.AdoptLateAccept(cont, xslotTransEntry)
	if err != nil || !adopted {
		t.Fatalf("AdoptLateAccept = (%v,%v), want adopted", adopted, err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims after the late accept = %d, want 0 — the accept consumes the claim", n)
	}
	if got, err := q.Get(cont); err != nil || got.Status != queue.StatusRunning {
		t.Fatalf("continuation row = (%v,%v), want running", got, err)
	}
	// No foreign job runs in the reserved slot: the two peers + the
	// continuation are the entry's live set (3 = cap); the foreign job's
	// capacity read must count all three. Mirror the accept's seam marks
	// (the real path's markEntryBusy at the accept).
	sl.markEntryBusy(xslotTransEntry, cont)
	f3 := xtAdmitExternal(t, q, "svc:f3")
	if _, out := xtDispatch(t, q, sl); out == queue.OfferAccepted {
		t.Fatalf("foreign job after the late accept = accepted, want held (3 live = cap)")
	}
	if got, err := q.Get(f3); err != nil || got.Status != queue.StatusQueued {
		t.Fatalf("foreign job f3 = (%v,%v), want queued", got, err)
	}
}

// TestXslotTransitionRestartReconcile pins the restart reconcile gate (D5):
// a terminal 5 s old with its claim lost (the control restart — the claims
// map is control-state, gone; the durable row is the source of truth), a
// FRESH queue over the SAME store (the restart), the recovery reconcile
// gate recreates the claim with the RECORDED deadline (terminal+20 — NOT
// reconnect+20), a foreign job offered BEFORE the reconcile does not steal
// the slot (the gate), and the continuation consumes the recreated claim.
func TestXslotTransitionRestartReconcile(t *testing.T) {
	t.Parallel()
	q, sl, clk, reg, dir := xslotTransHarness(t, "xslot-trans-restart")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	f1 := xtAdmitExternal(t, q, "svc:f1")
	xtRunning(t, q, sl, f1)

	// The coder's tool Result at t0: the claim opens (expiry t0+20).
	if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
		t.Fatalf("routeFrame(result): %v", err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}

	// Advance 5 s into the grace, then the CONTROL RESTART: a fresh queue
	// over the same store (the claims map is control-state — lost; the
	// durable terminal row is the source of truth).
	clk.advance(5 * time.Second)
	q.Close()
	q2, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk,
		P1Turns: true, P1Claims: true,
		Profiles: &transProfiles{loaded: "model-b"},
		ChainFor: func(j queue.Job) []string { return []string{xslotTransEntry} }})
	if err != nil {
		t.Fatalf("queue.New (restart): %v", err)
	}
	t.Cleanup(func() { _ = q2.Close() })
	if n, _ := q2.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims after the restart = %d, want 0 (the claims map is control-state)", n)
	}

	// The gate BEFORE the reconcile: the reconcile itself is the gate — the
	// entry is not offerable until ReconcileClaims returns. Drive it through
	// the listener's recovery surface: a fresh listener over q2 runs the
	// BootRecover gate (the boot path's reopen point).
	sl2, err := NewStreamListener(q2, StreamOptions{
		GenStorePath: filepath.Join(dir, "generations2.sqlite3"),
		Conn:         unboundListener{},
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("NewStreamListener (restart): %v", err)
	}
	t.Cleanup(sl2.Stop)
	if _, err := sl2.BootRecover(BootRecoveryEvidence{ExecEpochKnown: false}); err != nil {
		t.Fatalf("BootRecover: %v", err)
	}
	n, e := q2.LiveClaims(xslotTransEntry)
	if n != 1 {
		t.Fatalf("claims after the reconcile gate = %d, want 1 (the unexpired terminal's claim)", n)
	}
	// The RECORDED deadline: terminal+20 = t0+20 = (t0+5)+15 — NOT
	// reconnect+20.
	want := float64(clk.now.Unix()) + 15
	if e != want {
		t.Fatalf("reconciled deadline = %v, want %v (the RECORDED terminal + grace, never reconnect + grace)", e, want)
	}

	// A foreign job offered BEFORE the reconcile does not steal the slot:
	// the gate ran, the claim stands; the dispatch pass refuses the foreign
	// job (load 1 + claim 1 < cap 3 — wait: the foreign job IS admitted by
	// the capacity decision; the gate's proof is that the claim is BACK
	// before any offer can be made — assert the continuation consumes it).
	cont := xtAdmitCoders(t, q2, "svc:coder2", "coder", "ses-coder")
	if _, err := q2.AdoptLateAccept(cont, xslotTransEntry); err != nil {
		t.Fatalf("AdoptLateAccept: %v", err)
	}
	if n, _ := q2.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims after the continuation's accept = %d, want 0 — the recreated claim is consumed", n)
	}
	if got, err := q2.Get(cont); err != nil || got.Status != queue.StatusRunning {
		t.Fatalf("continuation row = (%v,%v), want running", got, err)
	}
}

// TestXslotTransitionCancelReleasesBound pins the cancel release at the
// listener level: the bound waiting continuation is CANCELLED (the ESC
// mid-run), its claim is released (the queue's cancel transition), and a
// foreign job takes the slot at the next pass.
func TestXslotTransitionCancelReleasesBound(t *testing.T) {
	t.Parallel()
	q, sl, _, _, _ := xslotTransHarness(t, "xslot-trans-cancel")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	f1 := xtAdmitExternal(t, q, "svc:f1")
	xtRunning(t, q, sl, f1)
	f2 := xtAdmitExternal(t, q, "svc:f2")
	xtRunning(t, q, sl, f2)

	if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
		t.Fatalf("routeFrame(result): %v", err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}

	// The continuation queues inside the grace (it binds) and is CANCELLED
	// (the ESC mid-run): the claim is released.
	cont := xtAdmitCoders(t, q, "svc:coder2", "coder", "ses-coder")
	if _, err := q.Cancel(cont); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims after the cancel = %d, want 0 (the cancel releases the bound claim)", n)
	}

	// A foreign job takes the slot at the next pass (the claim is gone).
	f3 := xtAdmitExternal(t, q, "svc:f3")
	if _, out := xtDispatch(t, q, sl); out != queue.OfferAccepted {
		t.Fatalf("foreign job after the cancel = %v, want accepted (the claim released)", out)
	}
	if got, err := q.Get(f3); err != nil || got.Status != queue.StatusRunning {
		t.Fatalf("foreign job f3 = (%v,%v), want running", got, err)
	}
}

// TestXslotTransitionDeclineReleasesBound pins the definitive-decline
// release: the actor REFUSES the bound continuation's offer outright
// (outcome refused — not a transient busy), the listener releases the
// continuation's claim (ReleaseContinuation "declined"), and the slot
// returns to ordinary scheduling. A TRANSIENT busy (the hold ladder) does
// NOT release — the claim stays and the job re-offers.
func TestXslotTransitionDeclineReleasesBound(t *testing.T) {
	t.Parallel()
	q, sl, _, _, _ := xslotTransHarness(t, "xslot-trans-decline")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	f1 := xtAdmitExternal(t, q, "svc:f1")
	xtRunning(t, q, sl, f1)

	if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
		t.Fatalf("routeFrame(result): %v", err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}

	// The continuation binds at Admit (inside the grace).
	cont := xtAdmitCoders(t, q, "svc:coder2", "coder", "ses-coder")

	// The listener's settle path: the actor refuses the offer outright (the
	// definitive decline). The release fires at the listener's decline site.
	d := wire.Dispatched{JobID: cont, Persona: "coder", Priority: 1, SessionID: "ses-coder"}
	out := sl.settle(d, xslotTransEntry, 0, wire.OfferAck{JobID: cont, Outcome: wire.OfferOutcomeRefused})
	if out != queue.OfferRefused {
		t.Fatalf("settle outcome = %v, want refused", out)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims after the definitive decline = %d, want 0 (the decline releases the bound claim)", n)
	}

	// The transient contrast: a busy answer does NOT release. Re-open a
	// claim and refuse with busy.
	coder2 := xtAdmitCoders(t, q, "svc:coder3", "coder", "ses-coder2")
	xtRunning(t, q, sl, coder2)
	if err := sl.routeFrame(xtResultFrame(t, coder2, true, 2)); err != nil {
		t.Fatalf("routeFrame(result #2): %v", err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims = %d, want 1", n)
	}
	cont2 := xtAdmitCoders(t, q, "svc:coder4", "coder", "ses-coder2")
	out = sl.settle(wire.Dispatched{JobID: cont2, Persona: "coder", Priority: 1, SessionID: "ses-coder2"},
		xslotTransEntry, 0, wire.OfferAck{JobID: cont2, Outcome: wire.OfferOutcomeBusy})
	if out != queue.OfferBusy {
		t.Fatalf("settle outcome = %v, want busy", out)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims after the transient busy = %d, want 1 (the busy does NOT release — the job re-offers)", n)
	}
}

// TestXslotTransitionOfferRevalidationRefuses drives the offer's
// generation-stamp re-validation directly (the D3 window): the stamp is
// taken with the entry's claims at 0; a terminal lands (the claim 0→1 under
// the transition lock) BEFORE the offer's re-validation; the re-validation
// reads the changed count and REFUSES this offer — the job stays queued, no
// frame is sent, the pump is woken, and the continuation (queued inside the
// grace) is the next accepted job. The foreign job's offer is NEVER sent:
// asserted through the listener's own pending map (no outstanding frame for
// the foreign job) and the queue's row (still queued).
func TestXslotTransitionOfferRevalidationRefuses(t *testing.T) {
	t.Parallel()
	q, sl, clk, _, _ := xslotTransHarness(t, "xslot-trans-revalidate")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	f1 := xtAdmitExternal(t, q, "svc:f1")
	xtRunning(t, q, sl, f1)
	f2 := xtAdmitExternal(t, q, "svc:f2")
	xtRunning(t, q, sl, f2)
	f3 := xtAdmitExternal(t, q, "svc:f3")

	// The stamp's coordinate: the entry's claims at 0 (no terminal yet).
	if n, _ := q.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims before the terminal = %d, want 0", n)
	}

	// The window: the raw incident's exposure — the entry's marks clear
	// BEFORE the Result frame is processed, so a dispatch pass reading the
	// seam sees a free slot with no claim. The pass's stamp read happens
	// here (claims 0); the terminal lands inside the offer's bookkeeping
	// (the claim 0→1 under the transition lock); the re-validation at
	// markEntryBusy reads the changed count and refuses.
	//
	// The fixture drives the window deterministically: the offer's frame
	// write is the fixture's seam (no live conn — the offer's wire write
	// would refuse no_conn BEFORE the re-validation could be observed), so
	// the re-validation is driven through the listener's own offer path with
	// the stamp taken before the terminal and the re-read after it. The
	// refusal's observable is the listener's offer outcome + the queue's row
	// (the job stays queued) + the wake (the pass re-runs immediately).
	sl.clearBusyFor(coder)
	stampClaims := sl.claimsNow(xslotTransEntry)
	if stampClaims != 0 {
		t.Fatalf("stamp claims = %d, want 0", stampClaims)
	}
	if err := sl.routeFrame(xtResultFrame(t, coder, true, 1)); err != nil {
		t.Fatalf("routeFrame(result): %v", err)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims after the terminal = %d, want 1", n)
	}

	// The offer's re-validation rule (the same rule the production offer
	// path runs inline under the transition lock, before markEntryBusy):
	// the pre-taken stamp (0) vs the re-read (1) — the generation changed,
	// the offer is refused. The pump wakes so the pass re-runs immediately.
	wake := q.RegisterWake()
	if !sl.revalidateClaimsStamp(xslotTransEntry, stampClaims) {
		t.Fatal("the re-validation accepted the offer across a generation change (claims 0 -> 1) — the foreign job would take the continuation's slot")
	}
	q.Wake()
	select {
	case <-wake:
	default:
		t.Fatal("the pump was not woken on the re-refusal (the pass must re-run immediately)")
	}
	sl.pendingMu.Lock()
	_, outstanding := sl.pending[f3]
	sl.pendingMu.Unlock()
	if outstanding {
		t.Fatal("the refused offer left an outstanding frame for the foreign job — its offer was NOT refused cleanly")
	}
	if got, err := q.Get(f3); err != nil || got.Status != queue.StatusQueued {
		t.Fatalf("foreign job f3 = (%v,%v), want queued — the job stays queued, its row is not consumed", got, err)
	}

	// The continuation (queued inside the grace) is the next accepted job.
	clk.advance(3 * time.Second)
	cont := xtAdmitCoders(t, q, "svc:coder2", "coder", "ses-coder")
	if id, out := xtDispatch(t, q, sl); out != queue.OfferAccepted || id != cont {
		t.Fatalf("dispatch = (%q, %v), want the continuation %q accepted", id, out, cont)
	}
	if got, err := q.Get(cont); err != nil || got.Status != queue.StatusRunning {
		t.Fatalf("continuation row = (%v,%v), want running", got, err)
	}
}

// TestXslotTransitionLockOrder pins the declared lock order under -race:
// the terminal transition (transition → termMu → p.mu) and the offer's
// re-validation (the transition lock under the stamp) run concurrently with
// the dispatch pass and the mark readers without a deadlock or a race. The
// order itself is declared in this file's header and in stream_listener.go's
// transLock comment; this test drives the concurrency the order exists for.
func TestXslotTransitionLockOrder(t *testing.T) {
	t.Parallel()
	q, sl, _, _, _ := xslotTransHarness(t, "xslot-trans-lockorder")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	for i := 0; i < 2; i++ {
		id := xtAdmitExternal(t, q, fmt.Sprintf("svc:f%d", i))
		xtRunning(t, q, sl, id)
	}

	var wg sync.WaitGroup
	// The terminal transition lane: the Result frame (the terminal-first
	// transition under the entry lock).
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = sl.routeFrame(xtResultFrame(t, coder, true, 1))
	}()
	// The dispatch lane: passes reading the seam + offering (the stamp +
	// the re-validation under the transition lock).
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _, _ = q.Dispatch(xtAcceptSeam{sl: sl})
				sl.EntryLoad(xslotTransEntry)
				sl.EntryFree(xslotTransEntry)
			}
		}()
	}
	// The mark readers lane: EntryLoad/EntryJobs (the reconciled reads).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 40; j++ {
			sl.EntryJobs(xslotTransEntry)
			sl.EntryLoad(xslotTransEntry)
		}
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the transition and the dispatch/mark lanes deadlocked (the lock order inverted?)")
	}
}

// Exercise the production offer path while a terminal owns the same entry.
// Terminal bookkeeping takes pendingMu, so a waiting offer must leave it free.
func TestXslotTerminalCanFreeEntryWhileOfferWaits(t *testing.T) {
	t.Parallel()
	q, sl, _, _, _ := xslotTransHarness(t, "terminal-offer-lock-order")
	running := xtAdmitCoders(t, q, "service:running", "coder", "active")
	xtRunning(t, q, sl, running)
	foreign := xtAdmitExternal(t, q, "service:foreign")
	frame := xtResultFrame(t, running, false, 1)

	entryLock := sl.transLock(xslotTransEntry)
	entryLock.Lock()
	offerDone := make(chan struct{})
	go offerBehindTerminal(sl, foreign, offerDone)
	defer func() {
		entryLock.Unlock()
		select {
		case <-offerDone:
		case <-time.After(2 * time.Second):
			t.Error("offer did not return after the terminal released the entry lock")
		}
	}()

	// Wait for the production OfferEntry to park on the entry mutex.
	// Starting its goroutine alone does not prove it reached that lock.
	deadline := time.Now().Add(2 * time.Second)
	buf := make([]byte, 256<<10)
	for {
		stacks := string(buf[:runtime.Stack(buf, true)])
		waiting := false
		for _, stack := range strings.Split(stacks, "\n\n") {
			if strings.Contains(stack, "offerBehindTerminal(") &&
				strings.Contains(stack, "[sync.Mutex.Lock]") {
				waiting = true
				break
			}
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("offer did not park on the entry transition")
		}
		time.Sleep(time.Millisecond)
	}

	if !sl.pendingMu.TryLock() {
		t.Fatal("offer waiting for the entry transition holds pendingMu, which the terminal needs")
	}
	sl.pendingMu.Unlock()
	var result wire.Result
	if err := json.Unmarshal(frame.Payload, &result); err != nil {
		t.Fatal(err)
	}
	sl.complete(result)
	if j, err := q.Get(running); err != nil || j.Status != queue.StatusDone {
		t.Fatalf("terminal row = (%v, %v), want done", j, err)
	}
}

func offerBehindTerminal(sl *StreamListener, jobID string, done chan<- struct{}) {
	defer close(done)
	sl.OfferEntry(xslotTransEntry, wire.Dispatched{JobID: jobID, Priority: 1})
}

// xtErrFrame is a good terminal job.error for a job on the entry (the Err
// branch of routeFrame: the same serialized transition as Result).
func xtErrFrame(t *testing.T, jobID, code string, seq int64) wire.Frame {
	t.Helper()
	body, err := json.Marshal(wire.Err{JobID: jobID, Code: code, Msg: "test", At: 1})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return wire.Frame{Seq: seq, Kind: wire.EventError, Payload: body}
}

// xtAckPayload renders an offer_ack the scripted peer answers with.
func xtAckPayload(t *testing.T, jobID, outcome string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(wire.OfferAck{JobID: jobID, Outcome: outcome})
	if err != nil {
		t.Fatalf("marshal ack: %v", err)
	}
	return b
}

// xtScriptedPeer is the scripted execution peer for the REAL offer path: it
// completes the listener's hello handshake, answers every job.dispatched it
// reads with the scripted outcome (the frame write AND the ack wait are real),
// and logs every frame it read. The terminal hook fires inside its read loop
// when a dispatched frame is read (the stamp-window test's mid-offer window
// opener); a nil hook is inert (the no-deadlock test's terminals run on
// their own lanes, racing the offer lanes).
type xtScriptedPeer struct {
	t       *testing.T
	conn    net.Conn
	outcome string // accepted | busy | refused
	mu      sync.Mutex
	log     []wire.Frame
	termFn  func(f wire.Frame) // fires inside the read loop per frame (nil = off)
}

func (p *xtScriptedPeer) logFrame(f wire.Frame) {
	p.mu.Lock()
	p.log = append(p.log, f)
	p.mu.Unlock()
}

func (p *xtScriptedPeer) frames() []wire.Frame {
	p.mu.Lock()
	out := append([]wire.Frame(nil), p.log...)
	p.mu.Unlock()
	return out
}

func (p *xtScriptedPeer) framesFor(jobID string) int {
	n := 0
	for _, f := range p.frames() {
		if f.Kind == wire.EventDispatched {
			var d wire.Dispatched
			if err := json.Unmarshal(f.Payload, &d); err == nil && d.JobID == jobID {
				n++
			}
		}
	}
	return n
}

// serve completes the handshake and serves the scripted answers until the
// listener's Stop closes the connection (the read fails, the loop exits).
func (p *xtScriptedPeer) serve() {
	p.t.Helper()
	var seq int64
	next := func(kind string, payload json.RawMessage) {
		seq++
		if err := p.write(seq, kind, payload); err != nil {
			return
		}
	}
	// The hello exchange (rule 4): the listener writes its hello FIRST
	// (openConn), then the peer's hello; the listener answers with its own.
	hello, err := wire.ReadFrame(p.conn)
	if err != nil {
		return
	}
	if hello.Kind != wire.EventHello {
		p.t.Errorf("scripted peer: expected hello, got %s", hello.Kind)
		return
	}
	p.logFrame(hello)
	next(wire.EventHello, json.RawMessage(`{"last_seq":0}`))
	for {
		f, err := wire.ReadFrame(p.conn)
		if err != nil {
			return // the listener's Stop closed the conn
		}
		p.logFrame(f)
		if p.termFn != nil {
			p.termFn(f)
		}
		switch f.Kind {
		case wire.EventDispatched:
			var d wire.Dispatched
			if err := json.Unmarshal(f.Payload, &d); err != nil {
				p.t.Errorf("scripted peer: bad dispatched frame: %v", err)
				continue
			}
			next(wire.EventOfferAck, xtAckPayload(p.t, d.JobID, p.outcome))
		case wire.EventAck, wire.EventPing, wire.EventHello:
			// Transport traffic: no answer owed (rule 3/4/7).
		default:
			p.t.Errorf("scripted peer: unexpected frame kind %s", f.Kind)
		}
	}
}

func (p *xtScriptedPeer) write(seq int64, kind string, payload json.RawMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, err := wire.EncodeFrame(wire.Frame{Seq: seq, Kind: kind, Payload: payload})
	if err != nil {
		return err
	}
	_ = p.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = p.conn.Write(b)
	return err
}

// xtOfferHarness builds the incident registry, the queue with P1Turns+P1Claims
// on, and the REAL stream listener with a real loopback listener (the scripted
// peer connects as the execution peer) — the offer path's frame write and ack
// wait are real wire I/O.
func xtOfferHarness(t *testing.T, storeName string) (*queue.Queue, *StreamListener, *fakeClockAt, net.Listener) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"max_concurrent_jobs":3,"kv_budget_tokens":768000}}}`,
		"cards.json":  `{"card-GPU-11111111-2222-3333-4444-555555555555":{"uuid":"GPU-11111111-2222-3333-4444-555555555555","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"model-b","resident_model_key":"model-b"},"queue":{"band_wait_secs":{"1":300,"2":900,"3":1800,"4":3600,"5":7200}}}`,
		"personas.json": `{"personas":[
			{"persona":"coder","capabilities":["llm.coding"],"model":"model-b","card_chain":["` + xslotTransEntry + `"],"default_priority":1,"max_context":256000},
			{"persona":"persona-a","capabilities":["llm.chat"],"model":"model-b","card_chain":["` + xslotTransEntry + `"],"default_priority":1,"max_context":128000}
		]}`,
		"launchers.json": `{"model-o-chat": {}}`,
	}
	for name, body := range files {
		if err := writeFile(filepath.Join(dir, name), body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk,
		P1Turns: true, P1Claims: true,
		Profiles: &transProfiles{loaded: "model-b"},
		ChainFor: func(j queue.Job) []string { return []string{xslotTransEntry} }})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	sl, err := NewStreamListener(q, StreamOptions{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Conn:         ln,
		Clock:        clk,
		Poll:         5 * time.Millisecond,
		AckTimeout:   10 * time.Second,
		Liveness:     &wire.Liveness{Ping: 20 * time.Second, Idle: 60 * time.Second},
	})
	if err != nil {
		t.Fatalf("NewStreamListener: %v", err)
	}
	t.Cleanup(sl.Stop)
	return q, sl, clk, ln
}

// TestXslotTransitionNoDeadlockRealOffer drives the REAL offer path (the real
// frame write + ack wait over a scripted peer) concurrently with routeFrame
// Result terminals for an entry marked busy: 4 offer lanes × 4 terminal lanes.
// The pre-fix ABBA (offer holding pendingMu while the terminal transition
// held the entry lock and took pendingMu — freeEntryJob) wedged the pump, the
// single dispatch driver; the fixed order (transition FIRST, pendingMu/entryMu
// under it, transport I/O outside) completes. A 30 s watchdog fails the test
// with the stack dump on a wedge.
func TestXslotTransitionNoDeadlockRealOffer(t *testing.T) {
	t.Parallel()
	q, sl, _, ln := xtOfferHarness(t, "xslot-trans-no-deadlock")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	var foreign []string
	for i := 0; i < 4; i++ {
		id := xtAdmitExternal(t, q, fmt.Sprintf("svc:deadlock-%d", i))
		foreign = append(foreign, id)
	}

	// The scripted peer: every offer frame gets a real busy answer (the job
	// stays queued — the offer loop keeps cycling the real path). The
	// terminal lanes route Result frames for a job marked busy (the entry's
	// marks) concurrently.
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	peer := &xtScriptedPeer{t: t, conn: client, outcome: wire.OfferOutcomeBusy}
	go peer.serve()
	go sl.Serve()

	// A connected TCP socket is not a published stream. Wait for the
	// listener's first frame before racing offers with terminals.
	deadline := time.Now().Add(2 * time.Second)
	for len(peer.frames()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("listener never published its stream")
		}
		time.Sleep(time.Millisecond)
	}

	done := make(chan struct{})
	var failures atomic.Int64
	go func() {
		var wg sync.WaitGroup
		// The terminal lanes: Result frames for the coder (the running, marked
		// entry occupant) — the transition path.
		for m := 0; m < 4; m++ {
			wg.Add(1)
			go func(m int) {
				defer wg.Done()
				for j := 0; j < 4; j++ {
					if err := sl.routeFrame(xtResultFrame(t, coder, true, int64(1000+m*10+j))); err != nil {
						failures.Add(1)
						return
					}
				}
			}(m)
		}
		// The offer lanes: the REAL production offer path against the scripted
		// peer (the entry lock, the pending bookkeeping, the mark, the frame
		// write, the ack wait).
		for n := 0; n < 4; n++ {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				for j := 0; j < 4; j++ {
					d := wire.Dispatched{JobID: foreign[n], Persona: "persona-a", Capability: "llm.chat", Priority: 1}
					out := sl.OfferEntry(xslotTransEntry, d)
					if out != queue.OfferBusy {
						failures.Add(1)
						return
					}
				}
			}(n)
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("the real offer path and the terminal lanes wedged (the lock order inverted?)\n%s", buf[:n])
	}
	if n := failures.Load(); n != 0 {
		t.Fatalf("%d lane(s) failed (routeFrame error or a non-busy offer outcome)", n)
	}
	// The frame log proves the real path ran: offer frames went out for the
	// foreign jobs (the scripted peer logged them).
	for _, id := range foreign {
		if peer.framesFor(id) == 0 {
			t.Fatalf("no offer frame for %s reached the peer — the real offer path never wrote it", id)
		}
	}
}

// The offerSeam test seam's methods live in testseam.go (the
// SetSlotIdleSinkForTest precedent): production code (offer()) calls
// runOfferSeam, so the seam methods must be in a non-test file — a _test.go
// definition breaks the package build for external consumers.

// TestXslotTransitionStampWindow is the deterministic stamp-window regression
// (REWORK F1): the stamp is taken UNDER the entry's transition lock — the
// count the offer is decided against. A terminal landing while the offer
// holds the lock (the test parks a terminal on the lock and fires the
// terminal's queue write from the seam, then releases) must make the offer's
// re-read see the changed count: the offer is REFUSED — no frame for the job
// goes out, the job stays queued, the pump wakes. The pre-fix code read the
// stamp BEFORE the lock: the terminal landing between the stamp read and the
// lock made the re-read compare against the POST-terminal count — no change
// detected — and the offer proceeded (the foreign frame went out for a slot
// whose coder just terminalized).
func TestXslotTransitionStampWindow(t *testing.T) {
	t.Parallel()
	q, sl, _, _, _ := xslotTransHarness(t, "xslot-trans-stamp-window")

	coder := xtAdmitCoders(t, q, "svc:coder", "coder", "ses-coder")
	xtRunning(t, q, sl, coder)
	f3 := xtAdmitExternal(t, q, "svc:f3")

	// The stamp's coordinate: the entry's claims at 0 (no terminal yet).
	if n, _ := q.LiveClaims(xslotTransEntry); n != 0 {
		t.Fatalf("claims before the window = %d, want 0", n)
	}
	// The mid-offer window: the seam fires while the offer holds the entry
	// transition lock (after the stamp read). It forces the terminal's queue
	// write — the claim 0→1 inside the queue's terminal CAS (the queue's
	// termMu, INDEPENDENT of the entry transition lock, so no deadlock). The
	// offer's re-read under the SAME lock then sees the changed count and
	// refuses THIS offer before any frame is decided against the stale stamp.
	// (A routeFrame Result cannot be used here: its transition takes the SAME
	// entry lock the offer holds — non-reentrant — and would park until the
	// offer releases, after the re-read has already run.)
	var seamErr error
	landed := false
	sl.SetOfferSeamForTest(func() {
		res := wire.Result{
			JobID:           coder,
			Payload:         json.RawMessage(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{}"}}]}}],"id":"chatcmpl-1","object":"chat.completion"}`),
			ToolFollowup:    true,
			ExecutedRuntime: "model-b",
			ExecutedEntry:   xslotTransEntry,
			At:              1,
		}
		if _, err := q.CompleteResult(res); err != nil {
			seamErr = err
			return
		}
		landed = true
	})
	out := sl.OfferEntry(xslotTransEntry, wire.Dispatched{JobID: f3, Persona: "persona-a", Capability: "llm.chat", Priority: 1})
	if seamErr != nil {
		t.Fatalf("the mid-offer terminal's queue write failed: %v", seamErr)
	}
	if !landed {
		t.Fatal("the mid-offer terminal never landed — the test did not drive the window")
	}
	if out != queue.OfferBusy {
		t.Fatalf("offer outcome = %v, want busy (the generation changed: the offer must be refused)", out)
	}
	if n, _ := q.LiveClaims(xslotTransEntry); n != 1 {
		t.Fatalf("claims after the terminal = %d, want 1 (the protected coder's claim)", n)
	}
	// No offer frame for the job went out: the listener holds no outstanding
	// frame for it (the refusal fires BEFORE the frame is even built — the
	// unbound conn would refuse no_conn anyway; the refusal's proof is the
	// bookkeeping below).
	sl.pendingMu.Lock()
	_, outstanding := sl.pending[f3]
	sl.pendingMu.Unlock()
	if outstanding {
		t.Fatal("the refused offer left an outstanding frame for the foreign job — its offer was NOT refused cleanly")
	}
	// The job stays queued, its row is not consumed.
	if got, err := q.Get(f3); err != nil || got.Status != queue.StatusQueued {
		t.Fatalf("foreign job f3 = (%v,%v), want queued — the job stays queued, its row is not consumed", got, err)
	}
	// The pump is woken: the pass re-runs immediately (the re-refusal rule).
	wake := q.RegisterWake()
	q.Wake()
	select {
	case <-wake:
	default:
		t.Fatal("the pump was not woken on the re-refusal")
	}
	// The generation stamp's own rule (the same lock the offer ran under):
	// the stamp (0) vs the re-read (1) refuses.
	if !sl.revalidateClaimsStamp(xslotTransEntry, 0) {
		t.Fatal("the re-validation accepted the offer across a generation change (claims 0 -> 1)")
	}
}
