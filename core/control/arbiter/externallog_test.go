package arbiter

// An external requester's wait is provable from the journal without a line per
// poll (CO-12): the first answer of a wait and every change of answer are one
// `external_claim` line, and the end of the wait is one `wait_claim … lapsed`
// line carrying its first arrival, last refresh and lapse. On 2026-11-10 those
// windows had to be rebuilt from `class_eval`, a dump of every lease row on
// every acquire (47 % of mg3-control's journal bytes).

import (
	"strings"
	"testing"
	"time"
)

func linesWith(lines *[]string, prefix string) []string {
	var out []string
	for _, l := range *lines {
		if strings.HasPrefix(l, prefix+" ") {
			out = append(out, l)
		}
	}
	return out
}

func TestExternalWaitIsOneLineEachEndNotOnePerPoll(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	lines := traced(a)

	if res := a.Acquire(req("slot", 2, 1000)); res.State != "granted" {
		t.Fatalf("the managed job's acquire = %q", res.State)
	}
	ext := borrower(strongerExternal, 3, 1001)
	first := clk.now()
	for i := 0; i < 4; i++ {
		if res := a.Acquire(ext); res.State == "granted" {
			t.Fatalf("poll %d: the weaker external took a running job's card", i)
		}
		clk.advance(5 * time.Second)
	}
	lastPoll := clk.now().Add(-5 * time.Second)
	got := linesWith(lines, "external_claim")
	if len(got) != 1 {
		t.Fatalf("four polls with one answer logged %d external_claim lines, want 1:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	if len(linesWith(lines, "wait_claim")) != 0 {
		t.Fatalf("a standing claim was logged as lapsed")
	}

	// The requester stops asking; the claim lapses at the next purge.
	fresh := a.claimFresh(fixtureCard)
	if fresh <= 0 {
		t.Fatalf("the fixture card has no claim life")
	}
	clk.advance(fresh)
	a.Renew(req("slot", 2, 1000))
	a.Acquire(req("slot", 2, 1000))
	lapsed := linesWith(lines, "wait_claim")
	if len(lapsed) != 1 {
		t.Fatalf("one lapsed claim logged %d wait_claim lines, want 1:\n%s",
			len(lapsed), strings.Join(*lines, "\n"))
	}
	wantFields(t, lapsed[0], "card="+fixtureCard, "owner="+strongerExternal, "priority=3", "event=lapsed",
		"stood_from="+stamp(first), "last_refresh="+stamp(lastPoll),
		"lapsed_at="+stamp(lastPoll.Add(fresh)))

	// Its next poll opens a new wait: a line of its own, same answer or not.
	a.Acquire(ext)
	if got = linesWith(lines, "external_claim"); len(got) != 2 {
		t.Fatalf("the first poll of a new wait logged %d external_claim lines in all, want 2", len(got))
	}
}
