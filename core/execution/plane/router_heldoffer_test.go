package plane

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// TestRouterAnswersBusyAFrameForAJobAnotherEntryHolds (N-4b): the router is
// the one execution-side reader that sees every frame of a job in order. A
// frame for a job whose earlier frame another entry holds (offered and
// unanswered, or running) is answered busy, naming its own frame, and never
// routed: the dropped frame's slow accept and a fresh accept elsewhere cannot
// both run the job.
func TestRouterAnswersBusyAFrameForAJobAnotherEntryHolds(t *testing.T) {
	t.Parallel()
	for _, running := range []bool{false, true} {
		snd := &wPSender{}
		r := newRouter(snd, nil, func(string) {}, func(wire.RuntimeGrant) {}, func(wire.ProfileDemand) {}, nil, nil, nil)
		r.bind("remote-other", "other-key", nil)
		held := &jobRecord{entry: wPEntry, capability: "llm.chat", running: running}
		r.jobs["j"] = held

		r.dispatch(wire.Dispatched{JobID: "j", Persona: "p", Capability: "llm.chat", Priority: 3,
			Entry: "remote-other", OfferSeq: 7, OfferEpoch: "pid:1:start:2"})

		want := wire.OfferAck{JobID: "j", OfferSeq: 7, OfferEpoch: "pid:1:start:2", Outcome: wire.OfferOutcomeBusy}
		if len(snd.evs) != 1 || snd.evs[0] != want {
			t.Fatalf("running=%t: answers = %+v, want exactly %+v", running, snd.evs, want)
		}
		if r.jobs["j"] != held || *held != (jobRecord{entry: wPEntry, capability: "llm.chat", running: running}) {
			t.Fatalf("running=%t: the holding entry's record changed: %+v", running, r.jobs["j"])
		}
	}
}
