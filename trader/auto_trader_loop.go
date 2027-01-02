package trader

import (
	"encoding/json"
	"fmt"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/notify"
	"nofx/provider/hyperliquid"
	"nofx/store"
	"sort"
	"strings"
	"sync"
	"time"
)

// runCycle runs one trading cycle (using AI full decision-making)
func (at *AutoTrader) runCycle() error {
	callNum := at.callCount.Add(1)

	logger.Info("\n" + strings.Repeat("=", 70) + "\n")
	logger.Infof("⏰ %s - AI decision cycle #%d", time.Now().Format("2006-01-02 15:04:05"), callNum)
	logger.Info(strings.Repeat("=", 70))

	// 0. Check if trader is stopped (early exit to prevent trades after Stop() is called)
	at.isRunningMutex.RLock()
	running := at.isRunning
	at.isRunningMutex.RUnlock()
	if !running {
		at.logInfof("⏹ Trader is stopped, aborting cycle #%d", callNum)
		return nil
	}

	if err := at.reloadStrategyConfigIfChanged(); err != nil {
		at.logWarnf("⚠️ Strategy refresh failed, using current in-memory config: %v", err)
	}

	// Create decision record
	record := &store.DecisionRecord{
		ExecutionLog: []string{},
		Success:      true,
	}
	// Check permission before model calls. Reading account balances
	// does not prove that the configured signing agent can execute trades.
	if err := at.checkTradingAuthorization(); err != nil {
		record.Success = false
		record.ErrorMessage = "Trading blocked: " + err.Error()
		record.ExecutionLog = append(record.ExecutionLog, record.ErrorMessage)
		if saveErr := at.saveDecision(record); saveErr != nil {
			at.logWarnf("Failed to save blocked cycle: %v", saveErr)
		}
		return fmt.Errorf("trading authorization check failed: %w", err)
	}

	// 4. Collect trading context
	ctx, err := at.buildTradingContext()
	if err != nil {
		at.logErrorf("failed to build trading context: %v", err)
		record.Success = false
		record.ErrorMessage = fmt.Sprintf("Failed to build trading context: %v", err)
		if saveErr := at.saveDecision(record); saveErr != nil {
			at.logWarnf("⚠ Failed to save decision record: %v", saveErr)
		}
		return fmt.Errorf("failed to build trading context: %w", err)
	}

	// Save equity snapshot independently (decoupled from AI decision, used for drawing profit curve)
	// NOTE: Must be called BEFORE candidate coins check to ensure equity is always recorded
	at.saveEquitySnapshot(ctx)

	// Daily-loss circuit breaker: fold this cycle's equity into the breaker.
	// When tripped, the execution gate below blocks new opens for the rest of
	// the UTC day (closes and holds still execute; nothing is force-closed).
	// A nil breaker (no limit configured) skips this entirely.
	if dlb := at.getDailyLossBreaker(); dlb != nil {
		dlStatus := dlb.Evaluate(ctx.Account.TotalEquity)
		dlLine := fmt.Sprintf("Daily-loss breaker: day-start equity %.2f → current %.2f (loss %.2f%%, limit %.2f%%)",
			dlStatus.DayStartEquity, dlStatus.CurrentEquity, dlStatus.LossPct, dlStatus.LimitPct)
		if dlStatus.NetTransferToday != 0 {
			dlLine = fmt.Sprintf("Daily-loss breaker: day-start equity %.2f (net transfer %+.2f, effective base %.2f) → current %.2f (loss %.2f%%, limit %.2f%%)",
				dlStatus.DayStartEquity, dlStatus.NetTransferToday, dlStatus.EffectiveBase, dlStatus.CurrentEquity, dlStatus.LossPct, dlStatus.LimitPct)
		}
		if dlStatus.Tripped {
			dlLine += " — TRIPPED: new opens blocked until next UTC day"
		}
		record.ExecutionLog = append(record.ExecutionLog, dlLine)
		if dlStatus.JustTripped {
			at.logErrorf("🛑 DAILY LOSS LIMIT REACHED — loss %.2f%% of day-start equity %.2f (limit %.2f%%). New opens are blocked until the next UTC day; closes and position protection continue.",
				dlStatus.LossPct, dlStatus.DayStartEquity, dlStatus.LimitPct)
			// Breaker-trip notification (P24b), fire-and-forget.
			notify.Emit(notify.Event{
				Kind:           notify.KindBreakerTripped,
				UserID:         at.userID,
				TraderID:       at.id,
				TraderName:     at.config.Name,
				LossPct:        dlStatus.LossPct,
				LimitPct:       dlStatus.LimitPct,
				DayStartEquity: dlStatus.DayStartEquity,
				CurrentEquity:  dlStatus.CurrentEquity,
			})
		}
	}

	// If no candidate coins available, log but do not error. Positions still
	// need managing, so only skip when there is also nothing open (P42.2:
	// the outer loop previously skipped position management entirely
	// whenever the screener returned zero candidates).
	// P2-T2 (MF-27): persist the account / position snapshot on every
	// record (the columns used to be dropped by LogDecision).
	record.AccountState = at.accountSnapshotFromContext(ctx)
	record.Positions = positionSnapshotsFromContext(ctx)

	// DL-1: when the daily-loss breaker is tripped (new opens blocked) and
	// there are no open positions to manage, short-circuit before calling AI
	// inference. With open positions, AI still runs to manage closes/holds.
	if dlb := at.getDailyLossBreaker(); dlb != nil && dlb.BlocksAction("open_long") && len(ctx.Positions) == 0 {
		if len(ctx.CandidateCoins) == 0 && at.isOffHourCadenceScan() {
			logger.Infof("⏸️ [%s] off-hour cadence scan: daily-loss tripped and flat — decision record suppressed", at.name)
			return nil
		}
		at.logInfof("🛑 Daily-loss circuit breaker tripped and no open positions, skipping AI inference this cycle")
		record.Success = true
		record.CycleSkipReason = cycleSkipDailyLossTrippedFlat
		record.ExecutionLog = append(record.ExecutionLog, "Daily-loss circuit breaker tripped and no open positions, AI inference skipped")
		annotateFunnelShadowOnRecord(record, ctx)
		if err := at.saveDecision(record); err != nil {
			at.logWarnf("⚠ Failed to save decision record: %v", err)
		}
		return nil
	}

	if len(ctx.CandidateCoins) == 0 && len(ctx.Positions) == 0 {
		// P2-T2 (B2-OPT03): under the hourly P47-H1 / Multi-Route cadence
		// an off-hour scan has nothing to evaluate by design. The equity
		// snapshot and daily-loss breaker above already ran; do not write
		// an empty decision_records row (~11 of 12 rows per hour).
		if at.isOffHourCadenceScan() {
			logger.Infof("⏸️ [%s] off-hour cadence scan: no candidates, no positions — decision record suppressed", at.name)
			return nil
		}
		at.logInfof("ℹ️ No candidate coins available, skipping this cycle")
		record.Success = true // Not an error, just no candidate coins
		record.CycleSkipReason = cycleSkipNoCandidates
		record.ExecutionLog = append(record.ExecutionLog, "No candidate coins available, cycle skipped")
		annotateFunnelShadowOnRecord(record, ctx)
		if err := at.saveDecision(record); err != nil {
			at.logWarnf("⚠ Failed to save decision record: %v", err)
		}
		return nil
	}

	logger.Info(strings.Repeat("=", 70))
	initialCandidates := append([]kernel.CandidateCoin(nil), ctx.CandidateCoins...)
	for _, coin := range initialCandidates {
		record.CandidateCoins = append(record.CandidateCoins, coin.Symbol)
		// Persist which coin source(s) produced each candidate so the
		// post-hoc scorer (P9b) can grade performance per source.
		if len(coin.Sources) > 0 {
			if record.CandidateSources == nil {
				record.CandidateSources = make(map[string][]string)
			}
			record.CandidateSources[coin.Symbol] = candidateSourcesForRecord(coin)
		}
		// P30 / Scheme C*: persist ai500 pattern tags + board side and/or
		// internal shadow supplement origin per candidate for offline attribution.
		if len(coin.PatternTags) > 0 || coin.BoardSide != "" || coin.ShadowOrigin != nil || coin.FunnelOrigin != nil {
			if record.CandidateMeta == nil {
				record.CandidateMeta = make(map[string]store.CandidateMeta)
			}
			meta := store.CandidateMeta{
				Tags: coin.PatternTags,
				Side: coin.BoardSide,
			}
			applyShadowOriginToCandidateMeta(&meta, coin.ShadowOrigin)
			applyFunnelOriginToCandidateMeta(&meta, coin.FunnelOrigin)
			record.CandidateMeta[coin.Symbol] = meta
		}
	}

	at.logInfof("📊 Account equity: %.2f USDT | Available: %.2f USDT | Positions: %d",
		ctx.Account.TotalEquity, ctx.Account.AvailableBalance, ctx.Account.PositionCount)

	// 5. Use strategy engine to call AI for decision
	at.logInfof("🤖 Requesting AI analysis and decision... [Strategy Engine]")
	aiDecision, err := at.runGetFullDecision(ctx)

	if aiDecision != nil && aiDecision.AIRequestDurationMs > 0 {
		record.AIRequestDurationMs = aiDecision.AIRequestDurationMs
		at.logInfof("⏱️ AI call duration: %.2f seconds", float64(record.AIRequestDurationMs)/1000)
		record.ExecutionLog = append(record.ExecutionLog,
			fmt.Sprintf("AI call duration: %d ms", record.AIRequestDurationMs))
	}

	// Persist the token usage of the AI call that produced this decision
	// (stays zero when the provider reported no usage).
	if aiDecision != nil && aiDecision.TotalTokens > 0 {
		record.InputTokens = aiDecision.InputTokens
		record.OutputTokens = aiDecision.OutputTokens
		record.TotalTokens = aiDecision.TotalTokens
		record.ExecutionLog = append(record.ExecutionLog,
			fmt.Sprintf("AI token usage: input %d, output %d, total %d",
				record.InputTokens, record.OutputTokens, record.TotalTokens))
	}

	// P38: the engine short-circuits the cycle when no candidate
	// survived its market-data/OI filters and there is nothing to
	// manage — note it in the execution log so the saved record does
	// not look like a silent no-op.
	if aiDecision != nil && aiDecision.Skipped {
		record.CycleSkipReason = cycleSkipEngineSkipped
		record.ExecutionLog = append(record.ExecutionLog,
			"Cycle skipped: no candidates after market-data/OI filters and no open positions; AI call skipped")
	}

	// P42: kernel-validation drops land in the execution log so a
	// rejected open (confidence gate, structural stop, ...) is
	// visible in the cycle record, not only in the container log.
	if aiDecision != nil {
		for _, dropped := range aiDecision.DroppedDecisions {
			record.ExecutionLog = append(record.ExecutionLog,
				fmt.Sprintf("✗ Dropped by kernel validation: %s %s — %s", dropped.Action, dropped.Symbol, dropped.Reason))
		}
		// P42.1: kept-but-adjusted decisions (risk-budget trims,
		// leverage clamps) are noted too.
		for _, note := range aiDecision.ValidationNotes {
			record.ExecutionLog = append(record.ExecutionLog, "✂️ "+note)
		}
		for _, veto := range aiDecision.VetoedDecisions {
			record.ExecutionLog = append(record.ExecutionLog,
				fmt.Sprintf("🚫 [P47 Veto] %s %s — %s", veto.Action, veto.Symbol, veto.Reason))
		}
	}

	// Save chain of thought, decisions, and input prompt even if there's an error (for debugging)
	if aiDecision != nil {
		record.SystemPrompt = aiDecision.SystemPrompt // Save system prompt
		record.InputPrompt = aiDecision.UserPrompt
		record.CoTTrace = aiDecision.CoTTrace
		record.RawResponse = aiDecision.RawResponse // Save raw AI response for debugging
		// P2-T2 (MF-27): always valid JSON once the engine produced a
		// result — "[]" (not "") for all-gated / all-vetoed / no-op
		// cycles so json.Unmarshal(..., &[]Decision) never fails.
		if len(aiDecision.Decisions) > 0 {
			decisionJSON, _ := json.MarshalIndent(aiDecision.Decisions, "", "  ")
			record.DecisionJSON = string(decisionJSON)
		} else {
			record.DecisionJSON = "[]"
		}
		record.DroppedDecisionsJSON = encodeDroppedDecisionsJSON(aiDecision)
	}

	// P38 / P46 F-09: annotate per-candidate prompt membership and drop reasons,
	// and when AI500FunnelEnabled is on, restrict record.CandidateCoins (which
	// tracker.seedRecord iterates) to the post-Stage-2 prompt set rather than
	// seeding all ~35 Stage-1 coarse candidates.
	funnelEnabled := false
	at.configMu.RLock()
	if at.strategyEngine != nil && at.strategyEngine.GetConfig() != nil {
		cs := at.strategyEngine.GetConfig().CoinSource
		funnelEnabled = cs.AI500FunnelEnabled || cs.IsAI500FunnelMode() || cs.P47H1Enabled || cs.MultiRouteEnabled
	}
	at.configMu.RUnlock()
	finalizeRecordCandidates(record, initialCandidates, ctx, funnelEnabled)
	annotateFunnelShadowOnRecord(record, ctx)

	if err != nil {
		at.consecutiveAIFailures++
		record.Success = false
		record.ErrorMessage = fmt.Sprintf("Failed to get AI decision: %v", err)

		// Activate safe mode after 3 consecutive failures
		if at.consecutiveAIFailures >= 3 && !at.isSafeMode() {
			at.setSafeMode(true, fmt.Sprintf("AI failed %d consecutive times: %v", at.consecutiveAIFailures, err))
			at.logErrorf("🛡️ SAFE MODE ACTIVATED — AI failed %d times in a row. No new positions will be opened. Existing positions are protected with current stop-loss settings.", at.consecutiveAIFailures)
			at.logErrorf("🛡️ Reason: %v", err)
			at.logErrorf("🛡️ Action: Will keep trying AI each cycle. Safe mode auto-deactivates when AI recovers.")
			// P1-T10: immediate Telegram alert on activation.
			at.emitSafeModeAlert(at.consecutiveAIFailures, err)
		}

		// Print system prompt and AI chain of thought (output even with errors for debugging)
		if aiDecision != nil {
			logger.Info("\n" + strings.Repeat("=", 70) + "\n")
			logger.Infof("📋 System prompt (error case)")
			logger.Info(strings.Repeat("=", 70))
			logger.Info(aiDecision.SystemPrompt)
			logger.Info(strings.Repeat("=", 70))

			if aiDecision.CoTTrace != "" {
				logger.Info("\n" + strings.Repeat("-", 70) + "\n")
				logger.Info("💭 AI chain of thought analysis (error case):")
				logger.Info(strings.Repeat("-", 70))
				logger.Info(aiDecision.CoTTrace)
				logger.Info(strings.Repeat("-", 70))
			}
		}

		if saveErr := at.saveDecision(record); saveErr != nil {
			at.logWarnf("⚠ Failed to save decision record: %v", saveErr)
		}

		// In safe mode, don't return error — keep the loop running to retry next cycle
		if at.isSafeMode() {
			at.logWarnf("🛡️ Safe mode: skipping this cycle, will retry in %v", at.config.ScanInterval)
			return nil
		}

		return fmt.Errorf("failed to get AI decision: %w", err)
	}

	// AI succeeded — reset failure counter and deactivate safe mode.
	// P40: a Skipped cycle never contacted the AI endpoint, so it must
	// not count as an AI recovery (it would mask a genuinely dead
	// provider behind a stream of no-candidate cycles).
	if aiDecision == nil || !aiDecision.Skipped {
		if at.consecutiveAIFailures > 0 {
			at.logInfof("✅ AI recovered after %d consecutive failures", at.consecutiveAIFailures)
		}
		at.consecutiveAIFailures = 0
		if at.isSafeMode() {
			at.logInfof("🛡️ SAFE MODE DEACTIVATED — AI is working again. Resuming normal trading.")
			at.setSafeMode(false, "")
		}
	}

	// // 5. Print system prompt
	// logger.Infof("\n" + strings.Repeat("=", 70))
	// logger.Infof("📋 System prompt [template: %s]", at.systemPromptTemplate)
	// logger.Info(strings.Repeat("=", 70))
	// logger.Info(decision.SystemPrompt)
	// logger.Infof(strings.Repeat("=", 70) + "\n")

	// 6. Print AI chain of thought
	// logger.Infof("\n" + strings.Repeat("-", 70))
	// logger.Info("💭 AI chain of thought analysis:")
	// logger.Info(strings.Repeat("-", 70))
	// logger.Info(decision.CoTTrace)
	// logger.Infof(strings.Repeat("-", 70) + "\n")

	// 7. Print AI decisions
	// logger.Infof("📋 AI decision list (%d items):\n", len(kernel.Decisions))
	// for i, d := range kernel.Decisions {
	//     logger.Infof("  [%d] %s: %s - %s", i+1, d.Symbol, d.Action, d.Reasoning)
	//     if d.Action == "open_long" || d.Action == "open_short" {
	//        logger.Infof("      Leverage: %dx | Position: %.2f USDT | Stop loss: %.4f | Take profit: %.4f",
	//           d.Leverage, d.PositionSizeUSD, d.StopLoss, d.TakeProfit)
	//     }
	// }
	logger.Info()
	logger.Info(strings.Repeat("-", 70))
	// 8. Sort decisions: ensure close positions first, then open positions (prevent position stacking overflow)
	logger.Info(strings.Repeat("-", 70))

	// 8. Sort decisions: ensure close positions first, then open positions (prevent position stacking overflow)
	sortedDecisions := sortDecisionsByPriorityWith(aiDecision.Decisions, at.p47MakerEntryEnabledForDecision)
	sortedDecisions = at.filterDecisionsToStrategyUniverse(sortedDecisions, ctx)
	sortedDecisions = sortDecisionsByPriorityWith(sortedDecisions, at.p47MakerEntryEnabledForDecision)

	logger.Info("🔄 Execution order (optimized): Close positions first → Open positions later")
	for i, d := range sortedDecisions {
		logger.Infof("  [%d] %s %s", i+1, d.Symbol, d.Action)
	}
	logger.Info()

	// Check if trader is stopped before executing any decisions (prevent trades after Stop())
	at.isRunningMutex.RLock()
	running = at.isRunning
	at.isRunningMutex.RUnlock()
	if !running {
		at.logInfof("⏹ Trader stopped before decision execution, aborting cycle #%d", callNum)
		return nil
	}

	// Safe mode: filter out open positions, only allow close/hold
	if at.isSafeMode() {
		filtered := make([]kernel.Decision, 0)
		for _, d := range sortedDecisions {
			if d.Action == "open_long" || d.Action == "open_short" {
				at.logWarnf("🛡️ Safe mode: BLOCKED %s %s (no new positions allowed)", d.Action, d.Symbol)
				continue
			}
			filtered = append(filtered, d)
		}
		sortedDecisions = filtered
		if len(sortedDecisions) == 0 {
			at.logInfof("🛡️ Safe mode: all decisions were open positions, nothing to execute")
		}
	}

	// Execute decisions and record results. Position and exit safeguards are
	// applied immediately before order placement. P2-T2 (MF-33): close_* and
	// taker opens run sequentially; >= 2 Post-Only maker opens run in parallel.
	at.executeSortedDecisions(sortedDecisions, ctx, record)

	// 9. Save decision record
	if err := at.saveDecision(record); err != nil {
		at.logWarnf("⚠ Failed to save decision record: %v", err)
	}

	return nil
}

func normalizeUniverseSymbol(symbol string) string {
	trimmed := strings.TrimSpace(symbol)
	if trimmed == "" {
		return ""
	}
	upper := strings.ToUpper(trimmed)
	if upper == "ALL" || upper == "ALLUSDT" || upper == "XYZ:ALL" || upper == "USDT" {
		return upper
	}
	return market.Normalize(trimmed)
}

// universeBaseKey returns the bare base ticker used for fuzzy candidate
// matching. The AI sometimes echoes a candidate as "QNTUSDC", "QNT-USDC",
// "QNTUSDT", or even just "QNT" instead of the canonical "xyz:QNT" we
// supplied in the prompt. All of those resolve to the same Hyperliquid
// instrument, so we accept any of them when the base matches an allowed
// candidate's base.
func universeBaseKey(symbol string) string {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	if s == "" {
		return ""
	}
	// Drop any xyz:/XYZ: prefix.
	s = strings.TrimPrefix(s, "XYZ:")
	// Drop common quote suffixes in order of specificity.
	for _, suf := range []string{"-USDC", "-USDT", "USDC", "USDT", "USD"} {
		if strings.HasSuffix(s, suf) && len(s) > len(suf) {
			s = strings.TrimSuffix(s, suf)
			break
		}
	}
	// Normalize alias (TESLA -> TSLA, ROBINHOOD -> HOOD, etc.).
	return hyperliquid.NormalizeXYZAlias(s)
}

func isOpenDecision(action string) bool {
	a := strings.ToLower(strings.TrimSpace(action))
	return a == "open_long" || a == "open_short"
}

func (at *AutoTrader) filterDecisionsToStrategyUniverse(decisions []kernel.Decision, ctx *kernel.Context) []kernel.Decision {
	if ctx == nil || len(decisions) == 0 {
		return decisions
	}

	allowed := make(map[string]bool, len(ctx.CandidateCoins))
	allowedBases := make(map[string]bool, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		allowed[normalizeUniverseSymbol(coin.Symbol)] = true
		if base := universeBaseKey(coin.Symbol); base != "" {
			allowedBases[base] = true
		}
	}

	positions := make(map[string]bool, len(ctx.Positions))
	positionBases := make(map[string]bool, len(ctx.Positions))
	for _, pos := range ctx.Positions {
		positions[normalizeUniverseSymbol(pos.Symbol)] = true
		if base := universeBaseKey(pos.Symbol); base != "" {
			positionBases[base] = true
		}
	}

	filtered := make([]kernel.Decision, 0, len(decisions))
	for _, d := range decisions {
		rawSym := strings.ToUpper(strings.TrimSpace(d.Symbol))
		sym := normalizeUniverseSymbol(d.Symbol)
		action := strings.ToLower(strings.TrimSpace(d.Action))
		isWildcardOrEmpty := rawSym == "" || rawSym == "ALL" || rawSym == "ALLUSDT" || rawSym == "XYZ:ALL" || rawSym == "USDT" ||
			sym == "" || sym == "ALL" || sym == "ALLUSDT" || sym == "XYZ:ALL" || sym == "USDT"
		if isWildcardOrEmpty {
			if action == "wait" || action == "hold" {
				filtered = append(filtered, d)
				continue
			}
			at.logWarnf("🚫 Blocked AI %s with wildcard/empty symbol %q: concrete symbol required", d.Action, d.Symbol)
			continue
		}

		if allowed[sym] || positions[sym] {
			filtered = append(filtered, d)
			continue
		}

		// Fall back to base-level match so AI outputs like "QNTUSDC" still
		// resolve to candidate "xyz:QNT". Rewrite the decision's symbol to
		// the canonical form so downstream order placement works.
		if base := universeBaseKey(d.Symbol); base != "" {
			if allowedBases[base] || positionBases[base] {
				if canonical := canonicalUniverseSymbolForBase(ctx, base); canonical != "" {
					d.Symbol = canonical
				}
				filtered = append(filtered, d)
				continue
			}
		}

		if isOpenDecision(d.Action) {
			at.logWarnf("🚫 Blocked AI %s for %s: symbol is outside strategy candidate universe", d.Action, d.Symbol)
		} else {
			at.logWarnf("🚫 Dropped AI decision for %s: symbol is outside strategy candidate universe", d.Symbol)
		}
	}
	return filtered
}

// canonicalUniverseSymbolForBase finds the canonical candidate or position
// symbol that has the given base. Used to rewrite an AI decision's symbol
// (e.g. "QNTUSDC") to the form our order pipeline expects ("xyz:QNT").
func canonicalUniverseSymbolForBase(ctx *kernel.Context, base string) string {
	for _, coin := range ctx.CandidateCoins {
		if universeBaseKey(coin.Symbol) == base {
			return coin.Symbol
		}
	}
	for _, pos := range ctx.Positions {
		if universeBaseKey(pos.Symbol) == base {
			return pos.Symbol
		}
	}
	return ""
}

// finalizeRecordCandidates annotates CandidateMeta (prompt membership + drop
// reasons) across initialCandidates and, when funnelEnabled is true, updates
// record.CandidateCoins and record.CandidateSources to the surviving
// post-Stage-2 prompt set so tracker.Service seeds signal_scores ONLY for
// post-Stage-2 prompt candidates rather than 3.5x rejected Stage-1 coins (F-09).
func candidateSourcesForRecord(coin kernel.CandidateCoin) []string {
	if coin.ShadowOrigin == nil || coin.ShadowOrigin.BucketID == "" {
		return coin.Sources
	}
	sources := make([]string, 0, len(coin.Sources)+1)
	sources = append(sources, coin.Sources...)
	tag := "shadow:" + coin.ShadowOrigin.BucketID
	for _, s := range sources {
		if s == tag {
			return sources
		}
	}
	return append(sources, tag)
}

func applyShadowOriginToCandidateMeta(meta *store.CandidateMeta, orig *kernel.ShadowSupplementOrigin) {
	if meta == nil || orig == nil {
		return
	}
	meta.ShadowBucket = orig.BucketID
	meta.ShadowDirection = orig.Direction
	meta.ShadowEvalHourUnix = orig.EvalHourUnix
	meta.ShadowEntryRefPrice = orig.EntryRefPrice
	meta.ShadowStopDistance = orig.StopDistance
}

func applyFunnelOriginToCandidateMeta(meta *store.CandidateMeta, fm *kernel.FunnelCandidateMeta) {
	if meta == nil || fm == nil {
		return
	}
	meta.FunnelRegime = fm.Regime
	meta.FunnelRegimeDetail = fm.RegimeDetail
	meta.FunnelArchetype = fm.Archetype
	meta.FunnelStage1Score = fm.Stage1Score
	if fm.Stage2Score > 0 {
		meta.FunnelStage2Score = fm.Stage2Score
	}
	if fm.GateSummary != "" {
		meta.FunnelGates = fm.GateSummary
	}
	if fm.SellingClimax {
		meta.FunnelShortClimax = true
	}
}

func annotateFunnelShadowOnRecord(record *store.DecisionRecord, ctx *kernel.Context) {
	if record == nil || ctx == nil {
		return
	}
	if line := kernel.FormatFunnelCycleLogLine(ctx); line != "" {
		record.ExecutionLog = append(record.ExecutionLog, line)
	}
	if ctx.FunnelReport != nil && len(ctx.FunnelReport.ShadowClosedCoins) > 0 {
		if record.CandidateMeta == nil {
			record.CandidateMeta = make(map[string]store.CandidateMeta)
		}
		for _, sc := range ctx.FunnelReport.ShadowClosedCoins {
			if _, exists := record.CandidateMeta[sc.Coin.Symbol]; exists {
				continue
			}
			record.CandidateMeta[sc.Coin.Symbol] = store.CandidateMeta{
				Tags:               sc.Coin.Tags,
				Side:               sc.Coin.Side,
				Prompt:             false,
				DropReason:         sc.Reason,
				FunnelRegime:       sc.Coin.Regime,
				FunnelRegimeDetail: sc.Coin.RegimeDetail,
				FunnelArchetype:    sc.Coin.Archetype,
				FunnelStage1Score:  sc.Coin.Score,
			}
		}
	}
}

func finalizeRecordCandidates(record *store.DecisionRecord, initialCandidates []kernel.CandidateCoin, ctx *kernel.Context, funnelEnabled bool) {
	if record == nil || ctx == nil || len(initialCandidates) == 0 {
		return
	}
	promptSet := make(map[string]bool, len(ctx.CandidateCoins))
	for _, coin := range ctx.CandidateCoins {
		promptSet[coin.Symbol] = true
	}
	for _, coin := range initialCandidates {
		sym := coin.Symbol
		if record.CandidateMeta == nil {
			record.CandidateMeta = make(map[string]store.CandidateMeta)
		}
		meta := record.CandidateMeta[sym]
		if coin.ShadowOrigin != nil && meta.ShadowBucket == "" {
			applyShadowOriginToCandidateMeta(&meta, coin.ShadowOrigin)
		}
		if s2m, ok := ctx.FunnelStage2Meta[sym]; ok {
			applyFunnelOriginToCandidateMeta(&meta, &s2m)
		} else if coin.FunnelOrigin != nil {
			applyFunnelOriginToCandidateMeta(&meta, coin.FunnelOrigin)
		}
		if reason := ctx.CandidateDrops[sym]; reason != "" {
			meta.DropReason = reason
		} else if promptSet[sym] && ctx.MarketDataMap != nil {
			if _, hasData := ctx.MarketDataMap[sym]; hasData {
				meta.Prompt = true
			}
		}
		record.CandidateMeta[sym] = meta
	}

	if !funnelEnabled {
		return
	}

	if ctx.MarketDataMap == nil {
		record.CandidateCoins = []string{}
		record.CandidateSources = nil
		return
	}
	postCoins := make([]string, 0, len(ctx.CandidateCoins))
	var postSources map[string][]string
	for _, coin := range ctx.CandidateCoins {
		if ctx.CandidateDrops[coin.Symbol] != "" {
			continue
		}
		if _, hasData := ctx.MarketDataMap[coin.Symbol]; !hasData {
			continue
		}
		postCoins = append(postCoins, coin.Symbol)
		if len(coin.Sources) > 0 {
			if postSources == nil {
				postSources = make(map[string][]string)
			}
			postSources[coin.Symbol] = candidateSourcesForRecord(coin)
		}
	}
	record.CandidateCoins = postCoins
	record.CandidateSources = postSources
}

// buildTradingContext builds trading context
func (at *AutoTrader) buildTradingContext() (*kernel.Context, error) {
	// 1. Get account information
	balance, err := at.trader.GetBalance()
	if err != nil {
		return nil, fmt.Errorf("failed to get account balance: %w", err)
	}

	// Get account fields
	totalWalletBalance := 0.0
	totalUnrealizedProfit := 0.0
	availableBalance := 0.0
	totalEquity := 0.0

	if wallet, ok := balance["totalWalletBalance"].(float64); ok {
		totalWalletBalance = wallet
	}
	if unrealized, ok := balance["totalUnrealizedProfit"].(float64); ok {
		totalUnrealizedProfit = unrealized
	}
	if avail, ok := balance["availableBalance"].(float64); ok {
		availableBalance = avail
	}

	// Use totalEquity directly if provided by trader (more accurate)
	if eq, ok := balance["totalEquity"].(float64); ok && eq > 0 {
		totalEquity = eq
	} else {
		// Fallback: Total Equity = Wallet balance + Unrealized profit
		totalEquity = totalWalletBalance + totalUnrealizedProfit
	}

	// 2. Get position information
	positions, err := at.trader.GetPositions()
	if err != nil {
		return nil, fmt.Errorf("failed to get positions: %w", err)
	}

	var positionInfos []kernel.PositionInfo
	totalMarginUsed := 0.0

	// Current position key set (for cleaning up closed position records)
	currentPositionKeys := make(map[string]bool)

	for _, pos := range positions {
		symbol := pos["symbol"].(string)
		side := pos["side"].(string)
		entryPrice := pos["entryPrice"].(float64)
		markPrice := pos["markPrice"].(float64)
		quantity := pos["positionAmt"].(float64)
		if quantity < 0 {
			quantity = -quantity // Short position quantity is negative, convert to positive
		}

		// Skip closed positions (quantity = 0), prevent "ghost positions" from being passed to AI
		if quantity == 0 {
			continue
		}

		unrealizedPnl := pos["unRealizedProfit"].(float64)
		liquidationPrice := pos["liquidationPrice"].(float64)

		// Margin used: exchange-reported initial margin when available,
		// derived estimate otherwise (see positionMarginUsed).
		leverage := 10 // Default value, should actually be fetched from position info
		if lev, ok := pos["leverage"].(float64); ok {
			leverage = int(lev)
		}
		marginUsed := positionMarginUsed(pos, quantity, markPrice, leverage)
		totalMarginUsed += marginUsed

		// Calculate P&L percentage (based on margin, considering leverage)
		pnlPct := calculatePnLPercentage(unrealizedPnl, marginUsed)

		// Get position open time from exchange (preferred) or fallback to local tracking
		posKey := symbol + "_" + side
		currentPositionKeys[posKey] = true

		var updateTime int64
		var posStopLoss float64
		var posBucketID string
		// Priority 1: Get from database (trader_positions table) - most accurate
		if at.store != nil {
			if dbPos, err := at.store.Position().GetOpenPositionBySymbol(at.id, symbol, side); err == nil && dbPos != nil {
				if dbPos.EntryTime > 0 {
					updateTime = dbPos.EntryTime
				}
			}
			// Priority 1b: Reconciled/unlinked open position_lifecycles row preserves
			// true Holding Duration across restarts even before trader_positions links.
			normSym := market.Normalize(symbol)
			lc, lcErr := at.store.Lifecycle().OpenBySymbolSide(at.id, normSym, strings.ToUpper(side))
			if (lcErr != nil || lc == nil) && normSym != symbol {
				lc, lcErr = at.store.Lifecycle().OpenBySymbolSide(at.id, symbol, strings.ToUpper(side))
			}
			if lcErr == nil && lc != nil {
				if updateTime == 0 && lc.EntryTime > 0 {
					updateTime = lc.EntryTime
				}
				posStopLoss = lc.StopLoss
				posBucketID = lc.BucketID
			}
		}
		// Priority 2: Get from exchange API (Bybit: createdTime, OKX: createdTime)
		if updateTime == 0 {
			if createdTime, ok := pos["createdTime"].(int64); ok && createdTime > 0 {
				updateTime = createdTime
			}
		}
		// Priority 3: Fallback to local tracking
		if updateTime == 0 {
			updateTime = at.getOrSetFirstSeenMs(posKey, time.Now().UnixMilli())
		}

		// Get peak profit rate for this position
		at.peakPnLCacheMutex.RLock()
		peakPnlPct := at.peakPnLCache[posKey]
		at.peakPnLCacheMutex.RUnlock()

		positionInfos = append(positionInfos, kernel.PositionInfo{
			Symbol:           symbol,
			Side:             side,
			EntryPrice:       entryPrice,
			MarkPrice:        markPrice,
			Quantity:         quantity,
			Leverage:         leverage,
			UnrealizedPnL:    unrealizedPnl,
			UnrealizedPnLPct: pnlPct,
			PeakPnLPct:       peakPnlPct,
			Stalled:          at.positionStalled(symbol, side, entryPrice, markPrice),
			LiquidationPrice: liquidationPrice,
			MarginUsed:       marginUsed,
			UpdateTime:       updateTime,
			StopLoss:         posStopLoss,
			BucketID:         posBucketID,
		})
	}

	// Clean up closed position records
	at.pruneFirstSeen(currentPositionKeys)

	// 3. Use strategy engine to get candidate coins (must have strategy engine)
	var candidateCoins []kernel.CandidateCoin
	if at.strategyEngine == nil {
		at.logWarnf("⚠️ No strategy engine configured, skipping candidate coins")
	} else {
		if at.isMultiRouteEnabled() {
			at.syncMultiRouteBookContext(positionInfos)
		}
		coins, err := at.strategyEngine.GetCandidateCoins()
		if err != nil {
			at.logWarnf("⚠️ Failed to get candidate coins: %v (will use empty list)", err)
		} else {
			candidateCoins = coins
			logger.Infof("📋 [%s] Strategy engine fetched candidate coins: %d", at.name, len(candidateCoins))
		}
	}

	// 3b. Tradability pre-check (P22): drop candidates that are not
	// listed on this trader's own exchange before they reach the AI
	// (e.g. xyz:SP500 for a Binance trader), so the LLM never spends a
	// decision on a symbol the exchange would reject at order time.
	candidateCoins = at.applyTradabilityFilter(candidateCoins)
	candidateCoins, cooldownDrops := at.applyReentryCooldownFilter(candidateCoins)

	// 4. Calculate total P&L
	totalPnL := totalEquity - at.initialBalance
	totalPnLPct := 0.0
	if at.initialBalance > 0 {
		totalPnLPct = (totalPnL / at.initialBalance) * 100
	}

	marginUsedPct := 0.0
	if totalEquity > 0 {
		marginUsedPct = (totalMarginUsed / totalEquity) * 100
	}

	// 5. Get leverage from strategy config
	strategyConfig := at.strategyEngine.GetConfig()
	btcEthLeverage := strategyConfig.RiskControl.BTCETHMaxLeverage
	altcoinLeverage := strategyConfig.RiskControl.AltcoinMaxLeverage
	logger.Infof("📋 [%s] Strategy leverage config: BTC/ETH=%dx, Altcoin=%dx", at.name, btcEthLeverage, altcoinLeverage)

	// 6. Build context
	ctx := &kernel.Context{
		CurrentTime:     time.Now().UTC().Format("2006-01-02 15:04:05 UTC"),
		RuntimeMinutes:  int(time.Since(at.startTime).Minutes()),
		CallCount:       int(at.callCount.Load()),
		BTCETHLeverage:  btcEthLeverage,
		AltcoinLeverage: altcoinLeverage,
		Account: kernel.AccountInfo{
			TotalEquity:      totalEquity,
			AvailableBalance: availableBalance,
			UnrealizedPnL:    totalUnrealizedProfit,
			TotalPnL:         totalPnL,
			TotalPnLPct:      totalPnLPct,
			MarginUsed:       totalMarginUsed,
			MarginUsedPct:    marginUsedPct,
			PositionCount:    len(positionInfos),
		},
		Positions:      positionInfos,
		CandidateCoins: candidateCoins,
		CandidateDrops: cooldownDrops,
		FunnelReport:   at.strategyEngine.GetLastFunnelReport(),
		Exchange:       at.exchange,
	}

	// 7. Add recent closed trades (if store is available)
	if at.store != nil {
		// Get recent 10 closed trades for AI context. P38: system
		// trades only — the owner's exchange-synced manual trades
		// (source='sync') are not the system's track record.
		recentTrades, err := at.store.Position().GetRecentSystemTrades(at.id, 10)
		if err != nil {
			at.logWarnf("⚠️ Failed to get recent trades: %v", err)
		} else {
			logger.Infof("📊 [%s] Found %d recent closed trades for AI context", at.name, len(recentTrades))
			for _, trade := range recentTrades {
				// Convert Unix timestamps to formatted strings for AI readability
				entryTimeStr := ""
				if trade.EntryTime > 0 {
					entryTimeStr = time.Unix(trade.EntryTime, 0).UTC().Format("01-02 15:04 UTC")
				}
				exitTimeStr := ""
				if trade.ExitTime > 0 {
					exitAt := time.Unix(trade.ExitTime, 0).UTC()
					exitTimeStr = exitAt.Format("01-02 15:04 UTC")
					if trade.RealizedPnL < 0 && strategyConfig.CoinSource.IsAI500FunnelMode() && time.Since(exitAt) < 3*time.Hour {
						at.strategyEngine.RecordFunnelStopCooldown(trade.Symbol, trade.Side, exitAt)
					}
				}

				ctx.RecentOrders = append(ctx.RecentOrders, kernel.RecentOrder{
					Symbol:       trade.Symbol,
					Side:         trade.Side,
					EntryPrice:   trade.EntryPrice,
					ExitPrice:    trade.ExitPrice,
					RealizedPnL:  trade.RealizedPnL,
					PnLPct:       trade.PnLPct,
					EntryTime:    entryTimeStr,
					ExitTime:     exitTimeStr,
					HoldDuration: trade.HoldDuration,
				})
			}
		}
		// Get trading statistics for AI context (P38: system trades
		// only, same isolation as the recent-trades list above).
		stats, err := at.store.Position().GetFullSystemStats(at.id, at.initialBalance)
		if err != nil {
			at.logWarnf("⚠️ Failed to get trading stats: %v", err)
		} else if stats == nil {
			at.logWarnf("⚠️ GetFullStats returned nil")
		} else if stats.TotalTrades == 0 {
			at.logWarnf("⚠️ GetFullStats returned 0 trades")
		} else {
			ctx.TradingStats = &kernel.TradingStats{
				TotalTrades:    stats.TotalTrades,
				WinRate:        stats.WinRate,
				ProfitFactor:   stats.ProfitFactor,
				SharpeRatio:    stats.SharpeRatio,
				TotalPnL:       stats.TotalPnL,
				AvgWin:         stats.AvgWin,
				AvgLoss:        stats.AvgLoss,
				MaxDrawdownPct: stats.MaxDrawdownPct,
			}
			logger.Infof("📈 [%s] Trading stats: %d trades, %.1f%% win rate, PF=%.2f, Sharpe=%.2f, DD=%.1f%%",
				at.name, stats.TotalTrades, stats.WinRate, stats.ProfitFactor, stats.SharpeRatio, stats.MaxDrawdownPct)
		}
	} else {
		at.logWarnf("⚠️ Store is nil, cannot get recent trades")
	}

	// 8. Get quantitative data (if enabled in strategy config).
	// P46 F-09: when AI500FunnelEnabled is active, candidateCoins holds up to
	// ~35 Stage-1 symbols before Stage 2 prunes them to ~6; defer candidate
	// QuantData queries to GetFullDecisionWithStrategy post-Stage-2 so we do
	// not query ~29 Stage-2-rejected coins every cycle.
	if strategyConfig.Indicators.EnableQuantData {
		// Collect symbols to query (candidate coins when funnel is off + position coins)
		symbolsToQuery := make(map[string]bool)
		if !strategyConfig.CoinSource.AI500FunnelEnabled && !strategyConfig.CoinSource.IsAI500FunnelMode() {
			for _, coin := range candidateCoins {
				symbolsToQuery[coin.Symbol] = true
			}
		}
		for _, pos := range positionInfos {
			symbolsToQuery[pos.Symbol] = true
		}

		if len(symbolsToQuery) > 0 {
			symbols := make([]string, 0, len(symbolsToQuery))
			for sym := range symbolsToQuery {
				symbols = append(symbols, sym)
			}

			logger.Infof("📊 [%s] Fetching quantitative data for %d symbols...", at.name, len(symbols))
			ctx.QuantDataMap = at.strategyEngine.FetchQuantDataBatch(symbols)
			logger.Infof("📊 [%s] Successfully fetched quantitative data for %d symbols", at.name, len(ctx.QuantDataMap))
		}
	}

	// 9. Get OI ranking data (market-wide position changes)
	if strategyConfig.Indicators.EnableOIRanking {
		logger.Infof("📊 [%s] Fetching OI ranking data...", at.name)
		ctx.OIRankingData = at.strategyEngine.FetchOIRankingData()
		if ctx.OIRankingData != nil {
			logger.Infof("📊 [%s] OI ranking data ready: %d top, %d low positions",
				at.name, len(ctx.OIRankingData.TopPositions), len(ctx.OIRankingData.LowPositions))
		}
	}

	// 10. Get NetFlow ranking data (market-wide fund flow)
	if strategyConfig.Indicators.EnableNetFlowRanking {
		logger.Infof("💰 [%s] Fetching NetFlow ranking data...", at.name)
		ctx.NetFlowRankingData = at.strategyEngine.FetchNetFlowRankingData()
		if ctx.NetFlowRankingData != nil {
			logger.Infof("💰 [%s] NetFlow ranking data ready: inst_in=%d, inst_out=%d",
				at.name, len(ctx.NetFlowRankingData.InstitutionFutureTop), len(ctx.NetFlowRankingData.InstitutionFutureLow))
		}
	}

	// 11. Get Price ranking data (market-wide gainers/losers)
	if strategyConfig.Indicators.EnablePriceRanking {
		logger.Infof("📈 [%s] Fetching Price ranking data...", at.name)
		ctx.PriceRankingData = at.strategyEngine.FetchPriceRankingData()
		if ctx.PriceRankingData != nil {
			logger.Infof("📈 [%s] Price ranking data ready for %d durations",
				at.name, len(ctx.PriceRankingData.Durations))
		}
	}

	return ctx, nil
}

// Decision execution priority tiers (P2-T2 / MF-33). Lower runs first.
const (
	decisionPriorityClose      = 1   // close_* first: frees slots/margin
	decisionPriorityTakerOpen  = 2   // immediate-fill (taker) opens
	decisionPriorityMakerOpen  = 3   // Post-Only (GTX) maker opens: 10m fill-wait
	decisionPriorityHoldWait   = 4   // hold / wait
	decisionPriorityUnknownAct = 999 // unknown actions last
)

// decisionActionPriority returns the execution tier of d. isMaker reports
// whether an open is a Post-Only maker entry (nil => d.Route.MakerEntry).
func decisionActionPriority(d *kernel.Decision, isMaker func(*kernel.Decision) bool) int {
	switch d.Action {
	case "close_long", "close_short":
		return decisionPriorityClose
	case "open_long", "open_short":
		maker := false
		if isMaker != nil {
			maker = isMaker(d)
		} else if d.Route != nil {
			maker = d.Route.MakerEntry
		}
		if maker {
			return decisionPriorityMakerOpen
		}
		return decisionPriorityTakerOpen
	case "hold", "wait":
		return decisionPriorityHoldWait
	default:
		return decisionPriorityUnknownAct
	}
}

// sortDecisionsByPriority sorts decisions: close positions first, then taker
// opens, then Post-Only maker opens, finally hold/wait. This avoids position
// stacking overflow when changing positions.
//
// P2-T2 (MF-33): the former O(N^2) swap loop was NOT stable — it reordered
// equal-priority opens and so silently discarded ArbitrateRoutes' 3-tier
// fnv64a intra-tier slot priority. sort.SliceStable preserves the input
// order within each tier.
func sortDecisionsByPriority(decisions []kernel.Decision) []kernel.Decision {
	return sortDecisionsByPriorityWith(decisions, nil)
}

// sortDecisionsByPriorityWith is sortDecisionsByPriority with an explicit
// maker-entry classifier (the live trader passes
// at.p47MakerEntryEnabledForDecision so a global P47MakerEntry toggle is
// honoured for non-route opens too).
func sortDecisionsByPriorityWith(decisions []kernel.Decision, isMaker func(*kernel.Decision) bool) []kernel.Decision {
	if len(decisions) <= 1 {
		return decisions
	}
	sorted := make([]kernel.Decision, len(decisions))
	copy(sorted, decisions)
	prio := make([]int, len(sorted))
	for i := range sorted {
		prio[i] = decisionActionPriority(&sorted[i], isMaker)
	}
	idx := make([]int, len(sorted))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool { return prio[idx[i]] < prio[idx[j]] })
	out := make([]kernel.Decision, len(sorted))
	for i, k := range idx {
		out[i] = sorted[k]
	}
	return out
}

// ── P2-T2 (MF-33): parallel multi-slot maker submission ───────────────────

// cycleExecRecorder serializes writes to the shared cycle record from the
// parallel maker goroutines.
type cycleExecRecorder struct {
	mu     sync.Mutex
	record *store.DecisionRecord
}

func (r *cycleExecRecorder) log(line string) {
	r.mu.Lock()
	r.record.ExecutionLog = append(r.record.ExecutionLog, line)
	r.mu.Unlock()
}

func (at *AutoTrader) isTraderRunning() bool {
	at.isRunningMutex.RLock()
	defer at.isRunningMutex.RUnlock()
	return at.isRunning
}

func (at *AutoTrader) runDecisionExecution(d *kernel.Decision, actionRecord *store.DecisionAction) error {
	if at.executeDecisionFunc != nil {
		return at.executeDecisionFunc(d, actionRecord)
	}
	return at.executeDecisionWithRecord(d, actionRecord)
}

func (at *AutoTrader) runGetFullDecision(ctx *kernel.Context) (*kernel.FullDecision, error) {
	if at.getFullDecisionFunc != nil {
		return at.getFullDecisionFunc(ctx, at.mcpClient, at.strategyEngine, "balanced")
	}
	return kernel.GetFullDecisionWithStrategy(ctx, at.mcpClient, at.strategyEngine, "balanced")
}

// freshDailyLossBlockReason re-evaluates the daily-loss breaker on a fresh
// exchange balance immediately before an open is submitted (P2-T2): a
// sequential close/taker open earlier in the same cycle — or a 10m maker
// fill-wait — can move equity after the cycle-start Evaluate. Returns ""
// when the action is allowed. Non-open actions are never blocked. When the
// balance read fails the last evaluated (cycle-start) status is used.
func (at *AutoTrader) freshDailyLossBlockReason(action string) string {
	dlb := at.getDailyLossBreaker()
	if dlb == nil || !isOpenDecision(action) {
		return ""
	}
	if at.trader != nil {
		if bal, err := at.trader.GetBalance(); err == nil {
			if eq := balanceTotalEquity(bal); eq > 0 {
				dlb.Evaluate(eq)
			}
		}
	}
	if !dlb.BlocksAction(action) {
		return ""
	}
	st := dlb.Status()
	return fmt.Sprintf("daily loss limit reached (loss %.2f%% ≥ limit %.2f%% of day-start equity %.2f) — new opens blocked until next UTC day",
		st.LossPct, st.LimitPct, st.DayStartEquity)
}

// balanceTotalEquity mirrors buildTradingContext's equity derivation:
// totalEquity when reported, else totalWalletBalance + totalUnrealizedProfit.
func balanceTotalEquity(balance map[string]interface{}) float64 {
	if eq, ok := balance["totalEquity"].(float64); ok && eq > 0 {
		return eq
	}
	wallet, _ := balance["totalWalletBalance"].(float64)
	unrealized, _ := balance["totalUnrealizedProfit"].(float64)
	return wallet + unrealized
}

// executeOneCycleDecision runs the pre-trade gates and the order for one
// decision and returns its action record. Safe to call concurrently for
// distinct decisions (record writes go through rec).
func (at *AutoTrader) executeOneCycleDecision(d kernel.Decision, ctx *kernel.Context, rec *cycleExecRecorder, sleepAfterSuccess bool) store.DecisionAction {
	actionRecord := store.DecisionAction{
		Action:     d.Action,
		Symbol:     d.Symbol,
		Quantity:   0,
		Leverage:   d.Leverage,
		Price:      0,
		StopLoss:   d.StopLoss,
		TakeProfit: d.TakeProfit,
		Confidence: d.Confidence,
		Reasoning:  d.Reasoning,
		Timestamp:  time.Now().UTC(),
		Success:    false,
	}

	// Daily-loss gate: a tripped breaker blocks new opens only. Re-evaluated
	// on a fresh balance right before submission (P2-T2).
	if reason := at.freshDailyLossBlockReason(d.Action); reason != "" {
		at.logWarnf("🛑 %s %s blocked: %s", d.Symbol, d.Action, reason)
		actionRecord.Error = reason
		actionRecord.Blocked = true
		rec.log(fmt.Sprintf("🛑 %s %s blocked: %s", d.Symbol, d.Action, reason))
		return actionRecord
	}
	if reason, auditLine := at.tradeThrottleEvaluate(d, ctx); reason != "" {
		at.logWarnf("🧊 %s %s blocked: %s", d.Symbol, d.Action, reason)
		actionRecord.Error = reason
		actionRecord.Blocked = true
		rec.log(fmt.Sprintf("🧊 %s %s blocked: %s", d.Symbol, d.Action, reason))
		return actionRecord
	} else if auditLine != "" {
		at.logInfof("%s", auditLine)
		rec.log(auditLine)
	}
	if err := at.runDecisionExecution(&d, &actionRecord); err != nil {
		if IsPriceDriftBlocked(err) || IsMakerEntryAbandoned(err) {
			at.logWarnf("⏱️ %s %s blocked: %v", d.Symbol, d.Action, err)
			actionRecord.Error = err.Error()
			actionRecord.Blocked = true
			rec.log(fmt.Sprintf("⏱️ %s %s blocked: %v", d.Symbol, d.Action, err))
		} else {
			at.logErrorf("❌ Failed to execute decision (%s %s): %v", d.Symbol, d.Action, err)
			actionRecord.Error = err.Error()
			rec.log(fmt.Sprintf("❌ %s %s failed: %v", d.Symbol, d.Action, err))
		}
	} else {
		actionRecord.Success = true
		rec.log(fmt.Sprintf("✓ %s %s succeeded", d.Symbol, d.Action))
		if sleepAfterSuccess {
			// Brief delay after successful execution
			delay := at.postExecDelay
			if delay <= 0 {
				delay = 1 * time.Second
			}
			time.Sleep(delay)
		}
	}
	return actionRecord
}

// executeSortedDecisions executes priority-sorted decisions and appends their
// action records to record.Decisions in sorted order.
//
// P2-T2 (MF-33): close_* and taker open_* run sequentially first. When >= 2
// Post-Only maker opens are queued in the same cycle they are launched
// concurrently under a sync.WaitGroup: each executeP47MakerOpen serializes
// its Step-1 slot/margin checks + GTX submission under at.orderMu and
// releases orderMu for the Step-2 fill poll, so all maker orders are
// submitted within milliseconds and the cycle waits max(timeout) instead
// of N × timeout. hold/wait/unknown actions run last, sequentially.
func (at *AutoTrader) executeSortedDecisions(sorted []kernel.Decision, ctx *kernel.Context, record *store.DecisionRecord) {
	rec := &cycleExecRecorder{record: record}
	isMaker := at.p47MakerEntryEnabledForDecision

	var before, makers, after []kernel.Decision
	for _, d := range sorted {
		switch p := decisionActionPriority(&d, isMaker); {
		case p < decisionPriorityMakerOpen:
			before = append(before, d)
		case p == decisionPriorityMakerOpen:
			makers = append(makers, d)
		default:
			after = append(after, d)
		}
	}

	runSequential := func(ds []kernel.Decision) bool {
		for _, d := range ds {
			// Check if trader is stopped before each decision (allow immediate stop during execution)
			if !at.isTraderRunning() {
				at.logInfof("⏹ Trader stopped during decision execution, aborting remaining decisions")
				return false
			}
			ar := at.executeOneCycleDecision(d, ctx, rec, true)
			rec.mu.Lock()
			record.Decisions = append(record.Decisions, ar)
			rec.mu.Unlock()
		}
		return true
	}

	if !runSequential(before) {
		return
	}

	if len(makers) >= 2 {
		if !at.isTraderRunning() {
			at.logInfof("⏹ Trader stopped during decision execution, aborting remaining decisions")
			return
		}
		at.logInfof("⚡ Submitting %d Post-Only maker opens in parallel", len(makers))
		rec.log(fmt.Sprintf("⚡ %d Post-Only maker opens submitted in parallel", len(makers)))
		results := make([]store.DecisionAction, len(makers))
		var wg sync.WaitGroup
		for i := range makers {
			wg.Add(1)
			go func(i int, d kernel.Decision) {
				defer wg.Done()
				results[i] = at.executeOneCycleDecision(d, ctx, rec, false)
			}(i, makers[i])
		}
		wg.Wait()
		rec.mu.Lock()
		record.Decisions = append(record.Decisions, results...)
		rec.mu.Unlock()
	} else if !runSequential(makers) {
		return
	}

	runSequential(after)
}

// ── P2-T2 (MF-27 / B2-OPT03): structured decision_records fields ──────────

const (
	cycleSkipNoCandidates         = "no_candidates"
	cycleSkipEngineSkipped        = "engine_skipped"
	cycleSkipDailyLossTrippedFlat = "daily_loss_tripped_flat"
)

// isOffHourCadenceScan reports whether this cycle's empty candidate set is
// solely due to the hourly P47-H1 / Multi-Route cadence gate (outside the
// [HH:00, HH:window) window or the hour already evaluated).
func (at *AutoTrader) isOffHourCadenceScan() bool {
	if at.strategyEngine == nil {
		return false
	}
	hourly := false
	at.configMu.RLock()
	if cfg := at.strategyEngine.GetConfig(); cfg != nil {
		hourly = cfg.CoinSource.P47H1Enabled || cfg.CoinSource.MultiRouteEnabled
	}
	at.configMu.RUnlock()
	return hourly && at.strategyEngine.CadenceSuppressedLastSelect()
}

func (at *AutoTrader) accountSnapshotFromContext(ctx *kernel.Context) store.AccountSnapshot {
	if ctx == nil {
		return store.AccountSnapshot{InitialBalance: at.initialBalance}
	}
	return store.AccountSnapshot{
		TotalBalance:          ctx.Account.TotalEquity,
		AvailableBalance:      ctx.Account.AvailableBalance,
		TotalUnrealizedProfit: ctx.Account.UnrealizedPnL,
		PositionCount:         ctx.Account.PositionCount,
		MarginUsedPct:         ctx.Account.MarginUsedPct,
		InitialBalance:        at.initialBalance,
	}
}

func positionSnapshotsFromContext(ctx *kernel.Context) []store.PositionSnapshot {
	if ctx == nil {
		return []store.PositionSnapshot{}
	}
	out := make([]store.PositionSnapshot, 0, len(ctx.Positions))
	for _, p := range ctx.Positions {
		out = append(out, store.PositionSnapshot{
			Symbol:           p.Symbol,
			Side:             p.Side,
			PositionAmt:      p.Quantity,
			EntryPrice:       p.EntryPrice,
			MarkPrice:        p.MarkPrice,
			UnrealizedProfit: p.UnrealizedPnL,
			Leverage:         float64(p.Leverage),
			LiquidationPrice: p.LiquidationPrice,
		})
	}
	return out
}

// droppedDecisionRecord is one entry of decision_records.dropped_decisions_json.
type droppedDecisionRecord struct {
	Kind string `json:"kind"` // "dropped" (kernel validation) | "vetoed" (LLM veto)
	kernel.DroppedDecision
}

// encodeDroppedDecisionsJSON serializes the kernel DroppedDecisions and P47 /
// Multi-Route VetoedDecisions (with their pre-mutation proposals) as a JSON
// array; "[]" when there are none.
func encodeDroppedDecisionsJSON(fd *kernel.FullDecision) string {
	if fd == nil {
		return "[]"
	}
	out := make([]droppedDecisionRecord, 0, len(fd.DroppedDecisions)+len(fd.VetoedDecisions))
	for _, d := range fd.DroppedDecisions {
		out = append(out, droppedDecisionRecord{Kind: "dropped", DroppedDecision: d})
	}
	for _, d := range fd.VetoedDecisions {
		out = append(out, droppedDecisionRecord{Kind: "vetoed", DroppedDecision: d})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "[]"
	}
	return string(raw)
}
