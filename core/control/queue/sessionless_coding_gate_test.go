package queue

// INV-queue-28 (the sessionless-coding gate, operator 2026-12-07): a persona
// declaring llm.coding serves OpenCode coder sessions; a job that names such a
// persona but carries NO session identity is a script or subagent riding the
// coder persona and is refused at admission by name. The refusal is the fix
// for the 2026-12-07 personaA incident: sessionless P5 research jobs under the
// 512K coder persona charged the coders' context budget and refused the
// operator's coders. The `general` persona (registered without llm.coding) is
// the sanctioned home for sessionless jobs, and the refusal message names it.

import (
	"strings"
	"testing"
	"time"
)

// TestSessionlessCodingPersonaRefused: the three discriminating cases of the
// gate. A sessionless admit of an llm.coding persona is refused with a named
// error that points at `general`; the SAME persona WITH a session identity is
// admitted (the coder path is untouched); a non-coding persona is admitted
// sessionless (scripts/testing keep their lane).
func TestSessionlessCodingPersonaRefused(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// (1) sessionless coding persona: REFUSED, named, pointing at `general`.
	r := q.Admit(AdmitInput{Subject: "service:script", Persona: "model-coding"})
	if r.Error == nil {
		t.Fatalf("sessionless admit of the llm.coding persona = admitted, want refusal (INV-queue-28)")
	}
	admErr, ok := r.Error.(*AdmissionError)
	if !ok {
		t.Fatalf("refusal = %T %v, want *AdmissionError", r.Error, r.Error)
	}
	if admErr.Field != "session" {
		t.Errorf("refusal field = %q, want \"session\" (the named discriminator)", admErr.Field)
	}
	if !strings.Contains(admErr.Message, "general") {
		t.Errorf("refusal message = %q, want it to name the `general` persona", admErr.Message)
	}
	if r.Retryable {
		t.Errorf("refusal marked retryable, want terminal (a sessionless job never becomes a coder job by retrying)")
	}

	// (2) the same persona WITH a session identity: admitted (the coder path).
	v := 3
	sess := q.Admit(AdmitInput{Subject: "service:coder", Persona: "model-coding", Priority: &v, SessionID: "ses-coder"})
	if sess.Error != nil {
		t.Fatalf("sessioned admit of the coding persona = refused (%v), want admitted", sess.Error)
	}
	if sess.Job.SessionID != "ses-coder" {
		t.Errorf("row session = %q, want ses-coder", sess.Job.SessionID)
	}

	// (2b) NativeSession alone also discriminates (the x-opencode-session-id
	// header is a session identity).
	native := q.Admit(AdmitInput{Subject: "service:native", Persona: "model-coding", Priority: &v, NativeSession: "ses-native"})
	if native.Error != nil {
		t.Fatalf("native-sessioned admit of the coding persona = refused (%v), want admitted", native.Error)
	}

	// (3) a non-coding persona is admitted sessionless (the scripts/testing
	// lane — the fixture's model-chat declares llm.chat only).
	chat := q.Admit(AdmitInput{Subject: "service:chat", Persona: "model-chat", Priority: &v})
	if chat.Error != nil {
		t.Fatalf("sessionless admit of the non-coding persona = refused (%v), want admitted", chat.Error)
	}

	// The refused job left NO durable row: the gate rules before the insert.
	if _, err := q.Get(sess.Job.JobID); err != nil {
		t.Fatalf("get sessioned row: %v", err)
	}
}

// TestSessionlessCodingGateIsNotVacuous: mutation proof — the gate keys on the
// session identity ALONE, not on the persona's name shape. A persona whose
// name LOOKS like a coder ("model-coder-6") but declares no llm.coding is admitted
// sessionless; a persona named like a chat persona ("model-chat-6") that DECLARES
// llm.coding is refused sessionless. The registry data rules, never the name.
func TestSessionlessCodingGateIsNotVacuous(t *testing.T) {
	t.Parallel()
	reg := loadFixture(t, map[string]string{
		"models.json": modelsJSON,
		"cards.json":  cardsJSON,
		"personas.json": `{"personas":[
			{"persona":"model-coder-6","capabilities":["llm.chat"],"model":"model-coding","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3},
			{"persona":"model-chat-6","capabilities":["llm.coding"],"model":"model-chat","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3}
		]}`,
	})
	q := newHarnessRegistry(t, NewFakeClock(time.Unix(1_730_000_000, 0)), reg)
	t.Cleanup(func() { _ = q.Close() })

	// A chat-named persona declaring llm.coding IS gated: the capability rules.
	r := q.Admit(AdmitInput{Subject: "service:x", Persona: "model-chat-6"})
	if r.Error == nil {
		t.Fatalf("sessionless admit of an llm.coding persona named 'model-chat-6' = admitted, want refusal")
	}
	if admErr, ok := r.Error.(*AdmissionError); !ok || admErr.Field != "session" {
		t.Fatalf("refusal = %v, want a named session refusal", r.Error)
	}

	// A coder-named persona WITHOUT llm.coding is NOT gated: scripts keep it.
	v := 3
	ok := q.Admit(AdmitInput{Subject: "service:y", Persona: "model-coder-6", Priority: &v})
	if ok.Error != nil {
		t.Fatalf("sessionless admit of a non-coding persona named 'model-coder-6' = refused (%v), want admitted", ok.Error)
	}
}

// TestSessionlessCodingGateAppliesToIdempotentAdmit: the gate rules BEFORE the
// adopt path — a uid'd sessionless coding admit is refused identically (the
// idempotent identity never changes; retrying cannot make it a coder job).
func TestSessionlessCodingGateAppliesToIdempotentAdmit(t *testing.T) {
	t.Parallel()
	q := newHarness(t, NewFakeClock(time.Unix(1_730_000_000, 0)))

	r := q.Admit(AdmitInput{Subject: "service:script", UID: "uid-script-1", Persona: "model-coding"})
	if r.Error == nil {
		t.Fatalf("uid'd sessionless admit of the coding persona = admitted, want refusal")
	}
	if admErr, ok := r.Error.(*AdmissionError); !ok || admErr.Field != "session" {
		t.Fatalf("refusal = %v, want a named session refusal", r.Error)
	}
}