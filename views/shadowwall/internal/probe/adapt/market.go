package adapt

import (
	"strings"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/marketmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromMarket maps one marketmon sample into domain "market": short symbols,
// the change over 24 h where the reference is known, and the read's age at the
// sample stamp.
func FromMarket(s marketmon.Snapshot) state.Market {
	out := state.Market{Quotes: make([]state.MarketQuote, 0, len(s.Quotes))}
	for _, q := range s.Quotes {
		mq := state.MarketQuote{Symbol: strings.TrimSuffix(q.Symbol, "USDT"), Price: q.Price}
		if q.Ref24h > 0 && q.Price > 0 {
			mq.Change24h = (q.Price/q.Ref24h - 1) * 100
			mq.ChangeKnown = true
		}
		out.Quotes = append(out.Quotes, mq)
	}
	r := s.Read
	if !r.Known {
		return out
	}
	out.Read = state.MarketRead{
		Known: true, Dir: r.Dir, P: r.P, PKnown: r.PKnown, HorizonH: r.HorizonH,
		Targets: append([]float64(nil), r.Targets...), Relation: r.Relation,
	}
	if !r.At.IsZero() {
		out.Read.AgeS = ageSeconds(s.At, r.At)
	}
	for _, t := range r.Tiers {
		out.Read.Tiers = append(out.Read.Tiers, state.MarketTier{Label: t.Label, Dir: t.Dir, Higher: t.Higher})
	}
	return out
}
