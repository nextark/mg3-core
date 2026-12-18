package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/adapt"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/inquiriesmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Privacy end-to-end: a contract report carrying customer PII must leave
// the wire layer with NONE of it. The store snapshot is everything the
// render loop can ever see, so this is the "no customer content leaks
// into rendered output" assertion at its authoritative boundary — paired
// with the projection-shape test in pane/recent (the lane can only draw
// counts/timestamps/status) and the probe's own decode test.
func TestInquiryPIINeverReachesRender(t *testing.T) {
	t.Parallel()
	secrets := []string{"ALICE EXAMPLE", "alice@example.com", "+355 69 123 4567",
		"SECRET NOTES ABOUT A TOUR", "WEDDING TOUR", "2026-06-01"}
	body := `{
	  "site": "site-b-tours",
	  "resource": "inquiries",
	  "source_generated_at": "2026-06-02T10:00:00Z",
	  "available": true,
	  "note": "Booking requests, not bookings...",
	  "report": {
	    "schema": "brand_inquiries_v1",
	    "brandId": "site-b-tours",
	    "generatedAt": "2026-06-02T10:00:00Z",
	    "complete": true,
	    "inquiries": [
	      {"id": "i1", "createdAt": "2026-06-01T09:00:00Z", "updatedAt": "2026-06-01T09:30:00Z",
	       "status": "received",
	       "customer": {"name": "ALICE EXAMPLE", "email": "alice@example.com",
	                    "phone": "+355 69 123 4567"},
	       "request": {"tour": "WEDDING TOUR", "dateWindow": "2026-06-01",
	                   "groupSize": 3, "notes": "SECRET NOTES ABOUT A TOUR"}}
	    ]
	  }
	}`
	// Non-vacuous guard: the fixture really carries the secrets upstream.
	for _, secret := range secrets {
		if !strings.Contains(body, secret) {
			t.Fatalf("fixture is missing %q — the leak scan would be vacuous", secret)
		}
	}

	path := filepath.Join(t.TempDir(), "site-b-tours-orders.json")
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	inq := &inquiriesmon.Collector{
		Path: path, StaleAfter: inquiriesmon.DefaultStaleAfter,
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
	}
	snap, err := inq.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	// The full wire path into the render store.
	store := state.NewStore(nil)
	store.SetInquiries(adapt.FromInquiries(snap))
	view, err := json.Marshal(store.View().Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if strings.Contains(strings.ToUpper(string(view)), strings.ToUpper(secret)) {
			t.Errorf("customer content leaked into the render store: %q", secret)
		}
	}
	// The projection is still honest data: the counts survived.
	if got := store.View().Inquiries; got.Total != 1 || got.Received != 1 {
		t.Errorf("inquiries = %+v, want 1 received", got)
	}
}
