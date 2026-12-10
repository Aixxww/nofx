package localdata

import (
	"log"
	"time"
)

// ============================================================================
// P46-2: Stage 1 AI500 Coarse Funnel
//
// Filters the 5-minute snapshot universe into a clean ~35-symbol active
// pool BEFORE Stage 2 multi-timeframe structure & room-to-run screening:
//   - Liquidity / OI floors: $10M quote vol, $8M OI (when not overridden)
//   - Absolute momentum corridor: eliminates dead coins and exhausted pumps
//   - 24h range location (CLV): avoids buying >0.88 highs or <0.55 broken dips
//   - Funding & OI participation hygiene
//   - CoinFlow CVD / 1h taker net-flow divergence check (when flow data exists)
//
// Opt-in via SelectionParams.FunnelMode (false = exact pre-P46 behavior).
// ============================================================================

const (
	// FunnelMinQuoteVolume raises the liquidity floor from $5M to $10M in
	// funnel mode to reduce market-order slippage and wick noise.
	FunnelMinQuoteVolume = 10_000_000.0
	// FunnelDefaultMinOIValueUSD raises the OI floor from $5M to $8M when
	// the strategy leaves MinOIValueUSD unset (0).
	FunnelDefaultMinOIValueUSD = 8_000_000.0

	// Long corridor (absolute %): active trend, not yet overextended.
	funnelLongMom24Min   = 3.0
	funnelLongMom24Max   = 18.0
	funnelLongMom1hMin   = -1.5
	funnelLongMom1hMax   = 3.5
	funnelLongCLVMin     = 0.55
	funnelLongCLVMax     = 0.88
	funnelLongOI1hMin    = -0.5
	funnelLongFundingMax = 0.0003 // +0.03% / 8h

	// Short corridor (absolute %): clean downtrend OR exhausted rally breakdown.
	funnelShortMom24Min       = -18.0
	funnelShortMom24Max       = -3.0
	funnelShortDistMom24Min   = 12.0 // distribution short: prior pump > +12%
	funnelShortDistMom1hMax   = -1.5 // ...and already rolling over on 1h
	funnelShortMom1hMin       = -3.5
	funnelShortMom1hMax       = 1.5
	funnelShortCLVMin         = 0.12
	funnelShortCLVMax         = 0.45
	funnelShortDistCLVMax     = 0.85
	funnelShortFundingMin     = -0.0003 // -0.03% / 8h
)

// flowHint summarizes a symbol's 1h taker net flow and CVD slope from
// persisted CoinFlow rows (provenance "computed").
type flowHint struct {
	Has1hNet bool
	Net1h    float64
	HasSlope bool
	Slope    float64
}

// snapshotCLV returns the symbol's 24h range location in [0, 1]:
// (Last - Low) / (High - Low). Returns (0.5, false) for degenerate ranges.
func snapshotCLV(s SymbolSnapshot) (float64, bool) {
	span := s.HighPrice - s.LowPrice
	if span <= 0 || s.LastPrice <= 0 {
		return 0.5, false
	}
	pos := (s.LastPrice - s.LowPrice) / span
	if pos < 0 {
		pos = 0
	}
	if pos > 1 {
		pos = 1
	}
	return pos, true
}

// passesFunnelLong reports whether a snapshot passes the Stage 1 long funnel.
func passesFunnelLong(s SymbolSnapshot, mom1h *float64, oi1h *float64, flow *flowHint) bool {
	if s.QuoteVolume < FunnelMinQuoteVolume {
		return false
	}
	if s.PriceChangePct < funnelLongMom24Min || s.PriceChangePct > funnelLongMom24Max {
		return false
	}
	if mom1h != nil && (*mom1h < funnelLongMom1hMin || *mom1h > funnelLongMom1hMax) {
		return false
	}
	if clv, ok := snapshotCLV(s); ok {
		if clv < funnelLongCLVMin || clv > funnelLongCLVMax {
			return false
		}
	}
	if oi1h != nil && *oi1h < funnelLongOI1hMin {
		return false
	}
	if s.FundingRate >= funnelLongFundingMax {
		return false
	}
	// CoinFlow distribution trap: both 1h taker flow and CVD slope negative.
	if flow != nil && flow.Has1hNet && flow.HasSlope && flow.Net1h < 0 && flow.Slope < 0 {
		return false
	}
	return true
}

// passesFunnelShort reports whether a snapshot passes the Stage 1 short funnel
// (either a healthy downtrend or an exhausted-rally distribution rollover).
func passesFunnelShort(s SymbolSnapshot, mom1h *float64, flow *flowHint) bool {
	if s.QuoteVolume < FunnelMinQuoteVolume {
		return false
	}
	if s.FundingRate <= funnelShortFundingMin {
		return false
	}
	if mom1h != nil && (*mom1h < funnelShortMom1hMin || *mom1h > funnelShortMom1hMax) {
		return false
	}
	clv, hasCLV := snapshotCLV(s)

	downtrend := s.PriceChangePct >= funnelShortMom24Min && s.PriceChangePct <= funnelShortMom24Max
	if downtrend && hasCLV && (clv < funnelShortCLVMin || clv > funnelShortCLVMax) {
		downtrend = false
	}

	distribution := s.PriceChangePct >= funnelShortDistMom24Min &&
		mom1h != nil && *mom1h <= funnelShortDistMom1hMax &&
		(!hasCLV || clv <= funnelShortDistCLVMax)

	if !downtrend && !distribution {
		return false
	}
	// CoinFlow absorption trap: both 1h taker flow and CVD slope positive.
	if flow != nil && flow.Has1hNet && flow.HasSlope && flow.Net1h > 0 && flow.Slope > 0 {
		return false
	}
	return true
}

// filterSnapshotsForFunnel applies the P46-2 Stage 1 coarse funnel to the
// snapshot universe according to params.Direction and optional CoinFlow hints.
// Returns the surviving snapshots and a per-symbol side map ("long" | "short").
func filterSnapshotsForFunnel(
	current []SymbolSnapshot,
	priceDelta1hPct, oiDelta1hPct map[string]float64,
	flowHints map[string]*flowHint,
	params SelectionParams,
) ([]SymbolSnapshot, map[string]string) {
	kept := make([]SymbolSnapshot, 0, len(current))
	sideOf := make(map[string]string, len(current))
	oiFloor := FunnelDefaultMinOIValueUSD
	if params.MinOIValueUSD < 0 {
		oiFloor = 0
	} else if params.MinOIValueUSD > 0 {
		oiFloor = params.MinOIValueUSD
	}

	for _, s := range current {
		if s.LastPrice <= 0 || s.QuoteVolume < FunnelMinQuoteVolume {
			continue
		}
		if oiFloor > 0 && s.OpenInterestVal != nil && *s.OpenInterestVal < oiFloor {
			continue
		}
		var m1, o1 *float64
		if v, ok := priceDelta1hPct[s.Symbol]; ok {
			vv := v
			m1 = &vv
		}
		if v, ok := oiDelta1hPct[s.Symbol]; ok {
			vv := v
			o1 = &vv
		}
		fh := flowHints[s.Symbol]

		switch params.Direction {
		case DirectionLongOnly:
			if passesFunnelLong(s, m1, o1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "long"
			}
		case DirectionLongShortSplit:
			if passesFunnelLong(s, m1, o1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "long"
			} else if passesFunnelShort(s, m1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "short"
			}
		default: // "both" / ""
			if passesFunnelLong(s, m1, o1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "long"
			} else if passesFunnelShort(s, m1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "short"
			}
		}
	}
	return kept, sideOf
}

// loadFunnelFlowHints loads recent Binance OrderFlow hints for a set of
// symbols from the local repository. Errors or missing history degrade
// gracefully (symbol omitted from map, never fails selection).
func (p *Provider) loadFunnelFlowHints(symbols []string, roundAt time.Time) map[string]*flowHint {
	if p == nil || p.repo == nil || len(symbols) == 0 {
		return nil
	}
	since := roundAt.Add(-flowLookback)
	if roundAt.IsZero() {
		since = time.Now().UTC().Add(-flowLookback)
	}
	hints := make(map[string]*flowHint, len(symbols))
	for _, sym := range symbols {
		rows, err := p.repo.FlowStatsSince("binance", NormalizeSymbol(sym), since)
		if err != nil || len(rows) == 0 {
			continue
		}
		of := assembleOrderFlow(rows)
		if of == nil {
			continue
		}
		h := &flowHint{}
		if v, ok := of.NetFlowQuote["1h"]; ok {
			h.Has1hNet = true
			h.Net1h = v
		}
		if of.CVDSlopePerHour != nil {
			h.HasSlope = true
			h.Slope = *of.CVDSlopePerHour
		}
		if h.Has1hNet || h.HasSlope {
			hints[sym] = h
		}
	}
	if len(hints) > 0 {
		log.Printf("ai500 funnel stage-1: loaded CoinFlow hints for %d/%d symbols", len(hints), len(symbols))
	}
	return hints
}
