package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Standalone Multi-Route BucketShadowService (MULTI-ROUTE-DESIGN.md §5.4, §7.3–§7.5)
//
// Read-Only Trading-Path Isolation:
//   - Works completely independently of AutoTrader.isRunning (runs while Trader
//     BX is stopped; zero exchange trading credentials or order endpoints exist
//     on this type).
//   - 100% Default-OFF: Enabled=false and every bucket flag defaults to false.
//     Unless explicitly enabled per bucket, EvaluateHourOnce and Run are no-ops.
//   - Persists shadow signals & hourly coverage honesty counters to SQLite
//     (`bucket_shadow_signals`, `bucket_hourly_telemetry`) and optional JSONL
//     file, and grades matured (`>= t + 12h02m`) signals on exact 1m klines
//     (Taker 0.15% net R + Simulated Post-Only Maker 10m fill / 0.05% net R).
// ============================================================================

const (
	BucketShadowStateSystemConfigKey = "multi_route.bucket_shadow_state_v1"

	DefaultShadowTickInterval       = 30 * time.Second
	DefaultShadowMaturityBuffer     = 2 * time.Minute // grade at >= t + 12h02m (§5.4)
	DefaultShadowMaxGradesPerTick   = 15
	DefaultShadowTakerRoundTripFee  = 0.0015 // 0.15% round-trip taker friction
	DefaultShadowMakerRoundTripFee  = 0.0005 // 0.05% round-trip maker entry + time exit friction
	DefaultShadowMakerWindowMinutes = 10
	DefaultShadow1hKlineLimit       = 180 // covers >=168 short maturity + ATR56 + ATR14
	DefaultShadow1mKlineLimit       = 745 // covers 12h (720m) + 10m maker fill delay + slack
)

// ParseEnabledShadowBuckets parses a comma-separated list of bucket IDs (e.g.
// "p47_h1,b3_overhang_short") into a normalized map. An empty string yields an
// empty map (all buckets OFF).
func ParseEnabledShadowBuckets(csv string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(csv, ",") {
		b := strings.ToLower(strings.TrimSpace(part))
		if b != "" {
			out[b] = true
		}
	}
	return out
}

// BucketShadowConfig configures BucketShadowService. Zero value is 100% OFF.
type BucketShadowConfig struct {
	Enabled                 bool
	EnabledBuckets          map[string]bool // per-bucket enable flags (default OFF)
	LogFilePath             string          // optional JSONL file output alongside SQLite DB
	TickInterval            time.Duration
	EnforceCycleSyncBarrier bool
	MaxGradesPerTick        int
	TakerRoundTripFee       float64
	MakerRoundTripFee       float64
	MakerWindowMinutes      int

	// Injectable hooks for deterministic offline / SQLite tests (nil = live defaults).
	NowFunc       func() time.Time
	Fetch1hKlines func(symbol string, limit int) ([]market.Kline, error)
	Fetch1mKlines func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error)
	CycleSyncFunc func(evalTime, evalHour, latestSnapAt time.Time) (ready bool, reason string)
}

// BucketShadowCycleReport summarizes one hourly shadow evaluation pass.
type BucketShadowCycleReport struct {
	Inert           bool                               `json:"inert"`
	Deferred        bool                               `json:"deferred,omitempty"`
	DeferReason     string                             `json:"defer_reason,omitempty"`
	AlreadyRanHour  bool                               `json:"already_ran_hour,omitempty"`
	EvalTime        time.Time                          `json:"eval_time"`
	EvalHour        time.Time                          `json:"eval_hour"`
	SignalsSaved    int                                `json:"signals_saved"`
	Signals         []store.BucketShadowSignal         `json:"signals,omitempty"`
	BucketTelemetry map[string]BucketCoverageTelemetry `json:"bucket_telemetry,omitempty"`
	CoverageAlerts  []string                           `json:"coverage_alerts,omitempty"`
}

// BucketShadowService runs standalone hourly shadow evaluation and 1m post-hoc
// grading across explicitly enabled buckets.
type BucketShadowService struct {
	st         *store.Store
	board      *localdata.Provider
	cfg        BucketShadowConfig
	evaluators []BucketEvaluator

	mu                sync.Mutex
	fileMu            sync.Mutex
	lastEvaluatedHour time.Time
	bucketCooldowns   map[string]map[string]time.Time // bucketID -> "SYM|dir" -> triggerTime
	stateLoaded       bool
}

// NewBucketShadowService constructs a standalone BucketShadowService.
func NewBucketShadowService(st *store.Store, board *localdata.Provider, cfg BucketShadowConfig) *BucketShadowService {
	if board == nil && st != nil {
		board = localdata.NewProvider(st.MarketData())
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = DefaultShadowTickInterval
	}
	if cfg.MaxGradesPerTick <= 0 {
		cfg.MaxGradesPerTick = DefaultShadowMaxGradesPerTick
	}
	if cfg.TakerRoundTripFee <= 0 {
		cfg.TakerRoundTripFee = DefaultShadowTakerRoundTripFee
	}
	if cfg.MakerRoundTripFee <= 0 {
		cfg.MakerRoundTripFee = DefaultShadowMakerRoundTripFee
	}
	if cfg.MakerWindowMinutes <= 0 {
		cfg.MakerWindowMinutes = DefaultShadowMakerWindowMinutes
	}
	if cfg.NowFunc == nil {
		cfg.NowFunc = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Fetch1hKlines == nil {
		cfg.Fetch1hKlines = func(symbol string, limit int) ([]market.Kline, error) {
			return market.GetKlinesFromBinance(symbol, "1h", limit)
		}
	}
	if cfg.Fetch1mKlines == nil {
		cfg.Fetch1mKlines = func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error) {
			return market.NewAPIClient().GetKlinesRange(market.Normalize(symbol), "1m", startMs, endMs, limit)
		}
	}
	return &BucketShadowService{
		st:              st,
		board:           board,
		cfg:             cfg,
		evaluators:      DefaultBucketEvaluators(),
		bucketCooldowns: make(map[string]map[string]time.Time),
	}
}

func (s *BucketShadowService) hasAnyEnabledBucket() bool {
	if s == nil || !s.cfg.Enabled || len(s.cfg.EnabledBuckets) == 0 {
		return false
	}
	for _, on := range s.cfg.EnabledBuckets {
		if on {
			return true
		}
	}
	return false
}

func (s *BucketShadowService) loadStateLocked() {
	if s.stateLoaded {
		return
	}
	s.stateLoaded = true
	if s.st == nil {
		return
	}
	raw, err := s.st.GetSystemConfig(BucketShadowStateSystemConfigKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return
	}
	var persisted struct {
		LastEvaluatedHour int64                       `json:"last_evaluated_hour"`
		BucketCooldowns   map[string]map[string]int64 `json:"bucket_cooldowns"`
	}
	if err := json.Unmarshal([]byte(raw), &persisted); err != nil {
		return
	}
	if persisted.LastEvaluatedHour > 0 {
		s.lastEvaluatedHour = time.Unix(persisted.LastEvaluatedHour, 0).UTC()
	}
	for bID, m := range persisted.BucketCooldowns {
		if s.bucketCooldowns[bID] == nil {
			s.bucketCooldowns[bID] = make(map[string]time.Time, len(m))
		}
		for k, ts := range m {
			s.bucketCooldowns[bID][k] = time.Unix(ts, 0).UTC()
		}
	}
}

func (s *BucketShadowService) saveStateLocked(now time.Time) {
	if s.st == nil {
		return
	}
	payload := struct {
		LastEvaluatedHour int64                       `json:"last_evaluated_hour"`
		BucketCooldowns   map[string]map[string]int64 `json:"bucket_cooldowns"`
	}{
		BucketCooldowns: make(map[string]map[string]int64, len(s.bucketCooldowns)),
	}
	if !s.lastEvaluatedHour.IsZero() {
		payload.LastEvaluatedHour = s.lastEvaluatedHour.Unix()
	}
	for bID, m := range s.bucketCooldowns {
		sub := make(map[string]int64, len(m))
		for k, t := range m {
			if !now.IsZero() && now.Sub(t) > 2*RouteCooldownDuration {
				delete(m, k)
				continue
			}
			sub[k] = t.Unix()
		}
		if len(sub) > 0 {
			payload.BucketCooldowns[bID] = sub
		}
	}
	if raw, err := json.Marshal(payload); err == nil {
		_ = s.st.SetSystemConfig(BucketShadowStateSystemConfigKey, string(raw))
	}
}

func (s *BucketShadowService) appendJSONLLog(recordType string, payload interface{}) {
	path := strings.TrimSpace(s.cfg.LogFilePath)
	if path == "" {
		return
	}
	envelope := map[string]interface{}{
		"ts":      s.cfg.NowFunc().UTC().Format(time.RFC3339),
		"type":    recordType,
		"payload": payload,
	}
	line, err := json.Marshal(envelope)
	if err != nil {
		return
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		logger.Warnf("⚠️ [BucketShadow] failed to open log file %s: %v", path, err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// Run starts the standalone shadow evaluation & 1m grading loop until ctx is
// cancelled. Fires hourly evaluations at >= HH:00:15 UTC and checks for matured
// 12h signals on each tick. Immediately returns if disabled (default-off).
func (s *BucketShadowService) Run(ctx context.Context) {
	if !s.hasAnyEnabledBucket() {
		return
	}
	logger.Infof("🔭 [BucketShadow] standalone shadow service started (buckets=%v, log_file=%q)",
		s.cfg.EnabledBuckets, s.cfg.LogFilePath)

	s.tickOnce()
	ticker := time.NewTicker(s.cfg.TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tickOnce()
		}
	}
}

func (s *BucketShadowService) tickOnce() {
	now := s.cfg.NowFunc().UTC()
	hourStart := now.Truncate(time.Hour)
	// §5.4: Schedule fires at >= HH:00:15 UTC within the 10-minute top-of-hour window.
	if elapsed := now.Sub(hourStart); elapsed >= 15*time.Second && elapsed < RouteOnHourWindow {
		if _, err := s.EvaluateHourOnce(now); err != nil {
			logger.Warnf("⚠️ [BucketShadow] hourly evaluation error at %s: %v", now.Format(time.RFC3339), err)
		}
	}
	if _, err := s.GradePendingOnce(now); err != nil {
		logger.Warnf("⚠️ [BucketShadow] pending 1m grading error at %s: %v", now.Format(time.RFC3339), err)
	}
}

// EvaluateHourOnce evaluates all explicitly enabled shadow buckets at evalTime,
// fetches 1h klines ONLY for pre-ATR survivors (plus target-cohort compressed
// check symbols when needed), persists shadow signals + hourly telemetry to DB
// and optional JSONL file, and checks trailing 6h coverage decay (§5.4, §7.4).
// mergeDBCoverageTelemetry overlays DB-domain coverage counts (DeferATR pass)
// onto the full-pass telemetry, preserving exact post-ATR triggered counts
// and the conservation law. Coverage counts come from the DeferATR pass
// unconditionally: the full pass only fetches ATR for survivors, so its
// ready counts are systematically understated (the previous conditional
// merge kept broken target-cohort numbers when eligible counts were equal
// and fired false COVERAGE-DECAY alerts, 2026-12-13).
func mergeDBCoverageTelemetry(tel, dbTel BucketCoverageTelemetry) BucketCoverageTelemetry {
	tel.EligibleN = dbTel.EligibleN
	tel.DataReadyN = dbTel.DataReadyN
	tel.GlobalDataReadyPct = dbTel.GlobalDataReadyPct
	tel.TargetCohortEligibleN = dbTel.TargetCohortEligibleN
	tel.TargetCohortReadyN = dbTel.TargetCohortReadyN
	tel.TargetCohortDataReadyPct = dbTel.TargetCohortDataReadyPct
	tel.CoverageCompromised = (tel.EligibleN > 0 && tel.GlobalDataReadyPct < RouteGlobalCoverageMinPct) ||
		(tel.TargetCohortEligibleN > 0 && tel.TargetCohortDataReadyPct < RouteTargetCoverageMinPct)
	return tel
}

func (s *BucketShadowService) EvaluateHourOnce(evalTime time.Time) (*BucketShadowCycleReport, error) {
	evalTime = evalTime.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	report := &BucketShadowCycleReport{
		EvalTime:        evalTime,
		EvalHour:        evalHour,
		BucketTelemetry: make(map[string]BucketCoverageTelemetry),
	}
	if !s.hasAnyEnabledBucket() {
		report.Inert = true
		return report, nil
	}
	if s.board == nil {
		return nil, fmt.Errorf("bucket shadow service missing localdata board provider")
	}

	s.mu.Lock()
	s.loadStateLocked()
	if !s.lastEvaluatedHour.IsZero() && s.lastEvaluatedHour.UTC().Truncate(time.Hour).Equal(evalHour) {
		s.mu.Unlock()
		report.AlreadyRanHour = true
		return report, nil
	}
	cdSnapshot := make(map[string]map[string]time.Time, len(s.bucketCooldowns))
	for bID, m := range s.bucketCooldowns {
		cp := make(map[string]time.Time, len(m))
		for k, v := range m {
			cp[k] = v
		}
		cdSnapshot[bID] = cp
	}
	s.mu.Unlock()

	uData, err := s.board.LoadRouteUniverseData(evalTime, P47H1MinQuoteVolumeUSD, RouteMaxSnapshotStaleness, localdata.RouteLookbackWindow)
	if err != nil {
		return nil, fmt.Errorf("load shadow universe data: %w", err)
	}
	if uData == nil || len(uData.Snapshots) == 0 {
		report.Deferred = true
		report.DeferReason = "no causal market_snapshots available"
		return report, nil
	}

	// §7.3 #2 Post-Restart Cycle-Sync Barrier (retries up to HH:04:30 UTC).
	if s.cfg.CycleSyncFunc != nil {
		if ready, reason := s.cfg.CycleSyncFunc(evalTime, evalHour, uData.LatestCapturedAt); !ready {
			report.Deferred = true
			report.DeferReason = reason
			return report, nil
		}
	} else if s.cfg.EnforceCycleSyncBarrier {
		if ready, reason := CheckPostRestartCycleSyncBarrier(evalTime, evalHour, uData.LatestCapturedAt, true); !ready {
			report.Deferred = true
			report.DeferReason = reason
			return report, nil
		}
	}

	symInputs := BuildRouteSymbolInputs(uData)
	symIdxByNorm := make(map[string]int, len(symInputs))
	for i := range symInputs {
		symIdxByNorm[market.Normalize(symInputs[i].Symbol)] = i
	}

	// Pass 1: Pre-ATR DB screening across enabled buckets to identify which
	// symbols actually require 1h klines (`~2–10` req/hour per §5.4).
	need1hKlines := make(map[string]bool)
	for _, ev := range s.evaluators {
		if !s.cfg.EnabledBuckets[ev.BucketID()] {
			continue
		}
		preOut := ev.Evaluate(RouteEvalInput{
			EvalTime:  evalTime,
			Symbols:   symInputs,
			Cooldowns: cdSnapshot[ev.BucketID()],
			DeferATR:  true,
		})
		for _, sig := range preOut.Signals {
			need1hKlines[market.Normalize(sig.Symbol)] = true
		}
	}

	if len(need1hKlines) > 0 && s.cfg.Fetch1hKlines != nil {
		symsToFetch := make([]string, 0, len(need1hKlines))
		for sym := range need1hKlines {
			symsToFetch = append(symsToFetch, sym)
		}
		sort.Strings(symsToFetch)
		for _, sym := range symsToFetch {
			idx, exists := symIdxByNorm[sym]
			if !exists || len(symInputs[idx].Bars1h) > 0 {
				continue
			}
			klines, kErr := s.cfg.Fetch1hKlines(sym, DefaultShadow1hKlineLimit)
			if kErr != nil {
				logger.Warnf("⚠️ [BucketShadow] 1h kline fetch failed for %s: %v", sym, kErr)
				continue
			}
			bars := make([]market.KlineBar, len(klines))
			for j := range klines {
				bars[j] = market.KlineBar{
					Time:   klines[j].OpenTime,
					Open:   klines[j].Open,
					High:   klines[j].High,
					Low:    klines[j].Low,
					Close:  klines[j].Close,
					Volume: klines[j].Volume,
				}
			}
			symInputs[idx].Bars1h = bars
		}
	}

	// Pass 2: Full zero-lookahead evaluation with 1h ATR/maturity verification.
	// Note: for coverage telemetry honesty on non-survivors whose 1h klines were
	// intentionally not fetched over HTTP (`DeferATR` optimization), we compute
	// DB-domain coverage from pre-ATR readiness and exact post-ATR signal firing!
	var allSignals []RouteSignal
	nextCooldowns := make(map[string]map[string]time.Time, len(s.evaluators))

	for _, ev := range s.evaluators {
		bID := ev.BucketID()
		if !s.cfg.EnabledBuckets[bID] {
			continue
		}
		// Evaluate DB readiness across entire universe (DeferATR=true) for accurate
		// universe-wide DB coverage denominator without fetching 150 1h klines/hr,
		// unless Bars1h were already injected on all symbols (e.g. offline replay/tests).
		allHaveBars := len(symInputs) > 0
		for i := range symInputs {
			if len(symInputs[i].Bars1h) == 0 && symInputs[i].ATR14_1h <= 0 {
				allHaveBars = false
				break
			}
		}

		fullOut := ev.Evaluate(RouteEvalInput{
			EvalTime:  evalTime,
			Symbols:   symInputs,
			Cooldowns: cdSnapshot[bID],
			DeferATR:  false,
		})
		tel := fullOut.Telemetry
		if !allHaveBars {
			dbTelOut := ev.Evaluate(RouteEvalInput{
				EvalTime:  evalTime,
				Symbols:   symInputs,
				Cooldowns: cdSnapshot[bID],
				DeferATR:  true,
			})
			tel = mergeDBCoverageTelemetry(tel, dbTelOut.Telemetry)
		}

		nextCooldowns[bID] = fullOut.NextCooldowns
		report.BucketTelemetry[bID] = tel
		allSignals = append(allSignals, fullOut.Signals...)

		if s.st != nil {
			rcJSON, _ := json.Marshal(tel.ReasonCounts)
			telRow := &store.BucketHourlyTelemetryRow{
				BucketID:                 bID,
				RuleHash:                 ev.RuleHash(),
				EvalHourUnix:             evalHour.Unix(),
				UniverseTotal:            tel.UniverseTotal,
				EligibleN:                tel.EligibleN,
				DataReadyN:               tel.DataReadyN,
				GlobalDataReadyPct:       tel.GlobalDataReadyPct,
				TargetCohortEligibleN:    tel.TargetCohortEligibleN,
				TargetCohortReadyN:       tel.TargetCohortReadyN,
				TargetCohortDataReadyPct: tel.TargetCohortDataReadyPct,
				TriggeredN:               tel.TriggeredN,
				TriggeredLongN:           tel.TriggeredLongN,
				TriggeredShortN:          tel.TriggeredShortN,
				BreadthLongPct:           tel.BreadthLongPct,
				BreadthShortPct:          tel.BreadthShortPct,
				IsBreadthStorm:           tel.IsBreadthStorm,
				CoverageCompromised:      tel.CoverageCompromised,
				ConservationOK:           tel.ConservationOK,
				ReasonCountsJSON:         string(rcJSON),
			}
			if err := s.st.BucketShadow().SaveHourlyTelemetry(telRow); err != nil {
				return nil, err
			}

			// §7.4 Trailing 6h coverage decay guard
			since6h := evalHour.Add(-5 * time.Hour).Unix() // inclusive 6 hourly ticks [H-5h..H]
			if trail, tErr := s.st.BucketShadow().TrailingCoverageSummary(bID, since6h); tErr == nil && trail.HoursEvaluated6h > 0 {
				if (trail.EligibleSum6h > 0 && trail.GlobalDataReadyPct < RouteGlobalCoverageMinPct) ||
					(trail.TargetEligibleSum6h > 0 && trail.TargetCohortDataReadyPct < RouteTargetCoverageMinPct) {
					alert := fmt.Sprintf("[CRITICAL][BUCKET-COVERAGE-DECAY] bucket=%s hour=%s trailing_6h_hours=%d global_ready=%.1f%% (min %.1f%%) target_cohort_ready=%.1f%% (min %.1f%%)",
						bID, evalHour.Format(time.RFC3339), trail.HoursEvaluated6h,
						trail.GlobalDataReadyPct, RouteGlobalCoverageMinPct,
						trail.TargetCohortDataReadyPct, RouteTargetCoverageMinPct)
					logger.Errorf("%s", alert)
					report.CoverageAlerts = append(report.CoverageAlerts, alert)
				}
			}
		}
		s.appendJSONLLog("bucket_hourly_telemetry", tel)
	}

	// Compute §3.1 cross-bucket shadow conflict dispositions without dropping any signal.
	dispositions := ComputeShadowDispositions(allSignals, nil)
	coBucketsBySymDir := make(map[string][]string)
	for _, sig := range allSignals {
		sdKey := sig.Symbol + "|" + sig.Direction
		coBucketsBySymDir[sdKey] = append(coBucketsBySymDir[sdKey], sig.BucketID)
	}
	for k := range coBucketsBySymDir {
		sort.Strings(coBucketsBySymDir[k])
	}

	for _, sig := range allSignals {
		dKey := sig.BucketID + "|" + sig.Symbol + "|" + sig.Direction
		disp := dispositions[dKey]
		if disp == "" {
			disp = RouteDispositionStandaloneShadow
		}
		coJSON, _ := json.Marshal(coBucketsBySymDir[sig.Symbol+"|"+sig.Direction])
		featJSON, _ := json.Marshal(sig.Features)

		dbRow := store.BucketShadowSignal{
			BucketID:             sig.BucketID,
			RuleHash:             sig.RuleHash,
			Symbol:               sig.Symbol,
			Direction:            sig.Direction,
			EvalHourUnix:         evalHour.Unix(),
			TriggerTime:          sig.TriggerTime,
			SnapshotAt:           sig.SnapshotAt,
			EntryRefPrice:        sig.EntryRefPrice,
			MarkPrice:            sig.MarkPrice,
			ATR14_1h:             sig.ATR14_1h,
			StopDistance:         sig.StopDistance,
			StopLoss:             sig.StopLoss,
			TimeExitHours:        sig.TimeExitHours,
			MakerEntryConfigured: sig.MakerEntry,
			QuoteVolume24h:       sig.QuoteVolume24h,
			OpenInterestValueUSD: sig.OpenInterestValueUSD,
			FundingRate:          sig.FundingRate,
			RouteDisposition:     disp,
			CoBucketsJSON:        string(coJSON),
			IsBreadthStorm:       sig.IsBreadthStorm,
			VetoStatus:           store.ShadowVetoNotEvaluated,
			FeaturesJSON:         string(featJSON),
			Status:               store.BucketShadowStatusPending,
			MakerSimStatus:       store.MakerSimStatusNotEvaluated,
		}
		if s.st != nil {
			if err := s.st.BucketShadow().UpsertSignal(&dbRow); err != nil {
				return nil, err
			}
		}
		s.appendJSONLLog("bucket_shadow_signal", dbRow)
		report.Signals = append(report.Signals, dbRow)
		report.SignalsSaved++
	}

	s.mu.Lock()
	for bID, m := range nextCooldowns {
		s.bucketCooldowns[bID] = m
	}
	s.lastEvaluatedHour = evalHour
	s.saveStateLocked(evalTime)
	s.mu.Unlock()

	logger.Infof("🔭 [BucketShadow] evaluated hour=%s enabled_buckets=%d signals=%d alerts=%d",
		evalHour.Format(time.RFC3339), len(report.BucketTelemetry), report.SignalsSaved, len(report.CoverageAlerts))
	return report, nil
}

// GradePendingOnce fetches 1m klines and scores matured (`>= t + 12h02m`)
// pending shadow signals on both Taker and Simulated Post-Only Maker tracks (§5.4).
func (s *BucketShadowService) GradePendingOnce(now time.Time) (int, error) {
	if !s.hasAnyEnabledBucket() || s.st == nil {
		return 0, nil
	}
	pending, err := s.st.BucketShadow().ListPendingMaturedSignals(now.UTC(), DefaultShadowMaturityBuffer, s.cfg.MaxGradesPerTick)
	if err != nil {
		return 0, err
	}
	if len(pending) == 0 {
		return 0, nil
	}

	gradedCount := 0
	for i := range pending {
		row := pending[i]
		horizonHours := row.TimeExitHours
		if horizonHours <= 0 {
			horizonHours = store.DefaultRouteTimeExitHours
		}
		startMs := row.EvalHourUnix * 1000
		makerSlackMs := int64(s.cfg.MakerWindowMinutes+5) * 60_000
		endMs := startMs + int64(horizonHours*3600_000) + makerSlackMs

		klines1m, kErr := s.cfg.Fetch1mKlines(row.Symbol, startMs, endMs, DefaultShadow1mKlineLimit)
		if kErr != nil {
			logger.Warnf("⚠️ [BucketShadow] 1m kline fetch failed for signal id=%d (%s %s): %v",
				row.ID, row.Symbol, row.BucketID, kErr)
			continue
		}

		grade, ok := GradeShadowSignal1m(row, klines1m, s.cfg.TakerRoundTripFee, s.cfg.MakerRoundTripFee, s.cfg.MakerWindowMinutes, now.UTC())
		if !ok {
			// If more than 48h past horizon and 1m data is permanently absent, expire cleanly.
			if now.UTC().Unix() > row.EvalHourUnix+int64(horizonHours*3600)+48*3600 {
				_ = s.st.BucketShadow().MarkSignalExpired(row.ID, "insufficient_1m_klines_past_48h_grace")
			}
			continue
		}
		if err := s.st.BucketShadow().MarkSignalGraded(row.ID, grade); err != nil {
			return gradedCount, err
		}
		s.appendJSONLLog("bucket_shadow_graded", map[string]interface{}{
			"signal_id": row.ID,
			"bucket_id": row.BucketID,
			"symbol":    row.Symbol,
			"direction": row.Direction,
			"grade":     grade,
		})
		gradedCount++
	}
	return gradedCount, nil
}

// GradeShadowSignal1m is a pure deterministic 1m path & Post-Only maker fill
// grader implementing MULTI-ROUTE-DESIGN.md §5.4:
//   - Taker track: entry at EntryRefPrice at t = EvalHourUnix; scans closed 1m
//     bars in [t, t+12h); same-bar SL touch = -1.00R gross; 0.15% fee-net R.
//   - Simulated Post-Only Maker track: inspects [t, t+10m) 1m bars:
//     * Would-cross -5022 reject at t+0 if first 1m open already crossed
//       (Open < EntryRef for LONG, Open > EntryRef for SHORT);
//     * Otherwise fills at EntryRef on first bar trading at/through EntryRef
//       (Low <= EntryRef for LONG, High >= EntryRef for SHORT), else abandoned_timeout;
//     * If filled at t_fill, grades [t_fill, t_fill+12h) against EntryRef -+ 1R
//       with 0.05% fee-net R.
func GradeShadowSignal1m(
	sig store.BucketShadowSignal,
	klines1m []market.Kline,
	takerFee, makerFee float64,
	makerWindowMins int,
	gradedAt time.Time,
) (store.BucketShadowGradeUpdate, bool) {
	var zero store.BucketShadowGradeUpdate
	if sig.EntryRefPrice <= 0 || sig.StopDistance <= 0 || sig.StopLoss <= 0 || len(klines1m) == 0 {
		return zero, false
	}
	if takerFee < 0 {
		takerFee = DefaultShadowTakerRoundTripFee
	}
	if makerFee < 0 {
		makerFee = DefaultShadowMakerRoundTripFee
	}
	if makerWindowMins <= 0 {
		makerWindowMins = DefaultShadowMakerWindowMinutes
	}

	// Filter to valid 1m bars and sort/dedup ascending by OpenTime.
	bars := make([]market.Kline, 0, len(klines1m))
	for _, k := range klines1m {
		if k.OpenTime <= 0 || k.Open <= 0 || k.High <= 0 || k.Low <= 0 || k.Close <= 0 || k.High < k.Low {
			continue
		}
		bars = append(bars, k)
	}
	if len(bars) == 0 {
		return zero, false
	}
	sort.SliceStable(bars, func(i, j int) bool { return bars[i].OpenTime < bars[j].OpenTime })
	dedup := bars[:1]
	for i := 1; i < len(bars); i++ {
		if bars[i].OpenTime != dedup[len(dedup)-1].OpenTime {
			dedup = append(dedup, bars[i])
		} else {
			dedup[len(dedup)-1] = bars[i]
		}
	}
	bars = dedup

	horizonHours := sig.TimeExitHours
	if horizonHours <= 0 {
		horizonHours = store.DefaultRouteTimeExitHours
	}
	const oneMinMs int64 = 60_000
	t0Ms := sig.EvalHourUnix * 1000
	horizonMs := int64(horizonHours * 3600_000)
	tEndMs := t0Ms + horizonMs
	isLong := strings.EqualFold(sig.Direction, "long")
	stopPct := sig.StopDistance / sig.EntryRefPrice
	if stopPct <= 0 {
		return zero, false
	}

	// Collect closed 1m bars in [t0, t0 + horizon).
	takerBars := make([]market.Kline, 0, len(bars))
	for _, b := range bars {
		if b.OpenTime >= t0Ms && b.OpenTime+oneMinMs <= tEndMs {
			takerBars = append(takerBars, b)
		}
	}
	if len(takerBars) == 0 {
		return zero, false
	}

	// 1. Score Taker Track
	takerReason := "time_exit"
	takerExitPrice := takerBars[len(takerBars)-1].Close
	takerExitUnix := (takerBars[len(takerBars)-1].OpenTime + oneMinMs) / 1000
	var takerGrossR float64
	maxMFE := 0.0
	minMAE := 0.0

	for idx, b := range takerBars {
		var favR, advR float64
		var hitSL bool
		if isLong {
			favR = (b.High - sig.EntryRefPrice) / sig.StopDistance
			advR = (b.Low - sig.EntryRefPrice) / sig.StopDistance
			hitSL = b.Low <= sig.StopLoss
		} else {
			favR = (sig.EntryRefPrice - b.Low) / sig.StopDistance
			advR = (sig.EntryRefPrice - b.High) / sig.StopDistance
			hitSL = b.High >= sig.StopLoss
		}
		if idx == 0 || favR > maxMFE {
			maxMFE = favR
		}
		if idx == 0 || advR < minMAE {
			minMAE = advR
		}
		if hitSL {
			// Conservative same-bar ambiguity rule: SL touch = -1.00R gross.
			takerReason = "stop_loss"
			takerExitPrice = sig.StopLoss
			takerExitUnix = (b.OpenTime + oneMinMs) / 1000
			takerGrossR = -1.0
			if minMAE > -1.0 {
				minMAE = -1.0
			}
			break
		}
	}
	if takerReason == "time_exit" {
		if isLong {
			takerGrossR = (takerExitPrice - sig.EntryRefPrice) / sig.StopDistance
		} else {
			takerGrossR = (sig.EntryRefPrice - takerExitPrice) / sig.StopDistance
		}
	}
	takerNetR := takerGrossR - (takerFee / stopPct)

	// 2. Score Simulated Post-Only (GTX) Maker Track
	makerEndMs := t0Ms + int64(makerWindowMins)*oneMinMs
	makerWinBars := make([]market.Kline, 0, makerWindowMins)
	for _, b := range bars {
		if b.OpenTime >= t0Ms && b.OpenTime+oneMinMs <= makerEndMs {
			makerWinBars = append(makerWinBars, b)
		}
	}

	makerFilled := false
	makerStatus := store.MakerSimStatusTimeout
	var makerFillOpenMs int64
	var makerFillUnix int64
	var makerExitReason string
	var makerExitPrice float64
	var makerGrossPtr, makerNetPtr *float64

	if len(makerWinBars) > 0 {
		b0 := makerWinBars[0]
		wouldCross := (isLong && b0.Open < sig.EntryRefPrice) || (!isLong && b0.Open > sig.EntryRefPrice)
		if wouldCross {
			makerStatus = store.MakerSimStatusWouldCross
		} else {
			for _, b := range makerWinBars {
				touched := (isLong && b.Low <= sig.EntryRefPrice) || (!isLong && b.High >= sig.EntryRefPrice)
				if touched {
					makerFilled = true
					makerStatus = store.MakerSimStatusFilled
					makerFillOpenMs = b.OpenTime
					makerFillUnix = b.OpenTime / 1000
					break
				}
			}
		}
	}

	if makerFilled {
		makerPathEndMs := makerFillOpenMs + horizonMs
		makerBars := make([]market.Kline, 0, len(bars))
		for _, b := range bars {
			if b.OpenTime >= makerFillOpenMs && b.OpenTime+oneMinMs <= makerPathEndMs {
				makerBars = append(makerBars, b)
			}
		}
		if len(makerBars) > 0 {
			makerExitReason = "time_exit"
			makerExitPrice = makerBars[len(makerBars)-1].Close
			var mGross float64
			for _, b := range makerBars {
				hitSL := (isLong && b.Low <= sig.StopLoss) || (!isLong && b.High >= sig.StopLoss)
				if hitSL {
					makerExitReason = "stop_loss"
					makerExitPrice = sig.StopLoss
					mGross = -1.0
					break
				}
			}
			if makerExitReason == "time_exit" {
				if isLong {
					mGross = (makerExitPrice - sig.EntryRefPrice) / sig.StopDistance
				} else {
					mGross = (sig.EntryRefPrice - makerExitPrice) / sig.StopDistance
				}
			}
			mNet := mGross - (makerFee / stopPct)
			makerGrossPtr = &mGross
			makerNetPtr = &mNet
		}
	}

	if gradedAt.IsZero() {
		gradedAt = time.Now().UTC()
	}

	return store.BucketShadowGradeUpdate{
		TakerExitReason:   takerReason,
		TakerExitPrice:    takerExitPrice,
		TakerExitTimeUnix: takerExitUnix,
		TakerGrossR:       takerGrossR,
		TakerNetR:         takerNetR,
		TakerMFER:         maxMFE,
		TakerMAER:         minMAE,
		MakerSimFilled:    makerFilled,
		MakerSimStatus:    makerStatus,
		MakerFillTimeUnix: makerFillUnix,
		MakerExitReason:   makerExitReason,
		MakerExitPrice:    makerExitPrice,
		MakerGrossR:       makerGrossPtr,
		MakerNetR:         makerNetPtr,
		GradedBars1m:      len(takerBars),
		GradedAt:          gradedAt,
	}, true
}
