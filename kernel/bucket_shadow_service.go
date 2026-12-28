package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/notify"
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
//     file, and grades matured (`>= t + 12h12m`) signals on exact closed 1m
//     klines (Taker 0.15% net R + Simulated Post-Only Maker 10m fill / 0.095%
//     net R, both net of realized hold-period funding).
// ============================================================================

const (
	BucketShadowStateSystemConfigKey = "multi_route.bucket_shadow_state_v1"

	DefaultShadowTickInterval            = 30 * time.Second
	DefaultShadowMaturityBuffer          = 12 * time.Minute // DefaultShadowMakerWindowMinutes + 2m: grade at >= t + 12h12m
	DefaultShadowMaxGradesPerTick        = 15
	DefaultShadowTakerRoundTripFee       = 0.0015  // 0.15% (15 bps) round-trip taker friction
	DefaultShadowTakerStressRoundTripFee = 0.0025  // 0.25% (25 bps) stress-slippage taker friction (MOMENTUM-PREREG §5)
	DefaultShadowMakerRoundTripFee       = 0.00095 // 0.095% (9.5 bps): 2 bps Maker GTX entry + 5 bps Taker Market exit + 2.5 bps exit slippage
	DefaultShadowMakerWindowMinutes      = 10
	DefaultShadow1hKlineLimit            = 180 // covers >=168 short maturity + ATR56 + ATR14 (Binance weight 1)
	DefaultShadow1hIncrementalLimit      = 3   // covers [evalHour-2h, evalHour-1h, evalHour(forming)]
	DefaultShadow4hKlineLimit            = 120 // covers >=51 closed 4h bars for BTC EMA50_4h & prev EMA20_4h (weight 1)
	DefaultShadow4hIncrementalLimit      = 3   // incremental closed 4h bar refresh for BTCUSDT
	DefaultShadow15mKlineLimit           = 60  // covers >=20 closed 15m bars for Pass-1 survivor EMA20/ATR14 (weight 1)
	DefaultShadow1hFetchConcurrency      = 4   // bounded N=4 parallel kline worker semaphore (B1-OPT02)
	DefaultMaxShadow1hCacheSymbols       = 220 // caps startup 1h bar warm-up < 250 Binance weight
	DefaultShadow1mKlineLimit            = 745 // covers 12h (720m) + 10m maker fill delay + slack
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
	NowFunc             func() time.Time
	Fetch1hKlines       func(symbol string, limit int) ([]market.Kline, error)
	Fetch4hKlines       func(symbol string, limit int) ([]market.Kline, error)
	Fetch15mKlines      func(symbol string, limit int) ([]market.Kline, error)
	Fetch1mKlines       func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error)
	CycleSyncFunc       func(evalTime, evalHour, latestSnapAt time.Time) (ready bool, reason string)
	FundingIntervalFunc func(symbol string) int // optional per-symbol funding interval hours (default 8h)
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

	mu                  sync.Mutex
	cacheMu             sync.Mutex
	fileMu              sync.Mutex
	lastEvaluatedHour   time.Time
	lastDeferHour       time.Time
	lastDeferReason     string
	lastMissedAlertHour time.Time
	bucketCooldowns     map[string]map[string]time.Time // bucketID -> "SYM|dir" -> triggerTime
	bars1hCache         map[string][]market.KlineBar    // normalized symbol -> rolling <=180 strictly closed 1h bars
	klines1hCache       map[string][]market.Kline       // normalized symbol -> rolling <=180 strictly closed raw 1h klines (for TakerBuyQuote/QuoteVolume)
	bars4hCache         map[string][]market.KlineBar    // normalized symbol -> rolling <=120 strictly closed 4h bars (BTCUSDT)
	bars1hLastSeen      map[string]time.Time            // normalized symbol -> last evalHour seen in $10M+ universe
	stateLoaded         bool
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
	if cfg.Fetch4hKlines == nil {
		cfg.Fetch4hKlines = func(symbol string, limit int) ([]market.Kline, error) {
			return market.GetKlinesFromBinance(symbol, "4h", limit)
		}
	}
	if cfg.Fetch15mKlines == nil {
		cfg.Fetch15mKlines = func(symbol string, limit int) ([]market.Kline, error) {
			return market.GetKlinesFromBinance(symbol, "15m", limit)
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
		bars1hCache:     make(map[string][]market.KlineBar),
		klines1hCache:   make(map[string][]market.Kline),
		bars4hCache:     make(map[string][]market.KlineBar),
		bars1hLastSeen:  make(map[string]time.Time),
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

	// Warm rolling 1h closed-bar cache on mid-hour startup (<= 220 symbols x weight 1 < 250 weight).
	// When starting inside [HH:00:15, HH:10:00), tickOnce() immediately runs EvaluateHourOnce,
	// which warms the same cache directly without duplicating DB reads.
	now := s.cfg.NowFunc().UTC()
	hourStart := now.Truncate(time.Hour)
	if elapsed := now.Sub(hourStart); elapsed < 15*time.Second || elapsed >= RouteOnHourWindow {
		s.warm1hCacheOnStartup(now)
	}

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
	elapsed := now.Sub(hourStart)
	// §5.4: Schedule fires at >= HH:00:15 UTC within the 10-minute top-of-hour window.
	if elapsed >= 15*time.Second && elapsed < RouteOnHourWindow {
		if _, err := s.EvaluateHourOnce(now); err != nil {
			logger.Warnf("⚠️ [BucketShadow] hourly evaluation error at %s: %v", now.Format(time.RFC3339), err)
		}
	} else if elapsed >= RouteOnHourWindow {
		s.checkMissedHour(now, hourStart)
	}
	if _, err := s.GradePendingOnce(now); err != nil {
		logger.Warnf("⚠️ [BucketShadow] pending 1m grading error at %s: %v", now.Format(time.RFC3339), err)
	}
}

func (s *BucketShadowService) recordDeferral(report *BucketShadowCycleReport) {
	if s == nil || report == nil || !report.Deferred {
		return
	}
	s.mu.Lock()
	same := !s.lastDeferHour.IsZero() &&
		s.lastDeferHour.Equal(report.EvalHour) &&
		s.lastDeferReason == report.DeferReason
	if !same {
		s.lastDeferHour = report.EvalHour
		s.lastDeferReason = report.DeferReason
	}
	s.mu.Unlock()
	if same {
		return
	}
	logger.Infof("⏳ [BucketShadow] hour=%s deferred at %s: %s",
		report.EvalHour.Format(time.RFC3339),
		report.EvalTime.Format(time.RFC3339),
		report.DeferReason)
	s.appendJSONLLog("bucket_shadow_deferred", map[string]interface{}{
		"eval_hour":    report.EvalHour.Format(time.RFC3339),
		"eval_time":    report.EvalTime.Format(time.RFC3339),
		"defer_reason": report.DeferReason,
	})
}

func (s *BucketShadowService) checkMissedHour(now, hourStart time.Time) {
	if !s.hasAnyEnabledBucket() {
		return
	}
	s.mu.Lock()
	s.loadStateLocked()
	lastEval := s.lastEvaluatedHour
	if !lastEval.IsZero() {
		lastEval = lastEval.UTC().Truncate(time.Hour)
	}
	missed := lastEval.IsZero() || lastEval.Before(hourStart)
	alreadyAlerted := !s.lastMissedAlertHour.IsZero() && s.lastMissedAlertHour.Equal(hourStart)
	lastReason := s.lastDeferReason
	if missed && !alreadyAlerted {
		s.lastMissedAlertHour = hourStart
	}
	s.mu.Unlock()

	if !missed || alreadyAlerted {
		return
	}
	lastEvalStr := "never"
	if !lastEval.IsZero() {
		lastEvalStr = lastEval.Format(time.RFC3339)
	}
	logger.Errorf("[CRITICAL][BUCKET-SHADOW-MISSED-HOUR] hour=%s was not evaluated before %s window closed (now=%s, last_evaluated_hour=%s, last_defer_reason=%q)",
		hourStart.Format(time.RFC3339),
		RouteOnHourWindow,
		now.Format(time.RFC3339),
		lastEvalStr,
		lastReason)
	// P1-T10: Telegram system alert, 30m dedup (missed-hour detection is
	// service-wide: one evaluation pass covers every enabled bucket).
	notify.EmitDedup("bucket-shadow:missed-hour", notify.BucketAlertCooldown,
		notify.SystemAlert("bucket-shadow", notify.SeverityCritical,
			fmt.Sprintf("BUCKET-SHADOW-MISSED-HOUR: hour %s not evaluated before the %s window closed",
				hourStart.Format(time.RFC3339), RouteOnHourWindow),
			fmt.Sprintf("buckets=%v last_evaluated_hour=%s last_defer_reason=%q",
				s.cfg.EnabledBuckets, lastEvalStr, lastReason)))
	s.appendJSONLLog("bucket_shadow_missed_hour", map[string]interface{}{
		"eval_hour":           hourStart.Format(time.RFC3339),
		"detected_at":         now.Format(time.RFC3339),
		"last_evaluated_hour": lastEvalStr,
		"last_defer_reason":   lastReason,
	})
}

type fetch1hJob struct {
	sym   string
	limit int
}

type fetch1hJobResult struct {
	klines []market.Kline
	err    error
}

// SynthesizeClosed1hBarFrom5mKlines synthesizes the just-closed [evalHour-1h, evalHour)
// 1h OHLCV bar directly from 12 contiguous closed 5m klines when present.
func SynthesizeClosed1hBarFrom5mKlines(klines5m []market.Kline, evalHour time.Time) (market.KlineBar, bool) {
	const (
		fiveMinMs int64 = 5 * 60_000
		hourMs    int64 = 3600_000
	)
	hourEndMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	hourStartMs := hourEndMs - hourMs
	if len(klines5m) < 12 || hourStartMs <= 0 {
		return market.KlineBar{}, false
	}
	bySlot := make(map[int64]market.Kline, 12)
	for _, k := range klines5m {
		if k.OpenTime < hourStartMs || k.OpenTime+fiveMinMs > hourEndMs || (k.OpenTime-hourStartMs)%fiveMinMs != 0 {
			continue
		}
		if k.Open <= 0 || k.High <= 0 || k.Low <= 0 || k.Close <= 0 || k.High < k.Low {
			continue
		}
		bySlot[k.OpenTime] = k
	}
	if len(bySlot) != 12 {
		return market.KlineBar{}, false
	}
	first := bySlot[hourStartMs]
	out := market.KlineBar{
		Time:   hourStartMs,
		Open:   first.Open,
		High:   first.High,
		Low:    first.Low,
		Close:  first.Close,
		Volume: 0,
	}
	for step := int64(0); step < 12; step++ {
		ts := hourStartMs + step*fiveMinMs
		k, ok := bySlot[ts]
		if !ok {
			return market.KlineBar{}, false
		}
		if k.High > out.High {
			out.High = k.High
		}
		if k.Low < out.Low {
			out.Low = k.Low
		}
		out.Close = k.Close
		out.Volume += k.Volume
	}
	return out, true
}

// mergeClosedIntervalKlines merges existing cached closed bars with newly fetched
// klines of duration interval, keeping strictly closed bars (`OpenTime + intervalMs <= evalHourMs`),
// sorted & deduplicated ascending by Time, trimmed to the newest maxBars.
func mergeClosedIntervalKlines(existing []market.KlineBar, incoming []market.Kline, interval time.Duration, evalHour time.Time, maxBars int) []market.KlineBar {
	periodMs := interval.Milliseconds()
	if periodMs <= 0 {
		return nil
	}
	cutoffMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	combined := make([]market.KlineBar, 0, len(existing)+len(incoming))
	for _, b := range existing {
		if b.Time > 0 && b.Time+periodMs <= cutoffMs && b.Open > 0 && b.High > 0 && b.Low > 0 && b.Close > 0 && b.High >= b.Low {
			combined = append(combined, b)
		}
	}
	for _, k := range incoming {
		if k.OpenTime <= 0 || k.OpenTime+periodMs > cutoffMs {
			continue
		}
		if k.Open <= 0 || k.High <= 0 || k.Low <= 0 || k.Close <= 0 || k.High < k.Low {
			continue
		}
		if math.IsNaN(k.Open) || math.IsNaN(k.High) || math.IsNaN(k.Low) || math.IsNaN(k.Close) ||
			math.IsInf(k.Open, 0) || math.IsInf(k.High, 0) || math.IsInf(k.Low, 0) || math.IsInf(k.Close, 0) {
			continue
		}
		combined = append(combined, market.KlineBar{
			Time:   k.OpenTime,
			Open:   k.Open,
			High:   k.High,
			Low:    k.Low,
			Close:  k.Close,
			Volume: k.Volume,
		})
	}
	if len(combined) == 0 {
		return nil
	}
	sort.SliceStable(combined, func(i, j int) bool { return combined[i].Time < combined[j].Time })
	dedup := combined[:1]
	for i := 1; i < len(combined); i++ {
		if combined[i].Time != dedup[len(dedup)-1].Time {
			dedup = append(dedup, combined[i])
		} else {
			dedup[len(dedup)-1] = combined[i]
		}
	}
	if maxBars > 0 && len(dedup) > maxBars {
		dedup = dedup[len(dedup)-maxBars:]
	}
	out := make([]market.KlineBar, len(dedup))
	copy(out, dedup)
	return out
}

// mergeClosed1hKlines merges existing cached closed 1h bars with newly fetched
// klines, keeping strictly closed bars (`OpenTime + 3600_000 <= evalHourMs`),
// sorted & deduplicated ascending by Time, trimmed to the newest maxBars.
func mergeClosed1hKlines(existing []market.KlineBar, incoming []market.Kline, evalHour time.Time, maxBars int) []market.KlineBar {
	return mergeClosedIntervalKlines(existing, incoming, time.Hour, evalHour, maxBars)
}

// mergeClosedRawKlines merges existing cached raw market.Kline rows (preserving
// QuoteVolume and TakerBuyQuoteVolume) with newly fetched klines, keeping strictly
// closed bars (`OpenTime + intervalMs <= evalHourMs`), sorted & deduplicated by OpenTime.
func mergeClosedRawKlines(existing, incoming []market.Kline, interval time.Duration, evalHour time.Time, maxBars int) []market.Kline {
	periodMs := interval.Milliseconds()
	if periodMs <= 0 {
		return nil
	}
	cutoffMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	combined := make([]market.Kline, 0, len(existing)+len(incoming))
	appendValid := func(src []market.Kline) {
		for _, k := range src {
			if k.OpenTime <= 0 || k.OpenTime+periodMs > cutoffMs {
				continue
			}
			if k.Open <= 0 || k.High <= 0 || k.Low <= 0 || k.Close <= 0 || k.High < k.Low {
				continue
			}
			if math.IsNaN(k.Open) || math.IsNaN(k.High) || math.IsNaN(k.Low) || math.IsNaN(k.Close) ||
				math.IsInf(k.Open, 0) || math.IsInf(k.High, 0) || math.IsInf(k.Low, 0) || math.IsInf(k.Close, 0) {
				continue
			}
			combined = append(combined, k)
		}
	}
	appendValid(existing)
	appendValid(incoming)
	if len(combined) == 0 {
		return nil
	}
	sort.SliceStable(combined, func(i, j int) bool { return combined[i].OpenTime < combined[j].OpenTime })
	dedup := combined[:1]
	for i := 1; i < len(combined); i++ {
		if combined[i].OpenTime != dedup[len(dedup)-1].OpenTime {
			dedup = append(dedup, combined[i])
		} else {
			dedup[len(dedup)-1] = combined[i]
		}
	}
	if maxBars > 0 && len(dedup) > maxBars {
		dedup = dedup[len(dedup)-maxBars:]
	}
	out := make([]market.Kline, len(dedup))
	copy(out, dedup)
	return out
}

func (s *BucketShadowService) warm1hCacheOnStartup(now time.Time) {
	if s == nil || s.board == nil || s.cfg.Fetch1hKlines == nil {
		return
	}
	evalTime := now.UTC()
	evalHour := evalTime.Truncate(time.Hour)
	uData, err := s.board.LoadRouteUniverseData(evalTime, P47H1MinQuoteVolumeUSD, RouteMaxSnapshotStaleness, time.Hour)
	if err != nil || uData == nil || len(uData.Snapshots) == 0 {
		return
	}
	symInputs := BuildRouteSymbolInputs(uData)
	needsBTCMacro := s.cfg.EnabledBuckets[store.BucketIDTP1AlignedContinuation] ||
		s.cfg.EnabledBuckets[store.BucketIDAmpMomentum] ||
		s.cfg.EnabledBuckets[store.BucketIDPosRetestMomentum] ||
		s.cfg.EnabledBuckets[store.BucketIDAmpStructureMomentum]
	var mustInclude map[string]bool
	if needsBTCMacro {
		mustInclude = map[string]bool{"BTCUSDT": true}
	}
	_ = s.populate1hBarsFromRollingCache(evalTime, evalHour, symInputs, mustInclude)
	if needsBTCMacro {
		symIdx := make(map[string]int, len(symInputs))
		for i := range symInputs {
			symIdx[market.Normalize(symInputs[i].Symbol)] = i
		}
		_ = s.populateBTC4hBars(evalHour, symInputs, symIdx)
	}
}

// populateBTC4hBars populates BTCUSDT's strictly closed 4h bars (`Bars4h`) from
// s.bars4hCache, warming cold misses with limit=120 and refreshing incrementally
// with limit=3 on new 4h boundaries. Invoked ONLY when tp1_aligned_continuation is enabled.
func (s *BucketShadowService) populateBTC4hBars(
	evalHour time.Time,
	symInputs []RouteSymbolInput,
	symIdxByNorm map[string]int,
) error {
	if s == nil {
		return nil
	}
	btcIdx, hasBTC := symIdxByNorm["BTCUSDT"]
	if !hasBTC || len(symInputs[btcIdx].Bars4h) > 0 {
		return nil
	}
	const fourHourMs int64 = 4 * 3600 * 1000
	evalHour = evalHour.UTC().Truncate(time.Hour)
	evalHourMs := evalHour.UnixMilli()
	wantLatest4hMs := evalHour.Truncate(4 * time.Hour).Add(-4 * time.Hour).UnixMilli()

	s.cacheMu.Lock()
	if s.bars4hCache == nil {
		s.bars4hCache = make(map[string][]market.KlineBar)
	}
	cached := s.bars4hCache["BTCUSDT"]
	var latestBefore int64 = -1
	closedCount := 0
	for k := range cached {
		if cached[k].Time+fourHourMs <= evalHourMs {
			closedCount++
			if cached[k].Time > latestBefore {
				latestBefore = cached[k].Time
			}
		}
	}
	if latestBefore == wantLatest4hMs && closedCount >= TP1MinBTC4hBars {
		symInputs[btcIdx].Bars4h = mergeClosedIntervalKlines(cached, nil, 4*time.Hour, evalHour, DefaultShadow4hKlineLimit)
		s.cacheMu.Unlock()
		return nil
	}
	reqLimit := DefaultShadow4hKlineLimit
	if closedCount >= TP1MinBTC4hBars && latestBefore >= wantLatest4hMs-2*fourHourMs && latestBefore < wantLatest4hMs {
		reqLimit = DefaultShadow4hIncrementalLimit
	}
	s.cacheMu.Unlock()

	if s.cfg.Fetch4hKlines == nil {
		return nil
	}
	kl, err := s.cfg.Fetch4hKlines("BTCUSDT", reqLimit)
	if err != nil {
		logger.Warnf("⚠️ [BucketShadow] 4h kline fetch failed for BTCUSDT (limit=%d): %v", reqLimit, err)
		return err
	}
	s.cacheMu.Lock()
	merged := mergeClosedIntervalKlines(s.bars4hCache["BTCUSDT"], kl, 4*time.Hour, evalHour, DefaultShadow4hKlineLimit)
	s.bars4hCache["BTCUSDT"] = merged
	s.cacheMu.Unlock()
	symInputs[btcIdx].Bars4h = merged
	return nil
}

// populate15mBarsForSurvivors fetches strictly closed 15m klines (`OpenTime + 15m <= evalHour`)
// ONLY for Pass-1 surviving symbols of tp1_aligned_continuation (bounded N=4 concurrency).
func (s *BucketShadowService) populate15mBarsForSurvivors(
	evalHour time.Time,
	symInputs []RouteSymbolInput,
	symIdxByNorm map[string]int,
	survivors map[string]bool,
) map[string]error {
	failed := make(map[string]error)
	if s == nil || len(survivors) == 0 || s.cfg.Fetch15mKlines == nil {
		return failed
	}
	targets := make([]string, 0, len(survivors))
	for sym := range survivors {
		idx, ok := symIdxByNorm[sym]
		if !ok || len(symInputs[idx].Bars15m) > 0 || (len(symInputs[idx].Bars1h) == 0 && len(symInputs[idx].Klines1h) == 0) {
			continue
		}
		targets = append(targets, sym)
	}
	if len(targets) == 0 {
		return failed
	}
	sort.Strings(targets)

	results := make([]fetch1hJobResult, len(targets))
	sem := make(chan struct{}, DefaultShadow1hFetchConcurrency)
	var wg sync.WaitGroup
	for i, sym := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(slot int, normSym string) {
			defer wg.Done()
			defer func() { <-sem }()
			kl, err := s.cfg.Fetch15mKlines(normSym, DefaultShadow15mKlineLimit)
			results[slot] = fetch1hJobResult{klines: kl, err: err}
		}(i, sym)
	}
	wg.Wait()

	for i, sym := range targets {
		res := results[i]
		if res.err != nil {
			logger.Warnf("⚠️ [BucketShadow] 15m kline fetch failed for Pass-1 survivor %s: %v", sym, res.err)
			failed[sym] = res.err
			continue
		}
		if idx, ok := symIdxByNorm[sym]; ok {
			symInputs[idx].Bars15m = mergeClosedIntervalKlines(nil, res.klines, 15*time.Minute, evalHour, DefaultShadow15mKlineLimit)
		}
	}
	return failed
}

// populate1hBarsFromRollingCache populates symInputs[i].Bars1h across all $10M+
// eligible universe symbols (plus any mustInclude symbols) from s.bars1hCache,
// warming cold misses with limit=180 (bounded <= 220 symbols, N=4 concurrency)
// and refreshing incrementally with limit=3 when latest cached completed 1h bar
// is evalHour - 2h (or evalHour - 3h). Returns errors keyed by normalized symbol.
func (s *BucketShadowService) populate1hBarsFromRollingCache(
	evalTime, evalHour time.Time,
	symInputs []RouteSymbolInput,
	mustInclude map[string]bool,
) map[string]error {
	failed := make(map[string]error)
	if s == nil || len(symInputs) == 0 {
		return failed
	}
	const hourMs int64 = 3600 * 1000
	evalHourMs := evalHour.UTC().Truncate(time.Hour).UnixMilli()
	prevHourMs := evalHourMs - hourMs

	type eligibleCandidate struct {
		normSym string
		idx     int
		qv      float64
	}
	candidates := make([]eligibleCandidate, 0, len(symInputs))
	idxBySym := make(map[string]int, len(symInputs))

	for i := range symInputs {
		normSym := market.Normalize(symInputs[i].Symbol)
		if normSym == "" {
			continue
		}
		idxBySym[normSym] = i
		if len(symInputs[i].Bars1h) > 0 || symInputs[i].ATR14_1h > 0 {
			continue
		}
		qv := 0.0
		eligible := mustInclude[normSym]
		if snap, ok := ResolveSnapshotAsOf(symInputs[i], evalTime, evalTime, RouteMaxSnapshotStaleness); ok && snap.QuoteVolume24h >= P47H1MinQuoteVolumeUSD {
			eligible = true
			qv = snap.QuoteVolume24h
		}
		if snapH, ok := ResolveSnapshotAsOf(symInputs[i], evalHour, evalTime, P47H1MaxSnapshotStaleness); ok && snapH.QuoteVolume24h >= P47H1MinQuoteVolumeUSD {
			eligible = true
			if snapH.QuoteVolume24h > qv {
				qv = snapH.QuoteVolume24h
			}
		}
		if eligible {
			candidates = append(candidates, eligibleCandidate{normSym: normSym, idx: i, qv: qv})
		}
	}
	if len(candidates) == 0 {
		return failed
	}

	// Cap background universe warm-up to <= DefaultMaxShadow1hCacheSymbols (220)
	// by 24h quote volume descending while always retaining mustInclude symbols.
	if len(candidates) > DefaultMaxShadow1hCacheSymbols {
		sort.SliceStable(candidates, func(i, j int) bool {
			mi, mj := mustInclude[candidates[i].normSym], mustInclude[candidates[j].normSym]
			if mi != mj {
				return mi
			}
			if candidates[i].qv != candidates[j].qv {
				return candidates[i].qv > candidates[j].qv
			}
			return candidates[i].normSym < candidates[j].normSym
		})
		cut := DefaultMaxShadow1hCacheSymbols
		for cut < len(candidates) && mustInclude[candidates[cut].normSym] {
			cut++
		}
		candidates = candidates[:cut]
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].normSym < candidates[j].normSym })

	jobs := make([]fetch1hJob, 0, len(candidates))
	s.cacheMu.Lock()
	if s.bars1hCache == nil {
		s.bars1hCache = make(map[string][]market.KlineBar)
	}
	if s.klines1hCache == nil {
		s.klines1hCache = make(map[string][]market.Kline)
	}
	if s.bars1hLastSeen == nil {
		s.bars1hLastSeen = make(map[string]time.Time)
	}
	for _, c := range candidates {
		s.bars1hLastSeen[c.normSym] = evalHour
		cached := s.bars1hCache[c.normSym]
		var latestBefore int64 = -1
		for k := len(cached) - 1; k >= 0; k-- {
			if cached[k].Time+hourMs <= evalHourMs {
				latestBefore = cached[k].Time
				break
			}
		}
		if latestBefore == prevHourMs {
			// Cache already contains completed bars up through [evalHour-1h, evalHour).
			symInputs[c.idx].Bars1h = mergeClosed1hKlines(cached, nil, evalHour, DefaultShadow1hKlineLimit)
			if rawCached := s.klines1hCache[c.normSym]; len(rawCached) > 0 {
				symInputs[c.idx].Klines1h = mergeClosedRawKlines(rawCached, nil, time.Hour, evalHour, DefaultShadow1hKlineLimit)
			}
			continue
		}
		if s.cfg.Fetch1hKlines == nil {
			continue
		}
		reqLimit := DefaultShadow1hKlineLimit
		if latestBefore >= evalHourMs-3*hourMs && latestBefore < prevHourMs {
			reqLimit = DefaultShadow1hIncrementalLimit
		}
		jobs = append(jobs, fetch1hJob{sym: c.normSym, limit: reqLimit})
	}
	// Prune symbols absent from $10M+ universe for > 48h to keep cache bounded.
	for sym, lastSeen := range s.bars1hLastSeen {
		if evalHour.Sub(lastSeen) > 48*time.Hour {
			delete(s.bars1hLastSeen, sym)
			delete(s.bars1hCache, sym)
			delete(s.klines1hCache, sym)
		}
	}
	s.cacheMu.Unlock()

	if len(jobs) == 0 || s.cfg.Fetch1hKlines == nil {
		return failed
	}

	results := make([]fetch1hJobResult, len(jobs))
	sem := make(chan struct{}, DefaultShadow1hFetchConcurrency)
	var wg sync.WaitGroup
	for i, jb := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(slot int, job fetch1hJob) {
			defer wg.Done()
			defer func() { <-sem }()
			kl, err := s.cfg.Fetch1hKlines(job.sym, job.limit)
			results[slot] = fetch1hJobResult{klines: kl, err: err}
		}(i, jb)
	}
	wg.Wait()

	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	for i, jb := range jobs {
		res := results[i]
		if res.err != nil {
			logger.Warnf("⚠️ [BucketShadow] 1h kline fetch failed for %s (limit=%d): %v", jb.sym, jb.limit, res.err)
			failed[jb.sym] = res.err
			continue
		}
		merged := mergeClosed1hKlines(s.bars1hCache[jb.sym], res.klines, evalHour, DefaultShadow1hKlineLimit)
		mergedRaw := mergeClosedRawKlines(s.klines1hCache[jb.sym], res.klines, time.Hour, evalHour, DefaultShadow1hKlineLimit)
		s.bars1hCache[jb.sym] = merged
		s.klines1hCache[jb.sym] = mergedRaw
		if idx, ok := idxBySym[jb.sym]; ok {
			symInputs[idx].Bars1h = merged
			symInputs[idx].Klines1h = mergedRaw
		}
	}
	return failed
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
			if !v.IsZero() {
				// Anchor cooldown expiry comparison to UTC top-of-hour so sub-minute
				// execution jitter (e.g. T0=10:00:28Z -> T1=22:00:16Z = 43188s) never
				// falsely suppresses a legitimate +12h whole-hour trigger (Audit §4.5 #2).
				cp[k] = v.UTC().Truncate(time.Hour)
			}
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
		s.recordDeferral(report)
		return report, nil
	}

	// §7.3 #2 Post-Restart Cycle-Sync Barrier (retries up to HH:04:30 UTC).
	if s.cfg.CycleSyncFunc != nil {
		if ready, reason := s.cfg.CycleSyncFunc(evalTime, evalHour, uData.LatestCapturedAt); !ready {
			report.Deferred = true
			report.DeferReason = reason
			s.recordDeferral(report)
			return report, nil
		}
	} else if s.cfg.EnforceCycleSyncBarrier {
		if ready, reason := CheckPostRestartCycleSyncBarrier(evalTime, evalHour, uData.LatestCapturedAt, true); !ready {
			report.Deferred = true
			report.DeferReason = reason
			s.recordDeferral(report)
			return report, nil
		}
	}

	symInputs := BuildRouteSymbolInputs(uData)
	symIdxByNorm := make(map[string]int, len(symInputs))
	for i := range symInputs {
		symIdxByNorm[market.Normalize(symInputs[i].Symbol)] = i
	}

	tp1Enabled := s.cfg.EnabledBuckets[store.BucketIDTP1AlignedContinuation]
	ampEnabled := s.cfg.EnabledBuckets[store.BucketIDAmpMomentum]
	prmEnabled := s.cfg.EnabledBuckets[store.BucketIDPosRetestMomentum]
	asmEnabled := s.cfg.EnabledBuckets[store.BucketIDAmpStructureMomentum]
	needsBTCMacro := tp1Enabled || ampEnabled || prmEnabled || asmEnabled
	retryDeadline := evalHour.Add(4*time.Minute + 30*time.Second)

	// Warm / incrementally refresh rolling 180-bar closed-1h cache across all
	// $10M+ eligible symbols (bounded N=4 workers) so B2 and B5 evaluate their
	// exact locked ATR14/ATR56 target-cohort definitions across 100% of coils
	// and 4h movers (MF-03), and always retain BTCUSDT when tp1 or amp_momentum is active.
	var mustInclude1h map[string]bool
	if needsBTCMacro {
		mustInclude1h = map[string]bool{"BTCUSDT": true}
	}
	failed1hBySym := s.populate1hBarsFromRollingCache(evalTime, evalHour, symInputs, mustInclude1h)

	if needsBTCMacro {
		if btc4hErr := s.populateBTC4hBars(evalHour, symInputs, symIdxByNorm); btc4hErr != nil && evalTime.Before(retryDeadline) {
			report.Deferred = true
			report.DeferReason = fmt.Sprintf("4h kline fetch failed for BTCUSDT: %v", btc4hErr)
			s.recordDeferral(report)
			return report, nil
		}
		if btc1hErr, failedBTC1h := failed1hBySym["BTCUSDT"]; failedBTC1h && evalTime.Before(retryDeadline) {
			report.Deferred = true
			report.DeferReason = fmt.Sprintf("1h kline fetch failed for BTCUSDT: %v", btc1hErr)
			s.recordDeferral(report)
			return report, nil
		}
	}

	// Pass 1: Pre-ATR / coarse screening across enabled buckets to identify Pass-1
	// candidates (including any symbol outside top-220 or whose 1h fetch failed).
	pass1Candidates := make(map[string]bool)
	tp1Pass1Candidates := make(map[string]bool)
	ampPass1Candidates := make(map[string]bool)
	prmPass1Candidates := make(map[string]bool)
	asmPass1Candidates := make(map[string]bool)
	extraToFetch := make(map[string]bool)
	var tp1Evaluator BucketEvaluator
	var ampEvaluator BucketEvaluator
	var prmEvaluator BucketEvaluator
	var asmEvaluator BucketEvaluator
	for _, ev := range s.evaluators {
		if !s.cfg.EnabledBuckets[ev.BucketID()] {
			continue
		}
		if ev.BucketID() == store.BucketIDTP1AlignedContinuation {
			tp1Evaluator = ev
		}
		if ev.BucketID() == store.BucketIDAmpMomentum {
			ampEvaluator = ev
		}
		if ev.BucketID() == store.BucketIDPosRetestMomentum {
			prmEvaluator = ev
		}
		if ev.BucketID() == store.BucketIDAmpStructureMomentum {
			asmEvaluator = ev
		}
		preOut := ev.Evaluate(RouteEvalInput{
			EvalTime:  evalTime,
			Symbols:   symInputs,
			Cooldowns: cdSnapshot[ev.BucketID()],
			DeferATR:  true,
		})
		for _, sig := range preOut.Signals {
			normSym := market.Normalize(sig.Symbol)
			pass1Candidates[normSym] = true
			if ev.BucketID() == store.BucketIDTP1AlignedContinuation {
				tp1Pass1Candidates[normSym] = true
			}
			if ev.BucketID() == store.BucketIDAmpMomentum {
				ampPass1Candidates[normSym] = true
			}
			if ev.BucketID() == store.BucketIDPosRetestMomentum {
				prmPass1Candidates[normSym] = true
			}
			if ev.BucketID() == store.BucketIDAmpStructureMomentum {
				asmPass1Candidates[normSym] = true
			}
			if idx, ok := symIdxByNorm[normSym]; ok && len(symInputs[idx].Bars1h) == 0 && symInputs[idx].ATR14_1h <= 0 {
				if _, alreadyFailed := failed1hBySym[normSym]; !alreadyFailed {
					extraToFetch[normSym] = true
				}
			}
		}
	}
	if len(extraToFetch) > 0 {
		for sym, kErr := range s.populate1hBarsFromRollingCache(evalTime, evalHour, symInputs, extraToFetch) {
			failed1hBySym[sym] = kErr
		}
		// Re-run TP1 / amp_momentum / pos_retest_momentum / amp_structure_momentum Pass-1
		// with newly fetched 1h bars so 15m fetches remain strictly restricted to true closed-1h Pass-1 survivors.
		if tp1Evaluator != nil {
			tp1Pass1Candidates = make(map[string]bool)
			preOut := tp1Evaluator.Evaluate(RouteEvalInput{
				EvalTime:  evalTime,
				Symbols:   symInputs,
				Cooldowns: cdSnapshot[tp1Evaluator.BucketID()],
				DeferATR:  true,
			})
			for _, sig := range preOut.Signals {
				tp1Pass1Candidates[market.Normalize(sig.Symbol)] = true
			}
		}
		if ampEvaluator != nil {
			ampPass1Candidates = make(map[string]bool)
			preOut := ampEvaluator.Evaluate(RouteEvalInput{
				EvalTime:  evalTime,
				Symbols:   symInputs,
				Cooldowns: cdSnapshot[ampEvaluator.BucketID()],
				DeferATR:  true,
			})
			for _, sig := range preOut.Signals {
				ampPass1Candidates[market.Normalize(sig.Symbol)] = true
			}
		}
		if prmEvaluator != nil {
			prmPass1Candidates = make(map[string]bool)
			preOut := prmEvaluator.Evaluate(RouteEvalInput{
				EvalTime:  evalTime,
				Symbols:   symInputs,
				Cooldowns: cdSnapshot[prmEvaluator.BucketID()],
				DeferATR:  true,
			})
			for _, sig := range preOut.Signals {
				prmPass1Candidates[market.Normalize(sig.Symbol)] = true
			}
		}
		if asmEvaluator != nil {
			asmPass1Candidates = make(map[string]bool)
			preOut := asmEvaluator.Evaluate(RouteEvalInput{
				EvalTime:  evalTime,
				Symbols:   symInputs,
				Cooldowns: cdSnapshot[asmEvaluator.BucketID()],
				DeferATR:  true,
			})
			for _, sig := range preOut.Signals {
				asmPass1Candidates[market.Normalize(sig.Symbol)] = true
			}
		}
	}

	if len(failed1hBySym) > 0 {
		var failedPass1 []string
		for sym := range pass1Candidates {
			if _, failed := failed1hBySym[sym]; failed {
				failedPass1 = append(failedPass1, sym)
			}
		}
		sort.Strings(failedPass1)
		if len(failedPass1) > 0 && evalTime.Before(retryDeadline) {
			report.Deferred = true
			report.DeferReason = fmt.Sprintf("1h kline fetch failed for pass-1 candidate(s) [%s]: %v",
				strings.Join(failedPass1, ","), failed1hBySym[failedPass1[0]])
			s.recordDeferral(report)
			return report, nil
		}
	}

	// Stage 1.5 (Audit M3): Fetch strictly closed 15m klines ONLY for surviving
	// Pass-1 symbols of tp1_aligned_continuation and Top-8-per-direction survivors
	// of amp_momentum, pos_retest_momentum, and amp_structure_momentum.
	survivors15m := make(map[string]bool, len(tp1Pass1Candidates)+len(ampPass1Candidates)+len(prmPass1Candidates)+len(asmPass1Candidates))
	if tp1Enabled {
		for sym := range tp1Pass1Candidates {
			survivors15m[sym] = true
		}
	}
	if ampEnabled {
		for sym := range ampPass1Candidates {
			survivors15m[sym] = true
		}
	}
	if prmEnabled {
		for sym := range prmPass1Candidates {
			survivors15m[sym] = true
		}
	}
	if asmEnabled {
		for sym := range asmPass1Candidates {
			survivors15m[sym] = true
		}
	}
	if len(survivors15m) > 0 {
		failed15mBySym := s.populate15mBarsForSurvivors(evalHour, symInputs, symIdxByNorm, survivors15m)
		if len(failed15mBySym) > 0 && evalTime.Before(retryDeadline) {
			failed15mSyms := make([]string, 0, len(failed15mBySym))
			for sym := range failed15mBySym {
				failed15mSyms = append(failed15mSyms, sym)
			}
			sort.Strings(failed15mSyms)
			report.Deferred = true
			report.DeferReason = fmt.Sprintf("15m kline fetch failed for pass-1 survivor(s) [%s]: %v",
				strings.Join(failed15mSyms, ","), failed15mBySym[failed15mSyms[0]])
			s.recordDeferral(report)
			return report, nil
		}
	}

	// Pass 2: Full zero-lookahead evaluation with 1h ATR/maturity verification
	// across all $10M+ symbols. When Fetch1hKlines is nil (synthetic unit tests
	// without Bars1h), fall back to DB-domain DeferATR coverage; when any 1h
	// kline fetch failed past HH:04:30, ensure failed eligible symbols degrade
	// DataReadyN / TargetCohortReadyN rather than overwriting to 100%.
	var allSignals []RouteSignal
	nextCooldowns := make(map[string]map[string]time.Time, len(s.evaluators))

	for _, ev := range s.evaluators {
		bID := ev.BucketID()
		if !s.cfg.EnabledBuckets[bID] {
			continue
		}

		fullOut := ev.Evaluate(RouteEvalInput{
			EvalTime:  evalTime,
			Symbols:   symInputs,
			Cooldowns: cdSnapshot[bID],
			DeferATR:  false,
		})
		tel := fullOut.Telemetry
		if s.cfg.Fetch1hKlines == nil {
			allHaveBars := len(symInputs) > 0
			for i := range symInputs {
				if len(symInputs[i].Bars1h) == 0 && symInputs[i].ATR14_1h <= 0 {
					allHaveBars = false
					break
				}
			}
			if !allHaveBars {
				dbTelOut := ev.Evaluate(RouteEvalInput{
					EvalTime:  evalTime,
					Symbols:   symInputs,
					Cooldowns: cdSnapshot[bID],
					DeferATR:  true,
				})
				tel = mergeDBCoverageTelemetry(tel, dbTelOut.Telemetry)
			}
		} else if len(failed1hBySym) > 0 && bID == store.BucketIDB3OverhangShort {
			// B3 skips symbols with completedBars < 168 before eligibleN++ when
			// DeferATR=false. Re-include DB-eligible symbols whose 1h fetch failed
			// in EligibleN/TargetCohortEligibleN (without DataReadyN/TargetCohortReadyN)
			// so failed kline fetches degrade coverage percentages honestly.
			failedSyms := make([]string, 0, len(failed1hBySym))
			for sym := range failed1hBySym {
				failedSyms = append(failedSyms, sym)
			}
			sort.Strings(failedSyms)
			for _, sym := range failedSyms {
				idx, ok := symIdxByNorm[sym]
				if !ok {
					continue
				}
				singleDB := ev.Evaluate(RouteEvalInput{
					EvalTime: evalTime,
					Symbols:  []RouteSymbolInput{symInputs[idx]},
					DeferATR: true,
				})
				tel.EligibleN += singleDB.Telemetry.EligibleN
				tel.TargetCohortEligibleN += singleDB.Telemetry.TargetCohortEligibleN
			}
			tel = FinalizeBucketCoverageTelemetry(
				bID, ev.RuleHash(), evalHour,
				tel.UniverseTotal, tel.EligibleN, tel.DataReadyN,
				tel.TargetCohortEligibleN, tel.TargetCohortReadyN,
				fullOut.Signals, fullOut.ReasonCounts,
			)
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
					// P1-T10: Telegram system alert, 30m dedup per bucket.
					notify.EmitDedup("bucket-shadow:coverage-decay:"+bID, notify.BucketAlertCooldown,
						notify.SystemAlert("bucket-shadow", notify.SeverityCritical,
							fmt.Sprintf("BUCKET-COVERAGE-DECAY: bucket %s trailing-6h data coverage below minimum", bID),
							alert))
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
			TakeProfit:           sig.TakeProfit,
			TargetR:              sig.TargetR,
			BTCRegime:            sig.BTCRegime,
			ExitMode:             sig.ExitMode,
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
	s.lastDeferReason = ""
	s.saveStateLocked(evalTime)
	s.mu.Unlock()

	logger.Infof("🔭 [BucketShadow] evaluated hour=%s enabled_buckets=%d signals=%d alerts=%d",
		evalHour.Format(time.RFC3339), len(report.BucketTelemetry), report.SignalsSaved, len(report.CoverageAlerts))
	return report, nil
}

// GradePendingOnce fetches 1m klines and scores matured (`>= t + 12h12m`)
// pending shadow signals on both Taker and Simulated Post-Only Maker tracks (§5.4).
func (s *BucketShadowService) GradePendingOnce(now time.Time) (int, error) {
	if !s.hasAnyEnabledBucket() || s.st == nil {
		return 0, nil
	}
	maturityBuffer := DefaultShadowMaturityBuffer
	if winBuf := time.Duration(s.cfg.MakerWindowMinutes+2) * time.Minute; winBuf > maturityBuffer {
		maturityBuffer = winBuf
	}
	pending, err := s.st.BucketShadow().ListPendingMaturedSignals(now.UTC(), maturityBuffer, s.cfg.MaxGradesPerTick)
	if err != nil {
		return 0, err
	}
	if len(pending) == 0 {
		return 0, nil
	}

	// Batch-load market_snapshots across pending symbols for hold-period funding deduction.
	var snapsBySym map[string][]store.MarketSnapshot
	if md := s.st.MarketData(); md != nil {
		uniqueSyms := make([]string, 0, len(pending))
		seenSyms := make(map[string]bool, len(pending))
		var minStartMs, maxEndMs int64
		for i := range pending {
			row := &pending[i]
			normSym := market.Normalize(row.Symbol)
			if normSym != "" && !seenSyms[normSym] {
				seenSyms[normSym] = true
				uniqueSyms = append(uniqueSyms, normSym)
			}
			hh := row.TimeExitHours
			if hh <= 0 {
				hh = store.DefaultRouteTimeExitHours
			}
			stMs := row.EvalHourUnix*1000 - int64(RouteMaxHistSnapshotStaleness.Milliseconds())
			enMs := row.EvalHourUnix*1000 + int64(hh*3600_000) + int64(s.cfg.MakerWindowMinutes+5)*60_000
			if i == 0 || stMs < minStartMs {
				minStartMs = stMs
			}
			if i == 0 || enMs > maxEndMs {
				maxEndMs = enMs
			}
		}
		if len(uniqueSyms) > 0 && maxEndMs > minStartMs {
			if batch, bErr := md.SnapshotsHistoryBatch(uniqueSyms, time.UnixMilli(minStartMs).UTC(), time.UnixMilli(maxEndMs).UTC()); bErr == nil {
				snapsBySym = batch
			}
		}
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

		reqLimit := DefaultShadow1mKlineLimit
		if dynLimit := int(math.Ceil(horizonHours*60)) + s.cfg.MakerWindowMinutes + 15; dynLimit > reqLimit {
			reqLimit = dynLimit
		}
		if reqLimit > 1500 {
			reqLimit = 1500
		}
		klines1m, kErr := s.cfg.Fetch1mKlines(row.Symbol, startMs, endMs, reqLimit)
		if kErr != nil {
			logger.Warnf("⚠️ [BucketShadow] 1m kline fetch failed for signal id=%d (%s %s): %v",
				row.ID, row.Symbol, row.BucketID, kErr)
			continue
		}

		normSym := market.Normalize(row.Symbol)
		var fundingSnaps []store.MarketSnapshot
		if snapsBySym != nil {
			fundingSnaps = snapsBySym[normSym]
		}
		intervalHours := 0
		if s.cfg.FundingIntervalFunc != nil {
			intervalHours = s.cfg.FundingIntervalFunc(normSym)
		}

		grade, ok := gradeShadowSignal1mWithInterval(
			row, klines1m,
			s.cfg.TakerRoundTripFee, s.cfg.MakerRoundTripFee,
			s.cfg.MakerWindowMinutes, now.UTC(),
			intervalHours, fundingSnaps,
		)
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

func isContiguous1mPrefix(bars []market.Kline, startMs, stepMs int64) bool {
	if len(bars) == 0 || bars[0].OpenTime != startMs {
		return false
	}
	for i := 1; i < len(bars); i++ {
		if bars[i].OpenTime-bars[i-1].OpenTime != stepMs {
			return false
		}
	}
	return true
}

// computeHoldFundingR computes realized hold-period funding cost in R units
// (`fundingR > 0` = position paid net funding; `fundingR < 0` = position
// received net funding rebate) summed across funding settlement boundary
// crossings strictly in `(entryUnix, exitUnix]`, divided by `stopPct`.
func computeHoldFundingR(
	snaps []store.MarketSnapshot,
	isLong bool,
	entryUnix, exitUnix int64,
	stopPct float64,
	explicitIntervalHours int,
) float64 {
	if len(snaps) == 0 || stopPct <= 0 || exitUnix <= entryUnix {
		return 0
	}
	const (
		oneHourSec   int64 = 3600
		fourHourSec  int64 = 4 * 3600
		eightHourSec int64 = 8 * 3600
	)
	maxStaleSec := int64(RouteMaxHistSnapshotStaleness.Seconds()) // 15m

	var intervalSec int64
	if explicitIntervalHours > 0 {
		intervalSec = int64(explicitIntervalHours) * oneHourSec
	} else {
		// Standard Binance USD-M settlement interval is 8h (00:00/08:00/16:00 UTC)
		// on continuous 5m snapshot streams. If a caller supplies discrete settled
		// boundary rows aligned to 4h (00:00/04:00/08:00/...) or 1h boundaries,
		// infer that discrete boundary cadence automatically.
		allNear4h := true
		hasOdd4h := false
		allNear1h := true
		hasNon4h1h := false
		validCount := 0
		for i := range snaps {
			if snaps[i].CapturedAt.IsZero() {
				continue
			}
			validCount++
			u := snaps[i].CapturedAt.UTC().Unix()
			next4h := ((u + maxStaleSec) / fourHourSec) * fourHourSec
			if u <= next4h && next4h-u <= maxStaleSec {
				if next4h%eightHourSec != 0 {
					hasOdd4h = true
				}
			} else {
				allNear4h = false
			}
			next1h := ((u + maxStaleSec) / oneHourSec) * oneHourSec
			if u <= next1h && next1h-u <= maxStaleSec {
				if next1h%fourHourSec != 0 {
					hasNon4h1h = true
				}
			} else {
				allNear1h = false
			}
		}
		switch {
		case validCount > 0 && allNear4h && hasOdd4h:
			intervalSec = fourHourSec
		case validCount > 0 && allNear1h && hasNon4h1h:
			intervalSec = oneHourSec
		default:
			intervalSec = eightHourSec
		}
	}

	dirSign := -1.0
	if isLong {
		dirSign = 1.0
	}

	firstBoundary := ((entryUnix / intervalSec) + 1) * intervalSec
	totalSignedRate := 0.0
	for bUnix := firstBoundary; bUnix <= exitUnix; bUnix += intervalSec {
		var best *store.MarketSnapshot
		var bestUnix int64
		for i := range snaps {
			s := &snaps[i]
			if s.CapturedAt.IsZero() || math.IsNaN(s.FundingRate) || math.IsInf(s.FundingRate, 0) {
				continue
			}
			sUnix := s.CapturedAt.UTC().Unix()
			if sUnix > bUnix || bUnix-sUnix > maxStaleSec {
				continue
			}
			if best == nil || sUnix >= bestUnix {
				best = s
				bestUnix = sUnix
			}
		}
		if best != nil {
			totalSignedRate += dirSign * best.FundingRate
		}
	}
	return totalSignedRate / stopPct
}

type ampLadderPathResult struct {
	reason            string
	weightedExitPrice float64
	terminalExitUnix  int64
	grossR            float64
	fundingR          float64
	maxMFE            float64
	minMAE            float64
}

// evalAmpLadderPath1m evaluates the deterministic 3-tranche partial + Chandelier
// trailing exit state machine `amp_ladder_trail_v1` (MOMENTUM-PREREG.md §5):
//  1. Active Stop First (`Low <= active_stop` long / `High >= active_stop` short);
//     same-bar touch of active_stop and TP1/TP2 always resolves as active_stop first.
//  2. TP1: 35% @ +1.50R; schedules active_stop >= +0.15R effective next 1m bar.
//  3. TP2: 35% @ +3.00R; arms Chandelier runner trail effective next 1m bar.
//  4. Runner (30%, uncapped): trail_mult = 1.10 once running MFE >= 5.00R else 1.50;
//     active_stop(idx+1) = max_dir(active_stop(idx), +1.50R, Ext_idx - s*trail_mult*D).
//  5. 6.0h Stagnation Exit (end of 360th 1m bar): if TP1 unhit and excursion < +0.50R,
//     exit 100% at bar Close (`stagnation_exit_6h`).
//  6. Horizon Max Time Exit: exit any remaining open weight (1.00, 0.65, or 0.30) at Close.
func evalAmpLadderPath1m(
	pathBars []market.Kline,
	pathStartMs, pathEndMs, gradedAtMs int64,
	minRequiredBars int,
	entryPrice, stopDist float64,
	entryUnix int64,
	isLong bool,
	enableStagnation6h bool,
	fundingSnapshots []store.MarketSnapshot,
	fundingIntervalHours int,
) (ampLadderPathResult, bool) {
	var zero ampLadderPathResult
	const oneMinMs int64 = 60_000
	if len(pathBars) == 0 || entryPrice <= 0 || stopDist <= 0 {
		return zero, false
	}
	s := -1.0
	if isLong {
		s = 1.0
	}
	stopPct := stopDist / entryPrice
	activeStop := entryPrice - s*stopDist
	tp1Price := entryPrice + s*AmpLadderTP1R*stopDist
	tp2Price := entryPrice + s*AmpLadderTP2R*stopDist
	if stopPct <= 0 || activeStop <= 0 || tp1Price <= 0 || tp2Price <= 0 {
		return zero, false
	}

	maxDir := func(a, b float64) float64 {
		if isLong {
			return math.Max(a, b)
		}
		return math.Min(a, b)
	}

	type ladderTranche struct {
		weight    float64
		exitPrice float64
		exitUnix  int64
	}
	tranches := make([]ladderTranche, 0, 3)
	remWeight := 1.00
	tp1Hit := false
	tp2Hit := false
	closedEarly := false
	terminalIdx := -1
	reason := ""
	extPrice := entryPrice
	maxMFE := 0.0
	minMAE := 0.0
	stagEndMs := pathStartMs + int64(AmpLadderStagnationMinutes)*oneMinMs
	stagChecked := !enableStagnation6h

	for idx, b := range pathBars {
		var favR, advR float64
		if isLong {
			favR = (b.High - entryPrice) / stopDist
			advR = (b.Low - entryPrice) / stopDist
		} else {
			favR = (entryPrice - b.Low) / stopDist
			advR = (entryPrice - b.High) / stopDist
		}
		if idx == 0 || favR > maxMFE {
			maxMFE = favR
		}
		if closedEarly {
			// Position already 100% flat; continue scanning solely for full-horizon right-tail MFE.
			continue
		}
		if idx == 0 || advR < minMAE {
			minMAE = advR
		}

		if isLong && b.High > extPrice {
			extPrice = b.High
		} else if !isLong && b.Low < extPrice {
			extPrice = b.Low
		}
		barCloseUnix := (b.OpenTime + oneMinMs) / 1000

		// 1. Active Stop First (never uses ratchets triggered on current bar idx).
		hitStop := (isLong && b.Low <= activeStop) || (!isLong && b.High >= activeStop)
		if hitStop {
			tranches = append(tranches, ladderTranche{
				weight:    remWeight,
				exitPrice: activeStop,
				exitUnix:  barCloseUnix,
			})
			switch {
			case !tp1Hit:
				reason = "stop_loss"
				if minMAE > -1.0 {
					minMAE = -1.0
				}
			case !tp2Hit:
				reason = "tp1_be_stop"
			default:
				reason = "tp2_chandelier_stop"
			}
			remWeight = 0.0
			closedEarly = true
			terminalIdx = idx
			if reason == "stop_loss" {
				// Full -1.00R initial SL_0 invalidation terminates MFE accumulation
				// immediately, matching baseline GradeShadowSignal1m (h1_long / tp1).
				break
			}
			continue
		}

		nextActiveStop := activeStop

		// 2. TP1: 35% weight @ +1.50R; ratchet stop to +0.15R effective at idx+1.
		if !tp1Hit {
			hitTP1 := (isLong && b.High >= tp1Price) || (!isLong && b.Low <= tp1Price)
			if hitTP1 {
				tp1Hit = true
				tranches = append(tranches, ladderTranche{
					weight:    AmpLadderTP1Weight,
					exitPrice: tp1Price,
					exitUnix:  barCloseUnix,
				})
				remWeight = 1.0 - AmpLadderTP1Weight // 0.65
				if maxMFE < AmpLadderTP1R {
					maxMFE = AmpLadderTP1R
				}
				beStop := entryPrice + s*AmpLadderPostTP1StopR*stopDist
				nextActiveStop = maxDir(nextActiveStop, beStop)
			}
		}

		// 3. TP2: 35% weight @ +3.00R; arm Chandelier trail effective at idx+1.
		if !tp2Hit {
			hitTP2 := (isLong && b.High >= tp2Price) || (!isLong && b.Low <= tp2Price)
			if hitTP2 {
				tp2Hit = true
				tranches = append(tranches, ladderTranche{
					weight:    AmpLadderTP2Weight,
					exitPrice: tp2Price,
					exitUnix:  barCloseUnix,
				})
				remWeight = AmpLadderRunnerWeight // 0.30 exact
				if maxMFE < AmpLadderTP2R {
					maxMFE = AmpLadderTP2R
				}
			}
		}

		// 4. Runner Chandelier Ratchet (30% weight, uncapped, active once TP2 hit).
		if tp2Hit {
			mfeRIdx := s * (extPrice - entryPrice) / stopDist
			trailMult := AmpLadderChandelierMult
			if mfeRIdx >= AmpLadderTightenAtMFER {
				trailMult = AmpLadderChandelierTightR
			}
			floor15R := entryPrice + s*AmpLadderPostTP2FloorR*stopDist
			chandStop := extPrice - s*trailMult*stopDist
			nextActiveStop = maxDir(nextActiveStop, maxDir(floor15R, chandStop))
		}

		// 5. 6.0h Stagnation Exit (idx == 359 on contiguous 1m bars): if TP1 still unhit
		//    and excursion < +0.50R, exit 100% at bar Close.
		if !stagChecked && b.OpenTime+oneMinMs >= stagEndMs {
			stagChecked = true
			if !tp1Hit {
				curR := s * (b.Close - entryPrice) / stopDist
				if curR < AmpLadderStagnationMinR {
					tranches = append(tranches, ladderTranche{
						weight:    remWeight,
						exitPrice: b.Close,
						exitUnix:  barCloseUnix,
					})
					reason = "stagnation_exit_6h"
					remWeight = 0.0
					closedEarly = true
					terminalIdx = idx
					continue
				}
			}
		}

		activeStop = nextActiveStop
	}

	if closedEarly {
		if len(pathBars) < minRequiredBars && !isContiguous1mPrefix(pathBars[:terminalIdx+1], pathStartMs, oneMinMs) {
			return zero, false
		}
	} else {
		if gradedAtMs < pathEndMs || len(pathBars) < minRequiredBars {
			return zero, false
		}
		lastBar := pathBars[len(pathBars)-1]
		lastCloseUnix := (lastBar.OpenTime + oneMinMs) / 1000
		tranches = append(tranches, ladderTranche{
			weight:    remWeight,
			exitPrice: lastBar.Close,
			exitUnix:  lastCloseUnix,
		})
		switch {
		case !tp1Hit:
			reason = "time_exit"
		case !tp2Hit:
			reason = "tp1_time_exit"
		default:
			reason = "tp2_runner_time_exit"
		}
	}

	if len(tranches) == 0 {
		return zero, false
	}

	grossR := 0.0
	fundingR := 0.0
	weightedExitPrice := 0.0
	terminalExitUnix := tranches[len(tranches)-1].exitUnix
	for _, tr := range tranches {
		grossR += tr.weight * s * (tr.exitPrice - entryPrice) / stopDist
		fundingR += tr.weight * computeHoldFundingR(fundingSnapshots, isLong, entryUnix, tr.exitUnix, stopPct, fundingIntervalHours)
		weightedExitPrice += tr.weight * tr.exitPrice
	}
	if weightedExitPrice <= 0 || math.IsNaN(grossR) || math.IsInf(grossR, 0) ||
		math.IsNaN(fundingR) || math.IsInf(fundingR, 0) {
		return zero, false
	}

	return ampLadderPathResult{
		reason:            reason,
		weightedExitPrice: weightedExitPrice,
		terminalExitUnix:  terminalExitUnix,
		grossR:            grossR,
		fundingR:          fundingR,
		maxMFE:            maxMFE,
		minMAE:            minMAE,
	}, true
}

// GradeShadowSignal1m is a pure deterministic 1m path & Post-Only maker fill
// grader implementing MULTI-ROUTE-DESIGN.md §5.4 (post-12-16 v1.1 upgrade):
//   - Filters input 1m klines strictly to closed bars (`OpenTime + 60_000 <= gradedAt`).
//   - Enforces >= 90% 1m bar completeness (`minRequiredBars`, 648/720 for 12h)
//     unless SL already hit on a contiguous prefix from entry.
//   - Taker track: anchors entry price & 1R stop (`open0 -/+ StopDistance`) to
//     `takerBars[0].Open` (`HH:00:00` 1m open); deducts 0.15% round-trip fee and
//     realized hold-period funding `fundingR`.
//   - Simulated Post-Only Maker track: inspects `[t0, t0+10m)` closed 1m bars
//     against resting limit `sig.EntryRefPrice` (`wouldCross` on `makerWinBars[0].Open`),
//     charging 0.095% (`9.5 bps`: 2 bps Maker GTX entry + 5 bps Taker Market exit
//   - 2.5 bps exit slippage) plus realized hold-period funding `fundingR`.
func GradeShadowSignal1m(
	sig store.BucketShadowSignal,
	klines1m []market.Kline,
	takerFee, makerFee float64,
	makerWindowMins int,
	gradedAt time.Time,
	fundingSnapshots ...store.MarketSnapshot,
) (store.BucketShadowGradeUpdate, bool) {
	return gradeShadowSignal1mWithInterval(sig, klines1m, takerFee, makerFee, makerWindowMins, gradedAt, 0, fundingSnapshots)
}

func gradeShadowSignal1mWithInterval(
	sig store.BucketShadowSignal,
	klines1m []market.Kline,
	takerFee, makerFee float64,
	makerWindowMins int,
	gradedAt time.Time,
	fundingIntervalHours int,
	fundingSnapshots []store.MarketSnapshot,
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
	if gradedAt.IsZero() {
		gradedAt = time.Now().UTC()
	} else {
		gradedAt = gradedAt.UTC()
	}

	const oneMinMs int64 = 60_000
	gradedAtMs := gradedAt.UnixMilli()

	// Filter strictly to valid CLOSED 1m bars (`OpenTime + 60_000 <= gradedAtMs`)
	// and sort/dedup ascending by OpenTime so unclosed forming bars never leak in.
	bars := make([]market.Kline, 0, len(klines1m))
	for _, k := range klines1m {
		if k.OpenTime <= 0 || k.OpenTime+oneMinMs > gradedAtMs {
			continue
		}
		if k.Open <= 0 || k.High <= 0 || k.Low <= 0 || k.Close <= 0 || k.High < k.Low {
			continue
		}
		if math.IsNaN(k.Open) || math.IsNaN(k.High) || math.IsNaN(k.Low) || math.IsNaN(k.Close) ||
			math.IsInf(k.Open, 0) || math.IsInf(k.High, 0) || math.IsInf(k.Low, 0) || math.IsInf(k.Close, 0) {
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
	minRequiredBars := int(math.Ceil(0.90*float64(horizonHours*60) - 1e-9))
	if minRequiredBars < 1 {
		minRequiredBars = 1
	}

	t0Ms := sig.EvalHourUnix * 1000
	horizonMs := int64(math.Round(horizonHours * 3600_000))
	tEndMs := t0Ms + horizonMs
	isLong := strings.EqualFold(sig.Direction, "long")

	// Collect closed 1m bars in [t0, t0 + horizon).
	takerBars := make([]market.Kline, 0, len(bars))
	for _, b := range bars {
		if b.OpenTime >= t0Ms && b.OpenTime+oneMinMs <= tEndMs {
			takerBars = append(takerBars, b)
		}
	}
	if len(takerBars) == 0 || takerBars[0].OpenTime >= t0Ms+5*oneMinMs {
		return zero, false
	}

	useAmpLadder := strings.EqualFold(strings.TrimSpace(sig.ExitMode), store.RouteExitModeAmpLadderTrailV1) ||
		(strings.TrimSpace(sig.ExitMode) == "" &&
			(strings.EqualFold(strings.TrimSpace(sig.BucketID), store.BucketIDAmpMomentum) ||
				strings.EqualFold(strings.TrimSpace(sig.BucketID), store.BucketIDAmpStructureMomentum)))
	if useAmpLadder {
		takerEntryPrice := takerBars[0].Open
		takerStopPct := sig.StopDistance / takerEntryPrice
		if takerEntryPrice <= 0 || takerStopPct <= 0 {
			return zero, false
		}
		takerEntryUnix := takerBars[0].OpenTime / 1000
		takerRes, okTaker := evalAmpLadderPath1m(
			takerBars, t0Ms, tEndMs, gradedAtMs, minRequiredBars,
			takerEntryPrice, sig.StopDistance, takerEntryUnix,
			isLong, true, fundingSnapshots, fundingIntervalHours,
		)
		if !okTaker {
			return zero, false
		}
		takerNetR := takerRes.grossR - (takerFee / takerStopPct) - takerRes.fundingR
		stressFee := DefaultShadowTakerStressRoundTripFee
		takerNetStressVal := takerRes.grossR - (stressFee / takerStopPct) - takerRes.fundingR
		takerNetStressPtr := &takerNetStressVal

		// 12h horizon sidecar metric for baseline bucket comparability (MOMENTUM-PREREG.md §5).
		var takerGross12hPtr, takerNet12hPtr *float64
		horizon12hMs := int64(math.Round(store.DefaultRouteTimeExitHours * 3600_000))
		tEnd12hMs := t0Ms + horizon12hMs
		minReq12h := int(math.Ceil(0.90*float64(store.DefaultRouteTimeExitHours*60) - 1e-9))
		takerBars12h := make([]market.Kline, 0, len(takerBars))
		for _, b := range takerBars {
			if b.OpenTime >= t0Ms && b.OpenTime+oneMinMs <= tEnd12hMs {
				takerBars12h = append(takerBars12h, b)
			}
		}
		if len(takerBars12h) > 0 {
			if res12h, ok12h := evalAmpLadderPath1m(
				takerBars12h, t0Ms, tEnd12hMs, gradedAtMs, minReq12h,
				takerEntryPrice, sig.StopDistance, takerEntryUnix,
				isLong, true, fundingSnapshots, fundingIntervalHours,
			); ok12h {
				g12 := res12h.grossR
				n12 := res12h.grossR - (takerFee / takerStopPct) - res12h.fundingR
				takerGross12hPtr = &g12
				takerNet12hPtr = &n12
			}
		}

		// Secondary track: 10m Post-Only Maker simulation at sig.EntryRefPrice
		// under identical amp_ladder_trail_v1 exit stages with 9.5 bps + tranche-weighted funding_r.
		makerStopPct := sig.StopDistance / sig.EntryRefPrice
		s := -1.0
		if isLong {
			s = 1.0
		}
		if makerStopPct <= 0 || (sig.EntryRefPrice-s*sig.StopDistance) <= 0 ||
			(sig.EntryRefPrice+s*AmpLadderTP1R*sig.StopDistance) <= 0 ||
			(sig.EntryRefPrice+s*AmpLadderTP2R*sig.StopDistance) <= 0 {
			return zero, false
		}
		makerEndMs := t0Ms + int64(makerWindowMins)*oneMinMs
		makerWinBars := make([]market.Kline, 0, makerWindowMins)
		for _, b := range bars {
			if b.OpenTime >= t0Ms && b.OpenTime+oneMinMs <= makerEndMs {
				makerWinBars = append(makerWinBars, b)
			}
		}
		if len(makerWinBars) == 0 || makerWinBars[0].OpenTime >= t0Ms+5*oneMinMs {
			return zero, false
		}

		makerFilled := false
		makerStatus := store.MakerSimStatusTimeout
		var makerFillOpenMs int64
		var makerFillUnix int64
		var makerExitReason string
		var makerExitPrice float64
		var makerGrossPtr, makerNetPtr *float64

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
			if !makerFilled {
				minMakerWinBars := int(math.Ceil(0.90*float64(makerWindowMins) - 1e-9))
				if minMakerWinBars < 1 {
					minMakerWinBars = 1
				}
				if gradedAtMs < makerEndMs || len(makerWinBars) < minMakerWinBars {
					return zero, false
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
			makerRes, okMaker := evalAmpLadderPath1m(
				makerBars, makerFillOpenMs, makerPathEndMs, gradedAtMs, minRequiredBars,
				sig.EntryRefPrice, sig.StopDistance, makerFillUnix,
				isLong, true, fundingSnapshots, fundingIntervalHours,
			)
			if !okMaker {
				return zero, false
			}
			makerExitReason = makerRes.reason
			makerExitPrice = makerRes.weightedExitPrice
			mGross := makerRes.grossR
			mNet := mGross - (makerFee / makerStopPct) - makerRes.fundingR
			makerGrossPtr = &mGross
			makerNetPtr = &mNet
		}

		return store.BucketShadowGradeUpdate{
			TakerExitReason:   takerRes.reason,
			TakerExitPrice:    takerRes.weightedExitPrice,
			TakerExitTimeUnix: takerRes.terminalExitUnix,
			TakerGrossR:       takerRes.grossR,
			TakerNetR:         takerNetR,
			TakerNetStressR:   takerNetStressPtr,
			TakerGross12hR:    takerGross12hPtr,
			TakerNet12hR:      takerNet12hPtr,
			TakerMFER:         takerRes.maxMFE,
			TakerMAER:         takerRes.minMAE,
			FundingR:          takerRes.fundingR,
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

	// 1. Score Taker Track anchored to takerBars[0].Open (HH:00:00 1m open).
	useTP1 := sig.TargetR > 0 && !math.IsNaN(sig.TargetR) && !math.IsInf(sig.TargetR, 0)
	takerEntryPrice := takerBars[0].Open
	var takerStopLoss, takerTakeProfit float64
	if isLong {
		takerStopLoss = takerEntryPrice - sig.StopDistance
		if useTP1 {
			takerTakeProfit = takerEntryPrice + sig.TargetR*sig.StopDistance
		}
	} else {
		takerStopLoss = takerEntryPrice + sig.StopDistance
		if useTP1 {
			takerTakeProfit = takerEntryPrice - sig.TargetR*sig.StopDistance
		}
	}
	takerStopPct := sig.StopDistance / takerEntryPrice
	if takerStopLoss <= 0 || takerStopPct <= 0 || (useTP1 && takerTakeProfit <= 0) {
		return zero, false
	}

	takerReason := "time_exit"
	takerExitPrice := takerBars[len(takerBars)-1].Close
	takerExitUnix := (takerBars[len(takerBars)-1].OpenTime + oneMinMs) / 1000
	takerExitIdx := -1
	var takerGrossR float64
	maxMFE := 0.0
	minMAE := 0.0

	for idx, b := range takerBars {
		var favR, advR float64
		var hitSL bool
		if isLong {
			favR = (b.High - takerEntryPrice) / sig.StopDistance
			advR = (b.Low - takerEntryPrice) / sig.StopDistance
			hitSL = b.Low <= takerStopLoss
		} else {
			favR = (takerEntryPrice - b.Low) / sig.StopDistance
			advR = (takerEntryPrice - b.High) / sig.StopDistance
			hitSL = b.High >= takerStopLoss
		}
		if idx == 0 || favR > maxMFE {
			maxMFE = favR
		}
		if takerReason == "time_exit" {
			if idx == 0 || advR < minMAE {
				minMAE = advR
			}
			if hitSL {
				// Conservative same-bar ambiguity rule: check SL FIRST; same-bar SL+TP1 = stop_loss (-1.00R gross).
				takerReason = "stop_loss"
				takerExitIdx = idx
				takerExitPrice = takerStopLoss
				takerExitUnix = (b.OpenTime + oneMinMs) / 1000
				takerGrossR = -1.0
				if minMAE > -1.0 {
					minMAE = -1.0
				}
				break
			}
			if useTP1 {
				hitTP1 := (isLong && b.High >= takerTakeProfit) || (!isLong && b.Low <= takerTakeProfit)
				if hitTP1 {
					takerReason = "tp1_hit"
					takerExitIdx = idx
					takerExitPrice = takerTakeProfit
					takerExitUnix = (b.OpenTime + oneMinMs) / 1000
					takerGrossR = sig.TargetR
					if maxMFE < sig.TargetR {
						maxMFE = sig.TargetR
					}
					// Continue scanning remaining bars solely for 12h right-tail MFE observation (Audit §3.3 #2)
					// while locking exit reason/price/time/grossR/MAE at the exact TP1 touch candle.
				}
			}
		}
	}

	if takerReason == "stop_loss" || takerReason == "tp1_hit" {
		if len(takerBars) < minRequiredBars && !isContiguous1mPrefix(takerBars[:takerExitIdx+1], t0Ms, oneMinMs) {
			return zero, false
		}
	} else {
		if gradedAtMs < tEndMs || len(takerBars) < minRequiredBars {
			return zero, false
		}
		if isLong {
			takerGrossR = (takerExitPrice - takerEntryPrice) / sig.StopDistance
		} else {
			takerGrossR = (takerEntryPrice - takerExitPrice) / sig.StopDistance
		}
	}

	takerEntryUnix := takerBars[0].OpenTime / 1000
	takerFundingR := computeHoldFundingR(fundingSnapshots, isLong, takerEntryUnix, takerExitUnix, takerStopPct, fundingIntervalHours)
	takerNetR := takerGrossR - (takerFee / takerStopPct) - takerFundingR
	var takerNetStressPtr *float64
	if strings.EqualFold(strings.TrimSpace(sig.BucketID), store.BucketIDPosRetestMomentum) {
		stressVal := takerGrossR - (DefaultShadowTakerStressRoundTripFee / takerStopPct) - takerFundingR
		takerNetStressPtr = &stressVal
	}

	// 2. Score Simulated Post-Only (GTX) Maker Track against resting limit sig.EntryRefPrice.
	makerStopPct := sig.StopDistance / sig.EntryRefPrice
	var makerStopLoss, makerTakeProfit float64
	if isLong {
		makerStopLoss = sig.EntryRefPrice - sig.StopDistance
		if useTP1 {
			makerTakeProfit = sig.EntryRefPrice + sig.TargetR*sig.StopDistance
		}
	} else {
		makerStopLoss = sig.EntryRefPrice + sig.StopDistance
		if useTP1 {
			makerTakeProfit = sig.EntryRefPrice - sig.TargetR*sig.StopDistance
		}
	}
	if makerStopPct <= 0 || makerStopLoss <= 0 || (useTP1 && makerTakeProfit <= 0) {
		return zero, false
	}

	makerEndMs := t0Ms + int64(makerWindowMins)*oneMinMs
	makerWinBars := make([]market.Kline, 0, makerWindowMins)
	for _, b := range bars {
		if b.OpenTime >= t0Ms && b.OpenTime+oneMinMs <= makerEndMs {
			makerWinBars = append(makerWinBars, b)
		}
	}
	if len(makerWinBars) == 0 || makerWinBars[0].OpenTime >= t0Ms+5*oneMinMs {
		return zero, false
	}

	makerFilled := false
	makerStatus := store.MakerSimStatusTimeout
	var makerFillOpenMs int64
	var makerFillUnix int64
	var makerExitReason string
	var makerExitPrice float64
	var makerGrossPtr, makerNetPtr *float64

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
		if !makerFilled {
			minMakerWinBars := int(math.Ceil(0.90*float64(makerWindowMins) - 1e-9))
			if minMakerWinBars < 1 {
				minMakerWinBars = 1
			}
			if gradedAtMs < makerEndMs || len(makerWinBars) < minMakerWinBars {
				return zero, false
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
		if len(makerBars) == 0 {
			return zero, false
		}

		makerExitReason = "time_exit"
		makerExitPrice = makerBars[len(makerBars)-1].Close
		makerExitUnix := (makerBars[len(makerBars)-1].OpenTime + oneMinMs) / 1000
		makerExitIdx := -1
		var mGross float64
		for idx, b := range makerBars {
			hitSL := (isLong && b.Low <= makerStopLoss) || (!isLong && b.High >= makerStopLoss)
			if hitSL {
				makerExitReason = "stop_loss"
				makerExitIdx = idx
				makerExitPrice = makerStopLoss
				makerExitUnix = (b.OpenTime + oneMinMs) / 1000
				mGross = -1.0
				break
			}
			if useTP1 {
				hitTP1 := (isLong && b.High >= makerTakeProfit) || (!isLong && b.Low <= makerTakeProfit)
				if hitTP1 {
					makerExitReason = "tp1_hit"
					makerExitIdx = idx
					makerExitPrice = makerTakeProfit
					makerExitUnix = (b.OpenTime + oneMinMs) / 1000
					mGross = sig.TargetR
					break
				}
			}
		}

		if makerExitReason == "stop_loss" || makerExitReason == "tp1_hit" {
			if len(makerBars) < minRequiredBars && !isContiguous1mPrefix(makerBars[:makerExitIdx+1], makerFillOpenMs, oneMinMs) {
				return zero, false
			}
		} else {
			if gradedAtMs < makerPathEndMs || len(makerBars) < minRequiredBars {
				return zero, false
			}
			if isLong {
				mGross = (makerExitPrice - sig.EntryRefPrice) / sig.StopDistance
			} else {
				mGross = (sig.EntryRefPrice - makerExitPrice) / sig.StopDistance
			}
		}

		makerFundingR := computeHoldFundingR(fundingSnapshots, isLong, makerFillUnix, makerExitUnix, makerStopPct, fundingIntervalHours)
		mNet := mGross - (makerFee / makerStopPct) - makerFundingR
		makerGrossPtr = &mGross
		makerNetPtr = &mNet
	}

	return store.BucketShadowGradeUpdate{
		TakerExitReason:   takerReason,
		TakerExitPrice:    takerExitPrice,
		TakerExitTimeUnix: takerExitUnix,
		TakerGrossR:       takerGrossR,
		TakerNetR:         takerNetR,
		TakerNetStressR:   takerNetStressPtr,
		TakerMFER:         maxMFE,
		TakerMAER:         minMAE,
		FundingR:          takerFundingR,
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
