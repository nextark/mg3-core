package gateway

// The coder-stream identity/resume vocabulary's contract (the original port):
// advisory fields never re-mint, a transport retry of the same turn adopts
// the same uid, a deliberate cancel is never interrupted, and the resume
// identity is deterministic.

import "testing"

func TestTurnUIDIsStableAcrossAdvisoryFieldsAndKeyOrder(t *testing.T) {
	t.Parallel()
	a := []byte(`{"_latency_class":"interactive_coder","session_id":"ses-1","messages":[{"role":"user","content":"hi"}],"model":"card-a-q6","routing":{"card":"x"},"id":"a1","job_id":"j1","native_session_id":"n1"}`)
	b := []byte(`{"model":"card-a-q6","native_session_id":"n2","messages":[{"role":"user","content":"hi"}],"session_id":"ses-1","_latency_class":"interactive_coder","routing":{"card":"y"},"id":"a2","job_id":"j2"}`)
	ua, ok := TurnUID(a)
	if !ok {
		t.Fatal("coder body not recognized")
	}
	ub, ok := TurnUID(b)
	if !ok {
		t.Fatal("coder body not recognized (b)")
	}
	if ua != ub {
		t.Fatalf("advisory fields or key order re-minted the identity: %s != %s", ua, ub)
	}
	if len(ua) != 64 {
		t.Fatalf("uid is not 64 hex: %q", ua)
	}
}

func TestTurnUIDIsScopedToTheCoderClass(t *testing.T) {
	t.Parallel()
	// The identity is the THE ORIGINAL-GATED class only (the 2026-11-01 personaA
	// incident: a generalized form collapsed personaA's intentional identical
	// submits into adopted rows and broke its video pipeline). A caller that
	// sends N identical bodies as N intended jobs must keep N jobs.
	if _, ok := TurnUID([]byte(`{"model":"root","messages":[]}`)); ok {
		t.Fatal("a non-coder body must not mint an identity")
	}
	if _, ok := TurnUID([]byte(`not json`)); ok {
		t.Fatal("a non-object body must not mint")
	}
	coder := []byte(`{"_latency_class":"interactive_coder","session_id":"ses-1","messages":[{"role":"user","content":"hi"}]}`)
	if _, ok := TurnUID(coder); !ok {
		t.Fatal("the interactive-coder class must mint its identity")
	}
}

func TestTurnUIDDistinguishesRealContent(t *testing.T) {
	t.Parallel()
	a := []byte(`{"_latency_class":"interactive_coder","session_id":"ses-1","messages":[{"role":"user","content":"hi"}]}`)
	b := []byte(`{"_latency_class":"interactive_coder","session_id":"ses-1","messages":[{"role":"user","content":"different"}]}`)
	ua, _ := TurnUID(a)
	ub, _ := TurnUID(b)
	if ua == ub {
		t.Fatal("different turns must not share an identity")
	}
}

func TestSuccessorUIDIsDeterministicAndDistinct(t *testing.T) {
	t.Parallel()
	if SuccessorUID("x") != SuccessorUID("x") {
		t.Fatal("successor must be deterministic")
	}
	if SuccessorUID("x") == SuccessorUID("y") || SuccessorUID("x") == "x" {
		t.Fatal("successor must be a fresh identity")
	}
}

func TestInterruptedCoderTerminalOnlyForTheDisconnectCancel(t *testing.T) {
	t.Parallel()
	if !InterruptedCoderTerminal("cancelled", cancelReasonClientGone) {
		t.Fatal("a stream-disconnect cancel is the interrupted class")
	}
	if InterruptedCoderTerminal("cancelled", "user_escalation") {
		t.Fatal("a deliberate cancel must never resume")
	}
	if InterruptedCoderTerminal("error", "") {
		t.Fatal("an error terminal is not the disconnect class (see the port notes)")
	}
	if InterruptedCoderTerminal("done", cancelReasonClientGone) {
		t.Fatal("a completed turn is not interrupted")
	}
}

func TestResumableGenerationNeedsAllFourFacts(t *testing.T) {
	t.Parallel()
	ok := ResumableGeneration("interrupted", true, "", "succ")
	if !ok {
		t.Fatal("interrupted + released + empty prefix + successor must resume")
	}
	for name, args := range map[string][4]any{
		"not marked interrupted": {"done", true, "", "succ"},
		"ownership not released": {"interrupted", false, "", "succ"},
		"partial prefix":         {"interrupted", true, "partial", "succ"},
		"no successor":           {"interrupted", true, "", ""},
	} {
		a := args
		if ResumableGeneration(a[0].(string), a[1].(bool), a[2].(string), a[3].(string)) {
			t.Fatalf("%s must never resume", name)
		}
	}
}
