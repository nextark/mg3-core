package state

// The WORLD deck's typed domain (PLAN.md panes, "Scene WORLD"): web
// stats per site, geo, media and donations. Wire-layer mapping lives in
// cmd (webmap.go); collectors never see these types. Per-block Err flags
// carry endpoint failures so a dead endpoint dims only its block (absent
// affordance) and never crashes the wall.

// WebSite is one site's summary row (the skyline tower / spotlight data).
// Views are CMS pageviews the old wall phrased as "visits"; Uniques are
// approximate distinct visitors. A site with OK=true and zero views is a
// valid-empty site — distinct from Err != "" (endpoint down, absent).
type WebSite struct {
	ID           string `json:"id"` // CMS siteKey ("all", "site-d", ...)
	Name         string `json:"name"`
	OK           bool   `json:"ok"`
	ViewsToday   int64  `json:"views_today"`
	Views24h     int64  `json:"views_24h"`
	Views7d      int64  `json:"views_7d"`
	Views30d     int64  `json:"views_30d"`
	Uniques24h   int64  `json:"uniques_24h"`
	Uniques7d    int64  `json:"uniques_7d"`
	Uniques30d   int64  `json:"uniques_30d"`
	TopPath      string `json:"top_path"`
	TopPathViews int64  `json:"top_path_views"`
	Err          string `json:"error,omitempty"` // endpoint failure → absent
	// NoFeed marks a site that has no visit feed at all (a designed absence, not a
	// failure): the pane says so plainly and shows no numbers.
	NoFeed bool `json:"no_feed,omitempty"`
	// Shared puts the site on the page of the one before it (two small blocks on one
	// page).
	Shared bool `json:"shared,omitempty"`
}

// WebCountry is one geo row (country + pageviews, server order).
type WebCountry struct {
	Country   string `json:"country"`
	PageViews int64  `json:"page_views"`
}

// WebGeo is the geo endpoint's projection.
type WebGeo struct {
	OK           bool         `json:"ok"`
	TopCountries []WebCountry `json:"top_countries"`
	Err          string       `json:"error,omitempty"`
}

// WebMedia is the media endpoints' projection (365-day totals + 24h plays).
type WebMedia struct {
	OK               bool   `json:"ok"`
	Plays24h         int64  `json:"plays_24h"`
	PlaysAllTime     int64  `json:"plays_all_time"`
	DownloadsAllTime int64  `json:"downloads_all_time"`
	TopRelease       string `json:"top_release"`
	TopReleasePlays  int64  `json:"top_release_plays"`
	Err              string `json:"error,omitempty"`
}

// WebPaymentLine is the latest donation/payment line.
type WebPaymentLine struct {
	Amount  string  `json:"amount"`
	Country string  `json:"country"`
	When    string  `json:"when"`  // server's raw age text
	AgeS    float64 `json:"age_s"` // parsed age in seconds (0 = unknown)
}

// WebPayments is the crypto-donations endpoint's projection. Count is a
// transaction signal, never a checkout/order claim.
type WebPayments struct {
	OK        bool           `json:"ok"`
	Count     int64          `json:"count"`
	UsdtValue float64        `json:"usdt_value"`
	Methods   int            `json:"methods"`
	Last      WebPaymentLine `json:"last"`
	Err       string         `json:"error,omitempty"`
}

// Web is domain "web": one WORLD sample. Sites keep display order (ALL
// first when present, then the four towers).
type Web struct {
	Sites    []WebSite   `json:"sites"`
	Geo      WebGeo      `json:"geo"`
	Media    WebMedia    `json:"media"`
	Payments WebPayments `json:"payments"`
}
