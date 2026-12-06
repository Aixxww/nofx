package backtest

import (
	"fmt"
	"math"
	"time"

	"nofx/logger"
	"nofx/market"
)

// stepGridOnce advances a grid-strategy backtest by one decision bar.
// It mirrors stepOnce's persistence flow (equity point, trade events,
// progress, checkpoint, metadata, metrics) but the bar is consumed by
// the mechanical grid simulator instead of an LLM decision cycle, so
// no decision record is produced.
func (r *Runner) stepGridOnce() error {
	state := r.snapshotState()
	if state.BarIndex >= r.feed.DecisionBarCount() {
		return errBacktestCompleted
	}

	ts := r.feed.DecisionTimestamp(state.BarIndex)
	bar, _ := r.feed.decisionBarSnapshot(r.gridSymbol, ts)
	if bar == nil {
		return fmt.Errorf("grid: no bar for %s at %d", r.gridSymbol, ts)
	}

	if !r.gridSim.Initialized() {
		atr := atrOfBars(r.feed.primaryBarsUpTo(r.gridSymbol, ts-1, 64))
		if err := r.gridSim.Initialize(bar.Open, atr); err != nil {
			return fmt.Errorf("grid init: %w", err)
		}
		upper, lower, spacing := r.gridSim.Bounds()
		logger.Infof("📊 Grid backtest %s initialized: %s bounds %.4f-%.4f spacing %.4f (ATR %.4f)",
			r.cfg.RunID, r.gridSymbol, lower, upper, spacing, atr)
	}

	events := r.gridSim.ProcessBar(*bar, ts)

	equity, unrealized, marginUsed := r.gridSim.EquityAt(bar.Close)
	r.updateGridState(ts, equity, unrealized, marginUsed)

	snapshot := r.snapshotState()
	drawdownPct := 0.0
	if snapshot.MaxEquity > 0 {
		drawdownPct = ((snapshot.MaxEquity - snapshot.Equity) / snapshot.MaxEquity) * 100
	}
	equityPoint := EquityPoint{
		Timestamp:   ts,
		Equity:      snapshot.Equity,
		Available:   snapshot.Cash,
		PnL:         snapshot.Equity - r.cfg.InitialBalance,
		PnLPct:      ((snapshot.Equity - r.cfg.InitialBalance) / r.cfg.InitialBalance) * 100,
		DrawdownPct: drawdownPct,
		Cycle:       snapshot.DecisionCycle,
	}
	if err := appendEquityPoint(r.cfg.RunID, equityPoint); err != nil {
		return err
	}
	for _, evt := range events {
		if err := appendTradeEvent(r.cfg.RunID, evt); err != nil {
			return err
		}
	}
	if err := saveProgress(r.cfg.RunID, &snapshot, &r.cfg); err != nil {
		return err
	}
	if err := r.maybeCheckpoint(); err != nil {
		return err
	}
	r.persistMetadata()
	r.persistMetrics(false)
	r.setLastError(nil)

	if snapshot.Liquidated {
		return errLiquidated
	}
	if r.gridSim.Ended() {
		// A max-drawdown emergency exit ends the run: the final bar
		// above is fully recorded. (A daily-loss pause does NOT end
		// the run — the sim idles until the next UTC day, mirroring
		// the live engine's pause/resume.)
		return errBacktestCompleted
	}
	return nil
}

// updateGridState mirrors the simulator's books into the runner state
// (same bookkeeping as updateState for AI runs, with positions
// aggregated per side from the grid's open lots).
func (r *Runner) updateGridState(ts int64, equity, unrealized, marginUsed float64) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()

	if r.state.MaxEquity == 0 || equity > r.state.MaxEquity {
		r.state.MaxEquity = equity
	}
	if r.state.MinEquity == 0 || equity < r.state.MinEquity {
		r.state.MinEquity = equity
	}
	if r.state.MaxEquity > 0 {
		drawdown := ((r.state.MaxEquity - equity) / r.state.MaxEquity) * 100
		if drawdown > r.state.MaxDrawdownPct {
			r.state.MaxDrawdownPct = drawdown
		}
	}

	positions := make(map[string]PositionSnapshot)
	for _, side := range []string{"long", "short"} {
		qty, avgEntry, margin := r.gridSim.Aggregate(side)
		if qty <= epsilon {
			continue
		}
		key := fmt.Sprintf("%s:%s", r.gridSymbol, side)
		positions[key] = PositionSnapshot{
			Symbol:     r.gridSymbol,
			Side:       side,
			Quantity:   qty,
			AvgPrice:   avgEntry,
			Leverage:   r.gridCfg.Leverage,
			MarginUsed: margin,
		}
	}

	r.state.BarTimestamp = ts
	r.state.BarIndex++
	r.state.Cash = r.gridSim.Cash()
	r.state.Equity = equity
	r.state.UnrealizedPnL = unrealized
	r.state.RealizedPnL = r.gridSim.RealizedNet()
	r.state.Positions = positions
	if note := r.gridSim.HaltNote(); note != "" {
		// Surface the halt reason through the run summary note (the
		// run itself completes normally unless equity is exhausted).
		r.state.LiquidationNote = note
	} else if r.state.LiquidationNote != "" && !r.state.Liquidated {
		// P32/#74: a lifted halt must clear the note — it used to
		// stick for the rest of the run (and mask the real
		// liquidation reason if equity later ran out).
		r.state.LiquidationNote = ""
	}
	if equity <= 0 {
		r.state.Liquidated = true
		if r.state.LiquidationNote == "" {
			r.state.LiquidationNote = "grid equity exhausted"
		}
	}
	r.state.LastUpdate = time.Now().UTC()
}

// atrOfBars computes a simple ATR (mean true range) over the given
// ascending bars; needs at least 2 bars, returns 0 otherwise. With 15
// bars it reproduces ATR14.
func atrOfBars(bars []market.Kline) float64 {
	if len(bars) < 2 {
		return 0
	}
	sum := 0.0
	n := 0
	for i := 1; i < len(bars); i++ {
		prevClose := bars[i-1].Close
		tr := math.Max(bars[i].High-bars[i].Low,
			math.Max(math.Abs(bars[i].High-prevClose), math.Abs(bars[i].Low-prevClose)))
		sum += tr
		n++
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}
