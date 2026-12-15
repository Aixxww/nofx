package kernel

import (
	"fmt"
	"math"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

// ============================================================================
// P47 Deliverable 3: Minimal Pure-Veto Prompt (H1 Mode Only)
//
// Active ONLY when e.config.CoinSource.P47H1Enabled is true. When false
// (default), BuildSystemPrompt and BuildUserPrompt execute the exact pre-P47
// code path byte-for-byte.
// ============================================================================

func (e *StrategyEngine) buildP47VetoSystemPrompt(accountEquity float64) string {
	rc := e.config.RiskControl
	exitMode := rc.P47ExitMode
	timeExitHours := rc.P47TimeExitHours
	if timeExitHours <= 0 {
		timeExitHours = 12.0
	}

	var sb strings.Builder
	sb.WriteString("# Role: P47 H1 Pure Anomaly-Veto Filter\n\n")
	sb.WriteString("You operate strictly downstream of the deterministic P47 H1 1h Microstructure Crowding Selector. Every candidate shown to you has ALREADY passed locked code rules:\n")
	sb.WriteString("1. 24h quote volume >= $10M and fresh snapshot/flow coverage.\n")
	sb.WriteString("2. Binance top-trader LS position vs global LS account divergence >= 0.30 paired with supporting funding rate (<= 0 for LONG, >= +0.0002 for SHORT) and 4h Binance taker net flow (>= 36/48 5m buckets).\n")
	sb.WriteString("3. Per-(symbol, direction) 12h non-overlap cooldown.\n")
	sb.WriteString("4. Locked trade direction (`LONG` or `SHORT`), entry reference price, and `1R = 2.0 * ATR14(1h)` stop distance from completed 1h bars.\n\n")

	sb.WriteString("## Strict Mandate (What You Must NOT Do)\n")
	sb.WriteString("- **NO scoring or point rubrics**: never compute `70 + ...` point sums. Output binary PASS (`confidence: 85`) or VETO (`action: \"wait\"`).\n")
	sb.WriteString("- **NO direction choice**: direction is locked by H1 (`LONG` -> `open_long`; `SHORT` -> `open_short`). Never flip direction.\n")
	sb.WriteString("- **NO alternative candidates**: evaluate ONLY the pre-selected H1 candidate symbol(s) presented below.\n")
	sb.WriteString("- **NO trend-checklist re-litigation**: H1 crowding signals legitimately fire against short-term EMAs. Evaluate **completed** 1h bars only (ignore the final forming bar).\n\n")

	sb.WriteString("## Binary Anomaly Veto Rules (Your ONLY Job)\n")
	sb.WriteString("Default to **PASS** unless at least one concrete anomaly below is clearly visible:\n")
	sb.WriteString("1. **Obvious Wick / Spike Distortion**: An extreme recent completed 1h blow-off, flash-crash, or illiquidity wick (`opposing wick >= ~1.5 * ATR14(1h)`) or data anomaly severely distorts price/ATR right at entry.\n")
	sb.WriteString("2. **Extreme Structural Risk Within `0.5R`**: Price is already pressing into a major multi-touch 1h/4h opposing wall within `0.5R` of entry (`1R = locked_stop_distance`: dense horizontal resistance within `+0.5R` above a LONG entry, or major horizontal support floor within `0.5R` below a SHORT entry).\n")
	sb.WriteString("3. **Major Macro / Market Dislocation Imminent**: An extreme market-wide flash cascade, depeg/halt, or imminent major macro shock is active.\n\n")

	if exitMode {
		sb.WriteString(fmt.Sprintf("## Open Positions (Mechanical Right-Tail Exit Mode Active)\n- Open positions are managed mechanically in code by an exchange-side 1R stop-loss + %.0fh time exit. Do NOT emit `close_long` or `close_short`.\n\n", timeExitHours))
	} else {
		sb.WriteString("## Open Positions\n- Hold intact open positions (`hold`); close (`close_long` / `close_short`) only if completed 1h structure breaks invalidation.\n\n")
	}

	sb.WriteString("# Output Contract (Strictly Follow)\n\n")
	sb.WriteString("Separate your brief per-candidate check and JSON array using `<reasoning>` and `<decision>` XML tags. All JSON numbers must be evaluated numeric literals (no formulas, no `~`, no thousand-separator commas).\n")
	sb.WriteString("- On **PASS**: emit `open_long` (for locked LONG) or `open_short` (for locked SHORT) using the candidate's printed `recommended_leverage`, `recommended_position_size_usd`, `locked_stop_loss`, `locked_take_profit`, fixed `\"confidence\": 85`, and a one-line `\"reasoning\": \"PASS: ...\"`.\n")
	sb.WriteString("- On **VETO**: emit `\"action\": \"wait\"` for that symbol with `\"confidence\": 0` and a one-line `\"reasoning\": \"VETO: <specific anomaly>\"`.\n\n")

	exampleTP := "0"
	if !exitMode {
		exampleTP = "115"
	}
	exampleLev := rc.AltcoinMaxLeverage
	if exampleLev <= 0 {
		exampleLev = 5
	}
	exampleSize := math.Max(12, math.Round(accountEquity*0.20))
	if exampleSize <= 0 {
		exampleSize = 200
	}

	sb.WriteString("<reasoning>\n")
	sb.WriteString("EXAMPLEUSDT [LOCKED LONG]: PASS - completed 1h candles clean, no spike distortion or opposing wall within 0.5R.\n")
	sb.WriteString("SPIKEUSDT [LOCKED SHORT]: VETO - major 3-touch 1h support floor sits 0.3R below entry.\n")
	sb.WriteString("</reasoning>\n\n")
	sb.WriteString("<decision>\n")
	sb.WriteString("```json\n[\n")
	sb.WriteString(fmt.Sprintf("  {\"symbol\": \"EXAMPLEUSDT\", \"action\": \"open_long\", \"leverage\": %d, \"position_size_usd\": %.0f, \"stop_loss\": 95, \"take_profit\": %s, \"confidence\": 85, \"reasoning\": \"PASS: completed 1h bars clean, unobstructed beyond 0.5R\"},\n",
		exampleLev, exampleSize, exampleTP))
	sb.WriteString("  {\"symbol\": \"SPIKEUSDT\", \"action\": \"wait\", \"confidence\": 0, \"reasoning\": \"VETO: major multi-touch 1h support wall 0.3R below short entry\"}\n")
	sb.WriteString("]\n```\n")
	sb.WriteString("</decision>\n")

	if !e.traderPromptOverride {
		if traderDirective := englishOnlyPromptSection(e.traderPrompt, "trader_directive"); traderDirective != "" {
			sb.WriteString("\n# Trader Directive\n\n")
			sb.WriteString(traderDirective)
			sb.WriteString("\n")
		}
	}

	return sb.String()
}

// computeDeterministicRouteOrP47Sizing computes the 100% code-owned leverage
// and position notional (in USD) for pure-veto P47 H1 and Multi-Route opens.
// Shared across candidate pre-prompt screening, prompt rendering, veto_mode="none"
// deterministic synthesis, and validateDecisionForMode.
func computeDeterministicRouteOrP47Sizing(
	symbol string,
	entryRef, stopDist, equity float64,
	btcEthLeverage, altcoinLeverage int,
	btcEthPosRatio, altcoinPosRatio float64,
	minPositionSize, maxRiskPerTradePct, riskPctOverride float64,
) (leverage int, sizeUSD float64) {
	isMajor := market.IsBTCOrETH(symbol) || market.IsXyzDexAsset(symbol)
	leverage = altcoinLeverage
	posRatio := altcoinPosRatio
	if isMajor {
		leverage = btcEthLeverage
		posRatio = btcEthPosRatio
	}
	if leverage <= 0 {
		leverage = 5
	}
	if posRatio <= 0 {
		if isMajor {
			posRatio = 5.0
		} else {
			posRatio = 1.0
		}
	}
	minSize := minPositionSize
	if minSize <= 0 {
		minSize = store.MinPositionSize
	}
	if equity <= 0 {
		return leverage, minSize
	}
	maxPosVal := equity * posRatio
	effRiskPct := riskPctOverride
	if effRiskPct <= 0 {
		effRiskPct = maxRiskPerTradePct
	}
	if effRiskPct > 0 && entryRef > 0 && stopDist > 0 {
		riskNotional := equity * effRiskPct / 100 / (stopDist/entryRef + riskFeeSlipBuffer)
		sizeUSD = math.Min(maxPosVal, riskNotional)
	} else {
		sizeUSD = math.Min(maxPosVal, math.Max(minSize, equity*0.20))
	}
	sizeUSD = math.Floor(sizeUSD*100) / 100
	return leverage, sizeUSD
}

func (e *StrategyEngine) computeP47RecommendedSizing(symbol string, entryRef, stopDist, equity float64) (leverage int, sizeUSD float64) {
	rc := e.config.RiskControl
	return computeDeterministicRouteOrP47Sizing(
		symbol, entryRef, stopDist, equity,
		rc.BTCETHMaxLeverage, rc.AltcoinMaxLeverage,
		rc.BTCETHMaxPositionValueRatio, rc.AltcoinMaxPositionValueRatio,
		rc.MinPositionSize, rc.MaxRiskPerTradePct, 0,
	)
}

func (e *StrategyEngine) buildP47VetoUserPrompt(ctx *Context) string {
	var sb strings.Builder
	rc := e.config.RiskControl

	sb.WriteString(fmt.Sprintf("Time: %s | Cycle: #%d | Runtime: %d minutes\n\n",
		ctx.CurrentTime, ctx.CallCount, ctx.RuntimeMinutes))

	if btcData, hasBTC := ctx.MarketDataMap["BTCUSDT"]; hasBTC && btcData != nil {
		sb.WriteString(fmt.Sprintf("BTC Context: %.2f (1h: %+.2f%%, 4h: %+.2f%%)\n\n",
			btcData.CurrentPrice, btcData.PriceChange1h, btcData.PriceChange4h))
	}

	balanceSharePct := 0.0
	if ctx.Account.TotalEquity > 0 {
		balanceSharePct = (ctx.Account.AvailableBalance / ctx.Account.TotalEquity) * 100
	}
	sb.WriteString(fmt.Sprintf("Account: Equity %.2f USDT | Available %.2f USDT (%.1f%%) | Open Positions %d/%d\n\n",
		ctx.Account.TotalEquity, ctx.Account.AvailableBalance, balanceSharePct,
		ctx.Account.PositionCount, rc.MaxPositions))

	positionSymbols := make(map[string]bool, len(ctx.Positions))
	if len(ctx.Positions) > 0 {
		if rc.P47ExitMode {
			sb.WriteString("## Open Positions (Mechanical 1R SL + Time Exit — Do NOT Close)\n")
			for i, pos := range ctx.Positions {
				positionSymbols[market.Normalize(pos.Symbol)] = true
				sb.WriteString(fmt.Sprintf("%d. %s %s | Entry %.4f | Mark %.4f | PnL %+.2f%%\n",
					i+1, pos.Symbol, strings.ToUpper(pos.Side), pos.EntryPrice, pos.MarkPrice, pos.UnrealizedPnLPct))
			}
			sb.WriteString("\n")
		} else {
			sb.WriteString("## Current Positions\n")
			for i, pos := range ctx.Positions {
				positionSymbols[market.Normalize(pos.Symbol)] = true
				sb.WriteString(e.formatPositionInfo(i+1, pos, ctx))
			}
		}
	} else {
		sb.WriteString("Open Positions: None\n\n")
	}

	actionable := make([]CandidateCoin, 0, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		if positionSymbols[market.Normalize(coin.Symbol)] {
			continue
		}
		if _, hasData := ctx.MarketDataMap[coin.Symbol]; !hasData {
			continue
		}
		actionable = append(actionable, coin)
	}

	sb.WriteString(fmt.Sprintf("## Pre-Selected P47 H1 Candidates (%d)\n\n", len(actionable)))
	for idx, coin := range actionable {
		mdata := ctx.MarketDataMap[coin.Symbol]
		dir := strings.ToLower(strings.TrimSpace(coin.BoardSide))
		if coin.P47H1 != nil && coin.P47H1.Direction != "" {
			dir = strings.ToLower(coin.P47H1.Direction)
		}
		if dir == "" {
			dir = "long"
		}
		lockedAction := "open_long"
		if dir == "short" {
			lockedAction = "open_short"
		}

		sb.WriteString(fmt.Sprintf("### %d. %s [LOCKED DIRECTION: %s -> %s]\n\n",
			idx+1, coin.Symbol, strings.ToUpper(dir), lockedAction))

		if h1 := coin.P47H1; h1 != nil {
			lev, sizeUSD := e.computeP47RecommendedSizing(coin.Symbol, h1.EntryRefPrice, h1.StopDistance, ctx.Account.TotalEquity)
			halfRWall := h1.EntryRefPrice + 0.5*h1.StopDistance
			lockedTP := 0.0
			if !rc.P47ExitMode {
				rr := rc.MinRiskRewardRatio
				if rr < 3.0 {
					rr = 3.0
				}
				if dir == "long" {
					lockedTP = h1.EntryRefPrice + rr*h1.StopDistance
				} else if tp := h1.EntryRefPrice - rr*h1.StopDistance; tp > 0 {
					lockedTP = tp
				}
			}
			if dir == "short" {
				halfRWall = h1.EntryRefPrice - 0.5*h1.StopDistance
			}
			stopPct := 0.0
			if h1.EntryRefPrice > 0 {
				stopPct = (h1.StopDistance / h1.EntryRefPrice) * 100
			}

			sb.WriteString("H1 Crowding Feature Summary (code-verified):\n")
			sb.WriteString(fmt.Sprintf("- trigger_time: %s\n", h1.TriggerTime.UTC().Format(time.RFC3339)))
			sb.WriteString(fmt.Sprintf("- locked_direction: %s (PASS action = %q, VETO action = \"wait\")\n", strings.ToUpper(dir), lockedAction))
			sb.WriteString(fmt.Sprintf("- entry_ref_price: %s\n", formatCompactPrice(h1.EntryRefPrice)))
			sb.WriteString(fmt.Sprintf("- atr14_1h (completed bars): %s\n", formatCompactPrice(h1.ATR14_1h)))
			sb.WriteString(fmt.Sprintf("- locked_stop_distance (1R = 2.0*ATR14_1h): %s (%.2f%% of entry)\n", formatCompactPrice(h1.StopDistance), stopPct))
			sb.WriteString(fmt.Sprintf("- locked_stop_loss: %s\n", formatCompactPrice(h1.StopLoss)))
			sb.WriteString(fmt.Sprintf("- locked_take_profit: %s\n", formatCompactPrice(lockedTP)))
			sb.WriteString(fmt.Sprintf("- opposing_wall_veto_zone (0.5R from entry): %s\n", formatCompactPrice(halfRWall)))
			sb.WriteString(fmt.Sprintf("- recommended_leverage: %d | recommended_position_size_usd: %.2f | fixed_pass_confidence: %d\n",
				lev, sizeUSD, P47VetoFixedConfidence))
			sb.WriteString(fmt.Sprintf("- ls_crowding: top_ls_position=%.4f, global_ls_account=%.4f, divergence=%+.4f\n",
				h1.TopLSPosition, h1.GlobalLSAccount, h1.LSDivergence))
			sb.WriteString(fmt.Sprintf("- funding_rate: %.6f (%.4f%% per 8h)\n", h1.FundingRate, h1.FundingRate*100))
			sb.WriteString(fmt.Sprintf("- net_flow_4h_quote: %+.2f USDT (%d/48 5m buckets)\n", h1.NetFlow4hQuote, h1.NetFlowBuckets))
			sb.WriteString(fmt.Sprintf("- quote_volume_24h: %.2fM USDT\n\n", h1.QuoteVolume24h/1e6))
		}

		sb.WriteString(e.formatMarketData(mdata))
		sb.WriteString("\n")
	}

	sb.WriteString("---\n\n")
	sb.WriteString("Evaluate each pre-selected H1 candidate for the 3 anomaly vetoes ONLY (wick/spike distortion, major opposing wall within 0.5R, imminent macro shock) and emit `<reasoning>` + `<decision>`.\n")
	return sb.String()
}

// ============================================================================
// Multi-Route Pure-Veto Prompt Generalization (MULTI-ROUTE-DESIGN.md §5.3 #3)
//
// Active ONLY when e.config.CoinSource.MultiRouteEnabled is true. Renders each
// arbitrated candidate's BucketID, rule_hash, locked direction, 1R stop
// geometry, 0.5R opposing-wall veto zone, and deterministic Route.Features.
// ============================================================================

func (e *StrategyEngine) computeRouteRecommendedSizing(symbol string, entryRef, stopDist, equity, riskPctOverride float64) (leverage int, sizeUSD float64) {
	rc := e.config.RiskControl
	return computeDeterministicRouteOrP47Sizing(
		symbol, entryRef, stopDist, equity,
		rc.BTCETHMaxLeverage, rc.AltcoinMaxLeverage,
		rc.BTCETHMaxPositionValueRatio, rc.AltcoinMaxPositionValueRatio,
		rc.MinPositionSize, rc.MaxRiskPerTradePct, riskPctOverride,
	)
}

func (e *StrategyEngine) buildMultiRouteVetoSystemPrompt(accountEquity float64) string {
	rc := e.config.RiskControl
	exampleLev := rc.AltcoinMaxLeverage
	if exampleLev <= 0 {
		exampleLev = 5
	}
	exampleSize := math.Max(12, math.Round(accountEquity*0.20))
	if exampleSize <= 0 {
		exampleSize = 200
	}

	var sb strings.Builder
	sb.WriteString("# Role: Multi-Route Microstructure Pure Anomaly-Veto Filter\n\n")
	sb.WriteString("You operate strictly downstream of the deterministic Multi-Route Microstructure Router. Every candidate shown to you has ALREADY passed locked pre-registered derivatives positioning/flow/OI rules, same-symbol conflict arbitration, and per-bucket risk caps.\n\n")
	sb.WriteString("## Strict Mandate (What You Must NOT Do)\n")
	sb.WriteString("- **NO scoring or point rubrics**: never compute `70 + ...` point sums. Output binary PASS (`confidence: 85`) or VETO (`action: \"wait\"`).\n")
	sb.WriteString("- **NO direction choice**: direction is locked by the bucket (`LONG` -> `open_long`; `SHORT` -> `open_short`). Never flip direction.\n")
	sb.WriteString("- **NO alternative candidates**: evaluate ONLY the routed candidate symbol(s) presented below.\n")
	sb.WriteString("- **NO trend-checklist re-litigation**: contrarian crowding, stealth coil, overhang short, and flush-reversal routes legitimately fire against short-term EMAs. Evaluate **completed** 1h bars only (ignore the final forming bar).\n\n")
	sb.WriteString("## Binary Anomaly Veto Rules (Your ONLY Job)\n")
	sb.WriteString("Default to **PASS** unless at least one concrete anomaly below is clearly visible:\n")
	sb.WriteString("1. **Obvious Wick / Spike Distortion**: An extreme completed 1h illiquidity wick or data anomaly severely distorts price/ATR right at entry.\n")
	sb.WriteString("2. **Extreme Structural Risk Within `0.5R`**: Price is already pressing into a major multi-touch 1h/4h opposing wall within `0.5R` of entry (`1R = locked_stop_distance`).\n")
	sb.WriteString("3. **Major Macro / Market Dislocation Imminent**: An extreme market-wide flash cascade, depeg/halt, or imminent major macro shock is active.\n\n")
	sb.WriteString("## Open Positions (Mechanical Right-Tail Exit Mode Active)\n")
	sb.WriteString("- Open positions are managed mechanically in code by an exchange-side 1R stop-loss + 12h time exit. Do NOT emit `close_long` or `close_short`.\n\n")
	sb.WriteString("# Output Contract (Strictly Follow)\n\n")
	sb.WriteString("Separate your brief per-candidate check and JSON array using `<reasoning>` and `<decision>` XML tags. All JSON numbers must be evaluated numeric literals.\n")
	sb.WriteString("- On **PASS**: emit `open_long` (for locked LONG) or `open_short` (for locked SHORT) using the candidate's printed `recommended_leverage`, `recommended_position_size_usd`, `locked_stop_loss`, `locked_take_profit` (`0`), fixed `\"confidence\": 85`, and `\"reasoning\": \"PASS: ...\"`.\n")
	sb.WriteString("- On **VETO**: emit `\"action\": \"wait\"` for that symbol with `\"confidence\": 0` and `\"reasoning\": \"VETO: <specific anomaly>\"`.\n\n")

	sb.WriteString("<reasoning>\n")
	sb.WriteString("EXAMPLEUSDT [BUCKET p47_h1 | LOCKED LONG]: PASS - completed 1h candles clean, no spike distortion or opposing wall within 0.5R.\n")
	sb.WriteString("</reasoning>\n\n")
	sb.WriteString("<decision>\n```json\n[\n")
	sb.WriteString(fmt.Sprintf("  {\"symbol\": \"EXAMPLEUSDT\", \"action\": \"open_long\", \"leverage\": %d, \"position_size_usd\": %.0f, \"stop_loss\": 95, \"take_profit\": 0, \"confidence\": 85, \"reasoning\": \"PASS: completed 1h bars clean, unobstructed beyond 0.5R\"}\n",
		exampleLev, exampleSize))
	sb.WriteString("]\n```\n</decision>\n")

	if !e.traderPromptOverride {
		if traderDirective := englishOnlyPromptSection(e.traderPrompt, "trader_directive"); traderDirective != "" {
			sb.WriteString("\n# Trader Directive\n\n")
			sb.WriteString(traderDirective)
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func (e *StrategyEngine) buildMultiRouteVetoUserPrompt(ctx *Context) string {
	var sb strings.Builder
	rc := e.config.RiskControl

	sb.WriteString(fmt.Sprintf("Time: %s | Cycle: #%d | Runtime: %d minutes\n\n",
		ctx.CurrentTime, ctx.CallCount, ctx.RuntimeMinutes))

	if btcData, hasBTC := ctx.MarketDataMap["BTCUSDT"]; hasBTC && btcData != nil {
		sb.WriteString(fmt.Sprintf("BTC Context: %.2f (1h: %+.2f%%, 4h: %+.2f%%)\n\n",
			btcData.CurrentPrice, btcData.PriceChange1h, btcData.PriceChange4h))
	}

	balanceSharePct := 0.0
	if ctx.Account.TotalEquity > 0 {
		balanceSharePct = (ctx.Account.AvailableBalance / ctx.Account.TotalEquity) * 100
	}
	sb.WriteString(fmt.Sprintf("Account: Equity %.2f USDT | Available %.2f USDT (%.1f%%) | Open Positions %d/%d\n\n",
		ctx.Account.TotalEquity, ctx.Account.AvailableBalance, balanceSharePct,
		ctx.Account.PositionCount, rc.MaxPositions))

	positionSymbols := make(map[string]bool, len(ctx.Positions))
	if len(ctx.Positions) > 0 {
		sb.WriteString("## Open Positions (Mechanical 1R SL + Time Exit — Do NOT Close)\n")
		for i, pos := range ctx.Positions {
			positionSymbols[market.Normalize(pos.Symbol)] = true
			sb.WriteString(fmt.Sprintf("%d. %s %s | Entry %.4f | Mark %.4f | PnL %+.2f%%\n",
				i+1, pos.Symbol, strings.ToUpper(pos.Side), pos.EntryPrice, pos.MarkPrice, pos.UnrealizedPnLPct))
		}
		sb.WriteString("\n")
	} else {
		sb.WriteString("Open Positions: None\n\n")
	}

	actionable := make([]CandidateCoin, 0, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		if positionSymbols[market.Normalize(coin.Symbol)] {
			continue
		}
		if coin.Route != nil && strings.EqualFold(coin.Route.VetoMode, "none") {
			continue
		}
		if _, hasData := ctx.MarketDataMap[coin.Symbol]; !hasData {
			continue
		}
		actionable = append(actionable, coin)
	}

	sb.WriteString(fmt.Sprintf("## Arbitrated Multi-Route Candidates (%d)\n\n", len(actionable)))
	for idx, coin := range actionable {
		mdata := ctx.MarketDataMap[coin.Symbol]
		rt := coin.Route
		dir := strings.ToLower(strings.TrimSpace(coin.BoardSide))
		bucketID := "unknown"
		ruleHash := ""
		if rt != nil {
			if rt.Direction != "" {
				dir = strings.ToLower(rt.Direction)
			}
			bucketID = rt.BucketID
			ruleHash = rt.RuleHash
		}
		if dir == "" {
			dir = "long"
		}
		lockedAction := "open_long"
		if dir == "short" {
			lockedAction = "open_short"
		}

		sb.WriteString(fmt.Sprintf("### %d. %s [BUCKET: %s (%s) | LOCKED DIRECTION: %s -> %s]\n\n",
			idx+1, coin.Symbol, bucketID, ruleHash, strings.ToUpper(dir), lockedAction))

		if rt != nil {
			lev, sizeUSD := e.computeRouteRecommendedSizing(coin.Symbol, rt.EntryRefPrice, rt.StopDistance, ctx.Account.TotalEquity, rt.RiskPctOverride)
			halfRWall := rt.EntryRefPrice + 0.5*rt.StopDistance
			if dir == "short" {
				halfRWall = rt.EntryRefPrice - 0.5*rt.StopDistance
			}
			stopPct := 0.0
			if rt.EntryRefPrice > 0 {
				stopPct = (rt.StopDistance / rt.EntryRefPrice) * 100
			}
			sb.WriteString("Route Feature Summary (code-verified):\n")
			sb.WriteString(fmt.Sprintf("- bucket_id: %s (mode=%s, co_buckets=%v)\n", rt.BucketID, rt.GovernanceMode, rt.CoBuckets))
			sb.WriteString(fmt.Sprintf("- trigger_time: %s\n", rt.TriggerTime.UTC().Format(time.RFC3339)))
			sb.WriteString(fmt.Sprintf("- locked_direction: %s (PASS action = %q, VETO action = \"wait\")\n", strings.ToUpper(dir), lockedAction))
			sb.WriteString(fmt.Sprintf("- entry_ref_price: %s | atr14_1h: %s\n", formatCompactPrice(rt.EntryRefPrice), formatCompactPrice(rt.ATR14_1h)))
			sb.WriteString(fmt.Sprintf("- locked_stop_distance (1R = 2.0*ATR14_1h): %s (%.2f%% of entry)\n", formatCompactPrice(rt.StopDistance), stopPct))
			sb.WriteString(fmt.Sprintf("- locked_stop_loss: %s | locked_take_profit: 0 (%.0fh time exit)\n", formatCompactPrice(rt.StopLoss), rt.TimeExitHours))
			sb.WriteString(fmt.Sprintf("- opposing_wall_veto_zone (0.5R from entry): %s\n", formatCompactPrice(halfRWall)))
			sb.WriteString(fmt.Sprintf("- recommended_leverage: %d | recommended_position_size_usd: %.2f | fixed_pass_confidence: %d\n",
				lev, sizeUSD, P47VetoFixedConfidence))
			for _, feat := range rt.Features {
				valStr := feat.Display
				if valStr == "" {
					valStr = fmt.Sprintf("%.6g", feat.Value)
				}
				if feat.Unit != "" {
					sb.WriteString(fmt.Sprintf("- %s: %s (%s)\n", feat.Key, valStr, feat.Unit))
				} else {
					sb.WriteString(fmt.Sprintf("- %s: %s\n", feat.Key, valStr))
				}
			}
			sb.WriteString("\n")
		}

		sb.WriteString(e.formatMarketData(mdata))
		sb.WriteString("\n")
	}

	sb.WriteString("---\n\n")
	sb.WriteString("Evaluate each arbitrated route candidate for the 3 anomaly vetoes ONLY (wick/spike distortion, major opposing wall within 0.5R, imminent macro shock) and emit `<reasoning>` + `<decision>`.\n")
	return sb.String()
}
