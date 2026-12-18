package adapt

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

const (
	renderEntry = "card-GPU-43ae43e7-3f09-9469-fcc5-1985ddba6200"
	renderJob   = "render-v1-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var renderCards = []state.GPUCard{{ID: "card-a", UUID: "GPU-080d3cae-f335-e2f2-bad4-ec8eb560cbed"},
	{ID: "card-b", UUID: "GPU-43ae43e7-3f09-9469-fcc5-1985ddba6200"}}

// renderSnapshot is the gateway sample of a render job running on the card-b: its
// row with progress, the render lane's lease, and a finished render generation.
func renderSnapshot() gwmon.Snapshot {
	return gwmon.Snapshot{
		Rows: []gwmon.Row{{JobID: renderJob, Status: "running", Priority: 2, Persona: "worker", Entry: renderEntry,
			Kind: "render", RenderModel: "render-model", Media: "video",
			Progress: &gwmon.Progress{Phase: "sampling", Step: 12, Steps: 30, Rate: 1.8, Unit: "it/s"}}},
		Leases: []gwmon.Lease{{LeaseID: "render:" + renderJob, Card: renderEntry, Priority: 2, ActiveJobID: renderJob, Phase: "active"}},
		Generations: []gwmon.Generation{{JobID: "render-v1-old", Model: "render:render-model", Card: renderEntry,
			FinishedTS: float64(evtT0.Add(-time.Minute).Unix()), Kind: "render", Executor: "worker", Steps: 30, Rate: 1.8, RateUnit: "it/s"}},
	}
}

// The card a render job runs is held by its executor, runs its model and paces at
// its progress rate in its own unit; the queue row carries the model and the steps.
func TestBackendsAndQueueCarryTheRenderJob(t *testing.T) {
	t.Parallel()
	s := renderSnapshot()
	hosts := FromBackends(s, renderCards)
	h := hosts.Cards[1]
	if !h.Render || h.Holder != "WORKER" || h.Model != "RENDER-MODEL" || !h.HasPace || h.TokPerSec != 1.8 || h.RateUnit != "it/s" {
		t.Fatalf("card-b host row = %+v, want WORKER running RENDER-MODEL at 1.8 it/s", h)
	}
	q := FromQueue(s, renderCards)
	if len(q.Items) != 1 {
		t.Fatalf("queue items = %+v, want the render row and no lease-only pseudo row", q.Items)
	}
	it := q.Items[0]
	if !it.Render || it.RenderModel != "render-model" || it.Step != 12 || it.Steps != 30 || !it.HasSteps || it.Card != "card-b" {
		t.Fatalf("queue item = %+v", it)
	}
}

// A finished render generation reads card, executor, model, steps and rate in the
// feed: CARD-B · WORKER · RENDER-MODEL · 30 STEPS · 1.8 IT/S.
func TestEventsRenderLine(t *testing.T) {
	t.Parallel()
	tr := NewEventTracker(evtT0)
	s := world()
	s.GPU.Cards = renderCards
	s.Command = FromGW(renderSnapshot())
	got := texts(tr.Observe(live(s, evtT0)))
	want := "CARD-B · WORKER · RENDER-MODEL · 30 STEPS · 1.8 IT/S"
	if got != want+" | WALL STARTED" {
		t.Fatalf("feed = %q, want %q first", got, want)
	}
}
