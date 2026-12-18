package marketmon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fakeDesk(t *testing.T, readJSON string) (*httptest.Server, *int) {
	t.Helper()
	refs := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/t/bars", func(w http.ResponseWriter, r *http.Request) {
		sym, tf := r.URL.Query().Get("symbol"), r.URL.Query().Get("tf")
		if r.Method != http.MethodGet {
			t.Errorf("method %s, want GET", r.Method)
		}
		switch {
		case sym == "DOWNUSDT":
			http.Error(w, "nope", http.StatusServiceUnavailable)
		case tf == "1h":
			refs++
			w.Write([]byte(`{"bars":[{"t":1,"o":59000,"c":59100,"cells":[[1,2,3]]},{"t":2,"o":59100,"c":59700}]}`))
		case sym == "ZECUSDT":
			w.Write([]byte(`{"bars":[{"t":3,"o":700,"c":718.6}]}`))
		default:
			w.Write([]byte(`{"bars":[{"t":3,"o":59700,"c":59711.2}]}`))
		}
	})
	mux.HandleFunc("/api/t/read", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(readJSON))
	})
	return httptest.NewServer(mux), &refs
}

const card = `{"asof_ms":1700000000000,"card":{"t":1700000000000,"dir":"down","p":0.55,
"horizon_h":6,"target":58900,"frame":{"relation":"mixed","tiers":[{"l":"W","d":"down","higher":true},
{"l":"4h","d":"flat","higher":false}]}}}`

func TestFetchReadsPricesReferencesAndTheRead(t *testing.T) {
	srv, refs := fakeDesk(t, card)
	defer srv.Close()
	now := time.UnixMilli(1700000600000)
	c := New()
	c.BaseURL, c.Now = srv.URL, func() time.Time { return now }
	c.Symbols = []string{"BTCUSDT", "ZECUSDT"}
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Quotes) != 2 || snap.Quotes[0].Price != 59711.2 || snap.Quotes[1].Price != 718.6 {
		t.Fatalf("quotes %+v", snap.Quotes)
	}
	if snap.Quotes[0].Ref24h != 59000 {
		t.Fatalf("24 h reference %v, want the oldest hourly open", snap.Quotes[0].Ref24h)
	}
	r := snap.Read
	if !r.Known || r.Dir != "down" || !r.PKnown || r.P != 0.55 || r.HorizonH != 6 {
		t.Fatalf("read %+v", r)
	}
	if len(r.Targets) != 1 || r.Targets[0] != 58900 || r.Relation != "mixed" {
		t.Fatalf("targets/relation %+v", r)
	}
	if len(r.Tiers) != 2 || r.Tiers[0] != (Tier{"W", "down", true}) || r.Tiers[1].Dir != "" {
		t.Fatalf("tiers %+v", r.Tiers)
	}
	if _, err := c.Fetch(context.Background()); err != nil || *refs != 2 {
		t.Fatalf("the reference is re-read only when due: %d reads, err %v", *refs, err)
	}
}

func TestATargetListWinsAndNoCallIsNoDirection(t *testing.T) {
	srv, _ := fakeDesk(t, `{"card":{"t":1,"dir":null,"targets":[58900,{"price":57800},"x"]}}`)
	defer srv.Close()
	c := New()
	c.BaseURL = srv.URL
	snap, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Read.Dir != "" || len(snap.Read.Targets) != 2 || snap.Read.Targets[1] != 57800 {
		t.Fatalf("read %+v", snap.Read)
	}
}

func TestNoPriceIsAnErrorAndNoReadIsNot(t *testing.T) {
	srv, _ := fakeDesk(t, `not json`)
	defer srv.Close()
	c := New()
	c.BaseURL, c.Symbols = srv.URL, []string{"DOWNUSDT"}
	if _, err := c.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "prices") {
		t.Fatalf("err %v", err)
	}
	c.Symbols = []string{"BTCUSDT"}
	snap, err := c.Fetch(context.Background())
	if err != nil || snap.Read.Known {
		t.Fatalf("a bad read must not fail the fetch: %+v %v", snap, err)
	}
}

func TestTheWallShowsBTCOnly(t *testing.T) {
	if len(DefaultSymbols) != 1 || DefaultSymbols[0] != "BTCUSDT" {
		t.Fatalf("default symbols %v", DefaultSymbols)
	}
}
