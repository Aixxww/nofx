package trader

import (
	"fmt"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/mcp"
	_ "nofx/mcp/provider"
	"nofx/notify"
	"nofx/planning"
	"nofx/planning/live"
	"nofx/store"
	"nofx/trader/binance"
	"nofx/trader/hyperliquid"
	"nofx/trader/okx"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func (at *AutoTrader) logTag() string {
	if at == nil {
		return "[trader_id=unknown]"
	}
	if at.name != "" {
		return fmt.Sprintf("[trader_id=%s trader_name=%s]", at.id, at.name)
	}
	return fmt.Sprintf("[trader_id=%s]", at.id)
}

func (at *AutoTrader) logInfof(format string, args ...interface{}) {
	values := append([]interface{}{at.logTag()}, args...)
	logger.Infof("%s "+format, values...)
}

func (at *AutoTrader) logWarnf(format string, args ...interface{}) {
	values := append([]interface{}{at.logTag()}, args...)
	logger.Warnf("%s "+format, values...)
}

// extractInitialBalance prefers an exchange's explicit mark-to-market equity.
// Wallet-balance fields remain as compatibility fallbacks for integrations
// that do not expose total equity separately.
func extractInitialBalance(account map[string]interface{}) float64 {
	balanceKeys := []string{
		"totalEquity",
		"total_equity",
		"totalWalletBalance",
		"wallet_balance",
		"totalEq",
		"balance",
	}
	for _, key := range balanceKeys {
		if balance, ok := account[key].(float64); ok && balance > 0 {
			return balance
		}
	}
	return 0
}

func (at *AutoTrader) logErrorf(format string, args ...interface{}) {
	values := append([]interface{}{at.logTag()}, args...)
	logger.Errorf("%s "+format, values...)
}

// AutoTraderConfig auto trading configuration (simplified version - AI makes all decisions)
type AutoTraderConfig struct {
	// Trader identification
	ID         string // Trader unique identifier (for log directory, etc.)
	Name       string // Trader display name
	StrategyID string // Associated strategy ID used to refresh live strategy config
	AIModel    string // AI model: "qwen" or "deepseek"

	// Trading platform selection
	Exchange   string // Exchange type: "binance", "okx" or "hyperliquid"
	ExchangeID string // Exchange account UUID (for multi-account support)

	// Binance API configuration
	BinanceAPIKey    string
	BinanceSecretKey string
	// BinanceTestnet routes the futures client to the USD-M testnet.
	BinanceTestnet bool

	// OKX API configuration
	OKXAPIKey     string
	OKXSecretKey  string
	OKXPassphrase string
	// OKXTestnet enables OKX demo trading (x-simulated-trading: 1).
	OKXTestnet bool

	// Hyperliquid configuration
	HyperliquidPrivateKey  string
	HyperliquidWalletAddr  string
	HyperliquidTestnet     bool
	HyperliquidUnifiedAcct bool // Unified Account mode: Spot USDC as Perp collateral

	// AI configuration
	UseQwen     bool
	DeepSeekKey string
	QwenKey     string

	// Custom AI API configuration
	CustomAPIURL    string
	CustomAPIKey    string
	CustomModelName string

	// Scan configuration
	ScanInterval time.Duration // Scan interval (recommended 15 minutes)

	// Account configuration
	InitialBalance float64 // Initial balance (for P&L calculation, must be set manually)

	// Risk control: MaxDailyLoss is a hard, code-enforced limit.
	// When > 0, the daily-loss circuit breaker (daily_loss_breaker.go)
	// blocks new opens once the day's equity loss versus the UTC day-start
	// equity reaches this percentage. When 0, the strategy's
	// RiskControl.DailyLossLimitPct is used instead (any mode, hot-reloaded;
	// see effectiveDailyLossLimit). Both 0 = disabled (breaker nil).
	// (The dead hint fields MaxDrawdown / StopTradingTime were removed in
	// P1-T9: nothing ever read or enforced them.)
	MaxDailyLoss float64

	// Position mode
	IsCrossMargin bool // true=cross margin mode, false=isolated margin mode

	// Competition visibility
	ShowInCompetition bool // Whether to show in competition page

	// Strategy configuration (use complete strategy config)
	StrategyConfig    *store.StrategyConfig // Strategy configuration (includes coin sources, indicators, risk control, prompts, etc.)
	StrategyConfigRaw string                // Raw strategy config JSON from DB, used to detect live edits
}

// AutoTrader automatic trader
type AutoTrader struct {
	id                    string // Trader unique identifier
	name                  string // Trader display name
	aiModel               string // AI model name
	exchange              string // Trading platform type (binance/okx/hyperliquid)
	exchangeID            string // Exchange account UUID
	showInCompetition     bool   // Whether to show in competition page
	config                AutoTraderConfig
	trader                Trader // Use Trader interface (supports multiple platforms)
	mcpClient             mcp.AIClient
	store                 *store.Store           // Data storage (decision records, etc.)
	strategyEngine        *kernel.StrategyEngine // Strategy engine (uses strategy configuration)
	cycleNumber           int                    // Current cycle number
	initialBalance        float64
	customPrompt          string // Custom trading strategy prompt
	overrideBasePrompt    bool   // Whether to override base prompt
	isRunning             bool
	isStopping            bool
	isRunningMutex        sync.RWMutex       // Mutex to protect isRunning/isStopping flags
	startTime             time.Time          // System start time
	callCount             atomic.Int64       // AI call count (atomic: written by cycle loop, read by HTTP GetStatus)
	firstSeenMu           sync.RWMutex       // Guards positionFirstSeenTime across cycle loop, execution, and 1m monitor
	positionFirstSeenTime map[string]int64   // Position first seen time (symbol_side -> timestamp in milliseconds)
	stopMonitorCh         chan struct{}      // Used to stop monitoring goroutine
	monitorWg             sync.WaitGroup     // Used to wait for monitoring goroutine to finish
	peakPnLCache          map[string]float64 // Peak profit cache (symbol -> peak P&L percentage)
	peakPnLCacheMutex     sync.RWMutex       // Cache read-write lock
	// P42.3: first-miss timestamps for linked lifecycles whose live
	// position has vanished; a linked lifecycle is reconciled
	// externally only after it stays missing past a grace period, so
	// one glitched positions response cannot fake a close. In-memory
	// on purpose: a restart only delays reconciliation.
	lifecycleMissingSince map[int64]time.Time
	lifecycleMissingMutex sync.Mutex
	// P44: dedup keys for shadow-mode protector logs (one line per
	// distinct would-be action per position, not one per tick).
	protectorShadowSeen map[string]bool
	// P44 audit fixes (F-11): shadow mode simulates the protector
	// state machine in memory (keyed by symbol|side) instead of
	// writing lifecycle rows; entries are pruned each monitor tick
	// for positions that have left the book.
	protectorShadowState map[string]*protectorShadowSim
	// P45/P1-2: dedup keys for shadow-mode stagnation-guard logs.
	stagnationShadowSeen map[string]bool
	// P44 audit fix (F-03): lifecycle IDs whose partial close has
	// already filled in this process — a DB persistence failure must
	// never re-fire a partial close on the next tick.
	protectorPartialDone map[int64]bool
	// P44 audit fix (F-05): serializes exchange-mutating execution
	// between the 5-minute decision cycle and the 1-minute monitor
	// (protector + drawdown closes). Held only around order
	// execution, never around AI calls.
	orderMu sync.Mutex
	// P44 audit fix (F-05): guards StrategyConfig swaps performed by
	// reloadStrategyConfigIfChanged against concurrent readers
	// (protectorConfig runs on the monitor goroutine).
	configMu sync.RWMutex
	lastBalanceSyncTime   time.Time          // Last balance sync time
	userID                string             // User ID
	gridState             *GridState   // Grid trading state (only used when StrategyType == "grid_trading")
	consecutiveAIFailures int          // Consecutive AI call failures
	runtimeHealthMu       sync.RWMutex // Guards safe mode + trading authorization state (loop writes, API reads)
	tradingBlocked        bool
	tradingError          string
	tradingCheckedAt      time.Time
	safeMode              bool   // Safe mode: no new positions, protect existing ones
	safeModeReason        string // Why safe mode was activated

	// Daily-loss circuit breaker (nil when no limit is configured, in which
	// case it has zero effect on the trading loop).
	dailyLossBreaker *DailyLossBreaker

	// P47 runtime hooks & in-flight Post-Only maker intent tracking (unused when
	// P47 flags are default OFF).
	inFlightP47MakerMu      sync.Mutex
	inFlightP47MakerSeq     uint64
	inFlightP47MakerIntents map[int64]bool
	inFlightP47MakerSymbols map[string]inFlightP47MakerSlot
	p47NowFunc              func() time.Time
	p47SleepFunc            func(time.Duration) bool
	p47PollInterval         time.Duration
	// executeDecisionFunc is a unit-test seam for executeSortedDecisions
	// (P2-T2); nil in production => executeDecisionWithRecord.
	executeDecisionFunc func(*kernel.Decision, *store.DecisionAction) error
	// getFullDecisionFunc is a unit-test seam for runCycle AI decision
	// invocation (DL-1); nil in production => kernel.GetFullDecisionWithStrategy.
	getFullDecisionFunc func(*kernel.Context, mcp.AIClient, *kernel.StrategyEngine, string) (*kernel.FullDecision, error)
	// postExecDelay overrides the 1s pause after a successful sequential
	// execution (tests only; 0 => 1s).
	postExecDelay time.Duration

	// Synchronous in-memory side-aware full-close timestamps ("SYMBOL|side" -> UTC close time)
	// eliminating the 30s OrderSync blind window for discretionary 4h re-entry cooldowns.
	lastClosedAtMu sync.RWMutex
	lastClosedAt   map[string]time.Time

	// Deduplicates [CRITICAL][NAKED-ADOPTED-POSITION] monitor alerts per live
	// adopted/unplanned position slot so logs/Telegram are not spammed every 1m.
	nakedAdoptedAlertMu   sync.Mutex
	nakedAdoptedAlertSeen map[string]bool
}

// NewAutoTrader creates an automatic trader
// st parameter is used to store decision records to database
func NewAutoTrader(config AutoTraderConfig, st *store.Store, userID string) (*AutoTrader, error) {
	// Check before constructing exchange clients; legacy constructors may change
	// account settings even before their Run loop starts.
	if st != nil && config.ExchangeID != "" {
		ex, err := st.Exchange().GetByID(userID, config.ExchangeID)
		if err != nil {
			return nil, fmt.Errorf("cannot verify planning account ownership: %w", err)
		}
		if st.GormDB().Migrator().HasTable(&live.Lease{}) {
			var count int64
			err = st.GormDB().Model(&live.Lease{}).Where("account_key = ?", planning.AccountIdentity(ex.ExchangeType, string(ex.APIKey), ex.HyperliquidWalletAddr)).Count(&count).Error
			if err != nil || count != 0 {
				return nil, fmt.Errorf("account has an unresolved planning lease or lease lookup failed")
			}
		}
	}

	// Set default values
	if config.ID == "" {
		config.ID = "default_trader"
	}
	if config.Name == "" {
		config.Name = "Default Trader"
	}
	if config.AIModel == "" {
		if config.UseQwen {
			config.AIModel = "qwen"
		} else {
			config.AIModel = "deepseek"
		}
	}

	// Initialize AI client based on provider
	var mcpClient mcp.AIClient
	aiModel := config.AIModel
	if config.UseQwen && aiModel == "" {
		aiModel = "qwen"
	}

	// Resolve API key (provider-specific overrides)
	apiKey := config.CustomAPIKey
	customURL := config.CustomAPIURL
	switch aiModel {
	case "qwen":
		if config.QwenKey != "" {
			apiKey = config.QwenKey
		}
	case "deepseek", "":
		if config.DeepSeekKey != "" {
			apiKey = config.DeepSeekKey
		}
	}

	// Create client via registry (covers all registered providers)
	if aiModel == "custom" {
		mcpClient = mcp.New()
	} else if aiModel == "" {
		aiModel = "deepseek"
		mcpClient = mcp.NewAIClientByProvider(aiModel)
	} else {
		mcpClient = mcp.NewAIClientByProvider(aiModel)
	}
	if mcpClient == nil {
		mcpClient = mcp.New()
	}

	mcpClient.SetAPIKey(apiKey, customURL, config.CustomModelName)
	logger.Infof("🤖 [%s] Using %s AI", config.Name, aiModel)

	if config.CustomAPIURL != "" || config.CustomModelName != "" {
		logger.Infof("🔧 [%s] Custom config - URL: %s, Model: %s", config.Name, config.CustomAPIURL, config.CustomModelName)
	}

	// Set default trading platform
	if config.Exchange == "" {
		config.Exchange = "binance"
	}

	// Create corresponding trader based on configuration
	var trader Trader
	var err error

	// Record position mode (general)
	marginModeStr := "Cross Margin"
	if !config.IsCrossMargin {
		marginModeStr = "Isolated Margin"
	}
	logger.Infof("📊 [%s] Position mode: %s", config.Name, marginModeStr)

	switch config.Exchange {
	case "binance":
		logger.Infof("🏦 [%s] Using Binance Futures trading", config.Name)
		if config.BinanceTestnet {
			logger.Infof("🧪 [%s] Binance TESTNET enabled — orders go to the futures testnet, not live", config.Name)
		}
		trader = binance.NewFuturesTraderWithTestnet(config.BinanceAPIKey, config.BinanceSecretKey, userID, config.BinanceTestnet)
	case "okx":
		logger.Infof("🏦 [%s] Using OKX trading", config.Name)
		if config.OKXTestnet {
			logger.Infof("🧪 [%s] OKX DEMO trading enabled — requests carry x-simulated-trading: 1", config.Name)
		}
		trader = okx.NewOKXTraderWithTestnet(config.OKXAPIKey, config.OKXSecretKey, config.OKXPassphrase, config.OKXTestnet)
	case "hyperliquid":
		logger.Infof("🏦 [%s] Using Hyperliquid trading", config.Name)
		trader, err = hyperliquid.NewHyperliquidTrader(config.HyperliquidPrivateKey, config.HyperliquidWalletAddr, config.HyperliquidTestnet, config.HyperliquidUnifiedAcct)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Hyperliquid trader: %w", err)
		}
	default:
		return nil, fmt.Errorf("exchange %q is no longer supported (only binance, okx and hyperliquid are supported)", config.Exchange)
	}

	// Validate initial balance configuration, auto-fetch from exchange if 0
	if config.InitialBalance <= 0 {
		logger.Infof("📊 [%s] Initial balance not set, attempting to fetch current balance from exchange...", config.Name)
		account, err := trader.GetBalance()
		if err != nil {
			return nil, fmt.Errorf("initial balance not set and unable to fetch balance from exchange: %w", err)
		}
		// Try multiple balance field names (different exchanges return different formats).
		foundBalance := extractInitialBalance(account)
		if foundBalance > 0 {
			config.InitialBalance = foundBalance
			logger.Infof("✓ [%s] Auto-fetched initial balance: %.2f USDT", config.Name, foundBalance)
			// Save to database so it persists across restarts
			if st != nil {
				if err := st.Trader().UpdateInitialBalance(userID, config.ID, foundBalance); err != nil {
					logger.Infof("⚠️  [%s] Failed to save initial balance to database: %v", config.Name, err)
				} else {
					logger.Infof("✓ [%s] Initial balance saved to database", config.Name)
				}
			}
		} else {
			return nil, fmt.Errorf("initial balance must be greater than 0, please set InitialBalance in config or ensure exchange account has balance")
		}
	}

	// Get last cycle number (for recovery)
	var cycleNumber int
	if st != nil {
		cycleNumber, _ = st.Decision().GetLastCycleNumber(config.ID)
		logger.Infof("📊 [%s] Decision records will be stored to database", config.Name)
	}

	// Create strategy engine (must have strategy config)
	if config.StrategyConfig == nil {
		return nil, fmt.Errorf("[%s] strategy not configured", config.Name)
	}
	strategyEngine := kernel.NewStrategyEngine(config.StrategyConfig)
	if st != nil {
		strategyEngine.ConfigureShadowSupplement(st.BucketShadow())
	}
	if config.StrategyConfig.CoinSource.P47H1Enabled {
		var p47KV kernel.P47CooldownKV
		if st != nil {
			p47KV = st
		}
		strategyEngine.ConfigureP47H1Runtime(nil, true, p47KV, config.ID)
	}
	if config.StrategyConfig.CoinSource.MultiRouteEnabled {
		var routeKV kernel.P47CooldownKV
		if st != nil {
			routeKV = st
		}
		strategyEngine.ConfigureMultiRouteRuntime(nil, true, routeKV, config.ID)
	}
	logger.Infof("✓ [%s] Using strategy engine (strategy configuration loaded)", config.Name)

	// Daily-loss circuit breaker: only constructed when a limit is set, so
	// unconfigured traders keep the exact pre-existing behavior. The limit
	// is the trader's MaxDailyLoss, else the strategy's DailyLossLimitPct —
	// in every mode (P1-T9: no longer gated on MultiRouteEnabled).
	dailyLossLimit := effectiveDailyLossLimit(config.MaxDailyLoss, config.StrategyConfig)
	var dailyLossBreaker *DailyLossBreaker
	if dailyLossLimit > 0 {
		var kv dailyLossKV
		if st != nil {
			kv = st
		}
		dailyLossBreaker = NewDailyLossBreaker(config.ID, dailyLossLimit, kv)
		attachBreakerTransferProvider(dailyLossBreaker, trader)
		logger.Infof("🛑 [%s] Daily-loss circuit breaker armed: limit %.2f%% of UTC day-start equity", config.Name, dailyLossLimit)
	}

	at := &AutoTrader{
		id:                    config.ID,
		name:                  config.Name,
		aiModel:               config.AIModel,
		exchange:              config.Exchange,
		exchangeID:            config.ExchangeID,
		showInCompetition:     config.ShowInCompetition,
		config:                config,
		trader:                trader,
		mcpClient:             mcpClient,
		store:                 st,
		strategyEngine:        strategyEngine,
		dailyLossBreaker:      dailyLossBreaker,
		cycleNumber:           cycleNumber,
		initialBalance:        config.InitialBalance,
		startTime:             time.Now(),
		isRunning:             false,
		positionFirstSeenTime: make(map[string]int64),
		stopMonitorCh:         make(chan struct{}),
		monitorWg:             sync.WaitGroup{},
		peakPnLCache:          make(map[string]float64),
		peakPnLCacheMutex:     sync.RWMutex{},
		lastBalanceSyncTime:   time.Now(),
		userID:                userID,
		lastClosedAt:          make(map[string]time.Time),
	}

	// One-shot read-only position reconciliation at trader load so stopped
	// traders whose exchange credentials exist close any stale zombie OPEN rows
	// (e.g. EDENUSDT id=20 when flat on Binance) with zero exchange mutations.
	if st != nil && config.ExchangeID != "" && configHasExchangeCredentials(config) {
		if _, recErr := at.ReconcileOpenPositionsOnce(); recErr != nil {
			logger.Infof("⚠️  [%s] Startup read-only position reconcile skipped: %v", config.Name, recErr)
		}
	}

	return at, nil
}

func configHasExchangeCredentials(config AutoTraderConfig) bool {
	switch strings.ToLower(strings.TrimSpace(config.Exchange)) {
	case "binance", "":
		return strings.TrimSpace(config.BinanceAPIKey) != "" && strings.TrimSpace(config.BinanceSecretKey) != ""
	case "okx":
		return strings.TrimSpace(config.OKXAPIKey) != "" &&
			strings.TrimSpace(config.OKXSecretKey) != "" &&
			strings.TrimSpace(config.OKXPassphrase) != ""
	case "hyperliquid":
		return strings.TrimSpace(config.HyperliquidPrivateKey) != "" ||
			strings.TrimSpace(config.HyperliquidWalletAddr) != ""
	default:
		return false
	}
}

// ReconcileOpenPositionsOnce performs a single read-only live position fetch
// and reconciles local OPEN rows in trader_positions for at.exchangeID. When no
// local OPEN rows exist, it returns immediately without any exchange API call.
func (at *AutoTrader) ReconcileOpenPositionsOnce() (int, error) {
	if at == nil || at.store == nil || at.trader == nil || at.exchangeID == "" {
		return 0, nil
	}
	openRows, err := at.store.Position().GetOpenPositionsByExchange(at.exchangeID)
	if err != nil {
		return 0, fmt.Errorf("failed to list open positions: %w", err)
	}
	if len(openRows) == 0 {
		return 0, nil
	}
	livePositions, err := getFreshPositions(at.trader)
	if err != nil {
		return 0, fmt.Errorf("failed to get live positions: %w", err)
	}
	liveQty := make(map[string]float64, len(livePositions))
	for _, pos := range livePositions {
		if pos == nil {
			continue
		}
		symbol, _ := pos["symbol"].(string)
		side, _ := pos["side"].(string)
		var rawAmt float64
		switch v := pos["positionAmt"].(type) {
		case float64:
			rawAmt = v
		case int:
			rawAmt = float64(v)
		case int64:
			rawAmt = float64(v)
		}
		qty := rawAmt
		if qty < 0 {
			qty = -qty
		}
		if strings.TrimSpace(symbol) == "" || qty <= 0 {
			continue
		}
		if strings.TrimSpace(side) == "" {
			if rawAmt < 0 {
				side = "SHORT"
			} else {
				side = "LONG"
			}
		}
		liveQty[store.LivePositionKey(market.Normalize(symbol), side)] += qty
	}
	return at.store.Position().ReconcileOpenPositionsWithLive(at.exchangeID, liveQty)
}

func (at *AutoTrader) reloadStrategyConfigIfChanged() error {
	if at == nil || at.store == nil || at.config.StrategyID == "" {
		return nil
	}

	strategy, err := at.store.Strategy().Get(at.userID, at.config.StrategyID)
	if err != nil {
		return fmt.Errorf("failed to load strategy %s: %w", at.config.StrategyID, err)
	}

	at.configMu.RLock()
	hasEngine := at.strategyEngine != nil
	rawSame := strategy.Config == at.config.StrategyConfigRaw
	at.configMu.RUnlock()
	if hasEngine && rawSame {
		return nil
	}

	strategyConfig, err := strategy.ParseConfig()
	if err != nil {
		return fmt.Errorf("failed to parse strategy %s: %w", strategy.Name, err)
	}
	strategyConfig.ClampLimits()

	// NOTE: this used to hardcode the Autopilot book shape (6 positions ×
	// equity×1.2 notional), silently overriding whatever the user configured in
	// their strategy. Sizing now comes from the strategy's own RiskControl —
	// ClampLimits above bounds it (ratio 0.5–10, leverage caps), and the
	// margin auto-reduce at order time keeps the book solvent.

	newEngine := kernel.NewStrategyEngine(strategyConfig)
	at.configMu.Lock()
	newEngine.CarryOverP47State(at.strategyEngine)
	newEngine.CarryOverRouteState(at.strategyEngine)
	if at.store != nil {
		newEngine.ConfigureShadowSupplement(at.store.BucketShadow())
	}
	if strategyConfig.CoinSource.P47H1Enabled {
		var p47KV kernel.P47CooldownKV
		if at.store != nil {
			p47KV = at.store
		}
		newEngine.ConfigureP47H1Runtime(nil, true, p47KV, at.id)
	}
	if strategyConfig.CoinSource.MultiRouteEnabled {
		var routeKV kernel.P47CooldownKV
		if at.store != nil {
			routeKV = at.store
		}
		newEngine.ConfigureMultiRouteRuntime(nil, true, routeKV, at.id)
	}
	newEngine.SetTraderPrompt(at.customPrompt, at.overrideBasePrompt)
	at.config.StrategyConfig = strategyConfig
	at.config.StrategyConfigRaw = strategy.Config
	at.strategyEngine = newEngine
	// P1-T9 / MF-36: hot-reload the daily-loss breaker with the strategy.
	breakerToRetune, retuneLimit := at.reconcileDailyLossBreakerLocked()
	at.configMu.Unlock()
	if breakerToRetune != nil {
		// SetLimitPct may persist (KV write): done outside configMu.
		breakerToRetune.SetLimitPct(retuneLimit)
	}
	at.logInfof("🔄 Strategy config refreshed from DB: %s", strategy.Name)
	return nil
}

// effectiveDailyLossLimit resolves the daily-loss breaker limit (percent of
// UTC day-start equity): the trader's MaxDailyLoss when > 0, otherwise the
// strategy's RiskControl.DailyLossLimitPct — regardless of
// MultiRouteEnabled (P1-T9 / MF-36). <= 0 means unarmed: choosing the
// arming percentage stays a user decision, nothing is armed implicitly.
func effectiveDailyLossLimit(traderMaxDailyLoss float64, cfg *store.StrategyConfig) float64 {
	if traderMaxDailyLoss > 0 {
		return traderMaxDailyLoss
	}
	if cfg != nil && cfg.RiskControl.DailyLossLimitPct > 0 {
		return cfg.RiskControl.DailyLossLimitPct
	}
	return 0
}

// getDailyLossBreaker returns the current breaker (nil = unarmed). The
// pointer is swapped by strategy hot-reload, so reads go through configMu.
func (at *AutoTrader) getDailyLossBreaker() *DailyLossBreaker {
	at.configMu.RLock()
	defer at.configMu.RUnlock()
	return at.dailyLossBreaker
}

// reconcileDailyLossBreakerLocked brings at.dailyLossBreaker in line with
// effectiveDailyLossLimit for the current config. Caller holds
// configMu.Lock. It constructs (limit newly > 0), nil-disarms (limit now
// <= 0) or — when the limit merely changed — returns the existing breaker
// and the new limit so the caller can SetLimitPct outside the lock
// (preserving the persisted day-start baseline and latch).
func (at *AutoTrader) reconcileDailyLossBreakerLocked() (*DailyLossBreaker, float64) {
	limit := effectiveDailyLossLimit(at.config.MaxDailyLoss, at.config.StrategyConfig)
	cur := at.dailyLossBreaker
	switch {
	case limit <= 0:
		if cur != nil {
			at.dailyLossBreaker = nil
			logger.Infof("🛑 [%s] Daily-loss circuit breaker disarmed (no limit configured)", at.name)
		}
		return nil, 0
	case cur == nil:
		var kv dailyLossKV
		if at.store != nil {
			kv = at.store
		}
		at.dailyLossBreaker = NewDailyLossBreaker(at.id, limit, kv)
		attachBreakerTransferProvider(at.dailyLossBreaker, at.trader)
		logger.Infof("🛑 [%s] Daily-loss circuit breaker armed on reload: limit %.2f%% of UTC day-start equity", at.name, limit)
		return nil, 0
	case cur.LimitPct() != limit:
		logger.Infof("🛑 [%s] Daily-loss circuit breaker limit hot-reloaded: %.2f%% -> %.2f%%", at.name, cur.LimitPct(), limit)
		return cur, limit
	}
	return nil, 0
}

func attachBreakerTransferProvider(b *DailyLossBreaker, tr Trader) {
	if b == nil || tr == nil {
		return
	}
	for {
		if adapter, ok := tr.(*GridTraderAdapter); ok && adapter != nil && adapter.Trader != nil {
			tr = adapter.Trader
			continue
		}
		break
	}
	if p, ok := tr.(DailyNetTransferProvider); ok {
		b.SetTransferProvider(p)
	}
}

// Run runs the automatic trading main loop
// emitTraderError fires the P24b trader-error notification for a failed
// start. Fire-and-forget; delivery never affects the error path itself.
func (at *AutoTrader) emitTraderError(err error) {
	notify.Emit(notify.Event{
		Kind:       notify.KindTraderError,
		UserID:     at.userID,
		TraderID:   at.id,
		TraderName: at.config.Name,
		Err:        err.Error(),
	})
}

// HedgeModePreflightTrader is an optional preflight interface implemented by
// exchange traders (such as Binance USD-M Futures) that require Hedge Mode
// (dual-side positions) to be verified or enabled when live trading starts,
// rather than mutating exchange account settings at construction/boot while stopped.
type HedgeModePreflightTrader interface {
	EnsureHedgeMode() error
}

type orderSyncStarter interface {
	StartOrderSync(traderID string, exchangeID string, exchangeType string, st *store.Store, interval time.Duration, stop <-chan struct{}) <-chan struct{}
}

func (at *AutoTrader) alreadyRunningError() error {
	name := at.name
	if name == "" {
		name = at.config.Name
	}
	return fmt.Errorf("trader %s (%s) is already running", name, at.id)
}

func (at *AutoTrader) trackOrderSync(done <-chan struct{}) {
	if done == nil {
		return
	}
	at.monitorWg.Add(1)
	go func() {
		defer at.monitorWg.Done()
		<-done
	}()
}

func (at *AutoTrader) Run() error {
	at.isRunningMutex.RLock()
	alreadyRunning := at.isRunning || at.isStopping
	at.isRunningMutex.RUnlock()
	if alreadyRunning {
		return at.alreadyRunningError()
	}

	// All launch paths (API, restoration and manager) respect a planning lease.
	var unlock func()
	if at.store != nil && at.exchangeID != "" {
		ex, err := at.store.Exchange().GetByID(at.userID, at.exchangeID)
		if err != nil {
			err = fmt.Errorf("cannot verify planning account ownership: %w", err)
			at.emitTraderError(err)
			return err
		}
		key := planning.AccountIdentity(ex.ExchangeType, string(ex.APIKey), ex.HyperliquidWalletAddr)
		unlock = planning.LockAccount(key)
		if at.store.GormDB().Migrator().HasTable(&live.Lease{}) {
			var count int64
			err = at.store.GormDB().Model(&live.Lease{}).Where("account_key = ?", key).Count(&count).Error
			if err != nil || count != 0 {
				unlock()
				err = fmt.Errorf("account has an unresolved planning lease or lease lookup failed")
				at.emitTraderError(err)
				return err
			}
		}
	}

	at.isRunningMutex.Lock()
	if at.isRunning || at.isStopping {
		at.isRunningMutex.Unlock()
		if unlock != nil {
			unlock()
		}
		return at.alreadyRunningError()
	}
	at.isRunning = true
	stopCh := make(chan struct{})
	at.stopMonitorCh = stopCh
	at.startTime = time.Now()
	at.monitorWg.Add(1)
	at.isRunningMutex.Unlock()
	if unlock != nil {
		unlock()
	}

	defer func() {
		at.isRunningMutex.Lock()
		selfExit := false
		if at.isRunning && at.stopMonitorCh == stopCh {
			at.isRunning = false
			at.isStopping = true
			selfExit = true
			close(stopCh)
		}
		at.isRunningMutex.Unlock()

		at.monitorWg.Done()
		if selfExit {
			at.monitorWg.Wait()
			at.isRunningMutex.Lock()
			at.isStopping = false
			at.isRunningMutex.Unlock()
		}
	}()

	if preflight, ok := at.trader.(HedgeModePreflightTrader); ok {
		if err := preflight.EnsureHedgeMode(); err != nil {
			err = fmt.Errorf("hedge mode preflight failed: %w", err)
			at.logErrorf("❌ %v", err)
			at.emitTraderError(err)
			return err
		}
	}

	select {
	case <-stopCh:
		return nil
	default:
	}

	logger.Info("🚀 AI-driven automatic trading system started")
	at.logInfof("💰 Initial balance: %.2f USDT", at.initialBalance)
	at.logInfof("⚙️  Scan interval: %v", at.config.ScanInterval)
	logger.Info("🤖 AI will make full decisions on leverage, position size, stop loss/take profit, etc.")

	// Reconcile position lifecycles and restore persisted peaks before
	// the monitors start (P9a).
	at.startLifecycleSync()

	// Start drawdown monitoring
	at.startDrawdownMonitor()

	// Start exchange order sync and track its goroutine(s) in monitorWg so Stop()
	// drains in-flight SQLite writes before database close.
	switch {
	case at.exchange == "hyperliquid":
		if hyperliquidTrader, ok := at.trader.(*hyperliquid.HyperliquidTrader); ok && at.store != nil {
			at.trackOrderSync(hyperliquidTrader.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
			at.logInfof("🔄 Hyperliquid order+position sync enabled (every 30s)")
		} else if syncer, ok := at.trader.(orderSyncStarter); ok && at.store != nil {
			at.trackOrderSync(syncer.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
		}
	case at.exchange == "okx":
		if okxTrader, ok := at.trader.(*okx.OKXTrader); ok && at.store != nil {
			at.trackOrderSync(okxTrader.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
			at.logInfof("🔄 OKX order+position sync enabled (every 30s)")
		} else if syncer, ok := at.trader.(orderSyncStarter); ok && at.store != nil {
			at.trackOrderSync(syncer.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
		}
	case at.exchange == "binance":
		if binanceTrader, ok := at.trader.(*binance.FuturesTrader); ok && at.store != nil {
			at.trackOrderSync(binanceTrader.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
			at.logInfof("🔄 Binance order+position sync enabled (every 30s)")
		} else if syncer, ok := at.trader.(orderSyncStarter); ok && at.store != nil {
			at.trackOrderSync(syncer.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
		}
	default:
		if syncer, ok := at.trader.(orderSyncStarter); ok && at.store != nil {
			at.trackOrderSync(syncer.StartOrderSync(at.id, at.exchangeID, at.exchange, at.store, 30*time.Second, stopCh))
		}
	}

	// Check if this is a grid trading strategy
	isGridStrategy := at.IsGridStrategy()
	if isGridStrategy {
		at.logInfof("🔲 Grid trading strategy detected, initializing grid...")
		if err := at.InitializeGrid(); err != nil {
			at.logErrorf("❌ Failed to initialize grid: %v", err)
			err = fmt.Errorf("grid initialization failed: %w", err)
			at.emitTraderError(err)
			return err
		}
	}

	// Execute immediately on first run
	scanInterval := at.config.ScanInterval
	if scanInterval <= 0 {
		scanInterval = 3 * time.Minute
	}
	at.logInfof("▶️ Running first trading cycle immediately; next cycle starts after %v", scanInterval)
	if isGridStrategy {
		if err := at.RunGridCycle(); err != nil {
			at.logErrorf("❌ Grid execution failed: %v", err)
		}
	} else {
		if err := at.runCycle(); err != nil {
			at.logErrorf("❌ Execution failed: %v", err)
		}
	}

	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()

	var p47HourTimer *time.Timer
	var p47HourCh <-chan time.Time
	armP47HourTimer := func() {
		if p47HourTimer != nil {
			p47HourTimer.Stop()
			p47HourTimer = nil
			p47HourCh = nil
		}
		if !isGridStrategy && (at.isP47H1Enabled() || at.isMultiRouteEnabled()) {
			p47HourTimer = time.NewTimer(nextP47UTCHourDelay(at.p47Now()))
			p47HourCh = p47HourTimer.C
		}
	}
	armP47HourTimer()
	defer func() {
		if p47HourTimer != nil {
			p47HourTimer.Stop()
		}
	}()

	for {
		at.isRunningMutex.RLock()
		running := at.isRunning
		at.isRunningMutex.RUnlock()

		if !running {
			break
		}

		select {
		case <-ticker.C:
			if isGridStrategy {
				if err := at.RunGridCycle(); err != nil {
					at.logErrorf("❌ Grid execution failed: %v", err)
				}
			} else {
				if err := at.runCycle(); err != nil {
					at.logErrorf("❌ Execution failed: %v", err)
				}
				armP47HourTimer()
			}
		case <-p47HourCh:
			if err := at.runCycle(); err != nil {
				at.logErrorf("❌ Execution failed (P47 UTC hour tick): %v", err)
			}
			armP47HourTimer()
		case <-stopCh:
			at.logInfof("⏹ Stop signal received, exiting automatic trading main loop")
			return nil
		}
	}

	return nil
}

// Stop stops the automatic trading
func (at *AutoTrader) Stop() {
	at.isRunningMutex.Lock()
	if !at.isRunning {
		at.isRunningMutex.Unlock()
		return
	}
	at.isRunning = false
	at.isStopping = true
	stopCh := at.stopMonitorCh
	at.isRunningMutex.Unlock()

	close(stopCh)       // Notify monitoring and OrderSync goroutines to stop
	at.monitorWg.Wait() // Wait for Run, monitoring, and OrderSync goroutines to finish

	at.isRunningMutex.Lock()
	at.isStopping = false
	at.isRunningMutex.Unlock()
	logger.Info("⏹ Automatic trading system stopped")
}

// GetID gets trader ID
func (at *AutoTrader) GetID() string {
	return at.id
}

// GetInitialBalance returns the account baseline used for performance metrics
// (e.g. the drawdown equity curve).
func (at *AutoTrader) GetInitialBalance() float64 {
	return at.initialBalance
}

// GetUnderlyingTrader returns the underlying Trader interface implementation
// This is used by grid trading and other components that need direct exchange access
func (at *AutoTrader) GetUnderlyingTrader() Trader {
	return at.trader
}

// GetName gets trader name
func (at *AutoTrader) GetName() string {
	return at.name
}

// GetAIModel gets AI model
func (at *AutoTrader) GetAIModel() string {
	return at.aiModel
}

// GetExchange gets exchange
func (at *AutoTrader) GetExchange() string {
	return at.exchange
}

// GetShowInCompetition returns whether trader should be shown in competition
func (at *AutoTrader) GetShowInCompetition() bool {
	return at.showInCompetition
}

// SetShowInCompetition sets whether trader should be shown in competition
func (at *AutoTrader) SetShowInCompetition(show bool) {
	at.showInCompetition = show
}

// SetCustomPrompt sets custom trading strategy prompt
func (at *AutoTrader) SetCustomPrompt(prompt string) {
	at.configMu.Lock()
	at.customPrompt = prompt
	if at.strategyEngine != nil {
		at.strategyEngine.SetTraderPrompt(at.customPrompt, at.overrideBasePrompt)
	}
	at.configMu.Unlock()
}

// SetOverrideBasePrompt sets whether to override base prompt
func (at *AutoTrader) SetOverrideBasePrompt(override bool) {
	at.configMu.Lock()
	at.overrideBasePrompt = override
	if at.strategyEngine != nil {
		at.strategyEngine.SetTraderPrompt(at.customPrompt, at.overrideBasePrompt)
	}
	at.configMu.Unlock()
}

// pushTraderPromptToEngine forwards the trader-level prompt override to the
// strategy engine, which is where the system prompt is actually built. The
// AutoTrader fields alone were write-only for a long time (set at load and
// via the API, never read); the engine is the single consumption point, and
// every engine (re)creation must re-apply the current values.
func (at *AutoTrader) pushTraderPromptToEngine() {
	at.configMu.Lock()
	defer at.configMu.Unlock()
	if at.strategyEngine != nil {
		at.strategyEngine.SetTraderPrompt(at.customPrompt, at.overrideBasePrompt)
	}
}

// GetSystemPromptTemplate gets current system prompt template name (from strategy config)
func (at *AutoTrader) GetSystemPromptTemplate() string {
	at.configMu.RLock()
	engine := at.strategyEngine
	at.configMu.RUnlock()
	if engine != nil {
		config := engine.GetConfig()
		if config.CustomPrompt != "" {
			return "custom"
		}
	}
	return "strategy"
}

// GetCandidateCoins returns the current candidate coin set from the trader's strategy engine.
func (at *AutoTrader) GetCandidateCoins() ([]kernel.CandidateCoin, error) {
	at.configMu.RLock()
	engine := at.strategyEngine
	at.configMu.RUnlock()
	if engine == nil {
		return nil, fmt.Errorf("strategy engine not configured")
	}
	return engine.GetCandidateCoins()
}

// GetStrategyConfig returns the current strategy config used by the trader.
func (at *AutoTrader) GetStrategyConfig() *store.StrategyConfig {
	at.configMu.RLock()
	engine := at.strategyEngine
	cfg := at.config.StrategyConfig
	at.configMu.RUnlock()
	if engine == nil {
		return cfg
	}
	return engine.GetConfig()
}

// GetStore gets data store (for external access to decision records, etc.)
func (at *AutoTrader) GetStore() *store.Store {
	return at.store
}

// getOrSetFirstSeenMs returns the existing first-seen timestamp (ms UTC) for
// posKey, or records and returns nowMs if none exists yet.
func (at *AutoTrader) getOrSetFirstSeenMs(posKey string, nowMs int64) int64 {
	at.firstSeenMu.RLock()
	if at.positionFirstSeenTime != nil {
		if ts, ok := at.positionFirstSeenTime[posKey]; ok && ts > 0 {
			at.firstSeenMu.RUnlock()
			return ts
		}
	}
	at.firstSeenMu.RUnlock()

	at.firstSeenMu.Lock()
	defer at.firstSeenMu.Unlock()
	if at.positionFirstSeenTime == nil {
		at.positionFirstSeenTime = make(map[string]int64)
	}
	if ts, ok := at.positionFirstSeenTime[posKey]; ok && ts > 0 {
		return ts
	}
	at.positionFirstSeenTime[posKey] = nowMs
	return nowMs
}

// getFirstSeenMs reads the first-seen timestamp (ms UTC) for posKey.
func (at *AutoTrader) getFirstSeenMs(posKey string) (int64, bool) {
	at.firstSeenMu.RLock()
	defer at.firstSeenMu.RUnlock()
	if at.positionFirstSeenTime == nil {
		return 0, false
	}
	ts, ok := at.positionFirstSeenTime[posKey]
	return ts, ok
}

// setFirstSeenMs writes the first-seen timestamp (ms UTC) for posKey.
func (at *AutoTrader) setFirstSeenMs(posKey string, tsMs int64) {
	at.firstSeenMu.Lock()
	defer at.firstSeenMu.Unlock()
	if at.positionFirstSeenTime == nil {
		at.positionFirstSeenTime = make(map[string]int64)
	}
	at.positionFirstSeenTime[posKey] = tsMs
}

// pruneFirstSeen deletes first-seen entries absent from liveKeys.
func (at *AutoTrader) pruneFirstSeen(liveKeys map[string]bool) {
	at.firstSeenMu.Lock()
	defer at.firstSeenMu.Unlock()
	for key := range at.positionFirstSeenTime {
		if !liveKeys[key] {
			delete(at.positionFirstSeenTime, key)
		}
	}
}

// calculatePnLPercentage calculates P&L percentage (based on margin, automatically considers leverage)
// Return rate = Unrealized P&L / Margin x 100%
func calculatePnLPercentage(unrealizedPnl, marginUsed float64) float64 {
	if marginUsed > 0 {
		return (unrealizedPnl / marginUsed) * 100
	}
	return 0.0
}
