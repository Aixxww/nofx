package trader

import (
	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func throttleContextDetailed(symbol, side string, heldFor time.Duration, pnlPct, entryPrice, markPrice, stopLoss float64, md map[string]*market.Data) *kernel.Context {
	return &kernel.Context{
		Positions: []kernel.PositionInfo{
			{
				Symbol:           symbol,
				Side:             side,
				EntryPrice:       entryPrice,
				MarkPrice:        markPrice,
				StopLoss:         stopLoss,
				UnrealizedPnLPct: pnlPct,
				Leverage:         1,
				UpdateTime:       time.Now().Add(-heldFor).UnixMilli(),
			},
		},
		MarketDataMap: md,
	}
}

func make15mMarketData(ema20, completedClose, formingClose float64) *market.Data {
	bars := []market.KlineBar{
		{Open: ema20, High: ema20 * 1.01, Low: ema20 * 0.99, Close: ema20},
		{Open: completedClose, High: completedClose * 1.005, Low: completedClose * 0.995, Close: completedClose},
		{Open: formingClose, High: formingClose * 1.005, Low: formingClose * 0.995, Close: formingClose},
	}
	return &market.Data{
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {
				Timeframe:   "15m",
				Klines:      bars,
				FullKlines:  bars,
				EMA20Values: []float64{ema20},
			},
		},
	}
}

func TestTH1_ThesisInvalidatedAntiForgery(t *testing.T) {
	at := &AutoTrader{}
	thesisDec := kernel.Decision{
		Symbol:    "SOLUSDT",
		Action:    "close_long",
		Reasoning: "15m lost momentum; THESIS_INVALIDATED",
	}

	// 1. 10m / -0.3% blocked (held < 15m and pnlPct > -0.8%).
	ctx10m := throttleContextDetailed("SOLUSDT", "long", 10*time.Minute, -0.3, 100.0, 99.7, 97.0, nil)
	if reason, audit := at.tradeThrottleEvaluate(thesisDec, ctx10m); reason == "" || !strings.Contains(reason, "anti-forgery") || audit != "" {
		t.Fatalf("expected 10m/-0.3%% THESIS_INVALIDATED blocked, got reason=%q audit=%q", reason, audit)
	}

	// 2. 10m / -0.9% still blocked because held < 15m.
	ctx10mDeep := throttleContextDetailed("SOLUSDT", "long", 10*time.Minute, -0.9, 100.0, 99.1, 97.0, nil)
	if reason, _ := at.tradeThrottleEvaluate(thesisDec, ctx10mDeep); reason == "" || !strings.Contains(reason, "15m") {
		t.Fatalf("expected 10m/-0.9%% THESIS_INVALIDATED blocked for held < 15m, got %q", reason)
	}

	// 3. 20m / -0.9% allowed with no candle data via pnlPct <= -0.8% leg.
	ctx20mPnL := throttleContextDetailed("SOLUSDT", "long", 20*time.Minute, -0.9, 100.0, 99.1, 97.0, nil)
	if reason, audit := at.tradeThrottleEvaluate(thesisDec, ctx20mPnL); reason != "" ||
		!strings.Contains(audit, "reason="+throttleAuditThesisEarly) ||
		!strings.Contains(audit, "leg=pnl") ||
		!strings.Contains(audit, "candles=unavailable") ||
		!strings.Contains(audit, "stopLoss=97") {
		t.Fatalf("expected 20m/-0.9%% THESIS_INVALIDATED allowed with telemetry, got reason=%q audit=%q", reason, audit)
	}

	// 4. 20m / -0.3% with no candle data blocked (pnlPct leg fails, candles unavailable).
	ctx20mNoCandles := throttleContextDetailed("SOLUSDT", "long", 20*time.Minute, -0.3, 100.0, 99.7, 97.0, nil)
	if reason, _ := at.tradeThrottleEvaluate(thesisDec, ctx20mNoCandles); reason == "" || !strings.Contains(reason, "candles=unavailable") {
		t.Fatalf("expected 20m/-0.3%% THESIS_INVALIDATED blocked without candles, got %q", reason)
	}

	// 5. 20m / -0.3% where only FORMING bar broke EMA20 (completed close stays above EMA20) -> blocked.
	mdFormingOnly := map[string]*market.Data{"SOLUSDT": make15mMarketData(99.5, 99.8, 99.0)}
	ctxFormingOnly := throttleContextDetailed("SOLUSDT", "long", 20*time.Minute, -0.3, 100.0, 99.7, 97.0, mdFormingOnly)
	if reason, _ := at.tradeThrottleEvaluate(thesisDec, ctxFormingOnly); reason == "" || !strings.Contains(reason, "no_15m_ema20_or_swing_cross") {
		t.Fatalf("expected forming-bar-only break blocked, got %q", reason)
	}

	// 6. 20m / -0.3% where COMPLETED 15m bar closed below EMA20 -> allowed.
	mdEMA := map[string]*market.Data{"SOLUSDT": make15mMarketData(99.8, 99.6, 99.7)}
	ctxEMA := throttleContextDetailed("SOLUSDT", "long", 20*time.Minute, -0.3, 100.0, 99.7, 97.0, mdEMA)
	if reason, audit := at.tradeThrottleEvaluate(thesisDec, ctxEMA); reason != "" ||
		!strings.Contains(audit, "reason="+throttleAuditThesisEarly) ||
		!strings.Contains(audit, "15m_ema20_cross") {
		t.Fatalf("expected completed 15m EMA20 cross allowed, got reason=%q audit=%q", reason, audit)
	}

	// 7. 20m / -0.3% where COMPLETED 15m bar closed beyond entry swing (stopLoss) -> allowed.
	mdSwing := map[string]*market.Data{"SOLUSDT": make15mMarketData(95.0, 96.8, 99.7)}
	ctxSwing := throttleContextDetailed("SOLUSDT", "long", 20*time.Minute, -0.3, 100.0, 99.7, 97.0, mdSwing)
	if reason, audit := at.tradeThrottleEvaluate(thesisDec, ctxSwing); reason != "" ||
		!strings.Contains(audit, "15m_swing_cross") {
		t.Fatalf("expected completed 15m swing cross allowed, got reason=%q audit=%q", reason, audit)
	}

	// 8. Short 20m / -0.3% where completed 15m bar closed above EMA20 -> allowed.
	shortDec := kernel.Decision{Symbol: "SOLUSDT", Action: "close_short", Reasoning: "THESIS_INVALIDATED"}
	mdShortEMA := map[string]*market.Data{"SOLUSDT": make15mMarketData(100.2, 100.4, 100.3)}
	ctxShortEMA := throttleContextDetailed("SOLUSDT", "short", 20*time.Minute, -0.3, 100.0, 100.3, 103.0, mdShortEMA)
	if reason, audit := at.tradeThrottleEvaluate(shortDec, ctxShortEMA); reason != "" ||
		!strings.Contains(audit, "15m_ema20_cross") {
		t.Fatalf("expected short completed 15m EMA20 cross allowed, got reason=%q audit=%q", reason, audit)
	}

	// 9. >= 30m allowed regardless of pnlPct or candles (30-90m emits noise_band_30_90m_released).
	ctx30m := throttleContextDetailed("SOLUSDT", "long", 30*time.Minute, -0.1, 100.0, 99.9, 97.0, nil)
	if reason, audit := at.tradeThrottleEvaluate(thesisDec, ctx30m); reason != "" ||
		!strings.Contains(audit, "reason="+throttleAuditNoiseBandReleased) ||
		!strings.Contains(audit, "thesis_tag=true") {
		t.Fatalf("expected 30m/-0.1%% THESIS_INVALIDATED allowed with noise-band telemetry, got reason=%q audit=%q", reason, audit)
	}
	ctx95m := throttleContextDetailed("SOLUSDT", "long", 95*time.Minute, -0.1, 100.0, 99.9, 97.0, nil)
	if reason, audit := at.tradeThrottleEvaluate(thesisDec, ctx95m); reason != "" || audit != "" {
		t.Fatalf("expected 95m/-0.1%% allowed with no noise-band tag, got reason=%q audit=%q", reason, audit)
	}
}

func TestTH1_TelemetryAllFourTagsAndExecutionLog(t *testing.T) {
	if persistentCloseLossPct != -1.0 {
		t.Fatalf("persistentCloseLossPct = %v, want -1.0", persistentCloseLossPct)
	}
	if autopilotReentryCooldown != 4*time.Hour {
		t.Fatalf("autopilotReentryCooldown = %v, want 4h", autopilotReentryCooldown)
	}

	dbPath := filepath.Join(t.TempDir(), "throttle_th1.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	at := &AutoTrader{
		id:         "trader-th1",
		exchangeID: "ex-1",
		exchange:   "binance",
		store:      st,
		p47NowFunc: func() time.Time { return now },
		executeDecisionFunc: func(d *kernel.Decision, ar *store.DecisionAction) error {
			return nil
		},
	}

	// (i) 30m <= held < 90m && pnlPct in (-1%, +3%) -> noise_band_30_90m_released, written to ExecutionLog.
	ctxNoise := throttleContextDetailed("ETHUSDT", "long", 45*time.Minute, 0.5, 3000.0, 3015.0, 2900.0, nil)
	ctxNoise.Positions[0].UpdateTime = now.Add(-45 * time.Minute).UnixMilli()
	rec := &store.DecisionRecord{}
	at.executeOneCycleDecision(kernel.Decision{Symbol: "ETHUSDT", Action: "close_long"}, ctxNoise, &cycleExecRecorder{record: rec}, false)
	joined := strings.Join(rec.ExecutionLog, "\n")
	for _, want := range []string{
		"[Throttle-Audit]",
		"reason=" + throttleAuditNoiseBandReleased,
		"heldFor=",
		"pnlPct=0.50%",
		"markPrice=3015",
		"entryPrice=3000",
		"stopLoss=2900",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected ExecutionLog to contain %q, got:\n%s", want, joined)
		}
	}

	// Boundary checks: -1.0%, +3.0%, and 90m do NOT emit noise_band_30_90m_released.
	for _, tc := range []struct {
		name   string
		held   time.Duration
		pnlPct float64
	}{
		{"floor_-1.0", 45 * time.Minute, -1.0},
		{"ceil_+3.0", 45 * time.Minute, 3.0},
		{"window_90m", 90 * time.Minute, 0.5},
	} {
		c := throttleContextDetailed("ETHUSDT", "long", tc.held, tc.pnlPct, 3000.0, 3015.0, 2900.0, nil)
		c.Positions[0].UpdateTime = now.Add(-tc.held).UnixMilli()
		if reason, audit := at.tradeThrottleEvaluate(kernel.Decision{Symbol: "ETHUSDT", Action: "close_long"}, c); reason != "" || audit != "" {
			t.Fatalf("case %s expected silent pass, got reason=%q audit=%q", tc.name, reason, audit)
		}
	}

	// (iii) P44 fade -> p44_fade (even inside 30-90m noise band, p44_fade takes priority).
	fadeLC := &store.PositionLifecycle{
		TraderID:          "trader-th1",
		ExchangeID:        "ex-1",
		ExchangeType:      "binance",
		Symbol:            "ADAUSDT",
		Side:              "LONG",
		Origin:            store.LifecycleOriginIntent,
		PlannedEntryPrice: 1.0,
		PlannedQuantity:   100,
		StopLoss:          0.95,
	}
	if err := st.Lifecycle().CreateIntent(fadeLC); err != nil {
		t.Fatalf("CreateIntent fadeLC: %v", err)
	}
	if err := st.Lifecycle().MarkFilled(fadeLC.ID, 10, 1.0, 100, now.Add(-40*time.Minute).UnixMilli(), "ord-ada"); err != nil {
		t.Fatalf("MarkFilled fadeLC: %v", err)
	}
	if err := st.GormDB().Model(&store.PositionLifecycle{}).Where("id = ?", fadeLC.ID).Update("protector_peak_r", 0.50).Error; err != nil {
		t.Fatalf("seed peak R: %v", err)
	}
	ctxFade := throttleContextDetailed("ADAUSDT", "long", 40*time.Minute, 0.2, 1.0, 1.002, 0, nil)
	ctxFade.Positions[0].UpdateTime = now.Add(-40 * time.Minute).UnixMilli()
	if reason, audit := at.tradeThrottleEvaluate(kernel.Decision{Symbol: "ADAUSDT", Action: "close_long"}, ctxFade); reason != "" ||
		!strings.Contains(audit, "reason="+throttleAuditP44Fade) ||
		!strings.Contains(audit, "stopLoss=0.95") {
		t.Fatalf("expected p44_fade audit with stopLoss from lifecycle, got reason=%q audit=%q", reason, audit)
	}

	// (iv) Persistent -1% -> persistent_loss_1pct.
	prevRec := &store.DecisionRecord{
		TraderID:  "trader-th1",
		Timestamp: now.Add(-10 * time.Minute),
		Decisions: []store.DecisionAction{{Action: "close_long", Symbol: "XRPUSDT"}},
	}
	if err := st.Decision().LogDecision(prevRec); err != nil {
		t.Fatalf("LogDecision prevRec: %v", err)
	}
	ctxPersist := throttleContextDetailed("XRPUSDT", "long", 20*time.Minute, -1.0, 2.0, 1.98, 1.90, nil)
	ctxPersist.Positions[0].UpdateTime = now.Add(-20 * time.Minute).UnixMilli()
	if reason, audit := at.tradeThrottleEvaluate(kernel.Decision{Symbol: "XRPUSDT", Action: "close_long"}, ctxPersist); reason != "" ||
		!strings.Contains(audit, "reason="+throttleAuditPersistentLoss1Pct) ||
		!strings.Contains(audit, "pnlPct=-1.00%") ||
		!strings.Contains(audit, "markPrice=1.98") ||
		!strings.Contains(audit, "entryPrice=2") ||
		!strings.Contains(audit, "stopLoss=1.9") {
		t.Fatalf("expected persistent_loss_1pct audit, got reason=%q audit=%q", reason, audit)
	}
}
