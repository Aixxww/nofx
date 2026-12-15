package kernel

import (
	"encoding/json"
	"math"
	"math/rand"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"path/filepath"
	"testing"
	"time"
)

func TestB1H1AndStandaloneP47_Exact48CausalBucketsBitIdenticalAcrossIntraHourOffsets(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "b1_p47_harmonize.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	md := st.MarketData()
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	preHourSnapAt := evalHour.Add(-2 * time.Minute) // 11:58:00 UTC (<= evalHour)
	oiVal := 18_000_000.0
	oiBase := 180_000.0

	// 1. Seed causal pre-hour snapshot batch (11:58:00) AND an intra-hour poison
	//    batch (12:04:00) with mutated prices/funding to prove both LoadH1UniverseData
	//    and B1H1Evaluator anchor causally to <= evalHour across [HH:00, HH:10).
	if err := md.SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:      preHourSnapAt,
			Symbol:          "SOLUSDT",
			LastPrice:       100.0,
			MarkPrice:       100.0,
			HighPrice:       105.0,
			LowPrice:        95.0,
			QuoteVolume:     45_000_000,
			FundingRate:     -0.0001,
			OpenInterest:    &oiBase,
			OpenInterestVal: &oiVal,
		},
		{
			CapturedAt:      preHourSnapAt,
			Symbol:          "EDGEUSDT",
			LastPrice:       50.0,
			MarkPrice:       50.0,
			HighPrice:       53.0,
			LowPrice:        47.0,
			QuoteVolume:     20_000_000,
			FundingRate:     0.0,
			OpenInterest:    &oiBase,
			OpenInterestVal: &oiVal,
		},
	}); err != nil {
		t.Fatalf("save causal pre-hour snapshots: %v", err)
	}
	if err := md.SaveSnapshots([]store.MarketSnapshot{
		{
			CapturedAt:  evalHour.Add(4 * time.Minute), // 12:04:00 intra-hour batch (> evalHour)
			Symbol:      "SOLUSDT",
			LastPrice:   888.0,
			MarkPrice:   888.0,
			QuoteVolume: 45_000_000,
			FundingRate: 0.02, // positive funding would suppress LONG if leaked!
		},
		{
			CapturedAt:  evalHour.Add(4 * time.Minute),
			Symbol:      "EDGEUSDT",
			LastPrice:   444.0,
			MarkPrice:   444.0,
			QuoteVolume: 20_000_000,
			FundingRate: 0.02,
		},
	}); err != nil {
		t.Fatalf("save intra-hour poison snapshots: %v", err)
	}

	// 2. Seed flow_stats_snapshots:
	//    - SOLUSDT: all 48 closed 5m buckets in [08:00:00 .. 11:55:00] (+10,000 each = +480,000),
	//      plus too-old 07:55:00 (-9,000,000, outside [H-4h, H)) and poison 12:00:00 (-9,000,000, unclosed [12:00, 12:05)).
	//    - EDGEUSDT: exact 36 closed 5m buckets where bucket #1/48 (08:00:00 = +50,000) and
	//      bucket #2/48 (08:05:00 = +40,000) are BOTH required to reach 36/48 buckets and keep
	//      4h net flow positive (+50,000 + 40,000 + 34*(-2,000) = +22,000 > 0)!
	var flowComputed []store.FlowStatsSnapshot
	tooOldTs := evalHour.Add(-4*time.Hour - 5*time.Minute).Unix() // 07:55:00
	nfTooOld := -9_000_000.0
	flowComputed = append(flowComputed,
		store.FlowStatsSnapshot{Exchange: "binance", Symbol: "SOLUSDT", Ts: tooOldTs, NetFlowQuote: &nfTooOld},
		store.FlowStatsSnapshot{Exchange: "binance", Symbol: "EDGEUSDT", Ts: tooOldTs, NetFlowQuote: &nfTooOld},
	)
	for step := 0; step < 48; step++ {
		ts := evalHour.Add(-4 * time.Hour).Add(time.Duration(step) * 5 * time.Minute).Unix()
		nfSol := 10_000.0
		flowComputed = append(flowComputed, store.FlowStatsSnapshot{
			Exchange: "binance", Symbol: "SOLUSDT", Ts: ts, NetFlowQuote: &nfSol,
		})

		switch {
		case step == 0: // 08:00:00 (#1/48)
			nfEdge := 50_000.0
			flowComputed = append(flowComputed, store.FlowStatsSnapshot{
				Exchange: "binance", Symbol: "EDGEUSDT", Ts: ts, NetFlowQuote: &nfEdge,
			})
		case step == 1: // 08:05:00 (#2/48)
			nfEdge := 40_000.0
			flowComputed = append(flowComputed, store.FlowStatsSnapshot{
				Exchange: "binance", Symbol: "EDGEUSDT", Ts: ts, NetFlowQuote: &nfEdge,
			})
		case step >= 14: // 34 buckets [09:10 .. 11:55] -> total 2 + 34 = 36 buckets
			nfEdge := -2_000.0
			flowComputed = append(flowComputed, store.FlowStatsSnapshot{
				Exchange: "binance", Symbol: "EDGEUSDT", Ts: ts, NetFlowQuote: &nfEdge,
			})
		}
	}
	// Poison unclosed [12:00, 12:05) top-of-hour bucket at ts == evalHour.Unix()
	nfPoison := -9_000_000.0
	flowComputed = append(flowComputed,
		store.FlowStatsSnapshot{Exchange: "binance", Symbol: "SOLUSDT", Ts: evalHour.Unix(), NetFlowQuote: &nfPoison},
		store.FlowStatsSnapshot{Exchange: "binance", Symbol: "EDGEUSDT", Ts: evalHour.Unix(), NetFlowQuote: &nfPoison},
	)
	if err := md.SaveFlowStats(flowComputed, store.FlowStatsComputedColumns); err != nil {
		t.Fatalf("save flow computed: %v", err)
	}

	glsValid, tlsValid := 0.90, 1.35   // top - global = +0.45 >= +0.30
	glsPoison, tlsPoison := 2.50, 0.40 // poison LS at ts == evalHour.Unix()
	// Put valid LS at evalHour - 1h55m (10:05:00): <= 2h from 12:00:00, > 2h from 12:08:45 if unanchored!
	lsValidTs := evalHour.Add(-1*time.Hour - 55*time.Minute).Unix()
	if err := md.SaveFlowStats([]store.FlowStatsSnapshot{
		{Exchange: "binance", Symbol: "SOLUSDT", Ts: lsValidTs, GlobalLSAccount: &glsValid, TopLSPosition: &tlsValid},
		{Exchange: "binance", Symbol: "EDGEUSDT", Ts: lsValidTs, GlobalLSAccount: &glsValid, TopLSPosition: &tlsValid},
		{Exchange: "binance", Symbol: "SOLUSDT", Ts: evalHour.Unix(), GlobalLSAccount: &glsPoison, TopLSPosition: &tlsPoison},
		{Exchange: "binance", Symbol: "EDGEUSDT", Ts: evalHour.Unix(), GlobalLSAccount: &glsPoison, TopLSPosition: &tlsPoison},
	}, store.FlowStatsCoreOfficialColumns); err != nil {
		t.Fatalf("save flow official LS: %v", err)
	}

	prov := localdata.NewProvider(md)
	barsSol := makeCustomCompleted1hBars(evalHour, 30, 100.0, 2.5, 2.5)
	barsEdge := makeCustomCompleted1hBars(evalHour, 30, 50.0, 1.0, 1.0)
	b1Ev := NewB1H1Evaluator()

	offsets := []time.Time{
		evalHour,                                       // 12:00:00 UTC
		evalHour.Add(15 * time.Second),                 // 12:00:15 UTC (BucketShadowService tick)
		evalHour.Add(8*time.Minute + 45*time.Second),   // 12:08:45 UTC (late intra-window cycle)
	}

	var baselineB1JSON string
	var baselineTelJSON string
	var baselineP47JSON string

	for idx, evalTime := range offsets {
		// A. B1H1Evaluator via LoadRouteUniverseData
		rData, rErr := prov.LoadRouteUniverseData(evalTime, P47H1MinQuoteVolumeUSD, RouteMaxSnapshotStaleness, localdata.RouteLookbackWindow)
		if rErr != nil {
			t.Fatalf("offset[%d] LoadRouteUniverseData(%s): %v", idx, evalTime.Format(time.RFC3339), rErr)
		}
		rSyms := BuildRouteSymbolInputs(rData)
		for i := range rSyms {
			switch rSyms[i].Symbol {
			case "SOLUSDT":
				rSyms[i].Bars1h = barsSol
			case "EDGEUSDT":
				rSyms[i].Bars1h = barsEdge
			}
		}
		b1Out := b1Ev.Evaluate(RouteEvalInput{
			EvalTime:             evalTime,
			EnforceHourlyCadence: true,
			Symbols:              rSyms,
		})
		if b1Out.CycleSuppressed || !b1Out.Telemetry.ConservationOK || len(b1Out.Signals) != 2 {
			t.Fatalf("offset[%d] (%s) expected 2 B1 signals, got suppressed=%v signals=%+v reasons=%v",
				idx, evalTime.Format(time.RFC3339), b1Out.CycleSuppressed, b1Out.Signals, b1Out.ReasonCounts)
		}

		// Verify TriggerTime preserves wall-clock evalTime while EvalHour is anchored to 12:00:00
		normB1Sigs := make([]RouteSignal, len(b1Out.Signals))
		for i, sig := range b1Out.Signals {
			if !sig.TriggerTime.Equal(evalTime) || !sig.EvalHour.Equal(evalHour) {
				t.Fatalf("offset[%d] TriggerTime=%s EvalHour=%s, want %s & %s",
					idx, sig.TriggerTime, sig.EvalHour, evalTime, evalHour)
			}
			if !sig.SnapshotAt.Equal(preHourSnapAt) {
				t.Fatalf("offset[%d] %s SnapshotAt=%s, want causal %s", idx, sig.Symbol, sig.SnapshotAt, preHourSnapAt)
			}
			normB1Sigs[i] = sig
			normB1Sigs[i].TriggerTime = evalHour // normalize TriggerTime to compare feature/geometry bit-identity
		}

		// B. Standalone P47H1 via StrategyEngine.selectP47H1Candidates (LoadH1UniverseData -> EvaluateP47H1)
		cfg := store.GetDefaultStrategyConfig("en")
		cfg.CoinSource.P47H1Enabled = true
		eng := NewStrategyEngine(&cfg)
		eng.SetBoardProvider(prov)
		eng.ConfigureP47H1Runtime(func() time.Time { return evalTime }, true, nil, "")

		p47Coins, pErr := eng.selectP47H1Candidates()
		if pErr != nil || len(p47Coins) != 2 {
			t.Fatalf("offset[%d] (%s) selectP47H1Candidates expected 2 coins, got %+v err=%v",
				idx, evalTime.Format(time.RFC3339), p47Coins, pErr)
		}

		p47Cands := make([]P47H1Candidate, len(p47Coins))
		for i, coin := range p47Coins {
			if coin.P47H1 == nil {
				t.Fatalf("offset[%d] missing P47H1 metadata on %+v", idx, coin)
			}
			c := *coin.P47H1
			// Populate ATR via the same completed 1h bars as finalizeP47H1Candidates
			var atr float64
			var ok bool
			if c.Symbol == "SOLUSDT" {
				atr, ok = ComputeCompleted1hATR14(barsSol, evalTime)
			} else {
				atr, ok = ComputeCompleted1hATR14(barsEdge, evalTime)
			}
			if !ok {
				t.Fatalf("offset[%d] ComputeCompleted1hATR14 failed for %s", idx, c.Symbol)
			}
			c.ATR14_1h = atr
			c.StopDistance = P47H1StopATRMultiple * atr
			c.StopLoss = c.EntryRefPrice - c.StopDistance
			c.TriggerTime = evalHour // normalize TriggerTime for cross-offset comparison
			p47Cands[i] = c
		}

		// Check exact 48/48 on SOLUSDT (+480,000) and exact 36/48 on EDGEUSDT (+22,000),
		// plus bit-identical match between B1H1Evaluator and standalone P47H1!
		for i := range p47Cands {
			c := p47Cands[i]
			s := normB1Sigs[i]
			if c.Symbol != s.Symbol || c.Direction != s.Direction ||
				math.Float64bits(c.EntryRefPrice) != math.Float64bits(s.EntryRefPrice) ||
				math.Float64bits(c.ATR14_1h) != math.Float64bits(s.ATR14_1h) ||
				math.Float64bits(c.StopDistance) != math.Float64bits(s.StopDistance) ||
				math.Float64bits(c.StopLoss) != math.Float64bits(s.StopLoss) {
				t.Fatalf("offset[%d] B1 vs standalone P47H1 mismatch:\nB1:  %+v\nP47: %+v", idx, s, c)
			}
			switch c.Symbol {
			case "SOLUSDT":
				if c.NetFlowBuckets != 48 || math.Abs(c.NetFlow4hQuote-480_000.0) > 1e-9 {
					t.Fatalf("offset[%d] SOLUSDT expected exact 48/48 buckets (+480000), got buckets=%d sum=%.4f",
						idx, c.NetFlowBuckets, c.NetFlow4hQuote)
				}
			case "EDGEUSDT":
				if c.NetFlowBuckets != 36 || math.Abs(c.NetFlow4hQuote-22_000.0) > 1e-9 {
					t.Fatalf("offset[%d] EDGEUSDT expected exact 36/48 buckets (+22000), got buckets=%d sum=%.4f",
						idx, c.NetFlowBuckets, c.NetFlow4hQuote)
				}
			}
		}

		b1Bytes, _ := json.Marshal(normB1Sigs)
		telBytes, _ := json.Marshal(b1Out.Telemetry)
		p47Bytes, _ := json.Marshal(p47Cands)
		if idx == 0 {
			baselineB1JSON = string(b1Bytes)
			baselineTelJSON = string(telBytes)
			baselineP47JSON = string(p47Bytes)
		} else {
			if string(b1Bytes) != baselineB1JSON {
				t.Fatalf("offset[%d] (%s) B1 signals drifted from HH:00:00!\ngot:  %s\nwant: %s",
					idx, evalTime.Format(time.RFC3339), string(b1Bytes), baselineB1JSON)
			}
			if string(telBytes) != baselineTelJSON {
				t.Fatalf("offset[%d] (%s) B1 telemetry drifted from HH:00:00!\ngot:  %s\nwant: %s",
					idx, evalTime.Format(time.RFC3339), string(telBytes), baselineTelJSON)
			}
			if string(p47Bytes) != baselineP47JSON {
				t.Fatalf("offset[%d] (%s) standalone P47H1 drifted from HH:00:00!\ngot:  %s\nwant: %s",
					idx, evalTime.Format(time.RFC3339), string(p47Bytes), baselineP47JSON)
			}
		}
	}

	// 3. MF-43 Determinism: verify bit-identical IEEE-754 float summation in computeNetFlow4h
	//    and bit-identical ATR14 on shuffled/duplicate Bars1h across 50 random permutations.
	rng := rand.New(rand.NewSource(47))
	altBuckets := make([]P47H1FlowBucket, 48)
	for i := 0; i < 48; i++ {
		ts := evalHour.Add(-4 * time.Hour).Add(time.Duration(i) * 5 * time.Minute).Unix()
		var v float64
		switch i % 3 {
		case 0:
			v = 1e8
		case 1:
			v = -1e8
		default:
			v = 1e-9 // non-associative residual sensitive to summation order!
		}
		val := v
		altBuckets[i] = P47H1FlowBucket{Ts: ts, NetFlowQuote: &val}
	}

	refSum, refCnt := computeNetFlow4h(altBuckets, evalHour.Unix())
	if refCnt != 48 {
		t.Fatalf("expected 48 buckets in float determinism fixture, got %d", refCnt)
	}
	refATR, okATR := ComputeCompleted1hATR14(barsSol, evalHour)
	if !okATR {
		t.Fatalf("expected valid reference ATR14")
	}

	for rep := 0; rep < 50; rep++ {
		permBuckets := append([]P47H1FlowBucket(nil), altBuckets...)
		rng.Shuffle(len(permBuckets), func(i, j int) { permBuckets[i], permBuckets[j] = permBuckets[j], permBuckets[i] })
		gotSum, gotCnt := computeNetFlow4h(permBuckets, evalHour.Unix())
		if gotCnt != 48 || math.Float64bits(gotSum) != math.Float64bits(refSum) {
			t.Fatalf("rep %d: non-deterministic computeNetFlow4h bits=%x want=%x",
				rep, math.Float64bits(gotSum), math.Float64bits(refSum))
		}

		// Prepend a corrupt duplicate bar that must be overwritten by the later valid bar, then shuffle
		// non-duplicate timestamps + append a poison forming bar at evalHour.
		permBars := append([]market.KlineBar(nil), barsSol...)
		rng.Shuffle(len(permBars), func(i, j int) { permBars[i], permBars[j] = permBars[j], permBars[i] })
		dupTarget := barsSol[len(barsSol)-1]
		staleDup := dupTarget
		staleDup.High = 9999.0
		withDupAndForming := append([]market.KlineBar{staleDup}, permBars...)
		// Ensure valid dupTarget comes AFTER staleDup so stable dedup keeps the valid latest row
		for k := 1; k < len(withDupAndForming); k++ {
			if withDupAndForming[k].Time == dupTarget.Time {
				withDupAndForming[k] = dupTarget
			}
		}
		withDupAndForming = append(withDupAndForming, market.KlineBar{
			Time: evalHour.UnixMilli(), Open: 100, High: 1e9, Low: 0.01, Close: 500,
		})
		gotATR, gotOK := ComputeCompleted1hATR14(withDupAndForming, evalHour)
		if !gotOK || math.Float64bits(gotATR) != math.Float64bits(refATR) {
			t.Fatalf("rep %d: non-deterministic ComputeCompleted1hATR14 ok=%v bits=%x want=%x",
				rep, gotOK, math.Float64bits(gotATR), math.Float64bits(refATR))
		}
	}
}
