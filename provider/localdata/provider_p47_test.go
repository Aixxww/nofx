package localdata

import (
	"testing"
	"time"

	"nofx/store"
)

func TestLoadH1UniverseDataFiltersEligibilityAndBoundsWindow(t *testing.T) {
	evalHour := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(6*time.Minute + 10*time.Second) // HH:06:10 intra-hour offset
	snapAt := evalHour.Add(-3 * time.Minute)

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
			// Future intra-hour batch (> evalHour) -> must be excluded by causal SnapshotsAsOf(evalHour)
			{
				{
					CapturedAt:  evalHour.Add(4 * time.Minute),
					Symbol:      "SOLUSDT",
					LastPrice:   999.0,
					QuoteVolume: 45_000_000,
					FundingRate: 0.05,
				},
			},
		},
		flow: []store.FlowStatsSnapshot{
			// Outside 4h lookback -> excluded by FlowStatsWindowBatch
			{
				Exchange:        "binance",
				Symbol:          "SOLUSDT",
				Ts:              evalHour.Add(-5 * time.Hour).Unix(),
				GlobalLSAccount: fptr(0.9),
				TopLSPosition:   fptr(1.4),
				NetFlowQuote:    fptr(999_999),
			},
			// Exact #1/48 boundary (evalHour - 4h) -> included
			{
				Exchange:     "binance",
				Symbol:       "SOLUSDT",
				Ts:           evalHour.Add(-4 * time.Hour).Unix(),
				NetFlowQuote: fptr(50_000),
			},
			// Inside [H-4h, H) -> included
			{
				Exchange:        "binance",
				Symbol:          "SOLUSDT",
				Ts:              evalHour.Add(-10 * time.Minute).Unix(),
				GlobalLSAccount: fptr(0.95),
				TopLSPosition:   fptr(1.32),
				NetFlowQuote:    fptr(125_000),
			},
			// Unclosed [HH:00, HH:05) top-of-hour bucket -> excluded even at HH:06:10
			{
				Exchange:        "binance",
				Symbol:          "SOLUSDT",
				Ts:              evalHour.Unix(),
				GlobalLSAccount: fptr(3.0),
				TopLSPosition:   fptr(0.2),
				NetFlowQuote:    fptr(-999_999),
			},
			// OKX row -> ignored (H1 strictly reads Binance flow_stats_snapshots)
			{
				Exchange:        "okx",
				Symbol:          "SOLUSDT",
				Ts:              evalHour.Add(-5 * time.Minute).Unix(),
				GlobalLSAccount: fptr(2.0),
				TopLSPosition:   fptr(0.5),
			},
			// Low-volume coin flow -> skipped before batch query
			{
				Exchange:     "binance",
				Symbol:       "TINYUSDT",
				Ts:           evalHour.Add(-5 * time.Minute).Unix(),
				NetFlowQuote: fptr(50_000),
			},
		},
	}

	p := NewProvider(repo)
	uData, err := p.LoadH1UniverseData(evalTime, 10_000_000, 10*time.Minute)
	if err != nil {
		t.Fatalf("LoadH1UniverseData error: %v", err)
	}
	if len(uData.Snapshots) != 2 || uData.Snapshots[0].LastPrice != 150.0 {
		t.Fatalf("Snapshots = %+v, want 2 causal pre-hour rows (price=150.0)", uData.Snapshots)
	}
	solFlow := uData.FlowBySymbol["SOLUSDT"]
	if len(solFlow) != 2 {
		t.Fatalf("SOLUSDT flow count = %d, want 2 ([H-4h, H-5m] only)", len(solFlow))
	}
	if solFlow[0].Ts != evalHour.Add(-4*time.Hour).Unix() || solFlow[1].Ts != evalHour.Add(-10*time.Minute).Unix() {
		t.Fatalf("unexpected SOLUSDT flow timestamps: %+v", solFlow)
	}
	if _, ok := uData.FlowBySymbol["TINYUSDT"]; ok {
		t.Fatal("expected TINYUSDT (<$10M qv) excluded from flow batch load")
	}
}

func TestLoadH1UniverseDataSkipsStaleSnapshotBatch(t *testing.T) {
	evalTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	staleAt := evalTime.Add(-15 * time.Minute) // > 10m staleness limit
	futureAt := evalTime.Add(5 * time.Minute)  // future batch must never leak via SnapshotsNear fallback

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
			{
				{
					CapturedAt:  futureAt,
					Symbol:      "SOLUSDT",
					LastPrice:   999.0,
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
	if len(uData.Snapshots) != 0 {
		t.Fatalf("expected SnapshotsAsOf(evalHour, 10m) to reject stale/future batches, got %+v", uData.Snapshots)
	}
	if len(uData.FlowBySymbol) != 0 {
		t.Fatalf("expected zero flow queries when all snapshots are stale, got %d", len(uData.FlowBySymbol))
	}
}
