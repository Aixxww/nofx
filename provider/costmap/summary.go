package costmap

import (
	"fmt"
	"strings"
)

// SummaryLines renders the condensed 5–8 line structure digest of a map
// for the LLM decision prompt (Tier 2). The first line always marks the
// block as a model estimate — the numbers are profile-derived, never
// measured positions, and the model must not treat them as exact.
//
// Magnitudes are bucketed into classes (dominant / heavy / moderate /
// light) instead of raw dollars for the same reason: the estimate's
// precision does not support exact figures in a reasoning context.
func SummaryLines(p *Payload) []string {
	if p == nil || len(p.Bins) == 0 || p.MarkPrice <= 0 {
		return nil
	}
	s := p.Signals
	mark := p.MarkPrice
	lines := []string{
		"Cost/liq structure (MODEL ESTIMATE from 30d volume profile + assumed leverage mix — NOT measured positions):",
	}

	// Densest cost anchor.
	lines = append(lines, fmt.Sprintf("- Densest cost (fair-value anchor): %.4g (%+.1f%%), dense zone %.4g–%.4g",
		s.DensestCost.Price, s.DensestCost.DistancePct, s.DensestCost.ZoneLow, s.DensestCost.ZoneHigh))

	// Trapped pressure.
	lines = append(lines, fmt.Sprintf("- Trapped pressure: longs underwater above $%s vs shorts underwater below $%s; net overhang PnL $%s → %s",
		fmtUSD(p.Signals.TrappedPressure.TrappedLong),
		fmtUSD(p.Signals.TrappedPressure.TrappedShort),
		fmtUSD(p.Signals.TrappedPressure.NetPnL),
		leanWord(s.TrappedPressure.Lean, "net sell pressure", "net buyback support", "balanced")))

	// Nearest clusters / support-resistance.
	if sr := s.SupportResistance; sr.Support != nil || sr.Resistance != nil {
		var parts []string
		if sr.Support != nil {
			parts = append(parts, fmt.Sprintf("support %.4g (%+.1f%%, $%s trapped-short buyback)",
				sr.Support.Price, sr.Support.DistancePct, fmtUSD(sr.Support.Notional)))
		}
		if sr.Resistance != nil {
			parts = append(parts, fmt.Sprintf("resistance %.4g (%+.1f%%, $%s trapped-long breakeven-sell)",
				sr.Resistance.Price, sr.Resistance.DistancePct, fmtUSD(sr.Resistance.Notional)))
		}
		lines = append(lines, "- Nearest trapped clusters: "+strings.Join(parts, "; "))
	}

	// Liquidation fuel.
	lf := s.LiquidationFuel
	lines = append(lines, fmt.Sprintf("- Liquidation fuel: short-liq above $%s (fuels rallies) vs long-liq below $%s (fuels drops), ratio %s → %s",
		fmtUSD(lf.FuelUp), fmtUSD(lf.FuelDown), ratioStr(lf.Ratio),
		leanWord(lf.Lean, "upside cascade fuel dominates", "downside cascade fuel dominates", "balanced")))

	// Heaviest liquidation level.
	if p.KeyLevels.MaxLiquidationPrice > 0 {
		lines = append(lines, fmt.Sprintf("- Heaviest liquidation cluster: %.4g (%+.1f%% from mark %.4g)",
			p.KeyLevels.MaxLiquidationPrice, p.KeyLevels.MaxLiquidationDistancePct, mark))
	}

	// Overall tension note: count of non-neutral leans each way.
	var bull, bear int
	for _, l := range []Lean{s.TrappedPressure.Lean, s.DensestCost.Lean, s.NearestTrapped.Lean, s.LiquidationFuel.Lean, s.SupportResistance.Lean} {
		switch l {
		case LeanBullish:
			bull++
		case LeanBearish:
			bear++
		}
	}
	lines = append(lines, fmt.Sprintf("- Structure leans: %d bullish / %d bearish / %d neutral across 5 sub-signals (they measure different groups and may conflict — weigh, do not just count)",
		bull, bear, 5-bull-bear))

	return lines
}

// SummaryText joins SummaryLines into one prompt block.
func SummaryText(p *Payload) string {
	lines := SummaryLines(p)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func leanWord(l Lean, bearish, bullish, neutral string) string {
	switch l {
	case LeanBearish:
		return bearish
	case LeanBullish:
		return bullish
	default:
		return neutral
	}
}

func ratioStr(r float64) string {
	if r >= 999 {
		return "∞ (no downside fuel)"
	}
	return fmt.Sprintf("%.2f", r)
}

// fmtUSD renders a notional compactly ($1.23M / $456K / $789).
func fmtUSD(v float64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var out string
	switch {
	case v >= 1e9:
		out = fmt.Sprintf("%.2fB", v/1e9)
	case v >= 1e6:
		out = fmt.Sprintf("%.2fM", v/1e6)
	case v >= 1e3:
		out = fmt.Sprintf("%.1fK", v/1e3)
	default:
		out = fmt.Sprintf("%.0f", v)
	}
	if neg {
		return "-" + out
	}
	return out
}
