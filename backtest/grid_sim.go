package backtest

import (
	"fmt"
	"math"
	"time"

	"nofx/market"
	"nofx/store"
)

// ============================================================================
// Grid backtest simulator (P27)
// ============================================================================
//
// The live grid engine is AI-driven: an LLM places/cancels limit orders
// per cycle against GridStrategyConfig. A backtest cannot replay that
// faithfully, so — as specified for this phase — the grid backtest is a
// MECHANICAL simulator of the grid structure the config defines:
//
//   - Levels, spacing, distribution weights and per-level quantities are
//     computed with the exact formulas the live engine uses
//     (trader/auto_trader_grid_levels.go): spacing = (upper-lower) /
//     (count-1); weights uniform / gaussian / pyramid; a level's order
//     value = AllocatedUSD * Leverage, quantity = value / level price.
//   - Bounds precedence mirrors InitializeGrid: explicit Upper/Lower
//     when ATR bounds are off; ATR bounds (ATR14 of the warm-up bars
//     before the window, * ATRMultiplier, centered on the first bar's
//     open) when UseATRBounds is on; the live default percentage bounds
//     (+/-3% * GridCount/10) when neither is available.
//   - Every level starts armed: levels at or below the first bar's open
//     carry a BUY order (long entry), levels above carry a SELL order
//     (short entry) — the live neutral assignment. The regime /
//     direction-adjust machinery (boxes, breakouts, bias ratios) only
//     feeds the live AI's context; it is NOT simulated, and with
//     EnableDirectionAdjust on, the live neutral case reduces to this
//     same price-based assignment.
//   - When an entry fills, the level holds a lot and a paired exit
//     order rests exactly one spacing away (sell above a long lot, buy
//     below a short lot; one virtual step beyond the boundary level
//     when the lot sits on the top/bottom level). When the exit fills,
//     the round trip closes and the level re-arms its entry order.
//
// Intrabar fill ordering (deterministic, documented): a bar is walked
// as the path open -> first extreme -> second extreme -> close, where
// the first extreme is the LOW on an up bar (close >= open) and the
// HIGH on a down bar. Resting orders fill in the order the path crosses
// their price (segment by segment, nearest first; exits before entries
// on an exact tie). A fill's newly placed paired order can itself fill
// later in the same bar if the remaining path crosses it.
//
// Risk halts (the config's price/equity-based controls):
//   - StopLossPct: per-lot, evaluated at bar close against the close
//     price (the live engine checks at cycle time with the latest
//     price). A stopped lot closes at the close (with slippage, it is
//     a market close) and its level NEVER re-arms — live marks the
//     level "stopped" the same way.
//   - MaxDrawdownPct: peak-to-current equity drawdown at bar close;
//     on breach the sim performs the live engine's emergency exit —
//     every lot closes at the close (with slippage) and the run ends.
//   - DailyLossLimitPct: the day's net realized P/L (UTC day of the
//     bar timestamps) as a percentage of TotalInvestment; on breach
//     the grid PAUSES for the rest of that UTC day — mirroring the
//     live engine, whose daily-loss trip pauses the grid (cycles then
//     skip; no fills, no stop-loss checks, positions simply ride) —
//     and resumes on the next UTC day. It never force-closes.
//   - The trader-level daily-loss circuit breaker (P26) is a live-path
//     construct bound to AutoTrader + exchange balances and is NOT
//     applied here; the grid config's own DailyLossLimitPct above is
//     the grid's daily-loss control and IS simulated.
//
// Fees: cfg FeeBps on every fill's notional, the same rate convention
// as the AI backtest. Slippage: limit fills execute AT their level
// price (no slippage); market closes (stop-loss / emergency exit)
// apply SlippageBps exactly like BacktestAccount.Close does.
//
// Accounting identity (asserted in tests):
//
//	Equity(mark) = InitialBalance + RealizedGross(closed) - TotalFees
//	               + Unrealized(open lots, mark)
//
// where Equity = cash + sum(open lot margins) + sum(unrealized).

type gridLot struct {
	Qty     float64
	Entry   float64
	Margin  float64
	OpenFee float64
}

type gridLevelSim struct {
	Index        int
	Price        float64
	Side         string // resting entry side when armed: "buy" | "sell"
	AllocatedUSD float64
	OrderQty     float64
	State        string // "armed" | "holding" | "stopped"
	Lot          *gridLot
}

// GridSimSnapshot is the checkpointable state of a GridSim.
type GridSimSnapshot struct {
	Upper          float64             `json:"upper"`
	Lower          float64             `json:"lower"`
	Spacing        float64             `json:"spacing"`
	Cash           float64             `json:"cash"`
	RealizedGross  float64             `json:"realized_gross"`
	RealizedNet    float64             `json:"realized_net"`
	TotalFees      float64             `json:"total_fees"`
	PeakEquity     float64             `json:"peak_equity"`
	DayKey         string              `json:"day_key"`
	DayRealizedNet float64             `json:"day_realized_net"`
	Ended          bool                `json:"ended"`
	EndNote        string              `json:"end_note,omitempty"`
	Paused         bool                `json:"paused"`
	PauseNote      string              `json:"pause_note,omitempty"`
	PauseDay       string              `json:"pause_day,omitempty"`
	Levels         []GridLevelSnapshot `json:"levels"`
}

// GridLevelSnapshot is one level's dynamic state (prices/allocations
// are re-derived from the config + snapshot bounds on restore; Side is
// stored explicitly because it depends on the run's first bar open and
// cannot be re-derived later).
type GridLevelSnapshot struct {
	Index     int     `json:"index"`
	Side      string  `json:"side"`
	State     string  `json:"state"`
	LotQty    float64 `json:"lot_qty,omitempty"`
	LotEntry  float64 `json:"lot_entry,omitempty"`
	LotMargin float64 `json:"lot_margin,omitempty"`
	LotFee    float64 `json:"lot_open_fee,omitempty"`
}

// GridSim is the mechanical grid simulator. Not safe for concurrent
// use; the Runner drives it from its single loop goroutine.
type GridSim struct {
	cfg      *store.GridStrategyConfig
	symbol   string
	feeRate  float64
	slipRate float64

	initial float64
	cash    float64

	initialized bool
	upper       float64
	lower       float64
	spacing     float64
	levels      []*gridLevelSim

	realizedGross  float64
	realizedNet    float64 // closed lots: gross - open fee - close fee
	totalFees      float64
	peakEquity     float64
	dayKey         string
	dayRealizedNet float64
	ended          bool
	endNote        string
	paused         bool
	pauseNote      string
	pauseDay       string
}

func NewGridSim(cfg *store.GridStrategyConfig, initialBalance, feeBps, slippageBps float64) *GridSim {
	return &GridSim{
		cfg:      cfg,
		symbol:   cfg.Symbol,
		feeRate:  feeBps / 10000.0,
		slipRate: slippageBps / 10000.0,
		initial:  initialBalance,
		cash:     initialBalance,
	}
}

func (s *GridSim) Initialized() bool { return s.initialized }

// Ended reports a run-ending halt (max-drawdown emergency exit).
// A daily-loss pause is NOT an ending: see Paused.
func (s *GridSim) Ended() bool  { return s.ended }
func (s *GridSim) Paused() bool { return s.paused }

// HaltNote surfaces the end reason, or the current pause reason.
func (s *GridSim) HaltNote() string {
	if s.ended {
		return s.endNote
	}
	return s.pauseNote
}
func (s *GridSim) Cash() float64 { return s.cash }

// RealizedNet is the net realized P/L of closed lots (gross minus both
// sides' fees), matching BacktestAccount's realized convention.
func (s *GridSim) RealizedNet() float64 { return s.realizedNet }

// Initialize computes bounds and levels from the first bar's open and
// the pre-window ATR (0 when unavailable). Mirrors the live engine's
// InitializeGrid + initializeGridLevels.
func (s *GridSim) Initialize(firstOpen, atr float64) error {
	cfg := s.cfg
	if cfg.GridCount < 2 {
		return fmt.Errorf("grid_count must be >= 2, got %d", cfg.GridCount)
	}
	if firstOpen <= 0 {
		return fmt.Errorf("invalid first price %.4f", firstOpen)
	}

	switch {
	case !cfg.UseATRBounds && cfg.UpperPrice > 0 && cfg.LowerPrice > 0 && cfg.UpperPrice > cfg.LowerPrice:
		s.upper, s.lower = cfg.UpperPrice, cfg.LowerPrice
	case cfg.UseATRBounds && atr > 0:
		mult := cfg.ATRMultiplier
		if mult <= 0 {
			mult = 2.0
		}
		half := atr * mult
		s.upper, s.lower = firstOpen+half, firstOpen-half
	default:
		m := 0.03 * float64(cfg.GridCount) / 10
		s.upper = firstOpen * (1 + m)
		s.lower = firstOpen * (1 - m)
	}
	if s.lower <= 0 {
		s.lower = firstOpen * 0.01 // degenerate ATR blow-out guard
	}
	s.spacing = (s.upper - s.lower) / float64(cfg.GridCount-1)

	// Distribution weights — same formulas as the live engine.
	weights := gridWeights(cfg)
	totalWeight := 0.0
	for _, w := range weights {
		totalWeight += w
	}

	leverage := cfg.Leverage
	if leverage <= 0 {
		leverage = 1
	}
	s.levels = make([]*gridLevelSim, cfg.GridCount)
	for i := 0; i < cfg.GridCount; i++ {
		price := s.lower + float64(i)*s.spacing
		allocated := cfg.TotalInvestment * weights[i] / totalWeight
		side := "buy"
		if price > firstOpen {
			side = "sell"
		}
		s.levels[i] = &gridLevelSim{
			Index:        i,
			Price:        price,
			Side:         side,
			AllocatedUSD: allocated,
			OrderQty:     allocated * float64(leverage) / price,
			State:        "armed",
		}
	}
	s.peakEquity = s.initial
	s.initialized = true
	return nil
}

// Bounds returns the computed grid bounds and spacing.
func (s *GridSim) Bounds() (upper, lower, spacing float64) {
	return s.upper, s.lower, s.spacing
}

// EquityAt values the book at a mark price:
// cash + open margins + open lots' unrealized P/L.
func (s *GridSim) EquityAt(mark float64) (equity, unrealized, marginUsed float64) {
	for _, lv := range s.levels {
		if lv.Lot == nil {
			continue
		}
		marginUsed += lv.Lot.Margin
		if lv.Side == "buy" {
			unrealized += (mark - lv.Lot.Entry) * lv.Lot.Qty
		} else {
			unrealized += (lv.Lot.Entry - mark) * lv.Lot.Qty
		}
	}
	return s.cash + marginUsed + unrealized, unrealized, marginUsed
}

// Aggregate returns the combined quantity, weighted average entry and
// margin of open lots on one side ("long" = buy-side lots).
func (s *GridSim) Aggregate(side string) (qty, avgEntry, margin float64) {
	want := "buy"
	if side == "short" {
		want = "sell"
	}
	var notional float64
	for _, lv := range s.levels {
		if lv.Lot == nil || lv.Side != want {
			continue
		}
		qty += lv.Lot.Qty
		notional += lv.Lot.Entry * lv.Lot.Qty
		margin += lv.Lot.Margin
	}
	if qty > 0 {
		avgEntry = notional / qty
	}
	return qty, avgEntry, margin
}

// ProcessBar advances the simulation by one bar and returns the trade
// events the bar produced (fills, stop-loss closes, emergency closes).
func (s *GridSim) ProcessBar(bar market.Kline, ts int64) []TradeEvent {
	if !s.initialized || s.ended {
		return nil
	}

	// UTC day rollover for the daily-loss tracker. A daily-loss pause
	// lifts on the new day — the live engine pauses the grid for the
	// remainder of the day and resumes on the next day's cycles.
	day := time.UnixMilli(ts).UTC().Format("2006-01-02")
	if day != s.dayKey {
		s.dayKey = day
		s.dayRealizedNet = 0
		if s.paused {
			s.paused = false
			s.pauseNote = ""
			s.pauseDay = ""
		}
	}
	if s.paused {
		return nil
	}

	events := s.processFills(bar, ts)
	events = append(events, s.checkStopLosses(bar, ts)...)

	// Equity-based halts at bar close.
	equity, _, _ := s.EquityAt(bar.Close)
	if equity > s.peakEquity {
		s.peakEquity = equity
	}
	if s.cfg.MaxDrawdownPct > 0 && s.peakEquity > 0 {
		dd := (s.peakEquity - equity) / s.peakEquity * 100
		if dd >= s.cfg.MaxDrawdownPct {
			events = append(events, s.emergencyExit(bar, ts, fmt.Sprintf(
				"max drawdown %.2f%% >= limit %.2f%% (peak %.2f, equity %.2f)",
				dd, s.cfg.MaxDrawdownPct, s.peakEquity, equity))...)
			return events
		}
	}
	if s.cfg.DailyLossLimitPct > 0 && s.cfg.TotalInvestment > 0 && s.dayRealizedNet < 0 {
		lossPct := (-s.dayRealizedNet) / s.cfg.TotalInvestment * 100
		if lossPct >= s.cfg.DailyLossLimitPct {
			s.paused = true
			s.pauseDay = day
			s.pauseNote = fmt.Sprintf("grid daily loss limit hit: day loss %.2f%% of investment >= %.2f%% (mirrors live pause; resumes next UTC day)", lossPct, s.cfg.DailyLossLimitPct)
		}
	}
	return events
}

// restingOrder is one live limit order during a bar walk.
type restingOrder struct {
	level *gridLevelSim
	exit  bool // paired exit order of a holding lot (vs. an entry order)
	price float64
}

// candidates lists the orders currently resting.
func (s *GridSim) candidates() []restingOrder {
	out := make([]restingOrder, 0, len(s.levels))
	for _, lv := range s.levels {
		switch lv.State {
		case "armed":
			out = append(out, restingOrder{level: lv, price: lv.Price})
		case "holding":
			if lv.Side == "buy" {
				out = append(out, restingOrder{level: lv, exit: true, price: lv.Price + s.spacing})
			} else {
				out = append(out, restingOrder{level: lv, exit: true, price: lv.Price - s.spacing})
			}
		}
	}
	return out
}

// processFills walks the bar's price path and executes resting orders
// in path order. See the file header for the ordering convention.
func (s *GridSim) processFills(bar market.Kline, ts int64) []TradeEvent {
	points := []float64{bar.Open}
	if bar.Close >= bar.Open {
		points = append(points, bar.Low, bar.High)
	} else {
		points = append(points, bar.High, bar.Low)
	}
	points = append(points, bar.Close)

	events := []TradeEvent{}
	seg := 0
	cursor := bar.Open
	skip := make(map[*gridLevelSim]bool) // entry orders that failed on cash this bar
	maxIter := 8*len(s.levels) + 32

	for iter := 0; iter < maxIter; iter++ {
		var best *restingOrder
		var bestSeg int
		var bestDist float64
		for _, cand := range s.candidates() {
			if !cand.exit && skip[cand.level] {
				continue
			}
			j, dist, ok := earliestCrossing(points, seg, cursor, cand.price)
			if !ok {
				continue
			}
			if best == nil || j < bestSeg || (j == bestSeg && (dist < bestDist || (dist == bestDist && cand.exit && !best.exit))) {
				c := cand
				best, bestSeg, bestDist = &c, j, dist
			}
		}
		if best == nil {
			break
		}
		seg = bestSeg
		cursor = best.price
		evt, filled := s.executeOrder(*best, ts)
		if !filled {
			skip[best.level] = true
			continue
		}
		events = append(events, evt)
	}
	return events
}

// earliestCrossing finds where the remaining path (starting at segment
// seg, price cursor) first reaches price p. Returns the segment index
// and the distance travelled inside that segment.
func earliestCrossing(points []float64, seg int, cursor, p float64) (int, float64, bool) {
	for j := seg; j < len(points)-1; j++ {
		from := points[j]
		if j == seg {
			from = cursor
		}
		to := points[j+1]
		lo, hi := math.Min(from, to), math.Max(from, to)
		if p >= lo && p <= hi {
			return j, math.Abs(p - from), true
		}
	}
	return 0, 0, false
}

// executeOrder applies one fill. Returns filled=false when an entry
// cannot be funded (insufficient free cash for margin + fee).
func (s *GridSim) executeOrder(o restingOrder, ts int64) (TradeEvent, bool) {
	lv := o.level
	if o.exit {
		return s.closeLot(lv, o.price, ts, CloseReasonGridLevelFill, false), true
	}

	// Entry fill at exactly the level price (limit order, no slippage).
	notional := lv.OrderQty * lv.Price
	fee := notional * s.feeRate
	if lv.AllocatedUSD+fee > s.cash+1e-9 {
		return TradeEvent{}, false
	}
	s.cash -= lv.AllocatedUSD + fee
	s.totalFees += fee
	lv.Lot = &gridLot{Qty: lv.OrderQty, Entry: lv.Price, Margin: lv.AllocatedUSD, OpenFee: fee}
	lv.State = "holding"

	action, side := "grid_buy", "long"
	if lv.Side == "sell" {
		action, side = "grid_sell", "short"
	}
	return TradeEvent{
		Timestamp:     ts,
		Symbol:        s.symbol,
		Action:        action,
		Side:          side,
		Quantity:      lv.OrderQty,
		Price:         lv.Price,
		Fee:           fee,
		OrderValue:    notional,
		Leverage:      s.cfg.Leverage,
		PositionAfter: s.aggregateQty(side),
		Note:          fmt.Sprintf("grid level %d %s filled @ %.4f", lv.Index, lv.Side, lv.Price),
	}, true
}

// closeLot settles one level's lot at the given price. With slip=true
// the price is treated as a market price and slippage is applied (the
// caller passes the raw close; the effective fill is adjusted here).
func (s *GridSim) closeLot(lv *gridLevelSim, price float64, ts int64, reason string, slip bool) TradeEvent {
	lot := lv.Lot
	if lot == nil {
		// P32/#73: a level can claim "holding" with no lot (zero-size
		// fills, or a hand-built snapshot restored verbatim). Settle
		// as a zero lot instead of dereferencing nil.
		lot = &gridLot{}
	}
	fill := price
	if slip {
		if lv.Side == "buy" { // closing a long: sell into the market
			fill = price * (1 - s.slipRate)
		} else {
			fill = price * (1 + s.slipRate)
		}
	}
	var gross float64
	if lv.Side == "buy" {
		gross = (fill - lot.Entry) * lot.Qty
	} else {
		gross = (lot.Entry - fill) * lot.Qty
	}
	closeFee := fill * lot.Qty * s.feeRate
	s.cash += lot.Margin + gross - closeFee
	s.totalFees += closeFee
	s.realizedGross += gross
	net := gross - lot.OpenFee - closeFee
	s.realizedNet += net
	s.dayRealizedNet += net

	action, side := "close_long", "long"
	if lv.Side == "sell" {
		action, side = "close_short", "short"
	}
	note := fmt.Sprintf("grid level %d %s closed @ %.4f (%s)", lv.Index, lv.Side, fill, reason)
	evt := TradeEvent{
		Timestamp:   ts,
		Symbol:      s.symbol,
		Action:      action,
		Side:        side,
		Quantity:    lot.Qty,
		Price:       fill,
		Fee:         lot.OpenFee + closeFee,
		OrderValue:  fill * lot.Qty,
		RealizedPnL: net,
		Leverage:    s.cfg.Leverage,
		CloseReason: reason,
		Note:        note,
	}
	lv.Lot = nil
	if reason == CloseReasonGridStopLoss {
		lv.State = "stopped"
	} else {
		lv.State = "armed"
	}
	evt.PositionAfter = s.aggregateQty(side)
	return evt
}

// checkStopLosses closes lots whose loss at the bar close reaches the
// config's per-position stop-loss percentage (live semantics).
func (s *GridSim) checkStopLosses(bar market.Kline, ts int64) []TradeEvent {
	if s.cfg.StopLossPct <= 0 {
		return nil
	}
	events := []TradeEvent{}
	for _, lv := range s.levels {
		if lv.State != "holding" || lv.Lot == nil || lv.Lot.Entry <= 0 {
			continue
		}
		var lossPct float64
		if lv.Side == "buy" {
			lossPct = (lv.Lot.Entry - bar.Close) / lv.Lot.Entry * 100
		} else {
			lossPct = (bar.Close - lv.Lot.Entry) / lv.Lot.Entry * 100
		}
		if lossPct >= s.cfg.StopLossPct {
			events = append(events, s.closeLot(lv, bar.Close, ts, CloseReasonGridStopLoss, true))
		}
	}
	return events
}

// emergencyExit closes every open lot at the bar close (market, with
// slippage) and halts the sim — the live engine's MaxDrawdown response.
func (s *GridSim) emergencyExit(bar market.Kline, ts int64, note string) []TradeEvent {
	events := []TradeEvent{}
	for _, lv := range s.levels {
		if lv.State == "holding" && lv.Lot != nil {
			events = append(events, s.closeLot(lv, bar.Close, ts, CloseReasonGridEmergency, true))
		}
	}
	s.ended = true
	s.endNote = "grid emergency exit: " + note
	return events
}

func (s *GridSim) aggregateQty(side string) float64 {
	qty, _, _ := s.Aggregate(side)
	return qty
}

// gridWeights returns the per-level distribution weights — the same
// formulas as the live engine's initializeGridLevels.
func gridWeights(cfg *store.GridStrategyConfig) []float64 {
	weights := make([]float64, cfg.GridCount)
	for i := 0; i < cfg.GridCount; i++ {
		switch cfg.Distribution {
		case "gaussian":
			center := float64(cfg.GridCount-1) / 2
			sigma := float64(cfg.GridCount) / 4
			weights[i] = math.Exp(-math.Pow(float64(i)-center, 2) / (2 * sigma * sigma))
		case "pyramid":
			weights[i] = float64(cfg.GridCount - i)
		default: // uniform
			weights[i] = 1.0
		}
	}
	return weights
}

// Snapshot captures the full sim state for checkpoints.
func (s *GridSim) Snapshot() *GridSimSnapshot {
	snap := &GridSimSnapshot{
		Upper:          s.upper,
		Lower:          s.lower,
		Spacing:        s.spacing,
		Cash:           s.cash,
		RealizedGross:  s.realizedGross,
		RealizedNet:    s.realizedNet,
		TotalFees:      s.totalFees,
		PeakEquity:     s.peakEquity,
		DayKey:         s.dayKey,
		DayRealizedNet: s.dayRealizedNet,
		Ended:          s.ended,
		EndNote:        s.endNote,
		Paused:         s.paused,
		PauseNote:      s.pauseNote,
		PauseDay:       s.pauseDay,
	}
	for _, lv := range s.levels {
		ls := GridLevelSnapshot{Index: lv.Index, Side: lv.Side, State: lv.State}
		if lv.Lot != nil {
			ls.LotQty = lv.Lot.Qty
			ls.LotEntry = lv.Lot.Entry
			ls.LotMargin = lv.Lot.Margin
			ls.LotFee = lv.Lot.OpenFee
		}
		snap.Levels = append(snap.Levels, ls)
	}
	return snap
}

// Restore rebuilds the sim from a snapshot. Static level data
// (prices, allocations, quantities) is re-derived deterministically
// from the config and the snapshot's bounds; dynamic state (side,
// level state, open lots, ledger) comes from the snapshot itself.
func (s *GridSim) Restore(snap *GridSimSnapshot) error {
	if snap == nil {
		return fmt.Errorf("nil grid snapshot")
	}
	cfg := s.cfg
	if cfg.GridCount < 2 || len(snap.Levels) != cfg.GridCount {
		return fmt.Errorf("grid snapshot does not match config (levels %d vs count %d)", len(snap.Levels), cfg.GridCount)
	}
	s.upper, s.lower, s.spacing = snap.Upper, snap.Lower, snap.Spacing

	weights := gridWeights(cfg)
	totalWeight := 0.0
	for _, w := range weights {
		totalWeight += w
	}
	leverage := cfg.Leverage
	if leverage <= 0 {
		leverage = 1
	}
	s.levels = make([]*gridLevelSim, cfg.GridCount)
	for i := 0; i < cfg.GridCount; i++ {
		price := s.lower + float64(i)*s.spacing
		allocated := cfg.TotalInvestment * weights[i] / totalWeight
		ls := snap.Levels[i]
		lv := &gridLevelSim{
			Index:        i,
			Price:        price,
			Side:         ls.Side,
			AllocatedUSD: allocated,
			OrderQty:     allocated * float64(leverage) / price,
			State:        ls.State,
		}
		if ls.LotQty > 0 {
			lv.Lot = &gridLot{Qty: ls.LotQty, Entry: ls.LotEntry, Margin: ls.LotMargin, OpenFee: ls.LotFee}
		} else if lv.State == "holding" {
			// P32/#73: "holding" without a lot is an inconsistent
			// snapshot (zero-size fills produce zero-quantity lots);
			// the level holds nothing, so restore it as armed.
			lv.State = "armed"
		}
		s.levels[i] = lv
	}
	s.cash = snap.Cash
	s.realizedGross = snap.RealizedGross
	s.realizedNet = snap.RealizedNet
	s.totalFees = snap.TotalFees
	s.peakEquity = snap.PeakEquity
	s.dayKey = snap.DayKey
	s.dayRealizedNet = snap.DayRealizedNet
	s.ended = snap.Ended
	s.endNote = snap.EndNote
	s.paused = snap.Paused
	s.pauseNote = snap.PauseNote
	s.pauseDay = snap.PauseDay
	s.initialized = true
	return nil
}
