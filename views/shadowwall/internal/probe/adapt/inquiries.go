package adapt

import (
	"strconv"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/inquiriesmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromInquiries maps one inquiry-feed read into domain "inquiries". The
// mapping is count-and-freshness only (mailbox content stays private).
func FromInquiries(s inquiriesmon.Snapshot) state.Inquiries {
	return state.Inquiries{
		State:       inqState(s.State),
		Total:       s.Total,
		Received:    s.Received,
		InProgress:  s.InProgress,
		Completed:   s.Completed,
		Other:       s.Other,
		Complete:    s.Complete,
		GeneratedAt: s.GeneratedAt,
	}
}

// inqState maps the probe state onto the schema enum (identity, kept
// explicit so a probe-side rename cannot silently change wall semantics).
func inqState(s inquiriesmon.State) state.InquiriesState {
	switch s {
	case inquiriesmon.StateOK:
		return state.InqOK
	case inquiriesmon.StateUnavailable:
		return state.InqUnavailable
	case inquiriesmon.StateStale:
		return state.InqStale
	case inquiriesmon.StateOffline:
		return state.InqOffline
	case inquiriesmon.StateFeedError:
		return state.InqFeedError
	}
	return state.InqUnknown
}

// InquiriesAlerts maps the inquiry feed state into alert-band items. It
// yields items only when the feed is not ok; a healthy feed maps to
// valid-empty (nil items).
//
// Headline + severity follow the ORDER INBOX honesty table, mirrored:
//
//	inquiriesmon.State   severity   headline
//	feed_error           bad        SITE-B INQUIRIES FEED FAILED
//	offline              bad        SITE-B INQUIRIES OFFLINE
//	unavailable          warn       SITE-B INQUIRIES UNAVAILABLE
//	stale                warn       SITE-B INQUIRIES STALE
//	unknown / other      warn       SITE-B INQUIRIES STALE (clamp)
//
// unavailable is deliberately WARN, not BAD: the producer is alive and
// explicitly reporting "no report yet" (the feed's designed pre-landing
// state) — a designed state is shown honestly but never alarmed as a
// failure. Evidence carries measured counts and feed age only — never
// customer content, and never zeros: a failed read carries no counts, so
// feed_error/offline/unavailable evidence is "no inquiry data published".
func InquiriesAlerts(s inquiriesmon.Snapshot) []state.Alert {
	if s.State == inquiriesmon.StateOK {
		return nil
	}
	var sev state.Severity
	var headline string
	switch s.State {
	case inquiriesmon.StateFeedError:
		sev, headline = state.SeverityBad, "SITE-B INQUIRIES FEED FAILED"
	case inquiriesmon.StateOffline:
		sev, headline = state.SeverityBad, "SITE-B INQUIRIES OFFLINE"
	case inquiriesmon.StateUnavailable:
		sev, headline = state.SeverityWarn, "SITE-B INQUIRIES UNAVAILABLE"
	default: // stale, unknown, empty -> clamp
		sev, headline = state.SeverityWarn, "SITE-B INQUIRIES STALE"
	}
	evidence := make([]string, 0, 2)
	if s.HasData() {
		evidence = append(evidence,
			"inquiries: "+strconv.Itoa(s.Total),
			"received: "+strconv.Itoa(s.Received)+
				" \u00b7 in progress: "+strconv.Itoa(s.InProgress)+
				" \u00b7 completed: "+strconv.Itoa(s.Completed))
	} else {
		evidence = append(evidence, "no inquiry data published")
	}
	if !s.GeneratedAt.IsZero() {
		now := s.At
		if now.IsZero() {
			now = time.Now()
		}
		age := now.Sub(s.GeneratedAt).Seconds()
		if age < 0 {
			age = 0
		}
		evidence = append(evidence, "generated: "+strconv.Itoa(int(age))+"s ago")
	}
	return []state.Alert{{Severity: sev, Headline: headline, Evidence: evidence}}
}
