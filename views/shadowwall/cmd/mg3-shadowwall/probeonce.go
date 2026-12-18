package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// probeOnceBudget bounds the whole pass; every collector bounds its own
// sources well inside it, so this only guards a wedged subprocess.
const probeOnceBudget = 30 * time.Second

// runProbeOnce is the wall's section check: every live collector once,
// concurrently, then one row per collector and the JSON its domain published.
// Run it as the service user to see what the deployed wall can actually
// reach. No console, no backend, and an in-memory seen store: nothing persists.
func runProbeOnce(w io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeOnceBudget)
	defer cancel()
	store := state.NewStore(nil)
	return reportTasks(ctx, w, store, liveTasks(store, OpenSeen("")))
}

// reportTasks runs the tasks and writes the report. A failed collector is
// the returned error, so the exit code answers "is every section wired".
func reportTasks(ctx context.Context, w io.Writer, store *state.Store, tasks []collectTask) error {
	errs := make([]error, len(tasks))
	var wg sync.WaitGroup
	for i, t := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = fetchOnce(ctx, store, t)
		}()
	}
	wg.Wait()

	published, err := snapshotByDomain(store)
	if err != nil {
		return err
	}
	failed := 0
	for i, t := range tasks {
		if errs[i] != nil {
			failed++
			fmt.Fprintf(w, "FAIL %-13s %-10s %v\n", t.name, t.domain, errs[i])
			continue
		}
		fmt.Fprintf(w, "ok   %-13s %-10s %s\n", t.name, t.domain, published[string(t.domain)])
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d collectors failed", failed, len(tasks))
	}
	return nil
}

// snapshotByDomain keys the published snapshot by domain: each Snapshot
// field's JSON name is its domain name.
func snapshotByDomain(store *state.Store) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(store.View().Snapshot)
	if err != nil {
		return nil, fmt.Errorf("probe report: %w", err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("probe report: %w", err)
	}
	return out, nil
}
