package kernel

import (
	"math"
	"nofx/market"
	"nofx/store"
	"testing"
)

func makeSyntheticBars(count int, basePrice, step, barRange, vol float64) []market.KlineBar {
	bars := make([]market.KlineBar, count)
	for i := 0; i < count; i++ {
		o := basePrice + float64(i)*step
		c := o + step*0.5
		hi := math.Max(o, c) + barRange*0.4
		lo := math.Min(o, c) - barRange*0.4
		bars[i] = market.KlineBar{
			Open:   o,
			High:   hi,
			Low:    lo,
			Close:  c,
			Volume: vol,
		}
	}
	return bars
}

func makeBullishMarketData(symbol string, price, ema20_15m, atr15m, htfHigh, lastVolRatio float64) *market.Data {
	bars15m := makeSyntheticBars(25, price-2.0, 0.05, atr15m*0.7, 1000)
	// Set last completed bar volume to achieve desired VolRatio.
	bars15m[len(bars15m)-2].Volume = 1000 * lastVolRatio
	// Set a clear pivot low below current price.
	bars15m[len(bars15m)-5].Low = price - 1.5*atr15m

	bars1h := makeSyntheticBars(20, price-3.0, 0.1, atr15m*1.2, 5000)
	bars1h[5].High = htfHigh

	bars4h := makeSyntheticBars(20, price-5.0, 0.2, atr15m*2.0, 20000)
	bars4h[5].High = htfHigh + atr15m

	return &market.Data{
		Symbol:       symbol,
		CurrentPrice: price,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {
				Timeframe:   "15m",
				Klines:      bars15m,
				ATR14:       atr15m,
				EMA20Values: []float64{ema20_15m},
				EMA50Values: []float64{ema20_15m - atr15m},
			},
			"1h": {
				Timeframe:   "1h",
				Klines:      bars1h,
				ATR14:       atr15m * 2,
				EMA20Values: []float64{price - atr15m},
				EMA50Values: []float64{price - 2*atr15m},
				RSI14Values: []float64{58.0},
			},
			"4h": {
				Timeframe:   "4h",
				Klines:      bars4h,
				ATR14:       atr15m * 3,
				EMA20Values: []float64{price - 2*atr15m},
				EMA50Values: []float64{price - 4*atr15m},
			},
		},
	}
}

func TestEvaluateBTCRegime(t *testing.T) {
	// 1. Flash dump on 15m freezes longs.
	btcDump := makeBullishMarketData("BTCUSDT", 90000, 90500, 300, 92000, 1.0)
	s15 := btcDump.TimeframeData["15m"]
	s15.Klines[len(s15.Klines)-2] = market.KlineBar{Open: 90600, High: 90650, Low: 90000, Close: 90050, Volume: 2000} // drop 550 > 1.5*300
	res := evaluateBTCRegime(btcDump)
	if res.AllowLong || res.Reason != "btc_15m_flash_dump" {
		t.Fatalf("expected btc_15m_flash_dump to block longs, got %+v", res)
	}

	// 2. HTF bearish (4h & 1h price < EMA20 < EMA50) freezes longs.
	btcBear := makeBullishMarketData("BTCUSDT", 90000, 90200, 300, 92000, 1.0)
	btcBear.TimeframeData["1h"].EMA20Values = []float64{91000}
	btcBear.TimeframeData["1h"].EMA50Values = []float64{92000}
	btcBear.TimeframeData["4h"].EMA20Values = []float64{91500}
	btcBear.TimeframeData["4h"].EMA50Values = []float64{93000}
	res = evaluateBTCRegime(btcBear)
	if res.AllowLong || res.Reason != "btc_htf_bearish" {
		t.Fatalf("expected btc_htf_bearish to block longs, got %+v", res)
	}

	// 3. Healthy bullish BTC allows longs.
	btcBull := makeBullishMarketData("BTCUSDT", 90000, 89900, 300, 92000, 0.8)
	res = evaluateBTCRegime(btcBull)
	if !res.AllowLong || !res.AllowShort {
		t.Fatalf("expected healthy BTC to allow both sides, got %+v", res)
	}
}

func TestApplyP46Stage2FunnelFiltersAndRanks(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 2
	cfg.CoinSource.AI500FunnelMinRoomATR = 2.5
	cfg.CoinSource.AI500FunnelBTCRegimeGate = true
	engine := NewStrategyEngine(&cfg)

	// Good candidate #1: close to EMA20 (+0.2 ATR), plenty of room (4.0 ATR), quiet pullback vol (0.7)
	good1 := makeBullishMarketData("GOOD1USDT", 100.4, 100.0, 2.0, 108.4, 0.7)
	// Good candidate #2: slightly further (+0.7 ATR), room 3.0 ATR
	good2 := makeBullishMarketData("GOOD2USDT", 101.4, 100.0, 2.0, 107.4, 0.8)
	// Good candidate #3: qualifies, but should be cut by PromptLimit=2
	good3 := makeBullishMarketData("GOOD3USDT", 101.8, 100.0, 2.0, 107.0, 0.9)
	// Low room candidate: 1h high only 1.2 ATR above price -> dropped by p46_low_room_atr
	lowRoom := makeBullishMarketData("LOWROOMUSDT", 100.4, 100.0, 2.0, 102.8, 0.7)
	// Extended candidate: +1.5 ATR above EMA20 (> 1.0 cap) -> dropped by p46_extension
	extended := makeBullishMarketData("EXTUSDT", 103.0, 100.0, 2.0, 112.0, 0.7)
	// Chasing volume candidate: dist +0.7 ATR with VolRatio 1.2 -> dropped by p46_chasing_vol
	chasing := makeBullishMarketData("CHASEUSDT", 101.4, 100.0, 2.0, 110.0, 1.2)

	btc := makeBullishMarketData("BTCUSDT", 90000, 89900, 300, 92000, 0.8)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "GOOD3USDT", BoardSide: "long"},
			{Symbol: "LOWROOMUSDT", BoardSide: "long"},
			{Symbol: "GOOD1USDT", BoardSide: "long"},
			{Symbol: "EXTUSDT", BoardSide: "long"},
			{Symbol: "CHASEUSDT", BoardSide: "long"},
			{Symbol: "GOOD2USDT", BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"GOOD1USDT":   good1,
			"GOOD2USDT":   good2,
			"GOOD3USDT":   good3,
			"LOWROOMUSDT": lowRoom,
			"EXTUSDT":     extended,
			"CHASEUSDT":   chasing,
			"BTCUSDT":     btc,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	if len(ctx.CandidateCoins) != 2 {
		t.Fatalf("expected 2 survivors, got %d (%+v)", len(ctx.CandidateCoins), ctx.CandidateCoins)
	}
	if ctx.CandidateCoins[0].Symbol != "GOOD1USDT" {
		t.Fatalf("expected GOOD1USDT ranked #1, got %s", ctx.CandidateCoins[0].Symbol)
	}
	if ctx.CandidateDrops["LOWROOMUSDT"] != "p46_low_room_atr" {
		t.Fatalf("LOWROOMUSDT drop = %q, want p46_low_room_atr", ctx.CandidateDrops["LOWROOMUSDT"])
	}
	if ctx.CandidateDrops["EXTUSDT"] != "p46_extension" {
		t.Fatalf("EXTUSDT drop = %q, want p46_extension", ctx.CandidateDrops["EXTUSDT"])
	}
	if ctx.CandidateDrops["CHASEUSDT"] != "p46_chasing_vol" {
		t.Fatalf("CHASEUSDT drop = %q, want p46_chasing_vol", ctx.CandidateDrops["CHASEUSDT"])
	}
	if ctx.CandidateDrops["GOOD3USDT"] != "p46_rank_cutoff" {
		t.Fatalf("GOOD3USDT drop = %q, want p46_rank_cutoff", ctx.CandidateDrops["GOOD3USDT"])
	}
}
