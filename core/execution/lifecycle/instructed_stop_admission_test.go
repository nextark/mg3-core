package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

type gatedUnitStop struct {
	UnitControl
	entered, finish chan struct{}
}

func (u gatedUnitStop) Stop(ctx context.Context, unit string) error {
	close(u.entered)
	select {
	case <-u.finish:
		return u.UnitControl.Stop(ctx, unit)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestInstructedStopRejectsCompletionWhenStopWon(t *testing.T) {
	t.Parallel()
	var states []string
	m, card := unitManager(t, &fakeUnitControl{}, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	gate := gatedUnitStop{m.unitControl, make(chan struct{}), make(chan struct{})}
	m.unitControl = gate
	defer close(gate.finish)
	m.RecordGrant(wire.RuntimeGrant{Entry: card, Runtime: "model-chat", GrantID: "stop-first", JobID: "borrow", Decision: wire.RuntimeDecisionStop, ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
	select {
	case <-gate.entered:
	case <-time.After(time.Second):
		t.Fatal("instructed stop never started")
	}
	if _, err := b.Complete(context.Background(), "late", nil, card); err == nil || b.Serving() {
		t.Fatal("new completion entered the stopped unit")
	}
}
