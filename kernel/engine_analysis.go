package kernel

import (
	"encoding/json"
	"fmt"
	"nofx/logger"
	"nofx/market"
	"nofx/mcp"
	"nofx/safe"
	"nofx/store"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Pre-compiled regular expressions (performance optimization)
// ============================================================================

var (
	// Safe regex: precisely match ```json code blocks
	reJSONFence = regexp.MustCompile(`(?is)` + "```json\\s*(\\[\\s*\\{.*?\\}\\s*\\])\\s*```")
	// P38: fenced empty decision array (reJSONFence requires ≥1 object).
	reJSONFenceEmpty = regexp.MustCompile(`(?is)` + "```json\\s*\\[\\s*\\]\\s*```")
	reJSONArray      = regexp.MustCompile(`(?is)\[\s*\{.*?\}\s*\]`)
	reArrayHead      = regexp.MustCompile(`^\[\s*\{`)
	reArrayOpenSpace = regexp.MustCompile(`^\[\s+\{`)
	reInvisibleRunes = regexp.MustCompile("[\u200B\u200C\u200D\uFEFF]")

	// XML tag extraction (supports any characters in reasoning chain)
	reReasoningTag = regexp.MustCompile(`(?s)<reasoning>(.*?)</reasoning>`)
	reDecisionTag  = regexp.MustCompile(`(?s)<decision>(.*?)</decision>`)
)

// ============================================================================
// Entry Functions - Main API
// ============================================================================

// usageTracker is implemented by mcp clients that record per-call token
// usage on the instance (mcp.Client.RecordUsage). Kept as an optional
// interface so test doubles and third-party AIClient implementations are
// not forced to implement it.
type usageTracker interface {
	LastUsage() *mcp.TokenUsage
}

// applyCallUsage copies the token usage the client recorded for its most
// recent call into the decision. No-op when the client does not track
// usage or reported none.
func applyCallUsage(decision *FullDecision, mcpClient mcp.AIClient) {
	if decision == nil || mcpClient == nil {
		return
	}
	tracker, ok := mcpClient.(usageTracker)
	if !ok {
		return
	}
	usage := tracker.LastUsage()
	if usage == nil {
		return
	}
	decision.InputTokens = usage.PromptTokens
	decision.OutputTokens = usage.CompletionTokens
	decision.TotalTokens = usage.TotalTokens
	if decision.TotalTokens == 0 {
		decision.TotalTokens = decision.InputTokens + decision.OutputTokens
	}
}

// FinalizePreviewCandidates runs post-fetch candidate finalization (Multi-Route
// arbitration, P47 H1 1h ATR/SL resolution, or P46 Stage-2 funnel + quant
// enrichment) for dry-run previews without touching live cooldown persistence.
func (e *StrategyEngine) FinalizePreviewCandidates(ctx *Context) {
	if ctx == nil || e == nil || e.config == nil {
		return
	}
	pruneCandidateCoinsWithoutMarketData(ctx)
	if e.config.CoinSource.MultiRouteEnabled {
		finalizeMultiRouteCandidates(ctx, e)
		return
	}
	if e.config.CoinSource.P47H1Enabled {
		finalizeP47H1Candidates(ctx, e)
		return
	}
	applyShadowSupplementDriftGate(ctx, e)
	if e.config.CoinSource.IsAI500FunnelMode() {
		applyAI500Stage2Funnel(ctx, e)
	} else {
		applyP46Stage2Funnel(ctx, e)
	}
	populateFunnelQuantData(ctx, e)
}

// GetFullDecision gets AI's complete trading decision (batch analysis of all coins and positions)
// Uses default strategy configuration - for production use GetFullDecisionWithStrategy with explicit config
func GetFullDecision(ctx *Context, mcpClient mcp.AIClient) (*FullDecision, error) {
	defaultConfig := store.GetDefaultStrategyConfig("en")
	engine := NewStrategyEngine(&defaultConfig)
	return GetFullDecisionWithStrategy(ctx, mcpClient, engine, "")
}

// GetFullDecisionWithStrategy uses StrategyEngine to get AI decision (unified prompt generation)
func GetFullDecisionWithStrategy(ctx *Context, mcpClient mcp.AIClient, engine *StrategyEngine, variant string) (*FullDecision, error) {
	if ctx == nil {
		return nil, fmt.Errorf("context is nil")
	}
	if engine == nil {
		defaultConfig := store.GetDefaultStrategyConfig("en")
		engine = NewStrategyEngine(&defaultConfig)
	}

	// Clamp strategy limits to prevent token overflow
	engineConfig := engine.GetConfig()
	engineConfig.ClampLimits()

	// Token estimation check — block if exceeding the specific model's context limit
	estimate := engineConfig.EstimateTokens()

	// Determine context limit for the specific model being used
	contextLimit := 131072 // safe default (strictest common limit)
	var providerName string
	if embedder, ok := mcpClient.(mcp.ClientEmbedder); ok {
		base := embedder.BaseClient()
		providerName = base.Provider
		contextLimit = store.GetContextLimitForClient(base.Provider, base.Model)
	}

	if estimate.Total > contextLimit {
		logger.Errorf("🚫 Token estimate %d exceeds %s context limit %d — blocking analysis",
			estimate.Total, providerName, contextLimit)
		return nil, fmt.Errorf("estimated %d tokens exceeds model context limit of %d; reduce coins, timeframes, or K-line count",
			estimate.Total, contextLimit)
	}
	if estimate.Total*100/contextLimit >= 80 {
		logger.Infof("⚠️  Token estimate %d — approaching %s context limit %d",
			estimate.Total, providerName, contextLimit)
	}

	// 1. Fetch market data using strategy config
	if len(ctx.MarketDataMap) == 0 {
		if err := fetchMarketDataWithStrategy(ctx, engine); err != nil {
			return nil, fmt.Errorf("failed to fetch market data: %w", err)
		}
	}
	pruneCandidateCoinsWithoutMarketData(ctx)
	var directNoVetoRoutes []RouteSignal
	if engineConfig.CoinSource.MultiRouteEnabled {
		finalizeMultiRouteCandidates(ctx, engine)
		openPosSyms := make(map[string]bool, len(ctx.Positions))
		for _, pos := range ctx.Positions {
			openPosSyms[market.Normalize(pos.Symbol)] = true
		}
		needLLMVeto := 0
		for _, coin := range ctx.CandidateCoins {
			if openPosSyms[market.Normalize(coin.Symbol)] || coin.Route == nil {
				continue
			}
			if strings.EqualFold(coin.Route.VetoMode, store.RouteVetoModeNone) {
				directNoVetoRoutes = append(directNoVetoRoutes, *coin.Route.Clone())
			} else {
				needLLMVeto++
			}
		}
		if needLLMVeto == 0 && len(directNoVetoRoutes) == 0 {
			logger.Infof("ℹ️ [MultiRoute] No actionable routed candidates this cycle — skipping AI call")
			return &FullDecision{
				CoTTrace:   "Cycle skipped: no actionable multi-route candidates this cycle, and open positions are managed mechanically.",
				Decisions:  []Decision{},
				Timestamp:  time.Now(),
				Skipped:    true,
				SkipReason: "no_multi_route_candidates",
			}, nil
		}
		if needLLMVeto == 0 && len(directNoVetoRoutes) > 0 {
			return buildDeterministicNoVetoDecision(ctx, engine, directNoVetoRoutes), nil
		}
	} else if engineConfig.CoinSource.P47H1Enabled {
		finalizeP47H1Candidates(ctx, engine)
		if engineConfig.RiskControl.P47ExitMode {
			openPosSyms := make(map[string]bool, len(ctx.Positions))
			for _, pos := range ctx.Positions {
				openPosSyms[market.Normalize(pos.Symbol)] = true
			}
			actionableH1 := 0
			for _, coin := range ctx.CandidateCoins {
				if !openPosSyms[market.Normalize(coin.Symbol)] {
					actionableH1++
				}
			}
			if actionableH1 == 0 {
				logger.Infof("ℹ️ [P47-H1] No actionable H1 candidates to veto (open positions managed mechanically by P47 exit mode) — skipping AI call this cycle")
				return &FullDecision{
					CoTTrace:   "Cycle skipped: no actionable P47 H1 candidates this cycle, and open positions are managed mechanically by P47 right-tail exit mode.",
					Decisions:  []Decision{},
					Timestamp:  time.Now(),
					Skipped:    true,
					SkipReason: "no_p47_h1_candidates",
				}, nil
			}
		}
	} else {
		// Scheme C*: decision-time freshness & R-drift gate on shadow supplement candidates.
		applyShadowSupplementDriftGate(ctx, engine)
		if engineConfig.CoinSource.IsAI500FunnelMode() {
			// Revised AI500 Stage 2: 5 deterministic gates/side + soft bonuses + regime/mixed caps.
			applyAI500Stage2Funnel(ctx, engine)
		} else {
			// P46-2: Stage 2 pre-LLM structural, RoomATR, and BTC regime funnel.
			applyP46Stage2Funnel(ctx, engine)
		}
		populateFunnelQuantData(ctx, engine)
	}

	// P38: nothing to decide — every candidate was dropped by the
	// market-data/OI filters and there are no open positions to
	// manage. Skip the AI call entirely; the cycle still records as
	// a success with the reason in the CoT trace. (Production burned
	// 5 such calls in 32 cycles, 2 of which surfaced as spurious
	// parse failures.)
	if len(ctx.CandidateCoins) == 0 && len(ctx.Positions) == 0 {
		logger.Infof("ℹ️ No candidates after market-data/OI filters and no open positions — skipping AI call this cycle")
		return &FullDecision{
			CoTTrace:   "Cycle skipped: no candidates remained after market-data fetch and OI/liquidity filters, and there are no open positions to manage.",
			Decisions:  []Decision{},
			Timestamp:  time.Now(),
			Skipped:    true,
			SkipReason: "no_candidates_after_filters",
		}, nil
	}

	// Ensure OITopDataMap is initialized
	if ctx.OITopDataMap == nil {
		ctx.OITopDataMap = make(map[string]*OITopData)
		oiPositions, err := engine.board.GetOITopPositions()
		if err == nil {
			for _, pos := range oiPositions {
				ctx.OITopDataMap[pos.Symbol] = &OITopData{
					Rank:              pos.Rank,
					OIDeltaPercent:    pos.OIDeltaPercent,
					OIDeltaValue:      pos.OIDeltaValue,
					PriceDeltaPercent: pos.PriceDeltaPercent,
				}
			}
		}
	}

	// 2. Build System Prompt using strategy engine
	riskConfig := engine.GetRiskControlConfig()
	systemPrompt := engine.BuildSystemPrompt(ctx.Account.TotalEquity, variant)

	// 3. Build User Prompt using strategy engine
	userPrompt := engine.BuildUserPrompt(ctx)

	// 4. Call AI API
	aiCallStart := time.Now()
	aiResponse, err := mcpClient.CallWithMessages(systemPrompt, userPrompt)
	aiCallDuration := time.Since(aiCallStart)
	if err != nil {
		return nil, fmt.Errorf("AI API call failed: %w", err)
	}

	// 5. Parse AI response. Validation gates that need a market price
	// (risk/reward, P32/#1) read it from the market-data context just
	// fetched for this cycle — the same data the model saw.
	priceOf := func(symbol string) (float64, bool) {
		if data, ok := ctx.MarketDataMap[symbol]; ok && data != nil && data.CurrentPrice > 0 {
			return data.CurrentPrice, true
		}
		if normalized := market.Normalize(symbol); normalized != symbol {
			if data, ok := ctx.MarketDataMap[normalized]; ok && data != nil && data.CurrentPrice > 0 {
				return data.CurrentPrice, true
			}
		}
		return 0, false
	}
	// P42: the execution guards verify against the same computed
	// checks the prompt printed for this cycle. P42.2: resolved through
	// the shared helper so fetch, prompt and guards cannot diverge.
	primaryTF := resolvePrimaryTimeframe(engine.GetConfig().Indicators.Klines)
	checksOf := func(symbol string) *primaryChecks {
		if data, ok := ctx.MarketDataMap[symbol]; ok && data != nil {
			return computePrimaryChecks(data, primaryTF)
		}
		if normalized := market.Normalize(symbol); normalized != symbol {
			if data, ok := ctx.MarketDataMap[normalized]; ok && data != nil {
				return computePrimaryChecks(data, primaryTF)
			}
		}
		return nil
	}
	marketDataOf := func(symbol string) *market.Data {
		if data, ok := ctx.MarketDataMap[symbol]; ok && data != nil {
			return data
		}
		if normalized := market.Normalize(symbol); normalized != symbol {
			if data, ok := ctx.MarketDataMap[normalized]; ok && data != nil {
				return data
			}
		}
		return nil
	}
	// P43: screener metadata (board side, pattern tags) for the H1
	// gate, from the same candidate list the prompt rendered.
	candidateMetaOf := func(symbol string) (candidateMeta, bool) {
		for _, coin := range ctx.CandidateCoins {
			if coin.Symbol == symbol || market.Normalize(coin.Symbol) == market.Normalize(symbol) {
				return candidateMeta{BoardSide: coin.BoardSide, PatternTags: coin.PatternTags}, true
			}
		}
		return candidateMeta{}, false
	}
	openPosSymbols := make(map[string]bool, len(ctx.Positions))
	for _, pos := range ctx.Positions {
		if trimmed := strings.TrimSpace(pos.Symbol); trimmed != "" {
			openPosSymbols[market.Normalize(trimmed)] = true
		}
	}
	var p47Cands []P47H1Candidate
	var p47CandLookup func(string) (*P47H1Candidate, bool)
	if engineConfig.CoinSource.P47H1Enabled && !engineConfig.CoinSource.MultiRouteEnabled {
		p47BySym := make(map[string]*P47H1Candidate, len(ctx.CandidateCoins))
		for i := range ctx.CandidateCoins {
			if ctx.CandidateCoins[i].P47H1 != nil {
				cp := *ctx.CandidateCoins[i].P47H1
				normSym := market.Normalize(cp.Symbol)
				if openPosSymbols[normSym] {
					continue
				}
				p47Cands = append(p47Cands, cp)
				p47BySym[normSym] = &cp
			}
		}
		p47CandLookup = func(symbol string) (*P47H1Candidate, bool) {
			c, ok := p47BySym[market.Normalize(symbol)]
			return c, ok
		}
	}
	var routeCands []RouteSignal
	var routeCandLookup func(string) (*RouteSignal, bool)
	if engineConfig.CoinSource.MultiRouteEnabled {
		routeBySym := make(map[string]*RouteSignal, len(ctx.CandidateCoins))
		for i := range ctx.CandidateCoins {
			if ctx.CandidateCoins[i].Route != nil {
				cp := *ctx.CandidateCoins[i].Route.Clone()
				normSym := market.Normalize(cp.Symbol)
				if openPosSymbols[normSym] {
					continue
				}
				routeBySym[normSym] = &cp
				if !strings.EqualFold(cp.VetoMode, store.RouteVetoModeNone) {
					routeCands = append(routeCands, cp)
				}
			}
		}
		routeCandLookup = func(symbol string) (*RouteSignal, bool) {
			c, ok := routeBySym[market.Normalize(symbol)]
			return c, ok
		}
	}
	gates := decisionGateParams{
		minRiskRewardRatio:    riskConfig.MinRiskRewardRatio,
		minPositionSize:       riskConfig.MinPositionSize,
		minConfidence:         riskConfig.MinConfidence,
		minCodeConfidence:     riskConfig.MinCodeConfidence,
		relaxAlignment1hOnly:  riskConfig.RelaxAlignment1hOnly,
		priceOf:               priceOf,
		maxRiskPerTradePct:    riskConfig.MaxRiskPerTradePct,
		minStopATRMultiple:    riskConfig.MinStopATRMultiple,
		requireStructuralStop: riskConfig.RequireStructuralStop,
		guardPricingMode:      riskConfig.GuardPricingMode,
		checksOf:              checksOf,
		marketDataOf:          marketDataOf,
		p43HardGates:          riskConfig.P43HardGates,
		candidateMetaOf:       candidateMetaOf,
		p47H1Mode:             engineConfig.CoinSource.P47H1Enabled && !engineConfig.CoinSource.MultiRouteEnabled,
		p47ExitMode:           riskConfig.P47ExitMode,
		p47H1Candidates:       p47Cands,
		p47H1CandidateOf:      p47CandLookup,
		symmetricShortGates:   riskConfig.SymmetricShortGates,
		ai500FunnelV2:         engineConfig.CoinSource.IsAI500FunnelMode(),
		routeMode:             engineConfig.CoinSource.MultiRouteEnabled,
		routeCandidates:       routeCands,
		routeCandidateOf:      routeCandLookup,
	}
	decision, err := parseFullDecisionResponse(
		aiResponse,
		ctx.Account.TotalEquity,
		riskConfig.BTCETHMaxLeverage,
		riskConfig.AltcoinMaxLeverage,
		riskConfig.BTCETHMaxPositionValueRatio,
		riskConfig.AltcoinMaxPositionValueRatio,
		gates,
	)

	// Append any deterministic veto_mode="none" routed candidates that ran in a
	// mixed cycle alongside pure_veto candidates (§5.3 #3).
	if decision != nil && len(directNoVetoRoutes) > 0 {
		noVetoFull := buildDeterministicNoVetoDecision(ctx, engine, directNoVetoRoutes)
		decision.Decisions = append(decision.Decisions, noVetoFull.Decisions...)
		decision.DroppedDecisions = append(decision.DroppedDecisions, noVetoFull.DroppedDecisions...)
		decision.ValidationNotes = append(decision.ValidationNotes, noVetoFull.ValidationNotes...)
	}

	if decision != nil {
		decision.Timestamp = time.Now()
		decision.SystemPrompt = systemPrompt
		decision.UserPrompt = userPrompt
		decision.AIRequestDurationMs = aiCallDuration.Milliseconds()
		decision.RawResponse = aiResponse
		applyCallUsage(decision, mcpClient)
	}

	if err != nil {
		return decision, fmt.Errorf("failed to parse AI response: %w", err)
	}

	return decision, nil
}

// ============================================================================
// Market Data Fetching
// ============================================================================

// maxConcurrentMarketFetches bounds parallel multi-timeframe Kline fetches
// in fetchMarketDataWithStrategy (P46-1), cutting cycle data-collection latency
// while staying well within exchange public rate limits.
const maxConcurrentMarketFetches = 6

// fetchMarketDataFunc is indirection for unit tests; defaults to live fetcher.
var fetchMarketDataFunc = market.GetWithTimeframeCountsForExchange

// fetchMarketDataWithStrategy fetches market data using strategy config (multiple timeframes)
func fetchMarketDataWithStrategy(ctx *Context, engine *StrategyEngine) error {
	config := engine.GetConfig()
	ctx.MarketDataMap = make(map[string]*market.Data)

	timeframes := config.Indicators.Klines.SelectedTimeframes
	primaryTimeframe := config.Indicators.Klines.PrimaryTimeframe
	klineCount := config.Indicators.Klines.PrimaryCount
	timeframeCounts := config.Indicators.Klines.TimeframeCounts

	// Compatible with old configuration
	if len(timeframes) == 0 {
		if primaryTimeframe != "" {
			timeframes = append(timeframes, primaryTimeframe)
		} else {
			timeframes = append(timeframes, "3m")
		}
		if config.Indicators.Klines.LongerTimeframe != "" {
			timeframes = append(timeframes, config.Indicators.Klines.LongerTimeframe)
		}
	}
	primaryTimeframe = resolvePrimaryTimeframe(config.Indicators.Klines)
	if config.CoinSource.P47H1Enabled || config.CoinSource.MultiRouteEnabled {
		has1h := false
		for _, tf := range timeframes {
			if tf == "1h" {
				has1h = true
				break
			}
		}
		if !has1h {
			timeframes = append(append([]string(nil), timeframes...), "1h")
		}
	}
	if config.CoinSource.IsAI500FunnelMode() {
		timeframes = append([]string(nil), timeframes...)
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

	logger.Infof("📊 Strategy timeframes: %v, Primary: %s, Kline count: %d", timeframes, primaryTimeframe, klineCount)

	// Build deduplicated fetch worklist: positions first, then candidates.
	// Track both isPosition and isCandidate so an overlapping symbol that
	// fails fetch retries once and records "market_data_fetch_failed" (F-02).
	type fetchJob struct {
		symbol      string
		isPosition  bool
		isCandidate bool
	}
	positionSymbols := make(map[string]bool, len(ctx.Positions))
	jobIdx := make(map[string]int, len(ctx.Positions)+len(ctx.CandidateCoins)+1)
	jobs := make([]fetchJob, 0, len(ctx.Positions)+len(ctx.CandidateCoins)+1)

	for _, pos := range ctx.Positions {
		positionSymbols[pos.Symbol] = true
		if idx, exists := jobIdx[pos.Symbol]; exists {
			jobs[idx].isPosition = true
		} else {
			jobIdx[pos.Symbol] = len(jobs)
			jobs = append(jobs, fetchJob{symbol: pos.Symbol, isPosition: true})
		}
	}
	for _, coin := range ctx.CandidateCoins {
		if idx, exists := jobIdx[coin.Symbol]; exists {
			jobs[idx].isCandidate = true
		} else {
			jobIdx[coin.Symbol] = len(jobs)
			jobs = append(jobs, fetchJob{symbol: coin.Symbol, isCandidate: true})
		}
	}
	// P46-2 / AI500 Funnel V2: ensure BTCUSDT is fetched when the BTC regime or 15m flash valve is active.
	needBTC := (config.CoinSource.AI500FunnelEnabled && config.CoinSource.AI500FunnelBTCRegimeGate) ||
		(config.CoinSource.IsAI500FunnelMode() && config.CoinSource.FunnelStage2Gates.EffectiveBTCFlashValve())
	if needBTC {
		if _, exists := jobIdx["BTCUSDT"]; !exists {
			jobIdx["BTCUSDT"] = len(jobs)
			jobs = append(jobs, fetchJob{symbol: "BTCUSDT"})
		}
	}

	// P46-1 / F-02: bounded concurrent multi-timeframe fetch wrapped in safe.Must
	// so any upstream parsing panic becomes a per-symbol fetch error rather than
	// crashing the server process.
	type fetchRes struct {
		data *market.Data
		err  error
	}
	results := make([]fetchRes, len(jobs))
	sem := make(chan struct{}, maxConcurrentMarketFetches)
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func(idx int, jb fetchJob) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			fetchOnce := func() (*market.Data, error) {
				var d *market.Data
				var e error
				if pErr := safe.Must(func() {
					d, e = fetchMarketDataFunc(jb.symbol, timeframes, primaryTimeframe, klineCount, timeframeCounts, ctx.Exchange)
				}); pErr != nil {
					logger.Errorf("🔥 [P46] recovered panic fetching market data for %s: %v", jb.symbol, pErr)
					return nil, pErr
				}
				return d, e
			}

			data, err := fetchOnce()
			if err != nil && jb.isPosition && jb.isCandidate {
				// Overlap parity with d36fea6d: a symbol in both Positions and
				// CandidateCoins gets one retry for the candidate slot.
				logger.Infof("⚠️  Failed to fetch market data for position %s: %v — retrying for candidate slot", jb.symbol, err)
				data, err = fetchOnce()
			}
			results[idx] = fetchRes{data: data, err: err}
		}(i, job)
	}
	wg.Wait()

	// P39 / F-09: fetch-stage backstop for the OI value floor. Uses the exact
	// same effective floor as Stage 1 ($8M when AI500FunnelEnabled is true and
	// MinOIValueUSD is unset, $5M otherwise) so non-OI-sampled (#81+) symbols
	// exempted in Stage 1 are verified against the identical threshold here.
	oiFloorUSD := ai500SelectionParams(config.CoinSource).EffectiveMinOIValueUSD()
	// P47 H1 universe rule is strictly 24h quote volume >= $10M (locked by
	// pre-registration; p47_screen.py applies no OI floor to H1). Honor an
	// explicit user AI500MinOIValueUSD override if set, otherwise exempt H1
	// candidates from the AI500 $5M default OI backstop.
	if (config.CoinSource.P47H1Enabled || config.CoinSource.MultiRouteEnabled) && config.CoinSource.AI500MinOIValueUSD == nil {
		oiFloorUSD = 0
	}

	// Apply results deterministically in worklist order.
	for i, job := range jobs {
		res := results[i]
		if res.err != nil {
			if job.isPosition {
				logger.Infof("⚠️  Failed to fetch market data for position %s: %v", job.symbol, res.err)
			}
			if job.isCandidate {
				logger.Infof("⚠️  Failed to fetch market data for %s: %v", job.symbol, res.err)
				recordCandidateDrop(ctx, job.symbol, "market_data_fetch_failed")
			}
			if !job.isPosition && !job.isCandidate {
				logger.Infof("⚠️  Failed to fetch auxiliary BTC regime data (%s): %v", job.symbol, res.err)
			}
			continue
		}
		if job.isCandidate && skipLowOpenInterest(job.symbol, res.data, positionSymbols[job.symbol], oiFloorUSD) {
			recordCandidateDrop(ctx, job.symbol, "oi_below_threshold")
			continue
		}
		ctx.MarketDataMap[job.symbol] = res.data
	}

	logger.Infof("📊 Successfully fetched multi-timeframe market data for %d coins", len(ctx.MarketDataMap))
	return nil
}

// Missing OI must not empty the candidate list; a measured zero remains low OI.
// Existing positions and xyz assets retain their existing exemptions.
// floorUSD is the strategy's resolved OI value floor (P39; <= 0 disables
// the check). Before P39 the threshold was a hard-coded $15M here.
func skipLowOpenInterest(symbol string, data *market.Data, existingPosition bool, floorUSD float64) bool {
	if floorUSD <= 0 || existingPosition || market.IsXyzDexAsset(symbol) {
		return false
	}
	if data.OpenInterest == nil {
		logger.Infof("%s open interest unavailable; OI liquidity filter not evaluated", symbol)
		return false
	}
	if data.CurrentPrice > 0 {
		oiValueInMillions := data.OpenInterest.Latest * data.CurrentPrice / 1_000_000
		if oiValueInMillions < floorUSD/1_000_000 {
			logger.Infof("%s OI value too low (%.2fM USD < %.1fM), skipping coin",
				symbol, oiValueInMillions, floorUSD/1_000_000)
			return true
		}
	}
	return false
}

// recordCandidateDrop notes why a screener candidate will not reach
// the AI prompt (P38). First reason wins: the fetch-stage reasons are
// more specific than the prune-stage one.
func recordCandidateDrop(ctx *Context, symbol, reason string) {
	if ctx == nil {
		return
	}
	if ctx.CandidateDrops == nil {
		ctx.CandidateDrops = make(map[string]string)
	}
	if _, exists := ctx.CandidateDrops[symbol]; !exists {
		ctx.CandidateDrops[symbol] = reason
	}
}

func pruneCandidateCoinsWithoutMarketData(ctx *Context) {
	// P40: the guard must be a nil check, not a length check.
	// fetchMarketDataWithStrategy always allocates the map before
	// filling it, so an EMPTY but non-nil map is precisely the
	// 0-survivor case (every candidate dropped by the fetch/OI
	// filters): pruning must still run so CandidateCoins empties,
	// the P38 skip can fire, and drop reasons get recorded. The old
	// length guard short-circuited exactly that case.
	if ctx == nil || len(ctx.CandidateCoins) == 0 || ctx.MarketDataMap == nil {
		return
	}
	kept := make([]CandidateCoin, 0, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		if _, ok := ctx.MarketDataMap[coin.Symbol]; ok {
			kept = append(kept, coin)
			continue
		}
		logger.Infof("⚠️  Skipping candidate %s in AI prompt: no valid market/K-line data", coin.Symbol)
		recordCandidateDrop(ctx, coin.Symbol, "no_market_data")
	}
	ctx.CandidateCoins = kept
}

// ============================================================================
// AI Response Parsing
// ============================================================================

func parseFullDecisionResponse(aiResponse string, accountEquity float64, btcEthLeverage, altcoinLeverage int, btcEthPosRatio, altcoinPosRatio float64, gates decisionGateParams) (*FullDecision, error) {
	cotTrace := extractCoTTrace(aiResponse)

	decisions, err := extractDecisions(aiResponse)
	if err != nil {
		return &FullDecision{
			CoTTrace:  cotTrace,
			Decisions: []Decision{},
		}, fmt.Errorf("failed to extract decisions: %w", err)
	}

	// P32/#10: validation is per-decision. Previously the first invalid
	// decision failed the whole batch — one bad open silently cancelled
	// valid risk-reducing closes returned in the same response. Now
	// valid decisions proceed and invalid ones are dropped with their
	// reasons logged.
	kept := make([]Decision, 0, len(decisions))
	var dropped []DroppedDecision
	var vetoed []DroppedDecision
	var notes []string
	seenH1Symbols := make(map[string]bool)
	seenRouteSymbols := make(map[string]bool)

	// P1-T4: Strict per-symbol batch deduplication before validation.
	symGroups := make(map[string][]int)
	var symOrder []string
	for i := range decisions {
		rawSym := strings.TrimSpace(decisions[i].Symbol)
		if rawSym == "" {
			continue
		}
		normSym := market.Normalize(rawSym)
		if normSym == "" {
			continue
		}
		if _, exists := symGroups[normSym]; !exists {
			symOrder = append(symOrder, normSym)
		}
		symGroups[normSym] = append(symGroups[normSym], i)
	}

	skipIdx := make(map[int]bool)
	if gates.routeMode || gates.p47H1Mode {
		const dupVetoReason = "duplicate symbol in LLM batch; fail-closed to veto"
		for _, normSym := range symOrder {
			idxs := symGroups[normSym]
			if len(idxs) <= 1 {
				continue
			}
			for _, idx := range idxs {
				skipIdx[idx] = true
			}
			if gates.routeMode {
				var rcand *RouteSignal
				if gates.routeCandidateOf != nil {
					if c, ok := gates.routeCandidateOf(normSym); ok && c != nil {
						rcand = c
					} else if c, ok := gates.routeCandidateOf(decisions[idxs[0]].Symbol); ok && c != nil {
						rcand = c
					}
				}
				if rcand != nil {
					seenRouteSymbols[rcand.Symbol] = true
					seenRouteSymbols[normSym] = true
					logger.Infof("🚫 [MultiRoute VETO] %s (%s/%s) vetoed by LLM: %s", rcand.Symbol, rcand.BucketID, strings.ToUpper(rcand.Direction), dupVetoReason)
					vetoed = append(vetoed, DroppedDecision{
						Action: "veto_" + rcand.Direction,
						Symbol: rcand.Symbol,
						Reason: dupVetoReason,
					})
					for _, idx := range idxs {
						dropped = append(dropped, DroppedDecision{
							Action:   decisions[idx].Action,
							Proposal: proposalOf(decisions[idx]),
							Symbol:   rcand.Symbol,
							Reason:   dupVetoReason,
						})
					}
					kept = append(kept, Decision{
						Symbol:    rcand.Symbol,
						Action:    "wait",
						Reasoning: dupVetoReason,
					})
				} else {
					for _, idx := range idxs {
						dropped = append(dropped, DroppedDecision{
							Action:   decisions[idx].Action,
							Proposal: proposalOf(decisions[idx]),
							Symbol:   decisions[idx].Symbol,
							Reason:   dupVetoReason,
						})
					}
				}
			} else {
				var cand *P47H1Candidate
				if gates.p47H1CandidateOf != nil {
					if c, ok := gates.p47H1CandidateOf(normSym); ok && c != nil {
						cand = c
					} else if c, ok := gates.p47H1CandidateOf(decisions[idxs[0]].Symbol); ok && c != nil {
						cand = c
					}
				}
				if cand != nil {
					seenH1Symbols[cand.Symbol] = true
					seenH1Symbols[normSym] = true
					logger.Infof("🚫 [P47 VETO] %s (%s) vetoed by LLM: %s", cand.Symbol, strings.ToUpper(cand.Direction), dupVetoReason)
					vetoed = append(vetoed, DroppedDecision{
						Action: "veto_" + cand.Direction,
						Symbol: cand.Symbol,
						Reason: dupVetoReason,
					})
					for _, idx := range idxs {
						dropped = append(dropped, DroppedDecision{
							Action:   decisions[idx].Action,
							Proposal: proposalOf(decisions[idx]),
							Symbol:   cand.Symbol,
							Reason:   dupVetoReason,
						})
					}
					kept = append(kept, Decision{
						Symbol:    cand.Symbol,
						Action:    "wait",
						Reasoning: dupVetoReason,
					})
				} else {
					for _, idx := range idxs {
						dropped = append(dropped, DroppedDecision{
							Action:   decisions[idx].Action,
							Proposal: proposalOf(decisions[idx]),
							Symbol:   decisions[idx].Symbol,
							Reason:   dupVetoReason,
						})
					}
				}
			}
		}
	} else {
		for _, normSym := range symOrder {
			idxs := symGroups[normSym]
			if len(idxs) <= 1 {
				continue
			}
			closeWin := -1
			holdWin := -1
			waitWin := -1
			for _, idx := range idxs {
				act := strings.ToLower(strings.TrimSpace(decisions[idx].Action))
				switch act {
				case "close_long", "close_short":
					if closeWin < 0 {
						closeWin = idx
					}
				case "hold":
					if holdWin < 0 {
						holdWin = idx
					}
				case "wait":
					if waitWin < 0 {
						waitWin = idx
					}
				}
			}
			winner := -1
			if closeWin >= 0 {
				winner = closeWin
			} else if holdWin >= 0 {
				winner = holdWin
			} else if waitWin >= 0 {
				winner = waitWin
			}
			for _, idx := range idxs {
				if idx == winner {
					continue
				}
				skipIdx[idx] = true
				act := strings.ToLower(strings.TrimSpace(decisions[idx].Action))
				reason := "duplicate decision for symbol in LLM batch"
				if act == "open_long" || act == "open_short" || strings.HasPrefix(act, "open_") {
					reason = "duplicate or contradictory open decision for symbol in LLM batch"
				} else if closeWin >= 0 {
					reason = "superseded by risk-reducing close decision for same symbol in LLM batch"
				}
				dropped = append(dropped, DroppedDecision{
					Action:   decisions[idx].Action,
					Proposal: proposalOf(decisions[idx]),
					Symbol:   decisions[idx].Symbol,
					Reason:   reason,
				})
			}
		}
	}

	for i := range decisions {
		if skipIdx[i] {
			continue
		}
		d := decisions[i]
		if gates.routeMode && gates.routeCandidateOf != nil {
			if rcand, ok := gates.routeCandidateOf(d.Symbol); ok && rcand != nil {
				seenRouteSymbols[rcand.Symbol] = true
				switch strings.ToUpper(strings.TrimSpace(d.Action)) {
				case "PASS":
					if strings.EqualFold(rcand.Direction, "short") {
						d.Action = "open_short"
					} else {
						d.Action = "open_long"
					}
				case "VETO":
					d.Action = "wait"
				}
				if d.Action == "wait" || d.Action == "hold" {
					reason := strings.TrimSpace(d.Reasoning)
					if reason == "" {
						reason = "LLM emitted " + d.Action + " (anomaly veto)"
					}
					logger.Infof("🚫 [MultiRoute VETO] %s (%s/%s) vetoed by LLM: %s", rcand.Symbol, rcand.BucketID, strings.ToUpper(rcand.Direction), reason)
					vetoed = append(vetoed, DroppedDecision{
						Action:   "veto_" + rcand.Direction,
						Symbol:   rcand.Symbol,
						Reason:   reason,
						Proposal: proposalOf(decisions[i]),
					})
				}
			}
		} else if gates.p47H1Mode && gates.p47H1CandidateOf != nil {
			if cand, ok := gates.p47H1CandidateOf(d.Symbol); ok && cand != nil {
				seenH1Symbols[cand.Symbol] = true
				switch strings.ToUpper(strings.TrimSpace(d.Action)) {
				case "PASS":
					if strings.EqualFold(cand.Direction, "short") {
						d.Action = "open_short"
					} else {
						d.Action = "open_long"
					}
				case "VETO":
					d.Action = "wait"
				}
				if d.Action == "wait" || d.Action == "hold" {
					reason := strings.TrimSpace(d.Reasoning)
					if reason == "" {
						reason = "LLM emitted " + d.Action + " (anomaly veto)"
					}
					logger.Infof("🚫 [P47 VETO] %s (%s) vetoed by LLM: %s", cand.Symbol, strings.ToUpper(cand.Direction), reason)
					vetoed = append(vetoed, DroppedDecision{
						Action:   "veto_" + cand.Direction,
						Symbol:   cand.Symbol,
						Reason:   reason,
						Proposal: proposalOf(decisions[i]),
					})
				}
			}
		}
		orig := d
		if err := validateDecision(&d, accountEquity, btcEthLeverage, altcoinLeverage, btcEthPosRatio, altcoinPosRatio, gates); err != nil {
			logger.Errorf("⚠️  Dropping invalid AI decision #%d (%s %s): %v", i+1, d.Action, d.Symbol, err)
			// P2-T2 (MF-27): keep the full pre-mutation proposal so the
			// structured dropped_decisions_json preserves what the model
			// actually asked for, while retaining any computed CodeConfidence
			// when rejected by min_code_confidence.
			orig.CodeConfidence = d.CodeConfidence
			dropped = append(dropped, DroppedDecision{Action: d.Action, Symbol: d.Symbol, Reason: err.Error(), Proposal: proposalOf(orig)})
			continue
		}
		if gates.p47H1Mode && (d.Action == "open_long" || d.Action == "open_short") {
			logger.Infof("✅ [P47 PASS] %s (%s) passed LLM anomaly veto (confidence=%d): %s",
				d.Symbol, d.Action, d.Confidence, strings.TrimSpace(d.Reasoning))
		}
		// P42.1: validation may mutate a kept decision (leverage
		// clamp, P42 risk-budget trim). Record the adjustment so
		// the cycle record explains why the executed size differs
		// from the model's raw proposal.
		if d.PositionSizeUSD != orig.PositionSizeUSD || d.Leverage != orig.Leverage {
			notes = append(notes, fmt.Sprintf("%s %s adjusted by kernel validation: size %.2f → %.2f USDT, leverage %d → %d",
				d.Action, d.Symbol, orig.PositionSizeUSD, d.PositionSizeUSD, orig.Leverage, d.Leverage))
		}
		// P42.3: pricing-mode admissions and pricing-basis notes the
		// validator attached to the kept decision.
		notes = append(notes, d.PricingNotes...)
		kept = append(kept, d)
	}
	if gates.routeMode {
		for _, rcand := range gates.routeCandidates {
			if !seenRouteSymbols[rcand.Symbol] {
				reason := "omitted from LLM decision array (implicit anomaly veto)"
				logger.Infof("🚫 [MultiRoute VETO] %s (%s/%s) vetoed by LLM: %s", rcand.Symbol, rcand.BucketID, strings.ToUpper(rcand.Direction), reason)
				vetoed = append(vetoed, DroppedDecision{
					Action: "veto_" + rcand.Direction,
					Symbol: rcand.Symbol,
					Reason: reason,
				})
			}
		}
	} else if gates.p47H1Mode {
		for _, cand := range gates.p47H1Candidates {
			if !seenH1Symbols[cand.Symbol] {
				reason := "omitted from LLM decision array (implicit anomaly veto)"
				logger.Infof("🚫 [P47 VETO] %s (%s) vetoed by LLM: %s", cand.Symbol, strings.ToUpper(cand.Direction), reason)
				vetoed = append(vetoed, DroppedDecision{
					Action: "veto_" + cand.Direction,
					Symbol: cand.Symbol,
					Reason: reason,
				})
			}
		}
	}
	if len(kept) < len(decisions) {
		logger.Warnf("⚠️  AI decision batch: %d of %d decisions dropped by validation", len(decisions)-len(kept), len(decisions))
	}

	return &FullDecision{
		CoTTrace:         cotTrace,
		Decisions:        kept,
		DroppedDecisions: dropped,
		ValidationNotes:  notes,
		VetoedDecisions:  vetoed,
	}, nil
}

// buildDeterministicNoVetoDecision synthesizes validated open decisions for
// routed candidates with veto_mode == "none" without making an LLM call (§5.3 #3).
func buildDeterministicNoVetoDecision(ctx *Context, engine *StrategyEngine, routes []RouteSignal) *FullDecision {
	rc := engine.GetRiskControlConfig()
	routeBySym := make(map[string]*RouteSignal, len(routes))
	for i := range routes {
		cp := *routes[i].Clone()
		routeBySym[market.Normalize(cp.Symbol)] = &cp
	}
	primaryTF := resolvePrimaryTimeframe(engine.GetConfig().Indicators.Klines)
	priceOf := func(symbol string) (float64, bool) {
		if data, ok := ctx.MarketDataMap[market.Normalize(symbol)]; ok && data != nil && data.CurrentPrice > 0 {
			return data.CurrentPrice, true
		}
		return 0, false
	}
	checksOf := func(symbol string) *primaryChecks {
		if data, ok := ctx.MarketDataMap[market.Normalize(symbol)]; ok && data != nil {
			return computePrimaryChecks(data, primaryTF)
		}
		return nil
	}
	marketDataOf := func(symbol string) *market.Data {
		if data, ok := ctx.MarketDataMap[market.Normalize(symbol)]; ok && data != nil {
			return data
		}
		return nil
	}
	gates := decisionGateParams{
		minRiskRewardRatio:    rc.MinRiskRewardRatio,
		minPositionSize:       rc.MinPositionSize,
		minConfidence:         rc.MinConfidence,
		minCodeConfidence:     rc.MinCodeConfidence,
		relaxAlignment1hOnly:  rc.RelaxAlignment1hOnly,
		priceOf:               priceOf,
		maxRiskPerTradePct:    rc.MaxRiskPerTradePct,
		minStopATRMultiple:    rc.MinStopATRMultiple,
		requireStructuralStop: rc.RequireStructuralStop,
		guardPricingMode:      rc.GuardPricingMode,
		checksOf:              checksOf,
		marketDataOf:          marketDataOf,
		p43HardGates:          rc.P43HardGates,
		symmetricShortGates:   rc.SymmetricShortGates,
		routeMode:             true,
		routeCandidates:       routes,
		routeCandidateOf: func(symbol string) (*RouteSignal, bool) {
			c, ok := routeBySym[market.Normalize(symbol)]
			return c, ok
		},
	}

	kept := make([]Decision, 0, len(routes))
	var dropped []DroppedDecision
	var notes []string
	var traceLines []string
	for i := range routes {
		rt := &routes[i]
		action := "open_long"
		if strings.EqualFold(rt.Direction, "short") {
			action = "open_short"
		}
		lev, sizeUSD := engine.computeRouteRecommendedSizing(rt.Symbol, rt.EntryRefPrice, rt.StopDistance, ctx.Account.TotalEquity, rt.RiskPctOverride)
		d := Decision{
			Symbol:          rt.Symbol,
			Action:          action,
			Leverage:        lev,
			PositionSizeUSD: sizeUSD,
			StopLoss:        rt.StopLoss,
			TakeProfit:      0,
			Confidence:      P47VetoFixedConfidence,
			Reasoning:       fmt.Sprintf("DETERMINISTIC ROUTE (%s/%s, veto_mode=none)", rt.BucketID, rt.RuleHash),
		}
		if err := validateDecision(&d, ctx.Account.TotalEquity, rc.BTCETHMaxLeverage, rc.AltcoinMaxLeverage, rc.BTCETHMaxPositionValueRatio, rc.AltcoinMaxPositionValueRatio, gates); err != nil {
			dropped = append(dropped, DroppedDecision{Action: d.Action, Symbol: d.Symbol, Reason: err.Error()})
			continue
		}
		notes = append(notes, d.PricingNotes...)
		kept = append(kept, d)
		traceLines = append(traceLines, fmt.Sprintf("%s [%s %s]: deterministic execution (veto_mode=none)", rt.Symbol, rt.BucketID, strings.ToUpper(rt.Direction)))
	}
	return &FullDecision{
		CoTTrace:         strings.Join(traceLines, "\n"),
		Decisions:        kept,
		DroppedDecisions: dropped,
		ValidationNotes:  notes,
		Timestamp:        time.Now(),
	}
}

func extractCoTTrace(response string) string {
	if match := reReasoningTag.FindStringSubmatch(response); match != nil && len(match) > 1 {
		logger.Infof("✓ Extracted reasoning chain using <reasoning> tag")
		return strings.TrimSpace(match[1])
	}

	if decisionIdx := strings.Index(response, "<decision>"); decisionIdx > 0 {
		logger.Infof("✓ Extracted content before <decision> tag as reasoning chain")
		return strings.TrimSpace(response[:decisionIdx])
	}

	jsonStart := strings.Index(response, "[")
	if jsonStart > 0 {
		logger.Infof("⚠️  Extracted reasoning chain using old format ([ character separator)")
		return strings.TrimSpace(response[:jsonStart])
	}

	return strings.TrimSpace(response)
}

func extractDecisions(response string) ([]Decision, error) {
	s := removeInvisibleRunes(response)
	s = strings.TrimSpace(s)

	var jsonPart string
	if match := reDecisionTag.FindStringSubmatch(s); match != nil && len(match) > 1 {
		jsonPart = strings.TrimSpace(match[1])
		logger.Infof("✓ Extracted JSON using <decision> tag")
	} else {
		jsonPart = s
		logger.Infof("⚠️  <decision> tag not found, searching JSON in full text")
	}

	// P40: the non-empty fence is checked FIRST. The P38 order let a
	// fenced [] appearing anywhere in the reasoning prose (e.g. an
	// example) shadow a real decision block later in the response
	// when no <decision> tag was present.
	if fenced := extractFencedBalancedJSONArray(jsonPart); fenced != "" {
		return parseExtractedJSONDecisions(fenced, response)
	}

	// P38/P40: a fenced well-formed empty array is an explicit "no
	// action" — checked only after the non-empty fence above, because
	// fenced extraction requires at least one object and a fenced [] would
	// otherwise fall through to the "no JSON array found" failure.
	if reJSONFenceEmpty.MatchString(jsonPart) {
		return []Decision{}, nil
	}

	// P38/P40: bare (unfenced) well-formed empty array — same explicit
	// "no action". Whitespace-insensitive: "[ ]" and "[\n]" count,
	// but only when they are the entire content.
	if compact := strings.Join(strings.Fields(jsonPart), ""); compact == "[]" {
		return []Decision{}, nil
	}

	jsonContent := strings.TrimSpace(extractBalancedJSONArray(jsonPart))
	if jsonContent == "" {
		// Fallback only when raw extraction found no ASCII-bracketed object
		// array (e.g. full-width outer brackets ［｛...｝］ outside strings).
		fixedPart := fixMissingQuotes(jsonPart)
		if fenced := extractFencedBalancedJSONArray(fixedPart); fenced != "" {
			return parseExtractedJSONDecisions(fenced, response)
		}
		if reJSONFenceEmpty.MatchString(fixedPart) {
			return []Decision{}, nil
		}
		if compact := strings.Join(strings.Fields(fixedPart), ""); compact == "[]" {
			return []Decision{}, nil
		}
		jsonContent = strings.TrimSpace(extractBalancedJSONArray(fixedPart))
	}

	if jsonContent == "" {
		// P32/#51: a missing/malformed decisions array is a FAILED
		// cycle, never a silent successful `wait`. The old SafeFallback
		// converted truncated output, bare objects and refusals into a
		// synthetic wait with a nil error — a close requested inside
		// such a response disappeared and upstream could not tell the
		// model had failed. A model that wants to wait can still say
		// so explicitly with a well-formed [{"action":"wait", ...}].
		cotSummary := jsonPart
		if len(cotSummary) > 240 {
			cotSummary = cotSummary[:240] + "..."
		}
		return nil, fmt.Errorf("model did not return a structured decisions array (no JSON array found); response summary: %s", cotSummary)
	}

	return parseExtractedJSONDecisions(jsonContent, response)
}

func parseExtractedJSONDecisions(rawSlice, fullResponse string) ([]Decision, error) {
	rawTrimmed := compactArrayOpen(strings.TrimSpace(rawSlice))
	if err := validateJSONFormat(rawTrimmed); err == nil {
		var decisions []Decision
		if err := json.Unmarshal([]byte(rawTrimmed), &decisions); err == nil {
			return decisions, nil
		}
	}

	fixed := compactArrayOpen(fixMissingQuotes(strings.TrimSpace(rawSlice)))
	if err := validateJSONFormat(fixed); err != nil {
		return nil, fmt.Errorf("JSON format validation failed: %w\nJSON content: %s\nFull response:\n%s", err, fixed, fullResponse)
	}

	var decisions []Decision
	if err := json.Unmarshal([]byte(fixed), &decisions); err != nil {
		return nil, fmt.Errorf("JSON parsing failed: %w\nJSON content: %s", err, fixed)
	}

	return decisions, nil
}

func extractFencedBalancedJSONArray(s string) string {
	lower := strings.ToLower(s)
	const marker = "```json"
	searchFrom := 0
	for searchFrom < len(s) {
		idx := strings.Index(lower[searchFrom:], marker)
		if idx < 0 {
			break
		}
		bodyStart := searchFrom + idx + len(marker)
		pos := bodyStart
		for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
			pos++
		}
		if arr := extractBalancedJSONArrayAt(s, pos); arr != "" {
			after := pos + len(arr)
			for after < len(s) && (s[after] == ' ' || s[after] == '\t' || s[after] == '\n' || s[after] == '\r') {
				after++
			}
			if strings.HasPrefix(s[after:], "```") {
				return arr
			}
		}
		searchFrom = bodyStart
	}
	return ""
}

// extractBalancedJSONArray scans s for a JSON array of objects ([ { ... } ])
// with balanced '[' / ']' and '{' / '}' delimiters while ignoring any
// brackets or braces inside ASCII "..." string literals.
func extractBalancedJSONArray(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] != '[' {
			continue
		}
		if arr := extractBalancedJSONArrayAt(s, i); arr != "" {
			return arr
		}
	}
	return ""
}

func extractBalancedJSONArrayAt(s string, start int) string {
	if start < 0 || start >= len(s) || s[start] != '[' {
		return ""
	}
	q := start + 1
	for q < len(s) && (s[q] == ' ' || s[q] == '\t' || s[q] == '\n' || s[q] == '\r') {
		q++
	}
	if q >= len(s) || s[q] != '{' {
		return ""
	}
	inStr := false
	esc := false
	arrDepth := 0
	objDepth := 0
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '[':
			arrDepth++
		case ']':
			arrDepth--
			if arrDepth == 0 {
				if objDepth == 0 {
					return s[start : i+1]
				}
				return ""
			}
		case '{':
			objDepth++
		case '}':
			objDepth--
			if objDepth < 0 {
				return ""
			}
		}
	}
	return ""
}

// fixMissingQuotes normalizes smart quotes and full-width structural tokens
// ONLY outside ASCII "..." string literals so curly quotes or full-width
// punctuation inside free-text fields (e.g. "reasoning") never break valid JSON.
func fixMissingQuotes(jsonStr string) string {
	var b strings.Builder
	b.Grow(len(jsonStr))
	inStr := false
	esc := false
	for _, r := range jsonStr {
		if inStr {
			b.WriteRune(r)
			if esc {
				esc = false
				continue
			}
			if r == '\\' {
				esc = true
				continue
			}
			if r == '"' {
				inStr = false
			}
			continue
		}
		if r == '"' {
			inStr = true
			b.WriteRune(r)
			continue
		}
		switch r {
		case '\u201c', '\u201d':
			b.WriteByte('"')
		case '\u2018', '\u2019':
			b.WriteByte('\'')
		case '［', '【', '〔':
			b.WriteByte('[')
		case '］', '】', '〕':
			b.WriteByte(']')
		case '｛':
			b.WriteByte('{')
		case '｝':
			b.WriteByte('}')
		case '：':
			b.WriteByte(':')
		case '，', '、':
			b.WriteByte(',')
		case '　':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// stripJSONStringContents blanks the contents of JSON string literals
// (the quotes are kept) so structural format checks only see the JSON
// structure and numeric literals, never free text inside strings such
// as a decision's "reason". P38: a valid production cycle failed the
// "~" check because its reason said "(~4.88)".
func stripJSONStringContents(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
				b.WriteByte(' ')
				continue
			}
			if c == '\\' {
				esc = true
				b.WriteByte(' ')
				continue
			}
			if c == '"' {
				inStr = false
				b.WriteByte(c)
				continue
			}
			b.WriteByte(' ')
			continue
		}
		if c == '"' {
			inStr = true
		}
		b.WriteByte(c)
	}
	return b.String()
}

func validateJSONFormat(jsonStr string) error {
	trimmed := strings.TrimSpace(jsonStr)

	// P38: the empty decision array is valid (explicit "no action").
	if trimmed == "[]" {
		return nil
	}

	if !reArrayHead.MatchString(trimmed) {

		if strings.HasPrefix(trimmed, "[") && !strings.Contains(trimmed[:min(20, len(trimmed))], "{") {
			return fmt.Errorf("not a valid decision array (must contain objects {}), actual content: %s", trimmed[:min(50, len(trimmed))])
		}
		return fmt.Errorf("JSON must start with [{ (whitespace allowed), actual: %s", trimmed[:min(20, len(trimmed))])
	}

	// P38: the range-symbol and thousand-separator bans target numeric
	// literals, so they run on the string-stripped text — a "~" or a
	// "1,000" inside a free-text "reason" string is not a violation,
	// while either one in the structural/numeric region still fails.
	structural := stripJSONStringContents(jsonStr)

	if strings.Contains(structural, "~") {
		return fmt.Errorf("JSON cannot contain range symbol ~, all numbers must be precise single values")
	}

	for i := 0; i < len(structural)-4; i++ {
		if structural[i] >= '0' && structural[i] <= '9' &&
			structural[i+1] == ',' &&
			structural[i+2] >= '0' && structural[i+2] <= '9' &&
			structural[i+3] >= '0' && structural[i+3] <= '9' &&
			structural[i+4] >= '0' && structural[i+4] <= '9' {
			return fmt.Errorf("JSON numbers cannot contain thousand separator comma, found: %s", structural[i:min(i+10, len(structural))])
		}
	}

	return nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func removeInvisibleRunes(s string) string {
	return reInvisibleRunes.ReplaceAllString(s, "")
}

func compactArrayOpen(s string) string {
	return reArrayOpenSpace.ReplaceAllString(strings.TrimSpace(s), "[{")
}
