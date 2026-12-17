package queue

import (
	"testing"
	"time"
)

func TestP1RenderBatchUsesReadyWorkOnEachCard(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.card.loaded["GPU-B"] = "render:flux3"
	now := float64(f.clk.Now().Unix())
	warm := Job{JobID: "flux", Kind: KindRender, Status: StatusQueued, Priority: 1,
		RenderModel: "flux3", Chain: []string{"GPU-B"}, QueuedAt: now - 30}
	cold := Job{JobID: "krea", Kind: KindRender, Status: StatusQueued, Priority: 1,
		RenderModel: "krea2", Chain: []string{"GPU-A", "GPU-B", "GPU-C"}, QueuedAt: now - 30}
	rows := []Job{warm, cold}
	gate := func(warmFree bool) *entryGate {
		g := f.q.order.newEntryGate(rows, now, everyEntry, nil)
		g.planP1Render(rows, func(j Job, entry string) bool {
			return entry != "GPU-A" && (j.JobID != warm.JobID || warmFree)
		})
		return g
	}
	g := gate(true)
	if !g.deferred(cold, "GPU-B") || g.deferred(cold, "GPU-C") {
		t.Fatal("a ready warm batch should hold the cold render on B, leaving C available")
	}
	if gate(false).deferred(cold, "GPU-B") {
		t.Fatal("warm work without an eligible slot must not hold the fallback card")
	}
	f.q.order.noteRefused(warm.JobID, now+time.Minute.Seconds())
	if gate(true).deferred(cold, "GPU-B") {
		t.Fatal("a warm job in refusal cooldown must not hold the fallback card")
	}
}

func TestDueRenderWaitsForCodingToolFollowup(t *testing.T) {
	t.Parallel()
	p := newSatPump(t)
	p.seam.busy[satCardD] = true // render has only the coder's card available
	first := p.admit("coder-first", "model-chat", "coder", 1, true)
	if got := p.dispatchOne(); got != first || p.entryOf(first) != satCardB {
		t.Fatalf("coding turn = %q on %s", got, p.entryOf(first))
	}
	render := p.admitRender("due-during-tool-gap", 1)
	p.clk.Advance(time.Duration(p.q.order.bw.BandWaitSecs(1)) * time.Second)
	p.finish(first, true)

	before := len(p.seam.offers)
	if got := p.dispatchOne(); got != "" || len(p.seam.offers) != before {
		t.Fatalf("render was offered during the tool gap: %v", p.seam.offers[before:])
	}
	if held := p.q.WaitHolds()[render]; held.Reason != string(CanaryFollowupDeferred) {
		t.Fatalf("render hold = %+v, want tool-follow-up hold", held)
	}

	p.clk.Advance(time.Second)
	follow := p.admit("coder-follow-up", "model-chat", "coder", 1, true)
	if got := p.dispatchOne(); got != follow {
		t.Fatalf("follow-up dispatch = %q, want %q", got, follow)
	}
	p.finish(follow, true)
	p.clk.Advance(time.Duration(p1GapGrace(true)) * time.Second)
	if got := p.dispatchOne(); got != render {
		t.Fatalf("render after grace = %q, want %q", got, render)
	}
}
