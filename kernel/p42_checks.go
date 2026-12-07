package kernel

import (
	"fmt"
	"strings"

	"nofx/market"
	"nofx/store"
)

// ============================================================================
// P42: deterministic per-candidate checks, computed by code from the
// primary-timeframe series — the same numbers the prompt prints and
// the kernel gates enforce, so the model never has to hand-compute
// them (hand arithmetic produced real misreads in production: a 4h
// EMA cross read as "aligned", an ATR distance estimated by eye).
// ============================================================================

// primaryChecks carries the computed primary-timeframe facts for one
// candidate. OK=false means the series was too short to compute them;
// gates that opted in fail closed on !OK, mirroring the RR price gate.
type primaryChecks struct {
	Timeframe  string
	ATR14      float64
	EMA20      float64
	DistATR    float64 // (price − EMA20) / ATR14, signed
	SwingLow   float64 // most recent pivot low of completed bars
	SwingHigh  float64 // most recent pivot high of completed bars
	VolRatio   float64 // last completed bar volume / mean of prior bars
	VolBars    int     // how many prior bars the volume mean covers
	OK         bool
}

// resolvePrimaryTimeframe returns the effective primary timeframe for a
// strategy kline config: the configured primary, else the first selected
// timeframe, else the platform default "3m". Market-data fetch, prompt
// rendering and the P42 guard checks all resolve through here (P42.2) —
// they previously diverged (fetch fell back to the first selected
// timeframe, the checks to "3m", the prompt passed the raw string), which
// could fail-close every guarded open for strategies created via the API
// with an empty primary_timeframe but a non-empty selection.
func resolvePrimaryTimeframe(k store.KlineConfig) string {
	if tf := strings.TrimSpace(k.PrimaryTimeframe); tf != "" {
		return tf
	}
	for _, tf := range k.SelectedTimeframes {
		if tf = strings.TrimSpace(tf); tf != "" {
			return tf
		}
	}
	return "3m"
}

// computePrimaryChecks derives the checks from the symbol's primary
// timeframe series. The final kline is the still-forming bar and is
// excluded from swing/volume computation; EMA20/ATR use the same
// tail values the prompt prints.
func computePrimaryChecks(data *market.Data, timeframe string) *primaryChecks {
	if data == nil || timeframe == "" {
		return &primaryChecks{Timeframe: timeframe}
	}
	series, ok := data.TimeframeData[timeframe]
	if !ok || series == nil || len(series.Klines) < 6 || series.ATR14 <= 0 {
		return &primaryChecks{Timeframe: timeframe}
	}
	ema20 := 0.0
	if n := len(series.EMA20Values); n > 0 {
		ema20 = series.EMA20Values[n-1]
	}
	if ema20 <= 0 || data.CurrentPrice <= 0 {
		return &primaryChecks{Timeframe: timeframe}
	}
	completed := series.Klines[:len(series.Klines)-1]
	if len(completed) < 5 {
		return &primaryChecks{Timeframe: timeframe}
	}
	volRatio, volBars := volumeRatio(completed)
	c := &primaryChecks{
		Timeframe: timeframe,
		ATR14:     series.ATR14,
		EMA20:     ema20,
		DistATR:   (data.CurrentPrice - ema20) / series.ATR14,
		SwingLow:  recentPivotLow(completed),
		SwingHigh: recentPivotHigh(completed),
		VolRatio:  volRatio,
		VolBars:   volBars,
	}
	c.OK = c.SwingLow > 0 && c.SwingHigh > 0
	return c
}

// recentPivotLow returns the most recent pivot low (a bar whose low
// is strictly below the two bars before it and no higher than the
// two bars after it). Falls back to the lowest low of the last 12
// completed bars when no pivot exists.
func recentPivotLow(bars []market.KlineBar) float64 {
	for i := len(bars) - 3; i >= 2; i-- {
		lo := bars[i].Low
		if lo < bars[i-1].Low && lo < bars[i-2].Low && lo <= bars[i+1].Low && lo <= bars[i+2].Low {
			return lo
		}
	}
	start := 0
	if len(bars) > 12 {
		start = len(bars) - 12
	}
	m := bars[start].Low
	for _, b := range bars[start:] {
		if b.Low < m {
			m = b.Low
		}
	}
	return m
}

// recentPivotHigh mirrors recentPivotLow for highs.
func recentPivotHigh(bars []market.KlineBar) float64 {
	for i := len(bars) - 3; i >= 2; i-- {
		hi := bars[i].High
		if hi > bars[i-1].High && hi > bars[i-2].High && hi >= bars[i+1].High && hi >= bars[i+2].High {
			return hi
		}
	}
	start := 0
	if len(bars) > 12 {
		start = len(bars) - 12
	}
	m := bars[start].High
	for _, b := range bars[start:] {
		if b.High > m {
			m = b.High
		}
	}
	return m
}

// volumeRatio is the last completed bar's volume over the mean
// volume of up to 20 completed bars before it; it also returns how
// many bars the mean actually covers (fewer when the fetched series
// is short — the printed label must say the real count, P42.1).
func volumeRatio(completed []market.KlineBar) (float64, int) {
	n := len(completed)
	if n < 2 {
		return 0, 0
	}
	last := completed[n-1].Volume
	from := n - 1 - 20
	if from < 0 {
		from = 0
	}
	prior := completed[from : n-1]
	if len(prior) == 0 {
		return 0, 0
	}
	sum := 0.0
	for _, b := range prior {
		sum += b.Volume
	}
	mean := sum / float64(len(prior))
	if mean <= 0 {
		return 0, len(prior)
	}
	return last / mean, len(prior)
}

// formatComputedChecks renders the one-line checks block printed
// under each candidate in the user prompt.
func formatComputedChecks(c *primaryChecks) string {
	if c == nil || !c.OK {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Computed checks (%s, code-calculated — cite these, do not recompute): dist_to_ema20 = %+.2f ATR | swing_low = %s | swing_high = %s | last_completed_bar volume ratio = %.2f (vs %d-bar mean) | atr14 = %s\n",
		c.Timeframe, c.DistATR, formatCompactPrice(c.SwingLow), formatCompactPrice(c.SwingHigh), c.VolRatio, c.VolBars, formatCompactPrice(c.ATR14)))
	return sb.String()
}
