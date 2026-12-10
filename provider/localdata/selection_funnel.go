package localdata

import (
	"log"
	"time"

	"nofx/store"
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
	funnelShortMom24Min     = -18.0
	funnelShortMom24Max     = -3.0
	funnelShortDistMom24Min = 12.0 // distribution short: prior pump > +12%
	funnelShortDistMom1hMax = -1.5 // ...and already rolling over on 1h
	funnelShortMom1hMin     = -3.5
	funnelShortMom1hMax     = 1.5
	funnelShortCLVMin       = 0.12
	funnelShortCLVMax       = 0.45
	funnelShortDistCLVMax   = 0.85
	funnelShortFundingMin   = -0.0003 // -0.03% / 8h

	// funnelFlowWindow anchors Stage-1 order-flow evaluation to the actual
	// trailing 1-hour interval [roundAt - 1h, roundAt] (P46 F-06).
	funnelFlowWindow = time.Hour
	// funnelFlowMaxStaleness exempts symbols whose newest computed flow bucket
	// at or before roundAt is >30 minutes old so stale flow is never evaluated
	// as current 1h distribution/absorption (P46 F-06).
	funnelFlowMaxStaleness = 30 * time.Minute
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

// funnelShortScore computes a direction-aware [0, 100] score for Stage-1 short
// candidates so shorts are ranked best-first rather than picked from the
// illiquid/oversold tail of a long-oriented composite score (P46 F-05).
//   - Liquidity & Volatility: higher percentile = deeper book & active range.
//   - Momentum1h: (1 - pct) rewards active 1h downward rollover / breakdown.
//   - Momentum24h: distribution shorts (24h >= +12%) use pcts.mom24 (larger
//     prior rally = stronger mean-reversion fuel); downtrend shorts
//     ([-18%, -3%]) score by remaining unexhausted corridor above -18% so
//     deeply oversold -17.9% coins rank below healthy mid-corridor downtrends.
//   - OIDelta1h: distribution rollovers reward active OI shift (unwinding or
//     new short build); downtrend shorts reward rising OI participation.
func funnelShortScore(f symbolFeatures, pcts factorPcts, i int, w ScoreWeights) (score float64, ok bool) {
	sum, wsum := 0.0, 0.0
	add := func(weight, val float64, available bool) {
		if !available || weight <= 0 {
			return
		}
		sum += weight * val
		wsum += weight
	}
	isDist := f.momentum24h >= funnelShortDistMom24Min
	var mom24Val float64
	if isDist {
		mom24Val = pcts.mom24[i]
	} else {
		span := funnelShortMom24Max - funnelShortMom24Min
		if span > 0 {
			mom24Val = (f.momentum24h - funnelShortMom24Min) / span
			if mom24Val < 0 {
				mom24Val = 0
			}
			if mom24Val > 1 {
				mom24Val = 1
			}
		}
	}
	oiVal := pcts.oi[i]
	if isDist && (1.0-pcts.oi[i]) > oiVal {
		oiVal = 1.0 - pcts.oi[i]
	}

	add(w.Liquidity, pcts.liq[i], true)
	add(w.Momentum24h, mom24Val, true)
	add(w.Volatility, pcts.vol[i], true)
	add(w.Momentum1h, 1.0-pcts.mom1h[i], f.momentum1h != nil)
	add(w.OIDelta1h, oiVal, f.oiDelta1h != nil)
	if wsum == 0 {
		return 0, false
	}
	return 100 * sum / wsum, true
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
	oiFloor := params.EffectiveMinOIValueUSD()

	for _, s := range current {
		if s.LastPrice <= 0 || s.QuoteVolume < FunnelMinQuoteVolume {
			continue
		}
		// Unsampled OI (OpenInterestVal == nil, e.g. rank #81+ by quote volume
		// in localdata) is exempt in Stage 1 and verified against the identical
		// EffectiveMinOIValueUSD floor during live market-data fetch (F-09).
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
		case DirectionLongShortSplit:
			if passesFunnelLong(s, m1, o1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "long"
			} else if passesFunnelShort(s, m1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "short"
			}
		default: // DirectionLongOnly, DirectionBoth, "" — only explicit long_short_split emits [board: short] (P30 / P46 F-05)
			if passesFunnelLong(s, m1, o1, fh) {
				kept = append(kept, s)
				sideOf[s.Symbol] = "long"
			}
		}
	}
	return kept, sideOf
}

// computeFunnelFlowHint evaluates one symbol's trailing 1h taker net flow and
// trailing 1h CVD slope strictly anchored at roundAt (P46 F-06):
//   - Rows with ts > roundAt are excluded (no lookahead).
//   - If the symbol's newest computed row <= roundAt is >30m older than
//     roundAt, returns nil (stale flow treated as no-flow / exempt).
//   - 1h net flow sums buckets in (roundAt - 1h, roundAt].
//   - CVD slope per hour is computed from the earliest and latest CVDQuote
//     points within [roundAt - 1h, roundAt] (requiring >= 30m span).
func computeFunnelFlowHint(rows []store.FlowStatsSnapshot, roundAt time.Time) *flowHint {
	if len(rows) == 0 || roundAt.IsZero() {
		return nil
	}
	roundUnix := roundAt.Unix()
	windowStartUnix := roundAt.Add(-funnelFlowWindow).Unix()
	maxStaleSec := int64(funnelFlowMaxStaleness.Seconds())

	var newestTs int64
	hasComputed := false
	var netSum float64
	var netCount int
	var firstCVD, lastCVD *store.FlowStatsSnapshot

	for i := range rows {
		r := &rows[i]
		if r.Ts > roundUnix {
			continue
		}
		if r.NetFlowQuote == nil && r.CVDQuote == nil {
			continue
		}
		if !hasComputed || r.Ts > newestTs {
			newestTs = r.Ts
			hasComputed = true
		}
		if r.NetFlowQuote != nil && r.Ts > windowStartUnix {
			netSum += *r.NetFlowQuote
			netCount++
		}
		if r.CVDQuote != nil && r.Ts >= windowStartUnix {
			if firstCVD == nil || r.Ts < firstCVD.Ts {
				firstCVD = r
			}
			if lastCVD == nil || r.Ts > lastCVD.Ts {
				lastCVD = r
			}
		}
	}
	if !hasComputed || roundUnix-newestTs > maxStaleSec {
		return nil
	}

	h := &flowHint{}
	if netCount > 0 {
		h.Has1hNet = true
		h.Net1h = netSum
	}
	if firstCVD != nil && lastCVD != nil && lastCVD.Ts > firstCVD.Ts {
		spanHours := float64(lastCVD.Ts-firstCVD.Ts) / 3600.0
		if spanHours >= 0.5 {
			h.HasSlope = true
			h.Slope = (*lastCVD.CVDQuote - *firstCVD.CVDQuote) / spanHours
		}
	}
	if !h.Has1hNet && !h.HasSlope {
		return nil
	}
	return h
}

// loadFunnelFlowHints batch-loads trailing-1h Binance OrderFlow hints bounded
// by [roundAt - 1h, roundAt] from the local repository (P46 F-06). Errors,
// missing history, or stale rows (>30m older than roundAt) degrade gracefully
// (symbol omitted from map / exempt, never fails selection).
func (p *Provider) loadFunnelFlowHints(symbols []string, roundAt time.Time) map[string]*flowHint {
	if p == nil || p.repo == nil || len(symbols) == 0 {
		return nil
	}
	if roundAt.IsZero() {
		roundAt = time.Now().UTC()
	}
	since := roundAt.Add(-funnelFlowWindow)

	normSyms := make([]string, 0, len(symbols))
	seenNorm := make(map[string]bool, len(symbols))
	for _, sym := range symbols {
		ns := NormalizeSymbol(sym)
		if !seenNorm[ns] {
			seenNorm[ns] = true
			normSyms = append(normSyms, ns)
		}
	}

	batch, err := p.repo.FlowStatsWindowBatch("binance", normSyms, since, roundAt)
	if err != nil || len(batch) == 0 {
		return nil
	}

	hints := make(map[string]*flowHint, len(batch))
	for _, sym := range symbols {
		rows := batch[NormalizeSymbol(sym)]
		if h := computeFunnelFlowHint(rows, roundAt); h != nil {
			hints[sym] = h
		}
	}
	if len(hints) > 0 {
		log.Printf("ai500 funnel stage-1: loaded CoinFlow hints for %d/%d symbols", len(hints), len(symbols))
	}
	return hints
}
