package state

// The INBOXES // OPERATIONS lane types (PLAN.md panes, ported
// to the Go wall's orders surface): the site-b-tours booking-inquiry
// projection and the shared-website mail-relay watcher lanes. Both carry
// availability, counts and freshness ONLY — mailbox content stays private,
// so the schema physically cannot hold customer names, emails, phones or
// notes (the probe never decodes them).

import "time"

// InquiriesState is the inquiry feed's explicit availability state — the
// order feed's STALE/OFFLINE/UNKNOWN honesty, mirrored. The zero value is
// "no sample yet" and renders as UNKNOWN, never as zero-as-data.
type InquiriesState string

const (
	InqOK          InquiriesState = "ok"          // available and generatedAt fresh
	InqUnavailable InquiriesState = "unavailable" // producer says available:false
	InqStale       InquiriesState = "stale"       // available but generatedAt aged out
	InqOffline     InquiriesState = "offline"     // report file missing/unreadable
	InqFeedError   InquiriesState = "feed_error"  // report unreadable/malformed
	InqUnknown     InquiriesState = ""            // never sampled / unknown state
)

// Inquiries is domain "inquiries": the site-b-tours booking-inquiry
// projection. Counts are REAL data only in the measured states (ok/stale —
// including a real zero) and deliberately absent (never fabricated) when
// the feed is unavailable/offline/failed/unknown: parse is atomic, so a
// failed read never carries counts.
type Inquiries struct {
	State      InquiriesState `json:"state"`
	Total      int            `json:"total"`
	Received   int            `json:"received"`
	InProgress int            `json:"in_progress"`
	Completed  int            `json:"completed"`
	Other      int            `json:"other"`
	Complete   bool           `json:"complete"` // producer's report.complete flag
	// GeneratedAt is the report's generation instant (zero = unknown).
	// The lane renders its age as the feed-freshness display.
	GeneratedAt time.Time `json:"generated_at"`
}

// HasData reports whether the counts are measured readings (shown) versus
// an absent/failed feed (rendered as the explicit state with the em-dash
// placeholder, never as zeros).
func (q Inquiries) HasData() bool {
	switch q.State {
	case InqOK, InqStale:
		return true
	}
	return false
}

// InboxWatch is one mail-relay watcher lane (availability only — mailbox
// content stays private). Display is the old wall's exact label:
// WATCHING / NOT INSTALLED / FAILED / OFFLINE / UNKNOWN.
type InboxWatch struct {
	Name    string `json:"name"`    // "SITE-B" or "SITE-C"
	Display string `json:"display"` // watcher state label
}

// InboxWatchers is domain "inbox": the site-inbox watcher lanes, one per
// wall lane label, mirroring one unit read. Absent lanes render UNKNOWN —
// distinct from a real NOT INSTALLED / FAILED reading.
type InboxWatchers struct {
	Lanes []InboxWatch `json:"lanes"`
}

// Watch returns one lane by name; missing lanes report "" (rendered as
// UNKNOWN — never a fabricated state).
func (w InboxWatchers) Watch(name string) string {
	for _, l := range w.Lanes {
		if l.Name == name {
			return l.Display
		}
	}
	return ""
}
