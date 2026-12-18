package adapt

import (
	"math"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/marketmon"
)

func TestFromMarketShortSymbolsChangeAndReadAge(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	m := FromMarket(marketmon.Snapshot{
		At: at,
		Quotes: []marketmon.Quote{
			{Symbol: "BTCUSDT", Price: 60000, Ref24h: 59000}, {Symbol: "ZECUSDT", Price: 718.6},
		},
		Read: marketmon.Read{Known: true, At: at.Add(-10 * time.Minute), Dir: "up",
			Targets: []float64{61000}, Tiers: []marketmon.Tier{{Label: "D", Dir: "up", Higher: true}}},
	})
	if m.Quotes[0].Symbol != "BTC" || !m.Quotes[0].ChangeKnown ||
		math.Abs(m.Quotes[0].Change24h-1.6949) > 0.001 {
		t.Fatalf("btc %+v", m.Quotes[0])
	}
	if m.Quotes[1].Symbol != "ZEC" || m.Quotes[1].ChangeKnown {
		t.Fatalf("zec without a reference %+v", m.Quotes[1])
	}
	if !m.Read.Known || m.Read.AgeS != 600 || m.Read.Dir != "up" || len(m.Read.Tiers) != 1 {
		t.Fatalf("read %+v", m.Read)
	}
	if empty := FromMarket(marketmon.Snapshot{At: at}); empty.Read.Known {
		t.Fatal("no read is not a read")
	}
}
