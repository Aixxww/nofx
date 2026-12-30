package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestShadowCStarConfigDefaultsAndClamps(t *testing.T) {
	for _, lang := range []string{"en", "zh"} {
		def := GetDefaultStrategyConfig(lang)
		if def.CoinSource.ShadowSupplementEnabled ||
			len(def.CoinSource.ShadowSupplementBuckets) != 0 ||
			def.CoinSource.ShadowSupplementMaxSlots != 0 ||
			def.CoinSource.EnableMicrostructureContext {
			t.Fatalf("default config (%s) must have all Scheme C* flags false/0: %+v", lang, def.CoinSource)
		}
		if got := def.CoinSource.EffectiveShadowSupplementMaxSlots(); got != 0 {
			t.Fatalf("disabled EffectiveShadowSupplementMaxSlots = %d, want 0", got)
		}
		if got := def.CoinSource.EffectiveShadowSupplementBuckets(); got != nil {
			t.Fatalf("disabled EffectiveShadowSupplementBuckets = %v, want nil", got)
		}

		raw, err := json.Marshal(def)
		if err != nil {
			t.Fatalf("marshal default (%s): %v", lang, err)
		}
		s := string(raw)
		for _, forbidden := range []string{
			"shadow_supplement_enabled",
			"shadow_supplement_buckets",
			"shadow_supplement_max_slots",
			"enable_microstructure_context",
		} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("default-off JSON (%s) leaked key %q: %s", lang, forbidden, s)
			}
		}
	}

	// Enabled with empty buckets + max_slots=0 => defaults to [PRM1, ASM1] and 2 slots.
	var cfg StrategyConfig
	rawJSON := `{
		"strategy_type": "ai_trading",
		"language": "en",
		"ai_config": {
			"coin_source": {
				"source_type": "ai500",
				"use_ai500": true,
				"ai500_limit": 8,
				"shadow_supplement_enabled": true,
				"shadow_supplement_max_slots": 0,
				"enable_microstructure_context": true
			},
			"indicators": { "klines": { "primary_timeframe": "15m" } },
			"risk_control": { "max_positions": 2 }
		}
	}`
	if err := json.Unmarshal([]byte(rawJSON), &cfg); err != nil {
		t.Fatalf("unmarshal enabled config: %v", err)
	}
	cfg.ClampLimits()
	if !cfg.CoinSource.ShadowSupplementEnabled || !cfg.CoinSource.EnableMicrostructureContext {
		t.Fatalf("expected flags true after unmarshal+clamp: %+v", cfg.CoinSource)
	}
	if cfg.CoinSource.ShadowSupplementMaxSlots != 0 {
		t.Fatalf("expected raw 0 preserved, got %d", cfg.CoinSource.ShadowSupplementMaxSlots)
	}
	if got := cfg.CoinSource.EffectiveShadowSupplementMaxSlots(); got != 2 {
		t.Fatalf("0 => 2 effective max slots failed: got %d", got)
	}
	wantDefaultBuckets := []string{BucketIDPosRetestMomentum, BucketIDAmpStructureMomentum}
	if got := cfg.CoinSource.EffectiveShadowSupplementBuckets(); !reflect.DeepEqual(got, wantDefaultBuckets) {
		t.Fatalf("default whitelist = %v, want %v", got, wantDefaultBuckets)
	}

	// Clamp negative -> 0, >2 -> 2, explicit 1 -> 1.
	cfg.CoinSource.ShadowSupplementMaxSlots = -3
	cfg.ClampLimits()
	if cfg.CoinSource.ShadowSupplementMaxSlots != 0 {
		t.Fatalf("negative slots clamp = %d, want 0", cfg.CoinSource.ShadowSupplementMaxSlots)
	}
	cfg.CoinSource.ShadowSupplementMaxSlots = 5
	cfg.ClampLimits()
	if cfg.CoinSource.ShadowSupplementMaxSlots != 2 || cfg.CoinSource.EffectiveShadowSupplementMaxSlots() != 2 {
		t.Fatalf(">2 slots clamp = %d (eff %d), want 2", cfg.CoinSource.ShadowSupplementMaxSlots, cfg.CoinSource.EffectiveShadowSupplementMaxSlots())
	}
	cfg.CoinSource.ShadowSupplementMaxSlots = 1
	cfg.CoinSource.ShadowSupplementBuckets = []string{" POS_RETEST_MOMENTUM ", "pos_retest_momentum"}
	cfg.ClampLimits()
	if cfg.CoinSource.EffectiveShadowSupplementMaxSlots() != 1 {
		t.Fatalf("explicit 1 slot = %d, want 1", cfg.CoinSource.EffectiveShadowSupplementMaxSlots())
	}
	if got := cfg.CoinSource.EffectiveShadowSupplementBuckets(); !reflect.DeepEqual(got, []string{BucketIDPosRetestMomentum}) {
		t.Fatalf("custom normalized whitelist = %v, want [pos_retest_momentum]", got)
	}
}

func TestListFreshSignalsSinceReadOnlyAndDecisionMetaRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shadow_cstar.db")
	st, err := New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	bs := st.BucketShadow()
	h0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	h1 := h0.Add(time.Hour)

	seed := []*BucketShadowSignal{
		{
			BucketID:      BucketIDPosRetestMomentum,
			RuleHash:      "6986ef9abd6c",
			Symbol:        "OLDUSDT",
			Direction:     "long",
			EvalHourUnix:  h0.Unix(),
			TriggerTime:   h0.Add(2 * time.Minute),
			SnapshotAt:    h0,
			EntryRefPrice: 10.0,
			StopDistance:  0.5,
			StopLoss:      9.5,
		},
		{
			BucketID:      BucketIDPosRetestMomentum,
			RuleHash:      "6986ef9abd6c",
			Symbol:        "TIAUSDT",
			Direction:     "long",
			EvalHourUnix:  h1.Unix(),
			TriggerTime:   h1.Add(2 * time.Minute),
			SnapshotAt:    h1,
			EntryRefPrice: 5.00,
			StopDistance:  0.15,
			StopLoss:      4.85,
		},
		{
			BucketID:      BucketIDAmpStructureMomentum,
			RuleHash:      "bfbb3fd86dfe",
			Symbol:        "STRKUSDT",
			Direction:     "short",
			EvalHourUnix:  h1.Unix(),
			TriggerTime:   h1.Add(2 * time.Minute),
			SnapshotAt:    h1,
			EntryRefPrice: 0.80,
			StopDistance:  0.04,
			StopLoss:      0.84,
		},
		{
			BucketID:      BucketIDP47H1,
			RuleHash:      "p47hash",
			Symbol:        "NOISEUSDT",
			Direction:     "long",
			EvalHourUnix:  h1.Unix(),
			TriggerTime:   h1.Add(2 * time.Minute),
			SnapshotAt:    h1,
			EntryRefPrice: 1.00,
			StopDistance:  0.05,
			StopLoss:      0.95,
		},
	}
	for _, s := range seed {
		if err := bs.UpsertSignal(s); err != nil {
			t.Fatalf("seed signal %s: %v", s.Symbol, err)
		}
	}

	got, err := bs.ListFreshSignalsSince(
		[]string{BucketIDPosRetestMomentum, BucketIDAmpStructureMomentum},
		h1.Unix(),
	)
	if err != nil {
		t.Fatalf("ListFreshSignalsSince: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
	}
	if got[0].Symbol != "TIAUSDT" || got[0].EntryRefPrice != 5.00 || got[0].StopDistance != 0.15 ||
		got[1].Symbol != "STRKUSDT" || got[1].Direction != "short" || got[1].StopDistance != 0.04 {
		t.Fatalf("unexpected rows from ListFreshSignalsSince: %+v", got)
	}

	// Empty whitelist => empty slice, no error.
	empty, err := bs.ListFreshSignalsSince(nil, h1.Unix())
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty buckets = %+v, err=%v", empty, err)
	}

	// Verify DecisionRecord CandidateSources + CandidateMeta supplement attribution round-trip.
	rec := &DecisionRecord{
		TraderID:       "win-trader",
		CycleNumber:    1,
		CandidateCoins: []string{"BTCUSDT", "TIAUSDT"},
		CandidateSources: map[string][]string{
			"BTCUSDT": {"ai500"},
			"TIAUSDT": {"shadow_supplement", "shadow:pos_retest_momentum"},
		},
		CandidateMeta: map[string]CandidateMeta{
			"BTCUSDT": {Tags: []string{"trend_continuation"}, Side: "long", Prompt: true},
			"TIAUSDT": {
				Prompt:              true,
				ShadowBucket:        BucketIDPosRetestMomentum,
				ShadowDirection:     "long",
				ShadowEvalHourUnix:  h1.Unix(),
				ShadowEntryRefPrice: 5.00,
				ShadowStopDistance:  0.15,
			},
		},
		Success: true,
	}
	if err := st.Decision().LogDecision(rec); err != nil {
		t.Fatalf("LogDecision: %v", err)
	}
	loadedList, err := st.Decision().GetLatestRecords("win-trader", 1)
	if err != nil || len(loadedList) != 1 {
		t.Fatalf("GetLatestRecords: len=%d err=%v", len(loadedList), err)
	}
	loaded := loadedList[0]
	tiaMeta := loaded.CandidateMeta["TIAUSDT"]
	if tiaMeta.ShadowBucket != BucketIDPosRetestMomentum ||
		tiaMeta.ShadowDirection != "long" ||
		tiaMeta.ShadowEvalHourUnix != h1.Unix() ||
		tiaMeta.ShadowEntryRefPrice != 5.00 ||
		tiaMeta.ShadowStopDistance != 0.15 {
		t.Fatalf("supplement CandidateMeta did not round-trip: %+v", tiaMeta)
	}
	// Regular candidate JSON must omit all shadow_* keys.
	btcMetaJSON, _ := json.Marshal(loaded.CandidateMeta["BTCUSDT"])
	if strings.Contains(string(btcMetaJSON), "shadow_") {
		t.Fatalf("regular candidate meta leaked shadow_* keys: %s", string(btcMetaJSON))
	}
}
