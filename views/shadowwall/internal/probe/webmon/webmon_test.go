package webmon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// All fixture bodies below are SYNTHETIC: invented to match the field names
// the old readers extract (_websites.py:116-161,420-460,547-560 and
// websites/payments.py:12-40). They are not captured from the live endpoints.

const (
	synthSummaryAll       = `{"summary": {"pageviews": {"today": 111, "24h": 2222, "7d": 15000, "30d": 60000}, "uniques": {"24h": 900, "7d": 5000, "30d": 12000}, "top_pages": {"7d": [{"label": "/essays/launch", "views": 321}, {"label": "/about", "views": 12}]}, "generatedAt": "2026-10-29T10:00:00Z"}}`
	synthSummarySiteD     = `{"summary": {"pageviews": {"today": 20, "24h": 400, "7d": 3000, "30d": 20000}, "uniques": {"24h": 120, "7d": 3000, "30d": 8000}, "top_pages": {"7d": [{"label": "/site-d", "views": 50}]}, "generatedAt": "2026-10-29T09:50:00Z"}}`
	synthSummarySiteE     = `{"summary": {"pageviews": {"today": 5, "24h": 77, "7d": 500, "30d": 2100}, "uniques": {"7d": 400}, "top_pages": {"7d": [{"label": "/site-e", "views": 9}]}, "generatedAt": "2026-10-29T09:55:00Z"}}`
	synthSummaryShopSiteD = `{"summary": {"pageviews": {"24h": 1200, "30d": 40000}, "uniques": {"24h": 300}, "top_pages": {"7d": [{"label": "/shop", "views": 80}]}}}`
	synthSummaryShop      = `{"summary": {"pageviews": {"today": 90, "24h": 1300, "7d": 9000, "30d": 41000}, "uniques": {"24h": 350, "7d": 4200, "30d": 11000}, "top_pages": {"7d": [{"label": "/shop/night-drive", "views": 210}]}, "generatedAt": "2026-10-29T10:00:00Z"}}`
	synthSummarySiteF     = `{"summary": {"pageviews": {"today": 2, "24h": 45, "7d": 300, "30d": 1500}, "uniques": {"7d": 250}, "top_pages": {"7d": [{"label": "/site-f", "views": 7}]}, "generatedAt": "2026-10-29T08:00:00Z"}}`

	synthGeo = `{"geo": {"countries": [{"country": "us", "pageviews": 500}, {"country": "ZZ", "pageviews": 40}, {"country": "", "pageviews": 5}, {"country": "DE", "pageviews": 0}]}}`

	synthMedia365 = `{"media": {"totals": {"plays_all_time": 9000, "plays_window": 1200, "downloads_all_time": 300, "downloads_window": 40}, "top_releases": [{"label": "Night Drive", "plays": 210}]}}`
	synthMedia1   = `{"media": {"totals": {"plays_all_time": 9000, "plays_window": 77, "downloads_all_time": 300, "downloads_window": 2}}}`

	synthCrypto = `{"crypto": {"generatedAt": "2026-10-29T10:00:00Z", "methods": [{"methodKey": "tron", "label": "TRX / USDT TRC20", "donationCount": 4, "historicalUsdtValue": "250.5", "lastReceivedAt": "2026-10-29T08:00:00Z"}, {"methodKey": "btc", "label": "BTC", "donationCount": 1, "historicalUsdtValue": "100", "lastReceivedAt": ""}], "donations": [{"amount": "50", "currency": "USDT", "country": "DE", "when": "2H AGO", "ts": "2026-10-29T08:00:00Z"}], "last": {"amount": "50", "currency": "USDT", "country": "DE", "when": "2H AGO"}}}`
)

var fixedNow = time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)

// webmonServer serves endpoint bodies keyed by full path?query and records
// request methods (everything must stay GET).
type webmonServer struct {
	bodies   map[string]string
	statuses map[string]int
	slow     map[string]bool
	mu       sync.Mutex
	methods  []string
}

func newWebmonServer(bodies map[string]string) *webmonServer {
	return &webmonServer{bodies: bodies, statuses: map[string]int{}, slow: map[string]bool{}}
}

func (m *webmonServer) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.methods = append(m.methods, r.Method)
		m.mu.Unlock()
		if m.slow[r.URL.RequestURI()] {
			time.Sleep(300 * time.Millisecond)
		}
		if status, ok := m.statuses[r.URL.RequestURI()]; ok && status != 200 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("<html>boom</html>"))
			return
		}
		body, ok := m.bodies[r.URL.RequestURI()]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (m *webmonServer) allGet() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, method := range m.methods {
		if method != http.MethodGet {
			return false
		}
	}
	return true
}

// fixture runs one httptest server per public host (the endpoints span three
// hosts, and the path ?siteKey=shop exists on two of them).
type fixture struct {
	sitea, siteb, sitec *webmonServer
	c                   *Collector
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		sitea: newWebmonServer(map[string]string{
			"/cms/public/analytics/summary?siteKey=all":          synthSummaryAll,
			"/cms/public/analytics/summary?siteKey=site-d":       synthSummarySiteD,
			"/cms/public/analytics/summary?siteKey=site-e":       synthSummarySiteE,
			"/cms/public/analytics/summary?siteKey=site-b-tours": synthSummarySiteD,
			"/cms/public/analytics/summary?siteKey=shop":         synthSummaryShopSiteD,
			"/cms/public/analytics/geo?siteKey=shop&days=1":      synthGeo,
		}),
		siteb: newWebmonServer(map[string]string{
			"/cms/public/analytics/summary?siteKey=shop":        synthSummaryShop,
			"/cms/public/analytics/media?siteKey=shop&days=365": synthMedia365,
			"/cms/public/analytics/media?siteKey=shop&days=1":   synthMedia1,
			"/cms/public/support/crypto-donations?siteKey=shop": synthCrypto,
		}),
		sitec: newWebmonServer(map[string]string{
			"/cms/public/analytics/summary?siteKey=site-f": synthSummarySiteF,
		}),
	}
	s1 := f.sitea.serve(t)
	s2 := f.siteb.serve(t)
	s3 := f.sitec.serve(t)
	f.c = New()
	f.c.BaseURLs = map[string]string{
		HostCMSA: s1.URL,
		HostCMSB: s2.URL,
		HostCMSC: s3.URL,
	}
	f.c.Now = func() time.Time { return fixedNow }
	return f
}

// setAll replaces every fixture body (e.g. with "{}" for valid-empty runs).
func (f *fixture) setAll(body string) {
	for _, srv := range []*webmonServer{f.sitea, f.siteb, f.sitec} {
		for k := range srv.bodies {
			srv.bodies[k] = body
		}
	}
}

func wantCount(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d", name, got, want)
	}
}

func TestFetchNormal(t *testing.T) {
	f := newFixture(t)

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !f.sitea.allGet() || !f.siteb.allGet() || !f.sitec.allGet() {
		t.Error("non-GET request issued")
	}
	if len(snap.Errors) != 0 {
		t.Errorf("errors = %v, want none", snap.Errors)
	}
	if !snap.At.Equal(fixedNow) {
		t.Errorf("at = %v, want %v", snap.At, fixedNow)
	}
	if len(snap.Sites) != 7 {
		t.Errorf("sites = %d entries, want 7", len(snap.Sites))
	}

	all := snap.Sites[KeyAll]
	if !all.OK || all.SiteKey != "all" || all.Name != "ALL" {
		t.Errorf("site all = %+v", all)
	}
	wantCount(t, "all views today", all.ViewsToday, 111)
	wantCount(t, "all views 24h", all.Views24h, 2222)
	wantCount(t, "all views 7d", all.Views7d, 15000)
	wantCount(t, "all views 30d", all.Views30d, 60000)
	wantCount(t, "all uniques 24h", all.Uniques24h, 900)
	wantCount(t, "all uniques 7d", all.Uniques7d, 5000)
	wantCount(t, "all uniques 30d", all.Uniques30d, 12000)
	if all.TopPath != "/essays/launch" {
		t.Errorf("all top path = %q", all.TopPath)
	}
	wantCount(t, "all top path views", all.TopPathViews, 321)
	if all.GeneratedAt != "2026-10-29T10:00:00Z" {
		t.Errorf("all generatedAt = %q", all.GeneratedAt)
	}

	// Display-name oddity: siteKey "site-d" is displayed SITE-D.
	sitea := snap.Sites[KeySiteD]
	if sitea.Name != "SITE-D" {
		t.Errorf("site-d name = %q, want SITE-D", sitea.Name)
	}
	wantCount(t, "site-d views 24h", sitea.Views24h, 400)

	dem := snap.Sites[KeySiteE]
	if dem.Name != "SITE-E" || dem.TopPath != "/site-e" {
		t.Errorf("site-e = %+v", dem)
	}
	wantCount(t, "site-e views 24h", dem.Views24h, 77)

	shop := snap.Sites[KeyShop]
	if shop.Name != "SITE-A" || shop.TopPath != "/shop/night-drive" {
		t.Errorf("shop = %+v", shop)
	}
	wantCount(t, "shop views 24h", shop.Views24h, 1300)
	wantCount(t, "shop views 30d", shop.Views30d, 41000)

	shopSiteD := snap.Sites[KeyShopSiteD]
	if shopSiteD.SiteKey != "shop" || shopSiteD.Name != "SITE-A" {
		t.Errorf("shop-site-d = %+v", shopSiteD)
	}
	wantCount(t, "shop-site-d views 24h", shopSiteD.Views24h, 1200)

	sim := snap.Sites[KeySiteF]
	if sim.Name != "SITE-F" {
		t.Errorf("site-f name = %q", sim.Name)
	}
	wantCount(t, "site-f views 24h", sim.Views24h, 45)

	if !snap.Geo.OK || len(snap.Geo.TopCountries) != 4 {
		t.Fatalf("geo = %+v", snap.Geo)
	}
	if got := snap.Geo.TopCountries[0]; got.Country != "US" || got.PageViews != 500 {
		t.Errorf("geo[0] = %+v", got)
	}
	// ZZ and blank GeoIP codes present as UNKNOWN (old `_country_label`).
	if got := snap.Geo.TopCountries[1]; got.Country != "UNKNOWN" || got.PageViews != 40 {
		t.Errorf("geo[1] = %+v", got)
	}
	if got := snap.Geo.TopCountries[2]; got.Country != "UNKNOWN" || got.PageViews != 5 {
		t.Errorf("geo[2] = %+v", got)
	}
	// Rows are kept raw in server order — even zero-pageview rows.
	if got := snap.Geo.TopCountries[3]; got.Country != "DE" || got.PageViews != 0 {
		t.Errorf("geo[3] = %+v", got)
	}

	m := snap.Media
	if !m.OK || !m.DayOK {
		t.Errorf("media flags = %+v", m)
	}
	wantCount(t, "plays all time", m.PlaysAllTime, 9000)
	wantCount(t, "plays window", m.PlaysWindow, 1200)
	wantCount(t, "plays 24h", m.Plays24h, 77)
	wantCount(t, "downloads all time", m.DownloadsAllTime, 300)
	wantCount(t, "downloads window", m.DownloadsWindow, 40)
	if m.TopRelease != "Night Drive" {
		t.Errorf("top release = %q", m.TopRelease)
	}
	wantCount(t, "top release plays", m.TopReleasePlays, 210)

	p := snap.Payments
	if !p.OK {
		t.Errorf("payments flags = %+v", p)
	}
	if p.Count != 5 {
		t.Errorf("donation count = %d, want 5", p.Count)
	}
	if p.UsdtValue != 350.5 {
		t.Errorf("usdt value = %v, want 350.5", p.UsdtValue)
	}
	if len(p.Methods) != 2 || p.Methods[0].Label != "TRX / USDT TRC20" ||
		p.Methods[0].DonationCount != 4 || p.Methods[0].HistoricalUsdtValue != 250.5 {
		t.Errorf("methods = %+v", p.Methods)
	}
	if !p.Methods[0].LastAt.Equal(time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)) || p.Methods[0].Age != 2*time.Hour {
		t.Errorf("method 0 age = %+v, want 2h from lastReceivedAt", p.Methods[0])
	}
	if !p.Methods[1].LastAt.IsZero() || p.Methods[1].Age != 0 {
		t.Errorf("method 1 age = %+v, want zero without lastReceivedAt", p.Methods[1])
	}
	if len(p.Lines) != 1 {
		t.Fatalf("lines = %+v", p.Lines)
	}
	line := p.Lines[0]
	if line.Amount != "50" || line.Currency != "USDT" || line.Country != "DE" || line.When != "2H AGO" {
		t.Errorf("line = %+v", line)
	}
	if !line.At.Equal(time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("line at = %v", line.At)
	}
	if line.Age != 2*time.Hour {
		t.Errorf("line age = %v, want 2h", line.Age)
	}
	if p.Last == nil || p.Last.Amount != "50" || p.Last.When != "2H AGO" {
		t.Errorf("last = %+v", p.Last)
	}
	if p.Last != nil && (!p.Last.At.IsZero() || p.Last.Age != 0) {
		t.Errorf("last age = %+v, want zero without timestamp", p.Last)
	}
}

func TestFetchEmptyValid(t *testing.T) {
	f := newFixture(t)
	f.setAll("{}")

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Errors) != 0 {
		t.Errorf("errors = %v, want none", snap.Errors)
	}
	if len(snap.Sites) != 7 {
		t.Errorf("sites = %d entries, want 7", len(snap.Sites))
	}
	for key, st := range snap.Sites {
		if st.OK || st.Views24h != nil || st.TopPath != "" {
			t.Errorf("site %s = %+v, want zero with OK=false", key, st)
		}
	}
	if snap.Geo.OK || len(snap.Geo.TopCountries) != 0 {
		t.Errorf("geo = %+v", snap.Geo)
	}
	if snap.Media.OK || snap.Media.DayOK || snap.Media.Plays24h != nil {
		t.Errorf("media = %+v", snap.Media)
	}
	if snap.Payments.OK || snap.Payments.Count != 0 || len(snap.Payments.Methods) != 0 {
		t.Errorf("payments = %+v", snap.Payments)
	}
}

func TestFetchMalformedDegrades(t *testing.T) {
	f := newFixture(t)
	f.setAll("{}")
	f.sitea.bodies["/cms/public/analytics/summary?siteKey=all"] = synthSummaryAll
	f.sitea.bodies["/cms/public/analytics/geo?siteKey=shop&days=1"] = `{"geo": {"countries": 5}}`
	f.siteb.bodies["/cms/public/support/crypto-donations?siteKey=shop"] = `{"crypto": {"methods": [{"donationCount": -1}]}}`

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v (partial failures must not be a top-level error)", err)
	}
	if !snap.Sites[KeyAll].OK {
		t.Errorf("site all = %+v, want healthy despite geo/crypto failures", snap.Sites[KeyAll])
	}
	if len(snap.Errors) != 2 {
		t.Fatalf("errors = %v, want exactly geo + crypto", snap.Errors)
	}
	if !IsKind(snap.Errors[KeyGeo], KindMalformed) {
		t.Errorf("geo error = %v, want malformed", snap.Errors[KeyGeo])
	}
	if !IsKind(snap.Errors[KeyCrypto], KindMalformed) {
		t.Errorf("crypto error = %v, want malformed", snap.Errors[KeyCrypto])
	}
}

func TestFetchBadStatusPerEndpoint(t *testing.T) {
	f := newFixture(t)
	f.siteb.statuses["/cms/public/analytics/media?siteKey=shop&days=365"] = 503

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	e, ok := snap.Errors[KeyMedia365]
	if !ok {
		t.Fatalf("errors = %v, want media-365 entry", snap.Errors)
	}
	var typed *Error
	if !errors.As(e, &typed) || typed.Kind != KindBadStatus || typed.StatusCode != 503 {
		t.Errorf("media-365 error = %v, want bad_status 503", e)
	}
	// The days=1 call still feeds 24h plays.
	if snap.Media.OK || !snap.Media.DayOK {
		t.Errorf("media = %+v", snap.Media)
	}
	wantCount(t, "plays 24h", snap.Media.Plays24h, 77)
}

func TestFetchUnreachableHost(t *testing.T) {
	f := newFixture(t)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead.Close() // connection refused from here on
	f.c.BaseURLs[HostCMSC] = dead.URL

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !IsKind(snap.Errors[KeySiteF], KindUnreachable) {
		t.Errorf("site-f error = %v, want unreachable", snap.Errors[KeySiteF])
	}
	if !snap.Sites[KeyAll].OK || !snap.Sites[KeyShop].OK {
		t.Error("other sites lost alongside one unreachable host")
	}
	if _, ok := snap.Sites[KeySiteF]; ok {
		t.Error("site-f site entry should be absent on fetch failure")
	}
}

func TestFetchTimeoutPerEndpoint(t *testing.T) {
	f := newFixture(t)
	f.siteb.slow["/cms/public/support/crypto-donations?siteKey=shop"] = true
	f.c.HTTPClient = &http.Client{Timeout: 100 * time.Millisecond}

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !IsKind(snap.Errors[KeyCrypto], KindTimeout) {
		t.Errorf("crypto error = %v, want timeout", snap.Errors[KeyCrypto])
	}
	if snap.Payments.OK {
		t.Errorf("payments = %+v, want OK=false on timeout", snap.Payments)
	}
	if !snap.Sites[KeyShop].OK {
		t.Error("shop summary lost alongside one slow endpoint")
	}
}

func TestFetchTooLargeBody(t *testing.T) {
	f := newFixture(t)
	f.c.MaxBodyBytes = 1024
	f.sitea.bodies["/cms/public/analytics/geo?siteKey=shop&days=1"] = strings.Repeat("x", 2048)

	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !IsKind(snap.Errors[KeyGeo], KindTooLarge) {
		t.Errorf("geo error = %v, want too_large", snap.Errors[KeyGeo])
	}
	if !snap.Sites[KeyAll].OK {
		t.Error("sites lost alongside one oversized body")
	}
}

func TestFetchAllFailed(t *testing.T) {
	f := newFixture(t)
	for _, srv := range []*webmonServer{f.sitea, f.siteb, f.sitec} {
		for path := range srv.bodies {
			srv.statuses[path] = 500
		}
	}

	snap, err := f.c.Fetch(context.Background())
	if err == nil {
		t.Fatal("Fetch: want top-level error when every endpoint fails")
	}
	if snap == nil {
		t.Fatal("Fetch: snapshot must survive a fully-failed fetch")
	}
	if len(snap.Errors) != len(endpointTable) {
		t.Errorf("errors = %d entries, want %d", len(snap.Errors), len(endpointTable))
	}
	if !IsKind(err, KindBadStatus) {
		t.Errorf("err = %v, want bad_status", err)
	}
}

func TestFetchCanceledContext(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	snap, err := f.c.Fetch(ctx)
	if snap != nil {
		t.Errorf("snap = %+v, want nil", snap)
	}
	if !IsKind(err, KindTimeout) {
		t.Errorf("err = %v, want timeout", err)
	}
}

func TestErrorFormattingAndIsKind(t *testing.T) {
	e := &Error{Kind: KindBadStatus, Endpoint: KeyGeo, StatusCode: 502, Err: errors.New("upstream")}
	got := e.Error()
	for _, want := range []string{"webmon: geo: bad_status", "http 502", "upstream"} {
		if !strings.Contains(got, want) {
			t.Errorf("Error() = %q, want substring %q", got, want)
		}
	}
	if !IsKind(e, KindBadStatus) {
		t.Error("IsKind(BadStatus) = false")
	}
	if IsKind(e, KindTimeout) || IsKind(nil, KindBadStatus) {
		t.Error("IsKind false positives")
	}
	if !IsKind(errors.Join(errors.New("other"), e), KindBadStatus) {
		t.Error("IsKind must see through joined errors")
	}
	if (&Error{Kind: KindTimeout}).Error() != "webmon: : timeout" {
		t.Error("bare Error() format changed")
	}
}

func TestDisplayNameTable(t *testing.T) {
	cases := map[string]string{
		"all":         "ALL",
		"site-d":      "SITE-D", // oddity: key and brand name differ
		"site-e":      "SITE-E",
		"shop":        "SITE-A",
		"site-f":      "SITE-F",
		"unknown_key": "UNKNOWN_KEY",
	}
	for key, want := range cases {
		if got := DisplayName(key); got != want {
			t.Errorf("DisplayName(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestNewDefaults(t *testing.T) {
	c := New()
	if c.HTTPClient == nil {
		t.Fatal("HTTPClient = nil")
	}
	if c.HTTPClient.Timeout < 3*time.Second || c.HTTPClient.Timeout > 5*time.Second {
		t.Errorf("timeout = %v, want 3-5s", c.HTTPClient.Timeout)
	}
	if c.MaxBodyBytes != 512<<10 {
		t.Errorf("MaxBodyBytes = %d, want %d", c.MaxBodyBytes, 512<<10)
	}
	if c.Now == nil {
		t.Error("Now = nil")
	}
	for _, host := range []string{HostCMSA, HostCMSB, HostCMSC} {
		if c.BaseURLs[host] == "" {
			t.Errorf("BaseURLs[%s] = empty", host)
		}
	}
}

// --- parser tables: garbage -> typed error, coercion and valid-empty ---

type decodeCase struct {
	name    string
	body    string
	wantErr bool
}

func runDecodeCases(t *testing.T, cases []decodeCase, run func(body []byte) error) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := run([]byte(tc.body))
			if tc.wantErr && err == nil {
				t.Errorf("body %s: err = nil, want malformed", tc.body)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("body %s: err = %v, want nil", tc.body, err)
			}
		})
	}
}

func TestDecodeSummaryGarbage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{"empty body", ``, true},
		{"null body", `null`, true},
		{"array body", `[]`, true},
		{"string body", `"x"`, true},
		{"broken json", `{`, true},
		{"summary not object", `{"summary": 5}`, true},
		{"summary array", `{"summary": []}`, true},
		{"pageviews not object", `{"summary": {"pageviews": []}}`, true},
		{"count text garbage", `{"summary": {"pageviews": {"24h": "many"}}}`, true},
		{"count negative", `{"summary": {"pageviews": {"24h": -5}}}`, true},
		{"count fractional", `{"summary": {"pageviews": {"24h": 3.5}}}`, true},
		{"count bool", `{"summary": {"pageviews": {"24h": true}}}`, true},
		{"uniques garbage", `{"summary": {"uniques": {"7d": {"n": 1}}}}`, true},
		{"top_pages not object", `{"summary": {"top_pages": 3}}`, true},
		{"top_pages.7d not array", `{"summary": {"top_pages": {"7d": {}}}}`, true},
		{"top_pages.7d[0] not object", `{"summary": {"top_pages": {"7d": [7]}}}`, true},
		{"top_pages views garbage", `{"summary": {"top_pages": {"7d": [{"label": "/x", "views": []}]}}}`, true},
		{"generatedAt garbage", `{"summary": {"generatedAt": []}}`, true},
		{"valid full", synthSummaryAll, false},
		{"valid numeric strings", `{"summary": {"pageviews": {"24h": "12"}}}`, false},
		{"valid integral float", `{"summary": {"pageviews": {"30d": 3.0}}}`, false},
		{"valid null fields", `{"summary": {"pageviews": {"24h": null}, "uniques": null, "top_pages": {"7d": null}, "generatedAt": null}}`, false},
	}, func(body []byte) error {
		var st SiteStats
		return decodeSummary(body, &st)
	})
}

func TestDecodeGeoGarbage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{"empty body", ``, true},
		{"geo not object", `{"geo": []}`, true},
		{"countries not array", `{"geo": {"countries": 5}}`, true},
		{"row not object", `{"geo": {"countries": ["US"]}}`, true},
		{"country garbage", `{"geo": {"countries": [{"country": {}, "pageviews": 1}]}}`, true},
		{"pageviews garbage", `{"geo": {"countries": [{"country": "US", "pageviews": "lots"}]}}`, true},
		{"pageviews negative", `{"geo": {"countries": [{"country": "US", "pageviews": -1}]}}`, true},
		{"valid", synthGeo, false},
		{"valid numeric string pageviews", `{"geo": {"countries": [{"country": "US", "pageviews": "7"}]}}`, false},
	}, func(body []byte) error {
		var g GeoStats
		return decodeGeo(body, &g)
	})
}

func TestDecodeMediaGarbage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{"empty body", ``, true},
		{"media not object", `{"media": 1}`, true},
		{"totals not object", `{"media": {"totals": []}}`, true},
		{"plays garbage", `{"media": {"totals": {"plays_window": "x"}}}`, true},
		{"top_releases not array", `{"media": {"top_releases": 2}}`, true},
		{"release not object", `{"media": {"top_releases": ["x"]}}`, true},
		{"release label garbage", `{"media": {"top_releases": [{"label": []}]}}`, true},
		{"valid", synthMedia365, false},
	}, func(body []byte) error {
		_, err := decodeMediaBody(body)
		return err
	})
}

func TestDecodeCryptoGarbage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{"empty body", ``, true},
		{"crypto not object", `{"crypto": 4}`, true},
		{"methods not array", `{"crypto": {"methods": 5}}`, true},
		{"method not object", `{"crypto": {"methods": [7]}}`, true},
		{"donationCount garbage", `{"crypto": {"methods": [{"donationCount": "many"}]}}`, true},
		{"donationCount negative", `{"crypto": {"methods": [{"donationCount": -2}]}}`, true},
		{"donationCount fractional", `{"crypto": {"methods": [{"donationCount": 1.5}]}}`, true},
		{"usdt garbage", `{"crypto": {"methods": [{"historicalUsdtValue": []}]}}`, true},
		{"usdt negative", `{"crypto": {"methods": [{"historicalUsdtValue": -1}]}}`, true},
		{"donations not array", `{"crypto": {"donations": 3}}`, true},
		{"line not object", `{"crypto": {"donations": ["x"]}}`, true},
		{"line amount garbage", `{"crypto": {"donations": [{"amount": {}}]}}`, true},
		{"last not object", `{"crypto": {"last": 5}}`, true},
		{"valid", synthCrypto, false},
		{"valid numeric strings", `{"crypto": {"methods": [{"donationCount": "3", "historicalUsdtValue": "1.5"}]}}`, false},
		{"valid numeric numbers", `{"crypto": {"methods": [{"donationCount": 2, "historicalUsdtValue": 3.5}]}}`, false},
	}, func(body []byte) error {
		var p PaymentsStats
		return decodeCrypto(body, &p)
	})
}

func TestDecodeValidEmpty(t *testing.T) {
	// Absent/null/empty containers parse cleanly with OK=false (the old
	// wall's ok flags require a non-empty container object). A present
	// container with only null leaves is non-empty -> OK=true, zero values.
	type emptyCase struct {
		name string
		body string
		ok   bool
	}
	t.Run("summary", func(t *testing.T) {
		for _, tc := range []emptyCase{
			{"no key", `{}`, false},
			{"empty", `{"summary": {}}`, false},
			{"null", `{"summary": null}`, false},
			{"null leaves", `{"summary": {"pageviews": null}}`, true},
		} {
			var st SiteStats
			if err := decodeSummary([]byte(tc.body), &st); err != nil {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			if st.OK != tc.ok {
				t.Errorf("%s: OK = %v, want %v", tc.name, st.OK, tc.ok)
			}
		}
	})
	t.Run("geo", func(t *testing.T) {
		for _, tc := range []emptyCase{
			{"no key", `{}`, false},
			{"empty", `{"geo": {}}`, false},
			{"null", `{"geo": null}`, false},
			{"null countries", `{"geo": {"countries": null}}`, true},
		} {
			var g GeoStats
			if err := decodeGeo([]byte(tc.body), &g); err != nil {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			if g.OK != tc.ok {
				t.Errorf("%s: OK = %v, want %v", tc.name, g.OK, tc.ok)
			}
		}
	})
	t.Run("media", func(t *testing.T) {
		for _, tc := range []emptyCase{
			{"no key", `{}`, false},
			{"empty", `{"media": {}}`, false},
			{"null", `{"media": null}`, false},
			{"null totals", `{"media": {"totals": null}}`, true},
		} {
			mb, err := decodeMediaBody([]byte(tc.body))
			if err != nil {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			if mb.ok != tc.ok {
				t.Errorf("%s: ok = %v, want %v", tc.name, mb.ok, tc.ok)
			}
		}
	})
	t.Run("crypto", func(t *testing.T) {
		for _, tc := range []emptyCase{
			{"no key", `{}`, false},
			{"empty", `{"crypto": {}}`, false},
			{"null", `{"crypto": null}`, false},
			{"null methods", `{"crypto": {"methods": null}}`, true},
		} {
			var p PaymentsStats
			if err := decodeCrypto([]byte(tc.body), &p); err != nil {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			if p.OK != tc.ok {
				t.Errorf("%s: OK = %v, want %v", tc.name, p.OK, tc.ok)
			}
		}
	})
}

func TestNumericStringCoercion(t *testing.T) {
	// The old readers coerce via Python int()/float(); numeric strings are
	// recognized values, not garbage.
	var st SiteStats
	body := `{"summary": {"pageviews": {"24h": "12", "30d": 3.0}, "uniques": {"7d": "5"}}}`
	if err := decodeSummary([]byte(body), &st); err != nil {
		t.Fatalf("err = %v", err)
	}
	wantCount(t, "views 24h", st.Views24h, 12)
	wantCount(t, "views 30d", st.Views30d, 3)
	wantCount(t, "uniques 7d", st.Uniques7d, 5)
}

func TestUnknownFieldsIgnored(t *testing.T) {
	var st SiteStats
	body := `{"summary": {"zzz": {"deep": [1, 2]}, "pageviews": {"today": 1, "24h": 7, "7d": 2, "30d": 3, "1h": 9}, "top_pages": {"30d": "x", "7d": [{"label": "/a", "views": 4, "extra": true}]}}, "root_extra": 1}`
	if err := decodeSummary([]byte(body), &st); err != nil {
		t.Fatalf("err = %v", err)
	}
	wantCount(t, "views 24h", st.Views24h, 7)
	if st.TopPath != "/a" {
		t.Errorf("top path = %q", st.TopPath)
	}
	wantCount(t, "top path views", st.TopPathViews, 4)
}

func TestPaymentLineTimestampsAndAge(t *testing.T) {
	var p PaymentsStats
	body := `{"crypto": {"donations": [
		{"amount": "10", "currency": "EUR", "country": "DE", "when": "2026-10-29T09:30:00Z"},
		{"amount": "20", "when": "3H AGO", "ts": "2026-10-29 07:00:00"},
		{"amount": "30", "when": "SOMETIME"},
		{"amount": 40, "when": null}
	]}}`
	if err := decodeCrypto([]byte(body), &p); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(p.Lines) != 4 {
		t.Fatalf("lines = %+v", p.Lines)
	}
	// ISO `when` parsed when no explicit ts is present.
	if !p.Lines[0].At.Equal(time.Date(2026, 10, 29, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("line 0 at = %v", p.Lines[0].At)
	}
	// Explicit ts wins; non-RFC3339 ISO layout accepted.
	if !p.Lines[1].At.Equal(time.Date(2026, 10, 29, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("line 1 at = %v", p.Lines[1].At)
	}
	// Unparseable `when` is kept as text, timestamp stays zero (old
	// `_timestamp` tolerance) — not an error.
	if !p.Lines[2].At.IsZero() || p.Lines[2].When != "SOMETIME" {
		t.Errorf("line 2 = %+v", p.Lines[2])
	}
	// Numbers stringify for display text.
	if p.Lines[3].Amount != "40" {
		t.Errorf("line 3 amount = %q", p.Lines[3].Amount)
	}

	computeAges(fixedNow, &p)
	if p.Lines[0].Age != 30*time.Minute {
		t.Errorf("line 0 age = %v, want 30m", p.Lines[0].Age)
	}
	if p.Lines[1].Age != 3*time.Hour {
		t.Errorf("line 1 age = %v, want 3h", p.Lines[1].Age)
	}
	if p.Lines[2].Age != 0 {
		t.Errorf("line 2 age = %v, want 0", p.Lines[2].Age)
	}

	// Future stamps clamp to zero age (old `_age_from_session` clamp).
	future := PaymentLine{At: fixedNow.Add(time.Hour)}
	p2 := PaymentsStats{Lines: []PaymentLine{future}}
	computeAges(fixedNow, &p2)
	if p2.Lines[0].Age != 0 {
		t.Errorf("future age = %v, want 0", p2.Lines[0].Age)
	}
}

func TestDecodeNeverPanics(t *testing.T) {
	bodies := []string{
		"", " ", "null", "[]", "[[[[[", `"\""`, "0", "true", "{", "{}{}",
		`{"summary":`, `{"summary": {"pageviews": {"24h": 1e999}}}`,
		`{"geo": {"countries": [null, 1, [], "x"]}}`,
		`{"crypto": {"methods": [null], "donations": [null], "last": null}}`,
		`{"media": {"totals": null, "top_releases": [null]}}`,
		"\x00\x01", `{"summary": {"top_pages": {"7d": [{}]}}}`,
	}
	decoders := map[string]func([]byte) error{
		"summary": func(b []byte) error { var v SiteStats; return decodeSummary(b, &v) },
		"geo":     func(b []byte) error { var v GeoStats; return decodeGeo(b, &v) },
		"media":   func(b []byte) error { _, err := decodeMediaBody(b); return err },
		"crypto":  func(b []byte) error { var v PaymentsStats; return decodeCrypto(b, &v) },
	}
	for name, decode := range decoders {
		t.Run(name, func(t *testing.T) {
			for _, body := range bodies {
				// Must return (error or not) and never panic.
				_ = decode([]byte(body))
			}
		})
	}
}
