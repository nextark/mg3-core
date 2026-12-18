// Package webmon is a read-only HTTP client for the public no-auth CMS
// web-analytics endpoints the old shadow wall's WORLD scene consumed
// (PLAN.md probe table): per-site summaries, top countries,
// SITE-A music/media totals and the crypto-donations feed across the three
// public hosts (cms-a.example, cms-b.example, cms-c.example).
//
// GET only, bounded per request and per body; Fetch runs the ten endpoints
// concurrently and degrades per endpoint — one dead endpoint yields a typed
// *Error in Snapshot.Errors and never loses the rest. Only a fully-failed
// fetch surfaces a top-level error. Bodies are parsed into raw display types
// (no internal/state import): the schema adapter comes later with the WORLD
// panes. Garbage bodies produce a typed error and never panic.
//
// Routing mirrors the old wall's open_pinned_https: the /cms/public/ hosts
// are dialed at the LAN peer in DefaultPinnedPeers with canonical Host, SNI
// and certificate validation (the public edge 403s these paths; see
// DefaultPinnedPeers).
package webmon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrorKind classifies fetch failures for the wall's staleness logic.
type ErrorKind string

const (
	// KindUnreachable: transport failure (refused, DNS, reset).
	KindUnreachable ErrorKind = "unreachable"
	// KindTimeout: the bounded request ran out of time.
	KindTimeout ErrorKind = "timeout"
	// KindBadStatus: the endpoint answered with a non-2xx status.
	KindBadStatus ErrorKind = "bad_status"
	// KindMalformed: 2xx body that is not the expected JSON shape.
	KindMalformed ErrorKind = "malformed"
	// KindTooLarge: response body exceeded the collector's body cap.
	KindTooLarge ErrorKind = "too_large"
)

// Error is a typed per-endpoint failure. Endpoint holds the endpoint key
// (KeyAll ... KeyCrypto); StatusCode is set for KindBadStatus. Err carries
// the cause.
type Error struct {
	Kind       ErrorKind
	Endpoint   string
	StatusCode int
	Err        error
}

func (e *Error) Error() string {
	base := "webmon: " + e.Endpoint + ": " + string(e.Kind)
	if e.StatusCode != 0 {
		base += fmt.Sprintf(" (http %d)", e.StatusCode)
	}
	if e.Err != nil {
		base += ": " + e.Err.Error()
	}
	return base
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is (or joins) a *Error of the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Host keys for BaseURLs (the three distinct public hosts in rows 18-21).
const (
	HostCMSA = "cms-a.example"
	HostCMSB = "cms-b.example"
	HostCMSC = "cms-c.example"
)

// Endpoint keys. The summary keys double as Snapshot.Sites keys; the two
// shop summaries share siteKey "shop" and are kept apart by key (KeyShop is
// the canonical cms-b.example one — the old wall's "shop" summary
// (_websites.py:552); KeyShopSiteD is the cms-a.example cross-check copy).
const (
	KeyAll       = "all"
	KeySiteD     = "site-d"
	KeySiteE     = "site-e"
	KeyTours     = "site-b-tours"
	KeyShop      = "shop"
	KeyShopSiteD = "shop-site-d"
	KeySiteF     = "site-f"
	KeyGeo       = "geo"
	KeyMedia365  = "media-365"
	KeyMedia1    = "media-1"
	KeyCrypto    = "crypto"
)

// DefaultBaseURLs are the public hosts (no auth), overridable per host for
// tests via Collector.BaseURLs.
var DefaultBaseURLs = map[string]string{
	HostCMSA: "https://cms-a.example",
	HostCMSB: "https://cms-b.example",
	HostCMSC: "https://cms-c.example",
}

// DefaultPinnedPeers mirrors the old wall's open_pinned_https peers map
// (_common.py:_http_json_probe -> core/utils/pinned_https.py): requests to
// /cms/public/ on the three CMS hosts dial the LAN peer 192.0.2.1 while the
// canonical hostname keeps the Host header, SNI and certificate validation.
// The public edge answers 403 to every /cms/public/ request regardless of
// User-Agent (verified live 2026-10-29), so this pin is the old wall's actual
// — and only — data path. Never fall back to DNS on connection error (the old
// mechanism refuses to); callers override HTTPClient to change routing.
var DefaultPinnedPeers = map[string]string{
	HostCMSA: "192.0.2.1",
	HostCMSB: "192.0.2.1",
	HostCMSC: "192.0.2.1",
}

// endpointKind selects the parser sink for one endpoint.
type endpointKind int

const (
	kindSummary endpointKind = iota
	kindGeo
	kindMedia365
	kindMedia1
	kindCrypto
)

// endpoint is one fixed GET target (path includes the query).
type endpoint struct {
	key     string
	host    string
	path    string
	siteKey string // summary endpoints only
	kind    endpointKind
}

// endpointTable is the complete request set, in stable order (rows 18-21).
var endpointTable = []endpoint{
	{KeyAll, HostCMSA, "/cms/public/analytics/summary?siteKey=all", "all", kindSummary},
	{KeySiteD, HostCMSA, "/cms/public/analytics/summary?siteKey=site-d", "site-d", kindSummary},
	{KeySiteE, HostCMSA, "/cms/public/analytics/summary?siteKey=site-e", "site-e", kindSummary},
	{KeyTours, HostCMSA, "/cms/public/analytics/summary?siteKey=site-b-tours", "site-b-tours", kindSummary},
	{KeyShopSiteD, HostCMSA, "/cms/public/analytics/summary?siteKey=shop", "shop", kindSummary},
	{KeyShop, HostCMSB, "/cms/public/analytics/summary?siteKey=shop", "shop", kindSummary},
	{KeySiteF, HostCMSC, "/cms/public/analytics/summary?siteKey=site-f", "site-f", kindSummary},
	{KeyGeo, HostCMSA, "/cms/public/analytics/geo?siteKey=shop&days=1", "", kindGeo},
	{KeyMedia365, HostCMSB, "/cms/public/analytics/media?siteKey=shop&days=365", "", kindMedia365},
	{KeyMedia1, HostCMSB, "/cms/public/analytics/media?siteKey=shop&days=1", "", kindMedia1},
	{KeyCrypto, HostCMSB, "/cms/public/support/crypto-donations?siteKey=shop", "", kindCrypto},
}

const (
	// defaultTimeout bounds one request (the brief's 3-5 s window; the old
	// wall used 3-4 s).
	defaultTimeout = 4 * time.Second
	// DefaultMaxBodyBytes bounds one endpoint body (512 KiB).
	DefaultMaxBodyBytes = 512 << 10
	// maxConcurrentFetches bounds the fetch fan-out.
	maxConcurrentFetches = 5
)

// Collector GETs the public CMS endpoints. Zero value is not usable; call New.
type Collector struct {
	// HTTPClient used for the GETs; default a client bounded by
	// defaultTimeout. A positive client Timeout also bounds each request
	// context.
	HTTPClient *http.Client
	// BaseURLs overrides the per-host base URLs (keyed by HostCMSA /
	// HostCMSB / HostCMSC). Missing keys fall back to
	// DefaultBaseURLs; tests point hosts at httptest servers.
	BaseURLs map[string]string
	// MaxBodyBytes bounds one response body; default DefaultMaxBodyBytes.
	MaxBodyBytes int
	// Now stamps the sample and payment-line ages; default time.Now.
	Now func() time.Time
}

// New returns a live collector against the default public hosts (BaseURLs is
// a private copy of DefaultBaseURLs; tests override per host). The default
// client routes through DefaultPinnedPeers like the old wall; callers may
// replace HTTPClient entirely to change routing.
func New() *Collector {
	base := make(map[string]string, len(DefaultBaseURLs))
	for host, url := range DefaultBaseURLs {
		base[host] = url
	}
	return &Collector{
		HTTPClient: &http.Client{
			Timeout:       defaultTimeout,
			Transport:     pinnedTransport(DefaultPinnedPeers),
			CheckRedirect: sameOriginRedirect,
		},
		BaseURLs:     base,
		MaxBodyBytes: DefaultMaxBodyBytes,
		Now:          time.Now,
	}
}

// pinnedTransport dials peers[host]:port in place of host:port (port 443
// only), like the old _PinnedConnection: TLS ServerName and the Host header
// stay on the canonical hostname. Pinned origins never go through a proxy
// (old ProxyHandler({})).
func pinnedTransport(peers map[string]string) *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	dialer := &net.Dialer{Timeout: defaultTimeout}
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, pinnedDialAddr(addr, peers))
	}
	return base
}

// pinnedDialAddr maps host:port to the pinned peer's address for port 443;
// everything else is untouched (the old mechanism pins https/443 only).
func pinnedDialAddr(addr string, peers map[string]string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if peer, ok := peers[host]; ok && port == "443" {
		return net.JoinHostPort(peer, port)
	}
	return addr
}

// sameOriginRedirect mirrors _SameOriginRedirect: a fetch must not be
// redirected off its origin.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	old := via[0].URL
	if req.URL.Scheme != old.Scheme || req.URL.Host != old.Host {
		return errors.New("webmon: redirect outside origin refused")
	}
	return nil
}

// Fetch GETs all ten endpoints concurrently (bounded). Every failure is
// recorded per endpoint in Snapshot.Errors; a top-level error is returned only
// when every endpoint failed (the snapshot still carries the evidence). It
// never panics and never POSTs.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: KindTimeout, Err: err}
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	snap := &Snapshot{At: now, Sites: map[string]SiteStats{}}

	type result struct {
		ep   endpoint
		body []byte
		e    *Error
	}
	results := make([]result, len(endpointTable))
	sem := make(chan struct{}, maxConcurrentFetches)
	var wg sync.WaitGroup
	for i, ep := range endpointTable {
		wg.Add(1)
		go func(i int, ep endpoint) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			body, e := c.get(ctx, ep)
			results[i] = result{ep: ep, body: body, e: e}
		}(i, ep)
	}
	wg.Wait()

	var errs []error
	for _, r := range results {
		if r.e != nil {
			snap.recordError(r.e)
			errs = append(errs, r.e)
			continue
		}
		if err := c.apply(snap, r.ep, r.body); err != nil {
			e := &Error{Kind: KindMalformed, Endpoint: r.ep.key, Err: err}
			snap.recordError(e)
			errs = append(errs, e)
		}
	}
	computeAges(now, &snap.Payments)

	// Per-endpoint degradation: partial success returns (snap, nil) with the
	// failures in snap.Errors. Only a fully-failed fetch is a top-level error.
	if len(errs) == len(endpointTable) {
		return snap, errors.Join(errs...)
	}
	return snap, nil
}

// apply routes one parsed body into the snapshot.
func (c *Collector) apply(snap *Snapshot, ep endpoint, body []byte) error {
	switch ep.kind {
	case kindSummary:
		var st SiteStats
		if err := decodeSummary(body, &st); err != nil {
			return err
		}
		st.SiteKey = ep.siteKey
		st.Name = DisplayName(ep.siteKey)
		snap.Sites[ep.key] = st
	case kindGeo:
		return decodeGeo(body, &snap.Geo)
	case kindMedia365:
		return decodeMedia365(body, &snap.Media)
	case kindMedia1:
		return decodeMedia1(body, &snap.Media)
	case kindCrypto:
		return decodeCrypto(body, &snap.Payments)
	}
	return nil
}

// get performs one bounded GET and returns the (capped) body.
func (c *Collector) get(ctx context.Context, ep endpoint) ([]byte, *Error) {
	base := DefaultBaseURLs[ep.host]
	if c.BaseURLs != nil {
		if v := c.BaseURLs[ep.host]; v != "" {
			base = v
		}
	}
	base = strings.TrimRight(base, "/")

	client := c.HTTPClient
	timeout := defaultTimeout
	if client == nil {
		client = &http.Client{Timeout: timeout}
	} else if client.Timeout > 0 {
		timeout = client.Timeout
	}
	maxBody := c.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+ep.path, nil)
	if err != nil {
		return nil, &Error{Kind: KindMalformed, Endpoint: ep.key, Err: err}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		kind := KindUnreachable
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(reqCtx.Err(), context.DeadlineExceeded) ||
			(errors.As(err, &ne) && ne.Timeout()) {
			kind = KindTimeout
		}
		return nil, &Error{Kind: kind, Endpoint: ep.key, Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBody)+1))
	if err != nil {
		return nil, &Error{Kind: KindUnreachable, Endpoint: ep.key, Err: err}
	}
	if len(body) > maxBody {
		return nil, &Error{Kind: KindTooLarge, Endpoint: ep.key, Err: errors.New("body exceeds cap")}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Kind: KindBadStatus, Endpoint: ep.key, StatusCode: resp.StatusCode, Err: errors.New(resp.Status)}
	}
	return body, nil
}
