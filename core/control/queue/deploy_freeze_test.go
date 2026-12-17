package queue

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDeployFreezeHoldsP1AcrossProcessReopen(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_800_000_000, 0))
	opts := Options{Path: filepath.Join(t.TempDir(), "queue.sqlite3"), Clock: clk}
	q, err := New(reg, opts)
	if err != nil {
		t.Fatal(err)
	}
	const reason = "mgctl test deploy"
	if _, err := q.FreezeForDeploy(clk.Now().Add(2*time.Minute), reason); err != nil {
		t.Fatal(err)
	}
	id := admitCoding(t, q, "test:p1", "model-coding", 1)
	if job, _ := dispatchAccept(t, q); job != "" {
		t.Fatalf("P1 admitted during freeze: %s", job)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = New(reg, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if !q.DrainStatus().FreezeAll {
		t.Fatal("restart dropped the freeze")
	}
	if job, _ := dispatchAccept(t, q); job != "" {
		t.Fatalf("restart admitted %s before verification", job)
	}
	if _, err := q.ClearDrain("other"); err == nil {
		t.Fatal("a different operation cleared the freeze")
	}
	if resumed, err := q.ClearDrain(reason); err != nil || !resumed {
		t.Fatalf("resume: %v, %v", resumed, err)
	}
	if job, _ := dispatchAccept(t, q); job != id {
		t.Fatalf("queued job did not resume: %s", job)
	}
}

// 2026-12-09: a lapsed deploy freeze sat in the state dir (queue.sqlite3.
// deploy-freeze.json) and read as a live barrier to every hand reader, long
// after the queue itself had moved on. A freeze the boot read finds LAPSED
// stands nothing and is never re-opened, so the record is removed at load.
// A freeze that still stands is the crash-restart durability the 2026-11-28
// ruling requires — its file stays.
func TestDeployFreezeFileIsRemovedWhenLapsedAndKeptWhenActive(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	dir := t.TempDir()
	clk := NewFakeClock(time.Unix(1_800_000_000, 0))
	opts := Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk}

	q, err := New(reg, opts)
	if err != nil {
		t.Fatal(err)
	}
	const reason = "mgctl test deploy"
	if _, err := q.FreezeForDeploy(clk.Now().Add(2*time.Minute), reason); err != nil {
		t.Fatal(err)
	}
	// active: the file is the durability — a restart re-reads the barrier
	path := opts.Path + ".deploy-freeze.json"
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("active freeze record missing: %v", err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Minute) // past the freeze's until
	q, err = New(reg, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if st := q.DrainStatus(); st.Active || st.FreezeAll {
		t.Fatalf("lapsed freeze still stands after restart: %+v", st)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("lapsed freeze record was kept (err=%v): it reads as a live barrier to hand readers", err)
	}
}

func TestDeployFreezeLetsAnInFlightOfferReturnItsLeaseAnswer(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_800_000_000, 0))
	q, err := New(reg, Options{Path: filepath.Join(t.TempDir(), "queue.sqlite3"), Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()

	// An in-flight dispatch is awaiting the lease answer while holding its
	// read lock. Wait until the freeze is waiting on that lock.
	q.deployMu.RLock()
	freezeDone := make(chan error, 1)
	go func() {
		_, err := q.FreezeForDeploy(clk.Now().Add(time.Minute), "test deploy")
		freezeDone <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for q.deployMu.TryRLock() {
		q.deployMu.RUnlock()
		if time.Now().After(deadline) {
			q.deployMu.RUnlock()
			<-freezeDone
			t.Fatal("freeze never reached the writer lock")
		}
		time.Sleep(time.Millisecond)
	}
	answer := make(chan bool, 1)
	go q.AdmissionBoundary(func(frozen bool) { answer <- frozen })
	select {
	case frozen := <-answer:
		q.deployMu.RUnlock()
		if err := <-freezeDone; err != nil || !frozen {
			t.Fatalf("freeze = %v, lease frozen = %t", err, frozen)
		}
	case <-time.After(2 * time.Second):
		q.deployMu.RUnlock()
		<-freezeDone
		<-answer
		t.Fatal("lease answer deadlocked behind a freeze waiting for that offer")
	}
}
