package wire

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// decodableSamples is one valid event of every kind DecodePayload owns.
func decodableSamples() []Event {
	profile := "model-small"
	return []Event{
		Dispatched{JobID: "j1", Persona: "model-chat", Capability: "llm.chat", Priority: 2,
			Entry: "remote-device-b", Payload: json.RawMessage(`{"messages":[]}`)},
		Cancel{JobID: "j1", Reason: "operator"},
		CancelAck{JobID: "j1", State: CancelAckStateCancelling},
		OfferAck{JobID: "j1", Outcome: OfferOutcomeAccepted},
		Chunk{JobID: "j1", Delta: `{"content":" the"}`, At: 1.5},
		Progress{JobID: "j1", Bytes: 4096, At: 2.5},
		Result{JobID: "j1", Payload: json.RawMessage(`{"choices":[]}`), ToolFollowup: true,
			ExecutedRuntime: "model-chat", Status: ResultStatusDone, At: 3.5},
		Err{JobID: "j1", Code: CodeResultInvalid, Msg: "no choices", At: 4.5},
		Quiescent{JobID: "j1", Capability: "llm.chat", SessionID: "s1"},
		ProfileState{Ready: true, Profiles: map[string]string{"remote-device-b": profile}},
		RuntimeGrant{Entry: "card-a", Runtime: "model-chat", Decision: RuntimeDecisionStart,
			GrantID: "g1", JobID: "j1", ExpiresAt: 1_761_000_900},
		RuntimeWake{Entry: "remote-device-b", Token: "t"},
		ProfileDemand{DemandID: "pd-0123456789abcdef", Entry: "remote-device-b", Profile: &profile,
			Source: ProfileDemandSourceQueue, DemandOnly: true, At: 1_761_000_000.5, Priority: 3},
	}
}

// Every kind decodes from its bare payload (the frame form) to exactly the
// event DecodeEvent reads from the kind-tagged object: one decoder, two entry
// points.
func TestDecodePayloadMatchesDecodeEvent(t *testing.T) {
	t.Parallel()
	for _, want := range decodableSamples() {
		t.Run(want.Kind(), func(t *testing.T) {
			t.Parallel()
			payload, err := json.Marshal(want)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got, err := DecodePayload(want.Kind(), payload)
			if err != nil {
				t.Fatalf("DecodePayload: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("DecodePayload = %#v, want %#v", got, want)
			}
			tagged := append([]byte(`{"kind":"`+want.Kind()+`",`), payload[1:]...)
			viaEvent, err := DecodeEvent(tagged)
			if err != nil {
				t.Fatalf("DecodeEvent: %v", err)
			}
			if !reflect.DeepEqual(got, viaEvent) {
				t.Errorf("DecodePayload = %#v, DecodeEvent = %#v: the two entry points disagree", got, viaEvent)
			}
		})
	}
}

// A payload that is valid JSON but not an object is the named decode_event
// error for every kind — never a panic, never a zero-value event (null into
// a struct is a silent no-op in encoding/json).
func TestDecodePayloadRejectsNonObjectPayload(t *testing.T) {
	t.Parallel()
	for _, sample := range decodableSamples() {
		for _, payload := range []string{`1`, ` 1`, `null`, `"x"`, `true`, `[]`, `[{}]`} {
			ev, err := DecodePayload(sample.Kind(), json.RawMessage(payload))
			var we *WireError
			if !errors.As(err, &we) || we.Code != "decode_event" || ev != nil {
				t.Errorf("DecodePayload(%s, %s) = (%#v, %v), want (nil, decode_event)", sample.Kind(), payload, ev, err)
			}
		}
	}
}

// An empty object is decided by the kind's own Validate, not by a syntax
// accident: a job kind without its job_id is refused, while the documented
// valid-empty forms decode (job.quiescent's release-all, profile.state's
// nothing-loaded report).
func TestDecodePayloadEmptyObjectIsTheKindsVerdict(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{EventDispatched, EventCancel, EventCancelAck, EventOfferAck,
		EventChunk, EventProgress, EventResult, EventError} {
		if _, err := DecodePayload(kind, json.RawMessage(`{}`)); err == nil {
			t.Errorf("DecodePayload(%s, {}) accepted a job event without a job_id", kind)
		}
	}
	if ev, err := DecodePayload(EventQuiescent, json.RawMessage(`{}`)); err != nil || ev != (Quiescent{}) {
		t.Errorf("DecodePayload(job.quiescent, {}) = (%#v, %v), want the release-all Quiescent{}", ev, err)
	}
	if ev, err := DecodePayload(EventProfileState, json.RawMessage(`{}`)); err != nil || !reflect.DeepEqual(ev, ProfileState{}) {
		t.Errorf("DecodePayload(profile.state, {}) = (%#v, %v), want the empty report", ev, err)
	}
}
