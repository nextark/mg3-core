package adapt

import (
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fulfillmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromFulfill maps one fulfillment projection read into alert-band items.
// It yields items only when the projection state is not ok (the brief's
// gate); a healthy feed maps to valid-empty (nil items).
//
// Headline + severity follow the old _alerts.py fulfillment categories:
//
//	fulfillmon.State   severity   headline
//	feed_error         bad        ORDER INBOX FEED FAILED
//	offline            bad        ORDER INBOX OFFLINE
//	stale              warn       ORDER INBOX STALE
//	unknown / other    warn       ORDER INBOX STALE (clamp)
//
// Evidence carries the brief's billboards — open/blocked group counts and
// the feed error text — as separate lines.
func FromFulfill(s fulfillmon.Snapshot) []state.Alert {
	if s.State == fulfillmon.StateOK {
		return nil
	}
	var sev state.Severity
	var headline string
	switch s.State {
	case fulfillmon.StateFeedError:
		sev, headline = state.SeverityBad, "ORDER INBOX FEED FAILED"
	case fulfillmon.StateOffline:
		sev, headline = state.SeverityBad, "ORDER INBOX OFFLINE"
	default: // stale, unknown, empty -> clamp
		sev, headline = state.SeverityWarn, "ORDER INBOX STALE"
	}
	evidence := make([]string, 0, 3)
	if s.FeedErrorText != "" {
		evidence = append(evidence, "feed error: "+s.FeedErrorText)
	}
	evidence = append(evidence,
		"open groups: "+strconv.FormatInt(s.OpenGroups, 10),
		"blocked groups: "+strconv.FormatInt(s.BlockedGroups, 10),
	)
	return []state.Alert{{Severity: sev, Headline: headline, Evidence: evidence}}
}
