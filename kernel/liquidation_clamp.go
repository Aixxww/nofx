package kernel

import (
	"fmt"
	"math"
)

// LiquidationSafetyCushion is the extra adverse-move buffer (as a fraction of
// entry price) kept between the protective stop and the liquidation price. It
// covers maintenance margin plus mark/last basis so a STOP_MARKET order always
// triggers before isolated/cross liquidation (P1-T9 / MF-19).
const LiquidationSafetyCushion = 0.03

// LiquidationSafeMaxLeverage returns the highest leverage at which the
// liquidation price stays beyond a stop placed stopDist away from refPrice:
//
//	maxSafeLev = max(1, floor(1 / (stopDist/refPrice + LiquidationSafetyCushion)))
//
// ok=false means the inputs are unusable (stopDist <= 0 or refPrice <= 0) and
// no clamp applies.
func LiquidationSafeMaxLeverage(stopDist, refPrice float64) (maxSafeLev int, ok bool) {
	if stopDist <= 0 || refPrice <= 0 || math.IsNaN(stopDist) || math.IsNaN(refPrice) ||
		math.IsInf(stopDist, 0) || math.IsInf(refPrice, 0) {
		return 0, false
	}
	stopDistRatio := stopDist / refPrice
	maxSafeLev = int(math.Floor(1.0 / (stopDistRatio + LiquidationSafetyCushion)))
	if maxSafeLev < 1 {
		maxSafeLev = 1
	}
	return maxSafeLev, true
}

// ClampLeverageForLiquidation steps leverage down to LiquidationSafeMaxLeverage
// when it exceeds it. It returns the (possibly unchanged) leverage and a
// human-readable note when a clamp happened (empty otherwise). Position size /
// risk budget is never touched — only the margin posted per unit notional.
func ClampLeverageForLiquidation(leverage int, stopDist, refPrice float64) (int, string) {
	maxSafeLev, ok := LiquidationSafeMaxLeverage(stopDist, refPrice)
	if !ok || leverage <= maxSafeLev {
		return leverage, ""
	}
	note := fmt.Sprintf("leverage stepped down %dx -> %dx to keep liquidation outside %.2f%% stop",
		leverage, maxSafeLev, stopDist/refPrice*100)
	return maxSafeLev, note
}
