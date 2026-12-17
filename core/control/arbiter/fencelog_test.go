package arbiter

import (
	"strings"
	"testing"
)

// fenced returns the *_fenced lines among the captured ones.
func fenced(lines *[]string) []string {
	var out []string
	for _, l := range *lines {
		if strings.Contains(l, "_fenced ") {
			out = append(out, l)
		}
	}
	return out
}

// A reap held back by an unreadable VRAM probe is named once per spell, with
// the card, the lease and the probe's reason; a real reading ends the spell.
func TestFencedReapIsLoggedOncePerSpell(t *testing.T) {
	t.Parallel()
	a, _, liv, vr, _ := newArb(t, false)
	lines := traced(a)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant = %q", res.State)
	}
	liv.markGone(1000)
	vr.unreadable = true
	for i := 0; i < 5; i++ {
		if err := a.reapCard(fixtureCard); err != nil {
			t.Fatal(err)
		}
	}
	got := fenced(lines)
	if len(got) != 1 {
		t.Fatalf("five fenced polls wrote %d lines, want 1: %v", len(got), got)
	}
	wantFields(t, got[0], "card="+fixtureCard, "owner=hb", "event=reap_fenced")
	_, probeErr := vr.FreeMB(fixtureCard, newClock().now())
	if !strings.Contains(got[0], probeErr.Error()) {
		t.Fatalf("the line lacks the probe's reason %q: %s", probeErr, got[0])
	}

	vr.unreadable = false
	if err := a.reapCard(fixtureCard); err != nil {
		t.Fatal(err)
	}
	if len(fenced(lines)) != 1 {
		t.Fatalf("a real reading wrote a fence line: %v", fenced(lines))
	}

	// A second spell on a new lease is news again.
	if res := a.Acquire(req("hb2", 2, 1001)); res.State != "granted" {
		t.Fatalf("second grant = %q", res.State)
	}
	liv.markGone(1001)
	vr.unreadable = true
	for i := 0; i < 3; i++ {
		_ = a.reapCard(fixtureCard)
	}
	if n := len(fenced(lines)); n != 2 {
		t.Fatalf("the second spell wrote %d lines in all, want 2", n)
	}
}
