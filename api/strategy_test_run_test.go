package api

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

type testRunBoardRepo struct {
	snaps []store.MarketSnapshot
	flow  map[string][]store.FlowStatsSnapshot
}

func (r *testRunBoardRepo) LatestSnapshots() ([]store.MarketSnapshot, error) {
	return r.snaps, nil
}

func (r *testRunBoardRepo) SnapshotsNear(time.Time) ([]store.MarketSnapshot, error) {
	return r.snaps, nil
}

func (r *testRunBoardRepo) LatestPool() ([]store.AI500PoolEntry, error) {
	return nil, nil
}

func (r *testRunBoardRepo) FlowStatsSince(_, symbol string, _ time.Time) ([]store.FlowStatsSnapshot, error) {
	return r.flow[localdata.NormalizeSymbol(symbol)], nil
}

func (r *testRunBoardRepo) FlowStatsWindowBatch(_ string, symbols []string, _, _ time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	out := make(map[string][]store.FlowStatsSnapshot, len(symbols))
	for _, sym := range symbols {
		norm := localdata.NormalizeSymbol(sym)
		if rows, ok := r.flow[norm]; ok {
			out[norm] = rows
		}
	}
	return out, nil
}

func makeCompleted1hData(evalTime time.Time, symbol string, price, barTR float64, include15m bool) *market.Data {
	hourFloor := evalTime.UTC().Truncate(time.Hour)
	bars1h := make([]market.KlineBar, 0, 17)
	for i := 16; i >= 1; i-- {
		openT := hourFloor.Add(-time.Duration(i) * time.Hour)
		bars1h = append(bars1h, market.KlineBar{
			Time:   openT.UnixMilli(),
			Open:   price,
			High:   price + barTR/2,
			Low:    price - barTR/2,
			Close:  price,
			Volume: 1000,
		})
	}
	tfData := map[string]*market.TimeframeSeriesData{
		"1h": {
			Timeframe: "1h",
			Klines:    bars1h,
		},
	}
	if include15m {
		tfData["15m"] = &market.TimeframeSeriesData{
			Timeframe: "15m",
			Klines: []market.KlineBar{
				{
					Time:   hourFloor.Add(-15 * time.Minute).UnixMilli(),
					Open:   price,
					High:   price + barTR/4,
					Low:    price - barTR/4,
					Close:  price,
					Volume: 250,
				},
			},
		}
	}
	return &market.Data{
		Symbol:        symbol,
		CurrentPrice:  price,
		TimeframeData: tfData,
	}
}

func TestStrategyTestRunRendersP47AndMultiRouteATRWithoutMutatingLiveCooldowns(t *testing.T) {
	s := newP24bTestServer(t)
	createP24bUser(t, s, "u-testrun", "testrun@example.com", "pw-testrun-123")

	// Seed pre-existing live trader cooldown keys in system_config; test-run must
	// never read, block on, or mutate them (nil KV store on ephemeral engines).
	const p47LiveKey = "p47_h1_cooldowns:trader-live-1"
	const mrLiveKey = "multi_route_state:trader-live-1"
	p47LivePayload := `{"last_evaluated_hour":1765368000,"cooldowns":{"SOLUSDT|long":1765368000}}`
	mrLivePayload := `{"last_evaluated_hour":1765368000,"bucket_cooldowns":{"p47_h1":{"SOLUSDT|long":1765368000}}}`
	if err := s.store.SetSystemConfig(p47LiveKey, p47LivePayload); err != nil {
		t.Fatalf("seed p47 live cooldown: %v", err)
	}
	if err := s.store.SetSystemConfig(mrLiveKey, mrLivePayload); err != nil {
		t.Fatalf("seed multi-route live cooldown: %v", err)
	}

	// Evaluate at 12:05 UTC with causal 11:58 snapshot and closed [08:00, 11:55]
	// 5m flow buckets (matching production localdata snapshot/flow cadence).
	evalTime := time.Date(2026, 12, 10, 12, 5, 0, 0, time.UTC)
	evalHour := evalTime.Truncate(time.Hour)
	snapAt := evalHour.Add(-2 * time.Minute)
	oiVal := 25_000_000.0
	oiBase := 250_000.0
	flowRows := make([]store.FlowStatsSnapshot, 0, 40)
	for i := 0; i < 40; i++ {
		net := 12_000.0
		row := store.FlowStatsSnapshot{
			Exchange:     "binance",
			Symbol:       "SOLUSDT",
			Ts:           evalHour.Add(-time.Duration(i+1) * 5 * time.Minute).Unix(),
			NetFlowQuote: &net,
		}
		if i == 0 {
			g, top := 0.95, 1.30
			row.GlobalLSAccount = &g
			row.TopLSPosition = &top
		}
		flowRows = append(flowRows, row)
	}

	repo := &testRunBoardRepo{
		snaps: []store.MarketSnapshot{
			{
				CapturedAt:      snapAt,
				Symbol:          "SOLUSDT",
				LastPrice:       100.0,
				MarkPrice:       100.0,
				HighPrice:       103.0,
				LowPrice:        97.0,
				QuoteVolume:     30_000_000,
				FundingRate:     0.0,
				OpenInterest:    &oiBase,
				OpenInterestVal: &oiVal,
			},
		},
		flow: map[string][]store.FlowStatsSnapshot{
			"SOLUSDT": flowRows,
		},
	}

	prevBoard := testRunBoardProvider
	prevNow := testRunNowFunc
	prevFetcher := testRunMarketDataFetcher
	var requestedTimeframes []string
	testRunBoardProvider = localdata.NewProvider(repo)
	testRunNowFunc = func() time.Time { return evalTime }
	testRunMarketDataFetcher = func(symbol string, timeframes []string, primaryTimeframe string, klineCount int, timeframeCounts map[string]int) (*market.Data, error) {
		requestedTimeframes = append([]string(nil), timeframes...)
		return makeCompleted1hData(evalTime, symbol, 100.0, 2.5, true), nil
	}
	t.Cleanup(func() {
		testRunBoardProvider = prevBoard
		testRunNowFunc = prevNow
		testRunMarketDataFetcher = prevFetcher
	})

	// 1. P47 H1 test-run with only ["15m"] configured must auto-append "1h",
	// render real 1h ATR (2.5), 1R StopDistance (5.0), and StopLoss (95.0).
	p47Body := map[string]any{
		"prompt_variant": "balanced",
		"config": map[string]any{
			"strategy_type": "ai_trading",
			"language":      "en",
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"source_type":    "ai500",
					"use_ai500":      true,
					"p47_h1_enabled": true,
				},
				"indicators": map[string]any{
					"klines": map[string]any{
						"primary_timeframe":   "15m",
						"primary_count":       20,
						"selected_timeframes": []string{"15m"},
					},
				},
				"risk_control": map[string]any{
					"max_positions":         4,
					"btc_eth_max_leverage":  10,
					"altcoin_max_leverage":  5,
					"min_position_size":     12,
					"min_confidence":        75,
					"min_risk_reward_ratio": 2.0,
					"p47_exit_mode":         true,
				},
			},
		},
	}

	code, resp := callP24bHandler(t, s.handleStrategyTestRun, p47Body, map[string]any{"user_id": "u-testrun"}, nil)
	if code != http.StatusOK {
		t.Fatalf("P47 test-run failed: status=%d resp=%v", code, resp)
	}
	has1h := false
	for _, tf := range requestedTimeframes {
		if tf == "1h" {
			has1h = true
			break
		}
	}
	if !has1h {
		t.Fatalf("P47 test-run must auto-append 1h timeframe, got %v", requestedTimeframes)
	}

	candBytes, _ := json.Marshal(resp["candidates"])
	var p47Cands []kernel.CandidateCoin
	if err := json.Unmarshal(candBytes, &p47Cands); err != nil || len(p47Cands) != 1 || p47Cands[0].P47H1 == nil {
		t.Fatalf("expected 1 finalized P47H1 candidate, got %s (err=%v)", string(candBytes), err)
	}
	h1 := p47Cands[0].P47H1
	if math.Abs(h1.ATR14_1h-2.5) > 1e-6 || math.Abs(h1.StopDistance-5.0) > 1e-6 || math.Abs(h1.StopLoss-95.0) > 1e-6 {
		t.Fatalf("unexpected P47H1 ATR/1R/SL: atr=%v dist=%v sl=%v", h1.ATR14_1h, h1.StopDistance, h1.StopLoss)
	}
	userPrompt, _ := resp["user_prompt"].(string)
	if !strings.Contains(userPrompt, "atr14_1h (completed bars): 2.5") ||
		!strings.Contains(userPrompt, "locked_stop_loss: 95") ||
		!strings.Contains(userPrompt, "locked_stop_distance (1R = 2.0*ATR14_1h): 5 ") {
		t.Fatalf("P47 user_prompt did not render real ATR/SL/1R geometry:\n%s", userPrompt)
	}

	// 2. Multi-Route test-run must also finalize ATR14_1h, StopDistance, StopLoss.
	requestedTimeframes = nil
	mrBody := map[string]any{
		"prompt_variant": "balanced",
		"config": map[string]any{
			"strategy_type": "ai_trading",
			"language":      "en",
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"source_type":         "static",
					"multi_route_enabled": true,
					"routes": map[string]any{
						"p47_h1": map[string]any{
							"mode":      "live_probation",
							"veto_mode": "pure_veto",
						},
					},
				},
				"indicators": map[string]any{
					"klines": map[string]any{
						"primary_timeframe":   "15m",
						"primary_count":       20,
						"selected_timeframes": []string{"15m"},
					},
				},
				"risk_control": map[string]any{
					"max_positions":         4,
					"btc_eth_max_leverage":  10,
					"altcoin_max_leverage":  5,
					"min_position_size":     12,
					"min_confidence":        75,
					"min_risk_reward_ratio": 2.0,
				},
			},
		},
	}

	code, resp = callP24bHandler(t, s.handleStrategyTestRun, mrBody, map[string]any{"user_id": "u-testrun"}, nil)
	if code != http.StatusOK {
		t.Fatalf("MultiRoute test-run failed: status=%d resp=%v", code, resp)
	}
	candBytes, _ = json.Marshal(resp["candidates"])
	var mrCands []kernel.CandidateCoin
	if err := json.Unmarshal(candBytes, &mrCands); err != nil || len(mrCands) != 1 || mrCands[0].Route == nil {
		t.Fatalf("expected 1 finalized MultiRoute candidate, got %s (err=%v)", string(candBytes), err)
	}
	rt := mrCands[0].Route
	if math.Abs(rt.ATR14_1h-2.5) > 1e-6 || math.Abs(rt.StopDistance-5.0) > 1e-6 || math.Abs(rt.StopLoss-95.0) > 1e-6 {
		t.Fatalf("unexpected MultiRoute ATR/1R/SL: atr=%v dist=%v sl=%v", rt.ATR14_1h, rt.StopDistance, rt.StopLoss)
	}
	mrPrompt, _ := resp["user_prompt"].(string)
	if !strings.Contains(mrPrompt, "atr14_1h: 2.5") ||
		!strings.Contains(mrPrompt, "locked_stop_loss: 95") ||
		!strings.Contains(mrPrompt, "locked_stop_distance (1R = 2.0*ATR14_1h): 5 ") {
		t.Fatalf("MultiRoute user_prompt did not render real ATR/SL/1R geometry:\n%s", mrPrompt)
	}

	// Verify live cooldown keys in system_config were completely untouched and
	// no test-run/empty-trader cooldown keys were written.
	gotP47, err := s.store.GetSystemConfig(p47LiveKey)
	if err != nil || gotP47 != p47LivePayload {
		t.Fatalf("live P47 cooldown mutated: got %q (err=%v), want %q", gotP47, err, p47LivePayload)
	}
	gotMR, err := s.store.GetSystemConfig(mrLiveKey)
	if err != nil || gotMR != mrLivePayload {
		t.Fatalf("live MultiRoute cooldown mutated: got %q (err=%v), want %q", gotMR, err, mrLivePayload)
	}
	for _, unexpectedKey := range []string{"p47_h1_cooldowns:", "multi_route_state:"} {
		if val, _ := s.store.GetSystemConfig(unexpectedKey); val != "" {
			t.Fatalf("test-run wrote unexpected system_config key %q = %q", unexpectedKey, val)
		}
	}

	// 3. Also verify ClampLimits runs in handlePreviewPrompt and handleEstimateTokens.
	code, estResp := callP24bHandler(t, s.handleEstimateTokens, map[string]any{
		"config": map[string]any{
			"strategy_type": "ai_trading",
			"language":      "en",
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"source_type":      "hyper_main",
					"use_hyper_main":   true,
					"hyper_main_limit": 80,
				},
				"risk_control": map[string]any{
					"max_positions": 0,
				},
			},
		},
	}, nil, nil)
	if code != http.StatusOK || estResp["total"] == nil {
		t.Fatalf("handleEstimateTokens failed: status=%d resp=%v", code, estResp)
	}

	code, prevResp := callP24bHandler(t, s.handlePreviewPrompt, map[string]any{
		"config": map[string]any{
			"strategy_type": "ai_trading",
			"language":      "en",
			"ai_config": map[string]any{
				"coin_source": map[string]any{
					"source_type":      "hyper_main",
					"use_hyper_main":   true,
					"hyper_main_limit": 80,
				},
				"risk_control": map[string]any{
					"max_positions":        99,
					"btc_eth_max_leverage": 999,
				},
			},
		},
	}, map[string]any{"user_id": "u-testrun"}, nil)
	if code != http.StatusOK {
		t.Fatalf("handlePreviewPrompt failed: status=%d resp=%v", code, prevResp)
	}
	summary, _ := prevResp["config_summary"].(map[string]any)
	if summary["max_positions"] != float64(store.MaxPositions) || summary["btc_eth_leverage"] != float64(store.MaxBTCETHLeverage) {
		t.Fatalf("handlePreviewPrompt did not clamp config: summary=%v", summary)
	}
}
