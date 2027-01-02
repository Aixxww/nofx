package kernel

import (
	"fmt"
	"strings"

	"nofx/market"
	"nofx/provider/localdata"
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

	// P43: higher-timeframe facts the H-gates enforce and the prompt
	// cites. HTFOK=false means the 4h or 1h series was too short to
	// judge alignment; the P43 gates fail closed on it. Alignment is
	// defined exactly as the prompt states it: current price above
	// the timeframe's EMA20 AND that EMA20 above its EMA50.
	HTFOK          bool
	Aligned4h      bool
	Aligned1h      bool
	ShortAligned4h bool
	ShortAligned1h bool
	Dist1hATR      float64  // (price − 1h EMA20) / 1h ATR14, signed
	RSI1h        float64  // tail of the 1h RSI14 series; 0 = unknown
	OIChange1h   *float64 // percent; nil when OI history unavailable
	OIChange4h   *float64
	FundingRate          float64
	FundingKnown         bool
	FundingIntervalHours int
	// P46-2: unobstructed HTF room in primary-TF ATR14 units (long-side default).
	// RoomUnbounded=true means sufficient 48x1h/24x4h bars were present and no
	// opposing swing pivot barrier exists ahead of price.
	RoomATR       float64
	RoomKnown     bool
	RoomUnbounded bool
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
	if !ok || series == nil || series.ATR14 <= 0 {
		return &primaryChecks{Timeframe: timeframe}
	}
	klines := series.Klines
	if len(klines) < 6 && len(series.FullKlines) >= 6 {
		klines = series.FullKlines
	}
	if len(klines) < 6 {
		return &primaryChecks{Timeframe: timeframe}
	}
	ema20 := 0.0
	if n := len(series.EMA20Values); n > 0 {
		ema20 = series.EMA20Values[n-1]
	}
	if ema20 <= 0 || data.CurrentPrice <= 0 {
		return &primaryChecks{Timeframe: timeframe}
	}
	completed := klines[:len(klines)-1]
	if len(completed) < 5 {
		return &primaryChecks{Timeframe: timeframe}
	}
	volRatio, volBars := volumeRatio(completed)
	rawLo := recentPivotLow(completed)
	rawHi := recentPivotHigh(completed)
	swingBars := completedBarsForChecks(series)
	if len(swingBars) < 5 {
		swingBars = completed
	}
	swingLo, _ := unbreachedSwingLow(swingBars, data.CurrentPrice)
	swingHi, _ := unbreachedSwingHigh(swingBars, data.CurrentPrice)
	c := &primaryChecks{
		Timeframe: timeframe,
		ATR14:     series.ATR14,
		EMA20:     ema20,
		DistATR:   (data.CurrentPrice - ema20) / series.ATR14,
		SwingLow:  swingLo,
		SwingHigh: swingHi,
		VolRatio:  volRatio,
		VolBars:   volBars,
	}
	c.OK = rawLo > 0 && rawHi > 0

	// P43 higher-timeframe block. Independent of the primary series:
	// a missing/short 4h or 1h series leaves HTFOK=false rather than
	// failing the whole checks struct (pre-P43 consumers only need
	// the primary fields).
	if s4, ok4 := data.TimeframeData["4h"]; ok4 && s4 != nil {
		if s1, ok1 := data.TimeframeData["1h"]; ok1 && s1 != nil {
			a4, okA := tfAlignment(data.CurrentPrice, s4)
			a1, okB := tfAlignment(data.CurrentPrice, s1)
			sa4, _ := tfShortAlignment(data.CurrentPrice, s4)
			sa1, _ := tfShortAlignment(data.CurrentPrice, s1)
			if okA && okB && s1.ATR14 > 0 {
				c.HTFOK = true
				c.Aligned4h = a4
				c.Aligned1h = a1
				c.ShortAligned4h = sa4
				c.ShortAligned1h = sa1
				e20 := s1.EMA20Values[len(s1.EMA20Values)-1]
				c.Dist1hATR = (data.CurrentPrice - e20) / s1.ATR14
				if n := len(s1.RSI14Values); n > 0 {
					c.RSI1h = s1.RSI14Values[n-1]
				}
			}
		}
	}
	if data.OpenInterest != nil {
		c.OIChange1h = data.OpenInterest.ChangePct1h
		c.OIChange4h = data.OpenInterest.ChangePct4h
	}
	c.FundingRate = data.FundingRate
	c.FundingKnown = data.FundingRateKnown
	c.FundingIntervalHours = localdata.FundingIntervalHours(data.Symbol)
	return c
}

// populateFunnelRoomCheck attaches P46-2 room_atr to checks for the candidate's
// board side ("long" when empty). Invoked ONLY when AI500FunnelEnabled is true
// so default-off prompts stay byte-identical to pre-P46 (F-01, F-05).
func populateFunnelRoomCheck(data *market.Data, c *primaryChecks, boardSide string) {
	if c == nil || !c.OK {
		return
	}
	side := strings.ToLower(strings.TrimSpace(boardSide))
	if side == "" {
		side = "long"
	}
	if room, _, unbounded, ok := computeRoomAndSqueeze(data, c, side); ok {
		c.RoomATR = room
		c.RoomKnown = true
		c.RoomUnbounded = unbounded
	}
}

// tfAlignment reports whether price sits above the series' EMA20
// and that EMA20 sits above its EMA50 (both tail values). ok=false
// when either EMA series is missing or degenerate.
func tfAlignment(price float64, s *market.TimeframeSeriesData) (aligned bool, ok bool) {
	if s == nil || price <= 0 {
		return false, false
	}
	n20, n50 := len(s.EMA20Values), len(s.EMA50Values)
	if n20 == 0 || n50 == 0 {
		return false, false
	}
	e20, e50 := s.EMA20Values[n20-1], s.EMA50Values[n50-1]
	if e20 <= 0 || e50 <= 0 {
		return false, false
	}
	return price > e20 && e20 > e50, true
}

// tfShortAlignment mirrors tfAlignment for discretionary short trend gates
// (§5.2 G-S3): price < EMA20 && EMA20 < EMA50.
func tfShortAlignment(price float64, s *market.TimeframeSeriesData) (aligned bool, ok bool) {
	if s == nil || price <= 0 {
		return false, false
	}
	n20, n50 := len(s.EMA20Values), len(s.EMA50Values)
	if n20 == 0 || n50 == 0 {
		return false, false
	}
	e20, e50 := s.EMA20Values[n20-1], s.EMA50Values[n50-1]
	if e20 <= 0 || e50 <= 0 {
		return false, false
	}
	return price < e20 && e20 < e50, true
}

// unbreachedSwingLow finds the most recent un-breached 5-bar fractal pivot low
// strictly below refPrice across completed bars, falling back to the lowest
// positive low of the last 12 completed bars when strictly below refPrice
// (aligned with computeStructuralStopATR in p46_funnel.go). Returns (0, false)
// when refPrice has breached all opposing structure in the 12-bar window.
func unbreachedSwingLow(completed []market.KlineBar, refPrice float64) (float64, bool) {
	if len(completed) < 5 || refPrice <= 0 {
		return 0, false
	}
	for i := len(completed) - 3; i >= 2; i-- {
		lo := completed[i].Low
		if lo > 0 && lo < refPrice &&
			lo < completed[i-1].Low && lo < completed[i-2].Low &&
			lo <= completed[i+1].Low && lo <= completed[i+2].Low {
			return lo, true
		}
	}
	start := 0
	if len(completed) > 12 {
		start = len(completed) - 12
	}
	minLo := 0.0
	for _, b := range completed[start:] {
		if b.Low > 0 && (minLo == 0 || b.Low < minLo) {
			minLo = b.Low
		}
	}
	if minLo > 0 && minLo < refPrice {
		return minLo, true
	}
	return 0, false
}

// unbreachedSwingHigh mirrors unbreachedSwingLow for shorts, finding the most
// recent un-breached 5-bar fractal pivot high strictly above refPrice across
// completed bars, falling back to the highest high of the last 12 completed
// bars when strictly above refPrice. Returns (0, false) when none exists.
func unbreachedSwingHigh(completed []market.KlineBar, refPrice float64) (float64, bool) {
	if len(completed) < 5 || refPrice <= 0 {
		return 0, false
	}
	for i := len(completed) - 3; i >= 2; i-- {
		hi := completed[i].High
		if hi > refPrice &&
			hi > completed[i-1].High && hi > completed[i-2].High &&
			hi >= completed[i+1].High && hi >= completed[i+2].High {
			return hi, true
		}
	}
	start := 0
	if len(completed) > 12 {
		start = len(completed) - 12
	}
	maxHi := 0.0
	for _, b := range completed[start:] {
		if b.High > maxHi {
			maxHi = b.High
		}
	}
	if maxHi > refPrice {
		return maxHi, true
	}
	return 0, false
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
// under each candidate in the user prompt. When symmetricShortGates
// is true (default false), 4h_short_aligned and 1h_short_aligned are
// also rendered alongside 4h_aligned and 1h_aligned.
func formatComputedChecks(c *primaryChecks, symmetricShortGates ...bool) string {
	if c == nil || !c.OK {
		return ""
	}
	swingLowStr := "invalid"
	if c.SwingLow > 0 {
		swingLowStr = formatCompactPrice(c.SwingLow)
	}
	swingHighStr := "invalid"
	if c.SwingHigh > 0 {
		swingHighStr = formatCompactPrice(c.SwingHigh)
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Computed checks (%s, code-calculated — cite these, do not recompute): dist_to_ema20 = %+.2f ATR | swing_low = %s | swing_high = %s | last_completed_bar volume ratio = %.2f (vs %d-bar mean) | atr14 = %s",
		c.Timeframe, c.DistATR, swingLowStr, swingHighStr, c.VolRatio, c.VolBars, formatCompactPrice(c.ATR14)))
	if c.HTFOK {
		yn := func(b bool) string {
			if b {
				return "yes"
			}
			return "no"
		}
		sb.WriteString(fmt.Sprintf(" | 4h_aligned = %s | 1h_aligned = %s", yn(c.Aligned4h), yn(c.Aligned1h)))
		if len(symmetricShortGates) > 0 && symmetricShortGates[0] {
			sb.WriteString(fmt.Sprintf(" | 4h_short_aligned = %s | 1h_short_aligned = %s", yn(c.ShortAligned4h), yn(c.ShortAligned1h)))
		}
		sb.WriteString(fmt.Sprintf(" | 1h dist_to_ema20 = %+.2f ATR | 1h RSI14 = %.1f", c.Dist1hATR, c.RSI1h))
	}
	if c.RoomKnown {
		if c.RoomUnbounded {
			sb.WriteString(" | room_atr = unbounded")
		} else {
			sb.WriteString(fmt.Sprintf(" | room_atr = %.2f", c.RoomATR))
		}
	}
	sb.WriteString("\n")
	return sb.String()
}
