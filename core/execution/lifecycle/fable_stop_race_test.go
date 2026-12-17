package lifecycle

import (
	"context"
	"github.com/nextark/mg3-core/core/wire"
	"testing"
	"time"
)

// A stop is queued while idle, then a completion starts before the serialized
// stop transaction can act. The actuation must not kill that completion.
func TestFableQueuedStopRevalidatesServingInsideStopTransaction(t *testing.T) {
	uc := &fakeUnitControl{}
	var states []string
	m, card := unitManager(t, uc, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	m.hostMu.Lock()
	m.RecordGrant(wire.RuntimeGrant{Entry: card, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "fable-queued-stop", JobID: "requester", ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
	// The RecordGrant gate saw idle. Stop cannot yet pass hostMu, while the
	// incoming completion's serving counter does not acquire that mutex.
	b.serving.Store(1)
	m.hostMu.Unlock()
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b.Stopped() {
			t.Fatal("queued instructed stop killed work that began before actuation")
		}
		time.Sleep(time.Millisecond)
	}
}
