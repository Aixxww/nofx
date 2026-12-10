package localdata

import (
	"testing"
	"time"

	"nofx/store"
)

func TestLoadH1UniverseDataFiltersEligibilityAndBoundsWindow(t *testing.T) {
	evalTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	snapAt := evalTime.Add(-3 * time.Minute)

	repo := &fakeRepo{
		batches: [][]store.MarketSnapshot{
			{
				{
					CapturedAt:  snapAt,
					Symbol:      "SOLUSDT",
					LastPrice:   150.0,
					QuoteVolume: 45_000_000,
					FundingRate: -0.0001,
				},
				{
					CapturedAt:  snapAt,
					Symbol:      "TINYUSDT",
					LastPrice:   1.0,
					QuoteVolume: 5_000_000, // below $10M universe floor
					FundingRate: -0.0001,
				},
			},
		},
		flow: []store.FlowStatsSnapshot{
			// Outside 4h lookback -> excluded by FlowStatsWindowBatch
			{
				Exchange:        "binance",
				Symbol:          "SOLUSDT",
				Ts:              evalTime.Add(-5 * time.Hour).Unix(),
				GlobalLSAccount: fptr(0.9),
				TopLSPosition:   fptr(1.4),
				NetFlowQuote:    fptr(999_999),
			},
			// Inside 4h lookback -> included
			{
				Exchange:        "binance",
				Symbol:          "SOLUSDT",
				Ts:              evalTime.Add(-10 * time.Minute).Unix(),
				GlobalLSAccount: fptr(0.95),
				TopLSPosition:   fptr(1.32),
				NetFlowQuote:    fptr(125_000),
			},
			// OKX row -> ignored (H1 strictly reads Binance flow_stats_snapshots)
			{
				Exchange:        "okx",
				Symbol:          "SOLUSDT",
				Ts:              evalTime.Add(-5 * time.Minute).Unix(),
				GlobalLSAccount: fptr(2.0),
				TopLSPosition:   fptr(0.5),
			},
			// Low-volume coin flow -> skipped before batch query
			{
				Exchange:     "binance",
				Symbol:       "TINYUSDT",
				Ts:           evalTime.Add(-5 * time.Minute).Unix(),
				NetFlowQuote: fptr(50_000),
			},
		},
	}

	p := NewProvider(repo)
	uData, err := p.LoadH1UniverseData(evalTime, 10_000_000, 10*time.Minute)
	if err != nil {
		t.Fatalf("LoadH1UniverseData error: %v", err)
	}
	if len(uData.Snapshots) != 2 {
		t.Fatalf("Snapshots len = %d, want 2", len(uData.Snapshots))
	}
	solFlow := uData.FlowBySymbol["SOLUSDT"]
	if len(solFlow) != 1 {
		t.Fatalf("SOLUSDT flow count = %d, want 1", len(solFlow))
	}
	if solFlow[0].Ts != evalTime.Add(-10*time.Minute).Unix() {
		t.Fatalf("unexpected SOLUSDT flow ts %d", solFlow[0].Ts)
	}
	if _, ok := uData.FlowBySymbol["TINYUSDT"]; ok {
		t.Fatal("expected TINYUSDT (<$10M qv) excluded from flow batch load")
	}
}

func TestLoadH1UniverseDataSkipsStaleSnapshotBatch(t *testing.T) {
	evalTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	staleAt := evalTime.Add(-15 * time.Minute) // > 10m staleness limit

	repo := &fakeRepo{
		batches: [][]store.MarketSnapshot{
			{
				{
					CapturedAt:  staleAt,
					Symbol:      "SOLUSDT",
					LastPrice:   150.0,
					QuoteVolume: 45_000_000,
				},
			},
		},
		flow: []store.FlowStatsSnapshot{
			{
				Exchange:     "binance",
				Symbol:       "SOLUSDT",
				Ts:           evalTime.Add(-5 * time.Minute).Unix(),
				NetFlowQuote: fptr(100_000),
			},
		},
	}

	p := NewProvider(repo)
	uData, err := p.LoadH1UniverseData(evalTime, 10_000_000, 10*time.Minute)
	if err != nil {
		t.Fatalf("LoadH1UniverseData error: %v", err)
	}
	if len(uData.Snapshots) != 1 {
		t.Fatalf("expected stale snapshot preserved for selector reason logging, got %d", len(uData.Snapshots))
	}
	if len(uData.FlowBySymbol) != 0 {
		t.Fatalf("expected zero flow queries when all snapshots are stale, got %d", len(uData.FlowBySymbol))
	}
}
