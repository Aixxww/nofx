package localdata

import (
	"nofx/store"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadRouteUniverseDataZeroLookaheadRealSQLite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "route_universe.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	md := st.MarketData()
	evalHour := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(15 * time.Second)

	oiBase6h := 100_000.0
	oiBaseNow := 105_000.0
	oiValNow := 10_500_000.0
	oiBasePoison := 999_999_999.0

	// Seed historical (t-6h), current (t-1m), and FUTURE POISON (t+5m) snapshot batches.
	batches := [][]store.MarketSnapshot{
		{
			{
				CapturedAt:   evalHour.Add(-6 * time.Hour),
				Symbol:       "SOLUSDT",
				LastPrice:    98.0,
				QuoteVolume:  50_000_000,
				OpenInterest: &oiBase6h,
			},
		},
		{
			{
				CapturedAt:      evalHour.Add(-1 * time.Minute),
				Symbol:          "SOLUSDT",
				LastPrice:       100.0,
				MarkPrice:       100.02,
				HighPrice:       102.0,
				LowPrice:        97.5,
				QuoteVolume:     55_000_000,
				FundingRate:     0.0001,
				OpenInterest:    &oiBaseNow,
				OpenInterestVal: &oiValNow,
			},
		},
		{
			{
				CapturedAt:   evalHour.Add(5 * time.Minute), // FUTURE POISON BATCH
				Symbol:       "SOLUSDT",
				LastPrice:    9999.0,
				QuoteVolume:  500_000_000,
				OpenInterest: &oiBasePoison,
			},
		},
	}
	for _, b := range batches {
		if err := md.SaveSnapshots(b); err != nil {
			t.Fatalf("save snapshot batch: %v", err)
		}
	}

	nf := 15_000.0
	nfPoison := -999_999_999.0
	if err := md.SaveFlowStats([]store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "SOLUSDT", Ts: evalHour.Add(-5 * time.Minute).Unix(), NetFlowQuote: &nf},
		{Exchange: "binance", Symbol: "SOLUSDT", Ts: evalHour.Add(5 * time.Minute).Unix(), NetFlowQuote: &nfPoison},
	}, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("save flow stats: %v", err)
	}

	prov := NewProvider(md)
	uData, err := prov.LoadRouteUniverseData(evalTime, 10_000_000, 10*time.Minute, RouteLookbackWindow)
	if err != nil {
		t.Fatalf("LoadRouteUniverseData: %v", err)
	}
	if len(uData.Snapshots) != 1 || uData.Snapshots[0].LastPrice != 100.0 {
		t.Fatalf("expected causal t-1m snapshot (price=100.0, no future leak), got %+v", uData.Snapshots)
	}
	hist := uData.HistoryBySymbol["SOLUSDT"]
	if len(hist) != 2 {
		t.Fatalf("expected 2 causal history snapshots (t-6h and t-1m, excluding t+5m poison), got %d: %+v", len(hist), hist)
	}
	for _, h := range hist {
		if h.CapturedAt.After(evalTime) {
			t.Fatalf("future snapshot leaked into HistoryBySymbol: %+v", h)
		}
	}
	flows := uData.FlowBySymbol["SOLUSDT"]
	if len(flows) != 1 || flows[0].Ts != evalHour.Add(-5*time.Minute).Unix() {
		t.Fatalf("expected only <= evalHour flow rows, got %+v", flows)
	}

	// Also verify querying BEFORE any snapshot exists returns empty (never future fallback!).
	earlyData, err := prov.LoadRouteUniverseData(evalHour.Add(-10*time.Hour), 10_000_000, 10*time.Minute, RouteLookbackWindow)
	if err != nil {
		t.Fatalf("LoadRouteUniverseData early: %v", err)
	}
	if len(earlyData.Snapshots) != 0 {
		t.Fatalf("expected 0 snapshots when all DB rows are in the future, got %+v", earlyData.Snapshots)
	}
}
