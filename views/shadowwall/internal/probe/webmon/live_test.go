package webmon

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// TestLiveSmoke is the one-pass live smoke: one read-only GET per public
// endpoint through the real collector (also a live Parse sanity check). It is
// env-gated so the offline suite stays green:
//
//	WEBMON_LIVE=1 go test ./views/shadowwall/internal/probe/webmon/ -run TestLiveSmoke -v -count=1
//
// An unreachable site is a valid, reported result — not a failure to hide.
func TestLiveSmoke(t *testing.T) {
	if os.Getenv("WEBMON_LIVE") == "" {
		t.Skip("live smoke: set WEBMON_LIVE=1 to hit the public CMS endpoints")
	}
	c := New()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	snap, err := c.Fetch(ctx)
	if snap == nil {
		t.Fatalf("live Fetch returned no snapshot: %v", err)
	}
	fmt.Printf("LIVE SMOKE at %s  top-level err: %v\n", snap.At.Format(time.RFC3339), err)
	for _, ep := range endpointTable {
		url := DefaultBaseURLs[ep.host] + ep.path
		if c.BaseURLs[ep.host] != "" {
			url = c.BaseURLs[ep.host] + ep.path
		}
		if e, ok := snap.Errors[ep.key]; ok {
			fmt.Printf("%-18s %s\n    ERROR %v\n", ep.key, url, e)
			continue
		}
		switch ep.kind {
		case kindSummary:
			st := snap.Sites[ep.key]
			fmt.Printf("%-18s %s\n    ok=%v name=%s views24h=%v views30d=%v uniques7d=%v top=%q(%v) generatedAt=%q\n",
				ep.key, url, st.OK, st.Name, derefInt(st.Views24h), derefInt(st.Views30d),
				derefInt(st.Uniques7d), st.TopPath, derefInt(st.TopPathViews), st.GeneratedAt)
		case kindGeo:
			g := snap.Geo
			fmt.Printf("%-18s %s\n    ok=%v countries=%d top=%v\n", ep.key, url, g.OK, len(g.TopCountries), top3(g.TopCountries))
		case kindMedia365:
			m := snap.Media
			fmt.Printf("%-18s %s\n    ok=%v playsAllTime=%v playsWindow=%v downloadsAllTime=%v top=%q(%v)\n",
				ep.key, url, m.OK, derefInt(m.PlaysAllTime), derefInt(m.PlaysWindow),
				derefInt(m.DownloadsAllTime), m.TopRelease, derefInt(m.TopReleasePlays))
		case kindMedia1:
			m := snap.Media
			fmt.Printf("%-18s %s\n    ok=%v plays24h=%v\n", ep.key, url, m.DayOK, derefInt(m.Plays24h))
		case kindCrypto:
			p := snap.Payments
			fmt.Printf("%-18s %s\n    ok=%v donationCount=%d usdt=%.2f methods=%d lines=%d last=%+v\n",
				ep.key, url, p.OK, p.Count, p.UsdtValue, len(p.Methods), len(p.Lines), p.Last)
		}
	}
}

func top3(countries []CountryStat) []CountryStat {
	if len(countries) > 3 {
		return countries[:3]
	}
	return countries
}
