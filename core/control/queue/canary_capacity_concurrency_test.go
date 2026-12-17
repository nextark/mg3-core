package queue

// The canary follow-up defer must not serialize a capacity-2 model down to one
// generation (operator 2026-12-05: "it still seems to be mg3 processing turn
// based"). The entry's capacity gate (INV-execution-1 as amended, queue.go's
// entryHasRoom) admits a 2nd same-model job onto a busy-but-capable entry while
// live load < max_concurrent_jobs. But the canary gate (entrygate.go's
// canaryFollowupHeld) ran independently and held ANY foreign-conversation job
// while the canary window was live — regardless of capacity. The two gates were
// decoupled: a capacity-2 model's 2nd session was deferred by the canary even
// though slot 2 was free, so the engine's 2 slots never ran concurrently
// (measured 2026-12-05: two simultaneous model-b requests ran s1 then s2, never
// together; 88 live lines, zero with both slots generating).
//
// The fix threads a capacityRoom predicate (the busy-but-capable branch of
// entryHasRoom) into the entry gate: when the entry has spare capacity for a
// same-model job, the canary defer does not hold it. The residency and P1-chain
// gates still apply. A serial model, an entry at capacity, or a different-model
// occupant keeps the old behavior exactly.

import (
	"testing"
	"time"
)

// capacityCanaryHarness: one entry for the capacity-2 model-coding persona, over a
// load seam that tracks live occupancy and the occupant's model identity.
func capacityCanaryHarness(t *testing.T) (*Queue, *loadSeam, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "capcanary")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &loadSeam{
		busy:     map[string]bool{entry: true},
		load:     map[string]int{entry: 1},
		occupant: map[string]string{},
		reg:      reg,
	}
	return q, seam, clk
}

// TestCapacity2NotSerializedByCanaryWindow: a capacity-2 model's entry runs one
// session (the canary, a live window). A 2nd session of the SAME model arrives
// while the window is live. The entry has spare capacity (load 1 < capacity 2),
// so the canary defer must NOT hold the 2nd job — it dispatches onto the
// busy-but-capable entry, running both generations concurrently.
func TestCapacity2NotSerializedByCanaryWindow(t *testing.T) {
	t.Parallel()
	q, seam, clk := capacityCanaryHarness(t)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The canary: a session-A model-coding job accepted onto the entry. markRunning
	// arms its canary window (recordAccept at the accept, CO-7).
	canary := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 3)
	if _, err := q.markRunning(canary, entry); err != nil {
		t.Fatalf("markRunning canary: %v", err)
	}
	seam.occupant[entry] = canary
	seam.load[entry] = 1 // one generation live, capacity 2 -> spare room

	// Inside the canary's window (advance less than the 7 s grace).
	clk.Advance(2 * time.Second)

	// A 2nd session (B) of the SAME model, same band. The canary window is live,
	// but the entry has spare capacity for a same-model job: it must dispatch,
	// not defer.
	b := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 3)
	id, out := dispatchLoad(t, q, seam)
	if out != OfferAccepted || id != b {
		t.Fatalf("capacity-2 2nd session dispatch = (%s,%v), want (%s, OfferAccepted) — the canary window must not serialize a capacity-2 model with spare room", id, out, b)
	}
	if got := lastLoadEntry(t, seam); got != entry {
		t.Fatalf("dispatched to %q, want %q (the busy-but-capable entry)", got, entry)
	}
}

// TestCapacity2AtCapacityStillDeferredByCanary: at capacity (load 2, capacity 2)
// there is no spare room, so the canary defer holds a foreign job exactly as
// before — the fix changes nothing when the entry is full.
func TestCapacity2AtCapacityStillDeferredByCanary(t *testing.T) {
	t.Parallel()
	q, seam, clk := capacityCanaryHarness(t)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	canary := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 3)
	if _, err := q.markRunning(canary, entry); err != nil {
		t.Fatalf("markRunning canary: %v", err)
	}
	seam.occupant[entry] = canary
	seam.load[entry] = 2 // at capacity: no spare room

	clk.Advance(2 * time.Second) // inside the window

	b := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch at capacity = accepted, want the canary defer to hold it (load %d at capacity)", 2)
	}
	if got := status(t, q, b); got != StatusQueued {
		t.Fatalf("status at capacity = %v, want queued", got)
	}
}

// TestSerialModelStillSerializedByCanary: a serial model (model-chat, no declared
// capacity) keeps the old behavior — the canary window holds a foreign job even
// though the seam is present. The fix only affects capacity > 1 models.
func TestSerialModelStillSerializedByCanary(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "capcanary-serial")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A model-chat (serial) job is the canary.
	canary := admitSess(t, q, "svc:a1", "model-chat", "ses-A", 3)
	if _, err := q.markRunning(canary, entry); err != nil {
		t.Fatalf("markRunning canary: %v", err)
	}
	seam := &loadSeam{
		busy:     map[string]bool{entry: true},
		load:     map[string]int{entry: 1},
		occupant: map[string]string{entry: canary},
		reg:      reg,
	}
	clk.Advance(2 * time.Second) // inside the window

	b := admitSess(t, q, "svc:b1", "model-chat", "ses-B", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatalf("serial dispatch in the canary window = accepted, want the canary defer to hold it (serial model, no capacity)")
	}
	if got := status(t, q, b); got != StatusQueued {
		t.Fatalf("serial status = %v, want queued", got)
	}
}

// TestCapacity2DifferentModelStillRefused: the capacity bypass must not let a
// DIFFERENT model onto a busy entry (finding 6: no swap under a running
// generation). A model-render job (a different capacity-2 model) is still refused
// onto a busy model-coding entry even with spare capacity — capacityRoom's
// same-model check refuses it.
func TestCapacity2DifferentModelStillRefused(t *testing.T) {
	t.Parallel()
	q, seam, clk := capacityCanaryHarness(t)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	canary := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 3)
	if _, err := q.markRunning(canary, entry); err != nil {
		t.Fatalf("markRunning canary: %v", err)
	}
	seam.occupant[entry] = canary
	seam.load[entry] = 1 // spare capacity, same-model room exists

	clk.Advance(2 * time.Second) // inside the window

	other := admitSess(t, q, "svc:other", "model-render", "ses-X", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatalf("different-model (model-render) onto a busy model-coding entry = accepted, want refused (finding 6: no swap under a running generation)")
	}
	if got := status(t, q, other); got != StatusQueued {
		t.Fatalf("different-model status = %v, want queued", got)
	}
}
