package costmap

import (
	"math"
	"testing"
	"time"

	"nofx/store"
)

// StoreSources against a real (temp-file) store: seed P6 snapshot rows
// and verify the mark/OI reads the production compute path relies on.
// The Klines method is not exercised here — it is a thin pass-through
// to market.GetKlinesRange and sandbox egress to Binance is geo-blocked.
func TestStoreSourcesMarkOIAndHistory(t *testing.T) {
	st, err := store.New(t.TempDir() + "/costmap-sources.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	md := st.MarketData()

	now := time.Now().UTC()
	oi1, oi2 := 4.9e8, 5.0e8
	rows := []store.MarketSnapshot{
		{CapturedAt: now.Add(-50 * time.Minute), Symbol: "BTCUSDT", LastPrice: 99, MarkPrice: 99.5, OpenInterestVal: &oi1},
		{CapturedAt: now.Add(-10 * time.Minute), Symbol: "BTCUSDT", LastPrice: 100, MarkPrice: 100, OpenInterestVal: &oi2},
		{CapturedAt: now.Add(-10 * time.Minute), Symbol: "ETHUSDT", LastPrice: 3000, MarkPrice: 3000},
	}
	if err := md.SaveSnapshots(rows); err != nil {
		t.Fatal(err)
	}

	src := NewStoreSources(md)
	mark, oi, ok := src.MarkOI("BTCUSDT")
	if !ok || mark != 100 || oi != oi2 {
		t.Fatalf("MarkOI = %.2f / %.0f / %v, want 100 / %.0f / true", mark, oi, ok, oi2)
	}
	if _, _, ok := src.MarkOI("DOGEUSDT"); ok {
		t.Fatal("MarkOI must report no coverage for an unsnapshotted symbol")
	}

	hist := src.OIHistory("BTCUSDT", now.Add(-2*time.Hour), now)
	if len(hist) == 0 {
		t.Fatal("OIHistory must return hourly points for covered snapshots")
	}
	last := hist[len(hist)-1]
	if math.Abs(last.OIEnd-oi2) > 1 {
		t.Fatalf("OIHistory last point end = %.0f, want ≈%.0f", last.OIEnd, oi2)
	}
}
