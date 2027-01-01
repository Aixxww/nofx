package kernel

import (
	"fmt"
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"strings"
)

// ============================================================================
// Scheme C*: De-anchored Symmetric Microstructure & Macro Context Prompt Line
//
// Renders strictly code-measured local metrics for every displayed candidate
// when CoinSource.EnableMicrostructureContext is true, with zero new external
// API calls and zero bucket names, direction labels, or [shadow:] tags.
// ============================================================================

func formatMicroUSD(v float64) string {
	abs := math.Abs(v)
	switch {
	case abs >= 1e9:
		return fmt.Sprintf("$%.2fB", abs/1e9)
	case abs >= 1e6:
		return fmt.Sprintf("$%.1fM", abs/1e6)
	case abs >= 1e3:
		return fmt.Sprintf("$%.1fK", abs/1e3)
	default:
		return fmt.Sprintf("$%.0f", abs)
	}
}

func formatSignedMicroUSD(v float64) string {
	if v < 0 {
		return "-" + formatMicroUSD(-v)
	}
	return "+" + formatMicroUSD(v)
}

// extractCompleted1hTakerBuyRatio reads TakerBuyQuoteVolume / QuoteVolume from
// the last completed 1h candle in marketData when available.
func extractCompleted1hTakerBuyRatio(data *market.Data) (float64, bool) {
	if data == nil {
		return 0, false
	}
	s1, ok := data.TimeframeData["1h"]
	if !ok || s1 == nil {
		return 0, false
	}
	completed := completedBarsForChecks(s1)
	if len(completed) == 0 {
		return 0, false
	}
	last := completed[len(completed)-1]
	if last.QuoteVolume <= 0 || last.TakerBuyQuoteVolume < 0 || last.TakerBuyQuoteVolume > last.QuoteVolume {
		return 0, false
	}
	if math.IsNaN(last.QuoteVolume) || math.IsInf(last.QuoteVolume, 0) ||
		math.IsNaN(last.TakerBuyQuoteVolume) || math.IsInf(last.TakerBuyQuoteVolume, 0) {
		return 0, false
	}
	ratio := last.TakerBuyQuoteVolume / last.QuoteVolume
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return 0, false
	}
	return ratio, true
}

// computePromptBTC4hRegime derives BTC's 4h regime ("up" | "down" |
// "downtrend_rebound" | "range") purely from ctx.MarketDataMap["BTCUSDT"] when
// present, making zero external network calls. Returns "" when unavailable.
func computePromptBTC4hRegime(btcData *market.Data) string {
	if btcData == nil || btcData.CurrentPrice <= 0 || math.IsNaN(btcData.CurrentPrice) || math.IsInf(btcData.CurrentPrice, 0) {
		return ""
	}
	s4, ok := btcData.TimeframeData["4h"]
	if !ok || s4 == nil {
		return ""
	}

	btcPrice := btcData.CurrentPrice
	completed4h := completedBarsForChecks(s4)
	if len(completed4h) >= 50 {
		prevEMA20, ema20, ok20 := computeEMATailPair(completed4h, 20)
		_, ema50, ok50 := computeEMATailPair(completed4h, 50)
		if ok20 && ok50 && ema50 > 0 {
			chg4h := btcData.PriceChange4h
			if chg4h == 0 && len(completed4h) >= 2 && completed4h[len(completed4h)-2].Close > 0 {
				prev := completed4h[len(completed4h)-2].Close
				chg4h = ((btcPrice - prev) / prev) * 100.0
			}
			var chg7d float64
			has7d := false
			if len(completed4h) >= 43 && completed4h[len(completed4h)-43].Close > 0 {
				prev7d := completed4h[len(completed4h)-43].Close
				chg7d = ((btcPrice - prev7d) / prev7d) * 100.0
				has7d = true
			}
			isDownBase := ema20 < ema50 && (ema20 < prevEMA20 || (has7d && chg7d < 0.0))
			switch {
			case isDownBase && btcPrice > ema20 && chg4h > 0.0:
				return TP1BTCRegimeDowntrendRebound
			case isDownBase:
				return TP1BTCRegimeDown
			case ema20 >= ema50 && btcPrice >= ema20:
				return TP1BTCRegimeUp
			default:
				return TP1BTCRegimeRange
			}
		}
	}

	// Compact fixture fallback using precomputed 4h EMA20/EMA50 series on TimeframeData["4h"].
	n20, n50 := len(s4.EMA20Values), len(s4.EMA50Values)
	if n20 == 0 || n50 == 0 {
		return ""
	}
	ema20, ema50 := s4.EMA20Values[n20-1], s4.EMA50Values[n50-1]
	if ema20 <= 0 || ema50 <= 0 {
		return ""
	}
	if btcPrice >= ema20 && ema20 >= ema50 {
		return TP1BTCRegimeUp
	}
	if ema20 < ema50 {
		if btcPrice > ema20 && btcData.PriceChange4h > 0 {
			return TP1BTCRegimeDowntrendRebound
		}
		if btcPrice < ema20 || (n20 >= 2 && ema20 < s4.EMA20Values[n20-2]) {
			return TP1BTCRegimeDown
		}
	}
	return TP1BTCRegimeRange
}

// computePrompt4hMacroRoom measures unobstructed 24x4h 5-bar fractal room in
// primary-timeframe structural R units without reading ShadowOrigin.
func computePrompt4hMacroRoom(coin CandidateCoin, data *market.Data, checks *primaryChecks) string {
	if data == nil || data.CurrentPrice <= 0 || checks == nil || !checks.OK || checks.ATR14 <= 0 {
		return ""
	}
	s4, ok := data.TimeframeData["4h"]
	if !ok || s4 == nil {
		return ""
	}
	completed4h := completedBarsForChecks(s4)
	if len(completed4h) < p46RoomLookback4hBars {
		return ""
	}

	side := strings.ToLower(strings.TrimSpace(coin.BoardSide))
	if side != "long" && side != "short" {
		if n20 := len(s4.EMA20Values); n20 > 0 && s4.EMA20Values[n20-1] > 0 && data.CurrentPrice < s4.EMA20Values[n20-1] {
			side = "short"
		} else {
			side = "long"
		}
	}

	stopATR, okStop := computeStructuralStopATR(data, checks, side)
	if !okStop || stopATR <= 0 {
		return ""
	}
	stopDist := stopATR * checks.ATR14
	if stopDist <= 0 || math.IsNaN(stopDist) || math.IsInf(stopDist, 0) {
		return ""
	}

	win4h := completed4h[len(completed4h)-p46RoomLookback4hBars:]
	var dist float64
	var found bool
	if side == "short" {
		dist, found = nearestOpposingPivotLow(win4h, data.CurrentPrice)
	} else {
		dist, found = nearestOpposingPivotHigh(win4h, data.CurrentPrice)
	}
	if !found {
		return "unbounded"
	}
	roomR := dist / stopDist
	if math.IsNaN(roomR) || math.IsInf(roomR, 0) || roomR < 0 {
		return ""
	}
	return fmt.Sprintf("%.2fR", roomR)
}

func (e *StrategyEngine) collectCandidateMicrostructure(ctx *Context, positionSymbols map[string]bool) (map[string]localdata.CoinMicrostructure, string) {
	if e == nil || e.config == nil || !e.config.CoinSource.EnableMicrostructureContext || ctx == nil {
		return nil, ""
	}
	btcData := ctx.MarketDataMap["BTCUSDT"]
	btc4hRegime := computePromptBTC4hRegime(btcData)

	isHyperOnly := e.usesHyperliquidNativeUniverse() && e.config.CoinSource.SourceType != "ai500"
	if e.board == nil || isHyperOnly {
		return nil, btc4hRegime
	}
	syms := make([]string, 0, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		norm := market.Normalize(coin.Symbol)
		if positionSymbols[norm] || market.IsXyzDexAsset(coin.Symbol) {
			continue
		}
		if _, hasData := ctx.MarketDataMap[coin.Symbol]; !hasData {
			continue
		}
		syms = append(syms, norm)
	}
	if len(syms) == 0 {
		return nil, btc4hRegime
	}
	return e.board.GetMicrostructureBatch(syms), btc4hRegime
}

func (e *StrategyEngine) formatMicrostructureContext(
	coin CandidateCoin,
	marketData *market.Data,
	checks *primaryChecks,
	micro localdata.CoinMicrostructure,
	btc4hRegime string,
) string {
	var parts []string

	if micro.QuoteVolume24h != nil && *micro.QuoteVolume24h > 0 {
		parts = append(parts, "qv24h "+formatMicroUSD(*micro.QuoteVolume24h))
	}

	var oiUSD float64
	if marketData != nil && marketData.OpenInterest != nil && marketData.OpenInterest.Latest > 0 && marketData.CurrentPrice > 0 {
		v := marketData.OpenInterest.Latest * marketData.CurrentPrice
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			oiUSD = v
		}
	}
	if oiUSD <= 0 && micro.OIValueUSD != nil && *micro.OIValueUSD > 0 {
		oiUSD = *micro.OIValueUSD
	}
	if oiUSD > 0 {
		parts = append(parts, "oi "+formatMicroUSD(oiUSD))
	}

	if micro.LSDivergence != nil && !math.IsNaN(*micro.LSDivergence) && !math.IsInf(*micro.LSDivergence, 0) {
		parts = append(parts, fmt.Sprintf("ls_div %+.2f", *micro.LSDivergence))
	}

	if tbr, ok := extractCompleted1hTakerBuyRatio(marketData); ok {
		parts = append(parts, fmt.Sprintf("tbr1h %.2f", tbr))
	} else if micro.TakerBuyRatio1h != nil && !math.IsNaN(*micro.TakerBuyRatio1h) && !math.IsInf(*micro.TakerBuyRatio1h, 0) {
		parts = append(parts, fmt.Sprintf("tbr1h %.2f", *micro.TakerBuyRatio1h))
	}

	var nfParts []string
	if micro.NetFlow1hUSD != nil && !math.IsNaN(*micro.NetFlow1hUSD) && !math.IsInf(*micro.NetFlow1hUSD, 0) {
		nfParts = append(nfParts, "1h "+formatSignedMicroUSD(*micro.NetFlow1hUSD))
	}
	if micro.NetFlow4hUSD != nil && !math.IsNaN(*micro.NetFlow4hUSD) && !math.IsInf(*micro.NetFlow4hUSD, 0) {
		nfParts = append(nfParts, "4h "+formatSignedMicroUSD(*micro.NetFlow4hUSD))
	}
	if len(nfParts) > 0 {
		parts = append(parts, "netflow "+strings.Join(nfParts, " "))
	}

	if coin.FunnelOrigin != nil && coin.FunnelOrigin.CLV24h != nil && !math.IsNaN(*coin.FunnelOrigin.CLV24h) {
		parts = append(parts, fmt.Sprintf("clv24h %.2f", *coin.FunnelOrigin.CLV24h))
	}

	if btc4hRegime != "" {
		parts = append(parts, "btc4h "+btc4hRegime)
	}

	if room4h := computePrompt4hMacroRoom(coin, marketData, checks); room4h != "" {
		parts = append(parts, "room4h "+room4h)
	}

	if len(parts) == 0 {
		return ""
	}
	return "Micro: " + strings.Join(parts, " | ") + "\n"
}
