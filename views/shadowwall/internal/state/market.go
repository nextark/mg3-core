package state

// Market is domain "market": what Desk knows about the market, for the Desk
// pane — the live prices and Desk's current read — from Desk's own terminal
// API (the probe marketmon). The operator, 2026-11-24: "put the BTC and the
// Zeck price in the top", the information "more like what I see in the web UI
// top right corner", "readable from far away".
type Market struct {
	Quotes []MarketQuote `json:"quotes"`
	Read   MarketRead    `json:"read"`
}

// MarketQuote is one symbol's last price and its change over 24 h.
type MarketQuote struct {
	Symbol      string  `json:"symbol"` // short: "BTC"
	Price       float64 `json:"price"`
	Change24h   float64 `json:"change_24h"` // percent
	ChangeKnown bool    `json:"change_known"`
}

// MarketTier is one timeframe of the read's frame: its label and direction.
type MarketTier struct {
	Label  string `json:"label"`  // "W", "D", "4h", "1h", "15m"
	Dir    string `json:"dir"`    // "up", "down" or "" (flat or unknown)
	Higher bool   `json:"higher"` // part of the higher regime
}

// MarketRead is Desk's latest read: its call and the frame it read from.
type MarketRead struct {
	Known    bool         `json:"known"`
	AgeS     float64      `json:"age_s"`
	Dir      string       `json:"dir"` // "up", "down" or "" (no call)
	P        float64      `json:"p"`
	PKnown   bool         `json:"p_known"`
	HorizonH float64      `json:"horizon_h"` // 0 = not stated
	Targets  []float64    `json:"targets"`
	Tiers    []MarketTier `json:"tiers"`
	Relation string       `json:"relation"` // "with", "against", "mixed" or ""
}
