package arbiter

// Refusal-state mapping at the lease API's wire boundary (refusalstate.go).
// These tests read the enum from shared/spec/lease.json ITSELF — the spec is
// the one vocabulary owner, and a spec change fails here until the mapping
// table is reconciled with it (never a copied list).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// allRefusalKinds enumerates the COMPLETE internal refusal-bucket set (the
// constants declared in types.go). Referencing the constants themselves
// couples this list to the declarations at compile time: renaming a bucket
// breaks this file, and types.go's comment obliges every NEW bucket to land
// in refusalStateTable or refusalStateGaps and here — otherwise it would leak
// onto a caller's wire unmapped.
var allRefusalKinds = []string{
	refusalKindPriorityLow,
	refusalKindNoCard,
	refusalKindStillExpiring,
	refusalKindNotReady,
	refusalKindInsufficientVRAM,
	refusalKindOther,
	refusalKindHigherPriorityWaiter,
	refusalKindHolderUnproven,
	refusalKindOwnerUnproven,
	refusalKindDeferred,
	refusalKindFenced,
	refusalKindQueueBusy,
	refusalKindStopFailed,
	refusalKindHostLock,
	refusalKindCardLocked,
}

// specRefusalStates parses shared/spec/lease.json's RefusalState enum.
func specRefusalStates(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "shared", "spec", "lease.json"))
	if err != nil {
		t.Fatalf("read shared/spec/lease.json (the one vocabulary owner): %v", err)
	}
	var doc struct {
		Defs struct {
			RefusalState struct {
				Enum []string `json:"enum"`
			} `json:"RefusalState"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse shared/spec/lease.json: %v", err)
	}
	if len(doc.Defs.RefusalState.Enum) == 0 {
		t.Fatal("shared/spec/lease.json's RefusalState enum is missing or empty")
	}
	enum := map[string]bool{}
	for _, s := range doc.Defs.RefusalState.Enum {
		enum[s] = true
	}
	return enum
}

// TestEveryRefusalBucketMapsToASpecValidState is the mapping-table proof:
// every internal bucket maps to a value in the spec's RefusalState enum, the
// table carries no stray entries, and the only bucket allowed to stay
// unmapped is the declared PARENT DECISION NEEDED gap (refusalKindOther) — a
// second gap is a decision nobody made.
func TestEveryRefusalBucketMapsToASpecValidState(t *testing.T) {
	enum := specRefusalStates(t)
	kinds := map[string]bool{}
	for _, kind := range allRefusalKinds {
		kinds[kind] = true
		got, ok := refusalState(kind)
		if !ok {
			if !refusalStateGaps[kind] {
				t.Errorf("refusal bucket %q maps to no spec state and is not a declared gap — it would leak onto the wire unmapped (PARENT DECISION NEEDED)", kind)
			}
			continue
		}
		if refusalStateGaps[kind] {
			t.Errorf("refusal bucket %q is both mapped (%q) and a declared gap", kind, got)
		}
		if !enum[got] {
			t.Errorf("refusal bucket %q maps to %q, which is not shared/spec/lease.json's RefusalState (one vocabulary owner — the spec)", kind, got)
		}
	}
	if len(refusalStateGaps) != 1 || !refusalStateGaps[refusalKindOther] {
		t.Errorf("the unmapped-gap set = %v, want exactly {%q} (any other gap needs a parent decision)", refusalStateGaps, refusalKindOther)
	}
	for k := range refusalStateTable {
		if !kinds[k] {
			t.Errorf("refusalStateTable maps %q, which is not a declared refusal bucket", k)
		}
	}
}

// TestWireRoundTripCarriesTheSpecRefusalState is the wire proof: marshaling a
// Result exactly as the gateway does (wrapLeaseResult marshals the arbiter's
// Result verbatim) carries the MAPPED state for every bucket, and every mapped
// wire state validates against the spec enum. The declared gap passes through
// unmapped — asserted explicitly so it can never grow silently.
func TestWireRoundTripCarriesTheSpecRefusalState(t *testing.T) {
	enum := specRefusalStates(t)
	for _, kind := range allRefusalKinds {
		res := Result{
			State:      kind,
			RetryAfter: retryFlipSecs * time.Second,
			Refusal:    refuse(Request{Reason: "probe"}, "probe"),
		}
		b, err := json.Marshal(res) // the gateway's exact wire path
		if err != nil {
			t.Fatalf("marshal Result{%q}: %v", kind, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("decode wire form of {%q}: %v", kind, err)
		}
		got, _ := m["state"].(string)
		want, ok := refusalState(kind)
		if ok {
			if got != want {
				t.Errorf("bucket %q: wire state = %q, want the mapped %q", kind, got, want)
			}
			if !enum[got] {
				t.Errorf("bucket %q: wire state %q is outside shared/spec/lease.json's RefusalState enum", kind, got)
			}
			continue
		}
		if !refusalStateGaps[kind] {
			t.Errorf("bucket %q is unmapped and not a declared gap", kind)
		}
		if got != kind {
			t.Errorf("declared gap %q must pass through unmapped on the wire, got %q", kind, got)
		}
	}
}

// TestWireRoundTripPassesSuccessStatesThrough pins the mapping's other half:
// the success outcomes (and any caller-owned state) are never rewritten. The
// cooperative-yield OUTCOME ("yielded") is deliberately absent: the frozen
// schemas give it no pass-through name (an acquire response is GrantedResponse
// | RefusedResponse and RefusedResponse.state is the closed RefusalState enum),
// so its wire name is the refusal table's busy row — pinned by
// TestYieldOutcomeMapsToTheSpecBusyState below. The earlier pin that "yielded"
// passed through unmapped was body↔spec drift: shared/spec/lease.json is the
// one vocabulary owner and carries no "yielded" value.
func TestWireRoundTripPassesSuccessStatesThrough(t *testing.T) {
	for _, state := range []string{"granted", "renewed", "released", DemandRecorded} {
		b, err := json.Marshal(Result{State: state})
		if err != nil {
			t.Fatalf("marshal Result{%q}: %v", state, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("decode wire form of {%q}: %v", state, err)
		}
		if got, _ := m["state"].(string); got != state {
			t.Errorf("success state %q was rewritten to %q on the wire", state, got)
		}
	}
}

// TestYieldOutcomeMapsToTheSpecBusyState pins the acquire-side cooperative-
// yield outcome's wire name (the outcome-state mapping in refusalstate.go):
// the wire form carries the spec's `busy` (and validates against the frozen
// RefusalState enum) while the Go-side State keeps "yielded" for the invariant
// suite.
func TestYieldOutcomeMapsToTheSpecBusyState(t *testing.T) {
	enum := specRefusalStates(t)
	res := Result{State: "yielded", Yielded: true, YieldPriority: 2,
		YieldReason: refusalKindHigherPriorityWaiter}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal Result{yielded}: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode wire form: %v", err)
	}
	got, _ := m["state"].(string)
	if got != "busy" {
		t.Errorf("yielded outcome: wire state = %q, want %q (the refusal table's 'the holder yields at its next job boundary' row)", got, "busy")
	}
	if !enum[got] {
		t.Errorf("yielded outcome: wire state %q is outside shared/spec/lease.json's RefusalState enum", got)
	}
	if res.State != "yielded" {
		t.Errorf("the Go-side State was rewritten to %q, want the finer outcome kept", res.State)
	}
}
