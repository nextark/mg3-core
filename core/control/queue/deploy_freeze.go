package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// AdmissionBoundary orders a gateway lease operation against a deploy freeze.
// In-flight work may renew and release; the caller decides whether a request
// is continuation of that work.
func (q *Queue) AdmissionBoundary(run func(frozen bool)) {
	// Dispatch holds a read lock while waiting for the offer's lease result.
	// A waiting freeze writer must get that result before it can lock. Treat
	// both a pending and an active writer as frozen and let the offer return.
	if !q.deployMu.TryRLock() {
		run(true)
		return
	}
	defer q.deployMu.RUnlock()
	run(q.DrainStatus().FreezeAll)
}

func (q *Queue) deployFreezePath() string { return q.store.path + ".deploy-freeze.json" }

func (q *Queue) persistDeployFreeze(st DrainStatus) error {
	f, err := os.CreateTemp(filepath.Dir(q.deployFreezePath()), ".deploy-freeze-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(st); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), q.deployFreezePath())
}

func (q *Queue) loadDeployFreeze() error {
	b, err := os.ReadFile(q.deployFreezePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st DrainStatus
	if err := json.Unmarshal(b, &st); err != nil {
		// Corrupt: keep the file (forensics) and refuse to boot over it.
		return fmt.Errorf("deploy freeze unreadable: %w", err)
	}
	if !st.Active || !st.FreezeAll || st.Reason == "" || !st.Until.After(st.Since) {
		return errors.New("invalid durable deploy freeze")
	}
	if q.clock.Now().Before(st.Until) {
		// Active: the read IS the durability — a crash between the deploy's
		// freeze and its release restarts into the barrier (2026-11-28
		// ruling). The file stays for the same reason.
		q.order.drain.status = st
		return nil
	}
	// Lapsed: it stands nothing now and no later process re-opens it, so the
	// file is trash — a lapsed 2026-12-09 freeze sat in the state dir and
	// read as a live barrier to every hand reader of the file.
	log.Printf("deploy_freeze lapsed reason=%q until=%s — removing the record", st.Reason, st.Until.UTC().Format(time.RFC3339))
	return q.removeDeployFreeze()
}

func (q *Queue) removeDeployFreeze() error {
	err := os.Remove(q.deployFreezePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
