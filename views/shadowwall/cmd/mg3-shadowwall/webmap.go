package main

import (
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/webmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// WORLD-deck wire mapping (webmon → state.Web). Pure projection plus the
// display-name table the collector already owns; endpoint errors become
// per-block Err flags so one dead endpoint dims only its block.

// webSite is one page entry of the WEB pane. The pages, in order: SITE-A (the main
// page), SITE-TOURS, SITE-C, then SITE-D with SITE-E on one page, then
// SITE-F. noFeed marks a site whose visits no feed carries: the CMS analytics
// serves site-d, shop, site-f, site-e and site-b-tours only
// (cms-api normalize_analytics_site_key), so SITE-C has none.
type webSite struct {
	key, name      string
	noFeed, shared bool
}

// KeySiteC is the wall-only no-feed site (not in the CMS analytics siteKey set).
const KeySiteC = "site-c"

var webSites = []webSite{
	{key: webmon.KeyShop},
	{key: webmon.KeyTours},
	{key: KeySiteC, name: "SITE-C", noFeed: true},
	{key: webmon.KeySiteD},
	{key: webmon.KeySiteE, shared: true},
	{key: webmon.KeySiteF},
}

// mapWeb projects one webmon sample into domain "web". Sites absent from
// the sample carry their endpoint error (or "no data") — never fabricated
// zeros presented as readings.
func mapWeb(s *webmon.Snapshot) state.Web {
	if s == nil {
		return state.Web{}
	}
	var out state.Web
	for _, ws := range webSites {
		key := ws.key
		st, ok := s.Sites[key]
		site := state.WebSite{ID: key, Name: webmon.DisplayName(key), NoFeed: ws.noFeed, Shared: ws.shared}
		if ws.name != "" {
			site.Name = ws.name
		}
		switch {
		case ws.noFeed:
		case ok:
			site.OK = st.OK
			site.ViewsToday = i64(st.ViewsToday)
			site.Views24h = i64(st.Views24h)
			site.Views7d = i64(st.Views7d)
			site.Views30d = i64(st.Views30d)
			site.Uniques24h = i64(st.Uniques24h)
			site.Uniques7d = i64(st.Uniques7d)
			site.Uniques30d = i64(st.Uniques30d)
			site.TopPath = st.TopPath
			site.TopPathViews = i64(st.TopPathViews)
		default:
			site.Err = webErr(s, key)
		}
		out.Sites = append(out.Sites, site)
	}

	out.Geo.OK = s.Geo.OK
	out.Geo.Err = webErr(s, webmon.KeyGeo)
	out.Geo.TopCountries = make([]state.WebCountry, 0, len(s.Geo.TopCountries))
	for _, c := range s.Geo.TopCountries {
		out.Geo.TopCountries = append(out.Geo.TopCountries, state.WebCountry{
			Country:   c.Country,
			PageViews: c.PageViews,
		})
	}

	out.Media.OK = s.Media.OK && s.Media.DayOK
	out.Media.Plays24h = i64(s.Media.Plays24h)
	out.Media.PlaysAllTime = i64(s.Media.PlaysAllTime)
	out.Media.DownloadsAllTime = i64(s.Media.DownloadsAllTime)
	out.Media.TopRelease = s.Media.TopRelease
	out.Media.TopReleasePlays = i64(s.Media.TopReleasePlays)
	out.Media.Err = firstErr(webErr(s, webmon.KeyMedia365), webErr(s, webmon.KeyMedia1))

	out.Payments.OK = s.Payments.OK
	out.Payments.Count = s.Payments.Count
	out.Payments.UsdtValue = s.Payments.UsdtValue
	out.Payments.Methods = len(s.Payments.Methods)
	out.Payments.Err = webErr(s, webmon.KeyCrypto)
	if l := s.Payments.Last; l != nil {
		out.Payments.Last = state.WebPaymentLine{
			Amount:  l.Amount,
			Country: l.Country,
			When:    l.When,
			AgeS:    l.Age.Seconds(),
		}
	}
	return out
}

// webErr returns the endpoint's recorded failure text ("" when healthy).
func webErr(s *webmon.Snapshot, key string) string {
	if e, ok := s.Errors[key]; ok && e != nil {
		return e.Error()
	}
	return ""
}

func firstErr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func i64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
