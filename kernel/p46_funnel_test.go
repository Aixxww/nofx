package kernel

import (
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"strings"
	"testing"
	"time"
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

// plantPivotHigh plants a clean 5-bar swing pivot high at bars[idx] without
// disturbing neighbors below hi.
func plantPivotHigh(bars []market.KlineBar, idx int, hi float64) {
	for d := -2; d <= 2; d++ {
		if d == 0 {
			continue
		}
		if bars[idx+d].High >= hi {
			bars[idx+d].High = hi - 0.5
		}
	}
	bars[idx].High = hi
}

// plantPivotLow plants a clean 5-bar swing pivot low at bars[idx] without
// disturbing neighbors above lo.
func plantPivotLow(bars []market.KlineBar, idx int, lo float64) {
	for d := -2; d <= 2; d++ {
		if d == 0 {
			continue
		}
		if bars[idx+d].Low <= lo {
			bars[idx+d].Low = lo + 0.5
		}
	}
	bars[idx].Low = lo
}

// makeBullishMarketData builds a realistic multi-TF market fixture with >=48
// completed 1h bars and >=24 completed 4h bars and an explicit 5-bar swing
// pivot high at htfHigh.
func makeBullishMarketData(symbol string, price, ema20_15m, atr15m, htfHigh, lastVolRatio float64) *market.Data {
	bars15m := makeSyntheticBars(25, price-2.0, 0.05, atr15m*0.7, 1000)
	bars15m[len(bars15m)-2].Volume = 1000 * lastVolRatio
	plantPivotLow(bars15m, len(bars15m)-5, price-1.5*atr15m)

	// 55 bars => 54 completed bars (>= 48 required 1h lookback).
	bars1h := makeSyntheticBars(55, price-6.0, 0.08, atr15m*0.8, 5000)
	plantPivotHigh(bars1h, 30, htfHigh)

	// 30 bars => 29 completed bars (>= 24 required 4h lookback).
	bars4h := makeSyntheticBars(30, price-8.0, 0.15, atr15m*1.2, 20000)
	plantPivotHigh(bars4h, 15, htfHigh+atr15m)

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

func makeDistributionShortMarketData(symbol string, price, ema20_15m, atr15m, htfSupportLow float64) *market.Data {
	bars15m := makeSyntheticBars(25, price+1.5, -0.05, atr15m*0.7, 1000)
	bars15m[len(bars15m)-2].Volume = 1000 * 0.75
	plantPivotHigh(bars15m, len(bars15m)-5, price+1.5*atr15m)
	plantPivotLow(bars15m, len(bars15m)-8, price-1.0*atr15m)

	bars1h := makeSyntheticBars(55, price+5.0, -0.06, atr15m*0.8, 5000)
	plantPivotLow(bars1h, 25, htfSupportLow)

	bars4h := makeSyntheticBars(30, price+6.0, -0.10, atr15m*1.1, 20000)
	plantPivotLow(bars4h, 12, htfSupportLow-atr15m)

	// Distribution rollover after a +15% 24h rally: 1h EMA20 is STILL above
	// 1h EMA50 (114.5 > 109.0), while CurrentPrice (113.0) has broken below
	// 1h EMA20 (114.5) and is retesting 15m EMA20 weakly.
	return &market.Data{
		Symbol:       symbol,
		CurrentPrice: price,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {
				Timeframe:   "15m",
				Klines:      bars15m,
				ATR14:       atr15m,
				EMA20Values: []float64{ema20_15m},
				EMA50Values: []float64{ema20_15m + 0.5*atr15m},
			},
			"1h": {
				Timeframe:   "1h",
				Klines:      bars1h,
				ATR14:       atr15m * 2,
				EMA20Values: []float64{price + 1.0*atr15m}, // price < 1h EMA20
				EMA50Values: []float64{price - 2.5*atr15m}, // 1h EMA20 > 1h EMA50 after prior rally
				RSI14Values: []float64{46.0},
			},
			"4h": {
				Timeframe:   "4h",
				Klines:      bars4h,
				ATR14:       atr15m * 3,
				EMA20Values: []float64{price - 1.0*atr15m},
				EMA50Values: []float64{price - 3.0*atr15m},
			},
		},
	}
}

func TestEvaluateBTCRegime(t *testing.T) {
	// 1. Flash dump on 15m freezes longs.
	btcDump := makeBullishMarketData("BTCUSDT", 90000, 90500, 300, 92000, 1.0)
	s15 := btcDump.TimeframeData["15m"]
	s15.Klines[len(s15.Klines)-2] = market.KlineBar{Open: 90600, High: 90650, Low: 90000, Close: 90050, Volume: 2000}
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

	// 4. F-08: missing 15m/1h/4h timeframe on BTC fails CLOSED instead of passing,
	// and Stage 2 records explicit "p46_btc_regime_unavailable" drop accounting.
	btcNo15m := makeBullishMarketData("BTCUSDT", 90000, 89900, 300, 92000, 0.8)
	delete(btcNo15m.TimeframeData, "15m")
	res = evaluateBTCRegime(btcNo15m)
	if res.Known || res.AllowLong || res.AllowShort || res.Reason != "unavailable" {
		t.Fatalf("expected missing 15m BTC data to fail closed, got %+v", res)
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"5m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "5m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelBTCRegimeGate = true
	engine := NewStrategyEngine(&cfg)

	alt := makeBullishMarketData("SOLUSDT", 100.4, 100.0, 2.0, 108.4, 0.7)
	shortAlt := makeDistributionShortMarketData("DOGEUSDT", 100.0, 100.3, 2.0, 93.0)
	ctxUnavail := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "SOLUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "DOGEUSDT", Sources: []string{"ai500"}, BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":  btcNo15m,
			"SOLUSDT":  alt,
			"DOGEUSDT": shortAlt,
		},
	}
	applyP46Stage2Funnel(ctxUnavail, engine)
	if len(ctxUnavail.CandidateCoins) != 0 {
		t.Fatalf("expected 0 altcoin survivors when BTC regime is unavailable, got %+v", ctxUnavail.CandidateCoins)
	}
	if ctxUnavail.CandidateDrops["SOLUSDT"] != "p46_btc_regime_unavailable" {
		t.Fatalf("SOLUSDT drop = %q, want p46_btc_regime_unavailable", ctxUnavail.CandidateDrops["SOLUSDT"])
	}
	if ctxUnavail.CandidateDrops["DOGEUSDT"] != "p46_btc_regime_unavailable" {
		t.Fatalf("DOGEUSDT drop = %q, want p46_btc_regime_unavailable", ctxUnavail.CandidateDrops["DOGEUSDT"])
	}
}

func TestApplyP46Stage2FunnelFiltersRanksAndPrunesMarketData(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 2
	cfg.CoinSource.AI500FunnelMinRoomATR = 2.5
	cfg.CoinSource.AI500FunnelBTCRegimeGate = true
	engine := NewStrategyEngine(&cfg)

	good1 := makeBullishMarketData("GOOD1USDT", 100.4, 100.0, 2.0, 108.4, 0.7)
	good2 := makeBullishMarketData("GOOD2USDT", 101.4, 100.0, 2.0, 107.4, 0.8)
	good3 := makeBullishMarketData("GOOD3USDT", 101.8, 100.0, 2.0, 107.0, 0.9)
	lowRoom := makeBullishMarketData("LOWROOMUSDT", 100.4, 100.0, 2.0, 102.8, 0.7)
	extended := makeBullishMarketData("EXTUSDT", 103.0, 100.0, 2.0, 112.0, 0.7)
	chasing := makeBullishMarketData("CHASEUSDT", 101.4, 100.0, 2.0, 110.0, 1.2)
	btc := makeBullishMarketData("BTCUSDT", 90000, 89900, 300, 92000, 0.8)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "GOOD3USDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "LOWROOMUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "GOOD1USDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "EXTUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "CHASEUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "GOOD2USDT", Sources: []string{"ai500"}, BoardSide: "long"},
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

	// F-08: dropped candidates must be pruned from MarketDataMap while BTCUSDT
	// remains for the top BTC market line, and "## Candidate Coins (2 coins)"
	// must match the 2 listed coins.
	for _, dropped := range []string{"GOOD3USDT", "LOWROOMUSDT", "EXTUSDT", "CHASEUSDT"} {
		if _, exists := ctx.MarketDataMap[dropped]; exists {
			t.Fatalf("expected dropped candidate %s pruned from MarketDataMap", dropped)
		}
	}
	if _, hasBTC := ctx.MarketDataMap["BTCUSDT"]; !hasBTC {
		t.Fatal("expected BTCUSDT retained in MarketDataMap for top BTC header")
	}
	prompt := engine.BuildUserPrompt(ctx)
	if !strings.Contains(prompt, "## Candidate Coins (2 coins)") {
		t.Fatalf("expected header '## Candidate Coins (2 coins)' in prompt, got:\n%s", prompt)
	}
}

// Regression Test #1 (F-01 & F-05(iii)): Default-off prompt byte-identity vs
// base d36fea6d behavior for Computed checks (funnel off => no room_atr), and
// side-aware room_atr when funnel is enabled.
func TestRegressionDefaultOffPromptPurityAndShortRoomEmission(t *testing.T) {
	cfgOff := store.GetDefaultStrategyConfig("en")
	cfgOff.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfgOff.Indicators.Klines.PrimaryTimeframe = "15m"
	cfgOff.CoinSource.AI500FunnelEnabled = false
	engineOff := NewStrategyEngine(&cfgOff)

	longData := makeBullishMarketData("SOLUSDT", 100.0, 99.6, 2.0, 108.0, 0.8)
	shortData := makeDistributionShortMarketData("DOGEUSDT", 100.0, 100.3, 2.0, 93.0)
	// Also plant a nearby overhead high at 102.0 (1.0 ATR above) on shortData so
	// hardcoded "long" would wrongly report 1.00 instead of short room 3.50.
	plantPivotHigh(shortData.TimeframeData["1h"].Klines, 35, 102.0)

	// Verify computePrimaryChecks itself does not populate RoomKnown (base d36fea6d contract).
	rawChecks := computePrimaryChecks(longData, "15m")
	if rawChecks.RoomKnown {
		t.Fatalf("computePrimaryChecks must leave RoomKnown=false by default, got RoomATR=%v", rawChecks.RoomATR)
	}
	expectedBaseLine := formatComputedChecks(rawChecks)
	if strings.Contains(expectedBaseLine, "room_atr") {
		t.Fatalf("default-off Computed checks line must not contain room_atr: %q", expectedBaseLine)
	}

	ctxOff := &Context{
		CurrentTime: "2026-12-10 12:00:00 UTC",
		Account:     AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		CandidateCoins: []CandidateCoin{
			{Symbol: "SOLUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "DOGEUSDT", Sources: []string{"ai500"}, BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT":  longData,
			"DOGEUSDT": shortData,
		},
	}
	promptOff := engineOff.BuildUserPrompt(ctxOff)
	if strings.Contains(promptOff, "room_atr") {
		t.Fatalf("default-off BuildUserPrompt mutated Computed checks with room_atr:\n%s", promptOff)
	}
	if !strings.Contains(promptOff, expectedBaseLine) {
		t.Fatalf("default-off BuildUserPrompt missing exact base Computed checks line %q", expectedBaseLine)
	}

	// Now enable AI500FunnelEnabled: long gets room_atr = 4.00, short gets room_atr = 3.50.
	cfgOn := cfgOff
	cfgOn.CoinSource.AI500FunnelEnabled = true
	engineOn := NewStrategyEngine(&cfgOn)
	promptOn := engineOn.BuildUserPrompt(ctxOff)
	if !strings.Contains(promptOn, "room_atr = 4.00") {
		t.Fatalf("funnel-on prompt missing long room_atr = 4.00:\n%s", promptOn)
	}
	if !strings.Contains(promptOn, "room_atr = 3.50") {
		t.Fatalf("funnel-on prompt missing short room_atr = 3.50 (got wrong side?):\n%s", promptOn)
	}
}

// Regression Test #2 (F-03): RoomATR nearest-barrier, near-top continuity
// (0.10 ATR below resistance must NOT jump to blue-sky), short-side room,
// non-truncated FullKlines vs truncated fail-closed.
func TestRegressionRoomATRNearestPivotContinuityAndShortSide(t *testing.T) {
	// 1. Nearest-barrier case: older spike at 120.0 (10 ATR) + close lower-high
	// pivot overhead at 101.6 (0.80 ATR above price=100.0, ATR14=2.0).
	data := makeBullishMarketData("NEARUSDT", 100.0, 99.6, 2.0, 120.0, 0.8)
	plantPivotHigh(data.TimeframeData["1h"].Klines, 42, 101.6)
	checks := computePrimaryChecks(data, "15m")
	room, _, ok := computeRoomAndSqueeze(data, checks, "long")
	if !ok {
		t.Fatal("expected roomOK=true when opposing swing pivots exist")
	}
	if math.Abs(room-0.80) > 1e-6 {
		t.Fatalf("nearest-barrier RoomATR = %.4f, want 0.80 (must not pick max high 10.00)", room)
	}

	// 2. Near-top continuity case: price = 99.80 below 100.0 swing high (ATR14 = 2.0 => 0.10 ATR).
	// Must report 0.10 ATR (continuous) and be rejected by Stage 2, NEVER jump to 4.00.
	nearTop := makeBullishMarketData("TOPUSDT", 99.80, 99.4, 2.0, 100.0, 0.8)
	// Remove the extra 4h pivot at htfHigh+atr15m so 100.0 is the sole ceiling!
	nearTop.TimeframeData["4h"].Klines = makeSyntheticBars(30, 88.0, 0.15, 1.5, 20000)
	plantPivotHigh(nearTop.TimeframeData["4h"].Klines, 15, 100.0)
	checksTop := computePrimaryChecks(nearTop, "15m")
	roomTop, _, okTop := computeRoomAndSqueeze(nearTop, checksTop, "long")
	if !okTop {
		t.Fatal("expected roomOK=true at 0.10 ATR below 100.0 swing pivot")
	}
	if math.Abs(roomTop-0.10) > 1e-6 {
		t.Fatalf("near-top (0.10 ATR below resistance) RoomATR = %.4f, want 0.10 (must NOT jump to 4.00)", roomTop)
	}

	// If price breaks above all pivots (100.5 > 100.0), room is unknown (ok=false),
	// never fabricated 4.00, and Stage 2 fails closed.
	aboveAll := makeBullishMarketData("ABOVEUSDT", 100.50, 99.8, 2.0, 100.0, 0.8)
	aboveAll.TimeframeData["4h"].Klines = makeSyntheticBars(30, 88.0, 0.15, 1.5, 20000)
	plantPivotHigh(aboveAll.TimeframeData["4h"].Klines, 15, 100.0)
	checksAbove := computePrimaryChecks(aboveAll, "15m")
	if r, _, okAbove := computeRoomAndSqueeze(aboveAll, checksAbove, "long"); okAbove {
		t.Fatalf("expected roomOK=false when no opposing pivot exists, got room=%.2f", r)
	}

	// 3. Short-side room: deep old low at 80.0 (10 ATR) + close support shelf at 99.0 (0.50 ATR).
	shortBlocked := makeDistributionShortMarketData("SHORTBLKUSDT", 100.0, 100.2, 2.0, 80.0)
	plantPivotLow(shortBlocked.TimeframeData["1h"].Klines, 40, 99.0)
	checksShort := computePrimaryChecks(shortBlocked, "15m")
	roomShort, _, okShort := computeRoomAndSqueeze(shortBlocked, checksShort, "short")
	if !okShort || math.Abs(roomShort-0.50) > 1e-6 {
		t.Fatalf("short nearest support RoomATR = (%.4f, %v), want (0.50, true)", roomShort, okShort)
	}

	// 4. Truncated prompt slice without FullKlines fails closed in Stage 2,
	// whereas FullKlines on prompt-truncated TimeframeSeriesData succeeds.
	trunc := makeBullishMarketData("TRUNCUSDT", 100.0, 99.6, 2.0, 108.0, 0.8)
	full1h := trunc.TimeframeData["1h"].Klines
	full4h := trunc.TimeframeData["4h"].Klines
	// Simulate compact prompt truncation (6 1h bars, 4 4h bars) WITHOUT FullKlines:
	trunc.TimeframeData["1h"].Klines = full1h[len(full1h)-6:]
	trunc.TimeframeData["4h"].Klines = full4h[len(full4h)-4:]
	checksTrunc := computePrimaryChecks(trunc, "15m")
	if _, _, okTrunc := computeRoomAndSqueeze(trunc, checksTrunc, "long"); okTrunc {
		t.Fatal("expected prompt-truncated 6/4-bar series without FullKlines to return roomOK=false")
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)
	ctxTrunc := &Context{
		CandidateCoins: []CandidateCoin{{Symbol: "TRUNCUSDT", BoardSide: "long"}},
		MarketDataMap:  map[string]*market.Data{"TRUNCUSDT": trunc},
	}
	applyP46Stage2Funnel(ctxTrunc, engine)
	if len(ctxTrunc.CandidateCoins) != 0 || ctxTrunc.CandidateDrops["TRUNCUSDT"] != "p46_room_unknown" {
		t.Fatalf("Stage 2 must fail closed on unknown room: survivors=%d drop=%q",
			len(ctxTrunc.CandidateCoins), ctxTrunc.CandidateDrops["TRUNCUSDT"])
	}

	// Now attach FullKlines (as market.calculateTimeframeSeries does) while keeping Klines at 6/4:
	trunc.TimeframeData["1h"].FullKlines = full1h
	trunc.TimeframeData["4h"].FullKlines = full4h
	roomFull, _, okFull := computeRoomAndSqueeze(trunc, checksTrunc, "long")
	if !okFull || math.Abs(roomFull-4.0) > 1e-6 {
		t.Fatalf("with FullKlines populated, expected (4.0, true), got (%.4f, %v)", roomFull, okFull)
	}
}

// Regression Test #3 (F-04 & F-05): Stage 1 -> Stage 2 integration under
// production flags for textbook pullbacks AND Stage 1 -> Stage 2 admission of
// an exhausted-rally distribution short.
func TestRegressionStage1ToStage2PullbacksAndDistributionShort(t *testing.T) {
	fPtr := func(v float64) *float64 { return &v }

	// Build a realistic market round:
	// - 3 parabolic top gainers (+32%..+42%)
	// - 12 textbook pullback coins (24h +5%..+16%, 1h -0.8%, CLV 0.70, $25M vol, $15M OI, +3% 1h OI)
	// - 60 background market coins (-6%..+3%, 1h -1.0%..+0.4%, +0% 1h OI)
	var universe []localdata.SymbolSnapshot
	p1h := make(map[string]float64)
	oi1h := make(map[string]float64)

	for i, gain := range []float64{42.0, 36.0, 32.0} {
		sym := "PUMP" + string(rune('A'+i)) + "USDT"
		universe = append(universe, localdata.SymbolSnapshot{
			Symbol: sym, LastPrice: 138, HighPrice: 140, LowPrice: 100,
			PriceChangePct: gain, QuoteVolume: 50_000_000, OpenInterestVal: fPtr(25_000_000),
			FundingRate: 0.0006,
		})
		p1h[sym] = 6.0
		oi1h[sym] = 8.0
	}

	var pullbackSyms []string
	for i := 0; i < 12; i++ {
		sym := "PULL" + string(rune('A'+i)) + "USDT"
		pullbackSyms = append(pullbackSyms, sym)
		gain24 := 5.0 + float64(i) // +5% .. +16%
		// Low=100, High=110, Last=107 => CLV = 0.70
		universe = append(universe, localdata.SymbolSnapshot{
			Symbol: sym, LastPrice: 107.0, HighPrice: 110.0, LowPrice: 100.0,
			PriceChangePct: gain24, QuoteVolume: 25_000_000, OpenInterestVal: fPtr(15_000_000),
			FundingRate: 0.0001,
		})
		p1h[sym] = -0.8
		oi1h[sym] = 3.0
	}

	for i := 0; i < 60; i++ {
		sym := "BG" + string(rune('A'+(i/26))) + string(rune('A'+(i%26))) + "USDT"
		gain24 := -6.0 + float64(i)*0.15 // -6.0% .. +2.85%
		universe = append(universe, localdata.SymbolSnapshot{
			Symbol: sym, LastPrice: 100.0, HighPrice: 103.0, LowPrice: 97.0,
			PriceChangePct: gain24, QuoteVolume: 18_000_000, OpenInterestVal: fPtr(12_000_000),
			FundingRate: 0.0001,
		})
		p1h[sym] = -0.5
		oi1h[sym] = 0.0
	}

	// Production flags from stage1-config-export.json with FunnelMode=true:
	prodParams := localdata.SelectionParams{
		Direction:         localdata.DirectionLongOnly,
		IncludePatterns:   []string{localdata.PatternTrendContinuation, localdata.PatternStrongBreakout},
		ExcludeTopGainer:  true,
		ExcludeOverheated: true,
		Tiered:            true,
		FunnelMode:        true,
	}
	stage1Longs := localdata.SelectFromSnapshots(universe, p1h, oi1h, prodParams, 35)
	if len(stage1Longs) == 0 {
		t.Fatal("F-04 regression: 12 textbook pullback coins under production flags returned 0 Stage-1 survivors")
	}

	// Feed Stage-1 pullback survivors into Stage 2 alongside a Stage-1 distribution short!
	distSnap := append([]localdata.SymbolSnapshot{}, universe...)
	distSnap = append(distSnap, localdata.SymbolSnapshot{
		Symbol: "DISTSHORTUSDT", LastPrice: 113.0, HighPrice: 120.0, LowPrice: 100.0,
		PriceChangePct: 15.0, QuoteVolume: 40_000_000, OpenInterestVal: fPtr(20_000_000),
		FundingRate: 0.0002,
	})
	p1h["DISTSHORTUSDT"] = -2.1
	oi1h["DISTSHORTUSDT"] = -2.5

	splitStage1 := localdata.SelectFromSnapshots(distSnap, p1h, oi1h, localdata.SelectionParams{
		Direction:  localdata.DirectionLongShortSplit,
		FunnelMode: true,
	}, 10)
	foundDistShort := false
	for _, c := range splitStage1 {
		if c.Symbol == "DISTSHORTUSDT" && c.Side == "short" {
			foundDistShort = true
		}
	}
	if !foundDistShort {
		t.Fatalf("expected DISTSHORTUSDT selected by Stage 1 as short, got %+v", splitStage1)
	}

	// Run Stage 2 on the Stage-1 pullback survivors + DISTSHORTUSDT.
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 6
	cfg.CoinSource.AI500FunnelMinRoomATR = 2.5
	cfg.CoinSource.AI500FunnelBTCRegimeGate = true
	engine := NewStrategyEngine(&cfg)

	ctx := &Context{
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT": makeBullishMarketData("BTCUSDT", 90000, 89900, 300, 92000, 0.8),
		},
	}
	for _, c := range stage1Longs {
		ctx.CandidateCoins = append(ctx.CandidateCoins, CandidateCoin{
			Symbol: c.Symbol, Sources: []string{"ai500"}, PatternTags: c.Tags, BoardSide: c.Side,
		})
		ctx.MarketDataMap[c.Symbol] = makeBullishMarketData(c.Symbol, 107.0, 106.7, 1.5, 113.0, 0.8)
	}
	ctx.CandidateCoins = append(ctx.CandidateCoins, CandidateCoin{
		Symbol: "DISTSHORTUSDT", Sources: []string{"ai500"}, BoardSide: "short",
	})
	ctx.MarketDataMap["DISTSHORTUSDT"] = makeDistributionShortMarketData("DISTSHORTUSDT", 113.0, 113.3, 1.5, 106.0)

	applyP46Stage2Funnel(ctx, engine)

	var keptLongs, keptDistShort int
	for _, c := range ctx.CandidateCoins {
		if c.Symbol == "DISTSHORTUSDT" {
			keptDistShort++
		} else if c.BoardSide == "long" {
			keptLongs++
		}
	}
	if keptLongs == 0 {
		t.Fatalf("expected Stage-1 pullback survivors to survive Stage 2, got %+v (drops=%+v)", ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if keptDistShort != 1 {
		t.Fatalf("F-05 regression: expected DISTSHORTUSDT to pass Stage-2 HTF distribution check, drops=%+v", ctx.CandidateDrops)
	}
}

// F-09 regression: populateFunnelQuantData queries QuantData ONLY for
// post-Stage-2 surviving candidates (skipping Stage-2-dropped symbols).
func TestPopulateFunnelQuantDataSkipsDroppedStage1Coins(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oi := 20_000_000.0
	repo := &mixedTestRepo{
		batches: [][]store.MarketSnapshot{
			{
				{CapturedAt: now.Add(-time.Hour), Symbol: "GOOD1USDT", LastPrice: 99.0, QuoteVolume: 30_000_000, OpenInterest: &oi, OpenInterestVal: &oi},
				{CapturedAt: now.Add(-time.Hour), Symbol: "EXTUSDT", LastPrice: 100.0, QuoteVolume: 30_000_000, OpenInterest: &oi, OpenInterestVal: &oi},
			},
			{
				{CapturedAt: now, Symbol: "GOOD1USDT", LastPrice: 100.4, QuoteVolume: 30_000_000, OpenInterest: &oi, OpenInterestVal: &oi},
				{CapturedAt: now, Symbol: "EXTUSDT", LastPrice: 103.0, QuoteVolume: 30_000_000, OpenInterest: &oi, OpenInterestVal: &oi},
			},
		},
	}
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.CoinSource.SourceType = "ai500"
	cfg.CoinSource.UseAI500 = true
	cfg.CoinSource.UseHyperMain = false
	cfg.CoinSource.UseHyperAll = false
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.Indicators.EnableQuantData = true
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 2
	cfg.CoinSource.AI500FunnelMinRoomATR = 2.5
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false

	engine := &StrategyEngine{
		config: &cfg,
		board:  localdata.NewProvider(repo),
	}
	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "GOOD1USDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "EXTUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"GOOD1USDT": makeBullishMarketData("GOOD1USDT", 100.4, 100.0, 2.0, 108.4, 0.7),
			"EXTUSDT":   makeBullishMarketData("EXTUSDT", 103.0, 100.0, 2.0, 112.0, 0.7),
		},
	}

	applyP46Stage2Funnel(ctx, engine)
	populateFunnelQuantData(ctx, engine)

	if _, ok := ctx.QuantDataMap["GOOD1USDT"]; !ok {
		t.Fatalf("expected post-Stage-2 survivor GOOD1USDT in QuantDataMap, got %+v", ctx.QuantDataMap)
	}
	if _, ok := ctx.QuantDataMap["EXTUSDT"]; ok {
		t.Fatalf("expected Stage-2-dropped EXTUSDT omitted from QuantDataMap, got %+v", ctx.QuantDataMap)
	}
}
