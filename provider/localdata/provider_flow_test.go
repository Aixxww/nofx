package localdata

import (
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
