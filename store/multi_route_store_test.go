package store

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMultiRouteStrategyConfigDefaultsOffByteClean(t *testing.T) {
	for _, lang := range []string{"en", "zh"} {
		def := GetDefaultStrategyConfig(lang)
		if def.CoinSource.MultiRouteEnabled ||
			len(def.CoinSource.Routes) != 0 ||
			def.RiskControl.RouteProbationRiskPct != 0 ||
			def.RiskControl.MaxSameSidePerBucket != 0 ||
			def.RiskControl.MaxSameSideOpensPerHour != 0 ||
			def.RiskControl.DailyLossLimitPct != 0 ||
			def.RiskControl.SymmetricShortGates ||
			def.RiskControl.PriceDriftMaxAdverseATR != 0 {
			t.Fatalf("default config (%s) must have all multi-route & short-gate flags OFF/0: coin=%+v risk=%+v",
				lang, def.CoinSource, def.RiskControl)
		}

		raw, err := json.Marshal(def)
		if err != nil {
			t.Fatalf("marshal default (%s): %v", lang, err)
		}
		s := string(raw)
		for _, forbiddenKey := range []string{
			"multi_route_enabled",
			"\"routes\"",
			"route_probation_risk_pct",
			"max_same_side_per_bucket",
			"max_same_side_opens_per_hour",
			"daily_loss_limit_pct",
			"symmetric_short_gates",
			"price_drift_max_adverse_atr",
		} {
			if strings.Contains(s, forbiddenKey) {
				t.Fatalf("default-off marshaled config (%s) leaked key %s: %s", lang, forbiddenKey, s)
			}
		}
	}
}

func TestMultiRouteStrategyConfigJSONRoundTripAndClamps(t *testing.T) {
	designJSON := `{
		"strategy_type": "ai_trading",
		"language": "en",
		"ai_config": {
			"coin_source": {
				"source_type": "ai500",
				"p47_h1_enabled": false,
				"multi_route_enabled": true,
				"routes": {
					"p47_h1":            { "mode": "off", "veto_mode": "pure_veto", "maker_entry": true,  "time_exit_hours": 12 },
					"b3_overhang_short": { "mode": "shadow", "veto_mode": "pure_veto", "maker_entry": true,  "time_exit_hours": 12 },
					"p47_h5":            { "mode": "live_probation", "veto_mode": "none", "maker_entry": true,  "time_exit_hours": 12 },
					"b5_oi_flush":       { "mode": "live_full", "veto_mode": "pure_veto", "maker_entry": false, "time_exit_hours": 12 }
				}
			},
			"indicators": { "klines": { "primary_timeframe": "1h" } },
			"risk_control": {
				"max_positions": 2,
				"max_risk_per_trade_pct": 1.5,
				"route_probation_risk_pct": 0.75,
				"max_same_side_per_bucket": 1,
				"max_same_side_opens_per_hour": 1,
				"daily_loss_limit_pct": 4.5,
				"symmetric_short_gates": true,
				"price_drift_max_adverse_atr": 0.25
			}
		}
	}`

	var cfg StrategyConfig
	if err := json.Unmarshal([]byte(designJSON), &cfg); err != nil {
		t.Fatalf("unmarshal §5.5 JSON: %v", err)
	}
	cfg.ClampLimits()

	if !cfg.CoinSource.MultiRouteEnabled || len(cfg.CoinSource.Routes) != 4 {
		t.Fatalf("unexpected CoinSource routes: %+v", cfg.CoinSource)
	}
	b5 := cfg.CoinSource.Routes[BucketIDB5OIFlush]
	if b5.EffectiveMode() != RouteModeLiveFull || b5.EffectiveMakerEntry(BucketIDB5OIFlush) != false {
		t.Fatalf("b5_oi_flush maker_entry=false did not survive normalization: %+v", b5)
	}
	h5 := cfg.CoinSource.Routes[BucketIDP47H5]
	if h5.EffectiveMode() != RouteModeLiveProbation || h5.EffectiveVetoMode() != RouteVetoModeNone || !h5.IsLive() {
		t.Fatalf("p47_h5 probation/veto=none mismatch: %+v", h5)
	}
	if cfg.CoinSource.Routes[BucketIDB3OverhangShort].IsLive() {
		t.Fatalf("shadow mode bucket must NOT be considered live")
	}

	// Re-marshal and verify explicit maker_entry=false is preserved in JSON.
	remarshaled, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("re-marshal §5.5 config: %v", err)
	}
	if !strings.Contains(string(remarshaled), `"maker_entry":false`) {
		t.Fatalf("expected explicit maker_entry:false preserved on re-marshal, got: %s", string(remarshaled))
	}

	// Verify ceiling clamps never floor 0 to positive values.
	cfg.RiskControl.RouteProbationRiskPct = -1
	cfg.RiskControl.PriceDriftMaxAdverseATR = 9.0
	cfg.RiskControl.DailyLossLimitPct = 150
	cfg.ClampLimits()
	if cfg.RiskControl.RouteProbationRiskPct != 0 ||
		cfg.RiskControl.PriceDriftMaxAdverseATR != 3.0 ||
		cfg.RiskControl.DailyLossLimitPct != 100 {
		t.Fatalf("unexpected clamp results: %+v", cfg.RiskControl)
	}
}

func TestBucketShadowStoreRealSQLiteTelemetryAndLifecycleAttribution(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shadow_telemetry.db")
	st, err := New(dbPath)
	if err != nil {
		t.Fatalf("open real sqlite store: %v", err)
	}
	defer st.Close()

	bs := st.BucketShadow()
	baseHour := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	// 1. Seed 3 signals in b3_overhang_short (2 graded, 1 pending) + 1 graded in p47_h1.
	oiVal := 12_000_000.0
	sig1 := &BucketShadowSignal{
		BucketID:             BucketIDB3OverhangShort,
		RuleHash:             "abc123def456",
		Symbol:               "DOGEUSDT",
		Direction:            "short",
		EvalHourUnix:         baseHour.Unix(),
		TriggerTime:          baseHour.Add(15 * time.Second),
		SnapshotAt:           baseHour.Add(-1 * time.Minute),
		EntryRefPrice:        0.40,
		ATR14_1h:             0.01,
		StopDistance:         0.02,
		StopLoss:             0.42,
		TimeExitHours:        12,
		MakerEntryConfigured: true,
		QuoteVolume24h:       50_000_000,
		OpenInterestValueUSD: &oiVal,
		FundingRate:          0.0001,
	}
	if err := bs.UpsertSignal(sig1); err != nil || sig1.ID <= 0 {
		t.Fatalf("upsert sig1: id=%d err=%v", sig1.ID, err)
	}
	// Idempotent re-upsert must keep the same row ID and count.
	sig1Dup := *sig1
	sig1Dup.ID = 0
	sig1Dup.RouteDisposition = "conflict_opposite"
	if err := bs.UpsertSignal(&sig1Dup); err != nil || sig1Dup.ID != sig1.ID {
		t.Fatalf("idempotent upsert mismatch: got id=%d want=%d err=%v", sig1Dup.ID, sig1.ID, err)
	}

	mGross1, mNet1 := 2.0, 1.99
	if err := bs.MarkSignalGraded(sig1.ID, BucketShadowGradeUpdate{
		TakerExitReason:   "time_exit",
		TakerExitPrice:    0.36,
		TakerExitTimeUnix: baseHour.Add(12 * time.Hour).Unix(),
		TakerGrossR:       2.0,
		TakerNetR:         1.97,
		TakerMFER:         2.4,
		TakerMAER:         -0.3,
		MakerSimFilled:    true,
		MakerSimStatus:    MakerSimStatusFilled,
		MakerFillTimeUnix: baseHour.Add(2 * time.Minute).Unix(),
		MakerExitReason:   "time_exit",
		MakerExitPrice:    0.36,
		MakerGrossR:       &mGross1,
		MakerNetR:         &mNet1,
		GradedBars1m:      720,
		GradedAt:          baseHour.Add(12*time.Hour + 3*time.Minute),
	}); err != nil {
		t.Fatalf("grade sig1: %v", err)
	}

	// Signal 2: stopped out on taker (-1.03R net), maker timed out (unfilled).
	sig2 := *sig1
	sig2.ID = 0
	sig2.Symbol = "WIFUSDT"
	sig2.EvalHourUnix = baseHour.Add(time.Hour).Unix()
	if err := bs.UpsertSignal(&sig2); err != nil {
		t.Fatalf("upsert sig2: %v", err)
	}
	if err := bs.MarkSignalGraded(sig2.ID, BucketShadowGradeUpdate{
		TakerExitReason:   "stop_loss",
		TakerExitPrice:    0.42,
		TakerExitTimeUnix: baseHour.Add(3 * time.Hour).Unix(),
		TakerGrossR:       -1.0,
		TakerNetR:         -1.03,
		TakerMFER:         0.2,
		TakerMAER:         -1.0,
		MakerSimFilled:    false,
		MakerSimStatus:    MakerSimStatusTimeout,
		GradedBars1m:      720,
		GradedAt:          baseHour.Add(13*time.Hour + 3*time.Minute),
	}); err != nil {
		t.Fatalf("grade sig2: %v", err)
	}

	// Signal 3: still pending (not yet 12h02m matured at +11h).
	sig3 := *sig1
	sig3.ID = 0
	sig3.Symbol = "PEPEUSDT"
	sig3.EvalHourUnix = baseHour.Add(2 * time.Hour).Unix()
	if err := bs.UpsertSignal(&sig3); err != nil {
		t.Fatalf("upsert sig3: %v", err)
	}

	// Verify maturity filter at +14h01m vs +14h03m for sig3 (evalHour = +2h, horizon=12h -> matures at +14h02m).
	notYet, err := bs.ListPendingMaturedSignals(baseHour.Add(14*time.Hour+time.Minute), 2*time.Minute, 10)
	if err != nil || len(notYet) != 0 {
		t.Fatalf("expected 0 matured signals at +14h01m, got %d (err=%v)", len(notYet), err)
	}
	matured, err := bs.ListPendingMaturedSignals(baseHour.Add(14*time.Hour+3*time.Minute), 2*time.Minute, 10)
	if err != nil || len(matured) != 1 || matured[0].Symbol != "PEPEUSDT" {
		t.Fatalf("expected PEPEUSDT matured at +14h03m, got %+v (err=%v)", matured, err)
	}

	// Verify AggregateBucketPerformance against real SQLite (non-zero, non-100% fractions!).
	perf, err := bs.AggregateBucketPerformance(baseHour.Unix())
	if err != nil || len(perf) != 1 {
		t.Fatalf("AggregateBucketPerformance: rows=%+v err=%v", perf, err)
	}
	p := perf[0]
	if p.BucketID != BucketIDB3OverhangShort ||
		p.TotalSignals != 3 ||
		p.SignalsGraded12h != 2 ||
		p.SignalsPending12h != 1 ||
		p.TakerPositiveN != 1 ||
		p.MakerFill10mN != 1 ||
		math.Abs(p.MakerFillRatePct-50.0) > 1e-6 {
		t.Fatalf("unexpected performance summary (column scan bug?): %+v", p)
	}
	if p.AvgTakerNetR == nil || math.Abs(*p.AvgTakerNetR-((1.97-1.03)/2.0)) > 1e-6 {
		t.Fatalf("unexpected AvgTakerNetR: %v", p.AvgTakerNetR)
	}
	if p.AvgMakerNetR == nil || math.Abs(*p.AvgMakerNetR-1.99) > 1e-6 {
		t.Fatalf("unexpected AvgMakerNetR: %v", p.AvgMakerNetR)
	}

	// 2. Seed hourly coverage telemetry with partial target-cohort decay (The H5 Guard, §7.4).
	for h := 0; h < 4; h++ {
		readyTarget := 8
		comp := false
		if h >= 2 {
			readyTarget = 3 // 3/10 = 30% target cohort ready (< 85%)
			comp = true
		}
		err := bs.SaveHourlyTelemetry(&BucketHourlyTelemetryRow{
			BucketID:                 BucketIDP47H5,
			RuleHash:                 "h5hash123456",
			EvalHourUnix:             baseHour.Add(time.Duration(h) * time.Hour).Unix(),
			UniverseTotal:            120,
			EligibleN:                100,
			DataReadyN:               95,
			GlobalDataReadyPct:       95.0,
			TargetCohortEligibleN:    10,
			TargetCohortReadyN:       readyTarget,
			TargetCohortDataReadyPct: float64(readyTarget) * 10.0,
			TriggeredN:               1,
			TriggeredLongN:           1,
			CoverageCompromised:      comp,
			ConservationOK:           true,
		})
		if err != nil {
			t.Fatalf("save hourly telemetry h=%d: %v", h, err)
		}
	}

	cov, err := bs.TrailingCoverageSummary(BucketIDP47H5, baseHour.Unix())
	if err != nil {
		t.Fatalf("TrailingCoverageSummary: %v", err)
	}
	// Global: 380 / 400 = 95.0%; Target cohort: (8+8+3+3) / 40 = 22 / 40 = 55.0%; CompromisedHours = 2.
	if cov.HoursEvaluated6h != 4 ||
		cov.CompromisedHours6h != 2 ||
		cov.TriggeredSum6h != 4 ||
		math.Abs(cov.GlobalDataReadyPct-95.0) > 1e-6 ||
		math.Abs(cov.TargetCohortDataReadyPct-55.0) > 1e-6 {
		t.Fatalf("unexpected trailing coverage summary: %+v", cov)
	}

	// 3. Verify PositionLifecycle bucket_id, shadow_signal_id & ListRecentStopLossCloses.
	lc := &PositionLifecycle{
		TraderID:     "trader-bx",
		Symbol:       "DOGEUSDT",
		Side:         "SHORT",
		PlannedEntryPrice: 0.40,
		PlannedQuantity:   100,
		StopLoss:          0.42,
	}
	if err := st.Lifecycle().CreateIntent(lc); err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	if err := st.Lifecycle().UpdateRouteAttribution(lc.ID, BucketIDB3OverhangShort, sig1.ID); err != nil {
		t.Fatalf("UpdateRouteAttribution: %v", err)
	}
	if err := st.Lifecycle().MarkFilled(lc.ID, 1, 0.40, 100, baseHour.UnixMilli(), "ord-1"); err != nil {
		t.Fatalf("MarkFilled: %v", err)
	}
	loadedLC, err := st.Lifecycle().OpenBySymbolSide("trader-bx", "DOGEUSDT", "SHORT")
	if err != nil || loadedLC == nil || loadedLC.BucketID != BucketIDB3OverhangShort || loadedLC.ShadowSignalID != sig1.ID {
		t.Fatalf("lifecycle route attribution mismatch: %+v err=%v", loadedLC, err)
	}
	if err := st.Lifecycle().MarkClosed(lc.ID, 0.42, baseHour.Add(2*time.Hour).UnixMilli(), "sl-1", "stop_loss", -2.0, 0.06); err != nil {
		t.Fatalf("MarkClosed: %v", err)
	}
	stops, err := st.Lifecycle().ListRecentStopLossCloses("trader-bx", baseHour.UnixMilli())
	if err != nil || len(stops) != 1 || stops[0].BucketID != BucketIDB3OverhangShort {
		t.Fatalf("ListRecentStopLossCloses mismatch: %+v err=%v", stops, err)
	}
}
