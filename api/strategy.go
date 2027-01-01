package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/mcp"
	_ "nofx/mcp/provider"
	"nofx/provider/localdata"
	"nofx/store"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// validateStrategyConfig validates strategy configuration and returns warnings
func validateStrategyConfig(config *store.StrategyConfig) []string {
	var warnings []string
	if config.StrategyType == "grid_trading" {
		return warnings
	}

	// The quant/ranking datasets are served by the local snapshot provider
	// (P6) and need no API key; the old NofxOS-key warning was removed in
	// P24a together with the dead key field.

	if config.CoinSource.IsAI500FunnelMode() && config.RiskControl.MinCodeConfidence > 0 {
		if config.Language == "zh" {
			warnings = append(warnings, fmt.Sprintf("min_code_confidence (%d) 在 AI500 Regime 漏斗模式下不生效：漏斗分型（funnel_long / short_downtrend / short_distribution）按设计保持未评分（scored=false），豁免旧版 P45 公式", config.RiskControl.MinCodeConfidence))
		} else {
			warnings = append(warnings, fmt.Sprintf("min_code_confidence (%d) is inactive in AI500 regime funnel mode: funnel archetypes (funnel_long / short_downtrend / short_distribution) stay unscored (scored=false) and are exempt from the legacy P45 rubric", config.RiskControl.MinCodeConfidence))
		}
	}

	return warnings
}

func attachPublishConfig(config *store.StrategyConfig, strategy *store.Strategy) {
	if config == nil || strategy == nil {
		return
	}
	config.ClampLimits()
	config.PublishConfig = &store.PublishStrategyConfig{
		IsPublic:      strategy.IsPublic,
		ConfigVisible: strategy.ConfigVisible,
	}
}

// handleEstimateTokens estimates token usage for a strategy config (no auth required, pure computation)
func (s *Server) handleEstimateTokens(c *gin.Context) {
	var req struct {
		Config store.StrategyConfig `json:"config" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	req.Config.ClampLimits()
	estimate := req.Config.EstimateTokens()
	c.JSON(http.StatusOK, estimate)
}

// handleGetStrategies Get strategy list
func (s *Server) handleGetStrategies(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	lang := c.Query("lang")
	if lang == "" {
		lang = "zh"
	}
	if err := s.createDefaultStrategies(userID, lang); err != nil {
		logger.Warnf("Failed to sync default strategy presets for user %s: %v", userID, err)
	}

	strategies, err := s.store.Strategy().List(userID)
	if err != nil {
		SafeInternalError(c, "Failed to get strategy list", err)
		return
	}

	// Convert to frontend format
	result := make([]gin.H, 0, len(strategies))
	for _, st := range strategies {
		var config store.StrategyConfig
		json.Unmarshal([]byte(st.Config), &config)
		attachPublishConfig(&config, st)

		result = append(result, gin.H{
			"id":             st.ID,
			"name":           st.Name,
			"description":    st.Description,
			"is_active":      st.IsActive,
			"is_default":     st.IsDefault,
			"is_public":      st.IsPublic,
			"config_visible": st.ConfigVisible,
			"config":         config,
			"created_at":     st.CreatedAt,
			"updated_at":     st.UpdatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"strategies": result,
	})
}

// handleGetStrategy Get single strategy
func (s *Server) handleGetStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	strategyID := c.Param("id")

	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	strategy, err := s.store.Strategy().Get(userID, strategyID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Strategy not found"})
		return
	}

	var config store.StrategyConfig
	json.Unmarshal([]byte(strategy.Config), &config)
	attachPublishConfig(&config, strategy)

	c.JSON(http.StatusOK, gin.H{
		"id":          strategy.ID,
		"name":        strategy.Name,
		"description": strategy.Description,
		"is_active":   strategy.IsActive,
		"is_default":  strategy.IsDefault,
		"config":      config,
		"created_at":  strategy.CreatedAt,
		"updated_at":  strategy.UpdatedAt,
	})
}

// strategyTokenOverflow reports whether the config's token estimate
// exceeds EVERY known model context limit (the save-blocking condition
// shared by create and update, P32/#4).
func strategyTokenOverflow(config *store.StrategyConfig) (store.TokenEstimate, bool) {
	estimate := config.EstimateTokens()
	if len(estimate.ModelLimits) == 0 {
		return estimate, false
	}
	for _, ml := range estimate.ModelLimits {
		if ml.UsagePct <= 100 {
			return estimate, false
		}
	}
	return estimate, true
}

// rrDefaultedWarning is the clamp-style warning emitted when a save had
// to supply the min_risk_reward_ratio schema default (P32/#5).
func rrDefaultedWarning(lang string) string {
	if lang == "zh" {
		return fmt.Sprintf("Min Risk/Reward Ratio not set; applied the default %.1f (set 0 explicitly to disable the risk/reward gate)", store.DefaultMinRiskRewardRatio)
	}
	return fmt.Sprintf("Min Risk/Reward Ratio was not set; applied the default %.1f (set 0 explicitly to disable the risk/reward gate)", store.DefaultMinRiskRewardRatio)
}

// handleCreateStrategy Create strategy.
// If "config" is omitted from the request body, the system default config is used automatically.
func (s *Server) handleCreateStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	// Config is bound raw so field PRESENCE survives binding (P32/#5
	// needs to tell an absent min_risk_reward_ratio from an explicit
	// 0; the flag fix in P32/#3 needs the same for the publish fields).
	var req struct {
		Name          string          `json:"name" binding:"required"`
		Description   string          `json:"description"`
		Lang          string          `json:"lang"`   // "zh" or "en", used when config is omitted
		Config        json.RawMessage `json:"config"` // optional — uses default if omitted
		IsPublic      *bool           `json:"is_public"`
		ConfigVisible *bool           `json:"config_visible"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	var cfg store.StrategyConfig
	rrDefaulted := false
	if len(req.Config) == 0 || string(req.Config) == "null" {
		// Use default config when none provided
		lang := req.Lang
		if lang == "" {
			lang = "zh"
		}
		cfg = store.GetDefaultStrategyConfig(lang)
	} else {
		if err := json.Unmarshal(req.Config, &cfg); err != nil {
			SafeBadRequest(c, "Invalid config JSON")
			return
		}
		rrDefaulted = store.ApplyMinRiskRewardDefault(string(req.Config), &cfg)
	}
	beforeClamp := cfg
	cfg.ClampLimits()

	// Token overflow check BEFORE persisting (P32/#4): create/import
	// previously ran no check at all (#92), so an over-budget config
	// was stored and went live for the bound trader.
	if cfg.StrategyType != "grid_trading" {
		if estimate, exceeds := strategyTokenOverflow(&cfg); exceeds {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":          fmt.Sprintf("Estimated %d tokens exceeds all known model context limits. Reduce coins, timeframes, or K-line count.", estimate.Total),
				"token_estimate": estimate,
			})
			return
		}
	}

	// Publish flags (P32/#3, #33): only the explicit top-level fields
	// express the caller's intent at THIS endpoint. An embedded
	// publish_config is file-borne data — an export envelope or a
	// copied owner GET carries the SOURCE's flags — and must not
	// silently publish or expose the new row: with one present and no
	// explicit fields, the strategy starts private and hidden. The
	// stored JSON is then rewritten to the resolved flags so JSON and
	// columns can never drift.
	hadPublishConfig := cfg.PublishConfig != nil
	isPublic := false
	configVisible := !hadPublishConfig // legacy default when nothing is said
	if req.IsPublic != nil {
		isPublic = *req.IsPublic
	}
	if req.ConfigVisible != nil {
		configVisible = *req.ConfigVisible
	}
	cfg.PublishConfig = &store.PublishStrategyConfig{
		IsPublic:      isPublic,
		ConfigVisible: configVisible,
	}

	// Serialize configuration
	configJSON, err := json.Marshal(&cfg)
	if err != nil {
		SafeInternalError(c, "Serialize configuration", err)
		return
	}

	strategy := &store.Strategy{
		ID:            uuid.New().String(),
		UserID:        userID,
		Name:          req.Name,
		Description:   req.Description,
		IsActive:      false,
		IsDefault:     false,
		IsPublic:      isPublic,
		ConfigVisible: configVisible,
		Config:        string(configJSON),
	}

	if err := s.store.Strategy().Create(strategy); err != nil {
		SafeInternalError(c, "Failed to create strategy", err)
		return
	}

	// Validate configuration and collect warnings
	warnings := validateStrategyConfig(&cfg)
	warnings = append(warnings, store.StrategyClampWarnings(beforeClamp, cfg, cfg.Language)...)
	if rrDefaulted {
		warnings = append(warnings, rrDefaultedWarning(cfg.Language))
	}

	response := gin.H{
		"id":      strategy.ID,
		"message": "Strategy created successfully",
	}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}

	c.JSON(http.StatusOK, response)
}

// handleUpdateStrategy Update strategy.
// The incoming config is merged with the existing one: top-level sections present in the
// request overwrite the corresponding existing sections; absent sections are preserved.
// This prevents partial updates from zeroing out unmentioned fields.
func (s *Server) handleUpdateStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	strategyID := c.Param("id")

	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	// Check if it's a system default strategy
	existing, err := s.store.Strategy().Get(userID, strategyID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Strategy not found"})
		return
	}
	if existing.IsDefault {
		c.JSON(http.StatusForbidden, gin.H{"error": "Cannot modify system default strategy"})
		return
	}

	// Publish fields are pointers: an ABSENT field must preserve the
	// stored flags (P32/#32 — plain bools made every config-only patch
	// silently unpublish and hide the strategy).
	var req struct {
		Name          string          `json:"name"`
		Description   string          `json:"description"`
		Config        json.RawMessage `json:"config"` // raw JSON so we can merge
		IsPublic      *bool           `json:"is_public"`
		ConfigVisible *bool           `json:"config_visible"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	// Start with the existing config as base — preserves all unmentioned fields.
	var mergedConfig store.StrategyConfig
	if err := json.Unmarshal([]byte(existing.Config), &mergedConfig); err != nil {
		// If existing config is corrupt, start from zero
		mergedConfig = store.StrategyConfig{}
	}

	// Apply incoming config on top while preserving nested fields that were not sent.
	if len(req.Config) > 0 && string(req.Config) != "null" {
		var patch map[string]any
		if err := json.Unmarshal(req.Config, &patch); err != nil {
			SafeBadRequest(c, "Invalid config JSON")
			return
		}
		mergedConfig, err = store.MergeStrategyConfig(mergedConfig, patch)
		if err != nil {
			SafeBadRequest(c, "Invalid config JSON")
			return
		}
	}

	// P32/#5: if neither the stored config nor this patch ever set
	// min_risk_reward_ratio, the merged config gets the schema default
	// (an explicit 0 in either place is preserved).
	rrDefaulted := false
	if !store.RawConfigHasMinRiskReward(existing.Config) &&
		(len(req.Config) == 0 || !store.RawConfigHasMinRiskReward(string(req.Config))) {
		mergedConfig.RiskControl.MinRiskRewardRatio = store.DefaultMinRiskRewardRatio
		rrDefaulted = true
	}

	beforeClamp := mergedConfig
	mergedConfig.ClampLimits()

	// Preserve existing name/description when not supplied
	name := req.Name
	if name == "" {
		name = existing.Name
	}
	description := req.Description
	if description == "" {
		description = existing.Description
	}

	// Resolve the publish flags coherently (P32/#32/#33): ONLY the
	// explicit top-level fields move them; otherwise the stored flags
	// are preserved. A publish_config embedded in the config patch is
	// file-borne data (an imported/pasted config carries the SOURCE's
	// flags) and must never silently publish, unpublish, hide or
	// unhide this row — the Studio's save flow sends the toggles as
	// top-level fields, so no legitimate flow needs the embedded
	// route. The merged config's embedded publish_config is rewritten
	// to the resolved values so JSON and columns can never drift.
	isPublic := existing.IsPublic
	configVisible := existing.ConfigVisible
	if req.IsPublic != nil {
		isPublic = *req.IsPublic
	}
	if req.ConfigVisible != nil {
		configVisible = *req.ConfigVisible
	}
	mergedConfig.PublishConfig = &store.PublishStrategyConfig{
		IsPublic:      isPublic,
		ConfigVisible: configVisible,
	}

	// Token overflow check BEFORE persisting (P32/#4): the check used
	// to run after Update(), so a rejected save was already live for
	// the bound trader while the client was told it failed.
	if mergedConfig.StrategyType == "" || mergedConfig.StrategyType == "ai_trading" {
		if estimate, exceeds := strategyTokenOverflow(&mergedConfig); exceeds {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":          fmt.Sprintf("Estimated %d tokens exceeds all known model context limits. Reduce coins, timeframes, or K-line count.", estimate.Total),
				"token_estimate": estimate,
			})
			return
		}
	}

	configJSON, err := json.Marshal(mergedConfig)
	if err != nil {
		SafeInternalError(c, "Serialize configuration", err)
		return
	}

	strategy := &store.Strategy{
		ID:            strategyID,
		UserID:        userID,
		Name:          name,
		Description:   description,
		Config:        string(configJSON),
		IsPublic:      isPublic,
		ConfigVisible: configVisible,
	}

	if err := s.store.Strategy().Update(strategy); err != nil {
		SafeInternalError(c, "Failed to update strategy", err)
		return
	}

	// Validate merged configuration and collect warnings
	warnings := validateStrategyConfig(&mergedConfig)
	warnings = append(warnings, store.StrategyClampWarnings(beforeClamp, mergedConfig, mergedConfig.Language)...)
	if rrDefaulted {
		warnings = append(warnings, rrDefaultedWarning(mergedConfig.Language))
	}

	response := gin.H{"message": "Strategy updated successfully"}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}

	c.JSON(http.StatusOK, response)
}

// handleDeleteStrategy Delete strategy
func (s *Server) handleDeleteStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	strategyID := c.Param("id")

	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	if err := s.store.Strategy().Delete(userID, strategyID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": SanitizeError(err, "Failed to delete strategy")})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Strategy deleted successfully"})
}

// handleActivateStrategy Activate strategy
func (s *Server) handleActivateStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	strategyID := c.Param("id")

	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	if err := s.store.Strategy().SetActive(userID, strategyID); err != nil {
		SafeInternalError(c, "Failed to activate strategy", err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Strategy activated successfully"})
}

// handleDuplicateStrategy Duplicate strategy
func (s *Server) handleDuplicateStrategy(c *gin.Context) {
	userID := c.GetString("user_id")
	sourceID := c.Param("id")

	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		Name string `json:"name" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	newID := uuid.New().String()
	if err := s.store.Strategy().Duplicate(userID, sourceID, newID, req.Name); err != nil {
		SafeInternalError(c, "Failed to duplicate strategy", err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"id":      newID,
		"message": "Strategy duplicated successfully",
	})
}

// handleGetActiveStrategy Get currently active strategy
func (s *Server) handleGetActiveStrategy(c *gin.Context) {
	userID := c.GetString("user_id")

	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	strategy, err := s.store.Strategy().GetActive(userID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "No active strategy"})
		return
	}

	var config store.StrategyConfig
	json.Unmarshal([]byte(strategy.Config), &config)
	attachPublishConfig(&config, strategy)

	c.JSON(http.StatusOK, gin.H{
		"id":          strategy.ID,
		"name":        strategy.Name,
		"description": strategy.Description,
		"is_active":   strategy.IsActive,
		"is_default":  strategy.IsDefault,
		"config":      config,
		"created_at":  strategy.CreatedAt,
		"updated_at":  strategy.UpdatedAt,
	})
}

// handleGetDefaultStrategyConfig Get default strategy configuration template
func (s *Server) handleGetDefaultStrategyConfig(c *gin.Context) {
	// Get language from query parameter, default to "en"
	lang := c.Query("lang")
	if lang != "zh" {
		lang = "en"
	}

	// Return default configuration with i18n support
	defaultConfig := store.GetDefaultStrategyConfig(lang)
	c.JSON(http.StatusOK, defaultConfig)
}

var (
	testRunBoardProvider     *localdata.Provider
	testRunNowFunc           func() time.Time
	testRunMarketDataFetcher = market.GetWithTimeframeCounts
)

// handlePreviewPrompt Preview prompt generated by strategy
func (s *Server) handlePreviewPrompt(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		Config        store.StrategyConfig `json:"config" binding:"required"`
		AccountEquity float64              `json:"account_equity"`
		PromptVariant string               `json:"prompt_variant"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	req.Config.ClampLimits()

	// Use default values
	if req.AccountEquity <= 0 {
		req.AccountEquity = 1000.0 // Default simulated account equity
	}
	if req.PromptVariant == "" {
		req.PromptVariant = "balanced"
	}

	// Create strategy engine to build prompt
	engine := kernel.NewStrategyEngine(&req.Config)

	// Build system prompt (using built-in method from strategy engine)
	systemPrompt := engine.BuildSystemPrompt(
		req.AccountEquity,
		req.PromptVariant,
	)

	c.JSON(http.StatusOK, gin.H{
		"system_prompt":  systemPrompt,
		"prompt_variant": req.PromptVariant,
		"config_summary": gin.H{
			"coin_source":      req.Config.CoinSource.SourceType,
			"primary_tf":       req.Config.Indicators.Klines.PrimaryTimeframe,
			"btc_eth_leverage": req.Config.RiskControl.BTCETHMaxLeverage,
			"altcoin_leverage": req.Config.RiskControl.AltcoinMaxLeverage,
			"max_positions":    req.Config.RiskControl.MaxPositions,
		},
	})
}

// handleStrategyTestRun AI test run (does not execute trades, only returns AI analysis results)
func (s *Server) handleStrategyTestRun(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		Config        store.StrategyConfig `json:"config" binding:"required"`
		PromptVariant string               `json:"prompt_variant"`
		AIModelID     string               `json:"ai_model_id"`
		RunRealAI     bool                 `json:"run_real_ai"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request parameters")
		return
	}

	if req.PromptVariant == "" {
		req.PromptVariant = "balanced"
	}

	req.Config.ClampLimits()

	// Create ephemeral strategy engine with nil KV so preview/test-run can
	// never read or write live system_config cooldown keys.
	engine := kernel.NewStrategyEngine(&req.Config)
	engine.ConfigureP47H1Runtime(testRunNowFunc, false, nil, "")
	engine.ConfigureMultiRouteRuntime(testRunNowFunc, false, nil, "")
	if testRunBoardProvider != nil {
		engine.SetBoardProvider(testRunBoardProvider)
	} else if s.store != nil {
		// Production: wire the same local snapshot provider live traders
		// use, so test-run prompts carry microstructure (tbr1h/clv24h)
		// and quant data identical to live cycles.
		engine.SetBoardProvider(localdata.NewProvider(s.store.MarketData()))
	}

	// Get candidate coins
	candidates, err := engine.GetCandidateCoins()
	if err != nil {
		logger.Errorf("[API Error] Failed to get candidate coins: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":       "Failed to get candidate coins",
			"ai_response": "",
		})
		return
	}

	// Get timeframe configuration
	timeframes := append([]string(nil), req.Config.Indicators.Klines.SelectedTimeframes...)
	primaryTimeframe := req.Config.Indicators.Klines.PrimaryTimeframe
	klineCount := req.Config.Indicators.Klines.PrimaryCount
	timeframeCounts := req.Config.Indicators.Klines.TimeframeCounts

	// If no timeframes selected, use default values
	if len(timeframes) == 0 {
		// Backward compatibility: use primary and longer timeframes
		if primaryTimeframe != "" {
			timeframes = append(timeframes, primaryTimeframe)
		} else {
			timeframes = append(timeframes, "3m")
		}
		if req.Config.Indicators.Klines.LongerTimeframe != "" {
			timeframes = append(timeframes, req.Config.Indicators.Klines.LongerTimeframe)
		}
	}
	if primaryTimeframe == "" {
		primaryTimeframe = timeframes[0]
	}
	if req.Config.CoinSource.P47H1Enabled || req.Config.CoinSource.MultiRouteEnabled {
		has1h := false
		for _, tf := range timeframes {
			if tf == "1h" {
				has1h = true
				break
			}
		}
		if !has1h {
			timeframes = append(timeframes, "1h")
		}
	}
	if req.Config.CoinSource.IsAI500FunnelMode() {
		for _, reqTF := range []string{"15m", "1h", "4h"} {
			found := false
			for _, tf := range timeframes {
				if tf == reqTF {
					found = true
					break
				}
			}
			if !found {
				timeframes = append(timeframes, reqTF)
			}
		}
	}
	if klineCount <= 0 {
		klineCount = 30
	}

	fmt.Printf("📊 Using timeframes: %v, primary: %s, kline count: %d\n", timeframes, primaryTimeframe, klineCount)

	// Get real market data (using multiple timeframes)
	marketDataMap := make(map[string]*market.Data)
	for _, coin := range candidates {
		data, err := testRunMarketDataFetcher(coin.Symbol, timeframes, primaryTimeframe, klineCount, timeframeCounts)
		if err != nil {
			// If getting data for a coin fails, log but continue
			fmt.Printf("⚠️  Failed to get market data for %s: %v\n", coin.Symbol, err)
			continue
		}
		marketDataMap[coin.Symbol] = data
	}
	needBTCPreview := (req.Config.CoinSource.AI500FunnelEnabled && req.Config.CoinSource.AI500FunnelBTCRegimeGate) ||
		(req.Config.CoinSource.IsAI500FunnelMode() && req.Config.CoinSource.FunnelStage2Gates.EffectiveBTCFlashValve())
	if needBTCPreview {
		if _, hasBTC := marketDataMap["BTCUSDT"]; !hasBTC {
			if data, err := testRunMarketDataFetcher("BTCUSDT", timeframes, primaryTimeframe, klineCount, timeframeCounts); err == nil && data != nil {
				marketDataMap["BTCUSDT"] = data
			}
		}
	}

	// Fetch OI ranking data (market-wide position changes)
	oiRankingData := engine.FetchOIRankingData()

	// Fetch NetFlow ranking data (market-wide fund flow)
	netFlowRankingData := engine.FetchNetFlowRankingData()

	// Fetch Price ranking data (market-wide gainers/losers)
	priceRankingData := engine.FetchPriceRankingData()

	// Build real context (for generating User Prompt)
	testContext := &kernel.Context{
		CurrentTime:    time.Now().UTC().Format("2006-01-02 15:04:05 UTC"),
		RuntimeMinutes: 0,
		CallCount:      1,
		Account: kernel.AccountInfo{
			TotalEquity:      1000.0,
			AvailableBalance: 1000.0,
			UnrealizedPnL:    0,
			TotalPnL:         0,
			TotalPnLPct:      0,
			MarginUsed:       0,
			MarginUsedPct:    0,
			PositionCount:    0,
		},
		Positions:          []kernel.PositionInfo{},
		CandidateCoins:     candidates,
		PromptVariant:      req.PromptVariant,
		MarketDataMap:      marketDataMap,
		Timeframes:         timeframes,
		OIRankingData:      oiRankingData,
		NetFlowRankingData: netFlowRankingData,
		PriceRankingData:   priceRankingData,
	}

	// Run dry-run P47 H1 / Multi-Route / Stage-2 finalization on the ephemeral
	// engine (kv = nil) so Studio previews render real 1h ATR, StopLoss, and 1R
	// geometry without mutating live cooldowns.
	engine.FinalizePreviewCandidates(testContext)

	if len(testContext.QuantDataMap) == 0 {
		symbols := make([]string, 0, len(testContext.CandidateCoins))
		for _, cand := range testContext.CandidateCoins {
			symbols = append(symbols, cand.Symbol)
		}
		testContext.QuantDataMap = engine.FetchQuantDataBatch(symbols)
	}

	// Build System Prompt
	systemPrompt := engine.BuildSystemPrompt(1000.0, req.PromptVariant)

	// Build User Prompt (using real market data)
	userPrompt := engine.BuildUserPrompt(testContext)

	// If requesting real AI call
	if req.RunRealAI && req.AIModelID != "" {
		aiResponse, aiErr := s.runRealAITest(userID, req.AIModelID, systemPrompt, userPrompt)
		if aiErr != nil {
			c.JSON(http.StatusOK, gin.H{
				"system_prompt":   systemPrompt,
				"user_prompt":     userPrompt,
				"candidate_count": len(testContext.CandidateCoins),
				"candidates":      testContext.CandidateCoins,
				"prompt_variant":  req.PromptVariant,
				"ai_response":     fmt.Sprintf("❌ AI call failed: %s", aiErr.Error()),
				"ai_error":        aiErr.Error(),
				"note":            "AI call error",
			})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"system_prompt":   systemPrompt,
			"user_prompt":     userPrompt,
			"candidate_count": len(testContext.CandidateCoins),
			"candidates":      testContext.CandidateCoins,
			"prompt_variant":  req.PromptVariant,
			"ai_response":     aiResponse,
			"note":            "✅ Real AI test run successful",
		})
		return
	}

	// Return result (without actually calling AI, only return built prompt)
	c.JSON(http.StatusOK, gin.H{
		"system_prompt":   systemPrompt,
		"user_prompt":     userPrompt,
		"candidate_count": len(testContext.CandidateCoins),
		"candidates":      testContext.CandidateCoins,
		"prompt_variant":  req.PromptVariant,
		"ai_response":     "Please select an AI model and click 'Run Test' to perform real AI analysis.",
		"note":            "AI model not selected or real AI call not enabled",
	})
}

// runRealAITest Execute real AI test call
func (s *Server) runRealAITest(userID, modelID, systemPrompt, userPrompt string) (string, error) {
	// Get AI model configuration
	model, err := s.store.AIModel().Get(userID, modelID)
	if err != nil {
		return "", fmt.Errorf("failed to get AI model: %w", err)
	}

	if !model.Enabled {
		return "", fmt.Errorf("AI model %s is not enabled", model.Name)
	}

	if model.APIKey == "" {
		return "", fmt.Errorf("AI model %s is missing API Key", model.Name)
	}

	// Create AI client via registry
	provider := model.Provider
	apiKey := string(model.APIKey)

	aiClient := mcp.NewAIClientByProvider(provider)
	if aiClient == nil {
		aiClient = mcp.NewClient()
	}

	aiClient.SetAPIKey(apiKey, model.CustomAPIURL, model.CustomModelName)

	// Call AI API
	response, err := aiClient.CallWithMessages(systemPrompt, userPrompt)
	if err != nil {
		return "", fmt.Errorf("AI API call failed: %w", err)
	}

	return response, nil
}
