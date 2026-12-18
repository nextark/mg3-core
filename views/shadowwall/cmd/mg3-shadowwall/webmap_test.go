package main

import (
	"errors"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/webmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func i(v int64) *int64 { return &v }

// Mapping: site rows in display order, per-endpoint errors become block
// Err flags, absent sites carry errors instead of fabricated zeros.
func TestMapWeb(t *testing.T) {
	snap := &webmon.Snapshot{
		Sites: map[string]webmon.SiteStats{
			webmon.KeyAll: {
				SiteKey: "all", Name: "ALL", OK: true,
				ViewsToday: i(10), Views24h: i(19), Views7d: i(90), Views30d: i(400),
				Uniques24h: i(14), Uniques7d: i(60), Uniques30d: i(280),
				TopPath: "/", TopPathViews: i(7),
			},
			webmon.KeySiteD: {
				SiteKey: "site-d", Name: "SITE-D", OK: true,
				Views24h: i(8), Views30d: i(220), TopPath: "/gallery", TopPathViews: i(3),
			},
			webmon.KeyShop: {
				SiteKey: "shop", Name: "SITE-A", OK: false,
			},
		},
		Geo: webmon.GeoStats{OK: true, TopCountries: []webmon.CountryStat{
			{Country: "US", PageViews: 210},
		}},
		Media: webmon.MediaStats{OK: true, DayOK: true,
			Plays24h: i(5), PlaysAllTime: i(120), DownloadsAllTime: i(40),
			TopRelease: "NIGHT RELEASE", TopReleasePlays: i(21)},
		Payments: webmon.PaymentsStats{OK: true, Count: 3, UsdtValue: 75.5, Methods: nil,
			Last: &webmon.PaymentLine{Amount: "25 USDT", Country: "US", When: "2H AGO"}},
		Errors: map[string]error{
			webmon.KeySiteE:  errors.New("endpoint down"),
			webmon.KeyMedia1: errors.New("timeout"),
		},
	}
	web := mapWeb(snap)

	if len(web.Sites) != 6 {
		t.Fatalf("sites = %d, want 6", len(web.Sites))
	}
	// Display order: SITE-A first (the main page), SITE-TOURS, SITE-C (no
	// visit feed), SITE-D with SITE-E sharing its page, SITE-F.
	want := []string{"SITE-A", "SITE-TOURS", "SITE-C", "SITE-D", "SITE-E", "SITE-F"}
	for idx, name := range want {
		if web.Sites[idx].Name != name {
			t.Fatalf("site[%d] = %q, want %q", idx, web.Sites[idx].Name, name)
		}
	}
	if web.Sites[3].Views24h != 8 || web.Sites[3].TopPath != "/gallery" {
		t.Fatalf("site-d mapping: %+v", web.Sites[3])
	}
	if !web.Sites[2].NoFeed || web.Sites[2].Err != "" || !web.Sites[4].Shared || web.Sites[3].Shared {
		t.Fatalf("no-feed / shared flags: %+v %+v %+v", web.Sites[2], web.Sites[3], web.Sites[4])
	}
	// Absent site carries its endpoint error — not zeros as readings.
	if web.Sites[4].Err == "" || web.Sites[4].Views24h != 0 {
		t.Fatalf("site-e absent handling: %+v", web.Sites[4])
	}
	// Media error (24h call) dims the media block.
	if web.Media.Err == "" {
		t.Fatal("media error not propagated")
	}
	if web.Media.PlaysAllTime != 120 {
		t.Fatalf("media 365 values lost: %+v", web.Media)
	}
	if web.Geo.Err != "" || len(web.Geo.TopCountries) != 1 {
		t.Fatalf("geo mapping: %+v", web.Geo)
	}
	if web.Payments.Last.Amount != "25 USDT" || web.Payments.Last.AgeS != 0 {
		t.Fatalf("payment line: %+v", web.Payments.Last)
	}
}

// A nil snapshot maps to a valid-empty web block (never a panic).
func TestMapWebNil(t *testing.T) {
	if web := mapWeb(nil); len(web.Sites) != 0 {
		t.Fatalf("nil snapshot mapped to data: %+v", web)
	}
}

// End-to-end: the webmon loop publishes into the store domain "web".
func TestWebLoopPublishes(t *testing.T) {
	// The fetch closure shape is covered by the collector loop tests;
	// here the mapper+store pair is checked directly.
	store := state.NewStore(nil)
	store.SetWeb(mapWeb(&webmon.Snapshot{
		Sites: map[string]webmon.SiteStats{
			webmon.KeySiteD: {SiteKey: "site-d", Name: "SITE-D", OK: true, Views24h: i(19)},
		},
	}))
	v := store.View()
	if st := v.Status(v.Now, state.DomainWeb); st.Level != state.LevelFresh {
		t.Fatalf("web domain not fresh: %+v", st)
	}
	if v.Web.Sites[3].Views24h != 19 {
		t.Fatalf("store lost web data: %+v", v.Web)
	}
}
