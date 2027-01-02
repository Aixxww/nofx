package kernel

import (
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"strings"
)

// funnelFactorSCountQ1 computes the number of Strong ("S") factors from the
// 5-factor table in new-entry-standards.txt using code-measured values only.
// Missing or non-finite inputs are treated as N/A (excluded). For
// short_distribution candidates, CLV24h and Mom24hPct are explicitly N/A.
//
// Named distinctly for Q-1 Stage 2 tier sorting so merge deduplication against
// P-1 factor-printing helpers is straightforward.
func funnelFactorSCountQ1(coin CandidateCoin, side string, data *market.Data) int {
	normSide := strings.ToLower(strings.TrimSpace(side))
	if normSide != "short" {
		normSide = "long"
	}

	meta := coin.FunnelOrigin
	isShortDist := false
	if normSide == "short" {
		if meta != nil && meta.Archetype == localdata.PatternShortDistribution {
			isShortDist = true
		} else if containsTag(coin.PatternTags, localdata.PatternShortDistribution) {
			isShortDist = true
		}
	}

	var completed15 []market.KlineBar
	if data != nil {
		if s15, ok := data.TimeframeData["15m"]; ok && s15 != nil {
			completed15 = completedBarsForChecks(s15)
		}
	}

	// 1. Taker Buy Ratio (tbr1h): Long S >= 0.54; Short S <= 0.46.
	var tbrVal float64
	hasTBR := false
	if meta != nil && meta.TakerBuyShare1h != nil && isFiniteQ1(*meta.TakerBuyShare1h) {
		tbrVal = *meta.TakerBuyShare1h
		hasTBR = true
	} else if tbr, ok := extractCompleted1hTakerBuyRatio(data); ok && isFiniteQ1(tbr) {
		tbrVal = tbr
		hasTBR = true
	} else if fb := fallback1hTakerBuyShareFrom15m(completed15); fb != nil && isFiniteQ1(*fb) {
		tbrVal = *fb
		hasTBR = true
	}

	// 2. 15m Volume Ratio: Long S >= 1.5; Short S >= 1.5 on a down bar (Close < Open).
	var vol15 float64
	hasVol15 := false
	last15Down := false
	if len(completed15) >= 2 {
		v, bars := volumeRatio(completed15)
		if bars > 0 && isFiniteQ1(v) {
			vol15 = v
			hasVol15 = true
			lastBar := completed15[len(completed15)-1]
			last15Down = lastBar.Close < lastBar.Open
		}
	}

	// 3. CLV (clv24h): Long S >= 0.85; Short S <= 0.15 (N/A for short_distribution).
	var clv float64
	hasCLV := false
	if !isShortDist && meta != nil && meta.CLV24h != nil && isFiniteQ1(*meta.CLV24h) {
		clv = *meta.CLV24h
		hasCLV = true
	}

	// 4. Funding Rate (8h equiv, decimal): Long S < 0%; Short S >= +0.02% (0.0002).
	var funding8h float64
	hasFunding := false
	if meta != nil && isFiniteQ1(meta.Funding8hEquiv) {
		if (data != nil && data.FundingRateKnown) || meta.Funding8hEquiv != 0 {
			funding8h = meta.Funding8hEquiv
			hasFunding = true
		}
	} else if data != nil && data.FundingRateKnown && isFiniteQ1(data.FundingRate) {
		iv := localdata.FundingIntervalHours(market.Normalize(coin.Symbol))
		if iv <= 0 {
			iv = localdata.DefaultFundingIntervalHours
		}
		funding8h = data.FundingRate * (8.0 / float64(iv))
		hasFunding = true
	}

	// 5. 24h Momentum (percent): Long S in [+5%, +12%]; Short S in [-10%, 0%) (N/A for short_distribution).
	// Note: a missing Mom24hPct defaults to 0.0, which is outside both S ranges.
	var mom24 float64
	hasMom24 := false
	if !isShortDist && meta != nil && isFiniteQ1(meta.Mom24hPct) {
		mom24 = meta.Mom24hPct
		hasMom24 = true
	}

	sCount := 0
	if normSide == "long" {
		if hasTBR && tbrVal >= 0.54 {
			sCount++
		}
		if hasVol15 && vol15 >= 1.5 {
			sCount++
		}
		if hasCLV && clv >= 0.85 {
			sCount++
		}
		if hasFunding && funding8h < 0.0 {
			sCount++
		}
		if hasMom24 && mom24 >= 5.0 && mom24 <= 12.0 {
			sCount++
		}
	} else {
		if hasTBR && tbrVal <= 0.46 {
			sCount++
		}
		if hasVol15 && vol15 >= 1.5 && last15Down {
			sCount++
		}
		if hasCLV && clv <= 0.15 {
			sCount++
		}
		if hasFunding && funding8h >= 0.0002 {
			sCount++
		}
		if hasMom24 && mom24 >= -10.0 && mom24 < 0.0 {
			sCount++
		}
	}
	return sCount
}

func isFiniteQ1(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}
