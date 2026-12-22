package localdata

import (
	"context"
	"log"
	"nofx/market/binancegate"
	"nofx/store"
	"sort"
	"sync"
	"time"
)

const (
	// flowSaveSymbolBatchSize bounds each SQLite upsert transaction to 25
	// symbols (~375 rows, <15ms lock hold under journal_mode=DELETE), cutting
	// fsync commits ~11x without risking busy_timeout contention (§5.1).
	flowSaveSymbolBatchSize = 25

	// okxParallelTimeout bounds the auxiliary OKX goroutine so OKX latency can
	// never overrun the 300s 5-minute refresh ticker (§4.2 #4, §4.4 #1).
	okxParallelTimeout = 240 * time.Second

	// displayLegShedElapsedThreshold triggers odd-cycle load-shedding of the 2
	// display-only /futures/data/* legs when cycle elapsed time exceeds 150s (§4.4 #2).
	displayLegShedElapsedThreshold = 150 * time.Second
	displayLegShedEntrantBurst     = 40

	// Backfill limits (§4.2, §6.3)
	warmEntryKlineLimit    = 52  // 4h 15m closed 5m bars (Weight = 1)
	warmEntryOfficialLimit = 75  // 6h 15m 5m points (1 call/leg)
	maxOutageBackfillLimit = 290 // 24h + 10m overlap (Weight = 2 on klines, 1 call/leg on /futures/data)
	outageGapThresholdSec  = 50 * 60
)

type latestKlineTsStore interface {
	LatestKlineFlowTimestamps(exchange string, symbols []string) (map[string]int64, error)
}

type cvdAnchorWithTsStore interface {
	FlowCVDAnchorWithTs(exchange, symbol string, before time.Time) (float64, int64, bool, error)
}

type symbolFlowPlan struct {
	symbol        string
	inPool        bool
	klineLimit    int
	pollOfficial  bool
	officialLimit int
	isWarmTarget  bool
}

func (s *Service) ensureUniverseLoaded() {
	s.universeInitMu.Lock()
	defer s.universeInitMu.Unlock()
	if s.universe == nil {
		s.universe = NewFlowUniverseManager(s.cfg.Universe)
	}
	if !s.universeLoaded {
		if cfgStore, ok := s.store.(SystemConfigStore); ok {
			if restored, err := s.universe.LoadFromStore(cfgStore); err != nil {
				log.Printf("⚠️ local flow stats: restore flow universe state: %v", err)
			} else if restored {
				log.Printf("✓ local flow stats: restored %d FlowUniverse members from system_config", s.universe.ActiveCount())
			}
		}
		s.universeLoaded = true
	}
}

func (s *Service) latestSnapshotBatch() ([]SymbolSnapshot, error) {
	s.snapCacheMu.RLock()
	if len(s.lastSnapshotBatch) > 0 {
		cp := make([]SymbolSnapshot, len(s.lastSnapshotBatch))
		copy(cp, s.lastSnapshotBatch)
		s.snapCacheMu.RUnlock()
		return cp, nil
	}
	s.snapCacheMu.RUnlock()

	stored, err := s.store.LatestSnapshots()
	if err != nil || len(stored) == 0 {
		return nil, err
	}
	out := make([]SymbolSnapshot, len(stored))
	for i, r := range stored {
		out[i] = SymbolSnapshot{
			Symbol:          r.Symbol,
			LastPrice:       r.LastPrice,
			PriceChangePct:  r.PriceChangePct,
			QuoteVolume:     r.QuoteVolume,
			Volume:          r.Volume,
			HighPrice:       r.HighPrice,
			LowPrice:        r.LowPrice,
			MarkPrice:       r.MarkPrice,
			FundingRate:     r.FundingRate,
			OpenInterest:    r.OpenInterest,
			OpenInterestVal: r.OpenInterestVal,
			CapturedAt:      r.CapturedAt,
		}
	}
	return out, nil
}

func (s *Service) saveFlowStatsLocked(rows []store.FlowStatsSnapshot, cols []string) error {
	if len(rows) == 0 {
		return nil
	}
	s.storeWriteMu.Lock()
	defer s.storeWriteMu.Unlock()
	return s.store.SaveFlowStats(rows, cols)
}

type decoupledFlowRunState struct {
	mode              FlowUniverseMode
	cycleStart        time.Time
	batch             []SymbolSnapshot
	poolSymbols       []string
	upd               FlowUniverseUpdate
	activeSymbols     []string
	plans             []symbolFlowPlan
	officialScheduled int
	binanceRows       int
	okxWG             sync.WaitGroup
	okxRows           int
	firstBinanceErr   error
	abortedByCooldown bool
	wsStats           WSBucketFlushStats
}

// refreshFlowDecoupled executes Phase 1 (shadow) or Phase 2 (decoupled) flow
// collection in two lanes:
//   - Lane 1 (fast): updates FlowUniverse, subscribes WS collector, launches
//     parallel OKX Rubik (240s timeout), flushes aggTrade WS buckets, and
//     polls+flushes unsharded 5m klines across 100% of active symbols.
//   - Lane 2: polls K=3 FNV-1a sharded /futures/data/* (unsharded for Top-50
//     pool in shadow mode, with alternating parity shedding of the 2
//     display-only legs) + <=25/cycle warm backfills, awaits OKX completion,
//     then saves FlowUniverse state and emits telemetry.
func (s *Service) refreshFlowDecoupled(ctx context.Context, mode FlowUniverseMode) error {
	state, err := s.prepareAndRunFlowLane1(ctx, mode)
	if state == nil {
		return err
	}
	return s.runFlowLane2AndFinalize(ctx, state)
}

func (s *Service) prepareAndRunFlowLane1(ctx context.Context, mode FlowUniverseMode) (*decoupledFlowRunState, error) {
	cycleStart := s.nowUTC()
	cycleID := s.cycleCounter.Add(1)

	if err := s.fetcher.effectiveGate().CheckLocaldata(cycleStart); err != nil {
		if binancegate.Is418(err) {
			s.fetcher.effectiveGate().LogSkipped418CycleOnce(cycleID, cycleStart)
		}
		wsStats := s.flushDecoupledBuckets(cycleStart)
		s.emitFlowTelemetry(cycleStart, nil, FlowCycleTelemetry{
			Mode:              mode,
			Cycle:             cycleID,
			AbortedByCooldown: true,
			WSFlush:           wsStats,
			CycleDurationMs:   s.nowUTC().Sub(cycleStart).Milliseconds(),
		})
		return nil, err
	}

	s.ensureUniverseLoaded()

	batch, snapErr := s.latestSnapshotBatch()
	if snapErr != nil {
		log.Printf("⚠️ local flow stats: load latest snapshots: %v", snapErr)
	}

	var poolSymbols []string
	inPool := make(map[string]bool)
	if mode == FlowUniverseModeShadow {
		poolEntries, err := s.store.LatestPool()
		if err != nil {
			return nil, err
		}
		for _, e := range poolEntries {
			if !inPool[e.Symbol] {
				inPool[e.Symbol] = true
				poolSymbols = append(poolSymbols, e.Symbol)
			}
		}
		sort.Strings(poolSymbols)
	}

	var upd FlowUniverseUpdate
	if len(batch) > 0 {
		upd = s.universe.Update(batch, cycleStart)
		if s.cfg.AlignSnapshotOI && len(upd.Active) > 0 {
			s.fetcher.SetOICandidateLimit(min(220, max(80, len(upd.Active))))
		}
	}

	// Build active symbol set: FlowUniverse in decoupled mode; (LatestPool ∪ FlowUniverse) in shadow mode.
	activeSet := make(map[string]bool, len(upd.Active)+len(poolSymbols))
	for _, sym := range upd.Active {
		activeSet[sym] = true
	}
	if mode == FlowUniverseModeShadow {
		for _, sym := range poolSymbols {
			activeSet[sym] = true
		}
	}
	if len(activeSet) == 0 {
		return nil, nil
	}

	activeSymbols := make([]string, 0, len(activeSet))
	for sym := range activeSet {
		activeSymbols = append(activeSymbols, sym)
	}
	sort.Strings(activeSymbols)
	s.collector.SetSymbols(activeSymbols)

	// Query last persisted kline flow timestamps for adaptive entry/outage backfill (§6.3).
	var lastKlineBySym map[string]int64
	if tsStore, ok := s.store.(latestKlineTsStore); ok {
		if m, err := tsStore.LatestKlineFlowTimestamps("binance", activeSymbols); err == nil {
			lastKlineBySym = m
		} else {
			log.Printf("⚠️ local flow stats: query latest kline timestamps: %v", err)
		}
	}

	inWarmBatch := make(map[string]bool, len(upd.WarmBackfillBatch))
	for _, sym := range upd.WarmBackfillBatch {
		inWarmBatch[sym] = true
	}

	uCfg := s.universe.Config()
	shardCount := max(1, uCfg.ShardCount)
	shardedBaseLimit := max(15, shardCount*5) // K=3 -> limit=15 (75m = 5x overlap)

	plans := make([]symbolFlowPlan, 0, len(activeSymbols))
	officialScheduled := 0
	for _, sym := range activeSymbols {
		lastTs := int64(0)
		if lastKlineBySym != nil {
			lastTs = lastKlineBySym[sym]
		}
		gapSec := int64(0)
		if lastTs > 0 {
			gapSec = cycleStart.Unix() - lastTs
		}

		// Unsharded 5m kline limit for every active symbol: limit=52 on first
		// entry (no prior kline row), adaptive up to 24h after outages, 13 steady-state.
		klineLimit := s.cfg.KlineFlowLimit
		switch {
		case lastTs <= 0:
			klineLimit = max(klineLimit, warmEntryKlineLimit) // 52 (4h15m, Weight=1)
		case gapSec > outageGapThresholdSec:
			needed := int(gapSec/300) + 3
			klineLimit = max(klineLimit, min(needed, maxOutageBackfillLimit))
		}

		// Official /futures/data/* & OKX Rubik polling schedule.
		var pollOfficial bool
		var officialLimit int
		var isWarmTarget bool

		if mode == FlowUniverseModeShadow && inPool[sym] {
			// Shadow mode invariant: Top-50 AI500Pool keeps unsharded 5m polling.
			pollOfficial = true
			officialLimit = s.cfg.FlowStatsLimit
			if inWarmBatch[sym] {
				officialLimit = max(officialLimit, warmEntryOfficialLimit)
				isWarmTarget = true
			} else if gapSec > outageGapThresholdSec {
				needed := int(gapSec/300) + 3
				officialLimit = max(officialLimit, min(needed, maxOutageBackfillLimit))
			}
		} else if inWarmBatch[sym] {
			pollOfficial = true
			officialLimit = warmEntryOfficialLimit // 75 (6h15m)
			isWarmTarget = true
		} else if ShardForSymbol(sym, shardCount) == upd.ShardIndex {
			pollOfficial = true
			officialLimit = shardedBaseLimit
			if gapSec > outageGapThresholdSec {
				needed := int(gapSec/300) + 3
				officialLimit = max(officialLimit, min(needed, maxOutageBackfillLimit))
			}
		}

		if pollOfficial {
			officialScheduled++
		}
		plans = append(plans, symbolFlowPlan{
			symbol:        sym,
			inPool:        inPool[sym],
			klineLimit:    klineLimit,
			pollOfficial:  pollOfficial,
			officialLimit: officialLimit,
			isWarmTarget:  isWarmTarget,
		})
	}

	state := &decoupledFlowRunState{
		mode:              mode,
		cycleStart:        cycleStart,
		batch:             batch,
		poolSymbols:       poolSymbols,
		upd:               upd,
		activeSymbols:     activeSymbols,
		plans:             plans,
		officialScheduled: officialScheduled,
	}

	// Start parallel OKX Rubik leg at flow-cycle start so its 350ms serial
	// limiter overlaps Lane 1B klines, Lane 2A board OI, and Lane 2B official stats.
	s.startOKXLeg(ctx, state)

	// Lane 1A: Flush already-closed aggTrade WS buckets immediately after boundary.
	state.wsStats = s.flushDecoupledBuckets(s.nowUTC())

	// Lane 1B: Unsharded 5m /fapi/v1/klines order-flow leg for ALL active symbols
	// before any slow per-symbol /futures/data/* or openInterest calls.
	var computedRows []store.FlowStatsSnapshot
	bufferedSyms := 0
	flushComputed := func() {
		if len(computedRows) == 0 {
			bufferedSyms = 0
			return
		}
		if err := s.saveFlowStatsLocked(computedRows, store.FlowStatsComputedColumns); err != nil {
			log.Printf("⚠️ local flow stats: binance computed batch save: %v", err)
			if state.firstBinanceErr == nil {
				state.firstBinanceErr = err
			}
		} else {
			state.binanceRows += len(computedRows)
		}
		computedRows = computedRows[:0]
		bufferedSyms = 0
	}

	for _, plan := range state.plans {
		if ctx.Err() != nil {
			state.firstBinanceErr = ctx.Err()
			break
		}
		if err := s.fetcher.effectiveGate().CheckLocaldata(s.nowUTC()); err != nil {
			state.abortedByCooldown = true
			state.firstBinanceErr = err
			break
		}
		// Pass wall-clock UTC fetch time (not frozen cycleStart) so newly closed
		// [XX:55, HH:00) 5m candles are never discarded across 5m boundaries.
		klines, err := s.fetcher.fetchKlineFlow(ctx, plan.symbol, plan.klineLimit, s.nowUTC(), s.nowUTC)
		if err != nil {
			if binancegate.IsCooldown(err) {
				state.abortedByCooldown = true
				state.firstBinanceErr = err
				break
			}
			log.Printf("⚠️ local flow stats: %s kline flow: %v", plan.symbol, err)
			if state.firstBinanceErr == nil {
				state.firstBinanceErr = err
			}
		} else if len(klines) > 0 {
			anchor := s.resolveContiguousCVDAnchor("binance", plan.symbol, klines[0].Ts)
			cvds := AssignCVD(klines, anchor)
			for i, kp := range klines {
				net := kp.NetFlow
				cvd := cvds[i]
				computedRows = append(computedRows, store.FlowStatsSnapshot{
					Exchange:     "binance",
					Symbol:       plan.symbol,
					Ts:           kp.Ts.Unix(),
					NetFlowQuote: &net,
					CVDQuote:     &cvd,
				})
			}
		}
		bufferedSyms++
		if bufferedSyms >= flowSaveSymbolBatchSize {
			flushComputed()
		}
	}
	flushComputed()
	return state, state.firstBinanceErr
}

func (s *Service) startOKXLeg(ctx context.Context, state *decoupledFlowRunState) {
	if ctx.Err() != nil {
		return
	}
	// Parallel OKX Rubik leg with 240s timeout and 24h "51001" cache (§4.2 #4).
	state.okxWG.Add(1)
	go func() {
		defer state.okxWG.Done()
		okxCtx, cancel := context.WithTimeout(ctx, okxParallelTimeout)
		defer cancel()

		var batchRows []store.FlowStatsSnapshot
		bufferedSyms := 0
		flushOKX := func() {
			if len(batchRows) == 0 {
				bufferedSyms = 0
				return
			}
			if err := s.saveFlowStatsLocked(batchRows, store.FlowStatsOfficialColumns); err != nil {
				log.Printf("⚠️ local flow stats: OKX batch save (%d rows): %v", len(batchRows), err)
			} else {
				state.okxRows += len(batchRows)
			}
			batchRows = batchRows[:0]
			bufferedSyms = 0
		}

		for _, plan := range state.plans {
			if !plan.pollOfficial {
				continue
			}
			if okxCtx.Err() != nil {
				break
			}
			cutoff := state.cycleStart.Add(-time.Duration(plan.officialLimit+2) * 5 * time.Minute)
			points, skippedUnlisted, err := s.okx.FetchFlowStatsWithLimit(okxCtx, plan.symbol, plan.officialLimit, cutoff)
			if err != nil {
				if okxCtx.Err() != nil {
					break
				}
				log.Printf("⚠️ local flow stats: OKX leg %s: %v", plan.symbol, err)
				continue
			}
			if skippedUnlisted || len(points) == 0 {
				continue
			}
			for _, p := range points {
				batchRows = append(batchRows, flowRow("okx", plan.symbol, p))
			}
			bufferedSyms++
			if bufferedSyms >= flowSaveSymbolBatchSize {
				flushOKX()
			}
		}
		flushOKX()
	}()
}

func (s *Service) runFlowLane2AndFinalize(ctx context.Context, state *decoupledFlowRunState) error {
	var warmDoneCount int

	if !state.abortedByCooldown && ctx.Err() == nil {
		// K=3 sharded Binance /futures/data/* official legs.
		var (
			officialFullRows []store.FlowStatsSnapshot
			officialCoreRows []store.FlowStatsSnapshot
			bufferedSyms     int
		)
		flushOfficial := func() {
			if len(officialFullRows) > 0 {
				if err := s.saveFlowStatsLocked(officialFullRows, store.FlowStatsOfficialColumns); err != nil {
					log.Printf("⚠️ local flow stats: binance official batch save: %v", err)
					if state.firstBinanceErr == nil {
						state.firstBinanceErr = err
					}
				} else {
					state.binanceRows += len(officialFullRows)
				}
				officialFullRows = officialFullRows[:0]
			}
			if len(officialCoreRows) > 0 {
				if err := s.saveFlowStatsLocked(officialCoreRows, store.FlowStatsCoreOfficialColumns); err != nil {
					log.Printf("⚠️ local flow stats: binance core official batch save: %v", err)
					if state.firstBinanceErr == nil {
						state.firstBinanceErr = err
					}
				} else {
					state.binanceRows += len(officialCoreRows)
				}
				officialCoreRows = officialCoreRows[:0]
			}
			bufferedSyms = 0
		}

		coldBurst := len(state.upd.Added) > displayLegShedEntrantBurst
		oddShardCycle := state.upd.Cycle%2 == 1

		for _, plan := range state.plans {
			if !plan.pollOfficial {
				continue
			}
			if ctx.Err() != nil {
				state.firstBinanceErr = ctx.Err()
				break
			}
			if err := s.fetcher.effectiveGate().CheckLocaldata(s.nowUTC()); err != nil {
				state.abortedByCooldown = true
				state.firstBinanceErr = err
				break
			}

			skipDisplay := (oddShardCycle && (coldBurst || time.Since(state.cycleStart) > displayLegShedElapsedThreshold)) ||
				(plan.inPool && !plan.isWarmTarget && ShardForSymbol(plan.symbol, 2) != int(state.upd.Cycle%2))
			points, err := s.fetcher.FetchFlowStatsWithOptions(ctx, plan.symbol, plan.officialLimit, skipDisplay)
			if err != nil {
				if binancegate.IsCooldown(err) {
					state.abortedByCooldown = true
					state.firstBinanceErr = err
					break
				}
				log.Printf("⚠️ local flow stats: %s official stats: %v", plan.symbol, err)
				if state.firstBinanceErr == nil {
					state.firstBinanceErr = err
				}
				if plan.isWarmTarget {
					s.universe.RecordWarmBackfillFailure(plan.symbol)
				}
			} else {
				for _, p := range points {
					r := flowRow("binance", plan.symbol, p)
					if skipDisplay {
						officialCoreRows = append(officialCoreRows, r)
					} else {
						officialFullRows = append(officialFullRows, r)
					}
				}
				s.universe.MarkOfficialPolled(plan.symbol, state.cycleStart, plan.isWarmTarget)
				if plan.isWarmTarget {
					warmDoneCount++
				}
			}

			bufferedSyms++
			if bufferedSyms >= flowSaveSymbolBatchSize {
				flushOfficial()
			}
		}
		flushOfficial()
	}
	state.okxWG.Wait()

	// Persist updated FlowUniverse tenure, debounce, and remaining warm-backfill flags.
	if cfgStore, ok := s.store.(SystemConfigStore); ok && len(state.batch) > 0 {
		s.storeWriteMu.Lock()
		err := s.universe.SaveToStore(cfgStore)
		s.storeWriteMu.Unlock()
		if err != nil {
			log.Printf("⚠️ local flow stats: save flow universe state: %v", err)
		}
	}

	// Drain any buckets that closed during Lane 2 as well.
	lateWS := s.flushDecoupledBuckets(s.nowUTC())
	wsStats := state.wsStats
	wsStats.TotalRows += lateWS.TotalRows
	wsStats.CompleteRows += lateWS.CompleteRows
	wsStats.ZeroTradeComplete += lateWS.ZeroTradeComplete
	wsStats.PartialRows += lateWS.PartialRows

	evalSyms := state.upd.Active
	if len(evalSyms) == 0 {
		evalSyms = state.activeSymbols
	}
	s.emitFlowTelemetry(s.nowUTC(), evalSyms, FlowCycleTelemetry{
		Mode:              state.mode,
		Cycle:             state.upd.Cycle + 1,
		ShardIndex:        state.upd.ShardIndex,
		PoolSymbols:       len(state.poolSymbols),
		UniverseSymbols:   len(state.upd.Active),
		ActiveSymbols:     len(state.activeSymbols),
		OfficialPolled:    state.officialScheduled,
		WarmBackfillsDone: warmDoneCount,
		WarmPending:       max(0, state.upd.PendingWarmBackfills-warmDoneCount),
		AbortedByCooldown: state.abortedByCooldown,
		BinanceRows:       state.binanceRows,
		OKXRows:           state.okxRows,
		WSFlush:           wsStats,
		CycleDurationMs:   s.nowUTC().Sub(state.cycleStart).Milliseconds(),
	})

	if state.abortedByCooldown && state.firstBinanceErr != nil {
		return state.firstBinanceErr
	}
	if state.binanceRows == 0 && state.firstBinanceErr != nil {
		return state.firstBinanceErr
	}
	return nil
}

// resolveContiguousCVDAnchor loads the stored CVD anchor strictly before
// firstKlineTs and enforces the 300s contiguity guard (§6.3 #2): if an
// unbridged >5m gap separates anchorTs and firstKlineTs, resets anchor to 0.0
// instead of silently stitching CVD across missing intervals.
func (s *Service) resolveContiguousCVDAnchor(exchange, symbol string, firstKlineTs time.Time) float64 {
	if tsStore, ok := s.store.(cvdAnchorWithTsStore); ok {
		v, anchorTs, hasAnchor, err := tsStore.FlowCVDAnchorWithTs(exchange, symbol, firstKlineTs)
		if err != nil {
			log.Printf("⚠️ local flow stats: %s CVD anchor: %v", symbol, err)
			return 0.0
		}
		if !hasAnchor {
			return 0.0
		}
		if gapSec := firstKlineTs.Unix() - anchorTs; gapSec > 300 {
			log.Printf("⚠️ CVD anchor reset after gap (%ds) for %s", gapSec, symbol)
			return 0.0
		}
		return v
	}
	v, ok, err := s.store.FlowCVDAnchor(exchange, symbol, firstKlineTs)
	if err != nil {
		log.Printf("⚠️ local flow stats: %s CVD anchor: %v", symbol, err)
		return 0.0
	}
	if !ok {
		return 0.0
	}
	return v
}

// flushDecoupledBuckets drains finalized aggTrade WS buckets and implements
// the §6.1 Data-Honesty Truth Table per symbol:
//   - Scenario A (full 5m covered, 0 trades): explicit 0.0 floats, bucket_complete=true, source="aggtrade_ws"
//   - Scenario B1 (partial 5m, >=1 trade): partial floats, bucket_complete=false, source="aggtrade_ws"
//   - Scenario B2 (partial 5m, 0 trades): NULL floats, bucket_complete=false, source="aggtrade_ws_gap"
//   - Scenario C (never subscribed / WS down entire bucket): no row emitted (columns stay NULL)
func (s *Service) flushDecoupledBuckets(now time.Time) WSBucketFlushStats {
	now = now.UTC()
	var stats WSBucketFlushStats
	cov := s.collector.Coverage()

	drained := s.collector.Aggregator().Drain(now)
	seen := make(map[bucketKey]bool, len(drained))
	rows := make([]store.FlowStatsSnapshot, 0, len(drained)+64)

	for _, b := range drained {
		bStart := b.Start.UTC()
		bEnd := bStart.Add(5 * time.Minute)
		seen[bucketKey{symbol: b.Symbol, start: bStart}] = true

		complete := cov.CoversSymbolInOrder(b.Symbol, bStart, bEnd, b.FirstTrade, b.InOrder)
		quoteVol, takerBuy := b.QuoteVolume, b.TakerBuyQuote
		netSmall, netMid, netLarge := b.NetSmall, b.NetMid, b.NetLarge
		rows = append(rows, store.FlowStatsSnapshot{
			Exchange:            "binance",
			Symbol:              b.Symbol,
			Ts:                  bStart.Unix(),
			BucketQuoteVolume:   &quoteVol,
			BucketTakerBuyQuote: &takerBuy,
			BucketNetSmall:      &netSmall,
			BucketNetMid:        &netMid,
			BucketNetLarge:      &netLarge,
			BucketComplete:      &complete,
			BucketSource:        "aggtrade_ws",
		})
		if complete {
			stats.CompleteRows++
		} else {
			stats.PartialRows++
		}
	}

	// Emit Scenario A (true zero) and Scenario B2 (0-trade partial gap) rows for
	// closed 5m buckets since the previous flush (bounded to trailing 30m).
	targetEnd := now.Truncate(5 * time.Minute)
	s.wsFlushMu.Lock()
	scanStart := s.lastWSBucketEnd
	if scanStart.IsZero() || scanStart.Before(targetEnd.Add(-30*time.Minute)) {
		scanStart = targetEnd.Add(-5 * time.Minute)
	}
	if targetEnd.After(s.lastWSBucketEnd) {
		s.lastWSBucketEnd = targetEnd
	}
	s.wsFlushMu.Unlock()

	for bStart := scanStart; !bStart.Add(5 * time.Minute).After(targetEnd); bStart = bStart.Add(5 * time.Minute) {
		bEnd := bStart.Add(5 * time.Minute)
		for _, sym := range cov.TrackedSymbols(bStart, bEnd) {
			if seen[bucketKey{symbol: sym, start: bStart}] {
				continue
			}
			if cov.CoversSymbol(sym, bStart, bEnd) {
				// Scenario A: True Zero Flow across a fully observed 5m bucket.
				z0, z1, z2, z3, z4 := 0.0, 0.0, 0.0, 0.0, 0.0
				complete := true
				rows = append(rows, store.FlowStatsSnapshot{
					Exchange:            "binance",
					Symbol:              sym,
					Ts:                  bStart.Unix(),
					BucketQuoteVolume:   &z0,
					BucketTakerBuyQuote: &z1,
					BucketNetSmall:      &z2,
					BucketNetMid:        &z3,
					BucketNetLarge:      &z4,
					BucketComplete:      &complete,
					BucketSource:        "aggtrade_ws",
				})
				stats.CompleteRows++
				stats.ZeroTradeComplete++
			} else if cov.TouchedSymbol(sym, bStart, bEnd) {
				// Scenario B2: Subscribed for part of the 5m bucket with 0 trades observed.
				complete := false
				rows = append(rows, store.FlowStatsSnapshot{
					Exchange:       "binance",
					Symbol:         sym,
					Ts:             bStart.Unix(),
					BucketComplete: &complete,
					BucketSource:   "aggtrade_ws_gap",
				})
				stats.PartialRows++
			}
		}
	}

	cov.Prune(now.Add(-30 * time.Minute))

	if len(rows) == 0 {
		return stats
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Symbol != rows[j].Symbol {
			return rows[i].Symbol < rows[j].Symbol
		}
		return rows[i].Ts < rows[j].Ts
	})

	for start := 0; start < len(rows); start += 200 {
		end := min(start+200, len(rows))
		if err := s.saveFlowStatsLocked(rows[start:end], store.FlowStatsBucketColumns); err != nil {
			log.Printf("⚠️ local flow stats: decoupled bucket flush save: %v", err)
			return WSBucketFlushStats{}
		}
	}
	stats.TotalRows = len(rows)
	return stats
}
