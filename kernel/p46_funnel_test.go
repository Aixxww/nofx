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

	// 2. HTF bearish (4h & 1h price < EMA20 < EMA50) enters consolidated caution
	// mode (AllowLong remains true while CautionLong tightens Stage-2 criteria).
	btcBear := makeBullishMarketData("BTCUSDT", 90000, 90200, 300, 92000, 1.0)
	btcBear.TimeframeData["1h"].EMA20Values = []float64{91000}
	btcBear.TimeframeData["1h"].EMA50Values = []float64{92000}
	btcBear.TimeframeData["4h"].EMA20Values = []float64{91500}
	btcBear.TimeframeData["4h"].EMA50Values = []float64{93000}
	res = evaluateBTCRegime(btcBear)
	if !res.AllowLong || !res.CautionLong || res.Reason != "btc_htf_bearish" {
		t.Fatalf("expected btc_htf_bearish to set CautionLong without unconditional hard block, got %+v", res)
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
	// Round 2: VolRatio in [1.0, 1.5) with DistATR=+0.70 (inside [0.60, 1.10] plateau)
	// and high room (4.30 ATR / 2.87R) is healthy advance, NOT dropped as p46_chasing_vol,
	// and ranks #1 ahead of GOOD1USDT (DistATR=+0.20, room 4.00 ATR).
	advancing := makeBullishMarketData("CHASEUSDT", 101.4, 100.0, 2.0, 110.0, 1.2)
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
			"CHASEUSDT":   advancing,
			"BTCUSDT":     btc,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	if len(ctx.CandidateCoins) != 2 {
		t.Fatalf("expected 2 survivors, got %d (%+v)", len(ctx.CandidateCoins), ctx.CandidateCoins)
	}
	if ctx.CandidateCoins[0].Symbol != "CHASEUSDT" {
		t.Fatalf("expected CHASEUSDT (healthy [1.0,1.5) vol + [0.6,1.1] ATR plateau + 4.3 ATR room) ranked #1, got %s", ctx.CandidateCoins[0].Symbol)
	}
	if ctx.CandidateCoins[1].Symbol != "GOOD1USDT" {
		t.Fatalf("expected GOOD1USDT ranked #2, got %s", ctx.CandidateCoins[1].Symbol)
	}
	if ctx.CandidateDrops["LOWROOMUSDT"] != "p46_low_room_atr" {
		t.Fatalf("LOWROOMUSDT drop = %q, want p46_low_room_atr", ctx.CandidateDrops["LOWROOMUSDT"])
	}
	if ctx.CandidateDrops["EXTUSDT"] != "p46_extension" {
		t.Fatalf("EXTUSDT drop = %q, want p46_extension", ctx.CandidateDrops["EXTUSDT"])
	}
	if ctx.CandidateDrops["GOOD2USDT"] != "p46_rank_cutoff" {
		t.Fatalf("GOOD2USDT drop = %q, want p46_rank_cutoff", ctx.CandidateDrops["GOOD2USDT"])
	}
	if ctx.CandidateDrops["GOOD3USDT"] != "p46_rank_cutoff" {
		t.Fatalf("GOOD3USDT drop = %q, want p46_rank_cutoff", ctx.CandidateDrops["GOOD3USDT"])
	}

	// F-08: dropped candidates must be pruned from MarketDataMap while BTCUSDT
	// remains for the top BTC market line, and "## Candidate Coins (2 coins)"
	// must match the 2 listed coins.
	for _, dropped := range []string{"GOOD2USDT", "GOOD3USDT", "LOWROOMUSDT", "EXTUSDT"} {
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
	room, _, unbounded, ok := computeRoomAndSqueeze(data, checks, "long")
	if !ok || unbounded {
		t.Fatalf("expected roomOK=true, unbounded=false when opposing swing pivots exist, got ok=%v unbounded=%v", ok, unbounded)
	}
	if math.Abs(room-0.80) > 1e-6 {
		t.Fatalf("nearest-barrier RoomATR = %.4f, want 0.80 (must not pick max high 10.00)", room)
	}

	// 2. Near-top continuity case: price = 99.80 below 100.0 swing high (ATR14 = 2.0 => 0.10 ATR).
	// Must report 0.10 ATR (continuous, unbounded=false) and be rejected by Stage 2, NEVER jump to blue-sky.
	nearTop := makeBullishMarketData("TOPUSDT", 99.80, 99.4, 2.0, 100.0, 0.8)
	// Remove the extra 4h pivot at htfHigh+atr15m so 100.0 is the sole ceiling!
	nearTop.TimeframeData["4h"].Klines = makeSyntheticBars(30, 88.0, 0.15, 1.5, 20000)
	plantPivotHigh(nearTop.TimeframeData["4h"].Klines, 15, 100.0)
	checksTop := computePrimaryChecks(nearTop, "15m")
	roomTop, _, unboundedTop, okTop := computeRoomAndSqueeze(nearTop, checksTop, "long")
	if !okTop || unboundedTop {
		t.Fatalf("expected roomOK=true, unbounded=false at 0.10 ATR below 100.0 swing pivot, got ok=%v unbounded=%v", okTop, unboundedTop)
	}
	if math.Abs(roomTop-0.10) > 1e-6 {
		t.Fatalf("near-top (0.10 ATR below resistance) RoomATR = %.4f, want 0.10 (must NOT jump to 4.00)", roomTop)
	}

	// Round 2 Defect 1 fix: once price breaks strictly above all pivots in the
	// full 48x1h & 24x4h lookback (100.50 > 100.0), room is genuinely unobstructed
	// (ok=true, unbounded=true, room=+Inf) rather than misclassified as missing data.
	aboveAll := makeBullishMarketData("ABOVEUSDT", 100.50, 99.8, 2.0, 100.0, 0.8)
	aboveAll.TimeframeData["4h"].Klines = makeSyntheticBars(30, 88.0, 0.15, 1.5, 20000)
	plantPivotHigh(aboveAll.TimeframeData["4h"].Klines, 15, 100.0)
	checksAbove := computePrimaryChecks(aboveAll, "15m")
	if r, _, unboundedAbove, okAbove := computeRoomAndSqueeze(aboveAll, checksAbove, "long"); !okAbove || !unboundedAbove || !math.IsInf(r, 1) {
		t.Fatalf("expected ok=true, unbounded=true, room=+Inf when sufficient bars exist and price clears all pivots, got (%.2f, unbounded=%v, ok=%v)",
			r, unboundedAbove, okAbove)
	}

	// 3. Short-side room: deep old low at 80.0 (10 ATR) + close support shelf at 99.0 (0.50 ATR).
	shortBlocked := makeDistributionShortMarketData("SHORTBLKUSDT", 100.0, 100.2, 2.0, 80.0)
	plantPivotLow(shortBlocked.TimeframeData["1h"].Klines, 40, 99.0)
	checksShort := computePrimaryChecks(shortBlocked, "15m")
	roomShort, _, unboundedShort, okShort := computeRoomAndSqueeze(shortBlocked, checksShort, "short")
	if !okShort || unboundedShort || math.Abs(roomShort-0.50) > 1e-6 {
		t.Fatalf("short nearest support RoomATR = (%.4f, unbounded=%v, ok=%v), want (0.50, false, true)", roomShort, unboundedShort, okShort)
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
	if _, _, unboundedTrunc, okTrunc := computeRoomAndSqueeze(trunc, checksTrunc, "long"); okTrunc || unboundedTrunc {
		t.Fatalf("expected prompt-truncated 6/4-bar series without FullKlines to return roomOK=false, got unbounded=%v ok=%v", unboundedTrunc, okTrunc)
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
	roomFull, _, unboundedFull, okFull := computeRoomAndSqueeze(trunc, checksTrunc, "long")
	if !okFull || unboundedFull || math.Abs(roomFull-4.0) > 1e-6 {
		t.Fatalf("with FullKlines populated, expected (4.0, false, true), got (%.4f, %v, %v)", roomFull, unboundedFull, okFull)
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

func TestHTFAlignmentHardDropOnlyOnDualCounterAndRanksPartialAlignment(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 10
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)

	// Identical primary-TF geometry (price=100.3, ema20=100.0 => DistATR=+0.15,
	// roomATR=4.00, stopATR=1.50, VolRatio=0.75) across 5 long HTF states:
	dualAligned := makeBullishMarketData("DUALUSDT", 100.3, 100.0, 2.0, 108.3, 0.75)

	pullback1h := makeBullishMarketData("PULL1HUSDT", 100.3, 100.0, 2.0, 108.3, 0.75)
	// 4h full bullish; 1h EMA20 > EMA50 intact uptrend with price dipping below 1h EMA20.
	pullback1h.TimeframeData["1h"].EMA20Values = []float64{100.8}
	pullback1h.TimeframeData["1h"].EMA50Values = []float64{98.5}

	recovery4h := makeBullishMarketData("REC4HUSDT", 100.3, 100.0, 2.0, 108.3, 0.75)
	// 1h full bullish; 4h early recovery (price > 4h EMA20, lagging 4h EMA20 < 4h EMA50).
	recovery4h.TimeframeData["4h"].EMA20Values = []float64{99.0}
	recovery4h.TimeframeData["4h"].EMA50Values = []float64{101.5}

	counter4h := makeBullishMarketData("CNT4HUSDT", 100.3, 100.0, 2.0, 108.3, 0.75)
	// 1h full bullish; 4h bearish (price < 4h EMA20 < 4h EMA50).
	counter4h.TimeframeData["4h"].EMA20Values = []float64{102.0}
	counter4h.TimeframeData["4h"].EMA50Values = []float64{104.0}

	dualBearLong := makeBullishMarketData("DUALBEARUSDT", 100.3, 100.0, 2.0, 108.3, 0.75)
	// Both 1h and 4h bearish (price < EMA20 < EMA50) -> hard drop!
	dualBearLong.TimeframeData["1h"].EMA20Values = []float64{101.5}
	dualBearLong.TimeframeData["1h"].EMA50Values = []float64{103.0}
	dualBearLong.TimeframeData["4h"].EMA20Values = []float64{102.0}
	dualBearLong.TimeframeData["4h"].EMA50Values = []float64{104.0}

	// Symmetric short dual-bullish (both 1h and 4h price > EMA20 > EMA50) -> hard drop!
	dualBullShort := makeDistributionShortMarketData("DUALBULLSHORTUSDT", 100.0, 100.3, 2.0, 92.0)
	dualBullShort.TimeframeData["1h"].EMA20Values = []float64{98.5}
	dualBullShort.TimeframeData["1h"].EMA50Values = []float64{96.0}
	dualBullShort.TimeframeData["4h"].EMA20Values = []float64{98.0}
	dualBullShort.TimeframeData["4h"].EMA50Values = []float64{95.0}

	ctx := &Context{
		// Insert in reverse quality order to verify HTF score drives ranking.
		CandidateCoins: []CandidateCoin{
			{Symbol: "DUALBEARUSDT", BoardSide: "long"},
			{Symbol: "DUALBULLSHORTUSDT", BoardSide: "short"},
			{Symbol: "CNT4HUSDT", BoardSide: "long"},
			{Symbol: "REC4HUSDT", BoardSide: "long"},
			{Symbol: "PULL1HUSDT", BoardSide: "long"},
			{Symbol: "DUALUSDT", BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"DUALUSDT":          dualAligned,
			"PULL1HUSDT":        pullback1h,
			"REC4HUSDT":         recovery4h,
			"CNT4HUSDT":         counter4h,
			"DUALBEARUSDT":      dualBearLong,
			"DUALBULLSHORTUSDT": dualBullShort,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	if ctx.CandidateDrops["DUALBEARUSDT"] != "p46_htf_misaligned" {
		t.Fatalf("DUALBEARUSDT drop = %q, want p46_htf_misaligned", ctx.CandidateDrops["DUALBEARUSDT"])
	}
	if ctx.CandidateDrops["DUALBULLSHORTUSDT"] != "p46_htf_misaligned" {
		t.Fatalf("DUALBULLSHORTUSDT drop = %q, want p46_htf_misaligned", ctx.CandidateDrops["DUALBULLSHORTUSDT"])
	}

	wantOrder := []string{"DUALUSDT", "PULL1HUSDT", "REC4HUSDT", "CNT4HUSDT"}
	if len(ctx.CandidateCoins) != len(wantOrder) {
		t.Fatalf("survivors = %+v, want %v (drops=%+v)", ctx.CandidateCoins, wantOrder, ctx.CandidateDrops)
	}
	for i, want := range wantOrder {
		if ctx.CandidateCoins[i].Symbol != want {
			t.Fatalf("rank #%d = %s, want %s (full order: %+v)", i+1, ctx.CandidateCoins[i].Symbol, want, ctx.CandidateCoins)
		}
	}
}

func TestBTCRegimeConsolidationTightensCautionInsteadOfHardWipeout(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 6
	cfg.CoinSource.AI500FunnelBTCRegimeGate = true
	engine := NewStrategyEngine(&cfg)

	// BTC in 1h + 4h bearish alignment (no 15m flash dump).
	btcBear := makeBullishMarketData("BTCUSDT", 90000, 90100, 300, 92000, 1.0)
	btcBear.TimeframeData["1h"].EMA20Values = []float64{91000}
	btcBear.TimeframeData["1h"].EMA50Values = []float64{92000}
	btcBear.TimeframeData["4h"].EMA20Values = []float64{91500}
	btcBear.TimeframeData["4h"].EMA50Values = []float64{93000}

	// 1. Strong decoupled leader: 1h+4h aligned, roomATR=3.50 (>= 1.50 caution), roomR=2.33 (>= 1.20 caution), score >> 55.
	decoupledLong := makeBullishMarketData("LEADERUSDT", 100.3, 100.0, 2.0, 107.3, 0.75)

	// 2. Counter-4h bounce: passes base gates (1h aligned, 4h bearish, roomATR=3.50), but blocked under BTC bearish caution.
	lagging4hLong := makeBullishMarketData("LAG4HUSDT", 100.3, 100.0, 2.0, 107.3, 0.75)
	lagging4hLong.TimeframeData["4h"].EMA20Values = []float64{102.0}
	lagging4hLong.TimeframeData["4h"].EMA50Values = []float64{104.0}

	// 3. Marginal room setup: roomATR=1.40, stopATR=0.95 => roomR=1.47R (passes base 1.25 ATR / 1.35R, fails +20% caution 1.50 ATR / 1.62R).
	marginalRoomLong := makeBullishMarketData("MARGROOMUSDT", 100.3, 100.0, 2.0, 103.1, 0.75)
	plantPivotLow(marginalRoomLong.TimeframeData["15m"].Klines, len(marginalRoomLong.TimeframeData["15m"].Klines)-5, 100.3-0.95*2.0)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "LEADERUSDT", BoardSide: "long"},
			{Symbol: "LAG4HUSDT", BoardSide: "long"},
			{Symbol: "MARGROOMUSDT", BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":      btcBear,
			"LEADERUSDT":   decoupledLong,
			"LAG4HUSDT":    lagging4hLong,
			"MARGROOMUSDT": marginalRoomLong,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	if len(ctx.CandidateCoins) != 1 || ctx.CandidateCoins[0].Symbol != "LEADERUSDT" {
		t.Fatalf("expected only decoupled LEADERUSDT to survive BTC HTF bearish caution, got %+v (drops=%+v)",
			ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if ctx.CandidateDrops["LAG4HUSDT"] != "p46_btc_regime_btc_htf_bearish" {
		t.Fatalf("LAG4HUSDT drop = %q, want p46_btc_regime_btc_htf_bearish", ctx.CandidateDrops["LAG4HUSDT"])
	}
	if ctx.CandidateDrops["MARGROOMUSDT"] != "p46_btc_regime_btc_htf_bearish" {
		t.Fatalf("MARGROOMUSDT drop = %q, want p46_btc_regime_btc_htf_bearish", ctx.CandidateDrops["MARGROOMUSDT"])
	}

	// Symmetric short caution under BTC HTF bull surge (4h+1h bullish + 1h change >= +1.0%).
	btcSurge := makeBullishMarketData("BTCUSDT", 90000, 89800, 300, 94000, 0.9)
	btcSurge.PriceChange1h = 1.4
	regSurge := evaluateBTCRegime(btcSurge)
	if !regSurge.AllowShort || !regSurge.CautionShort || regSurge.Reason != "btc_htf_bull_surge" {
		t.Fatalf("expected btc_htf_bull_surge CautionShort, got %+v", regSurge)
	}

	decoupledShort := makeDistributionShortMarketData("LEADSHORTUSDT", 100.0, 100.3, 2.0, 92.0)
	// Give LEADSHORTUSDT full 1h & 4h bearish alignment (true relative weakness vs BTC surge).
	decoupledShort.TimeframeData["1h"].EMA20Values = []float64{101.5}
	decoupledShort.TimeframeData["1h"].EMA50Values = []float64{103.5}
	decoupledShort.TimeframeData["4h"].EMA20Values = []float64{102.0}
	decoupledShort.TimeframeData["4h"].EMA50Values = []float64{105.0}

	// Early rollover short with bullish 4h (Counter4h=true) is blocked under BTC bull surge caution.
	counter4hShort := makeDistributionShortMarketData("CNTSHORTUSDT", 100.0, 100.3, 2.0, 92.0)

	ctxShort := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "LEADSHORTUSDT", BoardSide: "short"},
			{Symbol: "CNTSHORTUSDT", BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":       btcSurge,
			"LEADSHORTUSDT": decoupledShort,
			"CNTSHORTUSDT":  counter4hShort,
		},
	}
	applyP46Stage2Funnel(ctxShort, engine)
	if len(ctxShort.CandidateCoins) != 1 || ctxShort.CandidateCoins[0].Symbol != "LEADSHORTUSDT" {
		t.Fatalf("expected only decoupled LEADSHORTUSDT to survive BTC bull surge caution, got %+v (drops=%+v)",
			ctxShort.CandidateCoins, ctxShort.CandidateDrops)
	}
	if ctxShort.CandidateDrops["CNTSHORTUSDT"] != "p46_btc_regime_btc_htf_bull_surge" {
		t.Fatalf("CNTSHORTUSDT drop = %q, want p46_btc_regime_btc_htf_bull_surge", ctxShort.CandidateDrops["CNTSHORTUSDT"])
	}
}

func TestRoomToRunDualRAndATRGates(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 6
	cfg.CoinSource.AI500FunnelMinRoomATR = 0 // exercise new 1.25 ATR + 1.00R default
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)

	_, _, minRoomATR := resolveP46FunnelLimits(cfg.CoinSource)
	if math.Abs(minRoomATR-1.25) > 1e-9 {
		t.Fatalf("default minRoomATR = %.2f, want 1.25", minRoomATR)
	}

	// 1. Tight compressed pullback: ATR=2.0, stopATR=0.90 (SwingLow=98.5), roomATR=1.60 (htfHigh=103.5) => roomR=1.78R.
	// Previously rejected by roomATR < 2.5; now survives (>= 1.25 ATR and >= 1.00R).
	tightStop := makeBullishMarketData("TIGHTROKUSDT", 100.3, 100.0, 2.0, 103.5, 0.75)
	plantPivotLow(tightStop.TimeframeData["15m"].Klines, len(tightStop.TimeframeData["15m"].Klines)-5, 98.5)

	// 2. Wide structural stop with sub-1R room: ATR=2.0, stopATR=2.40 (SwingLow=95.5), roomATR=1.90 (htfHigh=104.1) => roomR=0.79R < 1.00R.
	// Passes 1.25 ATR floor, but must be rejected because overhead pivot caps trade below +1.0R.
	wideStopSub1R := makeBullishMarketData("WIDESUB1RUSDT", 100.3, 100.0, 2.0, 104.1, 0.75)
	plantPivotLow(wideStopSub1R.TimeframeData["15m"].Klines, len(wideStopSub1R.TimeframeData["15m"].Klines)-5, 95.5)

	// 3. Micro-stop right beneath resistance: ATR=2.0, stopATR=0.40 (SwingLow=99.5), roomATR=0.90 (htfHigh=102.1) => roomR=2.25R,
	// but fails absolute 1.25 ATR volatility floor.
	microStop := makeBullishMarketData("MICROSTOPUSDT", 100.3, 100.0, 2.0, 102.1, 0.75)
	plantPivotLow(microStop.TimeframeData["15m"].Klines, len(microStop.TimeframeData["15m"].Klines)-5, 99.5)

	// 4. Round 2 Defect 3 (p46DefaultMinRoomR = 1.35): ATR=2.0, stopATR=1.50 (SwingLow=97.3),
	// roomATR=1.80 (htfHigh=103.9) => roomR=1.20R (passed old 1.00R floor, now rejected by 1.35R floor).
	sub135RLong := makeBullishMarketData("SUB135RUSDT", 100.3, 100.0, 2.0, 103.9, 1.1)
	plantPivotLow(sub135RLong.TimeframeData["15m"].Klines, len(sub135RLong.TimeframeData["15m"].Klines)-5, 97.3)

	// 5. Symmetric short sub-1.35R rejection: ATR=2.0, stopATR=1.50 (SwingHigh=103.0),
	// roomATR=1.80 (htfSupportLow=96.4) => roomR=1.20R < 1.35R.
	sub135RShort := makeDistributionShortMarketData("SHORTSUB135RUSDT", 100.0, 100.3, 2.0, 96.4)
	plantPivotHigh(sub135RShort.TimeframeData["15m"].Klines, len(sub135RShort.TimeframeData["15m"].Klines)-5, 103.0)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "TIGHTROKUSDT", BoardSide: "long"},
			{Symbol: "WIDESUB1RUSDT", BoardSide: "long"},
			{Symbol: "MICROSTOPUSDT", BoardSide: "long"},
			{Symbol: "SUB135RUSDT", BoardSide: "long"},
			{Symbol: "SHORTSUB135RUSDT", BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"TIGHTROKUSDT":     tightStop,
			"WIDESUB1RUSDT":    wideStopSub1R,
			"MICROSTOPUSDT":    microStop,
			"SUB135RUSDT":      sub135RLong,
			"SHORTSUB135RUSDT": sub135RShort,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	if len(ctx.CandidateCoins) != 1 || ctx.CandidateCoins[0].Symbol != "TIGHTROKUSDT" {
		t.Fatalf("expected only TIGHTROKUSDT to survive dual ATR+1.35R room gate, got %+v (drops=%+v)",
			ctx.CandidateCoins, ctx.CandidateDrops)
	}
	for _, sym := range []string{"WIDESUB1RUSDT", "MICROSTOPUSDT", "SUB135RUSDT", "SHORTSUB135RUSDT"} {
		if ctx.CandidateDrops[sym] != "p46_low_room_atr" {
			t.Fatalf("%s drop = %q, want p46_low_room_atr", sym, ctx.CandidateDrops[sym])
		}
	}
}

func TestSymmetricStage1ConsistentExtensionAndShortChasingVol(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 10
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)

	// Longs: [-0.80, +1.35] corridor; Round 2 admits healthy [1.0, 1.5) volume inside corridor
	deepPullLong := makeBullishMarketData("DEEPPULLUSDT", 98.56, 100.0, 2.0, 106.0, 0.8)  // DistATR = -0.72 (survives)
	driftLong := makeBullishMarketData("DRIFTLONGUSDT", 102.50, 100.0, 2.0, 109.0, 0.8)   // DistATR = +1.25, VolRatio=0.8 (survives)
	chaseLong := makeBullishMarketData("CHASELONG2USDT", 102.50, 100.0, 2.0, 109.0, 1.2)  // DistATR = +1.25, VolRatio=1.2 (Round 2: survives!)
	overExtLong := makeBullishMarketData("OVEREXTLUSDT", 102.90, 100.0, 2.0, 110.0, 0.8)  // DistATR = +1.45 (p46_extension)

	// Shorts: symmetric [-1.35, +0.80] corridor; Round 2 admits healthy [1.0, 1.5) volume on shorts too
	driftShort := makeDistributionShortMarketData("DRIFTSHORTUSDT", 97.50, 100.0, 2.0, 90.0)  // DistATR = -1.25, VolRatio=0.75 (survives)
	bounceShort := makeDistributionShortMarketData("BOUNCESHORTUSDT", 101.44, 100.0, 2.0, 92.0) // DistATR = +0.72 (survives)
	chaseShort := makeDistributionShortMarketData("CHASESHORTUSDT", 97.50, 100.0, 2.0, 90.0)
	chaseShort.TimeframeData["15m"].Klines[len(chaseShort.TimeframeData["15m"].Klines)-2].Volume = 1000 * 1.25 // VolRatio=1.25, DistATR=-1.25 (Round 2: survives!)
	overExtShort := makeDistributionShortMarketData("OVEREXTSUSDT", 97.10, 100.0, 2.0, 89.0) // DistATR = -1.45 (p46_extension)

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "DEEPPULLUSDT", BoardSide: "long"},
			{Symbol: "DRIFTLONGUSDT", BoardSide: "long"},
			{Symbol: "CHASELONG2USDT", BoardSide: "long"},
			{Symbol: "OVEREXTLUSDT", BoardSide: "long"},
			{Symbol: "DRIFTSHORTUSDT", BoardSide: "short"},
			{Symbol: "BOUNCESHORTUSDT", BoardSide: "short"},
			{Symbol: "CHASESHORTUSDT", BoardSide: "short"},
			{Symbol: "OVEREXTSUSDT", BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"DEEPPULLUSDT":    deepPullLong,
			"DRIFTLONGUSDT":   driftLong,
			"CHASELONG2USDT":  chaseLong,
			"OVEREXTLUSDT":    overExtLong,
			"DRIFTSHORTUSDT":  driftShort,
			"BOUNCESHORTUSDT": bounceShort,
			"CHASESHORTUSDT":  chaseShort,
			"OVEREXTSUSDT":    overExtShort,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	kept := make(map[string]bool)
	for _, c := range ctx.CandidateCoins {
		kept[c.Symbol] = true
	}
	for _, wantKept := range []string{"DEEPPULLUSDT", "DRIFTLONGUSDT", "CHASELONG2USDT", "DRIFTSHORTUSDT", "BOUNCESHORTUSDT", "CHASESHORTUSDT"} {
		if !kept[wantKept] {
			t.Fatalf("expected %s to survive symmetric Stage-2 corridor without chasing-vol hard kill, drops=%+v", wantKept, ctx.CandidateDrops)
		}
	}
	if ctx.CandidateDrops["OVEREXTLUSDT"] != "p46_extension" {
		t.Fatalf("OVEREXTLUSDT drop = %q, want p46_extension", ctx.CandidateDrops["OVEREXTLUSDT"])
	}
	if ctx.CandidateDrops["OVEREXTSUSDT"] != "p46_extension" {
		t.Fatalf("OVEREXTSUSDT drop = %q, want p46_extension", ctx.CandidateDrops["OVEREXTSUSDT"])
	}
}

func TestRound2BlueSkyUnboundedRoomLongAndShort(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 10
	cfg.CoinSource.AI500FunnelBTCRegimeGate = true
	engine := NewStrategyEngine(&cfg)

	// BTC in HTF bearish caution to verify unbounded long leader also clears Step 5 caution room check!
	btcBear := makeBullishMarketData("BTCUSDT", 90000, 90100, 300, 92000, 1.0)
	btcBear.TimeframeData["1h"].EMA20Values = []float64{91000}
	btcBear.TimeframeData["1h"].EMA50Values = []float64{92000}
	btcBear.TimeframeData["4h"].EMA20Values = []float64{91500}
	btcBear.TimeframeData["4h"].EMA50Values = []float64{93000}

	// 1. Long blue-sky breakout: >=48 completed 1h & >=24 completed 4h bars, all highs strictly < CurrentPrice (101.6).
	blueSkyLong := makeBullishMarketData("BLUELONGUSDT", 101.6, 100.0, 2.0, 99.0, 1.3)
	blueSkyLong.TimeframeData["1h"].Klines = makeSyntheticBars(55, 92.0, 0.08, 1.0, 5000) // max high < 97.5 < 101.6
	blueSkyLong.TimeframeData["4h"].Klines = makeSyntheticBars(30, 88.0, 0.15, 1.2, 20000) // max high < 93.5 < 101.6

	// 2. Otherwise-identical bounded long (roomATR=2.0, stopATR=1.5 => roomR=1.33.. give it roomATR=2.8, stopATR=1.5 => roomR=1.87 >= 1.62 caution).
	boundedLong := makeBullishMarketData("BNDLONGUSDT", 101.6, 100.0, 2.0, 107.2, 1.3)

	// 3. Short blue-sky breakdown: >=48 completed 1h & >=24 completed 4h bars, all lows strictly > CurrentPrice (98.4).
	blueSkyShort := makeDistributionShortMarketData("BLUESHORTUSDT", 98.4, 100.0, 2.0, 101.0)
	blueSkyShort.TimeframeData["1h"].Klines = makeSyntheticBars(55, 108.0, -0.08, 1.0, 5000) // min low > 102.5 > 98.4
	blueSkyShort.TimeframeData["4h"].Klines = makeSyntheticBars(30, 112.0, -0.15, 1.2, 20000) // min low > 106.5 > 98.4

	// 4. Insufficient 1h bars (<48 completed) with no pivots must STILL fail closed as p46_room_unknown.
	shortHist := makeBullishMarketData("SHORTHISTUSDT", 101.6, 100.0, 2.0, 99.0, 1.3)
	shortHist.TimeframeData["1h"].Klines = makeSyntheticBars(40, 92.0, 0.08, 1.0, 5000) // 39 completed < 48

	ctx := &Context{
		CurrentTime: "2026-12-10 18:00:00 UTC",
		Account:     AccountInfo{TotalEquity: 1000, AvailableBalance: 1000},
		// Insert boundedLong ahead of blueSkyLong to verify unbounded max roomScore (30) outranks bounded roomScore.
		CandidateCoins: []CandidateCoin{
			{Symbol: "BNDLONGUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "BLUELONGUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
			{Symbol: "BLUESHORTUSDT", Sources: []string{"ai500"}, BoardSide: "short"},
			{Symbol: "SHORTHISTUSDT", Sources: []string{"ai500"}, BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"BTCUSDT":       btcBear,
			"BNDLONGUSDT":   boundedLong,
			"BLUELONGUSDT":  blueSkyLong,
			"BLUESHORTUSDT": blueSkyShort,
			"SHORTHISTUSDT": shortHist,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	if ctx.CandidateDrops["SHORTHISTUSDT"] != "p46_room_unknown" {
		t.Fatalf("SHORTHISTUSDT (<48 completed 1h bars) drop = %q, want p46_room_unknown", ctx.CandidateDrops["SHORTHISTUSDT"])
	}
	if len(ctx.CandidateCoins) != 3 {
		t.Fatalf("expected 3 survivors (BLUELONG, BNDLONG, BLUESHORT), got %+v (drops=%+v)", ctx.CandidateCoins, ctx.CandidateDrops)
	}
	if ctx.CandidateCoins[0].Symbol != "BLUELONGUSDT" {
		t.Fatalf("expected unobstructed BLUELONGUSDT to outrank bounded BNDLONGUSDT, got order %+v", ctx.CandidateCoins)
	}

	prompt := engine.BuildUserPrompt(ctx)
	if !strings.Contains(prompt, "room_atr = unbounded") {
		t.Fatalf("expected funnel prompt to render 'room_atr = unbounded' for unobstructed candidates, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "+Inf") || strings.Contains(prompt, "Inf") {
		t.Fatalf("funnel prompt leaked raw Inf string:\n%s", prompt)
	}
}

func TestRound2ProximityTrapezoidAndRemovedQuietVolumeBonus(t *testing.T) {
	// 1. Direct shape & long/short symmetry checks on computeProximityScore.
	for _, d := range []float64{0.60, 0.85, 1.10} {
		if got := computeProximityScore(d, "long"); math.Abs(got-30.0) > 1e-9 {
			t.Fatalf("long plateau at +%.2f ATR = %.4f, want 30.0", d, got)
		}
		if got := computeProximityScore(-d, "short"); math.Abs(got-30.0) > 1e-9 {
			t.Fatalf("short plateau at -%.2f ATR = %.4f, want 30.0", d, got)
		}
	}
	if got := computeProximityScore(-0.80, "long"); math.Abs(got-12.0) > 1e-9 {
		t.Fatalf("long corridor floor -0.80 ATR = %.4f, want 12.0", got)
	}
	if got := computeProximityScore(0.80, "short"); math.Abs(got-12.0) > 1e-9 {
		t.Fatalf("short corridor floor +0.80 ATR = %.4f, want 12.0", got)
	}
	if got := computeProximityScore(1.35, "long"); math.Abs(got-20.0) > 1e-9 {
		t.Fatalf("long corridor ceiling +1.35 ATR = %.4f, want 20.0", got)
	}
	if got := computeProximityScore(0.15, "long"); !(got > 24.0 && got < 25.0) {
		t.Fatalf("long +0.15 ATR (sub-0.60 bucket) score = %.4f, want ~24.21 (< 30 plateau)", got)
	}

	// 2. End-to-end ranking: [0.60, 1.10] ATR advance outranks +0.15 ATR EMA-hugger
	// when HTF, room, and squeeze are identical; and VolRatio=0.70 gets NO quiet-vol
	// bonus over VolRatio=1.25.
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 10
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)

	// Fix roomATR = 3.0 (htfHigh = price + 6.0) and stopATR = 1.5 (SwingLow = price - 3.0) for all candidates:
	emaHugQuiet := makeBullishMarketData("EMAHUGUSDT", 100.3, 100.0, 2.0, 106.3, 0.70)   // DistATR = +0.15, VolRatio = 0.70
	advanceHealthy := makeBullishMarketData("ADV125USDT", 101.6, 100.0, 2.0, 107.6, 1.25) // DistATR = +0.80, VolRatio = 1.25
	advanceQuiet := makeBullishMarketData("ADV070USDT", 101.6, 100.0, 2.0, 107.6, 0.70)   // DistATR = +0.80, VolRatio = 0.70

	ctx := &Context{
		// Put EMAHUG first, then ADV125, then ADV070. Without quiet-vol bonus,
		// ADV125 and ADV070 tie on score (ahead of EMAHUG) and preserve ADV125 -> ADV070 tie-break order.
		CandidateCoins: []CandidateCoin{
			{Symbol: "EMAHUGUSDT", BoardSide: "long"},
			{Symbol: "ADV125USDT", BoardSide: "long"},
			{Symbol: "ADV070USDT", BoardSide: "long"},
		},
		MarketDataMap: map[string]*market.Data{
			"EMAHUGUSDT": emaHugQuiet,
			"ADV125USDT": advanceHealthy,
			"ADV070USDT": advanceQuiet,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	want := []string{"ADV125USDT", "ADV070USDT", "EMAHUGUSDT"}
	if len(ctx.CandidateCoins) != 3 {
		t.Fatalf("expected 3 survivors, got %+v", ctx.CandidateCoins)
	}
	for i, w := range want {
		if ctx.CandidateCoins[i].Symbol != w {
			t.Fatalf("rank #%d = %s, want %s (full order %+v)", i+1, ctx.CandidateCoins[i].Symbol, w, ctx.CandidateCoins)
		}
	}
}

func TestRound2RightSideTriggerLongShortAndNoFormingBarLookahead(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Indicators.Klines.SelectedTimeframes = []string{"15m", "1h", "4h"}
	cfg.Indicators.Klines.PrimaryTimeframe = "15m"
	cfg.CoinSource.AI500FunnelEnabled = true
	cfg.CoinSource.AI500FunnelPromptLimit = 20
	cfg.CoinSource.AI500FunnelBTCRegimeGate = false
	engine := NewStrategyEngine(&cfg)

	setLastCompleted15m := func(d *market.Data, b market.KlineBar) {
		kl := d.TimeframeData["15m"].Klines
		kl[len(kl)-2] = b
	}
	setForming15m := func(d *market.Data, b market.KlineBar) {
		kl := d.TimeframeData["15m"].Klines
		kl[len(kl)-1] = b
	}

	// --- LONGS (ATR14 = 2.0, price = 101.4, ema20 = 100.0 => DistATR = +0.70, roomATR = 4.0) ---
	// 1. Green close (Close > Open, normal range) -> PASS
	lGreen := makeBullishMarketData("LGREENUSDT", 101.4, 100.0, 2.0, 109.4, 1.2)
	setLastCompleted15m(lGreen, market.KlineBar{Open: 100.8, High: 101.5, Low: 100.6, Close: 101.3, Volume: 1200})

	// 2. Red hammer closing in upper 60% of range ((101.4-100.6)/(101.4-100.0) = 0.8/1.4 = 0.571 <= 0.60, range 0.70 ATR) -> PASS
	lHammer := makeBullishMarketData("LHAMMERUSDT", 101.4, 100.0, 2.0, 109.4, 1.1)
	setLastCompleted15m(lHammer, market.KlineBar{Open: 101.0, High: 101.4, Low: 100.0, Close: 100.6, Volume: 1100})

	// 3. Strong GREEN impulse (> 1.2 ATR range to the UPSIDE: range=3.2=1.60 ATR, Close > Open) -> PASS
	lImpulse := makeBullishMarketData("LIMPULSEUSDT", 101.4, 100.0, 2.0, 109.4, 1.8)
	setLastCompleted15m(lImpulse, market.KlineBar{Open: 98.5, High: 101.5, Low: 98.3, Close: 101.4, Volume: 1800})

	// 4. Red decline candle closing in lower 40% of range ((101.5-100.6)/(101.5-100.5) = 0.90 > 0.60) -> p46_no_trigger
	lWeakRed := makeBullishMarketData("LWEAKREDUSDT", 101.4, 100.0, 2.0, 109.4, 1.0)
	setLastCompleted15m(lWeakRed, market.KlineBar{Open: 101.4, High: 101.5, Low: 100.5, Close: 100.6, Volume: 1000})

	// 5. Red breakdown candle (range=3.0=1.50 ATR > 1.20 ATR to downside, even though close is in upper 60% of crash range!) -> p46_no_trigger
	lBreakdownRange := makeBullishMarketData("LBRKRANGEUSDT", 101.4, 100.0, 2.0, 109.4, 1.6)
	setLastCompleted15m(lBreakdownRange, market.KlineBar{Open: 102.0, High: 102.2, Low: 99.2, Close: 100.6, Volume: 1600})

	// 6. No forming-bar lookahead: failed last-completed red bar CANNOT be rescued by a huge green forming bar!
	lNoLookaheadFail := makeBullishMarketData("LNOLOOKFAILUSDT", 101.4, 100.0, 2.0, 109.4, 1.0)
	setLastCompleted15m(lNoLookaheadFail, market.KlineBar{Open: 101.4, High: 101.5, Low: 100.4, Close: 100.5, Volume: 1000})
	setForming15m(lNoLookaheadFail, market.KlineBar{Open: 100.5, High: 103.0, Low: 100.5, Close: 102.9, Volume: 3000})

	// 7. No forming-bar lookahead: valid green last-completed bar is NOT killed by a red forming bar!
	lNoLookaheadPass := makeBullishMarketData("LNOLOOKPASSUSDT", 101.4, 100.0, 2.0, 109.4, 1.2)
	setLastCompleted15m(lNoLookaheadPass, market.KlineBar{Open: 100.8, High: 101.5, Low: 100.7, Close: 101.4, Volume: 1200})
	setForming15m(lNoLookaheadPass, market.KlineBar{Open: 101.4, High: 101.4, Low: 99.5, Close: 99.6, Volume: 2000})

	// --- SHORTS (symmetric mirror: ATR14 = 2.0, price = 98.6, ema20 = 100.0 => DistATR = -0.70, roomATR = 4.3) ---
	// 8. Red close -> PASS
	sRed := makeDistributionShortMarketData("SREDUSDT", 98.6, 100.0, 2.0, 90.0)
	setLastCompleted15m(sRed, market.KlineBar{Open: 99.2, High: 99.4, Low: 98.5, Close: 98.7, Volume: 1200})

	// 9. Green inverted-hammer closing in lower 60% of range ((99.4-98.6)/(100.0-98.6) = 0.8/1.4 = 0.571 <= 0.60, range 0.70 ATR) -> PASS
	sInvHammer := makeDistributionShortMarketData("SINVHAMUSDT", 98.6, 100.0, 2.0, 90.0)
	setLastCompleted15m(sInvHammer, market.KlineBar{Open: 99.0, High: 100.0, Low: 98.6, Close: 99.4, Volume: 1100})

	// 10. Strong RED downside impulse (> 1.2 ATR range to the DOWNSIDE, Close < Open) -> PASS
	sImpulse := makeDistributionShortMarketData("SIMPULSEUSDT", 98.6, 100.0, 2.0, 90.0)
	setLastCompleted15m(sImpulse, market.KlineBar{Open: 101.5, High: 101.7, Low: 98.5, Close: 98.6, Volume: 1800})

	// 11. Green bounce closing in upper 40% of range -> p46_no_trigger
	sWeakGreen := makeDistributionShortMarketData("SWEAKGRNUSDT", 98.6, 100.0, 2.0, 90.0)
	setLastCompleted15m(sWeakGreen, market.KlineBar{Open: 98.6, High: 99.5, Low: 98.5, Close: 99.4, Volume: 1000})

	// 12. Green upside breakout bar (range=3.0=1.50 ATR > 1.20 ATR to upside, even though close is in lower 60% of range) -> p46_no_trigger
	sBreakoutRange := makeDistributionShortMarketData("SBRKRANGEUSDT", 98.6, 100.0, 2.0, 90.0)
	setLastCompleted15m(sBreakoutRange, market.KlineBar{Open: 98.0, High: 100.8, Low: 97.8, Close: 99.4, Volume: 1600})

	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "LGREENUSDT", BoardSide: "long"},
			{Symbol: "LHAMMERUSDT", BoardSide: "long"},
			{Symbol: "LIMPULSEUSDT", BoardSide: "long"},
			{Symbol: "LWEAKREDUSDT", BoardSide: "long"},
			{Symbol: "LBRKRANGEUSDT", BoardSide: "long"},
			{Symbol: "LNOLOOKFAILUSDT", BoardSide: "long"},
			{Symbol: "LNOLOOKPASSUSDT", BoardSide: "long"},
			{Symbol: "SREDUSDT", BoardSide: "short"},
			{Symbol: "SINVHAMUSDT", BoardSide: "short"},
			{Symbol: "SIMPULSEUSDT", BoardSide: "short"},
			{Symbol: "SWEAKGRNUSDT", BoardSide: "short"},
			{Symbol: "SBRKRANGEUSDT", BoardSide: "short"},
		},
		MarketDataMap: map[string]*market.Data{
			"LGREENUSDT":      lGreen,
			"LHAMMERUSDT":     lHammer,
			"LIMPULSEUSDT":    lImpulse,
			"LWEAKREDUSDT":    lWeakRed,
			"LBRKRANGEUSDT":   lBreakdownRange,
			"LNOLOOKFAILUSDT": lNoLookaheadFail,
			"LNOLOOKPASSUSDT": lNoLookaheadPass,
			"SREDUSDT":        sRed,
			"SINVHAMUSDT":     sInvHammer,
			"SIMPULSEUSDT":    sImpulse,
			"SWEAKGRNUSDT":    sWeakGreen,
			"SBRKRANGEUSDT":   sBreakoutRange,
		},
	}

	applyP46Stage2Funnel(ctx, engine)

	kept := make(map[string]bool)
	for _, c := range ctx.CandidateCoins {
		kept[c.Symbol] = true
	}
	for _, wantPass := range []string{
		"LGREENUSDT", "LHAMMERUSDT", "LIMPULSEUSDT", "LNOLOOKPASSUSDT",
		"SREDUSDT", "SINVHAMUSDT", "SIMPULSEUSDT",
	} {
		if !kept[wantPass] {
			t.Fatalf("expected %s to pass right-side trigger, drops=%+v", wantPass, ctx.CandidateDrops)
		}
	}
	for _, wantDrop := range []string{
		"LWEAKREDUSDT", "LBRKRANGEUSDT", "LNOLOOKFAILUSDT",
		"SWEAKGRNUSDT", "SBRKRANGEUSDT",
	} {
		if ctx.CandidateDrops[wantDrop] != "p46_no_trigger" {
			t.Fatalf("%s drop = %q, want p46_no_trigger", wantDrop, ctx.CandidateDrops[wantDrop])
		}
	}
}
