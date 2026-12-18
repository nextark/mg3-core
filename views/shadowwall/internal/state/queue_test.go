package state

import "testing"

// The queue domain carries the metrics read with its rows (core/control/queue/PLAN.md
// §7): a publish that kept only the rows drew RELOADS 1H 0 and no idle row.
func TestSetQueueKeepsTheMetrics(t *testing.T) {
	t.Parallel()
	s := NewStore(nil)
	s.SetQueue(QueueTable{Items: []QueueItem{{JobID: "j"}}, Reloads1h: 4,
		IdleWithWork: []IdleWithWork{{Entry: "card-b", Since: 1, Persona: "guard", Priority: 3, Hold: "none"}},
		LockWord:     "ENGINE-LOCK"})
	q := s.View().Queue
	if len(q.Items) != 1 || q.Reloads1h != 4 || len(q.IdleWithWork) != 1 || q.IdleWithWork[0].Entry != "card-b" {
		t.Fatalf("queue = %+v, want the rows, the reloads and the idle entry", q)
	}
	if q.LockWord != "ENGINE-LOCK" {
		t.Errorf("lock word = %q, want ENGINE-LOCK", q.LockWord)
	}
}
