package trader

import (
	"strings"
	"testing"

	"nofx/kernel"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
)

func TestFunnelDecisionRecordLogging_MetaAndShadowClosedArms(t *testing.T) {
	initial := []kernel.CandidateCoin{
		{
			Symbol:      "SUIUSDT",
			Sources:     []string{"ai500"},
			PatternTags: []string{localdata.PatternFunnelLong},
			BoardSide:   "long",
			FunnelOrigin: &kernel.FunnelCandidateMeta{
				Regime:       "UP",
				RegimeDetail: "UP(raw=UP,B4=0.72,B1=0.60,M4=+1.80%,M1=+0.45%,N=150)",
				Archetype:    localdata.PatternFunnelLong,
				Stage1Score:  0.76,
			},
		},
		{
			Symbol:      "APTUSDT",
			Sources:     []string{"ai500"},
			PatternTags: []string{localdata.PatternFunnelLong},
			BoardSide:   "long",
			FunnelOrigin: &kernel.FunnelCandidateMeta{
				Regime:       "UP",
				RegimeDetail: "UP(raw=UP,B4=0.72,B1=0.60,M4=+1.80%,M1=+0.45%,N=150)",
				Archetype:    localdata.PatternFunnelLong,
				Stage1Score:  0.68,
			},
		},
	}

	ctx := &kernel.Context{
		CandidateCoins: []kernel.CandidateCoin{initial[0]},
		CandidateDrops: map[string]string{
			"APTUSDT": kernel.FunnelDropL2Volume,
		},
		MarketDataMap: map[string]*market.Data{
			"SUIUSDT": {Symbol: "SUIUSDT", CurrentPrice: 4.2},
		},
		FunnelReport: &localdata.FunnelRoundReport{
			Stage0: localdata.Stage0RegimeResult{
				Regime:       "UP",
				RawRegime:    "UP",
				B4:           0.72,
				B1:           0.60,
				M4:           1.80,
				M1:           0.45,
				Valid4hCount: 150,
			},
			LiveCoins: []localdata.SelectedCoin{
				{Symbol: "SUIUSDT", Score: 0.76, Side: "long", Archetype: localdata.PatternFunnelLong},
				{Symbol: "APTUSDT", Score: 0.68, Side: "long", Archetype: localdata.PatternFunnelLong},
			},
			ShadowLongPool: []localdata.SelectedCoin{
				{Symbol: "SUIUSDT", Score: 0.76, Side: "long"},
			},
			ShadowShortPool: []localdata.SelectedCoin{
				{Symbol: "ARBUSDT", Score: 0.71, Side: "short", Archetype: localdata.PatternShortDowntrend},
			},
			ShadowClosedCoins: []localdata.FunnelShadowClosedCoin{
				{
					Coin: localdata.SelectedCoin{
						Symbol:       "ARBUSDT",
						Score:        0.71,
						Tags:         []string{localdata.PatternShortDowntrend},
						Side:         "short",
						Archetype:    localdata.PatternShortDowntrend,
						Regime:       "UP",
						RegimeDetail: "UP(raw=UP,B4=0.72,B1=0.60,M4=+1.80%,M1=+0.45%,N=150)",
					},
					Reason: "funnel_regime_closed_UP",
				},
			},
		},
		FunnelExemptMinCodeConf: 75,
		FunnelStage2Meta: map[string]kernel.FunnelCandidateMeta{
			"SUIUSDT": {
				Regime:        "UP",
				RegimeDetail:  "UP(raw=UP,B4=0.72,B1=0.60,M4=+1.80%,M1=+0.45%,N=150)",
				Archetype:     localdata.PatternFunnelLong,
				Stage1Score:   0.76,
				Stage2Score:   0.86,
				GateSummary:   "BTC:pass,L1:pass,L2:pass,L3:pass,L4:pass,L5:pass",
				Stage2Pass:    true,
				SellingClimax: true,
			},
			"APTUSDT": {
				Regime:       "UP",
				RegimeDetail: "UP(raw=UP,B4=0.72,B1=0.60,M4=+1.80%,M1=+0.45%,N=150)",
				Archetype:    localdata.PatternFunnelLong,
				Stage1Score:  0.68,
				Stage2Score:  0.68,
				GateSummary:  "BTC:pass,L1:pass,L2:fail,L3:pass,L4:pass,L5:pass",
				Stage2Pass:   false,
				DropReason:   kernel.FunnelDropL2Volume,
			},
		},
	}

	record := &store.DecisionRecord{
		CandidateCoins: []string{"SUIUSDT", "APTUSDT"},
		CandidateMeta: map[string]store.CandidateMeta{
			"SUIUSDT": {Tags: initial[0].PatternTags, Side: "long"},
			"APTUSDT": {Tags: initial[1].PatternTags, Side: "long"},
		},
	}
	finalizeRecordCandidates(record, initial, ctx, true)
	annotateFunnelShadowOnRecord(record, ctx)

	// 1. Only SUIUSDT stays in CandidateCoins (seeded by tracker), NOT rejected APTUSDT or shadow ARBUSDT.
	if len(record.CandidateCoins) != 1 || record.CandidateCoins[0] != "SUIUSDT" {
		t.Fatalf("record.CandidateCoins = %v, want [SUIUSDT]", record.CandidateCoins)
	}
	// 2. SUIUSDT has Prompt=true and Stage 2 score/gates/climax flag.
	suiMeta := record.CandidateMeta["SUIUSDT"]
	if !suiMeta.Prompt || suiMeta.FunnelStage2Score != 0.86 || !strings.Contains(suiMeta.FunnelGates, "L5:pass") || !suiMeta.FunnelShortClimax {
		t.Fatalf("unexpected SUIUSDT meta: %+v", suiMeta)
	}
	// 3. APTUSDT has Prompt=false, DropReason=funnel_s2_l2_volume, and full gate mask.
	aptMeta := record.CandidateMeta["APTUSDT"]
	if aptMeta.Prompt || aptMeta.DropReason != kernel.FunnelDropL2Volume || !strings.Contains(aptMeta.FunnelGates, "L2:fail") {
		t.Fatalf("unexpected APTUSDT meta: %+v", aptMeta)
	}
	// 4. Counter-regime closed short ARBUSDT is recorded in CandidateMeta with Prompt=false.
	arbMeta, ok := record.CandidateMeta["ARBUSDT"]
	if !ok || arbMeta.Prompt || arbMeta.DropReason != "funnel_regime_closed_UP" || arbMeta.FunnelArchetype != localdata.PatternShortDowntrend {
		t.Fatalf("expected counter-regime shadow coin ARBUSDT in CandidateMeta, got ok=%v meta=%+v", ok, arbMeta)
	}
	// 5. ExecutionLog records the [AI500-Funnel] cycle summary + inactive min_code_confidence telemetry.
	if len(record.ExecutionLog) != 1 || !strings.Contains(record.ExecutionLog[0], "[AI500-Funnel]") ||
		!strings.Contains(record.ExecutionLog[0], "code_conf=unscored(min_code_confidence=75_inactive)") {
		t.Fatalf("expected [AI500-Funnel] execution log line with p45 telemetry, got %v", record.ExecutionLog)
	}
}
