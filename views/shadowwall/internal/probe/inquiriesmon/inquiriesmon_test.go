package inquiriesmon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeReport drops one contract file into a test-local dir.
func writeReport(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "site-b-tours-orders.json")
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

// collector returns a test collector bound to path at a fixed now.
func collector(path string, now time.Time, staleAfter time.Duration) *Collector {
	return &Collector{Path: path, StaleAfter: staleAfter, Now: func() time.Time { return now }}
}

const fixedNow = 1_800_000_000 // unix seconds for deterministic ages

func now() time.Time { return time.Unix(fixedNow, 0) }

// freshAt renders an RFC3339 timestamp d before the fixed now.
func freshAt(d time.Duration) string {
	return now().Add(-d).UTC().Format(time.RFC3339)
}

// Fresh feed with mixed statuses buckets correctly and reads ok.
func TestFetchMixedStatusesFresh(t *testing.T) {
	t.Parallel()
	body := `{
	  "site": "site-b-tours",
	  "resource": "inquiries",
	  "source_generated_at": "` + freshAt(30*time.Second) + `",
	  "available": true,
	  "note": "Booking requests, not bookings...",
	  "report": {
	    "schema": "brand_inquiries_v1",
	    "brandId": "site-b-tours",
	    "generatedAt": "` + freshAt(30*time.Second) + `",
	    "complete": true,
	    "inquiries": [
	      {"id": "i1", "status": "received"},
	      {"id": "i2", "status": "contacted"},
	      {"id": "i3", "status": "Quoted"},
	      {"id": "i4", "status": "held"},
	      {"id": "i5", "status": "confirmed"},
	      {"id": "i6", "status": "lost"},
	      {"id": "i7", "status": "deferred"}
	    ]
	  }
	}`
	path := writeReport(t, body)
	snap, err := collector(path, now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.State != StateOK {
		t.Fatalf("state = %s, want ok", snap.State)
	}
	if snap.Total != 7 || snap.Received != 1 || snap.InProgress != 3 ||
		snap.Completed != 1 || snap.Other != 2 {
		t.Fatalf("counts = %+v, want total 7 / recv 1 / prog 3 / done 1 / other 2", snap)
	}
	if !snap.HasData() {
		t.Fatal("ok feed must report HasData (real counts)")
	}
	if !snap.Complete {
		t.Fatal("complete flag not read")
	}
	if snap.GeneratedAt.IsZero() {
		t.Fatal("generatedAt not read")
	}
}

// Each real-vocabulary status lands in exactly its bucket:
//
//	RECEIVED    <- received
//	IN PROGRESS <- contacted, quoted, held
//	COMPLETED   <- confirmed
//	OTHER       <- lost and any unknown future value
//
// The wall shows counts only, so lost needs no bucket of its own.
func TestStatusBucketMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status string
		want   [4]int // received, in-progress, completed, other
	}{
		{"received", [4]int{1, 0, 0, 0}},
		{"contacted", [4]int{0, 1, 0, 0}},
		{"quoted", [4]int{0, 1, 0, 0}},
		{"held", [4]int{0, 1, 0, 0}},
		{"confirmed", [4]int{0, 0, 1, 0}},
		{"lost", [4]int{0, 0, 0, 1}},
		{"deferred", [4]int{0, 0, 0, 1}},    // unknown future value
		{"in_progress", [4]int{0, 0, 0, 1}}, // not real vocabulary -> OTHER
	}
	for _, c := range cases {
		t.Run(c.status, func(t *testing.T) {
			t.Parallel()
			body := []byte(`{"available": true, "report": {"generatedAt": "` +
				freshAt(5*time.Second) + `", "inquiries": [{"status": "` + c.status + `"}]}}`)
			snap, err := parse(body, now(), DefaultStaleAfter)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got := [4]int{snap.Received, snap.InProgress, snap.Completed, snap.Other}
			if got != c.want || snap.Total != 1 {
				t.Fatalf("%q -> %v (total %d), want %v (total 1)", c.status, got, snap.Total, c.want)
			}
		})
	}
}

// A fresh feed with zero inquiries is REAL data: a zero count, not an
// absent feed.
func TestFetchEmptyInquiriesIsRealZero(t *testing.T) {
	t.Parallel()
	body := `{
	  "source_generated_at": "` + freshAt(10*time.Second) + `",
	  "available": true,
	  "report": {
	    "generatedAt": "` + freshAt(10*time.Second) + `",
	    "complete": true,
	    "inquiries": []
	  }
	}`
	snap, err := collector(writeReport(t, body), now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.State != StateOK || snap.Total != 0 || !snap.HasData() {
		t.Fatalf("empty fresh feed = %+v, want ok / 0 / HasData", snap)
	}
}

// available:false is the producer's explicit state: no counts, never
// zero-as-data.
func TestFetchUnavailable(t *testing.T) {
	t.Parallel()
	body := `{"site": "site-b-tours", "resource": "inquiries",
	  "source_generated_at": "` + freshAt(5*time.Second) + `",
	  "available": false, "note": "Booking requests, not bookings..."}`
	snap, err := collector(writeReport(t, body), now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.State != StateUnavailable {
		t.Fatalf("state = %s, want unavailable", snap.State)
	}
	if snap.HasData() || snap.Total != 0 {
		t.Fatalf("unavailable feed must carry no data: %+v", snap)
	}
}

// A stale generatedAt keeps the counts but reads stale (honesty: the data
// exists and its age is displayed, never hidden).
func TestFetchStaleGeneratedAt(t *testing.T) {
	t.Parallel()
	body := `{
	  "available": true,
	  "report": {
	    "generatedAt": "` + freshAt(400*time.Second) + `",
	    "complete": true,
	    "inquiries": [{"status": "received"}]
	  }
	}`
	snap, err := collector(writeReport(t, body), now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.State != StateStale {
		t.Fatalf("state = %s, want stale", snap.State)
	}
	if !snap.HasData() || snap.Total != 1 {
		t.Fatalf("stale feed keeps real counts: %+v", snap)
	}
}

// A missing report file reads OFFLINE with a typed unavailable error.
func TestFetchMissingFile(t *testing.T) {
	t.Parallel()
	snap, err := collector(filepath.Join(t.TempDir(), "absent.json"), now(), DefaultStaleAfter).Fetch(context.Background())
	if err == nil {
		t.Fatal("missing file must error")
	}
	if !IsKind(err, KindUnavailable) {
		t.Fatalf("error kind = %v, want unavailable", err)
	}
	if snap.State != StateOffline {
		t.Fatalf("state = %s, want offline", snap.State)
	}
}

// Malformed reports read FEED FAILED (typed); contract violations are not
// silently accepted.
func TestFetchMalformed(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"not json":         `nonsense`,
		"not an object":    `[]`,
		"available absent": `{"report": {"inquiries": []}}`,
		"report absent":    `{"available": true}`,
		"bad inquiries":    `{"available": true, "report": {"inquiries": 3}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			snap, err := collector(writeReport(t, body), now(), DefaultStaleAfter).Fetch(context.Background())
			if err == nil {
				t.Fatal("malformed input must error")
			}
			if !IsKind(err, KindMalformed) {
				t.Fatalf("error kind = %v, want malformed", err)
			}
			if snap.State != StateFeedError {
				t.Fatalf("state = %s, want feed_error", snap.State)
			}
		})
	}
}

// Missing generatedAt falls back to source_generated_at; both missing
// reads stale (never a fresh feed with no timestamp).
func TestFetchGeneratedAtFallbackAndMissing(t *testing.T) {
	t.Parallel()
	fallback := `{"available": true, "source_generated_at": "` + freshAt(20*time.Second) + `",
	  "report": {"inquiries": []}}`
	snap, err := collector(writeReport(t, fallback), now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.State != StateOK {
		t.Fatalf("fallback state = %s, want ok", snap.State)
	}
	missing := `{"available": true, "report": {"inquiries": []}}`
	snap, err = collector(writeReport(t, missing), now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if snap.State != StateStale {
		t.Fatalf("missing-timestamp state = %s, want stale", snap.State)
	}
}

// Privacy: customer/request payloads are never decoded — none of their
// content can appear in anything the snapshot exposes.
func TestFetchDropsCustomerContent(t *testing.T) {
	t.Parallel()
	secrets := []string{"ALICE EXAMPLE", "alice@example.com", "+355 69 123 4567",
		"SECRET NOTES ABOUT A TOUR", "WEDDING TOUR"}
	body := `{
	  "available": true,
	  "report": {
	    "generatedAt": "` + freshAt(5*time.Second) + `",
	    "complete": true,
	    "inquiries": [
	      {"id": "i1", "status": "received",
	       "customer": {"name": "ALICE EXAMPLE", "email": "alice@example.com",
	                    "phone": "+355 69 123 4567"},
	       "request": {"tour": "WEDDING TOUR",
	                   "dateWindow": "2026-06-01", "groupSize": 3,
	                   "notes": "SECRET NOTES ABOUT A TOUR"}}
	    ]
	  }
	}`
	snap, err := collector(writeReport(t, body), now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	out, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if strings.Contains(strings.ToUpper(string(out)), secret) {
			t.Errorf("customer content leaked into the snapshot: %q in %s", secret, out)
		}
	}
	if snap.Total != 1 || snap.Received != 1 {
		t.Fatalf("counts = %+v, want 1 received", snap)
	}
}

// The stale threshold is honoured and clamped (tiny misconfigurations
// cannot flap the lane).
func TestStaleAfterClamp(t *testing.T) {
	t.Parallel()
	c := &Collector{StaleAfter: time.Second}
	if got := c.staleAfter(); got != minStaleAfter {
		t.Fatalf("staleAfter = %v, want %v", got, minStaleAfter)
	}
}

// Failed reads (malformed or oversize report) are atomic: the snapshot
// carries NO counts and HasData() is false, so downstream can never
// render fabricated zeros as measured data.
func TestFetchErrorsCarryNoCounts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", maxReportBytes+1)), 0o640); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"malformed": writeReport(t, `{"available": true, "report": {"inquiries": 3}}`),
		"oversize":  big,
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			snap, err := collector(path, now(), DefaultStaleAfter).Fetch(context.Background())
			if err == nil {
				t.Fatal("broken report must error")
			}
			if snap.State != StateFeedError {
				t.Fatalf("state = %s, want feed_error", snap.State)
			}
			if snap.HasData() {
				t.Fatal("feed_error must report HasData false")
			}
			if snap.Total+snap.Received+snap.InProgress+snap.Completed+snap.Other != 0 {
				t.Fatalf("failed read carried counts: %+v", snap)
			}
		})
	}
	// Contrast: the same collector on a fresh report carries real counts.
	snap, err := collector(writeReport(t, `{"available": true,
	  "report": {"generatedAt": "`+freshAt(5*time.Second)+`", "inquiries": [{"status": "received"}]}}`),
		now(), DefaultStaleAfter).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !snap.HasData() || snap.Total != 1 {
		t.Fatalf("fresh read must carry measured counts: %+v", snap)
	}
}
