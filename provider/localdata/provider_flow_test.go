package localdata

import (
	"math"
	"testing"
	"time"

	"nofx/store"
)

func TestGetCoinFlowAssemblesSections(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	f := func(v float64) *float64 { return &v }
	repo := &fakeRepo{}
	// Binance: 13 buckets of computed flow (net +100 each, CVD rising),
	// official stats on the newest bucket, bucket estimate on it too.
	for i := 0; i < 13; i++ {
		ts := now.Add(time.Duration(i-12) * 5 * time.Minute)
		row := store.FlowStatsSnapshot{
			Exchange: "binance", Symbol: "BTCUSDT", Ts: ts.Unix(),
			NetFlowQuote: f(100), CVDQuote: f(float64(i+1) * 100),
		}
		if i == 12 {
			row.GlobalLSAccount = f(1.25)
			row.TopLSPosition = f(1.05)
			row.OpenInterest = f(50000)
			row.BucketQuoteVolume = f(1_000_000)
			row.BucketNetSmall = f(10_000)
			row.BucketNetMid = f(-20_000)
			row.BucketNetLarge = f(110_000)
			complete := true
			row.BucketComplete = &complete
			row.BucketSource = "aggtrade_ws"
		}
		repo.flow = append(repo.flow, row)
	}
	repo.flow = append(repo.flow, store.FlowStatsSnapshot{
		Exchange: "okx", Symbol: "BTCUSDT", Ts: now.Unix(),
		GlobalLSAccount: f(1.40), TakerLSRatio: f(1.5),
	})

	p := NewProvider(repo)
	flow, err := p.GetCoinFlow("BTC")
	if err != nil {
		t.Fatalf("GetCoinFlow: %v", err)
	}
	if len(flow.Official) != 2 {
		t.Fatalf("official sections = %d, want binance + okx", len(flow.Official))
	}
	for _, o := range flow.Official {
		if o.Provenance != ProvenanceOfficial {
			t.Fatalf("official provenance = %q", o.Provenance)
		}
	}
	if flow.OrderFlow == nil || flow.OrderFlow.Provenance != ProvenanceComputed {
		t.Fatalf("order flow missing or mislabeled: %+v", flow.OrderFlow)
	}
	// 1h window = newest 12 buckets x +100; 5m = newest bucket only.
	if flow.OrderFlow.NetFlowQuote["5m"] != 100 || flow.OrderFlow.NetFlowQuote["1h"] != 1200 {
		t.Fatalf("net flow windows wrong: %v", flow.OrderFlow.NetFlowQuote)
	}
	if flow.OrderFlow.CVDQuote == nil || *flow.OrderFlow.CVDQuote != 1300 {
		t.Fatalf("CVD = %v, want 1300", flow.OrderFlow.CVDQuote)
	}
	// Slope: CVD rose 100 per 5m over 1h span = 1200/hour.
	if flow.OrderFlow.CVDSlopePerHour == nil || *flow.OrderFlow.CVDSlopePerHour != 1200 {
		t.Fatalf("CVD slope = %v, want 1200", flow.OrderFlow.CVDSlopePerHour)
	}
	if flow.SizeBuckets == nil || flow.SizeBuckets.Provenance != ProvenanceEstimate {
		t.Fatalf("size buckets missing or mislabeled: %+v", flow.SizeBuckets)
	}
	if !flow.SizeBuckets.Complete || *flow.SizeBuckets.NetLarge != 110_000 {
		t.Fatalf("size buckets wrong: %+v", flow.SizeBuckets)
	}
}

func TestGetCoinFlowEmptyArchive(t *testing.T) {
	p := NewProvider(&fakeRepo{})
	flow, err := p.GetCoinFlow("BTCUSDT")
	if err != nil {
		t.Fatalf("GetCoinFlow: %v", err)
	}
	if flow == nil || flow.Symbol != "BTCUSDT" || len(flow.Official) != 0 || flow.OrderFlow != nil || flow.SizeBuckets != nil {
		t.Fatalf("empty archive must yield symbol-only flow: %+v", flow)
	}
	// No repository at all: same graceful shape, no error.
	p2 := NewProvider(nil)
	flow2, err := p2.GetCoinFlow("ETHUSDT")
	if err != nil || flow2 == nil || flow2.Symbol != "ETHUSDT" {
		t.Fatalf("nil repo flow = %+v, err = %v", flow2, err)
	}
}

func TestAssembleOrderFlow_CVDSlopeImmuneToAnchorReset(t *testing.T) {
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	f := func(v float64) *float64 { return &v }

	// Pre-gap run: CVD climbs to +50,000, followed by a 15-minute gap (> 300s),
	// followed by a 6-bucket (30m) contiguous run where DB CVDQuote resets to
	// 0.0 at the gap anchor and climbs +200/5m (+2400/h).
	rows := []store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "BTCUSDT", Ts: base.Unix(), NetFlowQuote: f(500), CVDQuote: f(49_500)},
		{Exchange: "binance", Symbol: "BTCUSDT", Ts: base.Add(5 * time.Minute).Unix(), NetFlowQuote: f(500), CVDQuote: f(50_000)},
	}
	postGapStart := base.Add(20 * time.Minute) // 15m gap after base+5m
	for i := 0; i < 6; i++ {
		rows = append(rows, store.FlowStatsSnapshot{
			Exchange:     "binance",
			Symbol:       "BTCUSDT",
			Ts:           postGapStart.Add(time.Duration(i) * 5 * time.Minute).Unix(),
			NetFlowQuote: f(200),
			CVDQuote:     f(float64(i) * 200), // starts at 0.0 anchor reset
		})
	}

	of := assembleOrderFlow(rows)
	if of == nil || of.CVDSlopePerHour == nil {
		t.Fatalf("expected non-nil CVDSlopePerHour for 6 contiguous post-gap buckets, got %+v", of)
	}
	// Pre-fix CVD difference (1000 - 49500) / span would be strongly negative.
	if math.Abs(*of.CVDSlopePerHour-2400.0) > 1e-9 {
		t.Fatalf("CVDSlopePerHour = %v, want 2400.0 (immune to CVDQuote 0.0 gap-anchor reset)", *of.CVDSlopePerHour)
	}

	// Fewer than 6 contiguous trailing buckets (< 30m) must leave CVDSlopePerHour nil.
	shortOF := assembleOrderFlow(rows[:7]) // 2 pre-gap + 5 post-gap
	if shortOF == nil {
		t.Fatal("expected non-nil OrderFlowData")
	}
	if shortOF.CVDSlopePerHour != nil {
		t.Fatalf("expected nil CVDSlopePerHour for 5 trailing contiguous buckets (<30m), got %v", *shortOF.CVDSlopePerHour)
	}
}
