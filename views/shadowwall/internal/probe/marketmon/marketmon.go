// Package marketmon reads what Desk knows about the market for the wall's
// Desk pane: the live price of each symbol with its change over 24 h, and
// Desk's latest read (its call and the frame it read from). Both come from
// Desk's own terminal API through the desk on host-c (http://127.0.0.1:8000, which
// forwards to Desk 3 on host-a). Read-only: bounded GETs, never POST.
package marketmon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the desk on host-c; it forwards /api/t/ to Desk's terminal.
const DefaultBaseURL = "http://127.0.0.1:8000"

// DefaultSymbols are the perps the wall shows, in display order. BTC only: the
// operator, 2026-11-24, "get rid of the Zika price on the shadow wall so that the
// rest of the stuff is bigger".
var DefaultSymbols = []string{"BTCUSDT"}

// ReadSymbol is the symbol Desk reads; its read is BTC's.
const ReadSymbol = "BTCUSDT"

// Error is a typed marketmon failure: no price could be read at all.
type Error struct {
	Op  string
	Err error
}

func (e *Error) Error() string { return "marketmon: " + e.Op + ": " + e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// Quote is one symbol's last price and the open 24 h ago (0 when unknown).
type Quote struct {
	Symbol string
	Price  float64
	Ref24h float64
}

// Tier is one timeframe of the read's frame.
type Tier struct {
	Label  string
	Dir    string
	Higher bool
}

// Read is Desk's latest read as its terminal serves it.
type Read struct {
	Known    bool
	At       time.Time
	Dir      string
	P        float64
	PKnown   bool
	HorizonH float64
	Targets  []float64
	Tiers    []Tier
	Relation string
}

// Snapshot is one sample.
type Snapshot struct {
	At     time.Time
	Quotes []Quote
	Read   Read
}

// Collector samples the prices and the read. Zero value is not usable; call New.
type Collector struct {
	BaseURL  string
	Symbols  []string
	Client   *http.Client
	Timeout  time.Duration // bounds one Fetch; default 4 s
	RefEvery time.Duration // how often the 24 h reference is re-read; default 5 min
	Now      func() time.Time

	mu      sync.Mutex
	ref     map[string]float64
	refRead time.Time
}

// New returns a live collector.
func New() *Collector {
	return &Collector{
		BaseURL:  DefaultBaseURL,
		Symbols:  DefaultSymbols,
		Timeout:  4 * time.Second,
		RefEvery: 5 * time.Minute,
		Now:      time.Now,
	}
}

type bar struct {
	T int64   `json:"t"`
	O float64 `json:"o"`
	C float64 `json:"c"`
}

type barsDoc struct {
	Bars []bar `json:"bars"`
}

type tierDoc struct {
	L      string `json:"l"`
	D      string `json:"d"`
	Higher bool   `json:"higher"`
}

type cardDoc struct {
	T        int64             `json:"t"`
	Dir      *string           `json:"dir"`
	P        *float64          `json:"p"`
	HorizonH *float64          `json:"horizon_h"`
	Target   *float64          `json:"target"`
	Targets  []json.RawMessage `json:"targets"`
	Frame    *struct {
		Tiers    []tierDoc `json:"tiers"`
		Relation string    `json:"relation"`
	} `json:"frame"`
}

type readDoc struct {
	AsOfMS int64    `json:"asof_ms"`
	Card   *cardDoc `json:"card"`
}

// Fetch reads every symbol's last price, the 24 h references when they are due,
// and the read. It fails only when no price at all could be read; a missing read
// is recorded as Read.Known false. It never panics.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	symbols := c.Symbols
	if len(symbols) == 0 {
		symbols = DefaultSymbols
	}
	c.refresh(ctx, client, base, symbols, now)

	snap := &Snapshot{At: now}
	var firstErr error
	for _, sym := range symbols {
		var doc barsDoc
		err := getJSON(ctx, client, base+"/api/t/bars?"+query(sym, "1m", 1), &doc)
		if err == nil && len(doc.Bars) == 0 {
			err = errors.New("no bars")
		}
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", sym, err)
			}
			continue
		}
		c.mu.Lock()
		ref := c.ref[sym]
		c.mu.Unlock()
		snap.Quotes = append(snap.Quotes, Quote{Symbol: sym, Price: doc.Bars[len(doc.Bars)-1].C, Ref24h: ref})
	}
	if len(snap.Quotes) == 0 {
		if firstErr == nil {
			firstErr = errors.New("no symbols")
		}
		return nil, &Error{Op: "prices", Err: firstErr}
	}
	snap.Read = c.read(ctx, client, base)
	return snap, nil
}

// refresh re-reads the open 24 h ago for each symbol, at most every RefEvery.
func (c *Collector) refresh(ctx context.Context, client *http.Client, base string, symbols []string, now time.Time) {
	every := c.RefEvery
	if every <= 0 {
		every = 5 * time.Minute
	}
	c.mu.Lock()
	due := c.ref == nil || now.Sub(c.refRead) >= every
	c.mu.Unlock()
	if !due {
		return
	}
	got := map[string]float64{}
	for _, sym := range symbols {
		var doc barsDoc
		if err := getJSON(ctx, client, base+"/api/t/bars?"+query(sym, "1h", 25), &doc); err != nil ||
			len(doc.Bars) < 2 {
			continue
		}
		got[sym] = doc.Bars[0].O // the oldest of 25 hourly bars opened ~24 h ago
	}
	c.mu.Lock()
	if c.ref == nil {
		c.ref = map[string]float64{}
	}
	for k, v := range got {
		c.ref[k] = v
	}
	if len(got) > 0 {
		c.refRead = now
	}
	c.mu.Unlock()
}

func (c *Collector) read(ctx context.Context, client *http.Client, base string) Read {
	var doc readDoc
	if err := getJSON(ctx, client, base+"/api/t/read?symbol="+ReadSymbol, &doc); err != nil ||
		doc.Card == nil {
		return Read{}
	}
	return fromCard(*doc.Card, doc.AsOfMS)
}

// fromCard maps the terminal's read card. Targets: the card's own list when it
// has one (numbers, or objects with a "price"), else its single target.
func fromCard(card cardDoc, asOfMS int64) Read {
	at := card.T
	if at == 0 {
		at = asOfMS
	}
	r := Read{Known: true}
	if at > 0 {
		r.At = time.UnixMilli(at)
	}
	if card.Dir != nil && (*card.Dir == "up" || *card.Dir == "down") {
		r.Dir = *card.Dir
	}
	if card.P != nil && *card.P >= 0 && *card.P <= 1 {
		r.P, r.PKnown = *card.P, true
	}
	if card.HorizonH != nil && *card.HorizonH > 0 {
		r.HorizonH = *card.HorizonH
	}
	for _, raw := range card.Targets {
		var v float64
		if json.Unmarshal(raw, &v) == nil && v > 0 {
			r.Targets = append(r.Targets, v)
			continue
		}
		var o struct {
			Price float64 `json:"price"`
		}
		if json.Unmarshal(raw, &o) == nil && o.Price > 0 {
			r.Targets = append(r.Targets, o.Price)
		}
	}
	if len(r.Targets) == 0 && card.Target != nil && *card.Target > 0 {
		r.Targets = []float64{*card.Target}
	}
	if card.Frame != nil {
		for _, t := range card.Frame.Tiers {
			d := t.D
			if d != "up" && d != "down" {
				d = ""
			}
			r.Tiers = append(r.Tiers, Tier{Label: t.L, Dir: d, Higher: t.Higher})
		}
		r.Relation = card.Frame.Relation
	}
	return r
}

func query(sym, tf string, limit int) string {
	v := url.Values{}
	v.Set("symbol", sym)
	v.Set("tf", tf)
	v.Set("limit", fmt.Sprint(limit))
	return v.Encode()
}

func getJSON(ctx context.Context, client *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
