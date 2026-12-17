package queue

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 2026-10-29 wiring-audit decision (SQLITE_BUSY under burst concurrency):
//
//	(a) the store's durable writes retry with a BOUNDED busy backoff above
//	the busy_timeout(10000) pragma (the old system's exact store-open
//	pragmas + a bounded belt — never a wider wait used to hide a failure);
//	(b) a busy store is classified RETRYABLE at the admission mint — a busy
//	DB is the canonical retryable condition and the envelope must say so,
//	otherwise every correct client drops the request.

func TestIsBusyErr(t *testing.T) {
	busy := []error{
		errStr("persist: database is locked (5) (SQLITE_BUSY)"),
		errStr("database is busy (261) (SQLITE_BUSY_RECOVERY)"),
		errStr("database is locked"),
	}
	for _, e := range busy {
		if !isBusyErr(e) {
			t.Errorf("isBusyErr(%q) = false, want true", e)
		}
	}
	other := []error{
		nil,
		errStr("sql: database is closed"),
		errStr("UNIQUE constraint failed: jobs.job_id"),
	}
	for _, e := range other {
		if isBusyErr(e) {
			t.Errorf("isBusyErr(%q) = true, want false", e)
		}
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }

func TestBusyRetryIsBoundedAndBackedOff(t *testing.T) {
	// busy twice, then success: the op retries and lands.
	attempts := 0
	err := busyRetry(func() error {
		attempts++
		if attempts < 3 {
			return errStr("database is locked (5) (SQLITE_BUSY)")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("busyRetry = (%v,%d attempts), want success on the 3rd", err, attempts)
	}

	// persistent busy: bounded — exactly 3 attempts, the busy failure is
	// reported (never an unbounded wait, never a silent loss).
	attempts = 0
	err = busyRetry(func() error {
		attempts++
		return errStr("database is locked (5) (SQLITE_BUSY)")
	})
	if attempts != 3 || err == nil || !isBusyErr(err) {
		t.Fatalf("persistent busy = (%v,%d attempts), want the busy error after 3", err, attempts)
	}

	// a non-busy failure is never retried (the retry is for contention only).
	attempts = 0
	err = busyRetry(func() error {
		attempts++
		return errStr("UNIQUE constraint failed")
	})
	if attempts != 1 || err == nil {
		t.Fatalf("non-busy = (%v,%d attempts), want the error on the 1st", err, attempts)
	}
}

// TestAdmitClassifiesBusyPersistRetryable drives a REAL SQLITE_BUSY through
// the admission mint: a store whose busy_timeout is 0 (the production store
// waits up to 10s — this variant makes the contention observable) fails its
// insert while another handle holds the write lock, and the Admit refusal must
// be classified retryable (the envelope's `retryable:"true"` path).
func TestAdmitClassifiesBusyPersistRetryable(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	path := filepath.Join(t.TempDir(), "queue.sqlite3")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	s := &store{db: db, path: path}
	if err := s.migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	q := newFromStore(reg, s, Options{Clock: NewFakeClock(time.Unix(1_730_000_000, 0))})

	// Hold the write lock from a second handle for the duration of the admit.
	lock, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open lock: %v", err)
	}
	defer lock.Close()
	tx, err := lock.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`UPDATE jobs SET updated_at=updated_at`); err != nil {
		t.Fatalf("hold write lock: %v", err)
	}
	defer tx.Rollback()

	adm := q.Admit(AdmitInput{Persona: "model-coding", Payload: json.RawMessage(`{"messages":[]}`), NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error == nil {
		t.Fatal("Admit must fail while the store is write-locked")
	}
	if !adm.Retryable {
		t.Fatalf("busy persist refusal = %+v, want Retryable true (a busy DB is the canonical retryable condition)", adm)
	}
	if ad, ok := adm.Error.(*AdmissionError); !ok || ad.Field != "persist" {
		t.Fatalf("admission error = %+v, want the persist field", adm.Error)
	}
	if !isBusyErr(adm.Error) {
		t.Fatalf("admission error %q must read as busy", adm.Error)
	}
	if !strings.Contains(adm.Error.Error(), "SQLITE_BUSY") && !strings.Contains(adm.Error.Error(), "locked") {
		t.Fatalf("admission error %q must name the busy condition", adm.Error)
	}
}

// TestBurstAdmissionsDoNotFail is the production burst shape (coder sessions +
// probes + recovery writes on one store file): concurrent admissions all land
// under the pragma + bounded retry — none is refused with SQLITE_BUSY.
func TestBurstAdmissionsDoNotFail(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	q := newFromStore(reg, newTempStore(t, "burst"), Options{Clock: NewFakeClock(time.Unix(1_730_000_000, 0))})

	const workers, each = 8, 3
	var wg sync.WaitGroup
	errs := make(chan error, workers*each)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				adm := q.Admit(AdmitInput{Persona: "model-coding", Payload: json.RawMessage(`{"messages":[]}`), NativeSession: fixtureIdentity(q, "model-coding")})
				if adm.Error != nil {
					errs <- adm.Error
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("burst admission refused: %v", err)
	}
}
