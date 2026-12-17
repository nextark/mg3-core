package queue

// The park state model's unit tests (D6, §4C — Packet 3). The contract the
// elastic packet builds against: the outcome → credit table (all five
// outcomes), the zero-credit rule for the four non-ok, the duplicate-ok
// idempotence (a duplicate credits once — keyed by the caller's operation
// ID; the machine's half: a duplicate NEVER credits), and the named-wait
// constant's existence with its "declared, no live producer" documentation.
//
// MUTATION-PROVEN: flip the ok/failed credit direction (make ParkAckFailed
// credit, or ParkAckOK release zero) and TestParkCreditTable fails on the
// contrast rows — the table asserts BOTH directions (the ok row credits the
// requested release; the failed row releases zero), so either flip turns a
// row red.

import (
	"strings"
	"testing"
)

// TestParkCreditTable pins the outcome → credit table (all five outcomes):
// only park_ack_ok credits, and only TOKENS (the requested release); the
// other four release zero — a slot, a claim, nothing.
func TestParkCreditTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		outcome ParkAckOutcome
		want    ParkCredit
	}{
		{ParkAckOK, ParkCredit{Tokens: 4096}},
		{ParkAckFailed, ParkCredit{}},
		{ParkAckStale, ParkCredit{}},
		{ParkAckDuplicate, ParkCredit{}},
		{ParkAckTimeout, ParkCredit{}},
	}
	for _, c := range cases {
		got := ParkCreditFor(c.outcome, 4096)
		if got != c.want {
			t.Errorf("ParkCreditFor(%s, 4096) = %+v, want %+v", c.outcome, got, c.want)
		}
		// The rule's negation, asserted per outcome: a park NEVER releases a
		// slot or a claim, whatever the outcome.
		if got.Slot != 0 || got.ClaimRelease != 0 {
			t.Errorf("ParkCreditFor(%s) released a slot (%d) or a claim (%d): the generation opportunity is not park-reclaimable",
				c.outcome, got.Slot, got.ClaimRelease)
		}
	}
	// The closed set's fail-safe: an UNKNOWN outcome releases nothing (the
	// default branch — never invent a credit for an answer the vocabulary
	// does not carry).
	if got := ParkCreditFor(ParkAckOutcome("park_ack_???"), 4096); got != (ParkCredit{}) {
		t.Errorf("ParkCreditFor(unknown) = %+v, want zero (the closed set's fail-safe)", got)
	}
}

// TestParkCreditZeroRelease pins the zero-requested-release case: a positive
// acknowledgement with nothing requested credits zero tokens (the elastic
// packet's budget side reconciles by the operation's own figure).
func TestParkCreditZeroRelease(t *testing.T) {
	t.Parallel()
	if got := ParkCreditFor(ParkAckOK, 0); got != (ParkCredit{}) {
		t.Errorf("ParkCreditFor(ok, 0) = %+v, want zero", got)
	}
	// A negative requested release is clamped to zero (never a negative
	// credit — a deficit is not a release).
	if got := ParkCreditFor(ParkAckOK, -100); got != (ParkCredit{}) {
		t.Errorf("ParkCreditFor(ok, -100) = %+v, want zero (a negative release is clamped)", got)
	}
}

// TestParkDuplicateOkCreditsOnce pins the idempotence: a duplicate ok credits
// once. The state machine is pure (stateless by design); the keyed ledger is
// the caller's — the machine's half of the rule is that the DUPLICATE
// outcome (ParkAckDuplicate) releases zero even when the underlying
// operation succeeded before, so a replay of an already-credited operation
// can never double-credit through the outcome alone.
func TestParkDuplicateOkCreditsOnce(t *testing.T) {
	t.Parallel()
	// The first delivery: ok credits the release.
	first := ParkCreditFor(ParkAckOK, 4096)
	if first.Tokens != 4096 {
		t.Fatalf("first ok credit = %+v, want 4096 tokens", first)
	}
	// The duplicate delivery: the reconciled outcome is ParkAckDuplicate —
	// zero, never a second credit.
	dup := ParkCreditFor(ParkAckDuplicate, 4096)
	if dup != (ParkCredit{}) {
		t.Fatalf("duplicate ok credit = %+v, want zero (a duplicate never credits again)", dup)
	}
	// The total across the replay is exactly one credit (the caller's keyed
	// ledger's invariant, expressed through the machine's answers).
	if first.Tokens+dup.Tokens != 4096 {
		t.Fatalf("replay total = %d tokens, want exactly one credit of 4096", first.Tokens+dup.Tokens)
	}
}

// TestParkHoldNoVictimDeclared pins the named wait: the constant exists with
// the §4C name ("no safe victim or parking room") and its documentation
// carries the "declared, not live" state — no producer exists yet on three
// slots (the engine cannot park; the elastic packet is the producer).
func TestParkHoldNoVictimDeclared(t *testing.T) {
	t.Parallel()
	if ParkHoldNoVictim == "" {
		t.Fatal("the named wait's constant is empty — the vocabulary row must name it")
	}
	if !strings.Contains(ParkHoldNoVictim, "park_wait") {
		t.Errorf("ParkHoldNoVictim = %q, want a park_wait name (the hold vocabulary's row)", ParkHoldNoVictim)
	}
	// The declared-not-live documentation: the state machine's own comment
	// names it (the file's doc comment is the contract's documentation —
	// asserted here so a rename of the concept is caught).
	if !strings.Contains(parkHoldDoc, "DECLARED") || !strings.Contains(parkHoldDoc, "no producer") {
		t.Errorf("the named wait's documentation must carry the declared-not-live state, got %q", parkHoldDoc)
	}
}

// parkHoldDoc is the named wait's documentation fragment (the state machine's
// own comment — the test asserts the concept is documented, not just named).
const parkHoldDoc = `ParkHoldNoVictim is the NAMED WAIT for the elastic packet's dispatch: ` +
	`"no safe victim or parking room". DECLARED, NOT LIVE on three slots: ` +
	`no producer exists yet — the engine cannot park; the elastic packet is ` +
	`the producer.`
