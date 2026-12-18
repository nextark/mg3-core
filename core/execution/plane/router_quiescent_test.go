package plane

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// TestRouterQuiescentNamesTheFinishedJob (CO-65): when one job ends while
// another of the same capability still runs on another entry, the quiescent
// names the finished job — the release control writes to the durable
// generation row must cover exactly that job — and keeps the capability, so a
// control that ignores job_id never reads it as release-all.
func TestRouterQuiescentNamesTheFinishedJob(t *testing.T) {
	t.Parallel()
	snd := &wPSender{}
	r := newRouter(snd, nil, func(string) {}, func(wire.RuntimeGrant) {}, func(wire.ProfileDemand) {}, nil, nil, nil)
	r.jobs["done"] = &jobRecord{entry: wPEntry, capability: "llm.chat", running: true}
	r.jobs["still"] = &jobRecord{entry: "remote-other", capability: "llm.chat", running: true}

	if err := r.fail("done", "backend_error", "x"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	var got []wire.Quiescent
	for _, ev := range snd.evs {
		if q, ok := ev.(wire.Quiescent); ok {
			got = append(got, q)
		}
	}
	if len(got) != 1 || got[0] != (wire.Quiescent{JobID: "done", Capability: "llm.chat"}) {
		t.Fatalf("quiescent frames = %+v, want exactly {job_id: done, capability: llm.chat}", got)
	}
}
