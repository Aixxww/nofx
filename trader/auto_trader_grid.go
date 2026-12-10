package trader

import (
	"encoding/json"
	"fmt"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Grid Trading State Management
// ============================================================================

// GridState holds the runtime state for grid trading
type GridState struct {
	mu sync.RWMutex

	// Configuration
	Config *store.GridStrategyConfig

	// Grid levels
	Levels []kernel.GridLevelInfo

	// Calculated bounds
	UpperPrice  float64
	LowerPrice  float64
	GridSpacing float64

	// State flags
	IsPaused      bool
	IsInitialized bool

	// BreakerCancelDone records that the resting-order cancellation for
	// the current daily-loss latch has already been attempted, so it
	// runs once per latch (P32/#11) and re-arms when the latch clears.
	BreakerCancelDone bool
	// BreakerEquityUnknown marks a cycle whose breaker equity reading
	// failed; the grid gate fails closed for that cycle (P32/#43).
	BreakerEquityUnknown bool

	// Performance tracking
	TotalProfit    float64
	TotalTrades    int
	WinningTrades  int
	MaxDrawdown    float64
	PeakEquity     float64
	DailyPnL       float64
	LastDailyReset time.Time

	// Order tracking
	OrderBook map[string]int // OrderID -> LevelIndex

	// Box state
	ShortBoxUpper float64
	ShortBoxLower float64
	MidBoxUpper   float64
	MidBoxLower   float64
	LongBoxUpper  float64
	LongBoxLower  float64

	// Breakout state
	BreakoutLevel        string
	BreakoutDirection    string
	BreakoutConfirmCount int

	// Position reduction (0 = normal, 50 = reduced after false breakout)
	PositionReductionPct float64

	// Current regime level
	CurrentRegimeLevel string

	// Grid direction adjustment
	CurrentDirection     market.GridDirection
	DirectionChangedAt   time.Time
	DirectionChangeCount int
}

// NewGridState creates a new grid state
func NewGridState(config *store.GridStrategyConfig) *GridState {
	return &GridState{
		Config:           config,
		Levels:           make([]kernel.GridLevelInfo, 0),
		OrderBook:        make(map[string]int),
		CurrentDirection: market.GridDirectionNeutral,
	}
}

// ============================================================================
// Grid risk-state persistence (P32/#12)
// ============================================================================
//
// InitializeGrid used to replace the whole GridState on every trader
// start/reload, zeroing IsPaused, PeakEquity, MaxDrawdown and DailyPnL:
// after an emergency-exit or daily-loss pause, a restart resumed the
// grid unpaused with drawdown re-based at the already-reduced equity.
// The risk slice of the state is now persisted in system_config (the
// same KV the daily-loss breaker uses) and restored on init, so a
// restart continues the accounting instead of resetting it.

// gridRiskSnapshot is the persisted slice of GridState.
type gridRiskSnapshot struct {
	IsPaused       bool      `json:"is_paused"`
	PeakEquity     float64   `json:"peak_equity"`
	MaxDrawdown    float64   `json:"max_drawdown"`
	DailyPnL       float64   `json:"daily_pnl"`
	LastDailyReset time.Time `json:"last_daily_reset"`
	TotalProfit    float64   `json:"total_profit"`
	TotalTrades    int       `json:"total_trades"`
	WinningTrades  int       `json:"winning_trades"`
}

func (at *AutoTrader) gridRiskStateKey() string {
	return fmt.Sprintf("grid_risk_state:%s", at.id)
}

// persistGridRiskState saves the grid's risk accounting. Failures are
// logged, never swallowed silently: a stale snapshot is exactly what a
// restart would restore.
func (at *AutoTrader) persistGridRiskState() {
	if at.store == nil || at.gridState == nil {
		return
	}
	at.gridState.mu.RLock()
	snap := gridRiskSnapshot{
		IsPaused:       at.gridState.IsPaused,
		PeakEquity:     at.gridState.PeakEquity,
		MaxDrawdown:    at.gridState.MaxDrawdown,
		DailyPnL:       at.gridState.DailyPnL,
		LastDailyReset: at.gridState.LastDailyReset,
		TotalProfit:    at.gridState.TotalProfit,
		TotalTrades:    at.gridState.TotalTrades,
		WinningTrades:  at.gridState.WinningTrades,
	}
	at.gridState.mu.RUnlock()
	raw, err := json.Marshal(snap)
	if err != nil {
		logger.Errorf("[Grid] Failed to serialize grid risk state for trader %s: %v", at.id, err)
		return
	}
	if err := at.store.SetSystemConfig(at.gridRiskStateKey(), string(raw)); err != nil {
		logger.Errorf("[Grid] FAILED TO PERSIST grid risk state for trader %s: %v — a restart would restore an older snapshot", at.id, err)
	}
}

// restoreGridRiskState folds a persisted snapshot into the fresh
// GridState during InitializeGrid.
func (at *AutoTrader) restoreGridRiskState() {
	if at.store == nil || at.gridState == nil {
		return
	}
	raw, err := at.store.GetSystemConfig(at.gridRiskStateKey())
	if err != nil {
		logger.Errorf("[Grid] Failed to read persisted grid risk state for trader %s: %v (starting fresh)", at.id, err)
		return
	}
	if raw == "" {
		return
	}
	var snap gridRiskSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		logger.Errorf("[Grid] Persisted grid risk state for trader %s is unparseable: %v (starting fresh)", at.id, err)
		return
	}
	at.gridState.mu.Lock()
	at.gridState.IsPaused = snap.IsPaused
	at.gridState.PeakEquity = snap.PeakEquity
	at.gridState.MaxDrawdown = snap.MaxDrawdown
	at.gridState.DailyPnL = snap.DailyPnL
	at.gridState.LastDailyReset = snap.LastDailyReset
	at.gridState.TotalProfit = snap.TotalProfit
	at.gridState.TotalTrades = snap.TotalTrades
	at.gridState.WinningTrades = snap.WinningTrades
	at.gridState.mu.Unlock()
	logger.Infof("[Grid] Restored persisted grid risk state: paused=%v, peak equity %.2f, max drawdown %.2f%%, daily PnL %.2f",
		snap.IsPaused, snap.PeakEquity, snap.MaxDrawdown, snap.DailyPnL)
}

// ============================================================================
// Breakout Detection (price vs grid boundary)
// ============================================================================

// BreakoutType represents the type of price breakout
type BreakoutType string

const (
	BreakoutNone  BreakoutType = "none"
	BreakoutUpper BreakoutType = "upper"
	BreakoutLower BreakoutType = "lower"
)

// checkBreakout detects if price has broken out of grid range
// Returns breakout type and percentage beyond boundary
func (at *AutoTrader) checkBreakout() (BreakoutType, float64) {
	gridConfig := at.config.StrategyConfig.GridConfig

	currentPrice, err := at.trader.GetMarketPrice(gridConfig.Symbol)
	if err != nil {
		return BreakoutNone, 0
	}

	at.gridState.mu.RLock()
	upper := at.gridState.UpperPrice
	lower := at.gridState.LowerPrice
	at.gridState.mu.RUnlock()

	if upper <= 0 || lower <= 0 {
		return BreakoutNone, 0
	}

	// Check upper breakout
	if currentPrice > upper {
		breakoutPct := (currentPrice - upper) / upper * 100
		return BreakoutUpper, breakoutPct
	}

	// Check lower breakout
	if currentPrice < lower {
		breakoutPct := (lower - currentPrice) / lower * 100
		return BreakoutLower, breakoutPct
	}

	return BreakoutNone, 0
}

// checkMaxDrawdown checks if current drawdown exceeds maximum allowed
// Returns: (exceeded bool, currentDrawdown float64)
func (at *AutoTrader) checkMaxDrawdown() (bool, float64) {
	gridConfig := at.config.StrategyConfig.GridConfig
	if gridConfig.MaxDrawdownPct <= 0 {
		return false, 0
	}

	// Get current equity
	balance, err := at.trader.GetBalance()
	if err != nil {
		return false, 0
	}

	currentEquity := 0.0
	if equity, ok := balance["total_equity"].(float64); ok {
		currentEquity = equity
	} else if total, ok := balance["totalWalletBalance"].(float64); ok {
		if unrealized, ok := balance["totalUnrealizedProfit"].(float64); ok {
			currentEquity = total + unrealized
		}
	}

	if currentEquity <= 0 {
		return false, 0
	}

	// Update peak equity
	at.gridState.mu.Lock()
	if currentEquity > at.gridState.PeakEquity {
		at.gridState.PeakEquity = currentEquity
	}
	peakEquity := at.gridState.PeakEquity
	at.gridState.mu.Unlock()

	if peakEquity <= 0 {
		return false, 0
	}

	// Calculate current drawdown
	drawdown := (peakEquity - currentEquity) / peakEquity * 100

	// Update max drawdown tracking
	at.gridState.mu.Lock()
	if drawdown > at.gridState.MaxDrawdown {
		at.gridState.MaxDrawdown = drawdown
	}
	at.gridState.mu.Unlock()

	return drawdown >= gridConfig.MaxDrawdownPct, drawdown
}

// gridCurrentEquity reads the account's total equity (including
// unrealized P&L) the same way checkMaxDrawdown does, for the
// trader-level daily-loss breaker. ok=false means "no valid reading".
func (at *AutoTrader) gridCurrentEquity() (float64, bool) {
	balance, err := at.trader.GetBalance()
	if err != nil {
		return 0, false
	}
	if equity, ok := balance["total_equity"].(float64); ok && equity > 0 {
		return equity, true
	}
	total, ok := balance["totalWalletBalance"].(float64)
	if !ok {
		return 0, false
	}
	unrealized, _ := balance["totalUnrealizedProfit"].(float64)
	if equity := total + unrealized; equity > 0 {
		return equity, true
	}
	return 0, false
}

// checkDailyLossLimit checks if daily loss exceeds limit
// Returns: (exceeded bool, dailyLossPct float64)
func (at *AutoTrader) checkDailyLossLimit() (bool, float64) {
	gridConfig := at.config.StrategyConfig.GridConfig
	if gridConfig.DailyLossLimitPct <= 0 {
		return false, 0
	}

	at.gridState.mu.Lock()
	// Reset daily PnL if new day
	now := time.Now()
	if now.YearDay() != at.gridState.LastDailyReset.YearDay() ||
		now.Year() != at.gridState.LastDailyReset.Year() {
		at.gridState.DailyPnL = 0
		at.gridState.LastDailyReset = now
	}
	dailyPnL := at.gridState.DailyPnL
	at.gridState.mu.Unlock()

	// Calculate daily loss as percentage of total investment
	dailyLossPct := 0.0
	if gridConfig.TotalInvestment > 0 && dailyPnL < 0 {
		dailyLossPct = (-dailyPnL) / gridConfig.TotalInvestment * 100
	}

	return dailyLossPct >= gridConfig.DailyLossLimitPct, dailyLossPct
}

// updateDailyPnL updates the daily PnL tracking
func (at *AutoTrader) updateDailyPnL(realizedPnL float64) {
	at.gridState.mu.Lock()
	at.gridState.DailyPnL += realizedPnL
	at.gridState.TotalProfit += realizedPnL
	at.gridState.mu.Unlock()
	// Fills mutate the risk accounting outside the cycle's deferred
	// persist; save now so a crash before cycle end cannot lose them.
	at.persistGridRiskState()
}

// emergencyExit closes all positions and cancels all orders.
//
// P32/#45: failures are propagated honestly. The old implementation
// discarded every CloseLong/CloseShort result, skipped closing
// entirely when GetPositions errored, matched symbols raw, inferred
// direction from the amount's sign, and always returned nil — a
// max-drawdown trip could report success while the position stayed
// open. Now: symbol matching is normalized, direction comes from the
// position's own side field (amount sign only as fallback), and any
// failure is aggregated into the returned error.
func (at *AutoTrader) emergencyExit(reason string) error {
	gridConfig := at.config.StrategyConfig.GridConfig

	logger.Errorf("[Grid] EMERGENCY EXIT: %s", reason)

	var errs []string

	// Cancel all orders
	if err := at.cancelAllGridOrders(); err != nil {
		logger.Errorf("[Grid] Failed to cancel orders in emergency: %v", err)
		errs = append(errs, fmt.Sprintf("cancel orders: %v", err))
	}

	// Close all positions on the grid symbol
	positions, err := at.trader.GetPositions()
	if err != nil {
		logger.Errorf("[Grid] Failed to read positions in emergency exit: %v", err)
		errs = append(errs, fmt.Sprintf("read positions: %v", err))
	} else {
		want := market.Normalize(gridConfig.Symbol)
		for _, pos := range positions {
			sym, _ := pos["symbol"].(string)
			if market.Normalize(sym) != want {
				continue
			}
			size, _ := pos["positionAmt"].(float64)
			if size == 0 {
				continue
			}
			side, _ := pos["side"].(string)
			isLong := strings.EqualFold(side, "long") || (side == "" && size > 0)
			qty := size
			if qty < 0 {
				qty = -qty
			}
			var cerr error
			if isLong {
				_, cerr = at.trader.CloseLong(gridConfig.Symbol, qty)
			} else {
				_, cerr = at.trader.CloseShort(gridConfig.Symbol, qty)
			}
			if cerr != nil {
				logger.Errorf("[Grid] Emergency close of %s %s (qty %v) failed: %v", sym, side, qty, cerr)
				errs = append(errs, fmt.Sprintf("close %s: %v", sym, cerr))
			}
		}
	}

	// Pause grid (persisted, P32/#12)
	at.gridState.mu.Lock()
	at.gridState.IsPaused = true
	at.gridState.mu.Unlock()
	at.persistGridRiskState()

	if len(errs) > 0 {
		return fmt.Errorf("emergency exit incomplete: %s", strings.Join(errs, "; "))
	}
	return nil
}

// handleBreakout handles price breakout from grid range
func (at *AutoTrader) handleBreakout(breakoutType BreakoutType, breakoutPct float64) error {
	logger.Warnf("[Grid] BREAKOUT DETECTED: %s, %.2f%% beyond boundary", breakoutType, breakoutPct)

	// If breakout exceeds 2%, pause grid and cancel orders
	if breakoutPct >= 2.0 {
		logger.Warnf("[Grid] Significant breakout (%.2f%%), pausing grid and canceling orders", breakoutPct)

		// Cancel all pending orders to prevent further losses
		if err := at.cancelAllGridOrders(); err != nil {
			logger.Errorf("[Grid] Failed to cancel orders on breakout: %v", err)
		}

		// Pause grid trading
		at.gridState.mu.Lock()
		at.gridState.IsPaused = true
		at.gridState.mu.Unlock()

		return fmt.Errorf("grid paused due to %s breakout (%.2f%%)", breakoutType, breakoutPct)
	}

	// If breakout is minor (< 2%), consider adjusting grid
	if breakoutPct >= 1.0 {
		logger.Infof("[Grid] Minor breakout (%.2f%%), considering grid adjustment", breakoutPct)
		// Let AI decide whether to adjust
	}

	return nil
}

// ============================================================================
// AutoTrader Grid Lifecycle
// ============================================================================

// InitializeGrid initializes the grid state and calculates levels
func (at *AutoTrader) InitializeGrid() error {
	if at.config.StrategyConfig == nil || at.config.StrategyConfig.GridConfig == nil {
		return fmt.Errorf("grid configuration not found")
	}

	gridConfig := at.config.StrategyConfig.GridConfig
	at.gridState = NewGridState(gridConfig)
	// P32/#12: restore the persisted risk accounting (pause, peak
	// equity, drawdown, daily PnL) — a re-init must not reset it.
	at.restoreGridRiskState()

	// Get current market price
	price, err := at.trader.GetMarketPrice(gridConfig.Symbol)
	if err != nil {
		return fmt.Errorf("failed to get market price: %w", err)
	}

	// Calculate grid bounds
	if gridConfig.UseATRBounds {
		// Get ATR for bound calculation
		mktData, err := market.GetWithTimeframesForExchange(gridConfig.Symbol, []string{"4h"}, "4h", 20, at.exchange)
		if err != nil {
			logger.Warnf("Failed to get market data for ATR: %v, using default bounds", err)
			at.calculateDefaultBounds(price, gridConfig)
		} else {
			at.calculateATRBounds(price, mktData, gridConfig)
		}
	} else {
		// Use manual bounds
		at.gridState.UpperPrice = gridConfig.UpperPrice
		at.gridState.LowerPrice = gridConfig.LowerPrice
	}

	// Calculate grid spacing
	at.gridState.GridSpacing = (at.gridState.UpperPrice - at.gridState.LowerPrice) / float64(gridConfig.GridCount-1)

	// Initialize grid levels
	at.initializeGridLevels(price, gridConfig)

	at.gridState.IsInitialized = true

	// Keep grid orders aligned with the trader's configured cross/isolated mode.
	if err := at.trader.SetMarginMode(gridConfig.Symbol, at.config.IsCrossMargin); err != nil {
		logger.Warnf("[Grid] Failed to set margin mode for %s: %v", gridConfig.Symbol, err)
	} else {
		marginMode := "cross"
		if !at.config.IsCrossMargin {
			marginMode = "isolated"
		}
		logger.Infof("[Grid] Margin mode set to %s for %s", marginMode, gridConfig.Symbol)
	}

	// CRITICAL: Set leverage on exchange before trading
	if err := at.trader.SetLeverage(gridConfig.Symbol, gridConfig.Leverage); err != nil {
		logger.Warnf("[Grid] Failed to set leverage %dx on exchange: %v", gridConfig.Leverage, err)
		// Not fatal - continue with default leverage
	} else {
		logger.Infof("[Grid] Leverage set to %dx for %s", gridConfig.Leverage, gridConfig.Symbol)
	}

	logger.Infof("[Grid] Initialized: %d levels, $%.2f - $%.2f, spacing $%.2f",
		gridConfig.GridCount, at.gridState.LowerPrice, at.gridState.UpperPrice, at.gridState.GridSpacing)

	return nil
}

// RunGridCycle executes one grid trading cycle
func (at *AutoTrader) RunGridCycle() error {
	// Check if trader is stopped (early exit to prevent trades after Stop() is called)
	at.isRunningMutex.RLock()
	running := at.isRunning
	at.isRunningMutex.RUnlock()
	if !running {
		logger.Infof("[Grid] Trader is stopped, aborting grid cycle")
		return nil
	}

	if at.gridState == nil || !at.gridState.IsInitialized {
		if err := at.InitializeGrid(); err != nil {
			return fmt.Errorf("failed to initialize grid: %w", err)
		}
	}

	// P32/#12: whatever this cycle changed in the risk accounting
	// (peak/drawdown, daily PnL, pause) is persisted on the way out.
	defer at.persistGridRiskState()

	// CRITICAL: Check for breakout before executing any trades
	breakoutType, breakoutPct := at.checkBreakout()
	if breakoutType != BreakoutNone {
		if err := at.handleBreakout(breakoutType, breakoutPct); err != nil {
			return err // Grid paused due to breakout
		}
	}

	// CRITICAL: Check max drawdown
	exceeded, drawdown := at.checkMaxDrawdown()
	if exceeded {
		return at.emergencyExit(fmt.Sprintf("max drawdown exceeded: %.2f%%", drawdown))
	}

	// CRITICAL: Check daily loss limit
	dailyExceeded, dailyLossPct := at.checkDailyLossLimit()
	if dailyExceeded {
		logger.Errorf("[Grid] Daily loss limit exceeded: %.2f%%", dailyLossPct)
		at.gridState.mu.Lock()
		at.gridState.IsPaused = true
		at.gridState.mu.Unlock()
		return fmt.Errorf("daily loss limit exceeded: %.2f%%", dailyLossPct)
	}

	// Trader-level daily-loss circuit breaker (P26, M1b): the grid cycle
	// replaces the AI cycle for grid traders, so the breaker is folded
	// HERE with the grid's own equity reading — MaxDailyLoss has ONE
	// account-level semantic across both engines. A trip does not pause
	// or exit the grid; it only stops NEW open orders at the decision
	// gate in executeGridDecision (closes and cancels still execute).
	if at.dailyLossBreaker != nil {
		equity, equityOK := at.gridCurrentEquity()
		at.gridState.mu.Lock()
		at.gridState.BreakerEquityUnknown = !equityOK
		at.gridState.mu.Unlock()
		if equityOK {
			st := at.dailyLossBreaker.Evaluate(equity)
			if st.Tripped {
				if st.JustTripped {
					logger.Warnf("[Grid] Daily-loss circuit breaker TRIPPED (loss %.2f%% of day-start equity %.2f, limit %.2f%%): grid opens blocked until next UTC day",
						st.LossPct, st.DayStartEquity, st.LimitPct)
				}
				// P32/#11: a trip also cancels the grid's resting
				// limit orders — the gate alone only stops NEW
				// decisions, while pre-trip limits would keep
				// filling into the loss. Once per latch.
				at.cancelGridOrdersOnBreakerLatch()
			} else {
				// Latch clear: re-arm the once-per-latch cancellation.
				at.gridState.mu.Lock()
				at.gridState.BreakerCancelDone = false
				at.gridState.mu.Unlock()
			}
		} else {
			// P32/#43: fail closed. With no equity reading a NEW
			// trip cannot be detected this cycle, so gridOpenBlocked
			// blocks opens until a reading succeeds (mirroring the
			// breaker's own fail-closed state handling). A latch
			// from an earlier reading keeps blocking via Status().
			logger.Warnf("[Grid] Daily-loss breaker: equity reading unavailable this cycle; grid opens blocked until a reading succeeds (fail-closed)")
			if at.dailyLossBreaker.Status().Tripped {
				at.cancelGridOrdersOnBreakerLatch()
			}
		}
	}

	// Check multi-period box breakout
	if err := at.checkBoxBreakout(); err != nil {
		logger.Infof("Box breakout check error: %v", err)
	}

	// Check for false breakout recovery
	if err := at.checkFalseBreakoutRecovery(); err != nil {
		logger.Infof("False breakout recovery check error: %v", err)
	}

	// Check if grid is paused
	at.gridState.mu.RLock()
	isPaused := at.gridState.IsPaused
	at.gridState.mu.RUnlock()
	if isPaused {
		logger.Infof("[Grid] Grid is paused, skipping cycle")
		return nil
	}

	gridConfig := at.config.StrategyConfig.GridConfig
	lang := at.config.StrategyConfig.Language
	if lang == "" {
		lang = "en"
	}

	// Build grid context
	gridCtx, err := at.buildGridContext()
	if err != nil {
		return fmt.Errorf("failed to build grid context: %w", err)
	}

	// Get AI decisions
	decision, err := kernel.GetGridDecisions(gridCtx, at.mcpClient, gridConfig, lang)
	if err != nil {
		return fmt.Errorf("failed to get grid decisions: %w", err)
	}

	// Check if trader is stopped before executing any decisions (prevent trades after Stop())
	at.isRunningMutex.RLock()
	running = at.isRunning
	at.isRunningMutex.RUnlock()
	if !running {
		logger.Infof("[Grid] Trader stopped before decision execution, aborting grid cycle")
		return nil
	}

	// Execute decisions, capturing the per-decision outcome so the
	// decision record can report what actually happened (P32/#46).
	execErrs := make([]error, len(decision.Decisions))
	for i := range decision.Decisions {
		d := &decision.Decisions[i]
		// Check if trader is still running before each decision
		at.isRunningMutex.RLock()
		running := at.isRunning
		at.isRunningMutex.RUnlock()
		if !running {
			logger.Infof("[Grid] Trader stopped, skipping remaining %d decisions", len(decision.Decisions)-i)
			for j := i; j < len(decision.Decisions); j++ {
				execErrs[j] = fmt.Errorf("not executed: trader stopped")
			}
			break
		}

		if err := at.executeGridDecision(d); err != nil {
			logger.Warnf("[Grid] Failed to execute decision %s: %v", d.Action, err)
			execErrs[i] = err
		}
	}

	// Sync state with exchange
	at.syncGridState()

	// Save decision record
	at.saveGridDecisionRecord(decision, execErrs)

	return nil
}

// buildGridContext builds the context for AI grid decisions
func (at *AutoTrader) buildGridContext() (*kernel.GridContext, error) {
	gridConfig := at.config.StrategyConfig.GridConfig

	// Get market data
	mktData, err := market.GetWithTimeframesForExchange(gridConfig.Symbol, []string{"5m", "4h"}, "5m", 50, at.exchange)
	if err != nil {
		return nil, fmt.Errorf("failed to get market data: %w", err)
	}

	// Build base context from market data
	ctx := kernel.BuildGridContextFromMarketData(mktData, gridConfig)

	// Add grid state
	at.gridState.mu.RLock()
	ctx.Levels = at.gridState.Levels
	ctx.UpperPrice = at.gridState.UpperPrice
	ctx.LowerPrice = at.gridState.LowerPrice
	ctx.GridSpacing = at.gridState.GridSpacing
	ctx.IsPaused = at.gridState.IsPaused
	ctx.TotalProfit = at.gridState.TotalProfit
	ctx.TotalTrades = at.gridState.TotalTrades
	ctx.WinningTrades = at.gridState.WinningTrades
	ctx.MaxDrawdown = at.gridState.MaxDrawdown
	ctx.DailyPnL = at.gridState.DailyPnL

	// Count active orders and filled levels
	for _, level := range at.gridState.Levels {
		if level.State == "pending" {
			ctx.ActiveOrderCount++
		} else if level.State == "filled" {
			ctx.FilledLevelCount++
		}
	}
	at.gridState.mu.RUnlock()

	// Get account info
	balance, err := at.trader.GetBalance()
	if err == nil {
		if equity, ok := balance["total_equity"].(float64); ok {
			ctx.TotalEquity = equity
		}
		if available, ok := balance["availableBalance"].(float64); ok {
			ctx.AvailableBalance = available
		}
		if unrealized, ok := balance["totalUnrealizedProfit"].(float64); ok {
			ctx.UnrealizedPnL = unrealized
		}
	}

	// Get current position
	positions, err := at.trader.GetPositions()
	if err == nil {
		for _, pos := range positions {
			if sym, ok := pos["symbol"].(string); ok && sym == gridConfig.Symbol {
				if size, ok := pos["positionAmt"].(float64); ok {
					ctx.CurrentPosition = size
				}
			}
		}
	}

	return ctx, nil
}

// gridOpenBlocked reports whether the trader-level daily-loss breaker
// currently forbids this grid action (P26, M1b). Only decisions that
// place NEW orders are forbidden; cancels, pauses and position closes
// are risk-reducing and always execute.
func (at *AutoTrader) gridOpenBlocked(action string) bool {
	if action != "place_buy_limit" && action != "place_sell_limit" {
		return false
	}
	if at.dailyLossBreaker == nil {
		return false
	}
	// P32/#43: fail closed while the current cycle has no trustworthy
	// equity reading — a new trip cannot be detected, so opens wait
	// for a successful reading.
	if at.gridState != nil {
		at.gridState.mu.RLock()
		unknown := at.gridState.BreakerEquityUnknown
		at.gridState.mu.RUnlock()
		if unknown {
			return true
		}
	}
	return at.dailyLossBreaker.Status().Tripped
}

// cancelGridOrdersOnBreakerLatch cancels the grid's resting limit
// orders after a daily-loss trip (P32/#11). Tracked orders are
// cancelled individually (best-effort: a failure is logged and the
// sweep continues), then a bulk cancel sweeps anything untracked —
// e.g. orders placed before a restart. Runs once per latch; the flag
// re-arms when the breaker clears.
func (at *AutoTrader) cancelGridOrdersOnBreakerLatch() {
	if at.gridState == nil {
		return
	}
	at.gridState.mu.Lock()
	if at.gridState.BreakerCancelDone {
		at.gridState.mu.Unlock()
		return
	}
	at.gridState.BreakerCancelDone = true
	orderIDs := make([]string, 0, len(at.gridState.OrderBook))
	for oid := range at.gridState.OrderBook {
		orderIDs = append(orderIDs, oid)
	}
	at.gridState.mu.Unlock()

	gridConfig := at.config.StrategyConfig.GridConfig
	gridTrader, ok := at.trader.(GridTrader)
	if !ok {
		gridTrader = NewGridTraderAdapter(at.trader)
	}
	for _, oid := range orderIDs {
		if err := gridTrader.CancelOrder(gridConfig.Symbol, oid); err != nil {
			logger.Errorf("[Grid] Breaker trip: failed to cancel resting order %s: %v (continuing best-effort)", oid, err)
		}
	}
	if err := at.cancelAllGridOrders(); err != nil {
		logger.Errorf("[Grid] Breaker trip: bulk cancel sweep failed: %v", err)
	}
	logger.Warnf("[Grid] Breaker tripped: cancelled %d tracked resting grid orders (+ bulk sweep)", len(orderIDs))
}

// executeGridDecision executes a single grid decision
func (at *AutoTrader) executeGridDecision(d *kernel.Decision) error {
	// Trader-level daily-loss breaker gate (P26, M1b).
	if at.gridOpenBlocked(d.Action) {
		return fmt.Errorf("daily-loss circuit breaker tripped: grid open order %s blocked until next UTC day", d.Action)
	}
	switch d.Action {
	case "place_buy_limit":
		return at.placeGridLimitOrder(d, "BUY")
	case "place_sell_limit":
		return at.placeGridLimitOrder(d, "SELL")
	case "cancel_order":
		return at.cancelGridOrder(d)
	case "cancel_all_orders":
		return at.cancelAllGridOrders()
	case "pause_grid":
		return at.pauseGrid(d.Reasoning)
	case "resume_grid":
		return at.resumeGrid()
	case "adjust_grid":
		return at.adjustGrid(d)
	case "hold":
		logger.Infof("[Grid] Holding current state: %s", d.Reasoning)
		return nil
	// Support standard actions for closing positions
	case "close_long":
		_, err := at.trader.CloseLong(d.Symbol, d.Quantity)
		return err
	case "close_short":
		_, err := at.trader.CloseShort(d.Symbol, d.Quantity)
		return err
	default:
		logger.Warnf("[Grid] Unknown action: %s", d.Action)
		return nil
	}
}

// IsGridStrategy returns true if current strategy is grid trading
func (at *AutoTrader) IsGridStrategy() bool {
	at.configMu.RLock()
	cfg := at.config.StrategyConfig
	at.configMu.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.StrategyType == "grid_trading" && cfg.GridConfig != nil
}

// saveGridDecisionRecord saves the grid decision to database.
// execErrs carries the per-decision execution outcome (nil = success),
// aligned by index with decision.Decisions (P32/#46: Success used to
// be hard-coded true for every action — including breaker-blocked and
// errored orders — making the audit trail claim blocked opens had
// executed).
func (at *AutoTrader) saveGridDecisionRecord(decision *kernel.FullDecision, execErrs []error) {
	if at.store == nil {
		return
	}

	at.cycleNumber++

	record := &store.DecisionRecord{
		TraderID:            at.id,
		CycleNumber:         at.cycleNumber,
		Timestamp:           time.Now().UTC(),
		SystemPrompt:        decision.SystemPrompt,
		InputPrompt:         decision.UserPrompt,
		CoTTrace:            decision.CoTTrace,
		RawResponse:         decision.RawResponse,
		AIRequestDurationMs: decision.AIRequestDurationMs,
		InputTokens:         decision.InputTokens,
		OutputTokens:        decision.OutputTokens,
		TotalTokens:         decision.TotalTokens,
		Success:             true,
	}

	if len(decision.Decisions) > 0 {
		decisionJSON, _ := json.MarshalIndent(decision.Decisions, "", "  ")
		record.DecisionJSON = string(decisionJSON)

		// Convert kernel.Decision to store.DecisionAction for frontend display
		for i, d := range decision.Decisions {
			actionRecord := store.DecisionAction{
				Action:     d.Action,
				Symbol:     d.Symbol,
				Quantity:   d.Quantity,
				Leverage:   d.Leverage,
				Price:      d.Price,
				StopLoss:   d.StopLoss,
				TakeProfit: d.TakeProfit,
				Confidence: d.Confidence,
				Reasoning:  d.Reasoning,
				Timestamp:  time.Now().UTC(),
				Success:    true,
			}
			if i < len(execErrs) && execErrs[i] != nil {
				actionRecord.Success = false
				actionRecord.Error = execErrs[i].Error()
			}
			record.Decisions = append(record.Decisions, actionRecord)
		}
	}

	// Same rollup the AI path uses: any failed/blocked trade action
	// marks the cycle unsuccessful with a summary error.
	summarizeDecisionExecution(record)

	record.ExecutionLog = append(record.ExecutionLog, fmt.Sprintf("Grid cycle completed with %d decisions", len(decision.Decisions)))

	if err := at.store.Decision().LogDecision(record); err != nil {
		logger.Warnf("[Grid] Failed to save decision record: %v", err)
	}
}

// GridRiskInfo contains risk information for frontend display
type GridRiskInfo struct {
	CurrentLeverage     int     `json:"current_leverage"`
	EffectiveLeverage   float64 `json:"effective_leverage"`
	RecommendedLeverage int     `json:"recommended_leverage"`

	CurrentPosition float64 `json:"current_position"`
	MaxPosition     float64 `json:"max_position"`
	PositionPercent float64 `json:"position_percent"`

	LiquidationPrice    float64 `json:"liquidation_price"`
	LiquidationDistance float64 `json:"liquidation_distance"`

	RegimeLevel string `json:"regime_level"`

	ShortBoxUpper float64 `json:"short_box_upper"`
	ShortBoxLower float64 `json:"short_box_lower"`
	MidBoxUpper   float64 `json:"mid_box_upper"`
	MidBoxLower   float64 `json:"mid_box_lower"`
	LongBoxUpper  float64 `json:"long_box_upper"`
	LongBoxLower  float64 `json:"long_box_lower"`
	CurrentPrice  float64 `json:"current_price"`

	BreakoutLevel     string `json:"breakout_level"`
	BreakoutDirection string `json:"breakout_direction"`

	// Grid direction
	CurrentGridDirection  string `json:"current_grid_direction"`
	DirectionChangeCount  int    `json:"direction_change_count"`
	EnableDirectionAdjust bool   `json:"enable_direction_adjust"`
}
