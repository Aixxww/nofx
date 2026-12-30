package trader

import (
	"encoding/json"
	"nofx/kernel"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestShadowCStarTraderReloadAndDecisionAttribution(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trader_cstar.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	evalHour := now.Truncate(time.Hour)
	// Ensure now is within <=35m of evalHour; if wall-clock minute > 34, anchor to next/synthetic recent evalHour <=30m ago.
	if now.Sub(evalHour) > 30*time.Minute {
		evalHour = now.Add(-20 * time.Minute)
	}

	// Seed market snapshot + AI500 pool entry in store so localdata.Default() returns 1 AI500 candidate.
	oi := 100_000.0
	oiVal := 15_000_000.0
	if err := st.MarketData().SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:      now.Add(-1 * time.Minute),
			Symbol:          "SOLUSDT",
			LastPrice:       150.0,
			PriceChangePct:  10.0,
			QuoteVolume:     120_000_000.0,
			HighPrice:       155.0,
			LowPrice:        135.0,
			MarkPrice:       150.0,
			FundingRate:     0.0001,
			OpenInterest:    &oi,
			OpenInterestVal: &oiVal,
		},
	}); err != nil {
		t.Fatalf("SaveSnapshots: %v", err)
	}
	localdata.Init(st.MarketData())

	// Seed a fresh PRM1 shadow signal in bucket_shadow_signals.
	if err := st.BucketShadow().UpsertSignal(&store.BucketShadowSignal{
		BucketID:      store.BucketIDPosRetestMomentum,
		RuleHash:      "6986ef9abd6c",
		Symbol:        "TIAUSDT",
		Direction:     "long",
		EvalHourUnix:  evalHour.Unix(),
		TriggerTime:   evalHour.Add(2 * time.Minute),
		SnapshotAt:    evalHour,
		EntryRefPrice: 5.00,
		StopDistance:  0.20,
		StopLoss:      4.80,
	}); err != nil {
		t.Fatalf("UpsertSignal: %v", err)
	}

	// Save strategy initially with shadow_supplement_enabled = false, then hot-reload with true.
	stratCfg := store.GetDefaultStrategyConfig("en")
	stratCfg.CoinSource.SourceType = "ai500"
	stratCfg.CoinSource.UseAI500 = true
	stratCfg.CoinSource.AI500Limit = 8
	stratCfg.CoinSource.ShadowSupplementEnabled = false
	strat := &store.Strategy{
		ID:     "strat-cstar",
		UserID: "user-1",
		Name:   "WIN-CStar",
	}
	if err := strat.SetConfig(&stratCfg); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if err := st.Strategy().Create(strat); err != nil {
		t.Fatalf("Create strategy: %v", err)
	}

	initEng := kernel.NewStrategyEngine(&stratCfg)
	initEng.ConfigureShadowSupplement(st.BucketShadow())
	at := &AutoTrader{
		id:     "win-trader",
		name:   "WIN",
		userID: "user-1",
		store:  st,
		config: AutoTraderConfig{
			ID:                "win-trader",
			Name:              "WIN",
			StrategyID:        strat.ID,
			StrategyConfig:    &stratCfg,
			StrategyConfigRaw: strat.Config,
		},
		strategyEngine: initEng,
	}

	// Before enabling: only SOLUSDT from AI500.
	candsOff, err := at.GetCandidateCoins()
	if err != nil {
		t.Fatalf("GetCandidateCoins off: %v", err)
	}
	if len(candsOff) != 1 || candsOff[0].Symbol != "SOLUSDT" {
		t.Fatalf("expected [SOLUSDT] when off, got %+v", candsOff)
	}

	// Enable shadow_supplement_enabled in DB and trigger hot-reload.
	stratCfg.CoinSource.ShadowSupplementEnabled = true
	if err := strat.SetConfig(&stratCfg); err != nil {
		t.Fatalf("SetConfig on: %v", err)
	}
	if err := st.Strategy().Update(strat); err != nil {
		t.Fatalf("Update strategy: %v", err)
	}
	if err := at.reloadStrategyConfigIfChanged(); err != nil {
		t.Fatalf("reloadStrategyConfigIfChanged: %v", err)
	}

	candsOn, err := at.GetCandidateCoins()
	if err != nil {
		t.Fatalf("GetCandidateCoins after hot-reload: %v", err)
	}
	if len(candsOn) != 2 || candsOn[0].Symbol != "SOLUSDT" || candsOn[1].Symbol != "TIAUSDT" {
		t.Fatalf("expected [SOLUSDT TIAUSDT] after hot-reload, got %+v", candsOn)
	}

	// Verify decision_records attribution for surviving + drift-dropped supplement candidates.
	droppedCoin := kernel.CandidateCoin{
		Symbol:  "STRKUSDT",
		Sources: []string{"shadow_supplement"},
		ShadowOrigin: &kernel.ShadowSupplementOrigin{
			BucketID:      store.BucketIDAmpStructureMomentum,
			Direction:     "short",
			EvalHourUnix:  evalHour.Unix(),
			EntryRefPrice: 0.80,
			StopDistance:  0.04,
		},
	}
	initial := []kernel.CandidateCoin{candsOn[0], candsOn[1], droppedCoin}
	rec := &store.DecisionRecord{
		TraderID:         "win-trader",
		CycleNumber:      1,
		CandidateSources: make(map[string][]string),
		CandidateMeta:    make(map[string]store.CandidateMeta),
	}
	for _, c := range initial {
		rec.CandidateCoins = append(rec.CandidateCoins, c.Symbol)
		rec.CandidateSources[c.Symbol] = candidateSourcesForRecord(c)
		if len(c.PatternTags) > 0 || c.BoardSide != "" || c.ShadowOrigin != nil {
			meta := store.CandidateMeta{Tags: c.PatternTags, Side: c.BoardSide}
			applyShadowOriginToCandidateMeta(&meta, c.ShadowOrigin)
			rec.CandidateMeta[c.Symbol] = meta
		}
	}

	ctx := &kernel.Context{
		CandidateCoins: []kernel.CandidateCoin{candsOn[0], candsOn[1]},
		CandidateDrops: map[string]string{
			"STRKUSDT": kernel.ShadowDropReasonStaleOrDrifted,
		},
		MarketDataMap: map[string]*market.Data{
			"SOLUSDT": {Symbol: "SOLUSDT", CurrentPrice: 150.0},
			"TIAUSDT": {Symbol: "TIAUSDT", CurrentPrice: 5.01},
		},
	}
	finalizeRecordCandidates(rec, initial, ctx, false)

	wantTIASrc := []string{"shadow_supplement", "shadow:pos_retest_momentum"}
	if !reflect.DeepEqual(rec.CandidateSources["TIAUSDT"], wantTIASrc) {
		t.Fatalf("TIAUSDT CandidateSources = %v, want %v", rec.CandidateSources["TIAUSDT"], wantTIASrc)
	}
	if !rec.CandidateMeta["TIAUSDT"].Prompt || rec.CandidateMeta["TIAUSDT"].ShadowBucket != store.BucketIDPosRetestMomentum {
		t.Fatalf("unexpected TIAUSDT CandidateMeta: %+v", rec.CandidateMeta["TIAUSDT"])
	}
	if rec.CandidateMeta["STRKUSDT"].Prompt || rec.CandidateMeta["STRKUSDT"].DropReason != kernel.ShadowDropReasonStaleOrDrifted ||
		rec.CandidateMeta["STRKUSDT"].ShadowBucket != store.BucketIDAmpStructureMomentum {
		t.Fatalf("unexpected dropped STRKUSDT CandidateMeta: %+v", rec.CandidateMeta["STRKUSDT"])
	}
	solMetaJSON, _ := json.Marshal(rec.CandidateMeta["SOLUSDT"])
	if strings.Contains(string(solMetaJSON), "shadow_") {
		t.Fatalf("regular candidate SOLUSDT leaked shadow_* attribution: %s", string(solMetaJSON))
	}
}
