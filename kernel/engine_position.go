package kernel

import (
	"fmt"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
)

// ============================================================================
// Decision Validation
// ============================================================================

// priceLookup resolves the symbol's actual current market price from the
// engine's market-data context at validation time. ok=false means no
// trustworthy price exists for the symbol.
type priceLookup func(symbol string) (price float64, ok bool)

// checksLookup resolves the symbol's code-computed primary-timeframe
// checks (P42: ATR, swing points) from the market-data context. A nil
// or not-OK result means the checks could not be computed.
type checksLookup func(symbol string) *primaryChecks

// decisionGateParams carries the strategy-configured validation inputs
// that used to be hard-coded or fabricated inside the validator
// (P32/#1/#29).
type decisionGateParams struct {
	minRiskRewardRatio float64
	// minConfidence is the strategy's configured min_confidence
	// (P41: until now it existed only as prompt text — the kernel
	// never checked it, unlike the risk/reward gate below). A value
	// of 0 disables the gate.
	minConfidence int
	// minPositionSize is the strategy's configured min_position_size —
	// the floor for every open, all symbols (P32/#29: the hard-coded
	// 12/60 constants are gone).
	minPositionSize float64
	// priceOf supplies real market prices for the risk/reward gate.
	priceOf priceLookup
	// P42 execution guards (all opt-in from the strategy's risk
	// control; zero/false = off, in which case none of this runs and
	// validation behaves exactly as before P42).
	// maxRiskPerTradePct caps one open's stop-loss risk at this
	// percent of equity by trimming the position size.
	maxRiskPerTradePct float64
	// minStopATRMultiple rejects stops closer than this multiple of
	// the primary timeframe's ATR14.
	minStopATRMultiple float64
	// requireStructuralStop rejects stops that are not beyond the
	// computed swing point (below swing_low long / above swing_high
	// short).
	requireStructuralStop bool
	// checksOf supplies the code-computed checks the ATR/structural
	// guards verify against.
	checksOf checksLookup
}

func validateDecisions(decisions []Decision, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, gates decisionGateParams) error {
	for i := range decisions {
		if err := validateDecisionForMode(&decisions[i], accountEquity, btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio, false, gates); err != nil {
			return fmt.Errorf("decision #%d validation failed: %w", i+1, err)
		}
	}
	return nil
}

func validateDecision(d *Decision, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, gates decisionGateParams) error {
	return validateDecisionForMode(d, accountEquity, btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio, false, gates)
}

func validateDecisionForMode(d *Decision, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, signalManagedExit bool, gates decisionGateParams) error {
	validActions := map[string]bool{
		"open_long":   true,
		"open_short":  true,
		"close_long":  true,
		"close_short": true,
		"hold":        true,
		"wait":        true,
	}

	if !validActions[d.Action] {
		return fmt.Errorf("invalid action: %s", d.Action)
	}

	if d.Action == "open_long" || d.Action == "open_short" {
		// Asset tiering for validation:
		//   - BTC/ETH crypto perps use the BTC/ETH tier (typically 5x equity).
		//   - Hyperliquid XYZ assets (US equities, commodities, forex) are
		//     also treated as the higher tier — they are not crypto altcoins
		//     and the user's quick-trade flow shows them at the higher cap,
		//     so the validator must match.
		//   - Everything else is altcoin (1x equity by default).
		maxLeverage := altcoinLeverage
		posRatio := altcoinPosRatio
		maxPositionValue := accountEquity * posRatio
		isMajor := d.Symbol == "BTCUSDT" || d.Symbol == "ETHUSDT" || market.IsXyzDexAsset(d.Symbol)
		if isMajor {
			maxLeverage = btcEthLeverage
			posRatio = btcEthPosRatio
			maxPositionValue = accountEquity * posRatio
		}

		if d.Leverage <= 0 {
			return fmt.Errorf("leverage must be greater than 0: %d", d.Leverage)
		}
		if d.Leverage > maxLeverage {
			logger.Infof("⚠️  [Leverage Fallback] %s leverage exceeded (%dx > %dx), auto-adjusting to limit %dx",
				d.Symbol, d.Leverage, maxLeverage, maxLeverage)
			d.Leverage = maxLeverage
		}
		if d.PositionSizeUSD <= 0 {
			return fmt.Errorf("position size must be greater than 0: %.2f", d.PositionSizeUSD)
		}

		// Minimum position size: the strategy's configured
		// min_position_size is the floor for ALL opens (P32/#29). The
		// validator previously hard-coded 12 (general) / 60 (BTC-ETH)
		// and never saw the configured value, so a user's 100 USDT
		// minimum was unenforced and a user's allowed 10 was rejected.
		// A non-positive gate value means an unclamped direct caller;
		// fall back to the store floor so the check never silently
		// disappears.
		minPositionSize := gates.minPositionSize
		if minPositionSize <= 0 {
			minPositionSize = store.MinPositionSize
		}
		if d.PositionSizeUSD < minPositionSize {
			return fmt.Errorf("%s opening amount too small (%.2f USDT), must be ≥%.2f USDT (strategy min_position_size)", d.Symbol, d.PositionSizeUSD, minPositionSize)
		}

		tolerance := maxPositionValue * 0.01
		if d.PositionSizeUSD > maxPositionValue+tolerance {
			switch {
			case d.Symbol == "BTCUSDT" || d.Symbol == "ETHUSDT":
				return fmt.Errorf("BTC/ETH single coin position value cannot exceed %.0f USDT (%.1fx account equity), actual: %.0f", maxPositionValue, posRatio, d.PositionSizeUSD)
			case market.IsXyzDexAsset(d.Symbol):
				return fmt.Errorf("%s position value cannot exceed %.0f USDT (%.1fx account equity), actual: %.0f", d.Symbol, maxPositionValue, posRatio, d.PositionSizeUSD)
			default:
				return fmt.Errorf("altcoin single coin position value cannot exceed %.0f USDT (%.1fx account equity), actual: %.0f", maxPositionValue, posRatio, d.PositionSizeUSD)
			}
		}
		if d.StopLoss <= 0 {
			return fmt.Errorf("stop loss must be greater than 0")
		}

		// The confidence gate is the strategy's configured
		// min_confidence — the same value written into the AI prompt
		// (P41). It was prompt-only until now: the model was told
		// "confidence ≥ N required" but nothing enforced it, so a
		// self-reported 40 could open under a minimum of 80. The
		// check sits BEFORE the signalManagedExit early return: it
		// does not depend on take-profit, so signal-managed opens
		// must not bypass it. (The kernel honors 0 = disabled, but
		// strategy normalization floors min_confidence at 50, so a
		// saved strategy always has the gate on at 50–100.)
		if gates.minConfidence > 0 && d.Confidence < gates.minConfidence {
			return fmt.Errorf("%s confidence %d below strategy minimum %d (min_confidence), rejecting open", d.Symbol, d.Confidence, gates.minConfidence)
		}

		// P42 execution guards. Like the confidence gate they do not
		// depend on take-profit, so they sit BEFORE the
		// signalManagedExit early return. All three are opt-in; with
		// none configured this block never runs. When any guard IS
		// configured, verification data (current price, computed
		// checks) must exist — fail-closed, same doctrine as the
		// risk/reward gate: an unverifiable guard must not pass on
		// invented data.
		if gates.maxRiskPerTradePct > 0 || gates.minStopATRMultiple > 0 || gates.requireStructuralStop {
			entryPrice, ok := 0.0, false
			if gates.priceOf != nil {
				entryPrice, ok = gates.priceOf(d.Symbol)
			}
			if !ok || entryPrice <= 0 {
				return fmt.Errorf("cannot verify execution guards for %s: no current market price available, rejecting open (fail-closed)", d.Symbol)
			}
			var stopDist float64
			if d.Action == "open_long" {
				stopDist = entryPrice - d.StopLoss
			} else {
				stopDist = d.StopLoss - entryPrice
			}
			if stopDist <= 0 {
				return fmt.Errorf("for %s, stop loss %.4f is not beyond the current price %.4f, rejecting open", d.Action, d.StopLoss, entryPrice)
			}
			if gates.minStopATRMultiple > 0 || gates.requireStructuralStop {
				var checks *primaryChecks
				if gates.checksOf != nil {
					checks = gates.checksOf(d.Symbol)
				}
				if checks == nil || !checks.OK {
					return fmt.Errorf("cannot verify execution guards for %s: computed primary-timeframe checks unavailable, rejecting open (fail-closed)", d.Symbol)
				}
				if gates.minStopATRMultiple > 0 && stopDist < gates.minStopATRMultiple*checks.ATR14 {
					return fmt.Errorf("%s stop distance %.4f is tighter than %.1f×ATR14(%s) %.4f, rejecting open (min_stop_atr_multiple)",
						d.Symbol, stopDist, gates.minStopATRMultiple, checks.Timeframe, gates.minStopATRMultiple*checks.ATR14)
				}
				if gates.requireStructuralStop {
					if d.Action == "open_long" && !(d.StopLoss < checks.SwingLow) {
						return fmt.Errorf("%s long stop %.4f is not below the %s swing low %.4f, rejecting open (require_structural_stop)",
							d.Symbol, d.StopLoss, checks.Timeframe, checks.SwingLow)
					}
					if d.Action == "open_short" && !(d.StopLoss > checks.SwingHigh) {
						return fmt.Errorf("%s short stop %.4f is not above the %s swing high %.4f, rejecting open (require_structural_stop)",
							d.Symbol, d.StopLoss, checks.Timeframe, checks.SwingHigh)
					}
				}
			}
			if gates.maxRiskPerTradePct > 0 {
				// Risk-anchored sizing: the widest stop the budget
				// allows decides the size, not the other way round.
				// maxNotional × (stopDist/entryPrice) = budget.
				maxNotional := accountEquity * gates.maxRiskPerTradePct / 100 / (stopDist / entryPrice)
				if d.PositionSizeUSD > maxNotional {
					if maxNotional < minPositionSize {
						return fmt.Errorf("%s risk budget %.1f%% of equity allows at most %.2f USDT at this stop distance, below the minimum position size %.2f USDT, rejecting open (max_risk_per_trade_pct)",
							d.Symbol, gates.maxRiskPerTradePct, maxNotional, minPositionSize)
					}
					logger.Infof("✂️  [Risk Budget Trim] %s size %.2f exceeds the %.1f%%-of-equity stop-risk budget at stop distance %.2f%%, trimming to %.2f USDT",
						d.Symbol, d.PositionSizeUSD, gates.maxRiskPerTradePct, stopDist/entryPrice*100, maxNotional)
					d.PositionSizeUSD = maxNotional
				}
			}
		}
		if signalManagedExit {
			if d.TakeProfit != 0 {
				return fmt.Errorf("take profit must be 0 when exits are signal-managed")
			}
			return nil
		}
		if d.TakeProfit <= 0 {
			return fmt.Errorf("stop loss and take profit must be greater than 0")
		}

		if d.Action == "open_long" {
			if d.StopLoss >= d.TakeProfit {
				return fmt.Errorf("for long positions, stop loss price must be less than take profit price")
			}
		} else {
			if d.StopLoss <= d.TakeProfit {
				return fmt.Errorf("for short positions, stop loss price must be greater than take profit price")
			}
		}

		// The risk/reward gate is the strategy's configured
		// min_risk_reward_ratio — the same value written into the AI
		// prompt. A configured value of 0 disables the gate (the user's
		// explicit choice).
		//
		// P32/#1: the ratio is computed from the symbol's ACTUAL current
		// market price. The previous implementation fabricated an entry
		// price at SL ± 0.2·(TP−SL), which made the ratio identically
		// 4.0 for every open — a gate ≤4 never rejected anything and a
		// gate in (4,10] rejected everything. When no trustworthy price
		// exists for the symbol the open is rejected (fail-closed):
		// an unverifiable risk/reward must never pass on invented data.
		if gates.minRiskRewardRatio > 0 {
			entryPrice, ok := 0.0, false
			if gates.priceOf != nil {
				entryPrice, ok = gates.priceOf(d.Symbol)
			}
			if !ok || entryPrice <= 0 {
				return fmt.Errorf("cannot verify risk/reward for %s: no current market price available, rejecting open (fail-closed)", d.Symbol)
			}
			var risk, reward float64
			if d.Action == "open_long" {
				if !(d.StopLoss < entryPrice && entryPrice < d.TakeProfit) {
					return fmt.Errorf("for long positions, current price %.4f must be between stop loss %.4f and take profit %.4f", entryPrice, d.StopLoss, d.TakeProfit)
				}
				risk = entryPrice - d.StopLoss
				reward = d.TakeProfit - entryPrice
			} else {
				if !(d.TakeProfit < entryPrice && entryPrice < d.StopLoss) {
					return fmt.Errorf("for short positions, current price %.4f must be between take profit %.4f and stop loss %.4f", entryPrice, d.TakeProfit, d.StopLoss)
				}
				risk = d.StopLoss - entryPrice
				reward = entryPrice - d.TakeProfit
			}
			riskRewardRatio := reward / risk
			if riskRewardRatio < gates.minRiskRewardRatio {
				return fmt.Errorf("risk/reward ratio too low (%.2f:1), must be ≥%.1f:1 [entry: %.4f stop loss: %.4f take profit: %.4f]",
					riskRewardRatio, gates.minRiskRewardRatio, entryPrice, d.StopLoss, d.TakeProfit)
			}
		}
	}

	return nil
}
