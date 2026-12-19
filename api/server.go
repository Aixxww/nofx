package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"nofx/auth"
	"nofx/backtest"
	"nofx/config"
	"nofx/crypto"
	"nofx/logger"
	"nofx/manager"
	"nofx/market"
	"nofx/store"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Server HTTP API server
type Server struct {
	planningOnce              sync.Once
	planningMu                sync.RWMutex
	planningClosing           bool
	planning                  *planningServices
	planningError             error
	router                    *gin.Engine
	traderManager             *manager.TraderManager
	store                     *store.Store
	cryptoHandler             *CryptoHandler
	backtestManager           *backtest.Manager
	exchangeAccountStateCache *ExchangeAccountStateCache
	httpMu                    sync.Mutex
	httpClosing               bool
	httpServer                *http.Server
	port                      int
	startedAt                 time.Time
	authLimiter               *ipRateLimiter // per-IP throttle for login/register
	klinesBinanceFetch        func(symbol, interval string, limit int) ([]market.Kline, error)
	klinesCoinankFetch        func(symbol, interval, exchange string, limit int) ([]market.Kline, error)
}

// NewServer Creates API server
func NewServer(traderManager *manager.TraderManager, st *store.Store, cryptoService *crypto.CryptoService, port int) *Server {
	// Set to Release mode (reduce log output)
	gin.SetMode(gin.ReleaseMode)

	router := gin.New()
	router.Use(gin.LoggerWithConfig(gin.LoggerConfig{
		SkipPaths: []string{"/api/health"},
	}), gin.Recovery())
	if err := configureTrustedProxies(router, os.Getenv("NOFX_TRUSTED_PROXIES")); err != nil {
		panic(fmt.Sprintf("invalid NOFX_TRUSTED_PROXIES: %v", err))
	}

	// Enable CORS
	router.Use(corsMiddleware())

	if st != nil && cryptoService != nil && cryptoService.HasDataKey() {
		if err := crypto.VerifyOrInitStorageCanary(st, cryptoService); err != nil {
			panic(fmt.Sprintf("DATA_ENCRYPTION_KEY canary check failed: %v", err))
		}
	}

	// Create crypto handler
	cryptoHandler := NewCryptoHandler(cryptoService)

	s := &Server{
		router:                    router,
		traderManager:             traderManager,
		store:                     st,
		cryptoHandler:             cryptoHandler,
		exchangeAccountStateCache: NewExchangeAccountStateCache(),
		port:                      port,
		startedAt:                 time.Now().UTC(),
		// Auth throttle: allow a small burst (typos / page reloads) then ~1
		// attempt every 6s (10/min) sustained per IP. Generous for a human,
		// hostile to online password brute-force.
		authLimiter: newIPRateLimiter(1.0/6.0, 8),
	}

	// Setup routes
	s.setupRoutes()

	return s
}

// SetBacktestManager attaches the backtest manager (P21 restored module).
// Kept as a setter so the NewServer signature used by existing tests and
// callers stays unchanged; backtest handlers nil-check the manager and
// return 503 when it is not attached.
func (s *Server) SetBacktestManager(m *backtest.Manager) {
	s.backtestManager = m
}

// corsMiddleware returns a CORS handler. Origins come from CORS_ALLOWED_ORIGINS
// (comma-separated). The literal value "*" enables permissive mode — DO NOT use
// in production: the JWT is sent via Authorization header so a wildcard ACAO
// makes stolen tokens replayable from any site.
func corsMiddleware() gin.HandlerFunc {
	raw := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS"))
	allowAny := raw == "*"
	var allowlist map[string]struct{}
	if !allowAny {
		allowlist = make(map[string]struct{})
		for _, o := range strings.Split(raw, ",") {
			o = strings.TrimSpace(o)
			if o == "" {
				continue
			}
			allowlist[o] = struct{}{}
		}
		if len(allowlist) == 0 {
			// Safe defaults for local development.
			for _, o := range []string{
				"http://localhost:3000",
				"http://127.0.0.1:3000",
				"http://localhost:5173",
				"http://127.0.0.1:5173",
			} {
				allowlist[o] = struct{}{}
			}
			logger.Warnf("[CORS] CORS_ALLOWED_ORIGINS not set; defaulting to localhost dev origins only. Set this env var for production.")
		}
		if allowAny {
			logger.Warnf("[CORS] CORS_ALLOWED_ORIGINS=* is INSECURE in production; restrict to your deployment origin(s).")
		}
	}
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if origin != "" {
			switch {
			case allowAny:
				c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
				c.Writer.Header().Set("Vary", "Origin")
			default:
				if _, ok := allowlist[origin]; ok {
					c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
					c.Writer.Header().Set("Vary", "Origin")
				}
				// Unknown origin: do not set ACAO; the browser will block.
			}
		}
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		c.Writer.Header().Set("Access-Control-Max-Age", "600")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(http.StatusOK)
			return
		}
		c.Next()
	}
}

func isPublicArenaEnabled() bool {
	v := strings.TrimSpace(os.Getenv("NOFX_PUBLIC_ARENA"))
	return strings.EqualFold(v, "true") || v == "1"
}

// setupRoutes Setup routes
func (s *Server) setupRoutes() {
	// Ensure the auth throttle exists even when the Server was constructed
	// directly (e.g. in tests) rather than via NewServer.
	if s.authLimiter == nil {
		s.authLimiter = newIPRateLimiter(1.0/6.0, 8)
	}

	// API route group
	api := s.router.Group("/api")
	{
		// Health check
		api.Any("/health", s.handleHealth)

		// System supported models and exchanges (no authentication required)
		s.route(api, "GET", "/supported-models", "List supported AI model providers", s.handleGetSupportedModels)
		s.route(api, "GET", "/supported-exchanges", "List supported exchange types", s.handleGetSupportedExchanges)

		// System config (no authentication required, for frontend to determine admin mode/registration status)
		s.route(api, "GET", "/config", "Get system configuration", s.handleGetSystemConfig)

		// Crypto related endpoints (no authentication required, not exposed to bot).
		// SECURITY: only the config + public-key endpoints are exposed. Transport
		// encryption is one-directional (client encrypts to the server's public key;
		// the server decrypts internally on the authenticated config-update handlers).
		// A public POST /crypto/decrypt would be a decryption oracle: any
		// unauthenticated caller could replay a captured ciphertext and get the
		// plaintext (exchange/API credentials) back. It is intentionally NOT
		// registered. See crypto_handler.go.
		api.GET("/crypto/config", s.cryptoHandler.HandleGetCryptoConfig)
		api.GET("/crypto/public-key", s.cryptoHandler.HandleGetPublicKey)

		// Authentication related routes (no authentication required).
		// These are throttled per-IP to blunt online password brute-force; see
		// ratelimit.go. Everything else in the public block is read-only or
		// idempotent, so the throttle is scoped to the credential endpoints.
		authRoutes := api.Group("/", rateLimitMiddleware(s.authLimiter))
		s.route(authRoutes, "POST", "/register", "Register new user", s.handleRegister)
		s.route(authRoutes, "POST", "/login", "User login, returns JWT token", s.handleLogin)
		s.route(authRoutes, "POST", "/mfa/login/verify", "Complete MFA login with TOTP or recovery code", s.handleMFALoginVerify)
		// SECURITY: password/account recovery is NOT exposed over HTTP. An
		// unauthenticated recovery endpoint is a remote auth-bypass on any
		// public-facing deployment (the confirm phrase is in the frontend and
		// returned by the API, so it is friction, not authentication). Recovery
		// is now a local CLI run on the host — `nofx reset-password` /
		// `nofx reset-account` — which requires shell access the attacker lacks.
		// See cli.go.

		// Routes requiring authentication
		protected := api.Group("/", s.authMiddleware())

		// Market/arena/hyperliquid/planning-market routes are private-by-default
		// (NOFX_PUBLIC_ARENA=false) so unauthenticated scanners cannot exhaust
		// shared exchange rate-limit weight or read competition curves unless
		// explicitly opted in via NOFX_PUBLIC_ARENA=true.
		arenaGroup := protected
		if isPublicArenaEnabled() {
			arenaGroup = api
		}

		s.route(arenaGroup, "GET", "/hyperliquid/connect-config", "Get NOFX Hyperliquid builder authorization config", s.handleHyperliquidConnectConfig)
		s.route(arenaGroup, "GET", "/hyperliquid/account", "Get Hyperliquid account balance summary", s.handleHyperliquidAccount)
		s.route(arenaGroup, "GET", "/hyperliquid/agent", "Get Hyperliquid approved agent wallets and authorization expiry", s.handleHyperliquidAgent)
		s.route(arenaGroup, "POST", "/hyperliquid/submit-exchange", "Submit a user-signed Hyperliquid approval action", s.handleHyperliquidSubmitExchange)

		// Competition data (gated by NOFX_PUBLIC_ARENA; requires auth by default)
		s.route(arenaGroup, "GET", "/traders", "Public trader list", s.handlePublicTraderList)
		s.route(arenaGroup, "GET", "/competition", "Public competition data", s.handlePublicCompetition)
		s.route(arenaGroup, "GET", "/top-traders", "Top traders leaderboard", s.handleTopTraders)
		s.route(arenaGroup, "GET", "/equity-history", "Equity history for a trader", s.handleEquityHistory)
		s.route(arenaGroup, "POST", "/equity-history-batch", "Batch equity history for multiple traders", s.handleEquityHistoryBatch)
		s.route(arenaGroup, "GET", "/traders/:id/public-config", "Public trader configuration", s.handleGetPublicTraderConfig)

		// Market data (gated by NOFX_PUBLIC_ARENA; requires auth by default)
		s.route(arenaGroup, "GET", "/klines", "Candlestick data (?symbol=&interval=&limit=)", s.handleKlines)
		s.route(arenaGroup, "GET", "/symbols", "Available trading symbols", s.handleSymbols)
		s.route(arenaGroup, "GET", "/market/costmap", "Local model-estimated cost/liquidation map (?symbol=BTCUSDT) — estimate=true, display/context only", s.handleCostMap)

		s.route(arenaGroup, "POST", "/strategies/estimate-tokens", "Estimate token usage for a strategy config", s.handleEstimateTokens)

		s.registerPlanning(arenaGroup, protected)

		// Backtest routes (P21 restored module; handlers 503 when no
		// backtest manager is attached)
		s.registerBacktestRoutes(protected.Group("/backtest"))
		{
			// Logout (add to blacklist)
			s.route(protected, "POST", "/logout", "Logout (blacklist token)", s.handleLogout)
			s.route(protected, "POST", "/onboarding/beginner", "Removed: beginner wallet onboarding (returns 410)", s.handleBeginnerOnboarding)
			s.route(protected, "GET", "/onboarding/beginner/current", "Removed: beginner wallet onboarding (returns 410)", s.handleCurrentBeginnerWallet)

			// User account management
			s.routeWithSchema(protected, "PUT", "/user/password", "Change current user password",
				`Body: {"new_password":"<string, min 8 chars>"}`,
				s.handleChangePassword)

			// MFA / TOTP (P24b restore; enrollment is opt-in, default off)
			s.route(protected, "GET", "/mfa/status", "Get current user's MFA status", s.handleMFAStatus)
			s.route(protected, "POST", "/mfa/setup", "Create an authenticator setup secret", s.handleMFASetup)
			s.route(protected, "POST", "/mfa/enable", "Confirm and enable TOTP MFA", s.handleMFAEnable)
			s.route(protected, "POST", "/mfa/disable", "Disable TOTP MFA with a current code", s.handleMFADisable)

			// Telegram notifications (P24b restore, notification subset)
			s.route(protected, "GET", "/telegram/config", "Get Telegram notification config (token masked)", s.handleGetTelegramConfig)
			s.route(protected, "PUT", "/telegram/config", "Update Telegram notification config", s.handleUpdateTelegramConfig)
			s.route(protected, "POST", "/telegram/test", "Send a Telegram test message", s.handleTelegramTest)

			// Server IP query (requires authentication, for whitelist configuration)
			s.route(protected, "GET", "/server-ip", "Get server public IP (for exchange whitelist)", s.handleGetServerIP)

			// Operational diagnostics & shadow telemetry summary (read-only)
			s.route(protected, "GET", "/ops/status", "Get read-only operational diagnostics and shadow telemetry", s.handleOpsStatus)

	
			// AI trader management
			s.routeWithSchema(protected, "GET", "/my-traders", "List user's traders with status",
				`Returns: [{"trader_id":"<EXACT id — use this as trader_id in all ?trader_id= queries and POST /traders/:id/start|stop>","trader_name":"<string>","is_running":<bool>}]
NOTE: The id field is "trader_id" (NOT "id"). Always read trader_id from this endpoint before querying data.`,
				s.handleTraderList)
			s.routeWithSchema(protected, "GET", "/traders/:id/config", "Get full trader configuration",
				`:id = trader_id from GET /api/my-traders`,
				s.handleGetTraderConfig)
			s.routeWithSchema(protected, "POST", "/traders", "Create a new AI trader",
				`Body: {"name":"<string, required>","ai_model_id":"<EXACT id field from GET /api/models — e.g. 'abc123_deepseek', NOT the provider name 'deepseek'>","exchange_id":"<EXACT id field from GET /api/exchanges — e.g. '05785d3b-841e-...', NOT the type name>","strategy_id":"<EXACT id field from GET /api/strategies>","scan_interval_minutes":<int, default 15, minimum 3>}
IMPORTANT: ai_model_id and exchange_id must be the full "id" value from the Account State, not the provider/type name.`,
				s.handleCreateTrader)
			s.routeWithSchema(protected, "PUT", "/traders/:id", "Update trader configuration",
				`:id = trader_id from GET /api/my-traders
Body: {"name":"<string>","ai_model_id":"<EXACT id from GET /api/models>","exchange_id":"<EXACT id from GET /api/exchanges>","strategy_id":"<EXACT id from GET /api/strategies>","scan_interval_minutes":<int, min 3>,"is_cross_margin":<bool>}
Only include fields you want to change.`,
				s.handleUpdateTrader)
			s.routeWithSchema(protected, "DELETE", "/traders/:id", "Delete trader",
				`:id = trader_id from GET /api/my-traders. Stops and permanently removes the trader and all its data.`,
				s.handleDeleteTrader)
			s.routeWithSchema(protected, "POST", "/traders/:id/start", "Start trader — begins live trading",
				`:id = trader_id from GET /api/my-traders. No request body needed. The trader must have a valid exchange and AI model configured.
Runs launch preflight first and returns 400 with {"error_key":"trader.start.preflight_failed","preflight":{...}} when checks fail. Append ?force=true to skip balance gates.`,
				s.handleStartTrader)
			s.routeWithSchema(protected, "GET", "/traders/:id/preflight", "Run launch readiness checks for a trader",
				`:id = trader_id from GET /api/my-traders.
Returns: {"ready":<bool>,"checks":[{"id":"ai_model|strategy|exchange_config|exchange_account|exchange_funds","status":"ok|failed|warning|skipped","code":"<string>","message":"<string>","required":<number>,"actual":<number>,"asset":"<string>","address":"<string>"}],"min_trading_usdc":<number>}`,
				s.handleTraderPreflight)
			s.routeWithSchema(protected, "POST", "/launch/preflight", "Run launch readiness checks before creating a trader",
				`Body: {"ai_model_id":"<EXACT id from GET /api/models>","exchange_id":"<EXACT id from GET /api/exchanges>","strategy_id":"<optional, EXACT id from GET /api/strategies>"}
Returns the same shape as GET /api/traders/:id/preflight. Use this before POST /api/traders to surface every missing prerequisite at once.`,
				s.handleLaunchPreflight)
			s.routeWithSchema(protected, "POST", "/traders/:id/stop", "Stop trader — halts live trading",
				`:id = trader_id from GET /api/my-traders. No request body needed. Gracefully stops the trading loop.`,
				s.handleStopTrader)
			s.routeWithSchema(protected, "PUT", "/traders/:id/prompt", "Override the trader's AI system prompt",
				`Body: {"prompt":"<string — the full custom prompt text>"}`,
				s.handleUpdateTraderPrompt)
			s.routeWithSchema(protected, "POST", "/traders/:id/sync-balance", "Sync account balance from exchange",
				`:id = trader_id from GET /api/my-traders. No request body needed. Refreshes initial_balance from the exchange.`,
				s.handleSyncBalance)
			s.routeWithSchema(protected, "POST", "/traders/:id/close-position", "Force-close an open position",
				`:id = trader_id from GET /api/my-traders.
Body: {"symbol":"<string, e.g. BTCUSDT — must match an open position symbol from GET /api/positions>"}`,
				s.handleClosePosition)
			s.routeWithSchema(protected, "PUT", "/traders/:id/competition", "Toggle competition leaderboard visibility",
				`:id = trader_id from GET /api/my-traders.
Body: {"show_in_competition":<bool>}`,
				s.handleToggleCompetition)
			s.routeWithSchema(protected, "GET", "/traders/:id/grid-risk", "Get grid trading risk info",
				`:id = trader_id from GET /api/my-traders.`,
				s.handleGetGridRiskInfo)

			// AI cost tracking


			// AI model configuration
			s.routeWithSchema(protected, "GET", "/models", "List AI model configs",
				`Returns: [{"id":"<EXACT id — use this as ai_model_id when creating/updating a trader>","name":"<display name>","provider":"<short provider name — NOT a valid id>","enabled":<bool>}]
CRITICAL: The "id" field (e.g. "abc123_deepseek") is what you must use for ai_model_id. The "provider" field ("deepseek") is NOT valid as an id.`,
				s.handleGetModelConfigs)
			s.routeWithSchema(protected, "PUT", "/models", "Configure an AI model provider",
				`Body: {"models":{"<model_id>":{"enabled":<bool>,"api_key":"<string>","custom_api_url":"<string, leave empty to use provider default>","custom_model_name":"<string, leave empty to use provider default>"}}}
model_id values: "openai","deepseek","qwen","kimi","grok","gemini","claude"
Defaults when custom fields empty: openai→api.openai.com/v1, deepseek→api.deepseek.com, qwen→dashscope.aliyuncs.com/compatible-mode/v1, kimi→api.moonshot.ai/v1, grok→api.x.ai/v1, gemini→generativelanguage.googleapis.com/v1beta/openai, claude→api.anthropic.com/v1`,
				s.handleUpdateModelConfigs)

			// Exchange configuration
			s.routeWithSchema(protected, "GET", "/exchanges", "List exchange accounts",
				`Returns: [{"id":"<EXACT id — use this as exchange_id when creating/updating a trader>","exchange_type":"<e.g. okx, binance>","account_name":"<user label>","enabled":<bool>}]
CRITICAL: Always use the "id" field for exchange_id. Do not use "exchange_type" as an id.`,
				s.handleGetExchangeConfigs)
			s.routeWithSchema(protected, "GET", "/exchanges/account-state", "Get connection and balance state for each exchange account",
				`Returns: {"states":{"<exchange_id>":{"status":"ok|disabled|missing_credentials|invalid_credentials|permission_denied|unavailable","display_balance":"<string>","total_equity":<number>,"available_balance":<number>,"asset":"USDT|USDC","checked_at":"<RFC3339>","error_code":"<string>","error_message":"<string>"}}}
Use this endpoint to show balance and health in the exchange list without depending on traders.`,
				s.handleGetExchangeAccountStates)
			s.routeWithSchema(protected, "POST", "/exchanges", "Create a new exchange account",
				`Body: {"exchange_type":"<string>","account_name":"<string, user label>","enabled":true,"api_key":"<string>","secret_key":"<string>","passphrase":"<string, required for okx>"}
exchange_type values: "binance","okx" (CEX) | "hyperliquid" (DEX)
Required fields by exchange:
  binance: api_key + secret_key
  okx: api_key + secret_key + passphrase
  hyperliquid: api_key + hyperliquid_wallet_addr`,
				s.handleCreateExchange)
			s.routeWithSchema(protected, "PUT", "/exchanges", "Update an existing exchange account configuration",
				`Body: {"id":"<EXACT id from GET /api/exchanges>","exchange_type":"<string>","account_name":"<string>","enabled":<bool>,"api_key":"<string>","secret_key":"<string>","passphrase":"<string, for okx>"}
Use this to enable/disable an exchange or update API credentials. The "id" field is required to identify which exchange to update.`,
				s.handleUpdateExchangeConfigs)
			s.routeWithSchema(protected, "DELETE", "/exchanges/:id", "Delete exchange account",
				`:id = EXACT id from GET /api/exchanges. Permanently removes the exchange account and disconnects any traders using it.`,
				s.handleDeleteExchange)

			// Strategy management
			s.routeWithSchema(protected, "GET", "/strategies", "List user's strategies",
				`Returns: [{"id":"<EXACT id — use as strategy_id when creating/updating a trader>","name":"<string>","is_active":<bool>,"is_default":<bool>}]
CRITICAL: Always use the "id" field for strategy_id.`,
				s.handleGetStrategies)
			s.routeWithSchema(protected, "GET", "/strategies/active", "Get the currently active strategy",
				`Returns the strategy marked is_active=true for this user, or the system default. Use this to find which strategy is currently in use.`,
				s.handleGetActiveStrategy)
			s.routeWithSchema(protected, "GET", "/strategies/default-config", "Get default strategy config with all fields and sensible values — use as reference for building configs",
				`No parameters needed. Returns a complete StrategyConfig object with all fields populated with recommended defaults. Read this before building a custom config.`,
				s.handleGetDefaultStrategyConfig)
			// Strategy market (P24b restore; whitelist-serialized public views,
		// see api/strategy_market.go for the security gate)
		s.route(protected, "GET", "/strategies/market", "List strategies published to the strategy market", s.handleListPublicStrategies)
		s.route(protected, "GET", "/strategies/market/:id", "Get a published strategy's public detail view", s.handleGetPublicStrategy)
		s.route(protected, "POST", "/strategies/market/:id/clone", "Clone a published strategy into your strategies", s.handleClonePublicStrategy)

		s.route(protected, "POST", "/strategies/preview-prompt", "Preview the AI prompt that will be generated from a config", s.handlePreviewPrompt)
			s.route(protected, "POST", "/strategies/test-run", "Test-run strategy AI analysis", s.handleStrategyTestRun)
			s.route(protected, "GET", "/strategies/:id", "Get strategy by ID", s.handleGetStrategy)
			s.routeWithSchema(protected, "POST", "/strategies", "Create a new trading strategy",
				`Body: {"name":"<string, required>","description":"<string, optional>","lang":"zh|en","config":<StrategyConfig object, OPTIONAL — if omitted the system applies complete working defaults automatically (ai500 top coins, all standard indicators, standard risk control)>}
IMPORTANT: For most use cases just POST {"name":"<name>"} — the backend fills everything in. Only include "config" when the user explicitly requests custom settings (specific coins, custom leverage, custom timeframes).

StrategyConfig fields:
  coin_source.source_type: "hyper_main" (Hyperliquid main universe by 24h volume; default), "hyper_all" (full Hyperliquid universe), "hyper_rank" (Hyperliquid rank movers), "static" (own list in coin_source.static_coins), "ai500", "oi_top", "oi_low"
  indicators.klines.primary_timeframe: "1m"|"3m"|"5m"|"15m"|"1h"|"4h" — scalping→"5m", trend/swing→"1h"/"4h"
  indicators.klines.primary_count: number of candles (20-100)
  indicators.klines.enable_multi_timeframe: true for trend/swing analysis
  indicators.klines.selected_timeframes: e.g. ["5m","15m","1h","4h"]
  indicators.enable_raw_klines: ALWAYS true (raw OHLCV required)
  indicators.enable_ema: true for trend-following (EMA crossover signals)
  indicators.enable_macd: true for trend + momentum confirmation
  indicators.enable_rsi: true for overbought/oversold, divergence detection
  indicators.enable_boll: true for volatility, range trading, breakout strategies
  indicators.enable_atr: true for volatility measurement and stop-loss sizing
  indicators.enable_volume: ALWAYS true
  indicators.enable_oi: ALWAYS true (open interest data)
  indicators.enable_funding_rate: ALWAYS true
  indicators.enable_cost_map: true only when the user explicitly wants the local model-estimated cost/liquidation structure digest in the decision prompt (default false; estimates, display/context value only)
  indicators.ema_periods: [20,50] default, [9,21] for faster signals
  indicators.rsi_periods: [7,14] default
  indicators.atr_periods: [14] default
  indicators.boll_periods: [20] default
  indicators.enable_quant_data: ALWAYS true
  indicators.enable_quant_oi: ALWAYS true
  indicators.enable_quant_netflow: ALWAYS true
  indicators.enable_oi_ranking: ALWAYS true, oi_ranking_duration:"1h", oi_ranking_limit:10
  indicators.enable_netflow_ranking: ALWAYS true, netflow_ranking_duration:"1h", netflow_ranking_limit:10
  indicators.enable_price_ranking: ALWAYS true, price_ranking_duration:"1h,4h,24h", price_ranking_limit:10
  risk_control.max_positions: max simultaneous positions (1=single coin, 3=diversified, 5=wide)
  risk_control.btc_eth_max_leverage: BTC/ETH leverage (conservative:3-5, moderate:5-10, aggressive:10-20)
  risk_control.altcoin_max_leverage: altcoin leverage (usually lower than BTC leverage)
  risk_control.btc_eth_max_position_value_ratio: max position size as multiple of equity (default 5)
  risk_control.altcoin_max_position_value_ratio: default 1
  risk_control.max_margin_usage: 0.5-0.95 (default 0.9 = use up to 90% margin)
  risk_control.min_position_size: minimum USDT per trade (default 12)
  risk_control.min_risk_reward_ratio: minimum profit/loss ratio required (default 3 = 3:1)
  risk_control.min_confidence: minimum AI confidence to open position (default 75, range 60-90)
  risk_control.max_risk_per_trade_pct: cap one open's stop-loss risk at this % of equity, size trimmed to fit (0 = off, max 10)
  risk_control.min_stop_atr_multiple: reject opens whose stop is closer than this × primary-timeframe ATR14 (0 = off, max 5)
  risk_control.require_structural_stop: reject opens whose stop is not beyond the computed swing point (true/false, default false)
  prompt_sections.role_definition: describe the AI's trading persona and goal
  prompt_sections.trading_frequency: guidelines on how often to trade
  prompt_sections.entry_standards: conditions that must align before entering a position
  prompt_sections.decision_process: step-by-step decision-making framework`,
				s.handleCreateStrategy)
			s.routeWithSchema(protected, "PUT", "/strategies/:id", "Update an existing strategy — WORKFLOW: 1) GET /api/strategies/:id first to read current config 2) Merge your changes into the full config 3) PUT with complete merged config 4) GET again to verify saved values",
				`Body: {"name":"<string>","description":"<string>","config":<complete StrategyConfig — same structure as POST /api/strategies>}
IMPORTANT: config is merged with existing values server-side, but always send the complete section you are modifying.
After updating, always GET /api/strategies/:id to verify and show the user actual saved values.`,
				s.handleUpdateStrategy)
			s.routeWithSchema(protected, "DELETE", "/strategies/:id", "Delete strategy",
				`:id = EXACT id from GET /api/strategies. Cannot delete a strategy that is currently assigned to a running trader.`,
				s.handleDeleteStrategy)
			s.routeWithSchema(protected, "POST", "/strategies/:id/activate", "Mark a strategy as the active strategy for this user",
				`:id = EXACT id from GET /api/strategies.
No request body needed. Sets this strategy as is_active=true (and deactivates the previous active strategy).
After activating, create or update a trader with this strategy_id to apply it.`,
				s.handleActivateStrategy)
			s.routeWithSchema(protected, "POST", "/strategies/:id/duplicate", "Duplicate an existing strategy",
				`:id = EXACT id from GET /api/strategies. Creates a copy with " (copy)" appended to the name.`,
				s.handleDuplicateStrategy)

			// Data for specified trader (using query parameter ?trader_id=xxx)
			// IMPORTANT: All ?trader_id= values must be the EXACT "trader_id" field from GET /api/my-traders
			s.routeWithSchema(protected, "GET", "/status", "Trader running status",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns: {"is_running":<bool>,"trader_id":"<string>"}`,
				s.handleStatus)
			s.routeWithSchema(protected, "GET", "/account", "Account balance and equity",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns: {"balance":<float>,"equity":<float>,"unrealized_pnl":<float>,"initial_balance":<float>,"total_return_pct":<float>}`,
				s.handleAccount)
			s.routeWithSchema(protected, "GET", "/positions", "Current open positions",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns: [{"symbol":"<string>","side":"long|short","size":<float>,"entry_price":<float>,"mark_price":<float>,"unrealized_pnl":<float>,"leverage":<int>}]`,
				s.handlePositions)
			s.routeWithSchema(protected, "GET", "/positions/history", "Closed position history",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>&limit=<int, default 20>`,
				s.handlePositionHistory)
			s.routeWithSchema(protected, "GET", "/trades", "Trade records",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>&limit=<int, default 20>`,
				s.handleTrades)
			s.routeWithSchema(protected, "GET", "/orders", "All order records",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>&limit=<int, default 20>`,
				s.handleOrders)
			s.routeWithSchema(protected, "GET", "/orders/:id/fills", "Order fill details",
				`:id = order id from GET /api/orders`,
				s.handleOrderFills)
			s.routeWithSchema(protected, "GET", "/open-orders", "Open orders currently on exchange",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>`,
				s.handleOpenOrders)
			s.routeWithSchema(protected, "GET", "/decisions", "AI trading decisions (decision records)",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>&limit=<int, default 20>
Returns: [{"id":"<string>","symbol":"<string>","action":"open_long|open_short|close_long|close_short|hold","confidence":<int>,"reasoning":"<string>","created_at":"<timestamp>"}]`,
				s.handleDecisions)
			s.routeWithSchema(protected, "GET", "/decisions/latest", "Latest AI decisions (most recent scan results)",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns the most recent AI decision for each symbol analyzed in the last scan cycle.`,
				s.handleLatestDecisions)
			s.routeWithSchema(protected, "GET", "/statistics", "Trading performance statistics",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns: {"total_trades":<int>,"winning_trades":<int>,"win_rate":<float>,"total_pnl":<float>,"sharpe_ratio":<float>,"max_drawdown":<float>}`,
				s.handleStatistics)
			s.routeWithSchema(protected, "GET", "/statistics/full", "Full trade-quality metrics (win rate, profit factor, Sharpe, max drawdown)",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns: {"total_trades","win_trades","loss_trades","win_rate","profit_factor","sharpe_ratio","total_pnl","total_fee","avg_win","avg_loss","max_drawdown_pct"}`,
				s.handleStatisticsFull)
			s.routeWithSchema(protected, "GET", "/signals/scores", "Post-hoc candidate scoreboard (plan fee-net R + horizon metrics, by source and symbol)",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>&days=<1..90, default 30>
Returns: {"trader_id","days","tracking","by_source":[...],"by_symbol":[...]}`,
				s.handleSignalScores)
			s.routeWithSchema(protected, "GET", "/decisions/cost", "AI token burn-rate per trader (today / last 7d, per-decision averages, latency)",
				`Query: ?trader_id=<EXACT trader_id from GET /api/my-traders>
Returns: {"trader_id","today":{...},"last_7_days":{...},"decisions_per_day","tokens_per_day"}`,
				s.handleDecisionCost)

		}
	}
}

// handleHealth Health check
func (s *Server) handleHealth(c *gin.Context) {
	nowStr := time.Now().UTC().Format(time.RFC3339)
	gitSHA := strings.TrimSpace(config.BuildCommit)
	if gitSHA == "" {
		gitSHA = "dev"
	}

	dbOK := false
	if s.store != nil && s.store.GormDB() != nil {
		if sqlDB, err := s.store.GormDB().DB(); err == nil && sqlDB != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
			defer cancel()
			if err := sqlDB.PingContext(ctx); err == nil {
				dbOK = true
			}
		}
	}

	if !dbOK {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status":  "degraded",
			"db_ok":   false,
			"time":    nowStr,
			"git_sha": gitSHA,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  "ok",
		"db_ok":   true,
		"time":    nowStr,
		"git_sha": gitSHA,
	})
}

// handleGetSystemConfig Get system configuration (configuration that client needs to know)
func (s *Server) handleGetSystemConfig(c *gin.Context) {
	userCount, _ := s.store.User().Count()
	c.JSON(http.StatusOK, gin.H{
		"initialized":      userCount > 0,
		"btc_eth_leverage": 10,
		"altcoin_leverage": 5,
	})
}

// handleGetServerIP Get server IP address (for whitelist configuration)
func (s *Server) handleGetServerIP(c *gin.Context) {
	// Try to get public IP via third-party API
	publicIP := getPublicIPFromAPI()

	// If third-party API fails, get first public IP from network interface
	if publicIP == "" {
		publicIP = getPublicIPFromInterface()
	}

	// If still cannot get it, return error
	if publicIP == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to get public IP address"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"public_ip": publicIP,
		"message":   "Please add this IP address to the whitelist",
	})
}

// getPublicIPFromAPI Get public IP via third-party API (IPv4 only)
func getPublicIPFromAPI() string {
	// Try multiple public IP query services (IPv4-only endpoints)
	services := []string{
		"https://api4.ipify.org?format=text", // IPv4 only
		"https://ipv4.icanhazip.com",         // IPv4 only
		"https://v4.ident.me",                // IPv4 only
		"https://api.ipify.org?format=text",  // May return IPv4 or IPv6
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
	}

	for _, service := range services {
		resp, err := client.Get(service)
		if err != nil {
			continue
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			body := make([]byte, 128)
			n, err := resp.Body.Read(body)
			if err != nil && err.Error() != "EOF" {
				continue
			}

			ip := strings.TrimSpace(string(body[:n]))
			parsedIP := net.ParseIP(ip)
			// Verify if it's a valid IPv4 address (not containing ":")
			if parsedIP != nil && parsedIP.To4() != nil {
				return ip
			}
		}
	}

	return ""
}

// getPublicIPFromInterface Get first public IP from network interface
func getPublicIPFromInterface() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}

	for _, iface := range interfaces {
		// Skip disabled interfaces and loopback interfaces
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}

			if ip == nil || ip.IsLoopback() {
				continue
			}

			// Only consider IPv4 addresses
			if ip.To4() != nil {
				ipStr := ip.String()
				// Exclude private IP address ranges
				if !isPrivateIP(ip) {
					return ipStr
				}
			}
		}
	}

	return ""
}

// isPrivateIP Determine if it's a private IP address
func isPrivateIP(ip net.IP) bool {
	// Private IP address ranges:
	// 10.0.0.0/8
	// 172.16.0.0/12
	// 192.168.0.0/16
	privateRanges := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
	}

	for _, cidr := range privateRanges {
		_, subnet, _ := net.ParseCIDR(cidr)
		if subnet.Contains(ip) {
			return true
		}
	}

	return false
}

// getTraderFromQuery resolves a trader from the ?trader_id= query parameter,
// strictly scoped to the authenticated caller.
//
// Ownership is always enforced against the caller's own trader list in the
// store. We deliberately never fall back to the global in-memory trader map
// (TraderManager holds every account's traders): returning an entry from it for
// a trader the caller does not own is a cross-tenant data leak (IDOR) — a
// freshly-registered user with no traders of their own could otherwise pass any
// other account's trader_id and read its balance, positions and AI decisions.
func (s *Server) getTraderFromQuery(c *gin.Context) (*manager.TraderManager, string, error) {
	userID := c.GetString("user_id")
	traderID := c.Query("trader_id")

	// Ensure user's traders are loaded into memory.
	if err := s.traderManager.LoadUserTradersFromStore(s.store, userID); err != nil {
		logger.Infof("⚠️ Failed to load traders for user %s: %v", userID, err)
	}

	// Resolve strictly from the caller's own trader list.
	userTraders, err := s.store.Trader().List(userID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to load traders for this account: %w", err)
	}
	if len(userTraders) == 0 {
		return nil, "", fmt.Errorf("No available traders")
	}

	if traderID == "" {
		// No trader_id specified — default to the caller's first trader.
		return s.traderManager, userTraders[0].ID, nil
	}

	// A trader_id was supplied — it must belong to the caller.
	for _, t := range userTraders {
		if t.ID == traderID {
			return s.traderManager, traderID, nil
		}
	}
	return nil, "", fmt.Errorf("trader not found for this account")
}

// authMiddleware JWT authentication middleware
func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Missing Authorization header"})
			c.Abort()
			return
		}

		// Check Bearer token format
		tokenParts := strings.Split(authHeader, " ")
		if len(tokenParts) != 2 || tokenParts[0] != "Bearer" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid Authorization format"})
			c.Abort()
			return
		}

		tokenString := tokenParts[1]

		// Validate JWT token
		claims, err := auth.ValidateJWT(tokenString)
		if err != nil {
			logger.Errorf("[Auth] Invalid token: %v", err)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired token"})
			c.Abort()
			return
		}

		// A valid signature alone is not an active session. Password changes,
		// account deletion and logout must also take effect across restarts.
		user, err := s.store.User().GetByID(claims.UserID)
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && user.AuthVersion != claims.AuthVersion) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Session expired, please login again"})
			return
		}
		if err != nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "Unable to validate session"})
			return
		}
		revoked, err := s.store.User().IsSessionRevoked(claims.UserID, claims.ID)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "Unable to validate session"})
			return
		}
		if revoked {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Session expired, please login again"})
			return
		}

		// Store user information in context
		c.Set("user_id", claims.UserID)
		c.Set("email", user.Email)
		c.Next()
	}
}

// Start Start server
func (s *Server) Start() error {
	addr, err := apiListenAddress(s.port)
	if err != nil {
		return err
	}
	logger.Infof("🌐 API server starting at http://%s", addr)
	logger.Infof("📊 API Routes:")
	logger.Infof("  • GET  /api/health                    - Health check (skips access log)")
	logger.Infof("  • GET  /api/ops/status                - Operational diagnostics & telemetry (auth)")
	logger.Infof("  • GET  /api/traders                   - AI trader leaderboard top 50 (NOFX_PUBLIC_ARENA)")
	logger.Infof("  • GET  /api/competition               - Competition data (NOFX_PUBLIC_ARENA)")
	logger.Infof("  • GET  /api/top-traders               - Top traders leaderboard (NOFX_PUBLIC_ARENA)")
	logger.Infof("  • GET  /api/equity-history            - Equity history (?trader_id=xxx, NOFX_PUBLIC_ARENA)")
	logger.Infof("  • POST /api/equity-history-batch      - Batch equity history (NOFX_PUBLIC_ARENA)")
	logger.Infof("  • GET  /api/traders/:id/public-config - Public trader config (NOFX_PUBLIC_ARENA)")
	logger.Infof("  • POST /api/traders                   - Create new AI trader")
	logger.Infof("  • DELETE /api/traders/:id             - Delete AI trader")
	logger.Infof("  • POST /api/traders/:id/start         - Start AI trader")
	logger.Infof("  • POST /api/traders/:id/stop          - Stop AI trader")
	logger.Infof("  • GET  /api/models                    - Get AI model config")
	logger.Infof("  • PUT  /api/models                    - Update AI model config")
	logger.Infof("  • GET  /api/exchanges                 - Get exchange config")
	logger.Infof("  • PUT  /api/exchanges                 - Update exchange config")
	logger.Infof("  • GET  /api/status?trader_id=xxx      - Specified trader's system status")
	logger.Infof("  • GET  /api/account?trader_id=xxx     - Specified trader's account info")
	logger.Infof("  • GET  /api/positions?trader_id=xxx   - Specified trader's position list")
	logger.Infof("  • GET  /api/decisions?trader_id=xxx   - Specified trader's decision log")
	logger.Infof("  • GET  /api/decisions/latest?trader_id=xxx - Specified trader's latest decisions")
	logger.Infof("  • GET  /api/statistics?trader_id=xxx  - Specified trader's statistics")
	logger.Infof("  • GET  /api/statistics/full?trader_id=xxx - Specified trader's full trade-quality metrics")
	logger.Infof("  • GET  /api/signals/scores?trader_id=xxx - Post-hoc candidate scoreboard")
	logger.Infof("  • GET  /api/decisions/cost?trader_id=xxx - AI token burn-rate per trader")
	logger.Info()

	srv := s.newHTTPServer(addr)
	s.httpMu.Lock()
	if s.httpClosing {
		s.httpMu.Unlock()
		return http.ErrServerClosed
	}
	s.httpServer = srv
	s.httpMu.Unlock()
	return srv.ListenAndServe()
}

func (s *Server) newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// Native installs are local-only by default. Container images explicitly bind
// their internal interface; Compose separately restricts the published ports.
func apiListenAddress(port int) (string, error) {
	host := strings.TrimSpace(os.Getenv("NOFX_API_BIND_ADDRESS"))
	if host == "" {
		host = "127.0.0.1"
	}
	if net.ParseIP(host) == nil {
		return "", fmt.Errorf("NOFX_API_BIND_ADDRESS must be an IP address")
	}
	return net.JoinHostPort(host, fmt.Sprint(port)), nil
}

// Shutdown Gracefully shutdown server
func (s *Server) Shutdown() error {
	s.planningMu.Lock()
	s.planningClosing = true
	planning := s.planning
	s.planningMu.Unlock()
	if planning != nil {
		planning.live.Shutdown()
	}
	s.httpMu.Lock()
	s.httpClosing = true
	srv := s.httpServer
	s.httpMu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
}
