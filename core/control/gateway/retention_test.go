package gateway

// Generation-store finished retention: the store retained every terminal
// generation's replay result forever (unbounded growth of completion bodies
// beside the queue's). The retention mirrors the queue's finished-state cap
// (the reference's DEFAULT_QUEUE_STATE_RETAIN_FINISHED): a terminal
// generation keeps its replay result until it ages out of the newest
// window; active generations are never touched.

import (
	"path/filepath"
	"strconv"
	"testing"
)

func TestGenerationStoreFinishedRetention(t *testing.T) {
	s, err := openGenStore(filepath.Join(t.TempDir(), "generations.sqlite3"))
	if err != nil {
		t.Fatalf("openGenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	total := retainFinishedGenerations + 5
	for i := 0; i < total; i++ {
		now := float64(1_730_000_000 + i) // distinct write times: exactly the newest N survive
		id := "gen-" + strconv.Itoa(i)
		if err := s.upsert(Generation{GenID: id, QueueJobID: "q-" + id, State: "done"}, now); err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
		if err := s.setResult(id, `{"id":"chatcmpl-x"}`, now); err != nil {
			t.Fatalf("setResult %d: %v", i, err)
		}
	}

	for i := 0; i < total; i++ {
		id := "gen-" + strconv.Itoa(i)
		_, ok, err := s.get(id)
		if err != nil {
			t.Fatalf("get %d: %v", i, err)
		}
		if i < total-retainFinishedGenerations && ok {
			t.Errorf("old terminal generation %s retained beyond the finished window", id)
		}
		if i >= total-retainFinishedGenerations && !ok {
			t.Errorf("new terminal generation %s pruned inside the finished window", id)
		}
	}
}
