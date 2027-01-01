package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"nofx/kernel"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

type funnelTestRunRepo struct {
	latest  []store.MarketSnapshot
	batches [][]store.MarketSnapshot
}

func (r *funnelTestRunRepo) LatestSnapshots() ([]store.MarketSnapshot, error) { return r.latest, nil }
func (r *funnelTestRunRepo) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
	return r.SnapshotsAsOf(t, 2*time.Hour)
}
func (r *funnelTestRunRepo) SnapshotsAsOf(t time.Time, maxStale time.Duration) ([]store.MarketSnapshot, error) {
	var best []store.MarketSnapshot
	var bestAt time.Time
	for _, b := range r.batches {
		if len(b) == 0 {
			continue
		}
		bt := b[0].CapturedAt
		if bt.After(t) || (maxStale > 0 && t.Sub(bt) > maxStale) {
			continue
		}
		if best == nil || bt.After(bestAt) {
			best = b
			bestAt = bt
		}
	}
	return best, nil
}
func (r *funnelTestRunRepo) LatestPool() ([]store.AI500PoolEntry, error) { return nil, nil }
func (r *funnelTestRunRepo) FlowStatsSince(string, string, time.Time) ([]store.FlowStatsSnapshot, error) {
	return nil, nil
}
func (r *funnelTestRunRepo) FlowStatsWindowBatch(string, []string, time.Time, time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	return nil, nil
}

func makeFunnelPreviewMarketData(sym string, price float64) *market.Data {
	bars15 := make([]market.KlineBar, 26)
	for i := 0; i < 25; i++ {
		vol := 100.0
		if i == 24 {
			vol = 160.0
		}
		bars15[i] = market.KlineBar{
			Open: price * 0.998, High: price * 1.010, Low: price * 0.990, Close: price * 1.003,
			Volume: vol, QuoteVolume: 1_000_000, TakerBuyQuoteVolume: 550_000,
		}
	}
	for k := 16; k <= 20; k++ {
		bars15[k].Low = price * 0.985
	}
	bars15[18].Low = price * 0.975 // 2.5% structural stop
	bars15[25] = market.KlineBar{Open: price, High: price * 1.002, Low: price * 0.998, Close: price, Volume: 100}

	bars1h := make([]market.KlineBar, 50)
	for i := range bars1h {
		bars1h[i] = market.KlineBar{Open: price, High: price * 1.005, Low: price * 0.995, Close: price, Volume: 1000}
	}
	bars4h := make([]market.KlineBar, 26)
	for i := range bars4h {
		bars4h[i] = market.KlineBar{Open: price, High: price * 1.005, Low: price * 0.995, Close: price, Volume: 5000}
	}
	oi1h, oi4h := 0.5, 1.0
	return &market.Data{
		Symbol:           sym,
		CurrentPrice:     price,
		OpenInterest:     &market.OIData{Latest: 200_000, ChangePct1h: &oi1h, ChangePct4h: &oi4h},
		FundingRate:      0.0001,
		FundingRateKnown: true,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"15m": {Timeframe: "15m", Klines: bars15, FullKlines: bars15, ATR14: price * 0.015, EMA20Values: []float64{price * 0.985}, EMA50Values: []float64{price * 0.975}, RSI14Values: []float64{58}},
			"1h":  {Timeframe: "1h", Klines: bars1h, FullKlines: bars1h, ATR14: price * 0.025, EMA20Values: []float64{price * 0.990}, EMA50Values: []float64{price * 0.980}, RSI14Values: []float64{62}},
			"4h":  {Timeframe: "4h", Klines: bars4h, FullKlines: bars4h, ATR14: price * 0.050, EMA20Values: []float64{price * 0.980}, EMA50Values: []float64{price * 0.960}, RSI14Values: []float64{55}},
		},
	}
}

func TestStrategyAI500Funnel_UpdateRoundTripAndTestRunPreview(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-funnel", "funnel@example.com", "pw-funnel-123")
	userCtx := map[string]any{"user_id": "u-funnel"}

	// 1. Create a strategy and verify PUT deep-merge persists explicit false *bool toggles.
	createBody := map[string]any{
		"name":        "AI500 Funnel Strategy",
		"description": "Tests funnel config persistence",
		"config": map[string]any{
			"strategy_type": "ai_trading",
			"language":      "en",
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"source_type":          "ai500",
					"use_ai500":            true,
					"selection_mode":       "funnel",
					"funnel_long_enabled":  true,
					"funnel_short_enabled": true,
					"funnel_regime_gate":   true,
					"funnel_pool_depth":    12,
					"funnel_send_quota":    4,
				},
			},
		},
	}
	code, created := callP24bHandler(t, s.handleCreateStrategy, createBody, userCtx, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create strategy failed: status=%d resp=%v", code, created)
	}
	stratID, _ := created["id"].(string)
	if stratID == "" {
		t.Fatalf("missing strategy id in create response: %v", created)
	}

	// Deep-merge PUT turning funnel_long_enabled=false and funnel_regime_gate=false (short-only ungated).
	updateBody := map[string]any{
		"config": map[string]any{
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"funnel_long_enabled":  false,
					"funnel_short_enabled": true,
					"funnel_regime_gate":   false,
					"funnel_pool_depth":    9,
					"funnel_send_quota":    6,
				},
				"risk_control": map[string]any{
					"min_code_confidence": 75,
				},
			},
		},
	}
	uCode, uResp := callP24bHandler(t, s.handleUpdateStrategy, updateBody, userCtx, gin.Params{{Key: "id", Value: stratID}})
	if uCode != http.StatusOK {
		t.Fatalf("update strategy failed: status=%d", uCode)
	}
	warnBytes, _ := json.Marshal(uResp["warnings"])
	if !strings.Contains(string(warnBytes), "min_code_confidence (75) is inactive in AI500 regime funnel mode") {
		t.Fatalf("expected min_code_confidence inactive warning in funnel mode update response, got %s", string(warnBytes))
	}

	stored, err := s.store.Strategy().Get("u-funnel", stratID)
	if err != nil || stored == nil {
		t.Fatalf("load updated strategy: err=%v stored=%v", err, stored)
	}
	var parsedCfg store.StrategyConfig
	if err := json.Unmarshal([]byte(stored.Config), &parsedCfg); err != nil {
		t.Fatalf("unmarshal stored config: %v", err)
	}
	parsedCfg.NormalizeProductSchema()
	if !parsedCfg.CoinSource.IsAI500FunnelMode() {
		t.Fatalf("expected IsAI500FunnelMode() == true after PUT")
	}
	if parsedCfg.CoinSource.EffectiveFunnelLongEnabled() {
		t.Fatalf("expected funnel_long_enabled=false to persist across deep-merge PUT!")
	}
	if !parsedCfg.CoinSource.EffectiveFunnelShortEnabled() {
		t.Fatalf("expected funnel_short_enabled=true")
	}
	if parsedCfg.CoinSource.EffectiveFunnelRegimeGate() {
		t.Fatalf("expected funnel_regime_gate=false to persist across deep-merge PUT!")
	}
	if parsedCfg.CoinSource.EffectiveFunnelPoolDepth() != 9 {
		t.Fatalf("expected funnel_pool_depth=9, got %d", parsedCfg.CoinSource.EffectiveFunnelPoolDepth())
	}
	if parsedCfg.CoinSource.EffectiveFunnelSendQuota() != 6 {
		t.Fatalf("expected funnel_send_quota=6, got %d", parsedCfg.CoinSource.EffectiveFunnelSendQuota())
	}

	// 2. Test-run preview with selection_mode="funnel" auto-adds 15m/1h/4h, fetches BTCUSDT, and runs Stage 0/1/2.
	evalTime := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	mkSnapBatch := func(ts time.Time, scale float64) []store.MarketSnapshot {
		var rows []store.MarketSnapshot
		for i := 0; i < 6; i++ {
			sym := fmt.Sprintf("TALT%dUSDT", i)
			p := 100.0 * scale
			oi := 150_000.0
			oiv := oi * p
			rows = append(rows, store.MarketSnapshot{
				CapturedAt:      ts,
				Symbol:          sym,
				LastPrice:       p,
				MarkPrice:       p,
				PriceChangePct:  6.0 + float64(i)*4.0, // TALT3..5 top-3 gainers; TALT0..2 in corridor
				QuoteVolume:     20_000_000,
				HighPrice:       p * 1.04,
				LowPrice:        p * 0.90,
				FundingRate:     0.0001,
				OpenInterest:    &oi,
				OpenInterestVal: &oiv,
			})
		}
		return rows
	}
	b4h := mkSnapBatch(evalTime.Add(-4*time.Hour), 0.95)
	b1h := mkSnapBatch(evalTime.Add(-1*time.Hour), 0.99)
	bNow := mkSnapBatch(evalTime, 1.00)
	repo := &funnelTestRunRepo{latest: bNow, batches: [][]store.MarketSnapshot{b4h, b1h, bNow}}

	prevBoard := testRunBoardProvider
	prevNow := testRunNowFunc
	prevFetcher := testRunMarketDataFetcher
	fetchedSyms := map[string]bool{}
	var fetchedTFs []string
	testRunBoardProvider = localdata.NewProviderWithClock(repo, func() time.Time { return evalTime })
	testRunNowFunc = func() time.Time { return evalTime }
	testRunMarketDataFetcher = func(symbol string, timeframes []string, primaryTimeframe string, klineCount int, timeframeCounts map[string]int) (*market.Data, error) {
		fetchedSyms[symbol] = true
		fetchedTFs = append([]string(nil), timeframes...)
		if symbol == "BTCUSDT" {
			return makeFunnelPreviewMarketData("BTCUSDT", 100000.0), nil
		}
		return makeFunnelPreviewMarketData(symbol, 100.0), nil
	}
	t.Cleanup(func() {
		testRunBoardProvider = prevBoard
		testRunNowFunc = prevNow
		testRunMarketDataFetcher = prevFetcher
	})

	previewBody := map[string]any{
		"prompt_variant": "balanced",
		"config": map[string]any{
			"strategy_type": "ai_trading",
			"language":      "en",
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"source_type":          "ai500",
					"use_ai500":            true,
					"selection_mode":       "funnel",
					"funnel_long_enabled":  true,
					"funnel_short_enabled": true,
					"funnel_regime_gate":   true,
				},
				"indicators": map[string]any{
					"klines": map[string]any{
						"primary_timeframe":   "5m",
						"primary_count":       20,
						"selected_timeframes": []string{"5m"},
					},
				},
			},
		},
	}
	trCode, trResp := callP24bHandler(t, s.handleStrategyTestRun, previewBody, userCtx, nil)
	if trCode != http.StatusOK {
		t.Fatalf("funnel test-run failed: status=%d resp=%v", trCode, trResp)
	}
	for _, wantTF := range []string{"15m", "1h", "4h"} {
		found := false
		for _, tf := range fetchedTFs {
			if tf == wantTF {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected funnel test-run to auto-include %s timeframe, got %v", wantTF, fetchedTFs)
		}
	}
	if !fetchedSyms["BTCUSDT"] {
		t.Fatalf("expected funnel test-run to fetch BTCUSDT for 15m flash safety valve")
	}
	candBytes, _ := json.Marshal(trResp["candidates"])
	var previewCands []kernel.CandidateCoin
	if err := json.Unmarshal(candBytes, &previewCands); err != nil || len(previewCands) != 2 {
		t.Fatalf("expected 2 UP-regime Stage 2 survivors in test-run preview, got %s (err=%v)", string(candBytes), err)
	}
	sysPrompt, _ := trResp["system_prompt"].(string)
	userPrompt, _ := trResp["user_prompt"].(string)
	if !strings.Contains(sysPrompt, "AI500 Regime Funnel Board & Archetype Contract") {
		t.Fatalf("expected funnel contract in system_prompt")
	}
	if !strings.Contains(userPrompt, "[patterns: funnel_long] [board: long]") {
		t.Fatalf("expected [patterns: funnel_long] [board: long] in user_prompt:\n%s", userPrompt)
	}
}
