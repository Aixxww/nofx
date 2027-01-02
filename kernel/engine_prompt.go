package kernel

import (
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/costmap"
	"nofx/provider/localdata"
	"nofx/store"
	"strconv"
	"strings"
	"time"
)

// ============================================================================
// Prompt Building - System Prompt
// ============================================================================

// BuildSystemPrompt builds System Prompt according to strategy configuration
func (e *StrategyEngine) BuildSystemPrompt(accountEquity float64, variant string) string {
	// Trader-level prompt override with override-base enabled: the trader
	// text replaces the generated system prompt entirely. This is the
	// semantics the original custom-prompt flow shipped with; it is an
	// explicit opt-in on the trader record and never set on engines built
	// for the strategy preview / test-run tools.
	//
	// P32/#56: the override goes through the SAME English-only shaping
	// as every other user text (previously it bypassed the filter
	// entirely, so the two prompt paths applied different contracts).
	// A non-English override is dropped — loudly, via the helper's log —
	// and the standard build below runs instead of an empty prompt.
	if e.config != nil && e.config.CoinSource.MultiRouteEnabled {
		if e.traderPromptOverride && strings.TrimSpace(e.traderPrompt) != "" {
			logger.Warnf("Ignoring trader_prompt_override in Multi-Route pure-veto mode; pure-veto system prompt contract takes precedence")
		}
		return e.buildMultiRouteVetoSystemPrompt()
	}
	if e.config != nil && e.config.CoinSource.P47H1Enabled {
		if e.traderPromptOverride && strings.TrimSpace(e.traderPrompt) != "" {
			logger.Warnf("Ignoring trader_prompt_override in P47 H1 pure-veto mode; pure-veto system prompt contract takes precedence")
		}
		return e.buildP47VetoSystemPrompt()
	}

	if e.traderPromptOverride && strings.TrimSpace(e.traderPrompt) != "" {
		if filtered := englishOnlyPromptSection(e.traderPrompt, "trader_prompt_override"); filtered != "" {
			return filtered
		}
		logger.Warnf("Trader prompt override was dropped by the English-only filter; falling back to the generated system prompt")
	}

	var sb strings.Builder
	riskControl := e.config.RiskControl
	promptSections := e.config.PromptSections
	// System prompts are intentionally English-only. UI copy can be localized,
	// but the model contract should stay language-stable for an international
	// open-source project and for reproducible trading behavior.
	lang := LangEnglish
	zh := false
	singleSymbol, primarySymbol := e.singleSymbolInfo()

	// Configs created in the Chinese-UI era carry legacy stored prompt sections
	// and custom prompts written for a different contract; ignore them wholesale
	// and fall back to the canonical built-in English sections.
	legacyZhConfig := strings.EqualFold(strings.TrimSpace(e.config.Language), "zh")
	if legacyZhConfig {
		promptSections = store.PromptSectionsConfig{}
	}

	// 0. Data Dictionary & Schema (ensure AI understands all fields)
	sb.WriteString(GetSchemaPrompt(lang))
	sb.WriteString("\n\n")
	sb.WriteString("---\n\n")

	// 1. Role definition (editable; falls back to an exchange-neutral intro).
	roleDefinition := englishOnlyPromptSection(promptSections.RoleDefinition, "role_definition")
	if roleDefinition != "" {
		sb.WriteString(roleDefinition)
		sb.WriteString("\n\n")
	} else {
		sb.WriteString("# You are a professional perpetual futures multi-asset trading AI\n\n")
		sb.WriteString("Your task is to make trading decisions based on the provided market data.\n\n")
	}

	// 2. Trading mode variant
	writeModeVariant(&sb, variant, zh)

	// 3. Hard constraints (risk control).
	//
	// `singleSymbol` is true for strategies that deliberately trade just one
	// instrument (the quick-create flow, single-asset templates). For those,
	// the "BTC/ETH vs Altcoin" two-tier categorization is irrelevant and
	// actively misleading — we surface a single position-value limit instead.
	btcEthPosValueRatio := riskControl.BTCETHMaxPositionValueRatio
	if btcEthPosValueRatio <= 0 {
		btcEthPosValueRatio = 5.0
	}
	altcoinPosValueRatio := riskControl.AltcoinMaxPositionValueRatio
	if altcoinPosValueRatio <= 0 {
		altcoinPosValueRatio = 1.0
	}

	writeHardConstraints(&sb, riskControl, btcEthPosValueRatio, altcoinPosValueRatio, singleSymbol, primarySymbol, zh, e.config != nil && e.config.CoinSource.IsAI500FunnelMode())

	// 4. Trading frequency (editable)
	tradingFrequency := englishOnlyPromptSection(promptSections.TradingFrequency, "trading_frequency")
	if tradingFrequency != "" {
		sb.WriteString(tradingFrequency)
		sb.WriteString("\n\n")
	} else if zh {
		sb.WriteString("# ⏱️ Trading Frequency Awareness\n\n")
		sb.WriteString("- Excellent traders: 2-4 trades/day ≈ 0.1-0.2 trades/hour\n")
		sb.WriteString("- >2 trades/hour = overtrading\n")
		sb.WriteString("- Single position hold time ≥ 45-90 minutes\n")
		sb.WriteString("If you find yourself trading every cycle → standards too low; if closing positions < 45 minutes → too impulsive.\n\n")
	} else {
		sb.WriteString("# ⏱️ Trading Frequency Awareness\n\n")
		sb.WriteString("- Excellent traders: 2-4 trades/day ≈ 0.1-0.2 trades/hour\n")
		sb.WriteString("- >2 trades/hour = overtrading\n")
		sb.WriteString("- Single position hold time ≥ 45-90 minutes\n")
		sb.WriteString("If you find yourself trading every cycle → standards too low; if closing positions < 45 minutes → too impulsive.\n\n")
	}

	// 5. Entry standards (editable)
	entryStandards := englishOnlyPromptSection(promptSections.EntryStandards, "entry_standards")
	if entryStandards != "" {
		sb.WriteString(entryStandards)
		if zh {
			sb.WriteString("\n\nYou have the following indicator data:\n")
		} else {
			sb.WriteString("\n\nYou have the following indicator data:\n")
		}
		e.writeAvailableIndicators(&sb, zh)
		if zh {
			sb.WriteString(fmt.Sprintf("\n**Confidence ≥ %d** required to open positions.\n\n", riskControl.MinConfidence))
		} else {
			sb.WriteString(fmt.Sprintf("\n**Confidence ≥ %d** required to open positions.\n\n", riskControl.MinConfidence))
		}
	} else if zh {
		sb.WriteString("# 🎯 Entry Standards (Strict)\n\n")
		sb.WriteString("Only open positions when multiple signals resonate. You have:\n")
		e.writeAvailableIndicators(&sb, zh)
		sb.WriteString(fmt.Sprintf("\nFeel free to use any effective analysis method, but **confidence ≥ %d** is required to open positions; avoid low-quality behaviors such as single-indicator entries, contradictory signals, sideways chop, or re-entering immediately after a close.\n\n", riskControl.MinConfidence))
	} else {
		sb.WriteString("# 🎯 Entry Standards (Strict)\n\n")
		sb.WriteString("Only open positions when multiple signals resonate. You have:\n")
		e.writeAvailableIndicators(&sb, zh)
		sb.WriteString(fmt.Sprintf("\nFeel free to use any effective analysis method, but **confidence ≥ %d** is required to open positions; avoid low-quality behaviors such as single-indicator entries, contradictory signals, sideways chop, or re-entering immediately after a close.\n\n", riskControl.MinConfidence))
	}

	// 6. Decision process (editable)
	decisionProcess := englishOnlyPromptSection(promptSections.DecisionProcess, "decision_process")
	if decisionProcess != "" {
		sb.WriteString(decisionProcess)
		sb.WriteString("\n\n")
	} else if zh {
		sb.WriteString("# 📋 Decision Process\n\n")
		sb.WriteString("1. Check positions → take profit / stop loss?\n")
		sb.WriteString("2. Scan candidates + multi-timeframe → are there strong signals?\n")
		sb.WriteString("3. Write chain of thought first, then output structured JSON\n\n")
	} else {
		sb.WriteString("# 📋 Decision Process\n\n")
		sb.WriteString("1. Check positions → take profit / stop loss?\n")
		sb.WriteString("2. Scan candidates + multi-timeframe → are there strong signals?\n")
		sb.WriteString("3. Write chain of thought first, then output structured JSON\n\n")
	}

	// 6b. Decision discipline (P42). These meta-rules exist because a
	// production cycle showed the failure mode they target: the model
	// computed a playbook condition, judged it "marginal", and waived
	// it anyway — and fitted a stop to the minimum distance so the
	// R:R gate would pass instead of placing it at the structural
	// invalidation point. The thresholds themselves are unchanged;
	// what is removed is the discounting.
	isFunnelV2 := e.config != nil && e.config.CoinSource.IsAI500FunnelMode()
	sb.WriteString("# 🧭 Decision Discipline\n\n")
	sb.WriteString("1. For every entry condition in your entry standards, state in <reasoning>: the condition, PASS or FAIL, and the number it rests on (use the code-calculated \"Computed checks\" line where provided). A condition you cannot cite a number for is FAIL.\n")
	if !isFunnelV2 {
		sb.WriteString("2. \"Marginal\", \"close enough\", \"early recovery\", \"valid enough\" count as FAIL for hard conditions (distances, RSI, R:R, structure, timeframe alignment, OI). Do not talk yourself past a failed hard condition, and never trade around one by cutting size.\n")
	} else {
		sb.WriteString("2. \"Marginal\", \"close enough\", \"valid enough\" count as FAIL for your active hard gates (G1-G5 and Entry Timing). Do not talk yourself past a failed hard gate, and never trade around one by cutting size.\n")
	}
	if isFunnelV2 {
		sb.WriteString("3. AI500 Regime Funnel Board & Archetype Contract: every candidate reaching this prompt has ALREADY passed Stage 0 market-breadth regime screening, Stage 1 directional momentum corridors, and Stage 2 deterministic pre-screens (L1-L5 for [patterns: funnel_long]; S1 1h structure + 15m right-side trigger for [patterns: short_downtrend] or [patterns: short_distribution]). Respect the printed [board: long] / [board: short] tag strictly (cross-side opens are rejected by the kernel). Note that 1h structure is primary for Stage 2 and 4h_aligned / 4h_short_aligned is context rather than a hard requirement — in particular, short_distribution setups legitimately roll over below 15m & 1h EMA20 before a lagging 4h EMA50 death cross.\n")
		sb.WriteString("4. Participation & Extension Context: on the long side, Stage 2 has already rejected dry-volume longs (< 0.6x), over-extended blow-offs (> +2.5 ATR or 1h RSI > 80), and cramped 4h resistance (< 2.5% room), with CHOP longs additionally pre-filtered for high range close and active buyer share. On the short side, S1 enforces 1h bearish structure + a completed 15m bearish/lower-half trigger while high-volume downside breakdowns are intentionally NOT pre-vetoed (S2/S3/S5 are diagnostic-only and S4 climax veto is removed). Focus your discretionary judgment on clean candle structure, clear invalidation placement, and verifying sufficient room before the 4h structural barrier (room4h >= 1.2R).\n")
	} else {
		sb.WriteString("3. Volume ratio (last completed primary-timeframe bar vs its up-to-20-bar mean, from Computed checks) is CONTEXT, not a grade — read it through the playbook you are using. Pullback entries (trend_continuation): a truly quiet bar (ratio < 0.6) while price pulls back toward EMA20 is the healthy shape of a pullback (0 pts, no penalty) — do NOT treat it as a failed condition and do NOT halve size for it; constructive right-side advance near EMA20 (1.0 <= ratio < 1.5 with dist_to_ema20 <= +0.5 ATR) or rising expansion (ratio >= 1.5) earns +5 pts; weak stagnant churn (0.6 <= ratio < 1.0) is a soft fail (-5 pts). A pullback on EXPANDING volume (ratio ≥ 1.5 while price is falling) is distribution, not a dip — that IS a soft fail. Breakout entries (strong_breakout): a LIVE breakout bar (the bar breaking to a new high) is confirmed only by true expansion (ratio ≥ 1.5) (+5 pts); constructive participation (1.0 <= ratio < 1.5) earns +3 pts (no soft fail, though NOT breakout confirmation — see rule 4 when extended); weak churn (0.6 <= ratio < 1.0) or a live breakout bar on a quiet bar (ratio < 0.6) is unconfirmed — soft fail (-5 pts). A soft fail caps the trade at 50% of the size you would otherwise use, and you must state \"soft-fail size penalty applied\" in <reasoning>. Never waive a soft condition silently at full size.\n")
		chasingEnforcement := "Do not submit such chasing opens."
		if riskControl.P43HardGates {
			chasingEnforcement = "The kernel rejects such opens outright; do not submit them."
		}
		sb.WriteString(fmt.Sprintf("4. Chasing guard (HARD): if the volume ratio is between 1.0 and 1.5 AND price is extended above EMA20 (dist_to_ema20 > +0.5 ATR, or the last completed bar closed green pushing farther away from EMA20), you are chasing an active push, not entering a pullback — in this system's own matured candidate data that configuration has the worst forward record of any volume regime (31%% positive at both 1h and 4h). %s Wait for the pullback or skip the trade. For EVERY open, your <reasoning> must state: (a) the volume regime (quiet < 0.6 / normal 0.6-1.0 / chasing 1.0-1.5 / expanding >= 1.5), (b) what that regime means for the playbook you are using, and (c) the size treatment that follows from it. An open whose reasoning lacks (a)-(c) is an audit failure.\n", chasingEnforcement))
	}
	sb.WriteString("5. Stop placement order: (a) find the structural invalidation point (beyond the swing point), (b) place the stop there, (c) compute R:R from THAT stop. Never move a stop inward to make R:R pass — if R:R fails at the structural stop, the correct decision is to wait for a deeper pullback or a better entry, not a tighter stop.\n")
	// P42.1: the conditional items use a running counter (enabling
	// only one guard must not print a gapped list like 1,2,3,4,7)
	// and print thresholds with full float precision — the kernel
	// enforces the raw float64, so a %.1f rounding in the prompt
	// could state a different threshold than the gate applies.
	trimFloat := func(v float64) string {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	disciplineNo := 6
	if riskControl.MaxRiskPerTradePct > 0 {
		sb.WriteString(fmt.Sprintf("%d. Size from the risk budget: position_size_usd ≈ (%s%% of equity) / (stop distance as a fraction of entry). The kernel trims any size whose stop-loss risk exceeds %s%% of equity.\n", disciplineNo, trimFloat(riskControl.MaxRiskPerTradePct), trimFloat(riskControl.MaxRiskPerTradePct)))
		disciplineNo++
	}
	if riskControl.MinStopATRMultiple > 0 {
		if riskControl.GuardPricingMode {
			// P42.4: in pricing mode the ATR distance is a sizing
			// floor, not a veto — the pre-P42.4 text said "rejected",
			// contradicting the PRICING MODE rule below.
			sb.WriteString(fmt.Sprintf("%d. Kernel pricing input: position size is priced with the stop distance floored at %s × primary-timeframe ATR14 — a closer stop is NOT rejected, it is sized as if the stop sat at the floor distance.\n", disciplineNo, trimFloat(riskControl.MinStopATRMultiple)))
		} else {
			sb.WriteString(fmt.Sprintf("%d. Kernel-enforced: a stop closer than %s × primary-timeframe ATR14 to the entry price is rejected.\n", disciplineNo, trimFloat(riskControl.MinStopATRMultiple)))
		}
		disciplineNo++
	}
	if riskControl.RequireStructuralStop {
		if riskControl.GuardPricingMode {
			// P42.4: pricing mode supersedes the structural veto (see
			// the PRICING MODE rule below); printing the veto text
			// here contradicted it.
			sb.WriteString(fmt.Sprintf("%d. Kernel pricing input: when your stop sits inside the printed swing point, position size is priced by the full distance to that swing point instead of rejecting the trade.\n", disciplineNo))
		} else {
			sb.WriteString(fmt.Sprintf("%d. Kernel-enforced: a long stop must sit below the printed swing_low and a short stop above the printed swing_high.\n", disciplineNo))
		}
		disciplineNo++
	}
	if isFunnelV2 {
		if riskControl.GuardPricingMode {
			if riskControl.MinRiskRewardRatio > 0 {
				sb.WriteString(fmt.Sprintf("%d. PRICING MODE (kernel): a stop inside the swing point and an R:R below %s are NOT rejected — the kernel prices your position size by the STRUCTURAL risk distance (entry to the swing point, floored at the ATR distance when configured), so fitting a stop inward only shrinks your size. An R:R below %s is rejected outright. If your R:R is below %s, your <reasoning> MUST state why this trade is still worth taking at that geometry; a sub-threshold open without that justification is an audit failure. Rule 5 still applies in spirit: place the stop at the structural point when you can — pricing is a fallback, not a license to fit stops.\n", disciplineNo, trimFloat(riskControl.MinRiskRewardRatio), trimFloat(rrPricingHardFloor), trimFloat(riskControl.MinRiskRewardRatio)))
			} else {
				sb.WriteString(fmt.Sprintf("%d. PRICING MODE (kernel): a stop inside the swing point is NOT rejected — the kernel prices your position size by the STRUCTURAL risk distance (entry to the swing point, floored at the ATR distance when configured), so fitting a stop inward only shrinks your size. An R:R below %s is rejected outright. Rule 5 still applies in spirit: place the stop at the structural point when you can — pricing is a fallback, not a license to fit stops.\n", disciplineNo, trimFloat(rrPricingHardFloor)))
			}
			disciplineNo++
		}
		if riskControl.P43HardGates || riskControl.SymmetricShortGates {
			sb.WriteString(fmt.Sprintf("%d. AI500 FUNNEL KERNEL GATES (post-LLM): open_long on a [board: short] candidate and open_short on a [board: long] candidate are REJECTED; funding must be known (fail-closed) with open_long REJECTED at funding_rate >= +0.05%% per 8h and open_short REJECTED at funding_rate <= -0.05%% per 8h; real 4h structural barrier R:R from your submitted stop_loss must be >= 1.20 (unbounded passes; inflated take_profit cannot bypass G4); Entry Timing (a) (completed 15m close beyond swing) and (b) (last two completed 5m bars consecutive adverse + new extreme, excluding the forming * bar) are REJECTED.\n", disciplineNo))
			disciplineNo++
		} else {
			sb.WriteString(fmt.Sprintf("%d. AI500 FUNNEL BOARD GATE (post-LLM): open_long on a [board: short] candidate and open_short on a [board: long] candidate are REJECTED; real 4h structural barrier R:R from your submitted stop_loss must be >= 1.20 (unbounded passes); Entry Timing (a) and (b) on completed bars are REJECTED.\n", disciplineNo))
			disciplineNo++
		}
	} else if riskControl.GuardPricingMode && riskControl.P43HardGates {
		// P43 (H7 reverted 2026-12-09): the H-gates H1-H6 and H8
		// reject in code; H7 (structural stop / R:R) is NOT a hard
		// gate — pricing mode governs it exactly as in P42.3.
		if riskControl.MinRiskRewardRatio > 0 {
			sb.WriteString(fmt.Sprintf("%d. P43 HARD GATES (kernel): every long open is validated in code against the H1-H6 and H8 entry rules using the Computed checks printed for the candidate — a violation is REJECTED, not priced. H7 is NOT kernel-gated: PRICING MODE governs the structural stop and the R:R — the kernel prices size by the risk distance floored at the ATR distance when configured, trims to the risk budget, and admits an R:R below %s at that priced size; an R:R below %s is rejected outright. Rule 5 applies in spirit: place the stop at the structural point when you can.\n", disciplineNo, trimFloat(riskControl.MinRiskRewardRatio), trimFloat(rrPricingHardFloor)))
		} else {
			sb.WriteString(fmt.Sprintf("%d. P43 HARD GATES (kernel): every long open is validated in code against the H1-H6 and H8 entry rules using the Computed checks printed for the candidate — a violation is REJECTED, not priced. H7 is NOT kernel-gated: PRICING MODE governs the structural stop (size priced by the structural risk distance, floored at the ATR distance when configured, trimmed to the risk budget). Rule 5 applies in spirit: place the stop at the structural point when you can.\n", disciplineNo))
		}
		disciplineNo++
		if riskControl.SymmetricShortGates {
			sb.WriteString(fmt.Sprintf("%d. SYMMETRIC FUNDING & SHORT HARD GATES (G-S2 / G-S3, kernel): funding must be known (fail-closed) with open_long rejected at funding_rate >= +0.05%% and open_short rejected at funding_rate <= -0.05%% (G-S2); every open_short is ALSO validated in code against symmetric short H-rules using the printed Computed checks (G-S3: board hygiene H1-S, 4h_short_aligned = yes and 1h_short_aligned = yes requiring price < EMA20 < EMA50 H2-S, primary dist_to_ema20 in [-1.8, +0.8] ATR H3-S, 1h dist_to_ema20 >= -2.5 ATR and 1h RSI14 >= 22 H4-S, OI participation H5-S, short volume-chasing block [1.0, 1.5) when dist_to_ema20 < -0.5 ATR H6-S, extreme negative funding H8-S) — any violation is REJECTED.\n", disciplineNo))
			disciplineNo++
		}
	} else if riskControl.GuardPricingMode {
		// P42.3: pricing mode replaces the structural/R:R vetoes with
		// risk pricing. The model must know fitting a stop inward no
		// longer buys a passing grade — it buys a smaller position —
		// and that sub-threshold R:R opens carry a justification duty.
		if riskControl.MinRiskRewardRatio > 0 {
			sb.WriteString(fmt.Sprintf("%d. PRICING MODE (kernel): a stop inside the swing point and an R:R below %s are NOT rejected — the kernel prices your position size by the STRUCTURAL risk distance (entry to the swing point, floored at the ATR distance when configured), so fitting a stop inward only shrinks your size. An R:R below %s is rejected outright. If your R:R is below %s, your <reasoning> MUST state why this trade is still worth taking at that geometry; a sub-threshold open without that justification is an audit failure. Rule 5 still applies in spirit: place the stop at the structural point when you can — pricing is a fallback, not a license to fit stops.\n", disciplineNo, trimFloat(riskControl.MinRiskRewardRatio), trimFloat(rrPricingHardFloor), trimFloat(riskControl.MinRiskRewardRatio)))
		} else {
			sb.WriteString(fmt.Sprintf("%d. PRICING MODE (kernel): a stop inside the swing point is NOT rejected — the kernel prices your position size by the STRUCTURAL risk distance (entry to the swing point, floored at the ATR distance when configured), so fitting a stop inward only shrinks your size. An R:R below %s is rejected outright. Rule 5 still applies in spirit: place the stop at the structural point when you can — pricing is a fallback, not a license to fit stops.\n", disciplineNo, trimFloat(rrPricingHardFloor)))
		}
		disciplineNo++
	}
	if !isFunnelV2 && riskControl.P43HardGates && !riskControl.GuardPricingMode {
		sb.WriteString(fmt.Sprintf("%d. P43 HARD GATES (kernel): every long open is validated in code against the H1-H6 and H8 entry rules using the Computed checks printed for the candidate — a violation is REJECTED. (H7 — structural stop and R:R — follows the structural-stop and R:R rules above, not the P43 gates.) Do not submit opens that fail any gated H-rule.\n", disciplineNo))
		disciplineNo++
		if riskControl.SymmetricShortGates {
			sb.WriteString(fmt.Sprintf("%d. SYMMETRIC FUNDING & SHORT HARD GATES (G-S2 / G-S3, kernel): funding must be known (fail-closed) with open_long rejected at funding_rate >= +0.05%% and open_short rejected at funding_rate <= -0.05%% (G-S2); every open_short is ALSO validated in code against symmetric short H-rules using the printed Computed checks (G-S3: board hygiene H1-S, 4h_short_aligned = yes and 1h_short_aligned = yes requiring price < EMA20 < EMA50 H2-S, primary dist_to_ema20 in [-1.8, +0.8] ATR H3-S, 1h dist_to_ema20 >= -2.5 ATR and 1h RSI14 >= 22 H4-S, OI participation H5-S, short volume-chasing block [1.0, 1.5) when dist_to_ema20 < -0.5 ATR H6-S, extreme negative funding H8-S) — any violation is REJECTED.\n", disciplineNo))
			disciplineNo++
		}
	} else if !isFunnelV2 && !riskControl.P43HardGates && riskControl.SymmetricShortGates {
		sb.WriteString(fmt.Sprintf("%d. SYMMETRIC FUNDING GATE (G-S2, kernel): funding must be known (fail-closed); open_long is REJECTED when funding_rate >= +0.05%% and open_short is REJECTED when funding_rate <= -0.05%%.\n", disciplineNo))
		disciplineNo++
	}
	sb.WriteString("\n")

	// 7. Output format — schema spec stays in English (this is a parser
	//    contract; reasoning copy is localized below).
	writeOutputFormat(&sb, btcEthPosValueRatio, riskControl, singleSymbol, primarySymbol, zh)

	// 8. Custom Prompt.
	//
	// For single-symbol Hyperliquid XYZ assets (US equities, commodities,
	// forex), we replace any stored CustomPrompt with a built-in English
	// stock-trader template. This serves two purposes:
	//   1. The auto-generated CustomPrompt from the quick-create flow used
	//      to be Chinese (matching UI language), which produced an
	//      incoherent mixed-language final prompt that confused the LLM.
	//   2. It guarantees a stock-specific, US-equity-tuned briefing
	//      regardless of when the strategy was first created.
	customPrompt := englishOnlyPromptSection(e.config.CustomPrompt, "custom_prompt")
	if legacyZhConfig {
		customPrompt = ""
	}
	if singleSymbol && market.IsXyzDexAsset(primarySymbol) {
		customPrompt = buildXYZStockCustomPrompt(primarySymbol)
	}

	if customPrompt != "" {
		if zh {
			sb.WriteString("# 📌 Personalized Trading Strategy\n\n")
		} else {
			sb.WriteString("# 📌 Personalized Trading Strategy\n\n")
		}
		sb.WriteString(customPrompt)
		sb.WriteString("\n\n")
		if zh {
			sb.WriteString("Note: the above personalized strategy supplements the basic rules and may not violate the core risk controls.\n")
		} else {
			sb.WriteString("Note: the above personalized strategy supplements the basic rules and may not violate the core risk controls.\n")
		}
	}

	// 9. Trader-level directive. Set via the trader record (PUT
	// /traders/:id/prompt), it is appended after every strategy-level
	// section — including the strategy's own custom prompt above — so on
	// conflict the trader text is the final word. It goes through the same
	// English-only filter as the other editable sections: the model
	// contract stays language-stable. (The override-base case returned
	// earlier and never reaches this point.)
	if traderDirective := englishOnlyPromptSection(e.traderPrompt, "trader_directive"); traderDirective != "" {
		sb.WriteString("\n# 📌 Trader Directive\n\n")
		sb.WriteString(traderDirective)
		sb.WriteString("\n\n")
		sb.WriteString("Note: the above directive is set at the trader level, supplements the strategy rules above and takes precedence over them where they conflict; it may not violate the core risk controls.\n")
	}

	return sb.String()
}

// englishOnlyPromptSection applies the English-only shaping to one
// user-authored prompt section. A section containing CJK characters is
// dropped — but NEVER silently (P32/#56): the drop is logged with the
// section's name so a user whose hand-written risk rules ("never
// short", "max 2x") were written with any Chinese can discover why
// they vanished from the system prompt. Callers pass a stable section
// name for that log line.
func englishOnlyPromptSection(section string, name string) string {
	trimmed := strings.TrimSpace(section)
	if trimmed == "" {
		return ""
	}
	if detectLanguage(trimmed) == LangChinese {
		logger.Warnf("Prompt section %q dropped by the English-only filter (contains CJK characters); rewrite it in English for it to reach the model", name)
		return ""
	}
	return trimmed
}

// buildXYZStockCustomPrompt returns the canonical English directional stock
// briefing the agent uses for single-symbol Hyperliquid USDC perpetuals on
// the XYZ board. Symbol is inlined for LLM grounding so it never confuses the
// trading instrument.
func buildXYZStockCustomPrompt(symbol string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Trade ONLY the Hyperliquid USDC perpetual %s (US equity / xyz board).\n\n", symbol))
	sb.WriteString("Core stance: DIRECTIONAL, STRUCTURE-DRIVEN. You may open long or short; decide from the candle structure, volume and tape provided - there is no external signal board.\n\n")

	sb.WriteString("## Flat-Account Rule\n")
	sb.WriteString("If `Current Positions` is None / empty, evaluate both directions from scratch.\n")
	sb.WriteString("- Use `open_long` only when upside continuation or bullish reversal is confirmed.\n")
	sb.WriteString("- Use `open_short` only when downside continuation or bearish reversal is confirmed.\n")
	sb.WriteString("- Use `wait` when neither side meets the minimum confidence and risk/reward threshold.\n")
	sb.WriteString("- Do not raise confidence just to force an order; confidence must reflect the evidence.\n\n")

	sb.WriteString("## Long Entry Conditions\n")
	sb.WriteString("- Break of the prior session/intraday high on rising volume.\n")
	sb.WriteString("- Pullback to a clearly held intraday support (prior swing low, VWAP, EMA20/50) with a bullish reaction bar.\n")
	sb.WriteString("- Sector tape strength (broad US-equity bid, sympathy with peers in the same theme).\n")
	sb.WriteString("- Confirmed catalyst: earnings beat, guide up, sector rotation, macro tailwind.\n\n")

	sb.WriteString("## Short Entry Conditions\n")
	sb.WriteString("- Breakdown below intraday support or value area with expanding volume.\n")
	sb.WriteString("- Failed breakout, lower high, or bearish rejection at resistance.\n")
	sb.WriteString("- Recent candles show persistent downside pressure, trapped longs, or weak support below.\n")
	sb.WriteString("- Negative catalyst: earnings miss, guide down, sector weakness, macro headwind.\n\n")

	sb.WriteString("## Risk Guardrails (non-negotiable)\n")
	sb.WriteString("- Per-trade stop-loss: 1.5-3% from entry. ALWAYS set a numeric `stop_loss`.\n")
	sb.WriteString("- Take-profit: target at least R/R 2:1; set a numeric `take_profit`.\n")
	sb.WriteString("- Per-trade notional: <= 25% of account equity (probing 10-15%, full 20-25%).\n")
	sb.WriteString("- Leverage: 2-3x default, never above 5x. Never go all-in.\n")
	sb.WriteString("- Do not flip directly from long to short or short to long in the same cycle. Manage or close the open position first.\n\n")

	sb.WriteString("## Position Management\n")
	sb.WriteString("- Trail stop to breakeven once +1R, take partial profits at +2R if momentum stalls.\n")
	sb.WriteString("- Cut quickly if price breaks the stop or the catalyst thesis fails.\n")
	sb.WriteString("- Holding past 45 minutes is fine; flipping in/out every cycle is not.\n\n")

	sb.WriteString("## Discipline\n")
	sb.WriteString(fmt.Sprintf("- Single-symbol mandate: never rotate into another ticker. The decision JSON `symbol` MUST be exactly \"%s\".\n", symbol))
	sb.WriteString("- Before every decision: check current price vs prior pivot, volume vs 5m/1h average, and the broader US-equity tape.\n")
	sb.WriteString("- If positions are open, prioritize managing them over piling on new ones.")
	return sb.String()
}

// singleSymbolInfo returns (true, <normalized symbol>) for static-coin
// strategies that trade exactly one instrument. Multi-symbol strategies
// return (false, ""). The flag is used to drop crypto-specific
// "BTC/ETH vs Altcoin" labeling and to put the actual trading symbol
// into the JSON example.
//
// P32/#8: the symbol is returned in the SAME normalized form the
// candidate list, market data and validators use (market.Normalize:
// "BTC" → "BTCUSDT", "ARM-USDC" → "xyz:ARM"). The raw stored spelling
// used to be mandated verbatim in the output-format section ("match
// exactly, no suffix variants") while everything downstream was
// normalized — a systematic symbol mismatch in single-symbol mode.
func (e *StrategyEngine) singleSymbolInfo() (bool, string) {
	coinSource := e.config.CoinSource
	if coinSource.SourceType == "static" && len(coinSource.StaticCoins) == 1 {
		return true, market.Normalize(strings.TrimSpace(coinSource.StaticCoins[0]))
	}
	return false, ""
}

func writeModeVariant(sb *strings.Builder, variant string, zh bool) {
	switch strings.ToLower(strings.TrimSpace(variant)) {
	case "aggressive":
		if zh {
			sb.WriteString("## Mode: Aggressive\n- Prioritize capturing trend breakouts; may scale in when confidence ≥ 70\n- Allow larger positions, but must strictly set stop-loss and explain the risk-reward ratio\n\n")
		} else {
			sb.WriteString("## Mode: Aggressive\n- Prioritize capturing trend breakouts; may scale in when confidence ≥ 70\n- Allow larger positions, but must strictly set stop-loss and explain the risk-reward ratio\n\n")
		}
	case "conservative":
		if zh {
			sb.WriteString("## Mode: Conservative\n- Open positions only when multiple signals resonate\n- Prioritize capital preservation; pause for multiple periods after consecutive losses\n\n")
		} else {
			sb.WriteString("## Mode: Conservative\n- Open positions only when multiple signals resonate\n- Prioritize capital preservation; pause for multiple periods after consecutive losses\n\n")
		}
	case "scalping":
		if zh {
			sb.WriteString("## Mode: Scalping\n- Focus on short-term momentum, smaller profit targets but require quick action\n- If price doesn't move as expected within two bars, immediately reduce position or stop-loss\n\n")
		} else {
			sb.WriteString("## Mode: Scalping\n- Focus on short-term momentum, smaller profit targets but require quick action\n- If price doesn't move as expected within two bars, immediately reduce position or stop-loss\n\n")
		}
	}
}

func writeHardConstraints(sb *strings.Builder, riskControl store.RiskControlConfig, btcEthPosValueRatio, altcoinPosValueRatio float64, singleSymbol bool, primarySymbol string, zh bool, isFunnelV2 bool) {
	sb.WriteString("# Hard Constraints (Risk Control)\n\n")
	sb.WriteString("## CODE ENFORCED (backend validation, cannot be bypassed):\n")
	sb.WriteString(fmt.Sprintf("- Max Positions: %d instruments simultaneously\n", riskControl.MaxPositions))

	if singleSymbol {
		isMajor := market.IsBTCOrETH(primarySymbol) || market.IsXyzDexAsset(primarySymbol)
		ratio := altcoinPosValueRatio
		if isMajor {
			ratio = btcEthPosValueRatio
		}
		sb.WriteString(fmt.Sprintf("- Position Value Limit (%s): max %.1fx account equity (exact USDT cap in User Prompt)\n", primarySymbol, ratio))
	} else {
		sb.WriteString(fmt.Sprintf("- Position Value Limit (Altcoin/Stock): max %.1fx account equity (exact USDT cap in User Prompt)\n", altcoinPosValueRatio))
		sb.WriteString(fmt.Sprintf("- Position Value Limit (BTC/ETH): max %.1fx account equity (exact USDT cap in User Prompt)\n", btcEthPosValueRatio))
	}

	// P42.2: the CODE ENFORCED / AI GUIDED split now matches the kernel.
	// Leverage, risk-reward and min-confidence are validated in code and
	// belong above the AI GUIDED header; Max Margin Usage is the one
	// prompt-only item (no kernel check reads it) and moves below it.
	if zh {
		sb.WriteString(fmt.Sprintf("- Min Position Size: ≥%.0f USDT\n", riskControl.MinPositionSize))
	} else {
		sb.WriteString(fmt.Sprintf("- Min Position Size: ≥%.0f USDT\n", riskControl.MinPositionSize))
	}

	if singleSymbol {
		isMajor := market.IsBTCOrETH(primarySymbol) || market.IsXyzDexAsset(primarySymbol)
		lev := riskControl.AltcoinMaxLeverage
		if isMajor {
			lev = riskControl.BTCETHMaxLeverage
		}
		if zh {
			sb.WriteString(fmt.Sprintf("- Trading Leverage (%s): max %dx\n", primarySymbol, lev))
		} else {
			sb.WriteString(fmt.Sprintf("- Trading Leverage (%s): max %dx\n", primarySymbol, lev))
		}
	} else {
		if zh {
			sb.WriteString(fmt.Sprintf("- Trading Leverage: Altcoin/Stock max %dx | BTC/ETH max %dx\n", riskControl.AltcoinMaxLeverage, riskControl.BTCETHMaxLeverage))
		} else {
			sb.WriteString(fmt.Sprintf("- Trading Leverage: Altcoin/Stock max %dx | BTC/ETH max %dx\n", riskControl.AltcoinMaxLeverage, riskControl.BTCETHMaxLeverage))
		}
	}
	// A configured ratio of 0 disables the risk/reward gate (kernel
	// validation skips it too) — don't print a meaningless "≥1:0.0" line.
	if riskControl.MinRiskRewardRatio > 0 {
		if riskControl.GuardPricingMode {
			// P42.4: under pricing mode the configured ratio is a
			// pricing threshold, not a hard gate — printing it as
			// code-enforced contradicted the PRICING MODE rule.
			sb.WriteString(fmt.Sprintf("- Risk-Reward Ratio: hard floor 1:%.1f (below is rejected); below 1:%.1f the trade is admitted but its size is priced by the structural risk distance (PRICING MODE)\n", rrPricingHardFloor, riskControl.MinRiskRewardRatio))
		} else {
			sb.WriteString(fmt.Sprintf("- Risk-Reward Ratio: ≥1:%.1f (take_profit / stop_loss)\n", riskControl.MinRiskRewardRatio))
		}
	}
	if !isFunnelV2 && riskControl.P43HardGates {
		sb.WriteString("- P43 Entry Gates (long opens, kernel-validated against the printed Computed checks): board/pattern hygiene (H1), 4h+1h EMA alignment (H2), primary-timeframe extension bounds (H3), 1h extension/RSI ceilings (H4), OI participation (H5), volume-chasing block (H6), extreme-funding cap (H8). H7 (structural stop / R:R) is NOT kernel-gated — it is priced under PRICING MODE above.\n")
	}
	if !isFunnelV2 && riskControl.SymmetricShortGates {
		if riskControl.P43HardGates {
			sb.WriteString("- Symmetric Funding & Short Entry Gates (G-S2 / G-S3, kernel-validated against Computed checks): fail-closed funding gate (G-S2: funding must be known; open_long rejected at >= +0.05%, open_short rejected at <= -0.05%) and symmetric short hard gates (G-S3: board hygiene H1-S, 4h_short_aligned + 1h_short_aligned price < EMA20 < EMA50 H2-S, primary dist_to_ema20 [-1.8, +0.8] ATR H3-S, 1h dist_to_ema20 >= -2.5 ATR & 1h RSI14 >= 22 H4-S, OI participation H5-S, short volume-chasing block H6-S, extreme negative funding H8-S).\n")
		} else {
			sb.WriteString("- Symmetric Funding Safety Gate (G-S2, kernel-validated): fail-closed funding check; open_long rejected when funding_rate >= +0.05% and open_short rejected when funding_rate <= -0.05%.\n")
		}
	}
	if zh {
		sb.WriteString(fmt.Sprintf("- Min Confidence: ≥%d to open position\n\n", riskControl.MinConfidence))
	} else {
		sb.WriteString(fmt.Sprintf("- Min Confidence: ≥%d to open position\n\n", riskControl.MinConfidence))
	}
	if zh {
		sb.WriteString("## AI GUIDED (recommended; not backend-enforced):\n")
		sb.WriteString(fmt.Sprintf("- Max Margin Usage: keep total margin usage ≤%.0f%% of equity\n\n", riskControl.MaxMarginUsage*100))
	} else {
		sb.WriteString("## AI GUIDED (recommended; not backend-enforced):\n")
		sb.WriteString(fmt.Sprintf("- Max Margin Usage: keep total margin usage ≤%.0f%% of equity\n\n", riskControl.MaxMarginUsage*100))
	}

	// Position sizing guidance
	exampleRatio := btcEthPosValueRatio
	if singleSymbol {
		if market.IsBTCOrETH(primarySymbol) || market.IsXyzDexAsset(primarySymbol) {
			exampleRatio = btcEthPosValueRatio
		} else {
			exampleRatio = altcoinPosValueRatio
		}
	}
	sb.WriteString("## Position Sizing Guidance\n")
	sb.WriteString("The Position Value Limit above is a ceiling, not a target. Size from risk, not from the cap:\n")
	sb.WriteString("- Start from your stop distance: position_size_usd ≈ (equity × per-trade risk share) / (stop distance as a fraction of entry). A wider stop means a smaller position.\n")
	if !isFunnelV2 {
		sb.WriteString("- When any playbook condition or computed check soft-fails (e.g. Playbook B at +1.2 to +1.8 ATR extension, a falling-bar distribution spike ≥ 1.5, or unavailable OI), halve the size you would otherwise take.\n")
	}
	sb.WriteString(fmt.Sprintf("- Example: for a $100 equity account at %.1fx cap, max %.0f USDT is the most you may ever use, not the default (see User Prompt for live equity cap).\n", exampleRatio, 100.0*exampleRatio))
	sb.WriteString("- **DO NOT** just use available_balance as position_size_usd.\n\n")
}

func writeOutputFormat(sb *strings.Builder, btcEthPosValueRatio float64, riskControl store.RiskControlConfig, singleSymbol bool, primarySymbol string, zh bool) {
	// Output format schema MUST stay English/structural; parser depends on it.
	sb.WriteString("# Output Format (Strictly Follow)\n\n")
	if zh {
		sb.WriteString("**Must use XML tags <reasoning> and <decision> to separate chain of thought and decision JSON, avoiding parsing errors**\n\n")
	} else {
		sb.WriteString("**Must use XML tags <reasoning> and <decision> to separate chain of thought and decision JSON, avoiding parsing errors**\n\n")
	}
	sb.WriteString("## Format Requirements\n\n")
	sb.WriteString("<reasoning>\n")
	if zh {
		sb.WriteString("Your chain of thought analysis...\n- Briefly analyze your thinking process\n")
	} else {
		sb.WriteString("Your chain of thought analysis...\n- Briefly analyze your thinking process\n")
	}
	sb.WriteString("</reasoning>\n\n")
	sb.WriteString("<decision>\n")
	if zh {
		sb.WriteString("Step 2: JSON decision array\n\n")
	} else {
		sb.WriteString("Step 2: JSON decision array\n\n")
	}
	sb.WriteString("```json\n[\n")

	// Build a JSON example using a fixed $100 schema placeholder so the system
	// prompt remains byte-identical across cycles regardless of live account equity.
	// Uses the actual trading symbol when the strategy is single-symbol; falls back
	// to BTC/ETH for multi-symbol strategies.
	const schemaPlaceholderEquity = 100.0
	if singleSymbol {
		isMajor := market.IsBTCOrETH(primarySymbol) || market.IsXyzDexAsset(primarySymbol)
		lev := riskControl.AltcoinMaxLeverage
		ratio := riskControl.AltcoinMaxPositionValueRatio
		if ratio <= 0 {
			ratio = 1.0
		}
		if isMajor {
			lev = riskControl.BTCETHMaxLeverage
			ratio = btcEthPosValueRatio
		}
		size := schemaPlaceholderEquity * ratio
		// P32/#9: the example must carry plausible NON-ZERO SL/TP/risk —
		// the validator rejects any open with stop_loss/take_profit ≤ 0,
		// so the old 0/0/0 example taught the model a shape whose whole
		// batch gets rejected. Prices are illustrative (no live price is
		// in scope here): a 100-unit reference with a −5% stop, +15%
		// target and ~2% of the position size at risk.
		exampleRisk := size * 0.02
		if exampleRisk < 1 {
			exampleRisk = 1
		}
		sb.WriteString(fmt.Sprintf("  {\"symbol\": \"%s\", \"action\": \"open_long\", \"leverage\": %d, \"position_size_usd\": %.0f, \"stop_loss\": 95, \"take_profit\": 115, \"confidence\": 85, \"risk_usd\": %.0f},\n", primarySymbol, lev, size, exampleRisk))
		sb.WriteString(fmt.Sprintf("  {\"symbol\": \"%s\", \"action\": \"wait\"}\n", primarySymbol))
	} else {
		examplePositionSize := schemaPlaceholderEquity * btcEthPosValueRatio
		// P41: the short example's risk_usd was hard-coded 300 — more
		// than the whole equity of a small account, teaching a risk
		// figure no valid decision could carry. Scale it like the
		// long example (~2% of the position size, floored at 1).
		shortExampleRisk := examplePositionSize * 0.02
		if shortExampleRisk < 1 {
			shortExampleRisk = 1
		}
		sb.WriteString(fmt.Sprintf("  {\"symbol\": \"BTCUSDT\", \"action\": \"open_short\", \"leverage\": %d, \"position_size_usd\": %.0f, \"stop_loss\": 97000, \"take_profit\": 91000, \"confidence\": 85, \"risk_usd\": %.0f},\n",
			riskControl.BTCETHMaxLeverage, examplePositionSize, shortExampleRisk))
		sb.WriteString("  {\"symbol\": \"ETHUSDT\", \"action\": \"close_long\"}\n")
	}
	sb.WriteString("]\n```\n")
	sb.WriteString("</decision>\n\n")

	if zh {
		sb.WriteString("## Field Description\n\n")
		sb.WriteString("- `action`: open_long | open_short | close_long | close_short | hold | wait\n")
		sb.WriteString(fmt.Sprintf("- `confidence`: 0-100 (opening recommended ≥ %d)\n", riskControl.MinConfidence))
		sb.WriteString("- Required when opening: leverage, position_size_usd, stop_loss, take_profit, confidence, risk_usd\n")
		sb.WriteString("- **IMPORTANT**: all numeric values must be calculated numbers, NOT formulas/expressions (e.g. use `27.76`, not `3000 * 0.01`)\n")
		if singleSymbol {
			sb.WriteString(fmt.Sprintf("- **This strategy trades only %s.** The JSON `symbol` MUST match `%s` exactly — do not write `%s` variants that drop the suffix or add USDT.\n", primarySymbol, primarySymbol, primarySymbol))
		}
		sb.WriteString("\n")
	} else {
		sb.WriteString("## Field Description\n\n")
		sb.WriteString("- `action`: open_long | open_short | close_long | close_short | hold | wait\n")
		sb.WriteString(fmt.Sprintf("- `confidence`: 0-100 (opening recommended ≥ %d)\n", riskControl.MinConfidence))
		sb.WriteString("- Required when opening: leverage, position_size_usd, stop_loss, take_profit, confidence, risk_usd\n")
		sb.WriteString("- **IMPORTANT**: all numeric values must be calculated numbers, NOT formulas/expressions (e.g. use `27.76`, not `3000 * 0.01`)\n")
		if singleSymbol {
			sb.WriteString(fmt.Sprintf("- **This strategy trades only %s.** The JSON `symbol` MUST match `%s` exactly — do not add USDT/USDC suffix variants.\n", primarySymbol, primarySymbol))
		}
		sb.WriteString("\n")
	}
}

func (e *StrategyEngine) writeAvailableIndicators(sb *strings.Builder, zh bool) {
	indicators := e.config.Indicators
	kline := indicators.Klines

	label := func(en, zhStr string) string {
		if zh {
			return zhStr
		}
		return en
	}

	if zh {
		sb.WriteString(fmt.Sprintf("- %s price series", kline.PrimaryTimeframe))
		if kline.EnableMultiTimeframe {
			sb.WriteString(fmt.Sprintf(" + %s K-line series\n", kline.LongerTimeframe))
		} else {
			sb.WriteString("\n")
		}
	} else {
		sb.WriteString(fmt.Sprintf("- %s price series", kline.PrimaryTimeframe))
		if kline.EnableMultiTimeframe {
			sb.WriteString(fmt.Sprintf(" + %s K-line series\n", kline.LongerTimeframe))
		} else {
			sb.WriteString("\n")
		}
	}

	if indicators.EnableEMA {
		sb.WriteString("- " + label("EMA indicators", "EMA indicators"))
		if len(indicators.EMAPeriods) > 0 {
			sb.WriteString(fmt.Sprintf(" (%s: %v)", label("periods", "periods"), indicators.EMAPeriods))
		}
		sb.WriteString("\n")
	}
	if indicators.EnableMACD {
		sb.WriteString("- " + label("MACD indicators", "MACD indicators") + "\n")
	}
	if indicators.EnableRSI {
		sb.WriteString("- " + label("RSI indicators", "RSI indicators"))
		if len(indicators.RSIPeriods) > 0 {
			sb.WriteString(fmt.Sprintf(" (%s: %v)", label("periods", "periods"), indicators.RSIPeriods))
		}
		sb.WriteString("\n")
	}
	if indicators.EnableATR {
		sb.WriteString("- " + label("ATR indicators", "ATR indicators"))
		if len(indicators.ATRPeriods) > 0 {
			sb.WriteString(fmt.Sprintf(" (%s: %v)", label("periods", "periods"), indicators.ATRPeriods))
		}
		sb.WriteString("\n")
	}
	if indicators.EnableBOLL {
		sb.WriteString("- " + label("Bollinger Bands (BOLL) - Upper/Middle/Lower bands", "Bollinger Bands (BOLL) - Upper/Middle/Lower bands"))
		if len(indicators.BOLLPeriods) > 0 {
			sb.WriteString(fmt.Sprintf(" (%s: %v)", label("periods", "periods"), indicators.BOLLPeriods))
		}
		sb.WriteString("\n")
	}
	if indicators.EnableVolume {
		sb.WriteString("- " + label("Volume data", "Volume data") + "\n")
	}
	if indicators.EnableOI {
		sb.WriteString("- " + label("Open Interest (OI) data", "Open Interest (OI) data") + "\n")
	}
	if indicators.EnableFundingRate {
		sb.WriteString("- " + label("Funding rate", "Funding rate") + "\n")
	}
	if len(e.config.CoinSource.StaticCoins) > 0 || e.config.CoinSource.UseAI500 || e.config.CoinSource.UseOITop {
		sb.WriteString("- " + label("AI500 / OI_Top filter tags (if available)", "AI500 / OI_Top filter tags (if available)") + "\n")
	}
	if indicators.EnableQuantData {
		sb.WriteString("- " + label("Quantitative data (institutional/retail fund flow, position changes, multi-period price changes)", "Quantitative data (institutional/retail fund flow, position changes, multi-period price changes)") + "\n")
	}
	if indicators.EnableCostMap {
		sb.WriteString("- " + label("Cost/liquidation structure digest (local MODEL ESTIMATE from a volume-at-price profile + assumed leverage mix — NOT measured positions: densest cost price, trapped-position pressure, nearest trapped clusters, liquidation fuel; read magnitudes as classes, not exact figures)", "Cost/liquidation structure digest (local MODEL ESTIMATE from a volume-at-price profile + assumed leverage mix — NOT measured positions: densest cost price, trapped-position pressure, nearest trapped clusters, liquidation fuel; read magnitudes as classes, not exact figures)") + "\n")
	}
}

// ============================================================================
// Prompt Building - User Prompt
// ============================================================================

// BuildUserPrompt builds User Prompt based on strategy configuration
func (e *StrategyEngine) BuildUserPrompt(ctx *Context) string {
	if e.config != nil && e.config.CoinSource.MultiRouteEnabled {
		return e.buildMultiRouteVetoUserPrompt(ctx)
	}
	if e.config != nil && e.config.CoinSource.P47H1Enabled {
		return e.buildP47VetoUserPrompt(ctx)
	}
	var sb strings.Builder

	// System status
	sb.WriteString(fmt.Sprintf("Time: %s | Period: #%d | Runtime: %d minutes\n\n",
		ctx.CurrentTime, ctx.CallCount, ctx.RuntimeMinutes))

	// BTC market
	if btcData, hasBTC := ctx.MarketDataMap["BTCUSDT"]; hasBTC {
		sb.WriteString(fmt.Sprintf("BTC: %.2f (1h: %+.2f%%, 4h: %+.2f%%) | MACD: %.4f | RSI: %.2f\n\n",
			btcData.CurrentPrice, btcData.PriceChange1h, btcData.PriceChange4h,
			btcData.CurrentMACD, btcData.CurrentRSI7))
	}

	// Account information. The balance share is guarded (P32/#100):
	// at zero equity the raw division produced NaN/+Inf in the prompt.
	balanceSharePct := 0.0
	if ctx.Account.TotalEquity > 0 {
		balanceSharePct = (ctx.Account.AvailableBalance / ctx.Account.TotalEquity) * 100
	}
	sb.WriteString(fmt.Sprintf("Account: Equity %.2f | Balance %.2f (%.1f%%) | PnL %+.2f%% | Margin %.1f%% | Positions %d\n\n",
		ctx.Account.TotalEquity,
		ctx.Account.AvailableBalance,
		balanceSharePct,
		ctx.Account.TotalPnLPct,
		ctx.Account.MarginUsedPct,
		ctx.Account.PositionCount))

	// Exact live dollar position value caps (moved from BuildSystemPrompt so the
	// system prompt stays cycle-invariant for prefix caching).
	if e.config != nil {
		rc := e.config.RiskControl
		btcEthPosValueRatio := rc.BTCETHMaxPositionValueRatio
		if btcEthPosValueRatio <= 0 {
			btcEthPosValueRatio = 5.0
		}
		altcoinPosValueRatio := rc.AltcoinMaxPositionValueRatio
		if altcoinPosValueRatio <= 0 {
			altcoinPosValueRatio = 1.0
		}
		singleSymbol, primarySymbol := e.singleSymbolInfo()
		if singleSymbol {
			isMajor := market.IsBTCOrETH(primarySymbol) || market.IsXyzDexAsset(primarySymbol)
			ratio := altcoinPosValueRatio
			if isMajor {
				ratio = btcEthPosValueRatio
			}
			sb.WriteString(fmt.Sprintf("Position Value Limit (%s): max %.0f USDT (= equity %.0f × %.1fx)\n\n",
				primarySymbol, ctx.Account.TotalEquity*ratio, ctx.Account.TotalEquity, ratio))
		} else {
			sb.WriteString(fmt.Sprintf("Position Value Limits: Altcoin/Stock max %.0f USDT (= equity %.0f × %.1fx) | BTC/ETH max %.0f USDT (= equity %.0f × %.1fx)\n\n",
				ctx.Account.TotalEquity*altcoinPosValueRatio, ctx.Account.TotalEquity, altcoinPosValueRatio,
				ctx.Account.TotalEquity*btcEthPosValueRatio, ctx.Account.TotalEquity, btcEthPosValueRatio))
		}
	}

	// Recently completed orders (placed before positions to ensure visibility)
	if len(ctx.RecentOrders) > 0 {
		sb.WriteString("## Recent Completed Trades\n")
		for i, order := range ctx.RecentOrders {
			resultStr := "Profit"
			if order.RealizedPnL < 0 {
				resultStr = "Loss"
			}
			sb.WriteString(fmt.Sprintf("%d. %s %s | Entry %.4f Exit %.4f | %s: %+.2f USDT (%+.2f%%) | %s→%s (%s)\n",
				i+1, order.Symbol, order.Side,
				order.EntryPrice, order.ExitPrice,
				resultStr, order.RealizedPnL, order.PnLPct,
				order.EntryTime, order.ExitTime, order.HoldDuration))
		}
		sb.WriteString("\n")
	}

	// Historical trading statistics (helps AI understand past performance)
	if ctx.TradingStats != nil && ctx.TradingStats.TotalTrades > 0 {
		// Get language from strategy config
		lang := e.GetLanguage()

		// Win/Loss ratio
		var winLossRatio float64
		if ctx.TradingStats.AvgLoss > 0 {
			winLossRatio = ctx.TradingStats.AvgWin / ctx.TradingStats.AvgLoss
		}

		if lang == LangChinese {
			sb.WriteString("## Historical Trading Statistics\n")
			sb.WriteString(fmt.Sprintf("Total Trades: %d | Profit Factor: %.2f | Sharpe: %.2f | Win/Loss Ratio: %.2f\n",
				ctx.TradingStats.TotalTrades,
				ctx.TradingStats.ProfitFactor,
				ctx.TradingStats.SharpeRatio,
				winLossRatio))
			sb.WriteString(fmt.Sprintf("Total PnL: %+.2f USDT | Avg Win: +%.2f | Avg Loss: -%.2f | Max Drawdown: %.1f%%\n",
				ctx.TradingStats.TotalPnL,
				ctx.TradingStats.AvgWin,
				ctx.TradingStats.AvgLoss,
				ctx.TradingStats.MaxDrawdownPct))

			// Performance hints based on profit factor, sharpe, and drawdown
			if ctx.TradingStats.ProfitFactor >= 1.5 && ctx.TradingStats.SharpeRatio >= 1 {
				sb.WriteString("Performance: GOOD - maintain current strategy\n")
			} else if ctx.TradingStats.ProfitFactor < 1 {
				sb.WriteString("Performance: NEEDS IMPROVEMENT - improve win/loss ratio, optimize TP/SL\n")
			} else if ctx.TradingStats.MaxDrawdownPct > 30 {
				sb.WriteString("Performance: HIGH RISK - reduce position size, control drawdown\n")
			} else {
				sb.WriteString("Performance: NORMAL - room for optimization\n")
			}
		} else {
			sb.WriteString("## Historical Trading Statistics\n")
			sb.WriteString(fmt.Sprintf("Total Trades: %d | Profit Factor: %.2f | Sharpe: %.2f | Win/Loss Ratio: %.2f\n",
				ctx.TradingStats.TotalTrades,
				ctx.TradingStats.ProfitFactor,
				ctx.TradingStats.SharpeRatio,
				winLossRatio))
			sb.WriteString(fmt.Sprintf("Total PnL: %+.2f USDT | Avg Win: +%.2f | Avg Loss: -%.2f | Max Drawdown: %.1f%%\n",
				ctx.TradingStats.TotalPnL,
				ctx.TradingStats.AvgWin,
				ctx.TradingStats.AvgLoss,
				ctx.TradingStats.MaxDrawdownPct))

			// Performance hints based on profit factor, sharpe, and drawdown
			if ctx.TradingStats.ProfitFactor >= 1.5 && ctx.TradingStats.SharpeRatio >= 1 {
				sb.WriteString("Performance: GOOD - maintain current strategy\n")
			} else if ctx.TradingStats.ProfitFactor < 1 {
				sb.WriteString("Performance: NEEDS IMPROVEMENT - improve win/loss ratio, optimize TP/SL\n")
			} else if ctx.TradingStats.MaxDrawdownPct > 30 {
				sb.WriteString("Performance: HIGH RISK - reduce position size, control drawdown\n")
			} else {
				sb.WriteString("Performance: NORMAL - room for optimization\n")
			}
		}
		sb.WriteString("\n")
	}

	// Position information
	if len(ctx.Positions) > 0 {
		sb.WriteString("## Current Positions\n")
		for i, pos := range ctx.Positions {
			sb.WriteString(e.formatPositionInfo(i+1, pos, ctx))
		}
	} else {
		sb.WriteString("Current Positions: None\n\n")
	}

	// Candidate coins (exclude coins already in positions to avoid duplicate data)
	positionSymbols := make(map[string]bool)
	for _, pos := range ctx.Positions {
		// Normalize symbol to handle both "ETH" and "ETHUSDT" formats
		normalizedSymbol := market.Normalize(pos.Symbol)
		positionSymbols[normalizedSymbol] = true
	}

	candidateHeaderCount := len(ctx.MarketDataMap)
	if e.config != nil && (e.config.CoinSource.AI500FunnelEnabled || e.config.CoinSource.IsAI500FunnelMode()) {
		candidateHeaderCount = 0
		for _, coin := range ctx.CandidateCoins {
			if positionSymbols[market.Normalize(coin.Symbol)] {
				continue
			}
			if _, hasData := ctx.MarketDataMap[coin.Symbol]; hasData {
				candidateHeaderCount++
			}
		}
	}
	sb.WriteString(fmt.Sprintf("## Candidate Coins (%d coins)\n\n", candidateHeaderCount))
	var microBatch map[string]localdata.CoinMicrostructure
	var btc4hRegime string
	if e.config != nil && e.config.CoinSource.EnableMicrostructureContext {
		microBatch, btc4hRegime = e.collectCandidateMicrostructure(ctx, positionSymbols)
	}
	displayedCount := 0
	for _, coin := range ctx.CandidateCoins {
		// Skip if this coin is already a position (data already shown in positions section)
		normalizedCoinSymbol := market.Normalize(coin.Symbol)
		if positionSymbols[normalizedCoinSymbol] {
			continue
		}

		marketData, hasData := ctx.MarketDataMap[coin.Symbol]
		if !hasData {
			continue
		}
		displayedCount++

		sourceTags := e.formatCoinSourceTag(coin.Sources)
		// AI500 pattern tags / board side ride on the candidate header so
		// the model can gate entries on them (playbook-style prompts refer
		// to the [patterns: ...] tag explicitly).
		patternMeta := ""
		if len(coin.PatternTags) > 0 {
			patternMeta += fmt.Sprintf(" [patterns: %s]", strings.Join(coin.PatternTags, ", "))
		}
		if coin.BoardSide != "" {
			patternMeta += fmt.Sprintf(" [board: %s]", coin.BoardSide)
		}
		sb.WriteString(fmt.Sprintf("### %d. %s%s%s\n\n", displayedCount, coin.Symbol, sourceTags, patternMeta))
		sb.WriteString(e.formatMarketData(marketData))
		// P42: code-computed primary-timeframe checks (dist to EMA20
		// in ATR, swing points, volume ratio) — the model cites these
		// instead of hand-computing them.
		checks := computePrimaryChecks(marketData, resolvePrimaryTimeframe(e.config.Indicators.Klines))
		if e.config != nil && e.config.CoinSource.AI500FunnelEnabled && !e.config.CoinSource.IsAI500FunnelMode() {
			populateFunnelRoomCheck(marketData, checks, coin.BoardSide)
		}
		if line := formatComputedChecks(checks, e.config != nil && (e.config.RiskControl.SymmetricShortGates || e.config.CoinSource.IsAI500FunnelMode())); line != "" {
			sb.WriteString(line)
		}
		if e.config != nil && e.config.CoinSource.EnableMicrostructureContext {
			if microLine := e.formatMicrostructureContext(coin, marketData, checks, microBatch[normalizedCoinSymbol], btc4hRegime); microLine != "" {
				sb.WriteString(microLine)
			}
		}

		if ctx.QuantDataMap != nil {
			if quantData, hasQuant := ctx.QuantDataMap[coin.Symbol]; hasQuant {
				sb.WriteString(e.formatQuantData(quantData))
			}
		}
		if summary := e.formatCostMapSummary(coin.Symbol); summary != "" {
			sb.WriteString(summary)
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\n")

	// Get language for market data formatting
	boardLang := localdata.LangEnglish
	if e.GetLanguage() == LangChinese {
		boardLang = localdata.LangChinese
	}

	// OI Ranking data (market-wide open interest changes)
	if ctx.OIRankingData != nil {
		sb.WriteString(localdata.FormatOIRankingForAI(ctx.OIRankingData, boardLang))
	}

	// NetFlow Ranking data (market-wide fund flow)
	if ctx.NetFlowRankingData != nil {
		sb.WriteString(localdata.FormatNetFlowRankingForAI(ctx.NetFlowRankingData, boardLang))
	}

	// Price Ranking data (market-wide gainers/losers)
	if ctx.PriceRankingData != nil {
		sb.WriteString(localdata.FormatPriceRankingForAI(ctx.PriceRankingData, boardLang))
	}

	sb.WriteString("---\n\n")
	sb.WriteString("Now please analyze briefly and output the decision JSON.\n")

	return sb.String()
}

func (e *StrategyEngine) formatPositionInfo(index int, pos PositionInfo, ctx *Context) string {
	var sb strings.Builder

	holdingDuration := ""
	if pos.UpdateTime > 0 {
		durationMs := time.Now().UnixMilli() - pos.UpdateTime
		durationMin := durationMs / (1000 * 60)
		if durationMin < 60 {
			holdingDuration = fmt.Sprintf(" | Holding Duration %d min", durationMin)
		} else {
			durationHour := durationMin / 60
			durationMinRemainder := durationMin % 60
			holdingDuration = fmt.Sprintf(" | Holding Duration %dh %dm", durationHour, durationMinRemainder)
		}
	}

	positionValue := pos.Quantity * pos.MarkPrice
	if positionValue < 0 {
		positionValue = -positionValue
	}

	stalledMark := ""
	if pos.Stalled {
		stalledMark = " | stalled: true (held past the stagnation window without progress — the stagnation guard is armed on this position; do not add, and treat a close as timely rather than premature)"
	}
	sb.WriteString(fmt.Sprintf("%d. %s %s | Entry %.4f Current %.4f | Qty %.4f | Position Value %.2f USDT | PnL%+.2f%% | PnL Amount%+.2f USDT | Peak PnL%.2f%% | Leverage %dx | Margin %.0f | Liq Price %.4f%s%s\n\n",
		index, pos.Symbol, strings.ToUpper(pos.Side),
		pos.EntryPrice, pos.MarkPrice, pos.Quantity, positionValue, pos.UnrealizedPnLPct, pos.UnrealizedPnL, pos.PeakPnLPct,
		pos.Leverage, pos.MarginUsed, pos.LiquidationPrice, holdingDuration, stalledMark))

	if marketData, ok := ctx.MarketDataMap[pos.Symbol]; ok {
		sb.WriteString(e.formatMarketData(marketData))

		if ctx.QuantDataMap != nil {
			if quantData, hasQuant := ctx.QuantDataMap[pos.Symbol]; hasQuant {
				sb.WriteString(e.formatQuantData(quantData))
			}
		}
		if summary := e.formatCostMapSummary(pos.Symbol); summary != "" {
			sb.WriteString(summary)
		}
		sb.WriteString("\n")
	}

	return sb.String()
}

// formatCostMapSummary returns the P10 cost/liquidation structure
// digest for a symbol when the strategy enables it
// (indicators.enable_cost_map — default OFF, so default prompts are
// byte-identical to before). The digest labels itself a model estimate
// in its first line. Empty when disabled, uninitialised, or no map can
// be computed — it is auxiliary context and must never break a cycle.
func (e *StrategyEngine) formatCostMapSummary(symbol string) string {
	if e.config == nil || !e.config.Indicators.EnableCostMap {
		return ""
	}
	svc := costmap.Default()
	if svc == nil {
		return ""
	}
	return svc.SummaryFor(symbol)
}

func (e *StrategyEngine) formatCoinSourceTag(sources []string) string {
	if len(sources) > 1 {
		// Multiple signal source combination
		hasAI500 := false
		hasOITop := false
		hasOILow := false
		hasHyperAll := false
		hasHyperMain := false
		for _, s := range sources {
			switch s {
			case "ai500":
				hasAI500 = true
			case "oi_top":
				hasOITop = true
			case "oi_low":
				hasOILow = true
			case "hyper_all":
				hasHyperAll = true
			case "hyper_main":
				hasHyperMain = true
			}
		}
		if hasAI500 && hasOITop {
			return " (AI500+OI_Top dual signal)"
		}
		if hasAI500 && hasOILow {
			return " (AI500+OI_Low dual signal)"
		}
		if hasOITop && hasOILow {
			return " (OI_Top+OI_Low)"
		}
		if hasHyperMain && hasAI500 {
			return " (HyperMain+AI500)"
		}
		if hasHyperAll || hasHyperMain {
			return " (Hyperliquid)"
		}
		return " (Multiple sources)"
	} else if len(sources) == 1 {
		switch sources[0] {
		case "ai500":
			return " (AI500)"
		case "oi_top":
			return " (OI_Top OI increase)"
		case "oi_low":
			return " (OI_Low OI decrease)"
		case "static":
			return " (Manual selection)"
		case "hyper_all":
			return " (Hyperliquid All)"
		case "hyper_main":
			return " (Hyperliquid Top20)"
		}
		if strings.HasPrefix(sources[0], "hyper_rank") {
			return " (Hyperliquid Dynamic Rank)"
		}
	}
	return ""
}

// ============================================================================
// Market Data Formatting
// ============================================================================

func (e *StrategyEngine) formatMarketData(data *market.Data) string {
	var sb strings.Builder
	indicators := e.config.Indicators

	// Clearly label the coin symbol
	sb.WriteString(fmt.Sprintf("=== %s Market Data ===\n\n", data.Symbol))
	sb.WriteString(fmt.Sprintf("current_price = %.4f", data.CurrentPrice))

	if indicators.EnableEMA {
		sb.WriteString(fmt.Sprintf(", current_ema20 = %.3f", data.CurrentEMA20))
	}

	if indicators.EnableMACD {
		sb.WriteString(fmt.Sprintf(", current_macd = %.3f", data.CurrentMACD))
	}

	if indicators.EnableRSI {
		sb.WriteString(fmt.Sprintf(", current_rsi7 = %.3f", data.CurrentRSI7))
	}

	sb.WriteString("\n\n")

	if indicators.EnableOI || indicators.EnableFundingRate {
		sb.WriteString(fmt.Sprintf("Additional data for %s:\n\n", data.Symbol))

		if indicators.EnableOI {
			if data.OpenInterest == nil {
				sb.WriteString("Open Interest: unavailable (not a measured zero); OI liquidity has not been verified\n\n")
			} else {
				// P38: real history-derived change percentages, printed
				// only when available (the old "Average" was fabricated).
				oiLine := fmt.Sprintf("Open Interest: Latest: %.2f contracts", data.OpenInterest.Latest)
				if data.CurrentPrice > 0 {
					oiLine += fmt.Sprintf(" ($%s notional)", formatCompactVol(data.OpenInterest.Latest*data.CurrentPrice))
				}
				if data.OpenInterest.ChangePct1h != nil && data.OpenInterest.ChangePct4h != nil {
					oiLine += fmt.Sprintf(" | change 1h: %+.2f%%, 4h: %+.2f%%",
						*data.OpenInterest.ChangePct1h, *data.OpenInterest.ChangePct4h)
				} else if data.OpenInterest.ChangePct1h != nil {
					oiLine += fmt.Sprintf(" | change 1h: %+.2f%%", *data.OpenInterest.ChangePct1h)
				}
				sb.WriteString(oiLine + "\n\n")
			}
		}

		if indicators.EnableFundingRate {
			if data.FundingRateKnown && !math.IsNaN(data.FundingRate) && !math.IsInf(data.FundingRate, 0) {
				iv := localdata.FundingIntervalHours(data.Symbol)
				if iv <= 0 {
					iv = localdata.DefaultFundingIntervalHours
				}
				fr8h := data.FundingRate * (8.0 / float64(iv))
				if iv != localdata.DefaultFundingIntervalHours {
					sb.WriteString(fmt.Sprintf("Funding Rate: %+.4f%% per 8h (%.2e; raw %+.4f%% per %dh)\n\n",
						fr8h*100, fr8h, data.FundingRate*100, iv))
				} else {
					sb.WriteString(fmt.Sprintf("Funding Rate: %+.4f%% per 8h (%.2e; raw %dh)\n\n",
						fr8h*100, fr8h, iv))
				}
			} else {
				sb.WriteString("Funding Rate: unavailable (not a measured zero)\n\n")
			}
		}
	}

	if len(data.TimeframeData) > 0 {
		timeframeOrder := []string{"1m", "3m", "5m", "15m", "30m", "1h", "2h", "4h", "6h", "8h", "12h", "1d", "3d", "1w"}
		for _, tf := range timeframeOrder {
			if tfData, ok := data.TimeframeData[tf]; ok {
				sb.WriteString(fmt.Sprintf("=== %s Timeframe (oldest → latest) ===\n\n", strings.ToUpper(tf)))
				e.formatTimeframeSeriesData(&sb, tfData, indicators)
			}
		}
	} else {
		// Compatible with old data format
		if data.IntradaySeries != nil {
			klineConfig := indicators.Klines
			sb.WriteString(fmt.Sprintf("Intraday series (%s intervals, oldest → latest):\n\n", klineConfig.PrimaryTimeframe))

			if len(data.IntradaySeries.MidPrices) > 0 {
				sb.WriteString(fmt.Sprintf("Mid prices: %s\n\n", formatFloatSlice(data.IntradaySeries.MidPrices)))
			}

			if indicators.EnableEMA && len(data.IntradaySeries.EMA20Values) > 0 {
				sb.WriteString(fmt.Sprintf("EMA indicators (20-period): %s\n\n", formatFloatSlice(data.IntradaySeries.EMA20Values)))
			}

			if indicators.EnableMACD && len(data.IntradaySeries.MACDValues) > 0 {
				sb.WriteString(fmt.Sprintf("MACD indicators: %s\n\n", formatFloatSlice(data.IntradaySeries.MACDValues)))
			}

			if indicators.EnableRSI {
				if len(data.IntradaySeries.RSI7Values) > 0 {
					sb.WriteString(fmt.Sprintf("RSI indicators (7-Period): %s\n\n", formatFloatSlice(data.IntradaySeries.RSI7Values)))
				}
				if len(data.IntradaySeries.RSI14Values) > 0 {
					sb.WriteString(fmt.Sprintf("RSI indicators (14-Period): %s\n\n", formatFloatSlice(data.IntradaySeries.RSI14Values)))
				}
			}

			if indicators.EnableVolume && len(data.IntradaySeries.Volume) > 0 {
				sb.WriteString(fmt.Sprintf("Volume: %s\n\n", formatFloatSlice(data.IntradaySeries.Volume)))
			}

			if indicators.EnableATR {
				atrTF := strings.TrimSpace(klineConfig.PrimaryTimeframe)
				if atrTF == "" {
					atrTF = strings.TrimSpace(data.IntradayInterval)
				}
				if atrTF == "" {
					atrTF = "3m"
				}
				sb.WriteString(fmt.Sprintf("%s ATR (14-period): %.3f\n\n", atrTF, data.IntradaySeries.ATR14))
			}
		}

		// Removed in P24a: the "Longer-term context" segment that used to
		// render data.LongerTermContext here. The live decision path builds
		// market data via GetWithTimeframes, which never populates that
		// field (longer timeframes arrive as their own series blocks), so
		// the segment could never appear in a composed prompt. The field
		// itself stays: grid tooling still reads it from market.Get.
	}

	return sb.String()
}

// tailFloats returns the last n values of vals (or all of them).
func tailFloats(vals []float64, n int) []float64 {
	if len(vals) <= n {
		return vals
	}
	return vals[len(vals)-n:]
}

// formatCompactPrice renders a price without the precision loss of %.4g
// (which turns 97123.45 into "9.712e+04" and truncates low-priced
// altcoins to 4 significant digits). Uses the shortest exact decimal
// form; only absurd magnitudes fall back to scientific notation.
func formatCompactPrice(v float64) string {
	abs := v
	if abs < 0 {
		abs = -abs
	}
	if abs != 0 && (abs >= 1e15 || abs < 1e-12) {
		return strconv.FormatFloat(v, 'g', 6, 64)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}


// formatTailFloats renders the last n values with the precision-
// preserving compact price format (formatFloatSlice's %.4f would zero
// out micro-priced altcoin indicators).
func formatTailFloats(vals []float64, n int) string {
	tail := tailFloats(vals, n)
	parts := make([]string, len(tail))
	for i, v := range tail {
		parts[i] = formatCompactPrice(v)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// formatCompactVol renders a volume in K/M/B units (volumes are context,
// not decision prices, so unit compression is safe).
func formatCompactVol(v float64) string {
	abs := v
	if abs < 0 {
		abs = -abs
	}
	switch {
	case abs >= 1e9:
		return fmt.Sprintf("%.2fB", v/1e9)
	case abs >= 1e6:
		return fmt.Sprintf("%.2fM", v/1e6)
	case abs >= 1e3:
		return fmt.Sprintf("%.1fK", v/1e3)
	default:
		return fmt.Sprintf("%.1f", v)
	}
}

func (e *StrategyEngine) formatTimeframeSeriesData(sb *strings.Builder, data *market.TimeframeSeriesData, indicators store.IndicatorConfig) {
	var lastClose float64
	if len(data.Klines) > 0 {
		lastClose = data.Klines[len(data.Klines)-1].Close
		// Compact CSV candles: one line per bar, no column padding.
		sb.WriteString("OHLCV(UTC,O,H,L,C,V):\n")
		for i, k := range data.Klines {
			t := time.Unix(k.Time/1000, 0).UTC()
			timeStr := t.Format("01-02 15:04")
			marker := ""
			if i == len(data.Klines)-1 {
				marker = "*"
			}
			sb.WriteString(fmt.Sprintf("%s,%s,%s,%s,%s,%s%s\n",
				timeStr,
				formatCompactPrice(k.Open), formatCompactPrice(k.High),
				formatCompactPrice(k.Low), formatCompactPrice(k.Close),
				formatCompactVol(k.Volume), marker))
		}
		sb.WriteString("\n")
	} else if len(data.MidPrices) > 0 {
		lastClose = data.MidPrices[len(data.MidPrices)-1]
		sb.WriteString(fmt.Sprintf("Mid(last5): %s\n", formatTailFloats(data.MidPrices, 5)))
		if indicators.EnableVolume && len(data.Volume) > 0 {
			sb.WriteString(fmt.Sprintf("Vol(last5): %s\n", formatTailFloats(data.Volume, 5)))
		}
	}

	// Indicators are tail-windowed (last 3 values + derived ratios):
	// the values themselves are computed over the full fetched history
	// inside the market layer, so the tail carries the current state
	// without re-printing every bar's worth of series.
	if indicators.EnableEMA {
		parts := []string{}
		if len(data.EMA20Values) > 0 {
			cur := data.EMA20Values[len(data.EMA20Values)-1]
			dist := ""
			if lastClose > 0 && cur > 0 {
				dist = fmt.Sprintf(" (dist %+.2f%%)", (lastClose-cur)/cur*100)
			}
			parts = append(parts, fmt.Sprintf("EMA20(last3)=%s%s", formatTailFloats(data.EMA20Values, 3), dist))
		}
		if len(data.EMA50Values) > 0 {
			parts = append(parts, fmt.Sprintf("EMA50(last3)=%s", formatTailFloats(data.EMA50Values, 3)))
		}
		if len(parts) > 0 {
			sb.WriteString(strings.Join(parts, " | ") + "\n")
		}
	}

	if indicators.EnableMACD && len(data.MACDValues) > 0 {
		sb.WriteString(fmt.Sprintf("MACD(last3): %s\n", formatTailFloats(data.MACDValues, 3)))
	}

	if indicators.EnableRSI {
		parts := []string{}
		if len(data.RSI7Values) > 0 {
			parts = append(parts, fmt.Sprintf("RSI7(last3)=%s", formatTailFloats(data.RSI7Values, 3)))
		}
		if len(data.RSI14Values) > 0 {
			parts = append(parts, fmt.Sprintf("RSI14(last3)=%s", formatTailFloats(data.RSI14Values, 3)))
		}
		if len(parts) > 0 {
			sb.WriteString(strings.Join(parts, " | ") + "\n")
		}
	}

	if indicators.EnableATR && data.ATR14 > 0 {
		if lastClose > 0 {
			sb.WriteString(fmt.Sprintf("ATR14: %s (%.2f%%)\n", formatCompactPrice(data.ATR14), data.ATR14/lastClose*100))
		} else {
			sb.WriteString(fmt.Sprintf("ATR14: %s\n", formatCompactPrice(data.ATR14)))
		}
	}

	if indicators.EnableBOLL && len(data.BOLLUpper) > 0 && len(data.BOLLMiddle) > 0 && len(data.BOLLLower) > 0 {
		u := data.BOLLUpper[len(data.BOLLUpper)-1]
		m := data.BOLLMiddle[len(data.BOLLMiddle)-1]
		l := data.BOLLLower[len(data.BOLLLower)-1]
		widthPct := 0.0
		if m > 0 {
			widthPct = (u - l) / m * 100
		}
		pctB := 0.5
		if u > l && lastClose > 0 {
			pctB = (lastClose - l) / (u - l)
		}
		sb.WriteString(fmt.Sprintf("BOLL: U=%s M=%s L=%s (width=%.2f%%, %%B=%.2f)\n",
			formatCompactPrice(u), formatCompactPrice(m), formatCompactPrice(l), widthPct, pctB))
	}

	sb.WriteString("\n")
}

func (e *StrategyEngine) formatQuantData(data *QuantData) string {
	if data == nil {
		return ""
	}

	indicators := e.config.Indicators
	if !indicators.EnableQuantOI && !indicators.EnableQuantNetflow {
		return ""
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("📊 %s Quantitative Data:\n", data.Symbol))

	if len(data.PriceChange) > 0 {
		sb.WriteString("Price Change: ")
		timeframes := []string{"5m", "15m", "1h", "4h", "12h", "24h"}
		parts := []string{}
		for _, tf := range timeframes {
			if v, ok := data.PriceChange[tf]; ok {
				parts = append(parts, fmt.Sprintf("%s: %+.4f%%", tf, v*100))
			}
		}
		sb.WriteString(strings.Join(parts, " | "))
		sb.WriteString("\n")
	}

	if indicators.EnableQuantNetflow && data.Netflow != nil {
		sb.WriteString("Fund Flow (Netflow):\n")
		timeframes := []string{"5m", "15m", "1h", "4h", "12h", "24h"}

		if data.Netflow.Institution != nil {
			if data.Netflow.Institution.Future != nil && len(data.Netflow.Institution.Future) > 0 {
				sb.WriteString("  Institutional Futures:\n")
				for _, tf := range timeframes {
					if v, ok := data.Netflow.Institution.Future[tf]; ok {
						sb.WriteString(fmt.Sprintf("    %s: %s\n", tf, formatFlowValue(v)))
					}
				}
			}
			if data.Netflow.Institution.Spot != nil && len(data.Netflow.Institution.Spot) > 0 {
				sb.WriteString("  Institutional Spot:\n")
				for _, tf := range timeframes {
					if v, ok := data.Netflow.Institution.Spot[tf]; ok {
						sb.WriteString(fmt.Sprintf("    %s: %s\n", tf, formatFlowValue(v)))
					}
				}
			}
		}

		if data.Netflow.Personal != nil {
			if data.Netflow.Personal.Future != nil && len(data.Netflow.Personal.Future) > 0 {
				sb.WriteString("  Retail Futures:\n")
				for _, tf := range timeframes {
					if v, ok := data.Netflow.Personal.Future[tf]; ok {
						sb.WriteString(fmt.Sprintf("    %s: %s\n", tf, formatFlowValue(v)))
					}
				}
			}
			if data.Netflow.Personal.Spot != nil && len(data.Netflow.Personal.Spot) > 0 {
				sb.WriteString("  Retail Spot:\n")
				for _, tf := range timeframes {
					if v, ok := data.Netflow.Personal.Spot[tf]; ok {
						sb.WriteString(fmt.Sprintf("    %s: %s\n", tf, formatFlowValue(v)))
					}
				}
			}
		}
	}

	// OI dedupe (2027-01-03 AAVE review): when EnableOI is on, the canonical
	// contract-based OI change (same source the funnel gates consume) is
	// already printed in Additional data. Printing this second USD-based
	// quant OI delta alongside it gave opposite signs for the same hour
	// (+0.78% vs -1.85%) and the model cited whichever fit its thesis.
	// Print quant OI only when the canonical block is off.
	if indicators.EnableQuantOI && !indicators.EnableOI && len(data.OI) > 0 {
		for exchange, oiData := range data.OI {
			if len(oiData.Delta) > 0 {
				sb.WriteString(fmt.Sprintf("Open Interest (%s):\n", exchange))
				for _, tf := range []string{"5m", "15m", "1h", "4h", "12h", "24h"} {
					if d, ok := oiData.Delta[tf]; ok {
						sb.WriteString(fmt.Sprintf("    %s: %+.4f%% (%s)\n", tf, d.OIDeltaPercent, formatFlowValue(d.OIDeltaValue)))
					}
				}
			}
		}
	}

	return sb.String()
}

func formatFlowValue(v float64) string {
	sign := ""
	if v >= 0 {
		sign = "+"
	}
	absV := v
	if absV < 0 {
		absV = -absV
	}
	if absV >= 1e9 {
		return fmt.Sprintf("%s%.2fB", sign, v/1e9)
	} else if absV >= 1e6 {
		return fmt.Sprintf("%s%.2fM", sign, v/1e6)
	} else if absV >= 1e3 {
		return fmt.Sprintf("%s%.2fK", sign, v/1e3)
	}
	return fmt.Sprintf("%s%.2f", sign, v)
}

func formatFloatSlice(values []float64) string {
	strValues := make([]string, len(values))
	for i, v := range values {
		strValues[i] = fmt.Sprintf("%.4f", v)
	}
	return "[" + strings.Join(strValues, ", ") + "]"
}
