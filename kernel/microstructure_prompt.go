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

// resolveCandidatePromptSide determines the candidate's active evaluation side
// ("long" or "short"): uses explicit BoardSide when tagged; for untagged /
// shadow_supplement candidates follows new-entry-standards.txt ("long if price
// is at or above the 4h EMA20, otherwise short").
func resolveCandidatePromptSide(coin CandidateCoin, data *market.Data) string {
	side := strings.ToLower(strings.TrimSpace(coin.BoardSide))
	if side == "long" || side == "short" {
		return side
	}
	if data != nil && data.CurrentPrice > 0 {
		if s4, ok := data.TimeframeData["4h"]; ok && s4 != nil {
			if n20 := len(s4.EMA20Values); n20 > 0 && s4.EMA20Values[n20-1] > 0 && data.CurrentPrice < s4.EMA20Values[n20-1] {
				return "short"
			}
		}
	}
	return "long"
}

// FunnelFactorGrades holds the deterministic Go-computed 5-factor S/M/W grades
// and counts per new-entry-standards.txt (missing or excluded = "N/A").
type FunnelFactorGrades struct {
	SCount int
	MCount int
	WCount int
	Buy    string
	Vol15m string
	CLV    string
	FR     string
	Mom24h string
}

// Format renders the prompt-ready factor summary token:
// "factors S:x M:y W:z [Buy=..., Vol15m=..., CLV=..., FR=..., Mom24h=...]".
func (g FunnelFactorGrades) Format() string {
	return fmt.Sprintf("factors S:%d M:%d W:%d [Buy=%s, Vol15m=%s, CLV=%s, FR=%s, Mom24h=%s]",
		g.SCount, g.MCount, g.WCount, g.Buy, g.Vol15m, g.CLV, g.FR, g.Mom24h)
}

func roundFactorMetric(v float64) float64 {
	return math.Round(v*1e8) / 1e8
}

// computeFunnelFactorGrades grades the 5 ranking/sizing factors in Go according
// to the Long and Short tables in new-entry-standards.txt:
//   - Missing (nil / NaN / Inf) inputs are graded "N/A" and excluded from S/M/W counts.
//   - For [patterns: short_distribution] on the short side, CLV and Mom24h are
//     graded "N/A" and excluded from counts.
//   - fr8hPct and mom24hPct are percentage numbers (e.g. +0.02 means +0.02%,
//     +5.0 means +5.0%).
func computeFunnelFactorGrades(
	side string,
	isShortDistribution bool,
	tbr1h *float64,
	vol15m *float64,
	bar15mDown *bool,
	clv24h *float64,
	fr8hPct *float64,
	mom24hPct *float64,
) FunnelFactorGrades {
	out := FunnelFactorGrades{
		Buy:    "N/A",
		Vol15m: "N/A",
		CLV:    "N/A",
		FR:     "N/A",
		Mom24h: "N/A",
	}
	isShort := strings.EqualFold(strings.TrimSpace(side), "short")
	valid := func(p *float64) (float64, bool) {
		if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
			return 0, false
		}
		return roundFactorMetric(*p), true
	}
	tally := func(grade string) string {
		switch grade {
		case "S":
			out.SCount++
		case "M":
			out.MCount++
		case "W":
			out.WCount++
		}
		return grade
	}

	if !isShort {
		// Long table:
		// Buy (tbr1h): S >= 0.54 | M [0.50, 0.54) | W < 0.50
		if v, ok := valid(tbr1h); ok {
			switch {
			case v >= 0.54:
				out.Buy = tally("S")
			case v >= 0.50:
				out.Buy = tally("M")
			default:
				out.Buy = tally("W")
			}
		}
		// Vol15m: S >= 1.5 | M [0.6, 1.5) | W < 0.6
		if v, ok := valid(vol15m); ok {
			switch {
			case v >= 1.5:
				out.Vol15m = tally("S")
			case v >= 0.6:
				out.Vol15m = tally("M")
			default:
				out.Vol15m = tally("W")
			}
		}
		// CLV (clv24h): S >= 0.85 | M [0.70, 0.85) | W < 0.70
		if v, ok := valid(clv24h); ok {
			switch {
			case v >= 0.85:
				out.CLV = tally("S")
			case v >= 0.70:
				out.CLV = tally("M")
			default:
				out.CLV = tally("W")
			}
		}
		// Funding Rate (fr8h %): S < 0% | M [0%, +0.02%) | W >= +0.02%
		if v, ok := valid(fr8hPct); ok {
			switch {
			case v < 0:
				out.FR = tally("S")
			case v < 0.02:
				out.FR = tally("M")
			default:
				out.FR = tally("W")
			}
		}
		// 24h Momentum (%): S [+5%, +12%] | M [0%, +5%) or (+12%, +35%] | W < 0% or > +35%
		if v, ok := valid(mom24hPct); ok {
			switch {
			case v >= 5.0 && v <= 12.0:
				out.Mom24h = tally("S")
			case (v >= 0.0 && v < 5.0) || (v > 12.0 && v <= 35.0):
				out.Mom24h = tally("M")
			default:
				out.Mom24h = tally("W")
			}
		}
		return out
	}

	// Short table:
	// Buy (tbr1h): S <= 0.46 | M (0.46, 0.54) | W >= 0.54
	if v, ok := valid(tbr1h); ok {
		switch {
		case v <= 0.46:
			out.Buy = tally("S")
		case v < 0.54:
			out.Buy = tally("M")
		default:
			out.Buy = tally("W")
		}
	}
	// Vol15m: S >= 1.5 on a down bar | M < 1.5 | W >= 1.5 on an up bar
	if v, ok := valid(vol15m); ok {
		if v < 1.5 {
			out.Vol15m = tally("M")
		} else if bar15mDown != nil {
			if *bar15mDown {
				out.Vol15m = tally("S")
			} else {
				out.Vol15m = tally("W")
			}
		}
	}
	// CLV & Mom24h are N/A for [patterns: short_distribution].
	if !isShortDistribution {
		// CLV (clv24h): S <= 0.15 | M (0.15, 0.50] | W > 0.50
		if v, ok := valid(clv24h); ok {
			switch {
			case v <= 0.15:
				out.CLV = tally("S")
			case v <= 0.50:
				out.CLV = tally("M")
			default:
				out.CLV = tally("W")
			}
		}
		// 24h Momentum (%): S [-10%, 0%) | M [-25%, -10%) | W >= 0% or < -25%
		if v, ok := valid(mom24hPct); ok {
			switch {
			case v >= -10.0 && v < 0.0:
				out.Mom24h = tally("S")
			case v >= -25.0 && v < -10.0:
				out.Mom24h = tally("M")
			default:
				out.Mom24h = tally("W")
			}
		}
	}
	// Funding Rate (fr8h %): S >= +0.02% | M [0%, +0.02%) | W < 0%
	if v, ok := valid(fr8hPct); ok {
		switch {
		case v >= 0.02:
			out.FR = tally("S")
		case v >= 0.0:
			out.FR = tally("M")
		default:
			out.FR = tally("W")
		}
	}
	return out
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

	side := resolveCandidatePromptSide(coin, data)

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

	isFunnelV2 := (e != nil && e.config != nil && e.config.CoinSource.IsAI500FunnelMode()) || coin.FunnelOrigin != nil

	var tbrVal *float64
	if tbr, ok := extractCompleted1hTakerBuyRatio(marketData); ok {
		parts = append(parts, fmt.Sprintf("tbr1h %.2f", tbr))
		v := tbr
		tbrVal = &v
	} else if micro.TakerBuyRatio1h != nil && !math.IsNaN(*micro.TakerBuyRatio1h) && !math.IsInf(*micro.TakerBuyRatio1h, 0) {
		parts = append(parts, fmt.Sprintf("tbr1h %.2f", *micro.TakerBuyRatio1h))
		v := *micro.TakerBuyRatio1h
		tbrVal = &v
	} else if isFunnelV2 && coin.FunnelOrigin != nil && coin.FunnelOrigin.TakerBuyShare1h != nil &&
		!math.IsNaN(*coin.FunnelOrigin.TakerBuyShare1h) && !math.IsInf(*coin.FunnelOrigin.TakerBuyShare1h, 0) {
		parts = append(parts, fmt.Sprintf("tbr1h %.2f", *coin.FunnelOrigin.TakerBuyShare1h))
		v := *coin.FunnelOrigin.TakerBuyShare1h
		tbrVal = &v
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

	var clvVal *float64
	if coin.FunnelOrigin != nil && coin.FunnelOrigin.CLV24h != nil && !math.IsNaN(*coin.FunnelOrigin.CLV24h) && !math.IsInf(*coin.FunnelOrigin.CLV24h, 0) {
		v := *coin.FunnelOrigin.CLV24h
		clvVal = &v
	} else if isFunnelV2 {
		if micro.High24h != nil && micro.Low24h != nil && *micro.High24h > *micro.Low24h &&
			!math.IsNaN(*micro.High24h) && !math.IsNaN(*micro.Low24h) &&
			marketData != nil && marketData.CurrentPrice > 0 && !math.IsNaN(marketData.CurrentPrice) {
			hi := math.Max(*micro.High24h, marketData.CurrentPrice)
			lo := math.Min(*micro.Low24h, marketData.CurrentPrice)
			if hi > lo {
				pos := (marketData.CurrentPrice - lo) / (hi - lo)
				if pos < 0 {
					pos = 0
				} else if pos > 1 {
					pos = 1
				}
				clvVal = &pos
			}
		} else if micro.CLV24h != nil && !math.IsNaN(*micro.CLV24h) && !math.IsInf(*micro.CLV24h, 0) {
			v := *micro.CLV24h
			clvVal = &v
		}
	}
	if clvVal != nil {
		parts = append(parts, fmt.Sprintf("clv24h %.2f", *clvVal))
	}

	var mom24Val *float64
	if isFunnelV2 {
		if coin.FunnelOrigin != nil {
			v := coin.FunnelOrigin.Mom24hPct
			if v == 0 && micro.Mom24hPct != nil && !math.IsNaN(*micro.Mom24hPct) && !math.IsInf(*micro.Mom24hPct, 0) {
				v = *micro.Mom24hPct
			}
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				mom24Val = &v
			}
		} else if micro.Mom24hPct != nil && !math.IsNaN(*micro.Mom24hPct) && !math.IsInf(*micro.Mom24hPct, 0) {
			v := *micro.Mom24hPct
			mom24Val = &v
		}
		if mom24Val != nil {
			parts = append(parts, fmt.Sprintf("mom24h %+.2f%%", *mom24Val))
		}
	}

	var fr8hPctVal *float64
	if isFunnelV2 {
		if marketData != nil && marketData.FundingRateKnown && !math.IsNaN(marketData.FundingRate) && !math.IsInf(marketData.FundingRate, 0) {
			sym := coin.Symbol
			if sym == "" {
				sym = marketData.Symbol
			}
			iv := localdata.FundingIntervalHours(sym)
			if iv <= 0 {
				iv = localdata.DefaultFundingIntervalHours
			}
			pct := marketData.FundingRate * (8.0 / float64(iv)) * 100.0
			fr8hPctVal = &pct
		}
		if fr8hPctVal != nil {
			parts = append(parts, fmt.Sprintf("fr8h %+.4f%%", *fr8hPctVal))
		}
	}

	if btc4hRegime != "" {
		parts = append(parts, "btc4h "+btc4hRegime)
	}

	if room4h := computePrompt4hMacroRoom(coin, marketData, checks); room4h != "" {
		parts = append(parts, "room4h "+room4h)
	}

	if isFunnelV2 {
		side := resolveCandidatePromptSide(coin, marketData)
		isShortDist := (coin.FunnelOrigin != nil && coin.FunnelOrigin.Archetype == localdata.PatternShortDistribution) ||
			containsTag(coin.PatternTags, localdata.PatternShortDistribution)

		var vol15Val *float64
		var bar15Down *bool
		if marketData != nil {
			if s15, has15 := marketData.TimeframeData["15m"]; has15 && s15 != nil {
				if completed15 := completedBarsForChecks(s15); len(completed15) > 0 {
					last15 := completed15[len(completed15)-1]
					dn := last15.Close < last15.Open
					bar15Down = &dn
					if checks != nil && checks.OK && checks.Timeframe == "15m" && checks.VolBars > 0 {
						v := checks.VolRatio
						vol15Val = &v
					} else if vr, nBars := volumeRatio(completed15); nBars > 0 {
						v := vr
						vol15Val = &v
					}
				}
			}
		}
		if vol15Val == nil && checks != nil && checks.OK && checks.VolBars > 0 {
			v := checks.VolRatio
			vol15Val = &v
			if bar15Down == nil && marketData != nil {
				if ps, ok := marketData.TimeframeData[checks.Timeframe]; ok && ps != nil {
					if cp := completedBarsForChecks(ps); len(cp) > 0 {
						dn := cp[len(cp)-1].Close < cp[len(cp)-1].Open
						bar15Down = &dn
					}
				}
			}
		}

		grades := computeFunnelFactorGrades(side, isShortDist, tbrVal, vol15Val, bar15Down, clvVal, fr8hPctVal, mom24Val)
		parts = append(parts, grades.Format())

		timingStatus, _ := evaluateFunnelEntryTiming(marketData, checks, side)
		parts = append(parts, "timing_5m="+timingStatus)
		// Record-only shadow telemetry (never a gate): forming-bar adverse
		// rebound and extension flag, mined later from input_prompt.
		if rebound, ok := shadowFormingReboundATR(marketData, side); ok {
			parts = append(parts, fmt.Sprintf("shadow_rebound_atr=%.2f", rebound))
		}
		if ext, ok := shadowExtensionFlag(checks, side); ok {
			parts = append(parts, fmt.Sprintf("shadow_ext=%d", ext))
		}
	}

	if len(parts) == 0 {
		return ""
	}
	return "Micro: " + strings.Join(parts, " | ") + "\n"
}
