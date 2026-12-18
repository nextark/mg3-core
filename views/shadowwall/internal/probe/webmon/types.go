package webmon

import (
	"strings"
	"time"
)

// SiteStats is one summary endpoint's extracted fields, mirroring the old
// wall's _summary_from_public_endpoint
// (/var/lib/mg3/system/shadow_wall/core/monitor/shadow/_websites.py:116-161).
// Pointer fields are nil when the server omitted them (the old reader surfaced
// None there). "Views" are the CMS pageviews counts the old wall phrased as
// "visits" on the skyline.
type SiteStats struct {
	// SiteKey is the raw CMS siteKey ("all", "site-d", "shop", ...).
	SiteKey string
	// Name is the wall display name (see DisplayName).
	Name string
	// OK means the endpoint answered with a non-empty "summary" object.
	OK bool
	// Views* are summary.pageviews.{today,24h,7d,30d}.
	ViewsToday *int64
	Views24h   *int64
	Views7d    *int64
	Views30d   *int64
	// Uniques* are summary.uniques.{24h,7d,30d} (approximate distinct
	// visitors — rotating daily visit hash upstream).
	Uniques24h *int64
	Uniques7d  *int64
	Uniques30d *int64
	// TopPath is summary.top_pages.7d[0].label with its view count.
	TopPath      string
	TopPathViews *int64
	// GeneratedAt is summary.generatedAt, raw server text.
	GeneratedAt string
}

// CountryStat is one geo.countries row (country + pageviews), kept in the
// server's order (the CMS already sorts by pageviews desc).
type CountryStat struct {
	// Country is the ISO code normalized like the old `_country_label`:
	// blank and "ZZ" (GeoIP unresolved) become "UNKNOWN".
	Country   string
	PageViews int64
}

// GeoStats is the geo endpoint's extracted fields (top countries, days=1).
type GeoStats struct {
	// OK means the endpoint answered with a non-empty "geo" object.
	OK bool
	// TopCountries keeps every parsed row in server order; the adapter caps.
	TopCountries []CountryStat
}

// MediaStats merges the two media calls: days=365 (window totals + top
// release) and days=1 (true 24h plays), mirroring _public_media_stats
// (_websites.py:143-161).
type MediaStats struct {
	// OK means the days=365 call parsed a non-empty "media" object.
	OK bool
	// DayOK means the days=1 call parsed a non-empty "media" object.
	DayOK bool
	// Plays*/Downloads* are media.totals from the days=365 call.
	PlaysAllTime     *int64
	PlaysWindow      *int64
	DownloadsAllTime *int64
	DownloadsWindow  *int64
	// Plays24h is the days=1 call's media.totals.plays_window.
	Plays24h *int64
	// TopRelease is media.top_releases[0].label with its play count.
	TopRelease      string
	TopReleasePlays *int64
}

// CryptoMethod is one crypto.methods row. The old reader sums donationCount
// and historicalUsdtValue (websites/payments.py:12-40); Label keeps the
// method's identity for display when the server provides one. LastAt/Age come
// from the method's lastReceivedAt (confirmed live 2026-10-29) — the age of
// the newest donation line on that method.
type CryptoMethod struct {
	Label               string
	DonationCount       int64
	HistoricalUsdtValue float64
	LastAt              time.Time
	Age                 time.Duration
}

// PaymentLine is one payment/donation line (amount + age), shaped after the
// old wall's "last" payment dict {amount, currency, country, when}
// (websites/payments.py:58,113; v2_model.py:310-321).
type PaymentLine struct {
	// Amount is display text (the old reader str()s whatever arrives).
	Amount   string
	Currency string
	Country  string
	// When is the server's raw age/when text ("2H AGO" etc).
	When string
	// At is the parsed timestamp when the line carried a parseable one
	// (ts/timestamp/at, or an ISO `when`); zero otherwise.
	At time.Time
	// Age is Now-At clamped at zero; zero when At is unknown.
	Age time.Duration
}

// PaymentsStats is the crypto-donations endpoint's extracted fields.
type PaymentsStats struct {
	// OK means the endpoint answered with a non-empty "crypto" object.
	OK bool
	// Count is the sum of methods' donationCount (a transaction signal,
	// never a checkout/order claim — see payments.py:21-24).
	Count int64
	// UsdtValue is the sum of methods' historicalUsdtValue.
	UsdtValue float64
	// Methods are the per-method lines with amounts.
	Methods []CryptoMethod
	// Lines are donation/payment lines when the payload carries them.
	Lines []PaymentLine
	// Last is the payload's "last" payment line when present.
	Last *PaymentLine
}

// Snapshot is one sample of all ten endpoints. Sites and Errors are keyed by
// the endpoint keys (KeyAll ... KeyCrypto); one dead endpoint adds an *Error
// to Errors and never loses the rest.
type Snapshot struct {
	At       time.Time
	Sites    map[string]SiteStats
	Geo      GeoStats
	Media    MediaStats
	Payments PaymentsStats
	Errors   map[string]error
}

// recordError stores one per-endpoint failure.
func (s *Snapshot) recordError(e *Error) {
	if s.Errors == nil {
		s.Errors = map[string]error{}
	}
	s.Errors[e.Endpoint] = e
}

// siteDisplayNames maps CMS siteKeys to the wall's display names.
//
// Oddity, preserved from the old wall: the siteKey "site-d" is displayed as
// SITE-D (key and brand name differ). Unknown keys fall back to their
// uppercased siteKey.
var siteDisplayNames = map[string]string{
	"all":          "ALL",
	"site-d":       "SITE-D",
	"site-e":       "SITE-E",
	"shop":         "SITE-A",
	"site-b-tours": "SITE-TOURS",
	"site-f":       "SITE-F",
}

// DisplayName maps a CMS siteKey to the wall display name (the mapping above).
func DisplayName(siteKey string) string {
	if name, ok := siteDisplayNames[siteKey]; ok {
		return name
	}
	return strings.ToUpper(siteKey)
}
