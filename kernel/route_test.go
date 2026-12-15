package kernel

import (
	"fmt"
	"math"
	"nofx/provider/localdata"
	"strings"
	"testing"
	"time"
)

func TestExtractDualTableOI_K3ShardedAtHH0015NoLookahead(t *testing.T) {
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	evalTime := evalHour.Add(15 * time.Second) // 12:00:15 UTC (BucketShadowService trigger instant)
	snapAt := evalHour.Add(-30 * time.Second)  // 11:59:30 UTC (market_snapshots OI nil on rank #81..#220)

	curSnap := RouteSnapshotPoint{
		CapturedAt:     snapAt,
		LastPrice:      100.0,
		MarkPrice:      100.0,
		QuoteVolume24h: 25_000_000,
		FundingRate:    0.0001,
		FundingKnown:   true,
	}

	// 1. All 3 K=3 shards (11:50, 11:45, 11:40) + exact 25m boundary (11:35)
	//    must resolve BOTH contract OI and USD OI at 12:00:15 UTC, even when a
	//    poison lookahead bucket at 12:00:00 ([12:00, 12:05)) is present.
	shardOffsets := []struct {
		name      string
		bucketTs  time.Time
		oiBase    float64
		oiValUSD  float64
		hist4hTs  time.Time
		hist4hOI  float64
	}{
		{
			name:     "shard0_11h50",
			bucketTs: time.Date(2026, 12, 16, 11, 50, 0, 0, time.UTC),
			oiBase:   150_000,
			oiValUSD: 15_000_000,
			hist4hTs: time.Date(2026, 12, 16, 7, 50, 0, 0, time.UTC),
			hist4hOI: 140_000,
		},
		{
			name:     "shard1_11h45",
			bucketTs: time.Date(2026, 12, 16, 11, 45, 0, 0, time.UTC),
			oiBase:   160_000,
			oiValUSD: 16_000_000,
			hist4hTs: time.Date(2026, 12, 16, 7, 45, 0, 0, time.UTC),
			hist4hOI: 145_000,
		},
		{
			name:     "shard2_11h40",
			bucketTs: time.Date(2026, 12, 16, 11, 40, 0, 0, time.UTC),
			oiBase:   170_000,
			oiValUSD: 17_000_000,
			hist4hTs: time.Date(2026, 12, 16, 7, 40, 0, 0, time.UTC),
			hist4hOI: 150_000,
		},
		{
			name:     "exact_25m_boundary_11h35",
			bucketTs: time.Date(2026, 12, 16, 11, 35, 0, 0, time.UTC),
			oiBase:   180_000,
			oiValUSD: 18_000_000,
			hist4hTs: time.Date(2026, 12, 16, 7, 35, 0, 0, time.UTC),
			hist4hOI: 155_000,
		},
	}

	for _, tc := range shardOffsets {
		t.Run(tc.name, func(t *testing.T) {
			symIn := RouteSymbolInput{
				Symbol:         fmt.Sprintf("MIDCAP_%s_USDT", strings.ToUpper(tc.name)),
				SnapshotAt:     snapAt,
				LastPrice:      100.0,
				MarkPrice:      100.0,
				QuoteVolume24h: 25_000_000,
				FundingRate:    0.0001,
				FundingKnown:   true,
				FlowBuckets: []RouteFlowBucket{
					{
						Ts:           tc.hist4hTs.Unix(),
						OpenInterest: rf64p(tc.hist4hOI),
					},
					{
						Ts:                tc.bucketTs.Unix(),
						OpenInterest:      rf64p(tc.oiBase),
						OpenInterestValue: rf64p(tc.oiValUSD),
					},
					// Poison unclosed/future bucket [12:00, 12:05) -> MUST be rejected (b.Ts + 300 > evalHourUnix).
					{
						Ts:                evalHour.Unix(),
						OpenInterest:      rf64p(9e12),
						OpenInterestValue: rf64p(9e14),
					},
				},
			}

			gotBase, src, ok := ExtractDualTableContractOIAsOf(symIn, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness)
			if !ok || src != "flow_stats_snapshots.open_interest" || math.Abs(gotBase-tc.oiBase) > 1e-9 {
				t.Fatalf("current contract OI fallback failed for %s: ok=%v src=%q got=%.2f want=%.2f",
					tc.name, ok, src, gotBase, tc.oiBase)
			}

			gotHist, histSrc, okHist := ExtractDualTableContractOIAsOf(symIn, evalHour.Add(-4*time.Hour), evalTime, evalHour, RouteMaxHistSnapshotStaleness)
			if !okHist || histSrc != "flow_stats_snapshots.open_interest" || math.Abs(gotHist-tc.hist4hOI) > 1e-9 {
				t.Fatalf("t-4h contract OI fallback failed for %s: ok=%v src=%q got=%.2f want=%.2f",
					tc.name, okHist, histSrc, gotHist, tc.hist4hOI)
			}

			gotVal, okVal := ExtractDualTableOIValueUSD(symIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
			if !okVal || math.Abs(gotVal-tc.oiValUSD) > 1e-6 {
				t.Fatalf("USD OI fallback failed for %s: ok=%v got=%.2f want=%.2f",
					tc.name, okVal, gotVal, tc.oiValUSD)
			}
		})
	}

	// 2. Zero lookahead when ONLY [12:00, 12:05) (or >12:00) bucket exists -> strictly rejected.
	onlyLookahead := RouteSymbolInput{
		Symbol:     "LOOKAHEADUSDT",
		SnapshotAt: snapAt,
		LastPrice:  100.0,
		MarkPrice:  100.0,
		FlowBuckets: []RouteFlowBucket{
			{
				Ts:                evalHour.Unix(), // 12:00:00 -> b.Ts + 300 = 12:05 > 12:00
				OpenInterest:      rf64p(200_000),
				OpenInterestValue: rf64p(20_000_000),
			},
		},
	}
	if _, _, ok := ExtractDualTableContractOIAsOf(onlyLookahead, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness); ok {
		t.Fatalf("ZERO-LOOKAHEAD VIOLATION: [12:00, 12:05) flow bucket accepted by ExtractDualTableContractOIAsOf")
	}
	if _, ok := ExtractDualTableOIValueUSD(onlyLookahead, curSnap, evalHour, RouteMaxSnapshotStaleness); ok {
		t.Fatalf("ZERO-LOOKAHEAD VIOLATION: [12:00, 12:05) flow bucket accepted by ExtractDualTableOIValueUSD")
	}

	// 3. Flow OI row older than 25m (11:30:00 = 30m before 12:00:00) -> rejected as stale.
	staleFlow := RouteSymbolInput{
		Symbol:     "STALEFLOWUSDT",
		SnapshotAt: snapAt,
		LastPrice:  100.0,
		MarkPrice:  100.0,
		FlowBuckets: []RouteFlowBucket{
			{
				Ts:                time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC).Unix(),
				OpenInterest:      rf64p(200_000),
				OpenInterestValue: rf64p(20_000_000),
			},
		},
	}
	if _, _, ok := ExtractDualTableContractOIAsOf(staleFlow, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness); ok {
		t.Fatalf("expected 30m-old flow OI row (11:30 at 12:00) to exceed 25m fallback cap in ExtractDualTableContractOIAsOf")
	}
	if _, ok := ExtractDualTableOIValueUSD(staleFlow, curSnap, evalHour, RouteMaxSnapshotStaleness); ok {
		t.Fatalf("expected 30m-old flow OI row (11:30 at 12:00) to exceed 25m fallback cap in ExtractDualTableOIValueUSD")
	}

	// 4. market_snapshots staleness remains unchanged at 10m current / 15m historical.
	staleSnapOnly := RouteSymbolInput{
		Symbol:           "STALESNAPUSDT",
		SnapshotAt:       evalTime.Add(-12 * time.Minute), // 12m > 10m RouteMaxSnapshotStaleness
		LastPrice:        100.0,
		OpenInterestBase: rf64p(200_000),
		HistorySnapshots: []RouteSnapshotPoint{
			{
				CapturedAt:       evalHour.Add(-4*time.Hour - 18*time.Minute), // 18m > 15m RouteMaxHistSnapshotStaleness
				LastPrice:        100.0,
				OpenInterestBase: rf64p(190_000),
			},
		},
	}
	if _, _, ok := ExtractDualTableContractOIAsOf(staleSnapOnly, evalTime, evalTime, evalHour, RouteMaxSnapshotStaleness); ok {
		t.Fatalf("market_snapshots current staleness must remain 10m, but 12m-old snapshot was accepted")
	}
	if _, _, ok := ExtractDualTableContractOIAsOf(staleSnapOnly, evalHour.Add(-4*time.Hour), evalTime, evalHour, RouteMaxHistSnapshotStaleness); ok {
		t.Fatalf("market_snapshots historical staleness must remain 15m, but 18m-old snapshot was accepted")
	}
}

func TestCheckPostRestartCycleSyncBarrier_WaitsForTopOfHourFlowFlushUpToHH0215(t *testing.T) {
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	snapAt := evalHour.Add(-30 * time.Second) // 11:59:30 >= 11:54:00

	// 1. At 12:00:15, localdata's last completed flow cycle was at 11:58:20 (closed bucket end = 11:55 < 12:00) -> defer!
	restore := localdata.SetGlobalLastTelemetryForTest(localdata.FlowTelemetrySummary{
		TotalCycles: 5,
		Latest: localdata.FlowCycleTelemetry{
			Timestamp:   time.Date(2026, 12, 16, 11, 58, 20, 0, time.UTC),
			BinanceRows: 180,
			WarmPending: 0,
		},
	})
	defer restore()

	ready, reason := CheckPostRestartCycleSyncBarrier(evalHour.Add(15*time.Second), evalHour, snapAt, true)
	if ready || !strings.Contains(reason, "waiting for [XX:55, HH:00) 5m flow flush") {
		t.Fatalf("expected deferral at 12:00:15 before top-of-hour flow flush, got ready=%v reason=%q", ready, reason)
	}

	// 2. Still defers at 12:02:14 (1s before HH:02:15 ceiling).
	ready, reason = CheckPostRestartCycleSyncBarrier(evalHour.Add(2*time.Minute+14*time.Second), evalHour, snapAt, true)
	if ready || !strings.Contains(reason, "waiting for [XX:55, HH:00) 5m flow flush") {
		t.Fatalf("expected deferral at 12:02:14, got ready=%v reason=%q", ready, reason)
	}

	// 3. At exact HH:02:15 ceiling, proceeds even if top-of-hour flow flush has not finished yet.
	ready, reason = CheckPostRestartCycleSyncBarrier(evalHour.Add(2*time.Minute+15*time.Second), evalHour, snapAt, true)
	if !ready || reason != "" {
		t.Fatalf("expected barrier to release at 12:02:15 ceiling, got ready=%v reason=%q", ready, reason)
	}

	// 4. Once localdata finishes its top-of-hour kline flush at 12:01:10, barrier releases immediately inside [HH:00, HH:02:15).
	restoreFlushed := localdata.SetGlobalLastTelemetryForTest(localdata.FlowTelemetrySummary{
		TotalCycles: 6,
		Latest: localdata.FlowCycleTelemetry{
			Timestamp:   time.Date(2026, 12, 16, 12, 1, 10, 0, time.UTC),
			BinanceRows: 180,
			WarmPending: 0,
		},
	})
	defer restoreFlushed()

	ready, reason = CheckPostRestartCycleSyncBarrier(evalHour.Add(1*time.Minute+30*time.Second), evalHour, snapAt, true)
	if !ready || reason != "" {
		t.Fatalf("expected barrier to pass at 12:01:30 after 12:01:10 flow flush, got ready=%v reason=%q", ready, reason)
	}
}
