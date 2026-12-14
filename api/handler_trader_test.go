package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nofx/auth"
	"nofx/manager"
	"nofx/store"
)

func TestValidateTraderLeverageRangeMatchesManualLimits(t *testing.T) {
	if msg, code := validateTraderLeverageRange(125, 125); msg != "" || code != "" {
		t.Fatalf("expected 125/125 leverage to be accepted, got msg=%q code=%q", msg, code)
	}

	if msg, code := validateTraderLeverageRange(126, 125); msg == "" || code != "trader.create.invalid_btc_eth_leverage" {
		t.Fatalf("expected BTC/ETH leverage > 125 to be rejected, got msg=%q code=%q", msg, code)
	}

	if msg, code := validateTraderLeverageRange(125, 126); msg == "" || code != "trader.create.invalid_altcoin_leverage" {
		t.Fatalf("expected altcoin leverage > 125 to be rejected, got msg=%q code=%q", msg, code)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpdateTrader_PreservesOmittedMaxDailyLossAndDoesNotDoubleStart(t *testing.T) {
	securityJWTSecret(t)

	// Stub outbound OKX HTTP calls on http.DefaultTransport so OKXTrader +
	// AutoTrader.Run() run 100% offline and deterministically without sleeps.
	origTransport := http.DefaultTransport
	var balanceCalls atomic.Int32
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"code":"0","msg":"","data":[]}`
		switch r.URL.Path {
		case "/api/v5/account/config":
			body = `{"code":"0","msg":"","data":[{"posMode":"long_short_mode","acctLv":"2"}]}`
		case "/api/v5/account/balance":
			balanceCalls.Add(1)
			body = `{"code":"0","msg":"","data":[{"totalEq":"1000","details":[{"ccy":"USDT","eq":"1000","availEq":"1000","availBal":"1000","upl":"0"}]}]}`
		case "/api/v5/account/positions":
			body = `{"code":"0","msg":"","data":[]}`
		case "/api/v5/trade/orders-history", "/api/v5/trade/fills":
			body = `{"code":"0","msg":"","data":[]}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	t.Cleanup(func() {
		http.DefaultTransport = origTransport
	})

	st := securityStore(t)
	const userID = "trader-owner"
	if err := st.User().Create(&store.User{
		ID:           userID,
		Email:        "owner@example.test",
		PasswordHash: "hashed",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := auth.GenerateJWT(userID, "owner@example.test", 0)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}

	if err := st.AIModel().Create(userID, "model-1", "OpenAI", "openai", true, "test-key", ""); err != nil {
		t.Fatalf("create AIModel: %v", err)
	}
	exchangeID, err := st.Exchange().Create(userID, "okx", "OKX Main", true, "okx-key", "okx-secret", "okx-pass", false, "", false, false, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatalf("create Exchange: %v", err)
	}

	// Static empty coin list lets runCycle() complete its initial pass cleanly
	// without invoking any external LLM endpoint.
	stratCfg := store.StrategyConfig{
		StrategyType: "ai_trading",
		Language:     "en",
	}
	stratCfg.CoinSource.SourceType = "static"
	stratCfg.CoinSource.StaticCoins = []string{}
	stratCfg.RiskControl.MaxPositions = 3
	stratCfg.RiskControl.BTCETHMaxLeverage = 10
	stratCfg.RiskControl.AltcoinMaxLeverage = 5
	stratCfg.RiskControl.MinConfidence = 75
	stratCfg.RiskControl.MinRiskRewardRatio = 3.0
	stratJSON, err := json.Marshal(stratCfg)
	if err != nil {
		t.Fatalf("marshal strategy: %v", err)
	}
	if err := st.Strategy().Create(&store.Strategy{
		ID:       "strat-1",
		UserID:   userID,
		Name:     "Offline Strategy",
		IsActive: true,
		Config:   string(stratJSON),
	}); err != nil {
		t.Fatalf("create strategy: %v", err)
	}

	tm := manager.NewTraderManager()
	t.Cleanup(func() { tm.StopAll() })
	s := NewServer(tm, st, nil, 0)

	// 1. Verify POST /api/traders defaults ShowInCompetition to false when omitted.
	createW := securityRequest(s.router, http.MethodPost, "/api/traders", `{
		"name": "Alpha Bot",
		"ai_model_id": "model-1",
		"exchange_id": "`+exchangeID+`",
		"strategy_id": "strat-1",
		"scan_interval_minutes": 15,
		"custom_prompt": "keep-this-custom-prompt",
		"override_base_prompt": true,
		"max_daily_loss": 6.5
	}`, token)
	if createW.Code != http.StatusCreated {
		t.Fatalf("POST /api/traders status = %d, body = %s", createW.Code, createW.Body.String())
	}
	var createdResp struct {
		TraderID string `json:"trader_id"`
	}
	if err := json.Unmarshal(createW.Body.Bytes(), &createdResp); err != nil || createdResp.TraderID == "" {
		t.Fatalf("decode create response: %v body=%s", err, createW.Body.String())
	}
	traderID := createdResp.TraderID

	storedBefore, err := st.Trader().GetByID(traderID)
	if err != nil {
		t.Fatalf("GetByID after create: %v", err)
	}
	if storedBefore.ShowInCompetition {
		t.Fatalf("expected ShowInCompetition default false on created trader, got true")
	}
	if storedBefore.MaxDailyLoss != 6.5 {
		t.Fatalf("expected MaxDailyLoss=6.5 after create, got %v", storedBefore.MaxDailyLoss)
	}

	// 2. Start the trader so it is actively running before PUT /api/traders/:id.
	startW := securityRequest(s.router, http.MethodPost, "/api/traders/"+traderID+"/start?force=true", `{}`, token)
	if startW.Code != http.StatusOK {
		t.Fatalf("POST /api/traders/%s/start status = %d, body = %s", traderID, startW.Code, startW.Body.String())
	}

	origRuntime, err := tm.GetTrader(traderID)
	if err != nil {
		t.Fatalf("GetTrader after start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if running, _ := origRuntime.GetStatus()["is_running"].(bool); running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if running, _ := origRuntime.GetStatus()["is_running"].(bool); !running {
		t.Fatalf("expected trader %s to be running before update", traderID)
	}

	// 3. Reject empty-string name when explicitly provided.
	badNameW := securityRequest(s.router, http.MethodPut, "/api/traders/"+traderID, `{"name":"   "}`, token)
	if badNameW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for whitespace-only name, got %d (%s)", badNameW.Code, badNameW.Body.String())
	}

	// 4. Send a partial PUT matching api/server.go:263 ("Only include fields you want to change"),
	// omitting name, ai_model_id, exchange_id, max_daily_loss, custom_prompt, override_base_prompt.
	callsBeforeUpdate := balanceCalls.Load()
	updateW := securityRequest(s.router, http.MethodPut, "/api/traders/"+traderID, `{"scan_interval_minutes": 10}`, token)
	if updateW.Code != http.StatusOK {
		t.Fatalf("partial PUT /api/traders/%s status = %d, body = %s", traderID, updateW.Code, updateW.Body.String())
	}
	var updateResp struct {
		TraderID   string `json:"trader_id"`
		TraderName string `json:"trader_name"`
		AIModel    string `json:"ai_model"`
		IsRunning  bool   `json:"is_running"`
	}
	if err := json.Unmarshal(updateW.Body.Bytes(), &updateResp); err != nil {
		t.Fatalf("decode update response: %v", err)
	}
	if !updateResp.IsRunning || updateResp.TraderName != "Alpha Bot" || updateResp.AIModel != "model-1" {
		t.Fatalf("unexpected update response: %+v", updateResp)
	}

	storedAfter, err := st.Trader().GetByID(traderID)
	if err != nil {
		t.Fatalf("GetByID after partial PUT: %v", err)
	}
	if storedAfter.MaxDailyLoss != 6.5 {
		t.Fatalf("partial PUT wiped MaxDailyLoss: got %v, want 6.5", storedAfter.MaxDailyLoss)
	}
	if storedAfter.CustomPrompt != "keep-this-custom-prompt" || !storedAfter.OverrideBasePrompt {
		t.Fatalf("partial PUT wiped prompt fields: custom_prompt=%q override=%v", storedAfter.CustomPrompt, storedAfter.OverrideBasePrompt)
	}
	if storedAfter.ScanIntervalMinutes != 10 {
		t.Fatalf("ScanIntervalMinutes = %d, want 10", storedAfter.ScanIntervalMinutes)
	}
	if storedAfter.ShowInCompetition {
		t.Fatalf("partial PUT flipped ShowInCompetition to true")
	}

	// Wait briefly for the single auto-started Run() goroutine to enter its loop.
	reloadedRuntime, err := tm.GetTrader(traderID)
	if err != nil {
		t.Fatalf("GetTrader after update: %v", err)
	}
	if reloadedRuntime == origRuntime {
		t.Fatalf("expected reloaded AutoTrader instance after update")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if running, _ := reloadedRuntime.GetStatus()["is_running"].(bool); running && balanceCalls.Load() > callsBeforeUpdate {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if running, _ := reloadedRuntime.GetStatus()["is_running"].(bool); !running {
		t.Fatalf("expected reloaded trader %s to be running after update", traderID)
	}

	// Prove Run() was NOT started twice: under the old double-Run() bug, the
	// second Run() overwrote at.stopMonitorCh, causing Stop() to deadlock
	// forever waiting on Goroutine #1's monitorWg (and triggering a data race
	// under -race). Stop() must return promptly and cleanly.
	stopDone := make(chan struct{})
	go func() {
		reloadedRuntime.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("reloadedRuntime.Stop() hung — duplicate Run() goroutine leaked!")
	}

	// 5. Explicit max_daily_loss: 0 must still allow intentional disabling.
	if err := st.Trader().UpdateStatus(userID, traderID, false); err != nil {
		t.Fatalf("UpdateStatus false: %v", err)
	}
	zeroReq := httptest.NewRequest(http.MethodPut, "/api/traders/"+traderID, bytes.NewBufferString(`{"max_daily_loss": 0}`))
	zeroReq.Header.Set("Content-Type", "application/json")
	zeroReq.Header.Set("Authorization", "Bearer "+token)
	zeroW := httptest.NewRecorder()
	s.router.ServeHTTP(zeroW, zeroReq)
	if zeroW.Code != http.StatusOK {
		t.Fatalf("explicit zero max_daily_loss PUT status = %d, body = %s", zeroW.Code, zeroW.Body.String())
	}
	storedZero, err := st.Trader().GetByID(traderID)
	if err != nil {
		t.Fatalf("GetByID after zero PUT: %v", err)
	}
	if storedZero.MaxDailyLoss != 0 {
		t.Fatalf("explicit max_daily_loss=0 was not saved: got %v", storedZero.MaxDailyLoss)
	}
}
