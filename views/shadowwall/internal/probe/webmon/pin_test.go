package webmon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Tests for the pinned-HTTPS routing the old wall used for /cms/public/
// (core/utils/pinned_https.py semantics: dial the peer IP, keep the canonical
// hostname for Host/SNI/certs, refuse cross-origin redirects).

func TestPinnedDialAddr(t *testing.T) {
	peers := map[string]string{HostCMSA: "192.0.2.1"}
	cases := []struct {
		addr, want string
	}{
		{"cms-a.example:443", "192.0.2.1:443"},       // pinned host, https port
		{"cms-a.example:8443", "cms-a.example:8443"}, // non-443 stays untouched
		{"cms-a.example:80", "cms-a.example:80"},
		{"cms-b.example:443", "cms-b.example:443"}, // host not in peers
		{"127.0.0.1:443", "127.0.0.1:443"},
		{"garbage", "garbage"}, // unparseable stays untouched
	}
	for _, tc := range cases {
		if got := pinnedDialAddr(tc.addr, peers); got != tc.want {
			t.Errorf("pinnedDialAddr(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func TestSameOriginRedirectRefused(t *testing.T) {
	// Cross-origin redirect: the client must refuse (old _SameOriginRedirect),
	// so the endpoint degrades to a typed fetch error instead of following.
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"summary": {"pageviews": {"24h": 999999}}}`))
	}))
	t.Cleanup(evil.Close)

	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/cms/public/analytics/summary?siteKey=all", http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)

	f := newFixture(t)
	f.c.BaseURLs[HostCMSC] = redirecting.URL
	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.Errors[KeySiteF] == nil {
		t.Fatalf("errors = %v, want site-f entry for refused redirect", snap.Errors)
	}
	if !snap.Sites[KeyAll].OK {
		t.Error("other sites lost alongside one refused redirect")
	}
}

func TestSameOriginRedirectFollowed(t *testing.T) {
	// Same-origin redirect is followed (the body lands in the snapshot).
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/cms/public/analytics/summary", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/real", http.StatusFound)
	})
	mux.HandleFunc("/real", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(synthSummarySiteF))
	})

	f := newFixture(t)
	f.c.BaseURLs[HostCMSC] = srv.URL
	snap, err := f.c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if e := snap.Errors[KeySiteF]; e != nil {
		t.Fatalf("site-f error = %v, want none", e)
	}
	if !snap.Sites[KeySiteF].OK {
		t.Errorf("site-f = %+v, want OK after same-origin redirect", snap.Sites[KeySiteF])
	}
}

func TestNewClientRouting(t *testing.T) {
	c := New()
	if c.HTTPClient == nil || c.HTTPClient.Transport == nil {
		t.Fatal("New(): pinned transport missing")
	}
	if c.HTTPClient.CheckRedirect == nil {
		t.Fatal("New(): same-origin redirect guard missing")
	}
	for _, host := range []string{HostCMSA, HostCMSB, HostCMSC} {
		if DefaultPinnedPeers[host] == "" {
			t.Errorf("DefaultPinnedPeers[%s] = empty", host)
		}
	}
}
