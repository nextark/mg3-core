package chrome

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The band speaks only the worst severity standing: a critical never rotates away behind
// warnings, and with no critical the warnings rotate as before.
func TestTopSeverityKeepsOnlyTheWorstStanding(t *testing.T) {
	t.Parallel()
	items := []state.Alert{
		{Severity: state.SeverityWarn, Headline: "w1"},
		{Severity: state.SeverityBad, Headline: "c1"},
		{Severity: state.SeverityWarn, Headline: "w2"},
		{Severity: state.SeverityBad, Headline: "c2"},
	}
	got := topSeverity(nil, items)
	if len(got) != 2 || got[0].Headline != "c1" || got[1].Headline != "c2" {
		t.Fatalf("with criticals standing the band speaks them only, in order: got %+v", got)
	}
	warns := topSeverity(nil, []state.Alert{{Severity: state.SeverityWarn, Headline: "w1"}, {Severity: state.SeverityInfo, Headline: "i1"}, {Severity: state.SeverityWarn, Headline: "w2"}})
	if len(warns) != 2 || warns[0].Headline != "w1" || warns[1].Headline != "w2" {
		t.Fatalf("with no critical the warnings speak: got %+v", warns)
	}
	if got := topSeverity(nil, nil); len(got) != 0 {
		t.Fatalf("no alerts, nothing to speak: got %+v", got)
	}
	// The backing store is reused: no growth once it has held the set.
	buf := make([]state.Alert, 0, 8)
	if out := topSeverity(buf[:0], items); cap(out) != cap(buf) {
		t.Fatalf("the reused store must not reallocate: cap %d, want %d", cap(out), cap(buf))
	}
}
