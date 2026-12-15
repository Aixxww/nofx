package localdata

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"nofx/store"
)

var (
	globalTelemetryMu            sync.RWMutex
	globalTelemetry              FlowTelemetrySummary
	globalTelemetryTestOverrides int
	activeBackgroundServices     atomic.Int32
	serviceInitializedForDefault atomic.Bool
)

// GlobalLastTelemetry returns a process-wide copy of the most recently emitted
// localdata FlowTelemetrySummary (used by the §7.3 #2 post-restart cycle-sync
// barrier before hourly multi-route / shadow evaluation).
func GlobalLastTelemetry() FlowTelemetrySummary {
	globalTelemetryMu.RLock()
	defer globalTelemetryMu.RUnlock()
	return globalTelemetry
}

// IsGlobalTelemetryArmed reports whether a live localdata.Service background
// refresh loop is active in this process (production startup via Init +
// NewService / Service.Run) or an explicit unit-test telemetry snapshot is
// installed via SetGlobalLastTelemetryForTest. Offline tests using standalone
// SQLite providers without a running localdata.Service return false so the
// cycle-sync barrier still enforces causal snapshot freshness without
// deadlocking on localdata.TotalCycles == 0.
func IsGlobalTelemetryArmed() bool {
	if activeBackgroundServices.Load() > 0 || serviceInitializedForDefault.Load() {
		return true
	}
	globalTelemetryMu.RLock()
	armed := globalTelemetryTestOverrides > 0
	globalTelemetryMu.RUnlock()
	return armed
}

// SetGlobalLastTelemetryForTest overrides the process-wide telemetry snapshot
// for unit tests and returns a callback restoring the previous state.
func SetGlobalLastTelemetryForTest(sum FlowTelemetrySummary) func() {
	globalTelemetryMu.Lock()
	prev := globalTelemetry
	globalTelemetry = sum
	globalTelemetryTestOverrides++
	globalTelemetryMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			globalTelemetryMu.Lock()
			globalTelemetry = prev
			if globalTelemetryTestOverrides > 0 {
				globalTelemetryTestOverrides--
			}
			globalTelemetryMu.Unlock()
		})
	}
}

// FlowTelemetrySystemConfigKey stores the latest cycle and cumulative telemetry
// counters in system_config so acceptance metrics (§8) can be queried via
// sqlite3 without any UI changes.
const FlowTelemetrySystemConfigKey = "localdata.flow_telemetry_v1"

// flowCoverageQueryStore is optionally implemented by *store.MarketDataStore to
// compute trailing 4h net-flow & 2h/30m LS readiness in one indexed SQL pass.
type flowCoverageQueryStore interface {
	FlowCoverageStats(exchange string, symbols []string, evalTime time.Time) (map[string]store.FlowSymbolCoverageStat, error)
}

// WSBucketFlushStats summarizes one cycle's finalized aggTrade WS bucket flush.
type WSBucketFlushStats struct {
	TotalRows         int `json:"total_rows"`
	CompleteRows      int `json:"complete_rows"`
	ZeroTradeComplete int `json:"zero_trade_complete"`
	PartialRows       int `json:"partial_rows"`
}

// FlowCycleTelemetry captures per-cycle §8 acceptance and guardrail metrics.
type FlowCycleTelemetry struct {
	Timestamp         time.Time        `json:"timestamp"`
	Mode              FlowUniverseMode `json:"mode"`
	Cycle             uint64           `json:"cycle"`
	ShardIndex        int              `json:"shard_index"`
	PoolSymbols       int              `json:"pool_symbols"`
	UniverseSymbols   int              `json:"universe_symbols"`
	ActiveSymbols     int              `json:"active_symbols"`
	OfficialPolled    int              `json:"official_polled"`
	WarmBackfillsDone int              `json:"warm_backfills_done"`
	WarmPending       int              `json:"warm_pending"`
	AbortedByCooldown bool             `json:"aborted_by_cooldown,omitempty"`

	// Rows persisted this cycle
	BinanceRows int                `json:"binance_rows"`
	OKXRows     int                `json:"okx_rows"`
	WSFlush     WSBucketFlushStats `json:"ws_flush"`

	// HTTP request & rate-limit telemetry (§8 M8)
	BinanceFapiReqs     int64 `json:"binance_fapi_reqs"`
	BinanceKlinesReqs   int64 `json:"binance_klines_reqs"`
	BinanceOfficialReqs int64 `json:"binance_official_reqs"`
	OKXReqs             int64 `json:"okx_reqs"`
	OKXNegCacheHits     int64 `json:"okx_neg_cache_hits"`
	HTTP418Total        int64 `json:"http_418_total"`
	HTTP429Total        int64 `json:"http_429_total"`
	LastUsedWeight1M    int   `json:"last_used_weight_1m"`
	MaxUsedWeight1M     int   `json:"max_used_weight_1m"`
	CycleDurationMs     int64 `json:"cycle_duration_ms"`

	// §8 Coverage & freshness percentages across evaluated active symbols
	EvaluatedSymbols   int     `json:"evaluated_symbols"`
	FlowOKCount        int     `json:"flow_ok_count"`
	FlowOKPct          float64 `json:"flow_ok_pct"`          // M1: ls<=2h AND >=36/48 4h net_flow
	NetFlow4hOKCount   int     `json:"netflow_4h_ok_count"`  // M2: >=36/48 closed 5m buckets
	NetFlow4hOKPct     float64 `json:"netflow_4h_ok_pct"`
	LSFresh2hCount     int     `json:"ls_fresh_2h_count"`    // M3: global_ls & top_ls_pos <= 7200s
	LSFresh2hPct       float64 `json:"ls_fresh_2h_pct"`
	LSFresh30mCount    int     `json:"ls_fresh_30m_count"`   // M3: global_ls & top_ls_pos <= 1800s
	LSFresh30mPct      float64 `json:"ls_fresh_30m_pct"`
	WSCompletePctCycle float64 `json:"ws_complete_pct_cycle"` // M6: % complete among flushed WS rows
	WSCompletePct1h    float64 `json:"ws_complete_pct_1h"`    // M6: % complete across trailing 1h WS rows
}

// FlowTelemetrySummary combines cumulative process counters with the latest cycle.
type FlowTelemetrySummary struct {
	UpdatedAt              time.Time          `json:"updated_at"`
	TotalCycles            uint64             `json:"total_cycles"`
	TotalCooldownAborts    uint64             `json:"total_cooldown_aborts"`
	TotalBinanceFapiReqs   int64              `json:"total_binance_fapi_reqs"`
	TotalBinanceKlinesReqs int64              `json:"total_binance_klines_reqs"`
	TotalBinanceOfficReqs  int64              `json:"total_binance_official_reqs"`
	TotalOKXReqs           int64              `json:"total_okx_reqs"`
	TotalOKXNegCacheHits   int64              `json:"total_okx_neg_cache_hits"`
	HTTP418Count           int64              `json:"http_418_count"`
	HTTP429Count           int64              `json:"http_429_count"`
	MaxCycleDurationMs     int64              `json:"max_cycle_duration_ms"`
	Latest                 FlowCycleTelemetry `json:"latest"`
}

func pct(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return math.Round((100.0*float64(num)/float64(den))*100) / 100
}

func (s *Service) emitFlowTelemetry(evalTime time.Time, evalSymbols []string, t FlowCycleTelemetry) {
	binCounts := s.fetcher.DrainRequestCounts()
	okxReqs, okxNegHits := s.okx.DrainRequestCounts()
	gateStats := s.fetcher.effectiveGate().Stats(true)

	t.Timestamp = evalTime.UTC()
	t.BinanceFapiReqs = binCounts.FapiBulkAndOI
	t.BinanceKlinesReqs = binCounts.Klines
	t.BinanceOfficialReqs = binCounts.FuturesData
	t.OKXReqs = okxReqs
	t.OKXNegCacheHits = okxNegHits
	t.HTTP418Total = gateStats.Count418
	t.HTTP429Total = gateStats.Count429
	t.LastUsedWeight1M = gateStats.LastUsedWeight
	t.MaxUsedWeight1M = gateStats.MaxUsedWeight
	t.WSCompletePctCycle = pct(t.WSFlush.CompleteRows, t.WSFlush.TotalRows)

	// Compute §8 acceptance rates (M1 flow_ok, M2 4h net_flow, M3 LS freshness, M6 1h WS completeness).
	if covStore, ok := s.store.(flowCoverageQueryStore); ok && len(evalSymbols) > 0 {
		if covMap, err := covStore.FlowCoverageStats("binance", evalSymbols, evalTime); err == nil {
			evalUnix := evalTime.UTC().Unix()
			var wsComp1h, wsObs1h int
			t.EvaluatedSymbols = len(evalSymbols)
			for _, sym := range evalSymbols {
				st := covMap[sym]
				nfOK := st.NetFlowBuckets4h >= 36
				ls2h := st.LatestLSTs > 0 && (evalUnix-st.LatestLSTs) <= 7200
				ls30m := st.LatestLSTs > 0 && (evalUnix-st.LatestLSTs) <= 1800
				if nfOK {
					t.NetFlow4hOKCount++
				}
				if ls2h {
					t.LSFresh2hCount++
				}
				if ls30m {
					t.LSFresh30mCount++
				}
				if nfOK && ls2h {
					t.FlowOKCount++
				}
				wsComp1h += st.WSCompleteBuckets1h
				wsObs1h += st.WSObservedBuckets1h
			}
			t.FlowOKPct = pct(t.FlowOKCount, t.EvaluatedSymbols)
			t.NetFlow4hOKPct = pct(t.NetFlow4hOKCount, t.EvaluatedSymbols)
			t.LSFresh2hPct = pct(t.LSFresh2hCount, t.EvaluatedSymbols)
			t.LSFresh30mPct = pct(t.LSFresh30mCount, t.EvaluatedSymbols)
			t.WSCompletePct1h = pct(wsComp1h, wsObs1h)
		} else {
			log.Printf("⚠️ local flow stats: flow coverage stats: %v", err)
		}
	}

	s.telemetryMu.Lock()
	if s.telemetry.TotalCycles == 0 {
		if cfgStore, ok := s.store.(SystemConfigStore); ok {
			if raw, err := cfgStore.GetSystemConfig(FlowTelemetrySystemConfigKey); err == nil && raw != "" {
				var prev FlowTelemetrySummary
				if json.Unmarshal([]byte(raw), &prev) == nil {
					s.telemetry = prev
				}
			}
		}
	}
	s.telemetry.UpdatedAt = t.Timestamp
	s.telemetry.TotalCycles++
	if t.AbortedByCooldown {
		s.telemetry.TotalCooldownAborts++
	}
	s.telemetry.TotalBinanceFapiReqs += t.BinanceFapiReqs
	s.telemetry.TotalBinanceKlinesReqs += t.BinanceKlinesReqs
	s.telemetry.TotalBinanceOfficReqs += t.BinanceOfficialReqs
	s.telemetry.TotalOKXReqs += t.OKXReqs
	s.telemetry.TotalOKXNegCacheHits += t.OKXNegCacheHits
	delta418 := max(int64(0), t.HTTP418Total-s.lastGate418)
	s.lastGate418 = t.HTTP418Total
	delta429 := max(int64(0), t.HTTP429Total-s.lastGate429)
	s.lastGate429 = t.HTTP429Total
	s.telemetry.HTTP418Count += delta418
	s.telemetry.HTTP429Count += delta429
	if t.CycleDurationMs > s.telemetry.MaxCycleDurationMs {
		s.telemetry.MaxCycleDurationMs = t.CycleDurationMs
	}
	s.telemetry.Latest = t
	snapshot := s.telemetry
	s.telemetryMu.Unlock()

	globalTelemetryMu.Lock()
	globalTelemetry = snapshot
	globalTelemetryMu.Unlock()

	wsCompStr := "n/a(rows=0)"
	if t.WSFlush.TotalRows > 0 {
		wsCompStr = fmt.Sprintf("%.1f%%(rows=%d,zero=%d,part=%d)",
			t.WSCompletePctCycle, t.WSFlush.TotalRows, t.WSFlush.ZeroTradeComplete, t.WSFlush.PartialRows)
	}
	log.Printf("[FLOW-TELEMETRY] mode=%s cycle=%d shard=%d pool_syms=%d flow_univ=%d active=%d off_polled=%d warm=%d/%d "+
		"flow_ok=%.1f%%(%d/%d) nf4h_ok=%.1f%% ls_2h=%.1f%% ls_30m=%.1f%% ws_comp=%s ws_1h=%.1f%% "+
		"req_bin=(fapi:%d,kl:%d,off:%d) req_okx=%d(neg:%d) rows=(bin:%d,okx:%d) 418=%d 429=%d wt1m=%d/%d cycle_ms=%d",
		t.Mode, t.Cycle, t.ShardIndex, t.PoolSymbols, t.UniverseSymbols, t.ActiveSymbols,
		t.OfficialPolled, t.WarmBackfillsDone, t.WarmPending,
		t.FlowOKPct, t.FlowOKCount, t.EvaluatedSymbols,
		t.NetFlow4hOKPct, t.LSFresh2hPct, t.LSFresh30mPct,
		wsCompStr, t.WSCompletePct1h,
		t.BinanceFapiReqs, t.BinanceKlinesReqs, t.BinanceOfficialReqs,
		t.OKXReqs, t.OKXNegCacheHits,
		t.BinanceRows, t.OKXRows,
		snapshot.HTTP418Count, snapshot.HTTP429Count,
		t.LastUsedWeight1M, t.MaxUsedWeight1M,
		t.CycleDurationMs)

	if cfgStore, ok := s.store.(SystemConfigStore); ok {
		if raw, err := json.Marshal(snapshot); err == nil {
			s.storeWriteMu.Lock()
			_ = cfgStore.SetSystemConfig(FlowTelemetrySystemConfigKey, string(raw))
			s.storeWriteMu.Unlock()
		}
	}
}

// LastTelemetry returns a copy of the Service's in-memory telemetry summary.
func (s *Service) LastTelemetry() FlowTelemetrySummary {
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	return s.telemetry
}
