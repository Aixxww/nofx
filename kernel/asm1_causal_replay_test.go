package kernel

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// ============================================================================
// Mandatory Pre-Deployment Causal Replay Gate (`PreFreezeCausalReplayGate`)
// Reference: AMP-V3-REDIAGNOSIS-1227.md §7.2 (Gates T1–T6)
//
// Programmatic Outcome Blindness Invariant (`t <= evalHour` Lock):
//   - Opens SQLite fixtures strictly read-only (`?mode=ro&_query_only=true`).
//   - Evaluates strictly at `evalTime = evalHour` (`CapturedAt <= evalHour`,
//     `OpenTime + Period <= evalHour`, `Ts + 300 <= evalHourUnix`).
//   - NEVER imports or calls `GradeShadowSignal1m`, NEVER loads `1m` klines,
//     and NEVER touches `t > evalHour` prices, forward returns, MFE/MAE, or PnL.
// ============================================================================

type replayKlineRecord struct {
	Symbol   string      `json:"symbol"`
	Interval string      `json:"interval"`
	Bars     [][]float64 `json:"bars"`
}

type replayKlineArchive struct {
	raw1h map[string][]market.Kline
	bar15 map[string][]market.KlineBar
	bar4h map[string][]market.KlineBar
}

func loadReplayKlineArchive(gzPath string) (*replayKlineArchive, error) {
	f, err := os.Open(gzPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	arch := &replayKlineArchive{
		raw1h: make(map[string][]market.Kline),
		bar15: make(map[string][]market.KlineBar),
		bar4h: make(map[string][]market.KlineBar),
	}

	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		var rec replayKlineRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			return nil, err
		}
		sym := market.Normalize(strings.TrimSpace(rec.Symbol))
		switch rec.Interval {
		case "1h":
			kl := make([]market.Kline, 0, len(rec.Bars))
			for _, b := range rec.Bars {
				if len(b) < 11 {
					continue
				}
				kl = append(kl, market.Kline{
					OpenTime:            int64(b[0]),
					Open:                b[1],
					High:                b[2],
					Low:                 b[3],
					Close:               b[4],
					Volume:              b[5],
					CloseTime:           int64(b[6]),
					QuoteVolume:         b[7],
					Trades:              int(b[8]),
					TakerBuyBaseVolume:  b[9],
					TakerBuyQuoteVolume: b[10],
				})
			}
			sort.Slice(kl, func(i, j int) bool { return kl[i].OpenTime < kl[j].OpenTime })
			arch.raw1h[sym] = kl
		case "15m":
			bars := make([]market.KlineBar, 0, len(rec.Bars))
			for _, b := range rec.Bars {
				if len(b) < 6 {
					continue
				}
				bars = append(bars, market.KlineBar{
					Time:   int64(b[0]),
					Open:   b[1],
					High:   b[2],
					Low:    b[3],
					Close:  b[4],
					Volume: b[5],
				})
			}
			sort.Slice(bars, func(i, j int) bool { return bars[i].Time < bars[j].Time })
			arch.bar15[sym] = bars
		case "4h":
			bars := make([]market.KlineBar, 0, len(rec.Bars))
			for _, b := range rec.Bars {
				if len(b) < 6 {
					continue
				}
				bars = append(bars, market.KlineBar{
					Time:   int64(b[0]),
					Open:   b[1],
					High:   b[2],
					Low:    b[3],
					Close:  b[4],
					Volume: b[5],
				})
			}
			sort.Slice(bars, func(i, j int) bool { return bars[i].Time < bars[j].Time })
			arch.bar4h[sym] = bars
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return arch, nil
}

func sliceClosedRaw1hAt(src []market.Kline, evalHourMs int64, maxBars int) ([]market.Kline, []market.KlineBar) {
	const hourMs int64 = 3600 * 1000
	// Binary search first bar with OpenTime + hourMs > evalHourMs
	cut := sort.Search(len(src), func(i int) bool {
		return src[i].OpenTime+hourMs > evalHourMs
	})
	if cut == 0 {
		return nil, nil
	}
	start := 0
	if maxBars > 0 && cut > maxBars {
		start = cut - maxBars
	}
	raw := make([]market.Kline, cut-start)
	copy(raw, src[start:cut])
	bars := make([]market.KlineBar, len(raw))
	for i, k := range raw {
		bars[i] = market.KlineBar{
			Time:   k.OpenTime,
			Open:   k.Open,
			High:   k.High,
			Low:    k.Low,
			Close:  k.Close,
			Volume: k.Volume,
		}
	}
	return raw, bars
}

func sliceClosedBarsAt(src []market.KlineBar, periodMs, evalHourMs int64, maxBars int) []market.KlineBar {
	cut := sort.Search(len(src), func(i int) bool {
		return src[i].Time+periodMs > evalHourMs
	})
	if cut == 0 {
		return nil
	}
	start := 0
	if maxBars > 0 && cut > maxBars {
		start = cut - maxBars
	}
	out := make([]market.KlineBar, cut-start)
	copy(out, src[start:cut])
	return out
}

type replayEmittedSignal struct {
	Window          string  `json:"window"`
	EvalHourUTC     string  `json:"eval_hour_utc"`
	EvalHourUnix    int64   `json:"eval_hour_unix"`
	Symbol          string  `json:"symbol"`
	Direction       string  `json:"direction"`
	Stage           string  `json:"stage"`
	EntryMode       string  `json:"entry_mode"`
	BTCRegime       string  `json:"btc_regime"`
	EntryRefPrice   float64 `json:"entry_ref_price"`
	StopPct         float64 `json:"stop_pct"`
	RoomR           float64 `json:"room_r"`
	Amp24hBarPct    float64 `json:"amp_24h_bar_pct"`
	Amp24hTickerPct float64 `json:"amp_24h_ticker_pct"`
	Chg24hPct       float64 `json:"chg_24h_pct"`
	Chg4hPct        float64 `json:"chg_4h_pct"`
	ExpScore        float64 `json:"exp_score"`
	InTarget30To50  bool    `json:"in_target_30_50"`
	RouterSelected  bool    `json:"router_selected"`
	RouterDisp      string  `json:"router_disposition"`
}

type replayWindowSummary struct {
	WindowName               string                `json:"window_name"`
	BucketID                 string                `json:"bucket_id"`
	RuleHash                 string                `json:"rule_hash"`
	StartHourUTC             string                `json:"start_hour_utc"`
	EndHourUTC               string                `json:"end_hour_utc"`
	HoursEvaluated           int                   `json:"hours_evaluated"`
	ConservationOKHours      int                   `json:"conservation_ok_hours"`
	BreadthStormHours        int                   `json:"breadth_storm_hours"`
	UniverseTotal            int                   `json:"universe_total"`
	EligibleN                int                   `json:"eligible_n"`
	DataReadyN               int                   `json:"data_ready_n"`
	DataReadyPct             float64               `json:"data_ready_pct"`
	TargetCohortEligibleN    int                   `json:"target_cohort_eligible_n"`
	TargetCohortReadyN       int                   `json:"target_cohort_ready_n"`
	ReasonCounts             map[string]int        `json:"reason_counts"`
	Pass2ExhaustionCount     int                   `json:"pass2_exhaustion_count"`
	FullStageMatches         int                   `json:"full_stage_matches"`
	Pass1Trig1hSurvivors     int                   `json:"pass1_trig1h_survivors"`
	Pass2EntrantsReady       int                   `json:"pass2_entrants_ready"`
	Pass2Trig15mSurvivors    int                   `json:"pass2_trig15m_survivors"`
	EmittedTotal             int                   `json:"emitted_total"`
	EmittedLong              int                   `json:"emitted_long"`
	EmittedShort             int                   `json:"emitted_short"`
	RawRatePerDay            float64               `json:"raw_rate_per_day"`
	ReadinessScaledRateDay   float64               `json:"readiness_scaled_rate_per_day"`
	CondPassTrig1hPct        float64               `json:"cond_pass_trig1h_pct"`
	CondPassTrig15mPct       float64               `json:"cond_pass_trig15m_pct"`
	CondPassStopRoomRPct     float64               `json:"cond_pass_stop_room_r_pct"`
	NetStageToSignalPct      float64               `json:"net_stage_to_signal_pct"`
	Mover30To50OfficialHours int                   `json:"mover_30_50_official_coin_hours"`
	Mover30To50OfficialSyms  int                   `json:"mover_30_50_official_distinct_syms"`
	Mover30To50Bar1hHours    int                   `json:"mover_30_50_bar1h_coin_hours"`
	Mover30To50Bar1hSyms     int                   `json:"mover_30_50_bar1h_distinct_syms"`
	Mover30To50Signals       int                   `json:"mover_30_50_emitted_signals"`
	Mover30To50SignalSyms    int                   `json:"mover_30_50_captured_distinct_syms"`
	RouterSelectedCount      int                   `json:"router_selected_count"`
	RouterCapDroppedCount    int                   `json:"router_cap_dropped_count"`
	RouterCapDropPct         float64               `json:"router_cap_drop_pct"`
	Signals                  []replayEmittedSignal `json:"signals"`
}

func openReadOnlyProvider(dbPath string) (*localdata.Provider, func(), error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_query_only=true", dbPath)
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		return nil, nil, err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, nil, err
	}
	md := store.NewMarketDataStore(gdb)
	return localdata.NewProvider(md), func() { _ = sqlDB.Close() }, nil
}

func runCausalReplayWindow(
	t *testing.T,
	windowName string,
	ev BucketEvaluator,
	prov *localdata.Provider,
	arch *replayKlineArchive,
	startHour, endHourInclusive time.Time,
) replayWindowSummary {
	t.Helper()
	const (
		hourMs       int64 = 3600 * 1000
		fourHourMs   int64 = 4 * hourMs
		fifteenMinMs int64 = 15 * 60 * 1000
	)

	sum := replayWindowSummary{
		WindowName:   windowName,
		BucketID:     ev.BucketID(),
		RuleHash:     ev.RuleHash(),
		StartHourUTC: startHour.UTC().Format(time.RFC3339),
		EndHourUTC:   endHourInclusive.UTC().Format(time.RFC3339),
		ReasonCounts: make(map[string]int),
	}

	cooldowns := make(map[string]time.Time)
	var dayOpens []RouteHourlyOpen
	moverOfficialSyms := make(map[string]bool)
	moverBar1hSyms := make(map[string]bool)
	moverCapturedSyms := make(map[string]bool)

	for evalHour := startHour.UTC().Truncate(time.Hour); !evalHour.After(endHourInclusive.UTC().Truncate(time.Hour)); evalHour = evalHour.Add(time.Hour) {
		evalHourMs := evalHour.UnixMilli()
		sum.HoursEvaluated++

		// Strictly return-blind load at evalTime = evalHour (`CapturedAt <= evalHour`, `Ts + 300 <= evalHourUnix`)
		uData, err := prov.LoadRouteUniverseData(evalHour, P47H1MinQuoteVolumeUSD, RouteMaxSnapshotStaleness, localdata.RouteLookbackWindow)
		if err != nil {
			t.Fatalf("[%s] LoadRouteUniverseData(%s): %v", windowName, evalHour.Format(time.RFC3339), err)
		}
		symInputs := BuildRouteSymbolInputs(uData)
		symIdx := make(map[string]int, len(symInputs))
		for i := range symInputs {
			sym := market.Normalize(symInputs[i].Symbol)
			symIdx[sym] = i
			// Populate closed 1h klines for BTCUSDT and all >= $10M symbols (mirroring populate1hBarsFromRollingCache)
			if sym == "BTCUSDT" || symInputs[i].QuoteVolume24h >= P47H1MinQuoteVolumeUSD {
				if rawSrc, ok := arch.raw1h[sym]; ok {
					raw1h, bars1h := sliceClosedRaw1hAt(rawSrc, evalHourMs, DefaultShadow1hKlineLimit)
					symInputs[i].Klines1h = raw1h
					symInputs[i].Bars1h = bars1h
				}
			}
			if sym == "BTCUSDT" {
				if b4Src, ok := arch.bar4h["BTCUSDT"]; ok {
					symInputs[i].Bars4h = sliceClosedBarsAt(b4Src, fourHourMs, evalHourMs, DefaultShadow4hKlineLimit)
				}
			}
		}

		// Track confirmed [30%, 50%] daily movers among data-ready eligible symbols at evalHour
		in30To50ThisHour := make(map[string]bool)
		ampBarThisHour := make(map[string]float64)
		ampTickerThisHour := make(map[string]float64)
		for i := range symInputs {
			sIn := &symInputs[i]
			sym := market.Normalize(sIn.Symbol)
			if sym == "BTCUSDT" || sym == "ETHUSDT" || sIn.QuoteVolume24h < ASMMinQuoteVolumeUSD {
				continue
			}
			curSnap, okSnap := ResolveSnapshotAsOf(*sIn, evalHour, evalHour, RouteMaxSnapshotStaleness)
			if !okSnap || curSnap.MarkPrice <= 0 || !curSnap.FundingKnown {
				continue
			}
			oiVal, hasOI := ExtractDualTableOIValueUSD(*sIn, curSnap, evalHour, RouteMaxSnapshotStaleness)
			if !hasOI || oiVal < ASMMinOIValueUSD || (curSnap.QuoteVolume24h/oiVal) < ASMMinTurnoverRatio {
				continue
			}
			if len(sIn.Bars1h) < RouteMinLongMaturity1hBars || sIn.Bars1h[len(sIn.Bars1h)-1].Time != evalHourMs-hourMs {
				continue
			}
			// Check OI/LS/Flow readiness matching evaluator
			_, _, okOINow := ExtractDualTableContractOIAsOf(*sIn, evalHour, evalHour, evalHour, RouteMaxSnapshotStaleness)
			_, _, okOI1 := ExtractDualTableContractOIAsOf(*sIn, evalHour.Add(-time.Hour), evalHour, evalHour, RouteMaxHistSnapshotStaleness)
			_, _, okOI4 := ExtractDualTableContractOIAsOf(*sIn, evalHour.Add(-4*time.Hour), evalHour, evalHour, RouteMaxHistSnapshotStaleness)
			_, _, _, okLS := ExtractClosedLSAsOf(sIn.FlowBuckets, evalHour.Unix(), int64(RouteMaxLSStaleness.Seconds()))
			_, nfCnt := ExtractClosedNetFlowWindow(sIn.FlowBuckets, evalHour.Unix(), 4*3600)
			if !okOINow || !okOI1 || !okOI4 || !okLS || nfCnt < 36 {
				continue
			}

			win24 := sIn.Bars1h[len(sIn.Bars1h)-24:]
			hi24, lo24 := win24[0].High, win24[0].Low
			for _, b := range win24[1:] {
				if b.High > hi24 {
					hi24 = b.High
				}
				if b.Low < lo24 {
					lo24 = b.Low
				}
			}
			var barAmp float64
			if lo24 > 0 {
				barAmp = (hi24 - lo24) / lo24 * 100.0
			}
			var tickAmp float64
			if curSnap.Low24h > 0 && curSnap.High24h >= curSnap.Low24h {
				tickAmp = (curSnap.High24h - curSnap.Low24h) / curSnap.Low24h * 100.0
			}
			ampBarThisHour[sym] = barAmp
			ampTickerThisHour[sym] = tickAmp
			isOff := tickAmp >= 30.0 && tickAmp <= 50.0
			isBar := barAmp >= 30.0 && barAmp <= 50.0
			if isOff {
				sum.Mover30To50OfficialHours++
				moverOfficialSyms[sym] = true
			}
			if isBar {
				sum.Mover30To50Bar1hHours++
				moverBar1hSyms[sym] = true
			}
			if isOff || isBar {
				in30To50ThisHour[sym] = true
			}
		}

		// Pass 1 (DeferATR: true) -> identify Top-8 per-direction survivors requiring 15m klines
		pass1Out := ev.Evaluate(RouteEvalInput{
			EvalTime:  evalHour,
			Symbols:   symInputs,
			Cooldowns: cooldowns,
			DeferATR:  true,
		})
		for _, sig := range pass1Out.Signals {
			normSym := market.Normalize(sig.Symbol)
			if idx, ok := symIdx[normSym]; ok {
				if b15Src, has15 := arch.bar15[normSym]; has15 {
					symInputs[idx].Bars15m = sliceClosedBarsAt(b15Src, fifteenMinMs, evalHourMs, DefaultShadow15mKlineLimit)
				}
			}
		}

		// Pass 2 (DeferATR: false) -> full two-pass evaluation & cooldown propagation
		fullOut := ev.Evaluate(RouteEvalInput{
			EvalTime:  evalHour,
			Symbols:   symInputs,
			Cooldowns: cooldowns,
			DeferATR:  false,
		})
		cooldowns = fullOut.NextCooldowns

		tel := fullOut.Telemetry
		if tel.ConservationOK {
			sum.ConservationOKHours++
		}
		if tel.IsBreadthStorm {
			sum.BreadthStormHours++
		}
		sum.UniverseTotal += tel.UniverseTotal
		sum.EligibleN += tel.EligibleN
		sum.DataReadyN += tel.DataReadyN
		sum.TargetCohortEligibleN += tel.TargetCohortEligibleN
		sum.TargetCohortReadyN += tel.TargetCohortReadyN
		for r, cnt := range fullOut.ReasonCounts {
			sum.ReasonCounts[r] += cnt
		}
		for _, sup := range fullOut.Suppressions {
			if (sup.Reason == ReasonASMExhaustionVeto || sup.Reason == ReasonAmpExhaustionVeto) &&
				(strings.Contains(sup.Detail, "15m overextension") || strings.Contains(sup.Detail, "staircase")) {
				sum.Pass2ExhaustionCount++
			}
		}

		// Evaluate ArbitrateRoutes hourly/daily caps (1/hr · 4/day · 3/leg) on emitted signals
		evalDay := evalHour.Truncate(24 * time.Hour)
		keptDay := dayOpens[:0]
		for _, op := range dayOpens {
			if op.EvalHour.UTC().Truncate(24 * time.Hour).Equal(evalDay) {
				keptDay = append(keptDay, op)
			}
		}
		dayOpens = keptDay

		dispBySym := make(map[string]string)
		if len(fullOut.Signals) > 0 {
			arbOut := ArbitrateRoutes(RouteArbitrationInput{
				MultiRouteEnabled:       true,
				TraderID:                "replay_gate",
				EvalHour:                evalHour,
				MaxPositions:            8,
				MaxSameSidePerBucket:    8,
				MaxSameSideOpensPerHour: -1, // test bucket's own 1/hr · 4/day · 3/leg caps
				BucketConfigs: map[string]store.RouteBucketConfig{
					ev.BucketID(): {Mode: store.RouteModeLiveFull},
				},
				OpensToday: dayOpens,
				RawSignals: fullOut.Signals,
			})
			for _, dec := range arbOut.Decisions {
				dispBySym[dec.Signal.Symbol] = dec.Disposition
			}
			for _, sel := range arbOut.Selected {
				dayOpens = append(dayOpens, RouteHourlyOpen{
					Symbol:    sel.Symbol,
					Direction: sel.Direction,
					BucketID:  sel.BucketID,
					EvalHour:  evalHour,
				})
				sum.RouterSelectedCount++
			}
			sum.RouterCapDroppedCount += len(fullOut.Signals) - len(arbOut.Selected)
		}

		for _, sig := range fullOut.Signals {
			sum.EmittedTotal++
			if sig.Direction == "short" {
				sum.EmittedShort++
			} else {
				sum.EmittedLong++
			}
			in3050 := in30To50ThisHour[sig.Symbol]
			if in3050 {
				sum.Mover30To50Signals++
				moverCapturedSyms[sig.Symbol] = true
			}
			featMap := make(map[string]RouteFeatureKV, len(sig.Features))
			for _, f := range sig.Features {
				featMap[f.Key] = f
			}
			disp := dispBySym[sig.Symbol]
			sum.Signals = append(sum.Signals, replayEmittedSignal{
				Window:          windowName,
				EvalHourUTC:     evalHour.Format(time.RFC3339),
				EvalHourUnix:    evalHour.Unix(),
				Symbol:          sig.Symbol,
				Direction:       sig.Direction,
				Stage:           featMap["stage"].Display,
				EntryMode:       featMap["entry_mode"].Display,
				BTCRegime:       sig.BTCRegime,
				EntryRefPrice:   sig.EntryRefPrice,
				StopPct:         featMap["stop_pct"].Value,
				RoomR:           featMap["room_r"].Value,
				Amp24hBarPct:    ampBarThisHour[sig.Symbol],
				Amp24hTickerPct: ampTickerThisHour[sig.Symbol],
				Chg24hPct:       featMap["chg_24h"].Value,
				Chg4hPct:        featMap["chg_4h"].Value,
				ExpScore:        featMap["exp_score"].Value,
				InTarget30To50:  in3050,
				RouterSelected:  disp == RouteDispositionSelected,
				RouterDisp:      disp,
			})
		}
	}

	sum.Mover30To50OfficialSyms = len(moverOfficialSyms)
	sum.Mover30To50Bar1hSyms = len(moverBar1hSyms)
	sum.Mover30To50SignalSyms = len(moverCapturedSyms)

	if sum.EligibleN > 0 {
		sum.DataReadyPct = roundPct(sum.DataReadyN, sum.EligibleN)
	}

	// Reconstruct exact post-Stage funnel denominators from first-failure ReasonCounts
	trig1hMiss := sum.ReasonCounts[ReasonASMTrig1hNotMatched] + sum.ReasonCounts[ReasonAmpTrig1hNotMatched]
	cdMiss := sum.ReasonCounts[ReasonRouteCooldownActive]
	top8Miss := sum.ReasonCounts[ReasonASMPass1Top8Cap] + sum.ReasonCounts[ReasonAmpPass1Top8Cap]
	unready15m := sum.ReasonCounts[ReasonASMKline15mUnavailable] + sum.ReasonCounts[ReasonAmpKline15mUnavailable] +
		sum.ReasonCounts[ReasonASMHTFStructUnavailable] + sum.ReasonCounts[ReasonAmpHTFStructUnavailable]
	trig15mMiss := sum.ReasonCounts[ReasonASMTrig15mNotMatched] + sum.ReasonCounts[ReasonAmpTrig15mNotMatched]
	stopRoomMiss := sum.ReasonCounts[ReasonRouteInvalidStopGeometry] +
		sum.ReasonCounts[ReasonRouteStopWidthExceeded] +
		sum.ReasonCounts[ReasonASMInsufficientRoomR] + sum.ReasonCounts[ReasonAmpInsufficientRoomR]

	sum.Pass2Trig15mSurvivors = sum.EmittedTotal + stopRoomMiss
	sum.Pass2EntrantsReady = sum.Pass2Trig15mSurvivors + trig15mMiss + sum.Pass2ExhaustionCount
	sum.Pass1Trig1hSurvivors = sum.Pass2EntrantsReady + unready15m + top8Miss + cdMiss
	sum.FullStageMatches = sum.Pass1Trig1hSurvivors + trig1hMiss

	days := float64(sum.HoursEvaluated) / 24.0
	if days > 0 {
		sum.RawRatePerDay = float64(sum.EmittedTotal) / days
		scale := 1.0
		if sum.DataReadyN > 0 && sum.EligibleN > sum.DataReadyN {
			scale = float64(sum.EligibleN) / float64(sum.DataReadyN)
			if scale > 1.25 {
				scale = 1.25
			}
		}
		sum.ReadinessScaledRateDay = sum.RawRatePerDay * scale
	}

	sum.CondPassTrig1hPct = roundPct(sum.Pass1Trig1hSurvivors, sum.FullStageMatches)
	sum.CondPassTrig15mPct = roundPct(sum.Pass2Trig15mSurvivors, sum.Pass2EntrantsReady)
	sum.CondPassStopRoomRPct = roundPct(sum.EmittedTotal, sum.Pass2Trig15mSurvivors)
	sum.NetStageToSignalPct = roundPct(sum.EmittedTotal, sum.FullStageMatches)
	sum.RouterCapDropPct = roundPct(sum.RouterCapDroppedCount, sum.EmittedTotal)
	return sum
}

func TestPreFreezeCausalFunnelReplay_ASM1(t *testing.T) {
	if os.Getenv("ASM1_RUN_CAUSAL_REPLAY") != "1" {
		t.Skip("skipping multi-day SQLite/kline PreFreezeCausalReplayGate (set ASM1_RUN_CAUSAL_REPLAY=1 to run)")
	}

	const (
		w1DBPath     = "/home/hatch/workspace/nofx-audit/evidence-backup/data.db.bak-20261214-virgin-evidence"
		w1KlinesPath = "/home/hatch/workspace/nofx-audit/asm1-fixtures/w1_dec10_14_klines.jsonl.gz"
		w2DBPath     = "/home/hatch/workspace/nofx-audit/asm1-fixtures/w2_dec24_27_quiet.db"
		w2KlinesPath = "/home/hatch/workspace/nofx-audit/asm1-fixtures/w2_dec24_27_klines.jsonl.gz"
		reportOut    = "/home/hatch/workspace/nofx-audit/asm1-fixtures/replay_waterfall_latest.json"
	)

	w1Prov, closeW1, err := openReadOnlyProvider(w1DBPath)
	if err != nil {
		t.Fatalf("openReadOnlyProvider W1: %v", err)
	}
	defer closeW1()

	w2Prov, closeW2, err := openReadOnlyProvider(w2DBPath)
	if err != nil {
		t.Fatalf("openReadOnlyProvider W2: %v", err)
	}
	defer closeW2()

	w1Arch, err := loadReplayKlineArchive(w1KlinesPath)
	if err != nil {
		t.Fatalf("loadReplayKlineArchive W1: %v", err)
	}
	w2Arch, err := loadReplayKlineArchive(w2KlinesPath)
	if err != nil {
		t.Fatalf("loadReplayKlineArchive W2: %v", err)
	}

	asmEv := NewAmpStructureMomentumEvaluator()
	v3Ev := NewAmpMomentumEvaluator()

	// W1-75h: 2026-12-11 00:00 -> 2026-12-14 02:00 UTC inclusive (75 contiguous hours: [Dec 11 00:00, Dec 14 03:00))
	w1Start75 := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	w1End75 := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)
	// W1-99h: 2026-12-10 00:00 -> 2026-12-14 02:00 UTC inclusive (99 contiguous hours: [Dec 10 00:00, Dec 14 03:00))
	w1Start99 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	// W2-58h: 2026-12-24 18:00 -> 2026-12-27 03:00 UTC inclusive (58 contiguous hours)
	w2Start58 := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	w2End58 := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)

	w1_75 := runCausalReplayWindow(t, "W1_normal_75h", asmEv, w1Prov, w1Arch, w1Start75, w1End75)
	w1_99 := runCausalReplayWindow(t, "W1_normal_99h", asmEv, w1Prov, w1Arch, w1Start99, w1End75)
	w2_58 := runCausalReplayWindow(t, "W2_quiet_58h", asmEv, w2Prov, w2Arch, w2Start58, w2End58)

	// Control check: run frozen v3 (756f8e8940a9) on identical W1-75h and W2-58h fixtures
	v3_w1 := runCausalReplayWindow(t, "CONTROL_v3_W1_75h", v3Ev, w1Prov, w1Arch, w1Start75, w1End75)
	v3_w2 := runCausalReplayWindow(t, "CONTROL_v3_W2_58h", v3Ev, w2Prov, w2Arch, w2Start58, w2End58)

	// Combined multi-regime directional leg balance (W1-75h + W2-58h = 133h, and W1-99h + W2-58h = 157h)
	comb133Total := w1_75.EmittedTotal + w2_58.EmittedTotal
	comb133Long := w1_75.EmittedLong + w2_58.EmittedLong
	comb133Short := w1_75.EmittedShort + w2_58.EmittedShort
	minLeg133 := comb133Long
	if comb133Short < minLeg133 {
		minLeg133 = comb133Short
	}
	minorShare133Pct := roundPct(minLeg133, comb133Total)

	comb157Total := w1_99.EmittedTotal + w2_58.EmittedTotal
	comb157Long := w1_99.EmittedLong + w2_58.EmittedLong
	comb157Short := w1_99.EmittedShort + w2_58.EmittedShort
	minLeg157 := comb157Long
	if comb157Short < minLeg157 {
		minLeg157 = comb157Short
	}
	minorShare157Pct := roundPct(minLeg157, comb157Total)

	// Distinct [30%, 50%] target-mover symbol union count in W1-75h
	unionMoverDenom := w1_75.Mover30To50OfficialSyms
	if w1_75.Mover30To50Bar1hSyms > unionMoverDenom {
		unionMoverDenom = w1_75.Mover30To50Bar1hSyms
	}
	moverSymCapturePct := roundPct(w1_75.Mover30To50SignalSyms, unionMoverDenom)

	// Evaluate §7.2.3 Hard Pre-Freeze Acceptance Gates T1–T6
	t1Pass := w1_75.DataReadyPct >= 80.0 &&
		w1_75.ReadinessScaledRateDay >= 1.50 && w1_75.ReadinessScaledRateDay <= 3.50 &&
		w1_75.EmittedTotal >= 5 &&
		w1_99.ReadinessScaledRateDay >= 1.50 && w1_99.ReadinessScaledRateDay <= 3.50 &&
		w1_99.EmittedTotal >= 7
	t2Pass := w2_58.DataReadyPct >= 80.0 &&
		w2_58.ReadinessScaledRateDay >= 0.50 && w2_58.ReadinessScaledRateDay <= 2.50 &&
		w2_58.EmittedTotal >= 1
	t3Pass := minorShare133Pct >= 25.0 && minLeg133 >= 2 && minorShare157Pct >= 25.0 && minLeg157 >= 2
	t4Pass := w1_75.Mover30To50Signals >= 3 && moverSymCapturePct >= 10.0
	t5Pass := w1_75.CondPassTrig1hPct >= 25.0 &&
		w1_75.CondPassTrig15mPct >= 25.0 &&
		w1_75.CondPassStopRoomRPct >= 25.0 &&
		w1_75.NetStageToSignalPct >= 8.0
	t6Pass := w1_75.ConservationOKHours == w1_75.HoursEvaluated &&
		w1_99.ConservationOKHours == w1_99.HoursEvaluated &&
		w2_58.ConservationOKHours == w2_58.HoursEvaluated &&
		w1_75.BreadthStormHours == 0 && w1_99.BreadthStormHours == 0 && w2_58.BreadthStormHours == 0 &&
		w1_75.RouterCapDropPct <= 20.0 && w1_99.RouterCapDropPct <= 20.0 && w2_58.RouterCapDropPct <= 20.0 &&
		!math.IsNaN(w1_75.ReadinessScaledRateDay)

	artifact := map[string]interface{}{
		"generated_at_utc": time.Now().UTC().Format(time.RFC3339),
		"bucket_id":        asmEv.BucketID(),
		"rule_hash":        asmEv.RuleHash(),
		"gates": map[string]interface{}{
			"T1_normal_cadence": map[string]interface{}{
				"pass":               t1Pass,
				"w1_75h_emitted":     w1_75.EmittedTotal,
				"w1_75h_raw_per_day": w1_75.RawRatePerDay,
				"w1_75h_scaled_day":  w1_75.ReadinessScaledRateDay,
				"w1_99h_emitted":     w1_99.EmittedTotal,
				"w1_99h_raw_per_day": w1_99.RawRatePerDay,
				"w1_99h_scaled_day":  w1_99.ReadinessScaledRateDay,
			},
			"T2_quiet_cadence": map[string]interface{}{
				"pass":               t2Pass,
				"w2_58h_emitted":     w2_58.EmittedTotal,
				"w2_58h_raw_per_day": w2_58.RawRatePerDay,
				"w2_58h_scaled_day":  w2_58.ReadinessScaledRateDay,
			},
			"T3_bilateral_balance": map[string]interface{}{
				"pass":                t3Pass,
				"comb_133h_long":      comb133Long,
				"comb_133h_short":     comb133Short,
				"comb_133h_minor_pct": minorShare133Pct,
				"comb_157h_long":      comb157Long,
				"comb_157h_short":     comb157Short,
				"comb_157h_minor_pct": minorShare157Pct,
			},
			"T4_target_30_50_capture": map[string]interface{}{
				"pass":                  t4Pass,
				"emitted_on_30_50":      w1_75.Mover30To50Signals,
				"captured_distinct_sym": w1_75.Mover30To50SignalSyms,
				"official_distinct_sym": w1_75.Mover30To50OfficialSyms,
				"bar1h_distinct_sym":    w1_75.Mover30To50Bar1hSyms,
				"capture_sym_pct":       moverSymCapturePct,
			},
			"T5_post_stage_survival": map[string]interface{}{
				"pass":                    t5Pass,
				"full_stage_matches":      w1_75.FullStageMatches,
				"pass1_trig1h_survivors":  w1_75.Pass1Trig1hSurvivors,
				"cond_trig1h_pct":         w1_75.CondPassTrig1hPct,
				"pass2_entrants_ready":    w1_75.Pass2EntrantsReady,
				"pass2_trig15m_survivors": w1_75.Pass2Trig15mSurvivors,
				"cond_trig15m_pct":        w1_75.CondPassTrig15mPct,
				"emitted_signals":         w1_75.EmittedTotal,
				"cond_stop_room_r_pct":    w1_75.CondPassStopRoomRPct,
				"net_stage_to_signal_pct": w1_75.NetStageToSignalPct,
			},
			"T6_conservation_storm_caps": map[string]interface{}{
				"pass":                   t6Pass,
				"w1_75h_conservation":    fmt.Sprintf("%d/%d", w1_75.ConservationOKHours, w1_75.HoursEvaluated),
				"w1_99h_conservation":    fmt.Sprintf("%d/%d", w1_99.ConservationOKHours, w1_99.HoursEvaluated),
				"w2_58h_conservation":    fmt.Sprintf("%d/%d", w2_58.ConservationOKHours, w2_58.HoursEvaluated),
				"breadth_storm_hours":    w1_99.BreadthStormHours + w2_58.BreadthStormHours,
				"w1_75h_router_drop_pct": w1_75.RouterCapDropPct,
				"w1_99h_router_drop_pct": w1_99.RouterCapDropPct,
				"w2_58h_router_drop_pct": w2_58.RouterCapDropPct,
			},
			"all_pass": t1Pass && t2Pass && t3Pass && t4Pass && t5Pass && t6Pass,
		},
		"windows": map[string]interface{}{
			"W1_normal_75h":     w1_75,
			"W1_normal_99h":     w1_99,
			"W2_quiet_58h":      w2_58,
			"CONTROL_v3_W1_75h": v3_w1,
			"CONTROL_v3_W2_58h": v3_w2,
		},
	}

	rawJSON, _ := json.MarshalIndent(artifact, "", "  ")
	_ = os.WriteFile(reportOut, rawJSON, 0640)

	t.Logf("=== ASM1 (%s) PreFreezeCausalReplayGate Summary ===", asmEv.RuleHash())
	t.Logf("W1-75h (%d h, ready=%.2f%%): stage=%d -> trig1h=%d (%.2f%%) -> p2_in=%d -> trig15m=%d (%.2f%%) -> emitted=%d [L=%d S=%d] (room/stop=%.2f%%, net=%.2f%%) | raw=%.2f/d scaled=%.2f/d | 30-50%% movers=%d sigs (%d/%d syms = %.2f%%) | router_drop=%.2f%%",
		w1_75.HoursEvaluated, w1_75.DataReadyPct, w1_75.FullStageMatches,
		w1_75.Pass1Trig1hSurvivors, w1_75.CondPassTrig1hPct,
		w1_75.Pass2EntrantsReady, w1_75.Pass2Trig15mSurvivors, w1_75.CondPassTrig15mPct,
		w1_75.EmittedTotal, w1_75.EmittedLong, w1_75.EmittedShort,
		w1_75.CondPassStopRoomRPct, w1_75.NetStageToSignalPct,
		w1_75.RawRatePerDay, w1_75.ReadinessScaledRateDay,
		w1_75.Mover30To50Signals, w1_75.Mover30To50SignalSyms, unionMoverDenom, moverSymCapturePct,
		w1_75.RouterCapDropPct)
	t.Logf("W1-99h (%d h, ready=%.2f%%): stage=%d -> trig1h=%d (%.2f%%) -> p2_in=%d -> trig15m=%d (%.2f%%) -> emitted=%d [L=%d S=%d] | raw=%.2f/d scaled=%.2f/d | router_drop=%.2f%%",
		w1_99.HoursEvaluated, w1_99.DataReadyPct, w1_99.FullStageMatches,
		w1_99.Pass1Trig1hSurvivors, w1_99.CondPassTrig1hPct,
		w1_99.Pass2EntrantsReady, w1_99.Pass2Trig15mSurvivors, w1_99.CondPassTrig15mPct,
		w1_99.EmittedTotal, w1_99.EmittedLong, w1_99.EmittedShort,
		w1_99.RawRatePerDay, w1_99.ReadinessScaledRateDay, w1_99.RouterCapDropPct)
	t.Logf("W2-58h (%d h, ready=%.2f%%): stage=%d -> trig1h=%d (%.2f%%) -> p2_in=%d -> trig15m=%d (%.2f%%) -> emitted=%d [L=%d S=%d] | raw=%.2f/d scaled=%.2f/d | router_drop=%.2f%%",
		w2_58.HoursEvaluated, w2_58.DataReadyPct, w2_58.FullStageMatches,
		w2_58.Pass1Trig1hSurvivors, w2_58.CondPassTrig1hPct,
		w2_58.Pass2EntrantsReady, w2_58.Pass2Trig15mSurvivors, w2_58.CondPassTrig15mPct,
		w2_58.EmittedTotal, w2_58.EmittedLong, w2_58.EmittedShort,
		w2_58.RawRatePerDay, w2_58.ReadinessScaledRateDay, w2_58.RouterCapDropPct)
	t.Logf("CONTROL v3 (%s): W1-75h emitted=%d (stage=%d trig1h=%d), W2-58h emitted=%d (elig=%d stage=%d trig1h=%d)",
		v3Ev.RuleHash(), v3_w1.EmittedTotal, v3_w1.FullStageMatches, v3_w1.Pass1Trig1hSurvivors,
		v3_w2.EmittedTotal, v3_w2.EligibleN, v3_w2.FullStageMatches, v3_w2.Pass1Trig1hSurvivors)
	t.Logf("GATES: T1=%v T2=%v T3=%v (133h L=%d/S=%d=%.2f%%, 157h L=%d/S=%d=%.2f%%) T4=%v T5=%v T6=%v",
		t1Pass, t2Pass, t3Pass, comb133Long, comb133Short, minorShare133Pct, comb157Long, comb157Short, minorShare157Pct, t4Pass, t5Pass, t6Pass)

	if !(t1Pass && t2Pass && t3Pass && t4Pass && t5Pass && t6Pass) {
		t.Fatalf("PreFreezeCausalReplayGate FAILED: T1=%v T2=%v T3=%v T4=%v T5=%v T6=%v (see %s)",
			t1Pass, t2Pass, t3Pass, t4Pass, t5Pass, t6Pass, reportOut)
	}
}
