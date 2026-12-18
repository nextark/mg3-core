package cmdcore

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// A render row shows its model and, while it runs, its step of steps
// (core/control/queue/PLAN.md C.6); a render job no executor slot waits for says so.
func TestQueueRowShowsRenderSteps(t *testing.T) {
	t.Parallel()
	running := MapQueueRow(state.QueueItem{Persona: "worker", Subject: "site-c s3", Card: "card-b", Running: true,
		Priority: 2, Render: true, RenderModel: "render-model", Step: 12, Steps: 30, HasSteps: true, StartedAt: 5}, 10)
	if running.Who != "RENDER-MODEL 12/30" || running.Card != "CARD-B" || running.Priority != "P2" {
		t.Fatalf("running render row = %+v, want RENDER-MODEL 12/30 on the CARD-B at P2", running)
	}
	early := MapQueueRow(state.QueueItem{Persona: "worker", Running: true, Priority: 2, Render: true, RenderModel: "render-model"}, 10)
	if early.Who != "RENDER-MODEL" {
		t.Fatalf("render row before its first progress = %q, want the model alone", early.Who)
	}
	waiting := MapQueueRow(state.QueueItem{Persona: "worker", Priority: 3, Render: true, RenderModel: "render-model-2",
		Hold: "executor_absent", QueuedAt: 5}, 10)
	if waiting.Who != "RENDER-MODEL-2" || waiting.Waits != "NO EXECUTOR" {
		t.Fatalf("waiting render row = %+v, want RENDER-MODEL-2, NO EXECUTOR", waiting)
	}
}

// Running rows are never grouped (operator 2026-12-14: "dont group the running
// ones, only same things queued should get grouped"): every running job is its
// own line, because each is a live job with its own grace running down. Only
// identical WAITING rows collapse into one counted row.
func TestRunningRowsNeverGroup(t *testing.T) {
	t.Parallel()
	k := NewCore("group", nil, nil)
	k.clock = time.Unix(1000, 0)
	k.queue = []state.QueueItem{
		{JobID: "r1", Running: true, Persona: "guard", Priority: 1, StartedAt: 900, FreesIn: 200},
		{JobID: "r2", Running: true, Persona: "guard", Priority: 1, StartedAt: 950, FreesIn: 180},
		{JobID: "r3", Running: true, Persona: "guard", Priority: 1, StartedAt: 990, FreesIn: 160},
		{JobID: "w1", Persona: "drift", Priority: 3, QueuedAt: 900},
		{JobID: "w2", Persona: "drift", Priority: 3, QueuedAt: 910},
		{JobID: "w3", Persona: "drift", Priority: 3, QueuedAt: 920},
	}
	k.composeQueueRows()
	// Three running rows stay three rows; three identical waiting rows become
	// one row carrying the count.
	running, waiting := 0, 0
	for i := range k.qrows {
		if k.qrows[i].running {
			running++
			if k.qrows[i].count != 1 {
				t.Errorf("running row %d carries a count %d, want 1", i, k.qrows[i].count)
			}
		} else {
			waiting += k.qrows[i].count
			if k.qrows[i].count != 3 {
				t.Errorf("waiting row %d carries count %d, want 3", i, k.qrows[i].count)
			}
		}
	}
	if running != 3 {
		t.Errorf("running rows = %d, want 3 (never grouped)", running)
	}
	if waiting != 3 {
		t.Errorf("waiting count = %d, want 3", waiting)
	}
	// The stats still read the jobs, not the rows.
	_, mono := panetest.Fonts(t)
	a := mono.Atlas(20)
	if line := string(k.statsLine(make([]byte, 0, 64), 1<<20, a)); line != "3 RUNNING · 3 WAITING" {
		t.Errorf("stats = %q, want the job totals", line)
	}
}
