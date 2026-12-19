package store

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFlowStatsIndexCleanupAndPruneQueryPlan(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "idx-upgrade.db")
	st, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer st.Close()
	gdb := st.GormDB()

	// Simulate a legacy pre-decouple database having the duplicate composite index
	// idx_flow_stats_symbol_time and missing idx_flow_stats_ts.
	if err := gdb.Exec(`DROP INDEX IF EXISTS idx_flow_stats_ts`).Error; err != nil {
		t.Fatalf("drop idx_flow_stats_ts: %v", err)
	}
	if err := gdb.Exec(`CREATE INDEX idx_flow_stats_symbol_time ON flow_stats_snapshots (exchange, symbol, ts)`).Error; err != nil {
		t.Fatalf("create legacy duplicate index: %v", err)
	}

	// Re-run MarketDataStore.initTables() (idempotent startup migration).
	if err := st.MarketData().initTables(); err != nil {
		t.Fatalf("re-run initTables: %v", err)
	}

	var indexNames []string
	if err := gdb.Raw(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'flow_stats_snapshots'`).Scan(&indexNames).Error; err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	hasUnique, hasTs, hasDup := false, false, false
	for _, name := range indexNames {
		switch name {
		case "idx_flow_stats_unique":
			hasUnique = true
		case "idx_flow_stats_ts":
			hasTs = true
		case "idx_flow_stats_symbol_time":
			hasDup = true
		}
	}
	if !hasUnique || !hasTs || hasDup {
		t.Fatalf("unexpected flow_stats_snapshots indexes %v (want unique=true, ts=true, dup=false)", indexNames)
	}

	// Verify EXPLAIN QUERY PLAN for PruneMarketData uses idx_flow_stats_ts instead of full table SCAN.
	type eqpRow struct {
		Detail string
	}
	var plan []eqpRow
	if err := gdb.Raw(`EXPLAIN QUERY PLAN DELETE FROM flow_stats_snapshots WHERE ts < ?`, 1767225600).Scan(&plan).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	foundIdx := false
	for _, p := range plan {
		if strings.Contains(p.Detail, "idx_flow_stats_ts") {
			foundIdx = true
		}
	}
	if !foundIdx {
		t.Fatalf("DELETE WHERE ts < ? did not use idx_flow_stats_ts: %+v", plan)
	}
}

func TestHourlyArchiveRollupPreservesExact4hNetFlowSumsAndBucketCounts(t *testing.T) {
	mds := newMarketDataStore(t)

	// Anchor `now` at Day 60 12:25 UTC. With rawRetention=45d, rawCutoffHour = Day 15 12:00 UTC.
	baseDay0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := baseDay0.Add(60*24*time.Hour + 12*time.Hour + 25*time.Minute)
	rawRetention := 45 * 24 * time.Hour
	archiveRetention := 365 * 24 * time.Hour

	// Seed 30 consecutive UTC hours (spanning >24h so multi-batch windowing is exercised!)
	// on Day 10 00:00 .. Day 11 06:00 (older than 45d -> must be rolled up and deleted from raw),
	// PLUS 2 recent hours on Day 60 10:00..12:00 (within 45d -> must stay in raw untouched),
	// PLUS an ancient archive row at now - 400d (>365d -> must be pruned from archive).
	if err := mds.EnsureHourlyArchiveTables(); err != nil {
		t.Fatalf("EnsureHourlyArchiveTables: %v", err)
	}
	ancientSum := 123.0
	if err := mds.db.Create(&FlowStatsHourlyArchive{
		Exchange:           "binance",
		Symbol:             "BTCUSDT",
		HourTs:             now.Add(-400 * 24 * time.Hour).Truncate(time.Hour).Unix(),
		NetFlowQuoteSum:    &ancientSum,
		NetFlowBucketCount: 12,
	}).Error; err != nil {
		t.Fatalf("seed ancient archive: %v", err)
	}

	oldStart := baseDay0.Add(10 * 24 * time.Hour) // Day 10 00:00 UTC
	var rawRows []FlowStatsSnapshot
	var snapRows []MarketSnapshot
	allCols := append(append(append([]string{}, FlowStatsOfficialColumns...), FlowStatsComputedColumns...), FlowStatsBucketColumns...)

	for h := 0; h < 30; h++ {
		hourTime := oldStart.Add(time.Duration(h) * time.Hour)
		for b := 0; b < 12; b++ {
			ts := hourTime.Add(time.Duration(b) * 5 * time.Minute)
			// Deterministically drop a couple of 5m buckets in certain hours (e.g. h%5==2 && b>=9)
			// to verify partial bucket counts (9/12, 45/48, etc.) are preserved accurately!
			hasNetFlow := !(h%5 == 2 && b >= 9)
			row := FlowStatsSnapshot{
				Exchange: "binance",
				Symbol:   "BTCUSDT",
				Ts:       ts.Unix(),
			}
			if hasNetFlow {
				// Signed positive & negative flows with exact fractional cents.
				nf := float64((h+1)*1000+(b-5)*137) + 0.25
				cvd := float64(h*10000 + b*500)
				row.NetFlowQuote = &nf
				row.CVDQuote = &cvd
			}
			// Populate LS & OI on buckets 0..10 (leaving bucket 11 nil to test latest non-null MAX(ts) selection!).
			if b <= 10 {
				oi := float64(50000 + h*100 + b)
				gls := 1.10 + float64(b)*0.01
				tls := 0.90 + float64(h)*0.01
				row.OpenInterest = &oi
				row.GlobalLSAccount = &gls
				row.TopLSPosition = &tls
			}
			// Populate WS buckets: complete on even b, incomplete on odd b (only complete ones must sum!).
			comp := b%2 == 0
			qvol := 1000.0 + float64(b)*10
			ns := 250.0
			row.BucketComplete = &comp
			row.BucketQuoteVolume = &qvol
			row.BucketNetSmall = &ns
			row.BucketSource = "aggtrade_ws"

			rawRows = append(rawRows, row)
			snapRows = append(snapRows, MarketSnapshot{
				CapturedAt:  ts,
				Symbol:      "BTCUSDT",
				LastPrice:   90000 + float64(h*10+b),
				QuoteVolume: 800_000_000,
			})
		}
	}

	// Pre-compute exact 4-hour raw net_flow_quote sums and bucket counts at every UTC hour [T-4h, T)
	// BEFORE running RollupAndPruneMarketData.
	type expect4h struct {
		sum     float64
		buckets int
	}
	want4h := map[int64]expect4h{}
	for h := 4; h <= 30; h++ {
		evalT := oldStart.Add(time.Duration(h) * time.Hour)
		winStart := evalT.Add(-4 * time.Hour).Unix()
		winEnd := evalT.Unix()
		var s float64
		var cnt int
		for i := range rawRows {
			if rawRows[i].Ts >= winStart && rawRows[i].Ts < winEnd && rawRows[i].NetFlowQuote != nil {
				s += *rawRows[i].NetFlowQuote
				cnt++
			}
		}
		want4h[evalT.Unix()] = expect4h{sum: s, buckets: cnt}
	}

	// Also add recent raw rows within the 45d window (must NOT be pruned).
	recentTs := now.Add(-time.Hour).Truncate(5 * time.Minute)
	recentNF := 777.5
	rawRows = append(rawRows, FlowStatsSnapshot{
		Exchange:     "binance",
		Symbol:       "BTCUSDT",
		Ts:           recentTs.Unix(),
		NetFlowQuote: &recentNF,
	})
	snapRows = append(snapRows, MarketSnapshot{
		CapturedAt:  recentTs,
		Symbol:      "BTCUSDT",
		LastPrice:   105000,
		QuoteVolume: 900_000_000,
	})

	if err := mds.SaveFlowStats(rawRows, allCols); err != nil {
		t.Fatalf("SaveFlowStats: %v", err)
	}
	if err := mds.SaveSnapshots(snapRows); err != nil {
		t.Fatalf("SaveSnapshots: %v", err)
	}

	stats, err := mds.RollupAndPruneMarketData(now, rawRetention, archiveRetention)
	if err != nil {
		t.Fatalf("RollupAndPruneMarketData: %v", err)
	}
	if stats.FlowHourlyUpserted != 30 || stats.FlowRawDeleted != 30*12 {
		t.Fatalf("flow rollup stats = %+v, want 30 hourly rows upserted and 360 raw deleted", stats)
	}
	if stats.MarketHourlyUpserted != 30 || stats.MarketRawDeleted != 30*12 {
		t.Fatalf("market rollup stats = %+v, want 30 hourly rows upserted and 360 raw deleted", stats)
	}
	if stats.ArchivePruned != 1 {
		t.Fatalf("ArchivePruned = %d, want 1 (>365d row deleted)", stats.ArchivePruned)
	}

	// Recent raw row inside 45d retention must remain intact.
	survivingRaw, err := mds.FlowStatsSince("binance", "BTCUSDT", time.Unix(0, 0))
	if err != nil || len(survivingRaw) != 1 || survivingRaw[0].Ts != recentTs.Unix() {
		t.Fatalf("surviving raw rows = %+v, want only recent row at %d", survivingRaw, recentTs.Unix())
	}

	// Every 4-hour UTC window [T-4h, T) in the archive must match the pre-prune raw 5m sum & bucket count!
	for h := 4; h <= 30; h++ {
		evalT := oldStart.Add(time.Duration(h) * time.Hour)
		gotSum, gotCnt, archRows, err := mds.ArchivedNetFlowWindow("binance", "BTCUSDT", evalT.Add(-4*time.Hour), evalT)
		if err != nil {
			t.Fatalf("ArchivedNetFlowWindow at h=%d: %v", h, err)
		}
		if len(archRows) != 4 {
			t.Fatalf("h=%d archive hours = %d, want 4", h, len(archRows))
		}
		exp := want4h[evalT.Unix()]
		if gotCnt != exp.buckets {
			t.Fatalf("h=%d 4h bucket count = %d, want %d", h, gotCnt, exp.buckets)
		}
		if math.Abs(gotSum-exp.sum) > 1e-9 {
			t.Fatalf("h=%d 4h net_flow sum = %.6f, want %.6f", h, gotSum, exp.sum)
		}
	}

	// Verify end-of-hour non-null positioning state (bucket 10, since bucket 11 had nil OI/LS)
	// and complete WS bucket filtering (6 even buckets out of 12).
	_, _, firstHourRows, err := mds.ArchivedNetFlowWindow("binance", "BTCUSDT", oldStart, oldStart.Add(time.Hour))
	if err != nil || len(firstHourRows) != 1 {
		t.Fatalf("first hour query: %v rows=%d", err, len(firstHourRows))
	}
	h0 := firstHourRows[0]
	if h0.OpenInterest == nil || *h0.OpenInterest != 50010 {
		t.Fatalf("end-of-hour OpenInterest = %v, want 50010 (bucket 10 non-null)", h0.OpenInterest)
	}
	if h0.LastLSTs != oldStart.Add(10*5*time.Minute).Unix() {
		t.Fatalf("LastLSTs = %d, want bucket 10 ts %d", h0.LastLSTs, oldStart.Add(50*time.Minute).Unix())
	}
	if h0.CompleteBucketCount != 6 || h0.BucketNetSmallSum == nil || *h0.BucketNetSmallSum != 6*250.0 {
		t.Fatalf("WS complete bucket rollup = count:%d sum:%v, want 6 and 1500.0", h0.CompleteBucketCount, h0.BucketNetSmallSum)
	}
}

func TestRetentionHonorsEvidenceRetentionFreezeEnv(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "retention-freeze.db")
	st, err := New(dbPath)
	if err != nil {
		t.Fatalf("New store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	oldScoreTime := now.Add(-46 * 24 * time.Hour)
	recentScoreTime := now.Add(-10 * 24 * time.Hour)
	oldEqTime := now.AddDate(0, 0, -91)
	recentEqTime := now.AddDate(0, 0, -10)
	oldMarketTime := now.Add(-46 * 24 * time.Hour).Truncate(time.Hour)

	// 1. Seed signal_scores: 2 expired/done (>45d), 1 tracking (>45d must survive), 1 done (<45d must survive).
	for _, row := range []*SignalScore{
		{DecisionRecordID: 1, TraderID: "t1", Symbol: "BTCUSDT", DecisionTime: oldScoreTime, Kind: SignalScoreKindHorizon, HorizonHours: 24, Status: SignalScoreDone, Outcome: SignalOutcomeDone},
		{DecisionRecordID: 2, TraderID: "t1", Symbol: "ETHUSDT", DecisionTime: oldScoreTime, Kind: SignalScoreKindPlan, HorizonHours: 24, Status: SignalScoreExpired, Outcome: SignalOutcomeNoData},
		{DecisionRecordID: 3, TraderID: "t1", Symbol: "SOLUSDT", DecisionTime: oldScoreTime, Kind: SignalScoreKindHorizon, HorizonHours: 24, Status: SignalScoreTracking},
		{DecisionRecordID: 4, TraderID: "t1", Symbol: "DOGEUSDT", DecisionTime: recentScoreTime, Kind: SignalScoreKindHorizon, HorizonHours: 24, Status: SignalScoreDone, Outcome: SignalOutcomeDone},
	} {
		if _, err := st.SignalScore().Seed(row); err != nil {
			t.Fatalf("seed signal_score %d: %v", row.DecisionRecordID, err)
		}
	}

	// 2. Seed trader_equity_snapshots: 1 >90d, 1 <90d.
	if err := st.GormDB().Create(&EquitySnapshot{TraderID: "t1", Timestamp: oldEqTime, TotalEquity: 1000}).Error; err != nil {
		t.Fatalf("seed old equity: %v", err)
	}
	if err := st.GormDB().Create(&EquitySnapshot{TraderID: "t1", Timestamp: recentEqTime, TotalEquity: 1100}).Error; err != nil {
		t.Fatalf("seed recent equity: %v", err)
	}

	// 3. Seed old market_snapshots, flow_stats_snapshots, ai500_pool_entries (>45d).
	nf := 123.4
	if err := st.MarketData().SaveSnapshots([]MarketSnapshot{{CapturedAt: oldMarketTime, Symbol: "BTCUSDT", LastPrice: 90000}}); err != nil {
		t.Fatalf("seed old market snapshot: %v", err)
	}
	if err := st.MarketData().SaveFlowStats([]FlowStatsSnapshot{{Exchange: "binance", Symbol: "BTCUSDT", Ts: oldMarketTime.Unix(), NetFlowQuote: &nf}}, FlowStatsOfficialColumns); err != nil {
		t.Fatalf("seed old flow stats: %v", err)
	}
	if err := st.MarketData().SavePool([]AI500PoolEntry{{ComputedAt: oldMarketTime, Rank: 1, Symbol: "BTCUSDT", Score: 10}}); err != nil {
		t.Fatalf("seed old pool: %v", err)
	}

	// 4. Seed ancient (>365d) bucket_shadow_signals and bucket_hourly_telemetry: NEVER pruned even when unfrozen!
	ancientTime := now.Add(-400 * 24 * time.Hour).Truncate(time.Hour)
	ancientHour := ancientTime.Unix()
	if err := st.GormDB().Create(&BucketShadowSignal{
		BucketID: "p47_h1", EvalHourUnix: ancientHour, TriggerTime: ancientTime, SnapshotAt: ancientTime, Symbol: "BTCUSDT", Direction: "long", Status: "graded",
	}).Error; err != nil {
		t.Fatalf("seed bucket_shadow_signals: %v", err)
	}
	if err := st.GormDB().Create(&BucketHourlyTelemetryRow{
		BucketID: "p47_h1", EvalHourUnix: ancientHour, EligibleN: 1, DataReadyN: 1, ConservationOK: true,
	}).Error; err != nil {
		t.Fatalf("seed bucket_hourly_telemetry: %v", err)
	}

	countTable := func(table string) int64 {
		var n int64
		if err := st.GormDB().Table(table).Count(&n).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}

	// Phase A: EVIDENCE_RETENTION_FREEZE=true and =1 must block ALL deletions.
	for _, freezeVal := range []string{"true", "1"} {
		t.Setenv("EVIDENCE_RETENTION_FREEZE", freezeVal)
		stats, err := st.RunTieredRetention(now)
		if err != nil {
			t.Fatalf("RunTieredRetention(freeze=%s): %v", freezeVal, err)
		}
		if !stats.Frozen || stats.SignalScoresDeleted != 0 || stats.EquitySnapshotsDeleted != 0 {
			t.Fatalf("freeze=%s unexpected retention stats: %+v", freezeVal, stats)
		}
		if n, err := st.Equity().CleanOldSnapshots(90); err != nil || n != 0 {
			t.Fatalf("freeze=%s CleanOldSnapshots = %d, %v", freezeVal, n, err)
		}
		if n, err := st.Equity().CleanOldRecords("t1", 90); err != nil || n != 0 {
			t.Fatalf("freeze=%s CleanOldRecords = %d, %v", freezeVal, n, err)
		}
		if n, err := st.SignalScore().PruneOldScores(now.Add(-DefaultSignalScoreRetention)); err != nil || n != 0 {
			t.Fatalf("freeze=%s PruneOldScores = %d, %v", freezeVal, n, err)
		}
		if rstats, err := st.MarketData().RollupAndPruneMarketData(now, 45*24*time.Hour, 365*24*time.Hour); err != nil || rstats != (RollupStats{}) {
			t.Fatalf("freeze=%s RollupAndPruneMarketData = %+v, %v", freezeVal, rstats, err)
		}
		if err := st.MarketData().PruneMarketData(now.Add(-45 * 24 * time.Hour)); err != nil {
			t.Fatalf("freeze=%s PruneMarketData: %v", freezeVal, err)
		}
		if countTable("signal_scores") != 4 || countTable("trader_equity_snapshots") != 2 ||
			countTable("market_snapshots") != 1 || countTable("flow_stats_snapshots") != 1 || countTable("ai500_pool_entries") != 1 ||
			countTable("bucket_shadow_signals") != 1 || countTable("bucket_hourly_telemetry") != 1 {
			t.Fatalf("freeze=%s deleted rows unexpectedly", freezeVal)
		}
	}

	// Phase B: With EVIDENCE_RETENTION_FREEZE unset, tiered retention prunes >45d finalized/expired signal_scores,
	// >90d equity snapshots, and >45d market/flow/pool rows, while preserving active tracking rows, recent rows,
	// and 100% of bucket_shadow_signals and bucket_hourly_telemetry.
	t.Setenv("EVIDENCE_RETENTION_FREEZE", "")
	stats, err := st.RunTieredRetention(now)
	if err != nil {
		t.Fatalf("RunTieredRetention(unfrozen): %v", err)
	}
	if stats.Frozen || stats.SignalScoresDeleted != 2 || stats.EquitySnapshotsDeleted != 1 {
		t.Fatalf("unfrozen retention stats = %+v, want Frozen=false SignalScoresDeleted=2 EquitySnapshotsDeleted=1", stats)
	}
	if countTable("signal_scores") != 2 {
		t.Fatalf("signal_scores remaining = %d, want 2 (tracking + recent done)", countTable("signal_scores"))
	}
	if countTable("trader_equity_snapshots") != 1 {
		t.Fatalf("trader_equity_snapshots remaining = %d, want 1 (recent)", countTable("trader_equity_snapshots"))
	}

	rstats, err := st.MarketData().RollupAndPruneMarketData(now, 45*24*time.Hour, 365*24*time.Hour)
	if err != nil {
		t.Fatalf("RollupAndPruneMarketData(unfrozen): %v", err)
	}
	if rstats.MarketRawDeleted != 1 || rstats.FlowRawDeleted != 1 || rstats.PoolRawDeleted != 1 {
		t.Fatalf("unfrozen rollup stats = %+v, want 1/1/1 deleted", rstats)
	}
	if countTable("bucket_shadow_signals") != 1 || countTable("bucket_hourly_telemetry") != 1 {
		t.Fatalf("bucket evidence tables must NEVER be pruned: shadow=%d telemetry=%d",
			countTable("bucket_shadow_signals"), countTable("bucket_hourly_telemetry"))
	}
}
