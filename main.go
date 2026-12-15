package main

import (
	"context"
	"errors"
	"net/http"
	"nofx/api"
	"nofx/auth"
	"nofx/backtest"
	"nofx/config"
	"nofx/crypto"
	"nofx/kernel"
	"nofx/logger"
	"nofx/manager"
	"nofx/market/binancegate"
	_ "nofx/mcp/provider"
	"nofx/notify"
	"nofx/provider/costmap"
	"nofx/provider/localdata"
	"nofx/store"
	"nofx/telegram"
	"nofx/tracker"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"
)

func main() {
	// Local admin subcommands (account recovery) run directly against the
	// database and never start the HTTP server. Recovery therefore requires
	// shell/file access to the host instead of a network request, which keeps
	// it safe even when NOFX is exposed to the public internet. See cli.go.
	if runCLISubcommand(os.Args[1:]) {
		return
	}

	// Load .env environment variables
	_ = godotenv.Load()

	// Initialize logger
	logger.Init(nil)

	logger.Info("╔════════════════════════════════════════════════════════════╗")
	logger.Info("║           🚀 NOFX - AI-Powered Trading System              ║")
	logger.Info("╚════════════════════════════════════════════════════════════╝")

	// Initialize global configuration (loaded from .env).
	// MustInit refuses to start under an insecure config (e.g. missing or default JWT_SECRET).
	config.MustInit()
	cfg := config.Get()
	logger.Info("✅ Configuration loaded")

	// Initialize encryption service BEFORE database (so EncryptedString can decrypt on read)
	logger.Info("🔐 Initializing encryption service...")
	cryptoService, err := crypto.NewCryptoService()
	if err != nil {
		logger.Fatalf("❌ Failed to initialize encryption service: %v", err)
	}
	crypto.SetGlobalCryptoService(cryptoService)
	logger.Info("✅ Encryption service initialized successfully")

	// Initialize database from configuration
	// For backward compatibility: command line arg overrides config (SQLite only)
	if len(os.Args) > 1 {
		cfg.DBPath = os.Args[1]
	}
	// Ensure data directory exists (for SQLite)
	if cfg.DBType == "sqlite" {
		if dir := filepath.Dir(cfg.DBPath); dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				logger.Errorf("Failed to create data directory: %v", err)
			}
		}
	}

	logger.Infof("📋 Initializing database (%s)...", cfg.DBType)
	dbType := store.DBTypeSQLite
	if cfg.DBType == "postgres" {
		dbType = store.DBTypePostgres
	}
	st, err := store.NewWithConfig(store.DBConfig{
		Type:     dbType,
		Path:     cfg.DBPath,
		Host:     cfg.DBHost,
		Port:     cfg.DBPort,
		User:     cfg.DBUser,
		Password: cfg.DBPassword,
		DBName:   cfg.DBName,
		SSLMode:  cfg.DBSSLMode,
	})
	if err != nil {
		logger.Fatalf("❌ Failed to initialize database: %v", err)
	}
	var closeStoreOnce sync.Once
	closeStore := func() error {
		var closeErr error
		closeStoreOnce.Do(func() {
			closeErr = st.Close()
		})
		return closeErr
	}
	defer closeStore()

	// Backtest module (P21 restored): persistence runs on the same
	// database as the rest of the store; run history is restored so
	// past runs stay visible across restarts. AI credentials are NOT
	// taken from the environment — each run resolves its model from
	// the store's AI model records at start time (see api/backtest.go).
	backtestManager := backtest.NewManager(nil)
	if sqlDB, derr := st.GormDB().DB(); derr == nil {
		backtest.UseDatabaseWithType(sqlDB, st.DBType() == store.DBTypePostgres)
		if err := backtestManager.RestoreRuns(); err != nil {
			logger.Warnf("⚠️ Failed to restore backtest history: %v", err)
		}
	} else {
		logger.Warnf("⚠️ Backtest persistence unavailable: %v", derr)
	}

	var bgWg sync.WaitGroup

	// Local market data (P6): the AI500 board and market-wide rankings are
	// computed in-process from Binance public snapshots persisted in the
	// main database — no upstream data API, no API key. The refresh service
	// runs until the shutdown signal cancels its context.
	localdata.Init(st.MarketData())
	marketCtx, stopMarketData := context.WithCancel(context.Background())
	localDataCfg := localdata.ServiceConfigFromEnv()
	marketDataSvc := localdata.NewService(st.MarketData(), localDataCfg)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		marketDataSvc.Run(marketCtx)
	}()
	logger.Infof("📊 Local market data service started (Binance public snapshots, 5m cadence, flow_mode=%s, retention=%dd)",
		localDataCfg.UniverseMode, int(localDataCfg.Retention.Hours()/24))

	// Signal scorer (P9b): grades every decision cycle's candidates
	// after the fact against the local snapshot path (plan first-hit /
	// fee-net R for acted candidates, fixed-horizon metrics for
	// watch-only ones), grouped by coin source and symbol.
	scorerCtx, stopScorer := context.WithCancel(context.Background())
	scorerSvc := tracker.NewService(st, tracker.DefaultConfig)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		scorerSvc.Run(scorerCtx)
	}()
	logger.Info("🎯 Signal scorer service started (post-hoc candidate grading)")

	// Cost/liquidation map (P10): local model-estimated cost-basis and
	// liquidation structure per symbol (volume-at-price profile +
	// assumed leverage mix, calibrated to snapshot OI). Display and LLM
	// context only — it never gates execution. The refresher keeps the
	// symbols the kernel and terminal actually request warm in cache.
	costmapCtx, stopCostmap := context.WithCancel(context.Background())
	costmapSvc := costmap.Init(st)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		costmapSvc.Run(costmapCtx)
	}()
	logger.Info("🗺️  Cost/liquidation map service started (local estimate, 5m cadence)")

	// Standalone Multi-Route BucketShadowService (§5.4, §5.5): 100% default-OFF.
	// Spawns zero goroutines unless BUCKET_SHADOW_ENABLED=true AND at least one
	// bucket is explicitly listed in BUCKET_SHADOW_BUCKETS. Works independently
	// while traders are stopped and touches zero exchange trading endpoints.
	var stopBucketShadow context.CancelFunc
	if cfg.BucketShadowEnabled {
		enabledShadowBuckets := kernel.ParseEnabledShadowBuckets(cfg.BucketShadowBuckets)
		if len(enabledShadowBuckets) > 0 {
			shadowCtx, cancelShadow := context.WithCancel(context.Background())
			stopBucketShadow = cancelShadow
			shadowSvc := kernel.NewBucketShadowService(st, localdata.Default(), kernel.BucketShadowConfig{
				Enabled:                 true,
				EnabledBuckets:          enabledShadowBuckets,
				LogFilePath:             cfg.BucketShadowLogPath,
				EnforceCycleSyncBarrier: true,
			})
			bgWg.Add(1)
			go func() {
				defer bgWg.Done()
				shadowSvc.Run(shadowCtx)
			}()
		} else {
			logger.Info("ℹ️  BUCKET_SHADOW_ENABLED=true but BUCKET_SHADOW_BUCKETS is empty — shadow service remains OFF")
		}
	}

	// Set JWT secret
	auth.SetJWTSecret(cfg.JWTSecret)
	logger.Info("🔑 JWT secret configured")

	// WebSocket market monitor is NO LONGER USED
	// All K-line data now comes from CoinAnk API instead of Binance WebSocket cache
	// Commented out to reduce unnecessary connections:
	// go market.NewWSMonitor(150).Start(nil)
	// logger.Info("📊 WebSocket market monitor started")
	// time.Sleep(500 * time.Millisecond)
	logger.Info("📊 Using CoinAnk API for all market data (WebSocket cache disabled)")

	// Telegram event notifications (P24b): the notifier is a notify.Sink;
	// trader code emits fire-and-forget events and never waits on delivery.
	notify.RegisterSink(telegram.NewNotifier(st, cryptoService))
	// P1-T10: Binance 418/429 circuit-breaker trips -> KindSystemAlert
	// (injected hook keeps binancegate free of project imports).
	binancegate.SetAlertHook(telegram.NewBinanceGateAlertHook(notify.Default))

	// Create TraderManager
	traderManager := manager.NewTraderManager()

	// Load all traders from database to memory (may auto-start traders with IsRunning=true)
	if err := traderManager.LoadTradersFromStore(st); err != nil {
		logger.Fatalf("❌ Failed to load traders: %v", err)
	}

	// Display loaded trader information
	traders, err := st.Trader().List("default")
	if err != nil {
		logger.Fatalf("❌ Failed to get trader list: %v", err)
	}

	logger.Info("🤖 AI Trader Configurations in Database:")
	if len(traders) == 0 {
		logger.Info("  (No trader configurations, please create via Web interface)")
	} else {
		for _, t := range traders {
			status := "❌ Stopped"
			if t.IsRunning {
				status = "✅ Running"
			}
			idShort := t.ID
			if len(idShort) > 8 {
				idShort = idShort[:8]
			}
			logger.Infof("  • %s [%s] %s - AI Model: %s, Exchange: %s",
				t.Name, idShort, status, t.AIModelID, t.ExchangeID)
		}
	}

	// Start API server
	server := api.NewServer(traderManager, st, cryptoService, cfg.APIServerPort)
	server.SetBacktestManager(backtestManager)

	go func() {
		if err := server.Start(); isFatalServerStartError(err) {
			logger.Fatalf("❌ Failed to start API server: %v", err)
		}
	}()

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	logger.Info("✅ System started successfully, waiting for trading commands...")
	logger.Info("📌 Tip: Use Ctrl+C to stop the system")

	<-quit
	signal.Stop(quit)
	runGracefulShutdown(shutdownDeps{
		server:           server,
		traderManager:    traderManager,
		stopMarketData:   stopMarketData,
		stopScorer:       stopScorer,
		stopCostmap:      stopCostmap,
		stopBucketShadow: stopBucketShadow,
		bgWg:             &bgWg,
		bgTimeout:        20 * time.Second,
		notifyTimeout:    5 * time.Second,
		notifyShutdown:   notify.Shutdown,
		closeStore:       closeStore,
		shutdownLogger:   logger.Shutdown,
	})
}

type shutdownableServer interface {
	Shutdown() error
}

type stoppableTraderManager interface {
	StopAll()
}

type shutdownDeps struct {
	server           shutdownableServer
	traderManager    stoppableTraderManager
	stopMarketData   context.CancelFunc
	stopScorer       context.CancelFunc
	stopCostmap      context.CancelFunc
	stopBucketShadow context.CancelFunc
	bgWg             *sync.WaitGroup
	bgTimeout        time.Duration
	notifyTimeout    time.Duration
	notifyShutdown   func(time.Duration)
	closeStore       func() error
	shutdownLogger   func()
}

func isFatalServerStartError(err error) bool {
	return err != nil && !errors.Is(err, http.ErrServerClosed)
}

func waitWaitGroupTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	if wg == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func runGracefulShutdown(deps shutdownDeps) {
	logger.Info("📴 Shutdown signal received, closing system...")

	// (a) Stop accepting new HTTP requests first without terminating the process.
	if deps.server != nil {
		if err := deps.server.Shutdown(); err != nil {
			logger.Warnf("⚠️ HTTP server shutdown error: %v", err)
		}
		logger.Info("✅ HTTP server stopped")
	}

	// (b) Stop all running traders and their monitor/OrderSync goroutines.
	if deps.traderManager != nil {
		deps.traderManager.StopAll()
	}

	// (c) Cancel background worker contexts.
	if deps.stopMarketData != nil {
		deps.stopMarketData()
		logger.Info("✅ Local market data service stop requested")
	}
	if deps.stopScorer != nil {
		deps.stopScorer()
		logger.Info("✅ Signal scorer service stop requested")
	}
	if deps.stopCostmap != nil {
		deps.stopCostmap()
		logger.Info("✅ Cost/liquidation map service stop requested")
	}
	if deps.stopBucketShadow != nil {
		deps.stopBucketShadow()
		logger.Info("✅ Standalone bucket shadow service stop requested")
	}

	// (d) Drain background workers up to 20s (< 30s container stop_grace_period).
	bgTimeout := deps.bgTimeout
	if bgTimeout <= 0 {
		bgTimeout = 20 * time.Second
	}
	if waitWaitGroupTimeout(deps.bgWg, bgTimeout) {
		logger.Info("✅ Background services drained")
	} else {
		logger.Warnf("⚠️ Timed out after %v waiting for background services to drain", bgTimeout)
	}

	// (e) Drain notifications, explicitly close SQLite/DB store, and shut down logger.
	notifyTimeout := deps.notifyTimeout
	if notifyTimeout <= 0 {
		notifyTimeout = 5 * time.Second
	}
	if deps.notifyShutdown != nil {
		deps.notifyShutdown(notifyTimeout)
	}
	if deps.closeStore != nil {
		if err := deps.closeStore(); err != nil {
			logger.Warnf("⚠️ Database close error: %v", err)
		}
	}

	logger.Info("✅ System shut down safely")
	if deps.shutdownLogger != nil {
		deps.shutdownLogger()
	}
}
