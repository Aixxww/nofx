package localdata

import (
	"context"
	"log"
	"nofx/market/binancegate"
	"nofx/store"
	"sort"
	"time"
)

// flowRow builds a store row for one merged flow point.
func flowRow(exchange, symbol string, p FlowStatPoint) store.FlowStatsSnapshot {
	return store.FlowStatsSnapshot{
		Exchange:          exchange,
		Symbol:            symbol,
		Ts:                p.Ts.Unix(),
		OpenInterest:      p.OpenInterest,
		OpenInterestValue: p.OIValue,
		GlobalLSAccount:   p.GlobalLS,
		TopLSAccount:      p.TopLSAccount,
		TopLSPosition:     p.TopLSPos,
		TakerLSRatio:      p.TakerRatio,
		TakerBuyVol:       p.TakerBuyVol,
		TakerSellVol:      p.TakerSellVol,
	}
}

// RefreshFlowOnce performs one flow-statistics cycle for the current
// AI500 pool (the localdata service's P11 leg):
//
//  1. Binance official five-pack per pool symbol (serial, ≤5 req/s),
//     merged with the kline-derived taker net flow + continued CVD.
//  2. OKX Rubik equivalents per pool symbol — an independent failure
//     domain: its errors are logged and never fail the cycle.
//  3. Flush of finalized aggTrade size buckets from the WebSocket
//     collector, each stamped with its stream-coverage completeness.
//
// With an empty pool (cold start) only the bucket flush is skipped along
// with the REST legs. A Binance leg that produces nothing for every
// symbol surfaces an error; partial per-symbol failures only log.
func (s *Service) RefreshFlowOnce(ctx context.Context) error {
	mode := ParseFlowUniverseMode(string(s.cfg.UniverseMode))
	if mode == FlowUniverseModeShadow || mode == FlowUniverseModeDecoupled {
		return s.refreshFlowDecoupled(ctx, mode)
	}

	pool, err := s.store.LatestPool()
	if err != nil {
		return err
	}
	if len(pool) == 0 {
		return nil
	}

	cycleStart := time.Now().UTC()
	cycleID := s.cycleCounter.Add(1)
	if err := s.fetcher.effectiveGate().CheckLocaldata(cycleStart); err != nil {
		if binancegate.Is418(err) {
			s.fetcher.effectiveGate().LogSkipped418CycleOnce(cycleID, cycleStart)
		}
		_, wsStats := s.flushBucketsWithStats(cycleStart)
		s.emitFlowTelemetry(cycleStart, nil, FlowCycleTelemetry{
			Mode:              FlowUniverseModePool,
			Cycle:             cycleID,
			PoolSymbols:       len(pool),
			AbortedByCooldown: true,
			WSFlush:           wsStats,
			CycleDurationMs:   time.Since(cycleStart).Milliseconds(),
		})
		return err
	}

	symbols := make([]string, 0, len(pool))
	for _, e := range pool {
		symbols = append(symbols, e.Symbol)
	}
	sort.Strings(symbols)
	s.collector.SetSymbols(symbols)

	now := time.Now().UTC()
	binanceRows := 0
	var firstErr error
	abortedByCooldown := false
	for _, symbol := range symbols {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rows, err := s.fetchBinanceFlow(ctx, symbol, now)
		if err != nil {
			if binancegate.IsCooldown(err) {
				abortedByCooldown = true
				firstErr = err
				break
			}
			log.Printf("⚠️ local flow stats: %s: %v", symbol, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		binanceRows += len(rows)
	}

	// OKX leg: independent failure domain (log + continue by design).
	okxRows := 0
	for _, symbol := range symbols {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		points, err := s.okx.FetchFlowStats(ctx, symbol)
		if err != nil {
			log.Printf("⚠️ local flow stats: OKX leg %s: %v", symbol, err)
			continue
		}
		rows := make([]store.FlowStatsSnapshot, 0, len(points))
		for _, p := range points {
			rows = append(rows, flowRow("okx", symbol, p))
		}
		if err := s.store.SaveFlowStats(rows, store.FlowStatsOfficialColumns); err != nil {
			log.Printf("⚠️ local flow stats: OKX leg %s save: %v", symbol, err)
			continue
		}
		okxRows += len(rows)
	}

	buckets, wsStats := s.flushBucketsWithStats(now)
	log.Printf("✓ local flow stats: binance %d rows, okx %d rows, %d aggTrade buckets (%d symbols)",
		binanceRows, okxRows, buckets, len(symbols))
	s.emitFlowTelemetry(time.Now().UTC(), symbols, FlowCycleTelemetry{
		Mode:              FlowUniverseModePool,
		Cycle:             cycleID,
		ShardIndex:        0,
		PoolSymbols:       len(symbols),
		UniverseSymbols:   len(symbols),
		ActiveSymbols:     len(symbols),
		OfficialPolled:    len(symbols),
		AbortedByCooldown: abortedByCooldown,
		BinanceRows:       binanceRows,
		OKXRows:           okxRows,
		WSFlush:           wsStats,
		CycleDurationMs:   time.Since(cycleStart).Milliseconds(),
	})
	if abortedByCooldown && firstErr != nil {
		return firstErr
	}
	if binanceRows == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// fetchBinanceFlow fetches one symbol's five-pack + kline flow, merges
// them into store rows (official columns + computed columns in one
// upsert), and continues the CVD series from the stored anchor.
func (s *Service) fetchBinanceFlow(ctx context.Context, symbol string, now time.Time) ([]store.FlowStatsSnapshot, error) {
	points, err := s.fetcher.FetchFlowStats(ctx, symbol, s.cfg.FlowStatsLimit)
	if err != nil {
		return nil, err
	}
	klines, err := s.fetcher.FetchKlineFlow(ctx, symbol, s.cfg.KlineFlowLimit, now)
	if err != nil {
		if binancegate.IsCooldown(err) {
			return nil, err
		}
		// The five-pack alone is still worth persisting.
		log.Printf("⚠️ local flow stats: %s kline flow: %v", symbol, err)
		klines = nil
	}

	byTs := make(map[int64]*store.FlowStatsSnapshot)
	for _, p := range points {
		row := flowRow("binance", symbol, p)
		byTs[row.Ts] = &row
	}
	if len(klines) > 0 {
		anchor := 0.0
		if v, ok, err := s.store.FlowCVDAnchor("binance", symbol, klines[0].Ts); err == nil && ok {
			anchor = v
		} else if err != nil {
			log.Printf("⚠️ local flow stats: %s CVD anchor: %v", symbol, err)
		}
		cvds := AssignCVD(klines, anchor)
		for i, kp := range klines {
			key := kp.Ts.Unix()
			row, ok := byTs[key]
			if !ok {
				row = &store.FlowStatsSnapshot{Exchange: "binance", Symbol: symbol, Ts: key}
				byTs[key] = row
			}
			net := kp.NetFlow
			row.NetFlowQuote = &net
			cvd := cvds[i]
			row.CVDQuote = &cvd
		}
	}

	rows := make([]store.FlowStatsSnapshot, 0, len(byTs))
	for _, r := range byTs {
		rows = append(rows, *r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Ts < rows[j].Ts })
	cols := append(append([]string{}, store.FlowStatsOfficialColumns...), store.FlowStatsComputedColumns...)
	if err := s.store.SaveFlowStats(rows, cols); err != nil {
		return nil, err
	}
	return rows, nil
}

// flushBuckets drains finalized aggTrade buckets from the collector and
// upserts them (bucket columns only) with their coverage completeness.
// Buckets still open, or drained before the collector ever connected,
// carry partial data honestly via BucketComplete=false.
func (s *Service) flushBuckets(now time.Time) int {
	n, _ := s.flushBucketsWithStats(now)
	return n
}

func (s *Service) flushBucketsWithStats(now time.Time) (int, WSBucketFlushStats) {
	var stats WSBucketFlushStats
	results := s.collector.Aggregator().Drain(now)
	if len(results) == 0 {
		return 0, stats
	}
	rows := make([]store.FlowStatsSnapshot, 0, len(results))
	for _, b := range results {
		complete := s.collector.Coverage().Covers(b.Start, b.Start.Add(5*time.Minute))
		quoteVol, takerBuy := b.QuoteVolume, b.TakerBuyQuote
		netSmall, netMid, netLarge := b.NetSmall, b.NetMid, b.NetLarge
		rows = append(rows, store.FlowStatsSnapshot{
			Exchange:            "binance",
			Symbol:              b.Symbol,
			Ts:                  b.Start.Unix(),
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
	if err := s.store.SaveFlowStats(rows, store.FlowStatsBucketColumns); err != nil {
		log.Printf("⚠️ local flow stats: bucket flush save: %v", err)
		return 0, WSBucketFlushStats{}
	}
	stats.TotalRows = len(rows)
	return len(rows), stats
}
