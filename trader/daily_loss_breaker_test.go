package trader

import (
	"encoding/json"
	"errors"
	"math"
	"nofx/kernel"
	"nofx/mcp"
	"nofx/store"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeDailyLossKV struct {
	data   map[string]string
	writes int
}

func newFakeDailyLossKV() *fakeDailyLossKV {
	return &fakeDailyLossKV{data: map[string]string{}}
}

func (f *fakeDailyLossKV) GetSystemConfig(key string) (string, error) {
	return f.data[key], nil
}

func (f *fakeDailyLossKV) SetSystemConfig(key, value string) error {
	f.writes++
	f.data[key] = value
	return nil
}

func breakerAt(kv *fakeDailyLossKV, limit float64, now time.Time) *DailyLossBreaker {
	b := NewDailyLossBreaker("trader-1", limit, kv)
	b.nowFn = func() time.Time { return now }
	return b
}

var dayOne = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

// Disabled (unset/0 or negative) must be a strict no-op: not enabled, never
// blocks, and never touches persistent state.
func TestDailyLossBreakerDisabledIsNoOp(t *testing.T) {
	for _, limit := range []float64{0, -5} {
		kv := newFakeDailyLossKV()
		b := breakerAt(kv, limit, dayOne)
		if b.Enabled() {
			t.Fatalf("limit %v: breaker must be disabled", limit)
		}
		st := b.Evaluate(1000)
		if st.Enabled {
			t.Fatalf("limit %v: Evaluate must report disabled", limit)
		}
		// Even a catastrophic equity drop changes nothing.
		b.Evaluate(1)
		if b.BlocksAction("open_long") || b.BlocksAction("open_short") {
			t.Fatalf("limit %v: disabled breaker must never block opens", limit)
		}
		if kv.writes != 0 {
			t.Fatalf("limit %v: disabled breaker wrote state %d times, want 0", limit, kv.writes)
		}
	}
}

// Breach: loss vs the UTC day-start equity reaching the limit trips the
// latch; opens are blocked while closes/holds stay allowed; the latch holds
// even if equity recovers within the same day.
func TestDailyLossBreakerBreachBlocksOpensOnly(t *testing.T) {
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne) // 5% limit

	st := b.Evaluate(1000) // baseline
	if st.Tripped || st.DayStartEquity != 1000 {
		t.Fatalf("baseline: %+v", st)
	}

	st = b.Evaluate(960) // -4%: below the limit
	if st.Tripped {
		t.Fatalf("4%% loss must not trip a 5%% limit: %+v", st)
	}
	if b.BlocksAction("open_long") {
		t.Fatal("opens must be allowed before the trip")
	}

	st = b.Evaluate(949) // -5.1%: breach
	if !st.Tripped || !st.JustTripped {
		t.Fatalf("5.1%% loss must trip the latch: %+v", st)
	}
	if !b.BlocksAction("open_long") || !b.BlocksAction("open_short") {
		t.Fatal("tripped breaker must block new opens")
	}
	if b.BlocksAction("close_long") || b.BlocksAction("close_short") || b.BlocksAction("hold") {
		t.Fatal("closes and holds must never be blocked")
	}

	// Latch: same-day recovery does not clear the trip.
	st = b.Evaluate(1200)
	if !st.Tripped {
		t.Fatal("trip must latch until the next UTC day")
	}
	if b.Status().LossPct >= 0 {
		t.Fatalf("status should report the recovered (negative) loss pct, got %v", b.Status().LossPct)
	}
}

// Restart safety: a fresh breaker instance over the same store restores the
// day baseline and the latched trip.
func TestDailyLossBreakerPersistsAcrossInstances(t *testing.T) {
	kv := newFakeDailyLossKV()
	b1 := breakerAt(kv, 5, dayOne)
	b1.Evaluate(1000)
	b1.Evaluate(900) // -10%: trip

	key := "daily_loss_breaker:trader-1"
	if !strings.Contains(kv.data[key], `"tripped":true`) {
		t.Fatalf("persisted state missing the trip: %q", kv.data[key])
	}

	b2 := breakerAt(kv, 5, dayOne.Add(2*time.Hour))
	st := b2.Status()
	if !st.Tripped || st.DayStartEquity != 1000 {
		t.Fatalf("restored status = %+v, want tripped with baseline 1000", st)
	}
	if !b2.BlocksAction("open_long") {
		t.Fatal("restored breaker must keep blocking opens")
	}
}

// UTC day rollover: the next day starts from a fresh baseline and the latch
// clears; the new day's first reading becomes the new baseline.
func TestDailyLossBreakerDayRolloverResets(t *testing.T) {
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne)
	b.Evaluate(1000)
	if st := b.Evaluate(900); !st.Tripped {
		t.Fatalf("expected trip on day one: %+v", st)
	}

	nextDay := dayOne.Add(24 * time.Hour)
	b.nowFn = func() time.Time { return nextDay }
	if b.BlocksAction("open_long") {
		t.Fatal("a trip from yesterday must not block today")
	}
	st := b.Evaluate(880)
	if st.Tripped {
		t.Fatalf("new day must start untripped: %+v", st)
	}
	if st.DayStartEquity != 880 || st.Day != "2026-12-07" {
		t.Fatalf("rollover baseline = %+v, want day 2026-12-07 baseline 880", st)
	}
	// And the new day enforces against its own baseline.
	if st := b.Evaluate(830); !st.Tripped { // -5.68% vs 880
		t.Fatalf("new day must enforce its own baseline: %+v", st)
	}
}

// A zero/negative equity reading is "no data": it must not move the baseline
// and must not trip.
func TestDailyLossBreakerIgnoresInvalidEquity(t *testing.T) {
	kv := newFakeDailyLossKV()
	b := breakerAt(kv, 5, dayOne)
	b.Evaluate(0)
	st := b.Evaluate(-50)
	if st.DayStartEquity != 0 || st.Tripped {
		t.Fatalf("invalid readings must not set a baseline or trip: %+v", st)
	}
	st = b.Evaluate(500)
	if st.DayStartEquity != 500 {
		t.Fatalf("first valid reading sets the baseline: %+v", st)
	}
}

// --- P26 M1a: load failure must fail closed, never silently reset ----------

type flakyDailyLossKV struct {
	data   map[string]string
	fail   bool
	writes int
}

func (f *flakyDailyLossKV) GetSystemConfig(key string) (string, error) {
	if f.fail {
		return "", errors.New("database is locked")
	}
	return f.data[key], nil
}

func (f *flakyDailyLossKV) SetSystemConfig(key, value string) error {
	f.writes++
	f.data[key] = value
	return nil
}

func flakyBreakerAt(kv *flakyDailyLossKV, limit float64, now time.Time) *DailyLossBreaker {
	b := NewDailyLossBreaker("trader-1", limit, kv)
	b.nowFn = func() time.Time { return now }
	return b
}

// A stored trip must survive a restart whose first store read fails:
// while the state is unknown the breaker blocks opens (and only opens),
// persists nothing, and once the store recovers the original trip and
// baseline are still in force.
func TestDailyLossBreakerLoadFailureFailsClosed(t *testing.T) {
	kv := &flakyDailyLossKV{data: map[string]string{}}
	b1 := flakyBreakerAt(kv, 5, dayOne)
	b1.Evaluate(1000)
	if st := b1.Evaluate(900); !st.Tripped { // -10%: trip
		t.Fatalf("expected trip: %+v", st)
	}
	key := "daily_loss_breaker:trader-1"
	storedTrip := kv.data[key]
	writesBefore := kv.writes

	// Restart with a failing store.
	kv.fail = true
	b2 := flakyBreakerAt(kv, 5, dayOne.Add(time.Hour))
	if st := b2.Status(); !st.Tripped {
		t.Fatalf("unknown state must fail closed (tripped): %+v", st)
	}
	if !b2.BlocksAction("open_long") || !b2.BlocksAction("open_short") {
		t.Fatal("unknown state must block opens")
	}
	if b2.BlocksAction("close_long") || b2.BlocksAction("close_short") {
		t.Fatal("unknown state must never block closes")
	}
	// Even a huge equity reading folds nothing and persists nothing.
	if st := b2.Evaluate(5000); !st.Tripped {
		t.Fatalf("Evaluate during outage must stay fail-closed: %+v", st)
	}
	if kv.writes != writesBefore {
		t.Fatalf("breaker persisted during outage: writes %d -> %d", writesBefore, kv.writes)
	}
	if kv.data[key] != storedTrip {
		t.Fatalf("stored trip was overwritten during outage:\n got %q\nwant %q", kv.data[key], storedTrip)
	}

	// Store recovers: the original trip and baseline are still in force.
	kv.fail = false
	st := b2.Status()
	if !st.Tripped || st.DayStartEquity != 1000 {
		t.Fatalf("after recovery: %+v, want tripped with baseline 1000", st)
	}
	if st := b2.Evaluate(990); !st.Tripped {
		t.Fatalf("latch must hold after recovery: %+v", st)
	}
}

// A corrupt stored value is also "unknown": fail closed, never reset.
func TestDailyLossBreakerCorruptStateFailsClosed(t *testing.T) {
	kv := &flakyDailyLossKV{data: map[string]string{
		"daily_loss_breaker:trader-1": "{not-json",
	}}
	b := flakyBreakerAt(kv, 5, dayOne)
	if !b.BlocksAction("open_long") {
		t.Fatal("corrupt stored state must fail closed for opens")
	}
	if b.BlocksAction("close_long") {
		t.Fatal("corrupt stored state must not block closes")
	}
	b.Evaluate(1000)
	if kv.writes != 0 {
		t.Fatalf("corrupt state must never be persisted over, writes=%d", kv.writes)
	}
	if kv.data["daily_loss_breaker:trader-1"] != "{not-json" {
		t.Fatal("corrupt stored value must be left untouched")
	}
}

// --- DL-1: transfer-adjusted baseline & tripped+flat AI skip ----------------

type fakeNetTransferProvider struct {
	net   float64
	err   error
	calls int
	last  time.Time
}

func (p *fakeNetTransferProvider) GetDailyNetTransfer(utcDayStart time.Time) (float64, error) {
	p.calls++
	p.last = utcDayStart
	if p.err != nil {
		return 0, p.err
	}
	return p.net, nil
}

// -3% trading loss + 25U withdrawal must NOT trip a 5% breaker, and replaying
// the 2027-01-02 WIN early-morning ledger (VVV +10.47U -> 4 losses -13.58U +
// 25U withdrawal) stays well below 5%.
func TestDailyLossBreakerTransferAdjusted_WithdrawalDoesNotTrip(t *testing.T) {
	kv := newFakeDailyLossKV()
	tp := &fakeNetTransferProvider{net: 0}
	b := breakerAt(kv, 5, dayOne)
	b.SetTransferProvider(tp)

	// Day-start equity 300 USDT.
	if st := b.Evaluate(300); st.Tripped || st.DayStartEquity != 300 {
		t.Fatalf("baseline: %+v", st)
	}

	// -3% trading loss (-9U -> 291U) + 25U withdrawal (netTransfer = -25U -> 266U).
	// Raw equity drop is (300-266)/300 = 11.33%, which previously false-tripped.
	// Transfer-adjusted loss is ((300-25)-266)/max(275,300)*100 = 9/300*100 = 3.0%.
	tp.net = -25
	st := b.Evaluate(266)
	if st.Tripped || b.BlocksAction("open_long") || b.BlocksAction("open_short") {
		t.Fatalf("-3%% trading loss + 25U withdrawal must NOT trip 5%% limit: %+v", st)
	}
	if math.Abs(st.LossPct-3.0) > 1e-9 {
		t.Fatalf("expected transfer-adjusted LossPct = 3.0, got %.6f (status=%+v)", st.LossPct, st)
	}
	if st.NetTransferToday != -25 || st.EffectiveBase != 275 {
		t.Fatalf("unexpected NetTransferToday/EffectiveBase: %+v", st)
	}
	wantDayStart := time.Date(dayOne.Year(), dayOne.Month(), dayOne.Day(), 0, 0, 0, 0, time.UTC)
	if !tp.last.Equal(wantDayStart) {
		t.Fatalf("provider queried with %v, want UTC day start %v", tp.last, wantDayStart)
	}

	// Replay 2027-01-02 WIN ledger: DayStart 308U, VVV +10.47U, four losses
	// -13.58U (net trading -3.11U = -1.01%), plus 25U withdrawal -> 279.89U.
	kvWin := newFakeDailyLossKV()
	tpWin := &fakeNetTransferProvider{net: 0}
	bWin := breakerAt(kvWin, 5, time.Date(2027, 1, 2, 0, 5, 0, 0, time.UTC))
	bWin.SetTransferProvider(tpWin)
	bWin.Evaluate(308.0)
	tpWin.net = -25.0
	stWin := bWin.Evaluate(308.0 + 10.47 - 13.58 - 25.0)
	if stWin.Tripped {
		t.Fatalf("WIN 2027-01-02 ledger replay must not false-trip after 25U withdrawal: %+v", stWin)
	}
	if stWin.LossPct <= 0 || stWin.LossPct >= 5.0 {
		t.Fatalf("expected WIN trading loss ~1.01%% (< 5%%), got %.4f%%", stWin.LossPct)
	}
}

// +30U deposit + -5.2% trading loss MUST trip a 5% breaker even though current
// equity (312.84U) remains higher than raw DayStartEquity (300U).
func TestDailyLossBreakerTransferAdjusted_DepositDoesNotMaskLoss(t *testing.T) {
	kv := newFakeDailyLossKV()
	tp := &fakeNetTransferProvider{net: 0}
	b := breakerAt(kv, 5, dayOne)
	b.SetTransferProvider(tp)

	b.Evaluate(300) // DayStart = 300U

	// +30U deposit => effective baseline = 330U, denom = max(330, 300) = 330U.
	// -5.2% trading loss on 330U = -17.16U => currentEquity = 312.84U (> 300U!).
	tp.net = 30
	st := b.Evaluate(312.84)
	if !st.Tripped || !st.JustTripped {
		t.Fatalf("+30U deposit + -5.2%% trading loss MUST trip 5%% limit: %+v", st)
	}
	if math.Abs(st.LossPct-5.2) > 1e-6 {
		t.Fatalf("expected LossPct = 5.2, got %.6f", st.LossPct)
	}
	if !b.BlocksAction("open_long") || !b.BlocksAction("open_short") {
		t.Fatal("tripped breaker must block opens")
	}
	if b.BlocksAction("close_long") || b.BlocksAction("close_short") {
		t.Fatal("tripped breaker must not block closes")
	}
}

// Income API error falls back to the last cached/persisted net transfer for the
// day; legacy persisted JSON without net_transfer_today loads compatibly; and
// non-Binance/no-provider keeps netTransfer = 0.
func TestDailyLossBreakerTransferErrorFallbackAndLegacyJSONCompat(t *testing.T) {
	kv := newFakeDailyLossKV()
	tp := &fakeNetTransferProvider{net: 0}
	b := breakerAt(kv, 5, dayOne)
	b.SetTransferProvider(tp)

	b.Evaluate(300)
	tp.net = -25
	if st := b.Evaluate(266); st.Tripped || st.NetTransferToday != -25 {
		t.Fatalf("expected cached -25U transfer without trip, got %+v", st)
	}

	// Simulate transient Income API error on subsequent evaluation: must keep
	// NetTransferToday = -25 and NOT false-trip at 266U.
	tp.err = errors.New("binance income 503 service unavailable")
	stErr := b.Evaluate(266)
	if stErr.Tripped || stErr.NetTransferToday != -25 || math.Abs(stErr.LossPct-3.0) > 1e-9 {
		t.Fatalf("API error must fall back to cached -25U net transfer without tripping: %+v", stErr)
	}

	// Simulated process restart while Income API is still failing: persisted
	// NetTransferToday (-25) in KV keeps protecting against a false trip.
	bRestart := breakerAt(kv, 5, dayOne.Add(10*time.Minute))
	bRestart.SetTransferProvider(tp)
	stRestart := bRestart.Evaluate(265) // -3.33% trading loss + 25U withdrawal
	if stRestart.Tripped || stRestart.NetTransferToday != -25 {
		t.Fatalf("restarted breaker during API error must use persisted NetTransferToday=-25: %+v", stRestart)
	}

	// Legacy JSON persisted by pre-DL-1 versions (no "net_transfer_today" key)
	// must unmarshal cleanly with NetTransferToday == 0.
	legacyKV := newFakeDailyLossKV()
	legacyKV.data["daily_loss_breaker:trader-1"] = `{"day":"2026-12-06","day_start_equity":300,"tripped":false,"last_equity":291,"last_loss_pct":3,"updated_at":"2026-12-06T09:00:00Z"}`
	bLegacy := breakerAt(legacyKV, 5, dayOne)
	stLegacy := bLegacy.Status()
	if stLegacy.Tripped || stLegacy.DayStartEquity != 300 || stLegacy.NetTransferToday != 0 || stLegacy.LossPct != 3 {
		t.Fatalf("legacy JSON without net_transfer_today failed to load compatibly: %+v", stLegacy)
	}
	// Without a provider (OKX / Hyperliquid), Evaluate uses netTransfer = 0.
	if stNoProv := bLegacy.Evaluate(284); !stNoProv.Tripped || stNoProv.NetTransferToday != 0 {
		t.Fatalf("no-provider breaker must use netTransfer=0 and trip at -5.33%%: %+v", stNoProv)
	}
	var saved dailyLossState
	if err := json.Unmarshal([]byte(legacyKV.data["daily_loss_breaker:trader-1"]), &saved); err != nil {
		t.Fatalf("unmarshal updated state: %v", err)
	}
	if !saved.Tripped || saved.DayStartEquity != 300 || saved.NetTransferToday != 0 {
		t.Fatalf("unexpected persisted state: %+v", saved)
	}
}

// DL-1 Item 2: in AutoTrader.runCycle, tripped + flat (len(Positions)==0) skips
// AI inference with CycleSkipReason="daily_loss_tripped_flat" and 0 AI calls,
// whereas tripped + 1 open position still invokes AI for close management while
// blocking any new open actions.
func TestAutoTraderRunCycle_DailyLossTrippedFlatSkipsAI_OpenPositionRunsAI(t *testing.T) {
	newTestAT := func(t *testing.T, traderID string, positions []map[string]interface{}, equity float64) (*AutoTrader, *store.Store, *atomic.Int64, *atomic.Int64) {
		t.Helper()
		st, err := store.New(filepath.Join(t.TempDir(), traderID+".db"))
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		ex := newP47MockExchange()
		ex.balance = map[string]interface{}{
			"totalEquity":           equity,
			"totalWalletBalance":    equity,
			"availableBalance":      equity,
			"totalUnrealizedProfit": 0.0,
		}
		ex.positions = positions

		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.SourceType = "static"
		cfg.CoinSource.StaticCoins = []string{"BTCUSDT", "ETHUSDT"}
		cfg.Indicators.EnableQuantData = false
		cfg.Indicators.EnableOIRanking = false
		cfg.Indicators.EnableNetFlowRanking = false
		cfg.Indicators.EnablePriceRanking = false
		cfg.RiskControl.DailyLossLimitPct = 5.0

		dlb := NewDailyLossBreaker(traderID, 5.0, st)
		// Establish 300U baseline earlier in the same UTC day and trip at 280U (-6.67%).
		dlb.Evaluate(300.0)
		if tripSt := dlb.Evaluate(280.0); !tripSt.Tripped {
			t.Fatalf("fixture: expected breaker to trip: %+v", tripSt)
		}

		var aiCalls atomic.Int64
		var closeExecs atomic.Int64

		at := &AutoTrader{
			id:                    traderID,
			name:                  "DL1LoopTest",
			userID:                "user-dl1",
			exchange:              "binance",
			initialBalance:        300.0,
			isRunning:             true,
			config:                AutoTraderConfig{ID: traderID, Name: "DL1LoopTest", MaxDailyLoss: 5.0, ScanInterval: time.Minute, StrategyConfig: &cfg},
			trader:                ex,
			mcpClient:             noopLifecycleAIClient{},
			store:                 st,
			strategyEngine:        kernel.NewStrategyEngine(&cfg),
			dailyLossBreaker:      dlb,
			positionFirstSeenTime: make(map[string]int64),
			peakPnLCache:          make(map[string]float64),
			postExecDelay:         time.Millisecond,
			getFullDecisionFunc: func(ctx *kernel.Context, _ mcp.AIClient, _ *kernel.StrategyEngine, _ string) (*kernel.FullDecision, error) {
				aiCalls.Add(1)
				return &kernel.FullDecision{
					SystemPrompt: "sys",
					UserPrompt:   "usr",
					CoTTrace:     "manage open position while tripped",
					Decisions: []kernel.Decision{
						{Symbol: "BTCUSDT", Action: "close_long", Reasoning: "protect capital"},
						{Symbol: "ETHUSDT", Action: "open_short", Leverage: 5, PositionSizeUSD: 50, StopLoss: 2100, TakeProfit: 1900, Confidence: 85, Reasoning: "try new short"},
					},
				}, nil
			},
			executeDecisionFunc: func(d *kernel.Decision, ar *store.DecisionAction) error {
				if d.Action == "close_long" {
					closeExecs.Add(1)
					return nil
				}
				t.Errorf("unexpected execution of %s %s while breaker tripped", d.Action, d.Symbol)
				return nil
			},
		}
		return at, st, &aiCalls, &closeExecs
	}

	t.Run("tripped_and_flat_skips_AI_and_sets_skip_reason", func(t *testing.T) {
		at, st, aiCalls, _ := newTestAT(t, "dl1-flat", nil, 280.0)
		if err := at.runCycle(); err != nil {
			t.Fatalf("runCycle failed: %v", err)
		}
		if got := aiCalls.Load(); got != 0 {
			t.Fatalf("expected 0 AI calls when tripped and flat, got %d", got)
		}
		recs, err := st.Decision().GetLatestRecords("dl1-flat", 1)
		if err != nil || len(recs) != 1 {
			t.Fatalf("GetLatestRecords: err=%v len=%d", err, len(recs))
		}
		if recs[0].CycleSkipReason != "daily_loss_tripped_flat" {
			t.Fatalf("CycleSkipReason = %q, want %q", recs[0].CycleSkipReason, "daily_loss_tripped_flat")
		}
		if !recs[0].Success {
			t.Fatalf("skipped cycle must be recorded as Success=true: %+v", recs[0])
		}
	})

	t.Run("tripped_with_1_open_position_runs_AI_for_close_and_blocks_open", func(t *testing.T) {
		openPos := []map[string]interface{}{
			{
				"symbol":           "BTCUSDT",
				"side":             "long",
				"entryPrice":       90000.0,
				"markPrice":        89500.0,
				"positionAmt":      0.01,
				"unRealizedProfit": -5.0,
				"liquidationPrice": 80000.0,
				"leverage":         10.0,
				"initialMargin":    90.0,
				"createdTime":      time.Now().Add(-45 * time.Minute).UnixMilli(),
			},
		}
		at, st, aiCalls, closeExecs := newTestAT(t, "dl1-openpos", openPos, 280.0)
		if err := at.runCycle(); err != nil {
			t.Fatalf("runCycle failed: %v", err)
		}
		if got := aiCalls.Load(); got != 1 {
			t.Fatalf("expected 1 AI call when tripped with 1 open position, got %d", got)
		}
		if got := closeExecs.Load(); got != 1 {
			t.Fatalf("expected close_long to execute when tripped with open position, got %d", got)
		}
		recs, err := st.Decision().GetLatestRecords("dl1-openpos", 1)
		if err != nil || len(recs) != 1 {
			t.Fatalf("GetLatestRecords: err=%v len=%d", err, len(recs))
		}
		if recs[0].CycleSkipReason != "" {
			t.Fatalf("CycleSkipReason must be empty when AI ran for open position, got %q", recs[0].CycleSkipReason)
		}
		if !recs[0].Success {
			t.Fatalf("cycle with allowed close + policy-blocked open must succeed: %+v", recs[0])
		}
		if len(recs[0].Decisions) != 2 {
			t.Fatalf("expected 2 recorded decision actions, got %+v", recs[0].Decisions)
		}
		if recs[0].Decisions[0].Action != "close_long" || !recs[0].Decisions[0].Success || recs[0].Decisions[0].Blocked {
			t.Fatalf("close_long must succeed unblocked: %+v", recs[0].Decisions[0])
		}
		if recs[0].Decisions[1].Action != "open_short" || !recs[0].Decisions[1].Blocked || recs[0].Decisions[1].Success {
			t.Fatalf("open_short must be blocked by daily-loss breaker: %+v", recs[0].Decisions[1])
		}
	})
}
