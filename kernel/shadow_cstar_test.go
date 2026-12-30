package kernel

import (
	"encoding/json"
	"fmt"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"strings"
	"testing"
	"time"
)

type mockShadowSignalReader struct {
	calls           int
	lastBuckets     []string
	lastMinEvalUnix int64
	signals         []store.BucketShadowSignal
	err             error
}

func (m *mockShadowSignalReader) ListFreshSignalsSince(buckets []string, minEvalHourUnix int64) ([]store.BucketShadowSignal, error) {
	m.calls++
	m.lastBuckets = append([]string(nil), buckets...)
	m.lastMinEvalUnix = minEvalHourUnix
	if m.err != nil {
		return nil, m.err
	}
	var out []store.BucketShadowSignal
	allowed := make(map[string]bool, len(buckets))
	for _, b := range buckets {
		allowed[strings.ToLower(strings.TrimSpace(b))] = true
	}
	for _, s := range m.signals {
		if allowed[strings.ToLower(strings.TrimSpace(s.BucketID))] && s.EvalHourUnix >= minEvalHourUnix {
			out = append(out, s)
		}
	}
	return out, nil
}

type stubLocaldataRepo struct {
	snapshots []store.MarketSnapshot
	pool      []store.AI500PoolEntry
	flow      map[string][]store.FlowStatsSnapshot
}

func (r *stubLocaldataRepo) LatestSnapshots() ([]store.MarketSnapshot, error) {
	return r.snapshots, nil
}

func (r *stubLocaldataRepo) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
	return r.snapshots, nil
}

func (r *stubLocaldataRepo) LatestPool() ([]store.AI500PoolEntry, error) {
	return r.pool, nil
}

func (r *stubLocaldataRepo) FlowStatsSince(exchange, symbol string, since time.Time) ([]store.FlowStatsSnapshot, error) {
	if exchange != "binance" || r.flow == nil {
		return nil, nil
	}
	var out []store.FlowStatsSnapshot
	for _, row := range r.flow[symbol] {
		if row.Ts >= since.Unix() {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *stubLocaldataRepo) FlowStatsWindowBatch(exchange string, symbols []string, since, until time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	out := make(map[string][]store.FlowStatsSnapshot)
	if exchange != "binance" || r.flow == nil {
		return out, nil
	}
	for _, sym := range symbols {
		for _, row := range r.flow[sym] {
			if row.Ts >= since.Unix() && row.Ts <= until.Unix() {
				out[sym] = append(out[sym], row)
			}
		}
	}
	return out, nil
}

func buildTestAI500BoardProvider(now time.Time, symbols []string) (*localdata.Provider, *stubLocaldataRepo) {
	repo := &stubLocaldataRepo{
		flow: make(map[string][]store.FlowStatsSnapshot),
	}
	f := func(v float64) *float64 { return &v }
	for i, sym := range symbols {
		oi := 200_000.0
		oiVal := 96_200_000.0
		price := 100.0 + float64(i)
		repo.snapshots = append(repo.snapshots, store.MarketSnapshot{
			CapturedAt:      now.Add(-1 * time.Minute),
			Symbol:          sym,
			LastPrice:       price,
			PriceChangePct:  12.0 - float64(i)*0.5,
			QuoteVolume:     182_400_000.0,
			HighPrice:       price * 1.05,
			LowPrice:        price * 0.92,
			MarkPrice:       price,
			FundingRate:     0.0001,
			OpenInterest:    &oi,
			OpenInterestVal: &oiVal,
		})
		repo.pool = append(repo.pool, store.AI500PoolEntry{
			ComputedAt: now.Add(-1 * time.Minute),
			Symbol:     sym,
			Rank:       i + 1,
			Score:      90 - float64(i),
			LastPrice:  price,
		})
	}
	// Seed 48 x 5m flow buckets for every board coin + supplement test coins so
	// GetMicrostructureBatch can assemble 1h ($1.2M) and 4h ($3.4M -> 48*$70,833.33) netflow and ls_div (+0.42).
	allSyms := append(append([]string(nil), symbols...), "TIAUSDT", "STRKUSDT", "SUIUSDT")
	for _, sym := range allSyms {
		var rows []store.FlowStatsSnapshot
		for k := 0; k < 48; k++ {
			ts := now.Truncate(5 * time.Minute).Add(time.Duration(k-47) * 5 * time.Minute)
			// Last 12 buckets = +100_000 each => 1h sum = +1_200_000 (+$1.2M)
			// Earlier 36 buckets = +2_200_000 / 36 each => 4h sum = +3_400_000 (+$3.4M)
			nf := 2_200_000.0 / 36.0
			if k >= 36 {
				nf = 100_000.0
			}
			row := store.FlowStatsSnapshot{
				Exchange:     "binance",
				Symbol:       sym,
				Ts:           ts.Unix(),
				NetFlowQuote: f(nf),
			}
			if k == 47 {
				row.GlobalLSAccount = f(1.10)
				row.TopLSPosition = f(1.52) // ls_div = +0.42
			}
			rows = append(rows, row)
		}
		repo.flow[sym] = rows
		// Also ensure supplement symbols exist in snapshots for qv24h.
		found := false
		for _, s := range repo.snapshots {
			if s.Symbol == sym {
				found = true
				break
			}
		}
		if !found {
			oiVal := 45_000_000.0
			oi := 9_000_000.0
			repo.snapshots = append(repo.snapshots, store.MarketSnapshot{
				CapturedAt:      now.Add(-1 * time.Minute),
				Symbol:          sym,
				LastPrice:       5.0,
				PriceChangePct:  2.0, // low 24h momentum so AI500 ranks board symbols ahead
				QuoteVolume:     84_500_000.0,
				HighPrice:       5.3,
				LowPrice:        4.8,
				MarkPrice:       5.0,
				FundingRate:     0.0001,
				OpenInterest:    &oi,
				OpenInterestVal: &oiVal,
			})
		}
	}
	return localdata.NewProviderWithClock(repo, func() time.Time { return now }), repo
}

func TestShadowSupplementCandidateSelection(t *testing.T) {
	evalHour := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	now := evalHour.Add(30 * time.Minute) // 30m after evalHour: fresh for both PRM1 (<=35m) and ASM1-TrigB (<=45m)

	aiSyms := []string{"SOLUSDT", "AVAXUSDT", "DOGEUSDT", "ADAUSDT", "LINKUSDT", "NEARUSDT", "APTUSDT", "ARBUSDT", "OPUSDT", "INJUSDT"}
	board, _ := buildTestAI500BoardProvider(now, aiSyms)

	baseCfg := store.GetDefaultStrategyConfig("en")
	baseCfg.CoinSource.SourceType = "ai500"
	baseCfg.CoinSource.UseAI500 = true
	baseCfg.CoinSource.AI500Limit = 8
	baseCfg.CoinSource.ExcludedCoins = []string{"EXCLUDT"}
	baseCfg.ClampLimits()

	// Baseline engine (flags default-off, no reader)
	baselineEng := NewStrategyEngine(&baseCfg)
	baselineEng.SetBoardProvider(board)
	baselineCoins, err := baselineEng.GetCandidateCoins()
	if err != nil {
		t.Fatalf("baseline GetCandidateCoins: %v", err)
	}
	if len(baselineCoins) != 8 {
		t.Fatalf("baseline len = %d, want 8", len(baselineCoins))
	}

	trigAFeatures, _ := json.Marshal([]RouteFeatureKV{
		{Key: "stage", Value: float64(ASMStageIgnition), Display: "ignition"},
		{Key: "entry_mode", Value: float64(ASMEntryContinuation), Display: "continuation"},
	})
	trigBFeatures, _ := json.Marshal([]RouteFeatureKV{
		{Key: "stage", Value: float64(ASMStageAcceleration), Display: "acceleration"},
		{Key: "entry_mode", Value: float64(ASMEntryPullbackReclaim), Display: "pullback_reclaim"},
	})

	reader := &mockShadowSignalReader{
		signals: []store.BucketShadowSignal{
			// 1. Duplicate of AI500 coin -> must be skipped
			{
				BucketID:      store.BucketIDPosRetestMomentum,
				Symbol:        baselineCoins[0].Symbol,
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 100,
				StopDistance:  3,
			},
			// 2. Excluded coin -> must be skipped
			{
				BucketID:      store.BucketIDPosRetestMomentum,
				Symbol:        "EXCLUDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 10,
				StopDistance:  0.5,
			},
			// 3. Stale prior-hour PRM1 signal (90m old) -> must be skipped
			{
				BucketID:      store.BucketIDPosRetestMomentum,
				Symbol:        "STALE1USDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Add(-time.Hour).Unix(),
				EntryRefPrice: 10,
				StopDistance:  0.5,
			},
			// 4. ASM1 Trigger A at 30m old (> 20m Trigger A limit) -> must be skipped
			{
				BucketID:      store.BucketIDAmpStructureMomentum,
				Symbol:        "TRIGAOLDUSDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 10,
				StopDistance:  0.5,
				FeaturesJSON:  string(trigAFeatures),
			},
			// 5. Non-whitelisted bucket p47_h1 -> must be skipped
			{
				BucketID:      store.BucketIDP47H1,
				Symbol:        "P47NOISEUSDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 10,
				StopDistance:  0.5,
			},
			// 6. Fresh PRM1 signal (30m <= 35m) -> ADDED (#1)
			{
				BucketID:      store.BucketIDPosRetestMomentum,
				Symbol:        "TIAUSDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 5.00,
				StopDistance:  0.20,
				StopLoss:      4.80,
			},
			// 7. Fresh ASM1 Trigger B signal (30m <= 45m) -> ADDED (#2)
			{
				BucketID:      store.BucketIDAmpStructureMomentum,
				Symbol:        "STRKUSDT",
				Direction:     "short",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 0.80,
				StopDistance:  0.04,
				StopLoss:      0.84,
				FeaturesJSON:  string(trigBFeatures),
			},
			// 8. Duplicate STRKUSDT signal -> must be skipped
			{
				BucketID:      store.BucketIDAmpStructureMomentum,
				Symbol:        "STRKUSDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 0.80,
				StopDistance:  0.04,
				FeaturesJSON:  string(trigBFeatures),
			},
			// 9. Third fresh signal -> capped by max_slots (0 => 2)
			{
				BucketID:      store.BucketIDPosRetestMomentum,
				Symbol:        "SUIUSDT",
				Direction:     "long",
				EvalHourUnix:  evalHour.Unix(),
				EntryRefPrice: 3.20,
				StopDistance:  0.12,
				StopLoss:      3.08,
			},
		},
	}

	// Subcase A: Reader wired, but flag disabled => zero behavior, reader not called, exact baseline match.
	disabledCfg := baseCfg
	disabledCfg.CoinSource.ShadowSupplementEnabled = false
	disabledEng := NewStrategyEngine(&disabledCfg)
	disabledEng.SetBoardProvider(board)
	disabledEng.ConfigureShadowSupplement(reader)
	disabledEng.SetShadowSupplementClock(func() time.Time { return now })
	disabledCoins, err := disabledEng.GetCandidateCoins()
	if err != nil {
		t.Fatalf("disabled GetCandidateCoins: %v", err)
	}
	if reader.calls != 0 {
		t.Fatalf("disabled flag must not query shadow reader, got %d calls", reader.calls)
	}
	if len(disabledCoins) != len(baselineCoins) {
		t.Fatalf("disabled len = %d, want %d", len(disabledCoins), len(baselineCoins))
	}
	for i := range baselineCoins {
		if disabledCoins[i].Symbol != baselineCoins[i].Symbol {
			t.Fatalf("disabled symbol[%d] = %s, want %s", i, disabledCoins[i].Symbol, baselineCoins[i].Symbol)
		}
	}

	// Subcase B: Enabled with default max_slots (0 => 2) => 8 AI500 + 2 fresh unique signals = 10.
	enCfg := baseCfg
	enCfg.CoinSource.ShadowSupplementEnabled = true
	enEng := NewStrategyEngine(&enCfg)
	enEng.SetBoardProvider(board)
	enEng.ConfigureShadowSupplement(reader)
	enEng.SetShadowSupplementClock(func() time.Time { return now })

	gotCoins, err := enEng.GetCandidateCoins()
	if err != nil {
		t.Fatalf("enabled GetCandidateCoins: %v", err)
	}
	if len(gotCoins) != 10 {
		t.Fatalf("enabled len = %d, want 10 (8 AI500 + 2 supplement)", len(gotCoins))
	}
	supp1, supp2 := gotCoins[8], gotCoins[9]
	if supp1.Symbol != "TIAUSDT" || supp1.ShadowOrigin == nil || supp1.ShadowOrigin.BucketID != store.BucketIDPosRetestMomentum ||
		supp1.ShadowOrigin.Direction != "long" || supp1.ShadowOrigin.EntryRefPrice != 5.00 || supp1.ShadowOrigin.StopDistance != 0.20 {
		t.Fatalf("unexpected supplement #1: %+v origin=%+v", supp1, supp1.ShadowOrigin)
	}
	if supp1.BoardSide != "" || len(supp1.PatternTags) != 0 {
		t.Fatalf("supplement candidate must not set BoardSide/PatternTags: %+v", supp1)
	}
	if supp2.Symbol != "STRKUSDT" || supp2.ShadowOrigin == nil || supp2.ShadowOrigin.BucketID != store.BucketIDAmpStructureMomentum ||
		supp2.ShadowOrigin.Direction != "short" {
		t.Fatalf("unexpected supplement #2: %+v origin=%+v", supp2, supp2.ShadowOrigin)
	}
	// Verify CandidateCoin JSON serialization omits ShadowOrigin (json:"-").
	rawCoinJSON, _ := json.Marshal(supp1)
	if strings.Contains(string(rawCoinJSON), "pos_retest_momentum") || strings.Contains(string(rawCoinJSON), "ShadowOrigin") {
		t.Fatalf("CandidateCoin JSON leaked ShadowOrigin: %s", string(rawCoinJSON))
	}

	// Subcase C: Age boundary at +40m => PRM1 (>35m) dropped as stale, ASM1 Trigger B (<=45m) still added!
	now40 := evalHour.Add(40 * time.Minute)
	enEng.SetShadowSupplementClock(func() time.Time { return now40 })
	coinsAt40, err := enEng.GetCandidateCoins()
	if err != nil {
		t.Fatalf("GetCandidateCoins at +40m: %v", err)
	}
	if len(coinsAt40) != 9 || coinsAt40[8].Symbol != "STRKUSDT" {
		t.Fatalf("at +40m expected only ASM1 Trigger B STRKUSDT appended (len=9), got len=%d last=%s",
			len(coinsAt40), coinsAt40[len(coinsAt40)-1].Symbol)
	}

	// Subcase D: Total cap store.MaxCandidateCoins (10) when AI500Limit = 9 and max_slots = 2 => only 1 appended.
	cap9Cfg := baseCfg
	cap9Cfg.CoinSource.AI500Limit = 9
	cap9Cfg.CoinSource.ShadowSupplementEnabled = true
	cap9Cfg.CoinSource.ShadowSupplementMaxSlots = 2
	cap9Eng := NewStrategyEngine(&cap9Cfg)
	cap9Eng.SetBoardProvider(board)
	cap9Eng.ConfigureShadowSupplement(reader)
	cap9Eng.SetShadowSupplementClock(func() time.Time { return now })
	coinsCap10, err := cap9Eng.GetCandidateCoins()
	if err != nil {
		t.Fatalf("GetCandidateCoins cap10: %v", err)
	}
	if len(coinsCap10) != store.MaxCandidateCoins || coinsCap10[9].Symbol != "TIAUSDT" {
		t.Fatalf("expected total capped at 10 with 1 supplement coin, got len=%d", len(coinsCap10))
	}
}

func TestShadowSupplementDriftGate(t *testing.T) {
	evalHour := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	now := evalHour.Add(25 * time.Minute)

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.ShadowSupplementEnabled = true
	eng := NewStrategyEngine(&cfg)
	eng.SetShadowSupplementClock(func() time.Time { return now })

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			// 1. Regular AI500 candidate with huge price move -> must be completely untouched!
			{
				Symbol:    "REGUSDT",
				Sources:   []string{"ai500"},
				BoardSide: "long",
			},
			// 2. Healthy PRM1 long supplement (+0.20R <= +0.35R) -> KEPT
			{
				Symbol:  "OKLONGUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  evalHour.Unix(),
					EntryRefPrice: 100.0,
					StopDistance:  10.0,
					StopLoss:      90.0,
				},
			},
			// 3. Favorable drift > 0.35R on PRM1 long (103.6 => +0.36R) -> DROPPED
			{
				Symbol:  "FAVDRIFTUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  evalHour.Unix(),
					EntryRefPrice: 100.0,
					StopDistance:  10.0,
					StopLoss:      90.0,
				},
			},
			// 4. ASM1 at +0.40R (<= 0.45R ASM1 ceiling) -> KEPT
			{
				Symbol:  "ASMOKUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDAmpStructureMomentum,
					Direction:     "short",
					EvalHourUnix:  evalHour.Unix(),
					EntryRefPrice: 100.0,
					StopDistance:  10.0,
					StopLoss:      110.0,
				},
			},
			// 5. Adverse move beyond -0.50R on short (105.5 => -0.55R) -> DROPPED
			{
				Symbol:  "ADVERSEUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "short",
					EvalHourUnix:  evalHour.Unix(),
					EntryRefPrice: 100.0,
					StopDistance:  10.0,
					StopLoss:      110.0,
				},
			},
			// 6. Stop level crossed (tighter explicit StopLoss=97.0, price=96.9 -> -0.31R but crossed stop) -> DROPPED
			{
				Symbol:  "STOPCROSSUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  evalHour.Unix(),
					EntryRefPrice: 100.0,
					StopDistance:  10.0,
					StopLoss:      97.0,
				},
			},
			// 7. Missing EntryRefPrice (0) -> fail-closed DROPPED
			{
				Symbol:  "NOREFUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  evalHour.Unix(),
					EntryRefPrice: 0,
					StopDistance:  10.0,
				},
			},
			// 8. Stale at decision time (evalHour - 1h => 85m > 35m) -> DROPPED
			{
				Symbol:  "LATEAGEUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  evalHour.Add(-time.Hour).Unix(),
					EntryRefPrice: 100.0,
					StopDistance:  10.0,
				},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"REGUSDT":       {Symbol: "REGUSDT", CurrentPrice: 999.0},
			"OKLONGUSDT":    {Symbol: "OKLONGUSDT", CurrentPrice: 102.0},
			"FAVDRIFTUSDT":  {Symbol: "FAVDRIFTUSDT", CurrentPrice: 103.6},
			"ASMOKUSDT":     {Symbol: "ASMOKUSDT", CurrentPrice: 96.0},
			"ADVERSEUSDT":   {Symbol: "ADVERSEUSDT", CurrentPrice: 105.5},
			"STOPCROSSUSDT": {Symbol: "STOPCROSSUSDT", CurrentPrice: 96.9},
			"NOREFUSDT":     {Symbol: "NOREFUSDT", CurrentPrice: 100.0},
			"LATEAGEUSDT":   {Symbol: "LATEAGEUSDT", CurrentPrice: 100.0},
		},
	}

	applyShadowSupplementDriftGate(ctx, eng)

	var keptSyms []string
	for _, c := range ctx.CandidateCoins {
		keptSyms = append(keptSyms, c.Symbol)
	}
	wantKept := "REGUSDT,OKLONGUSDT,ASMOKUSDT"
	if strings.Join(keptSyms, ",") != wantKept {
		t.Fatalf("kept candidates = %v, want [%s]", keptSyms, wantKept)
	}

	for _, droppedSym := range []string{"FAVDRIFTUSDT", "ADVERSEUSDT", "STOPCROSSUSDT", "NOREFUSDT", "LATEAGEUSDT"} {
		if got := ctx.CandidateDrops[droppedSym]; got != ShadowDropReasonStaleOrDrifted {
			t.Fatalf("CandidateDrops[%s] = %q, want %q", droppedSym, got, ShadowDropReasonStaleOrDrifted)
		}
		if _, stillInMap := ctx.MarketDataMap[droppedSym]; stillInMap {
			t.Fatalf("dropped supplement %s remained in MarketDataMap", droppedSym)
		}
	}
	if _, droppedReg := ctx.CandidateDrops["REGUSDT"]; droppedReg {
		t.Fatalf("regular AI500 candidate REGUSDT must not be dropped")
	}
}

func buildPromptTestMarketData(symbol string, price float64) *market.Data {
	baseTs := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC).UnixMilli()
	// 10 x 15m bars (9 completed + 1 forming) with clear swing low at price - 2.0 (1R = 2.0)
	bars15m := make([]market.KlineBar, 10)
	for i := 0; i < 10; i++ {
		lo := price - 1.0
		hi := price + 1.0
		if i == 4 {
			lo = price - 2.0 // 5-bar fractal swing low => structural 1R = 2.0
		}
		if i == 5 {
			hi = price + 2.5
		}
		bars15m[i] = market.KlineBar{
			Time:   baseTs + int64(i)*15*60*1000,
			Open:   price - 0.2,
			High:   hi,
			Low:    lo,
			Close:  price,
			Volume: 10000,
		}
	}

	// 4 x 1h bars (3 completed + 1 forming) with last completed bar TBR = 58M / 100M = 0.58
	bars1h := make([]market.KlineBar, 4)
	for i := 0; i < 4; i++ {
		bars1h[i] = market.KlineBar{
			Time:                baseTs + int64(i)*3600*1000,
			Open:                price - 0.5,
			High:                price + 0.8,
			Low:                 price - 0.8,
			Close:               price,
			Volume:              50000,
			QuoteVolume:         100_000_000,
			TakerBuyQuoteVolume: 58_000_000,
		}
	}

	// 25 x 4h bars (24 completed + 1 forming) with an opposing 5-bar pivot high at price + 3.66 => room4h = 3.66 / 2.0 = 1.83R
	bars4h := make([]market.KlineBar, 25)
	for i := 0; i < 25; i++ {
		hi := price + 1.2
		if i == 10 {
			hi = price + 3.66
		}
		bars4h[i] = market.KlineBar{
			Time:   baseTs + int64(i)*4*3600*1000,
			Open:   price - 1.0,
			High:   hi,
			Low:    price - 1.5,
			Close:  price,
			Volume: 200000,
		}
	}

	oiContracts := 962_000.0 // at price 100 => $96.2M
	if price > 0 {
		oiContracts = 96_200_000.0 / price
	}
	ch1h, ch4h := 1.5, 3.2
	return &market.Data{
		Symbol:           symbol,
		CurrentPrice:     price,
		PriceChange1h:    0.8,
		PriceChange4h:    2.4,
		CurrentEMA20:     price - 0.4,
		CurrentMACD:      0.12,
		CurrentRSI7:      56.0,
		OpenInterest:     &market.OIData{Latest: oiContracts, ChangePct1h: &ch1h, ChangePct4h: &ch4h},
		FundingRate:      0.0001,
		FundingRateKnown: true,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {
				Timeframe:   "15m",
				Klines:      bars15m,
				FullKlines:  bars15m,
				EMA20Values: []float64{price - 0.5, price - 0.4},
				EMA50Values: []float64{price - 1.2, price - 1.0},
				RSI14Values: []float64{54.0, 55.0},
				ATR14:       1.0,
			},
			"1h": {
				Timeframe:   "1h",
				Klines:      bars1h,
				FullKlines:  bars1h,
				EMA20Values: []float64{price - 1.0, price - 0.8},
				EMA50Values: []float64{price - 2.5, price - 2.0},
				RSI14Values: []float64{57.0, 58.0},
				ATR14:       1.8,
			},
			"4h": {
				Timeframe:   "4h",
				Klines:      bars4h[len(bars4h)-6:],
				FullKlines:  bars4h,
				EMA20Values: []float64{price - 3.0, price - 2.5},
				EMA50Values: []float64{price - 6.0, price - 5.0},
				RSI14Values: []float64{60.0, 61.0},
				ATR14:       3.5,
			},
		},
	}
}

func TestMicrostructurePromptPanelDeAnchoredAndDefaultOffByteIdentical(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	board, _ := buildTestAI500BoardProvider(now, []string{"SOLUSDT"})

	baseCfg := store.GetDefaultStrategyConfig("en")
	baseCfg.CoinSource.SourceType = "ai500"
	baseCfg.CoinSource.UseAI500 = true
	baseCfg.CoinSource.AI500Limit = 8
	baseCfg.Indicators.Klines.PrimaryTimeframe = "15m"
	baseCfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	baseCfg.Indicators.EnableEMA = true
	baseCfg.Indicators.EnableRSI = true
	baseCfg.Indicators.EnableATR = true
	baseCfg.Indicators.EnableOI = true
	baseCfg.Indicators.EnableFundingRate = true
	baseCfg.ClampLimits()

	// 1. Default-off byte-identical proof (SystemPrompt + UserPrompt).
	baselineCfg := baseCfg
	baselineEng := NewStrategyEngine(&baselineCfg)
	baselineEng.SetBoardProvider(board)

	offWithReaderCfg := baseCfg
	offWithReaderCfg.CoinSource.ShadowSupplementEnabled = false
	offWithReaderCfg.CoinSource.EnableMicrostructureContext = false
	offWithReaderEng := NewStrategyEngine(&offWithReaderCfg)
	offWithReaderEng.SetBoardProvider(board)
	offWithReaderEng.ConfigureShadowSupplement(&mockShadowSignalReader{
		signals: []store.BucketShadowSignal{{
			BucketID:      store.BucketIDPosRetestMomentum,
			Symbol:        "TIAUSDT",
			Direction:     "long",
			EvalHourUnix:  now.Truncate(time.Hour).Unix(),
			EntryRefPrice: 5.0,
			StopDistance:  0.2,
		}},
	})

	baseCtx := &Context{
		CurrentTime:    "2026-12-30 14:25:00 UTC",
		RuntimeMinutes: 120,
		CallCount:      24,
		Account: AccountInfo{
			TotalEquity:      336.75,
			AvailableBalance: 336.75,
		},
		CandidateCoins: []CandidateCoin{
			{
				Symbol:      "SOLUSDT",
				Sources:     []string{"ai500"},
				PatternTags: []string{"trend_continuation"},
				BoardSide:   "long",
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT": buildPromptTestMarketData("BTCUSDT", 95000.0),
			"SOLUSDT": buildPromptTestMarketData("SOLUSDT", 100.0),
		},
	}

	sysBase := baselineEng.BuildSystemPrompt(336.75, "balanced")
	sysOff := offWithReaderEng.BuildSystemPrompt(336.75, "balanced")
	if sysBase != sysOff {
		t.Fatalf("default-off SystemPrompt drifted from baseline")
	}
	userBase := baselineEng.BuildUserPrompt(baseCtx)
	userOff := offWithReaderEng.BuildUserPrompt(baseCtx)
	if userBase != userOff {
		t.Fatalf("default-off UserPrompt is NOT byte-identical to baseline!\n--- BASE ---\n%s\n--- OFF ---\n%s", userBase, userOff)
	}
	if strings.Contains(userOff, "Micro:") {
		t.Fatalf("default-off UserPrompt unexpectedly rendered Micro: panel")
	}

	// 2. Enabled microstructure panel + shadow supplement candidate:
	//    - Renders Micro: line for EVERY displayed candidate (SOLUSDT + TIAUSDT)
	//    - Contains NO bucket ID, NO [shadow:] tag, and NO direction label on supplement candidate!
	onCfg := baseCfg
	onCfg.CoinSource.ShadowSupplementEnabled = true
	onCfg.CoinSource.EnableMicrostructureContext = true
	onEng := NewStrategyEngine(&onCfg)
	onEng.SetBoardProvider(board)

	onCtx := &Context{
		CurrentTime:    baseCtx.CurrentTime,
		RuntimeMinutes: baseCtx.RuntimeMinutes,
		CallCount:      baseCtx.CallCount,
		Account:        baseCtx.Account,
		CandidateCoins: []CandidateCoin{
			{
				Symbol:      "SOLUSDT",
				Sources:     []string{"ai500"},
				PatternTags: []string{"trend_continuation"},
				BoardSide:   "long",
			},
			{
				Symbol:  "TIAUSDT",
				Sources: []string{"shadow_supplement"},
				ShadowOrigin: &ShadowSupplementOrigin{
					BucketID:      store.BucketIDPosRetestMomentum,
					Direction:     "long",
					EvalHourUnix:  now.Truncate(time.Hour).Unix(),
					EntryRefPrice: 5.0,
					StopDistance:  0.2,
					StopLoss:      4.8,
				},
			},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT": buildPromptTestMarketData("BTCUSDT", 95000.0),
			"SOLUSDT": buildPromptTestMarketData("SOLUSDT", 100.0),
			"TIAUSDT": buildPromptTestMarketData("TIAUSDT", 5.0),
		},
	}

	userOn := onEng.BuildUserPrompt(onCtx)

	wantSOLLine := "Micro: qv24h $182.4M | oi $96.2M | ls_div +0.42 | tbr1h 0.58 | netflow 1h +$1.2M 4h +$3.4M | btc4h up | room4h 1.83R"
	if !strings.Contains(userOn, wantSOLLine) {
		t.Fatalf("enabled prompt missing exact SOLUSDT Micro line %q:\n%s", wantSOLLine, userOn)
	}
	if strings.Count(userOn, "\nMicro: ") != 2 {
		t.Fatalf("expected Micro: line rendered for all 2 displayed candidates, got count=%d:\n%s",
			strings.Count(userOn, "\nMicro: "), userOn)
	}

	// Strict de-anchoring assertions across entire prompt and TIAUSDT section.
	for _, forbidden := range append([]string{
		"[shadow",
		"shadow_supplement",
		"ShadowOrigin",
		"ARMED_EXECUTABLE",
		"pullback_reclaim",
	}, store.AllKnownRouteBucketIDs...) {
		if strings.Contains(strings.ToLower(userOn), strings.ToLower(forbidden)) {
			t.Fatalf("prompt leaked forbidden shadow/bucket token %q:\n%s", forbidden, userOn)
		}
	}

	// Isolate TIAUSDT candidate block and verify zero direction label ("long" / "short" / "[board:") appears anywhere in it.
	tiaIdx := strings.Index(userOn, "### 2. TIAUSDT")
	if tiaIdx < 0 {
		t.Fatalf("expected clean de-anchored header '### 2. TIAUSDT', got:\n%s", userOn)
	}
	tiaSection := userOn[tiaIdx:]
	if endIdx := strings.Index(tiaSection, "---"); endIdx >= 0 {
		tiaSection = tiaSection[:endIdx]
	}
	for _, dirWord := range []string{"long", "short", "[board:", "(Multiple", "(AI500)"} {
		if strings.Contains(strings.ToLower(tiaSection), strings.ToLower(dirWord)) {
			t.Fatalf("supplement candidate section leaked direction/source label %q:\n%s", dirWord, tiaSection)
		}
	}

	// 3. Omit unavailable fields cleanly when board has no snapshot/flow data and BTCUSDT is absent.
	bareEng := NewStrategyEngine(&onCfg)
	bareEng.SetBoardProvider(localdata.NewProvider(&stubLocaldataRepo{}))
	bareData := buildPromptTestMarketData("TIAUSDT", 5.0)
	bareData.OpenInterest = nil
	bareData.TimeframeData["1h"].Klines[2].QuoteVolume = 0
	bareData.TimeframeData["1h"].FullKlines[2].QuoteVolume = 0
	bareCtx := &Context{
		CurrentTime: baseCtx.CurrentTime,
		Account:     baseCtx.Account,
		CandidateCoins: []CandidateCoin{
			{Symbol: "TIAUSDT", Sources: []string{"shadow_supplement"}},
		},
		MarketDataMap: map[string]*market.Data{
			"TIAUSDT": bareData,
		},
	}
	barePrompt := bareEng.BuildUserPrompt(bareCtx)
	wantBareMicro := fmt.Sprintf("Micro: room4h 1.83R\n")
	if !strings.Contains(barePrompt, wantBareMicro) {
		t.Fatalf("expected partial Micro line omitting unavailable fields %q, got:\n%s", wantBareMicro, barePrompt)
	}
}
