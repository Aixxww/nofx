package kernel

import (
	"math"
	"nofx/market"
	"testing"
	"time"
)

func p47f64p(v float64) *float64 { return &v }

func make4hFlowBuckets(evalTime time.Time, count int, eachFlow float64, globalLS, topLSPos float64, lsOffset time.Duration) []P47H1FlowBucket {
	buckets := make([]P47H1FlowBucket, 0, count+1)
	for i := 0; i < count; i++ {
		// Inside (t-4h, t]: evalTime - i*5m for i = 0..count-1 (max 47 -> t - 235m > t - 240m)
		ts := evalTime.Add(-time.Duration(i) * 5 * time.Minute).Unix()
		b := P47H1FlowBucket{
			Ts:           ts,
			NetFlowQuote: p47f64p(eachFlow),
		}
		if i == 0 && lsOffset == 0 {
			b.GlobalLSAccount = p47f64p(globalLS)
			b.TopLSPosition = p47f64p(topLSPos)
		}
		buckets = append(buckets, b)
	}
	if lsOffset > 0 {
		buckets = append(buckets, P47H1FlowBucket{
			Ts:              evalTime.Add(-lsOffset).Unix(),
			GlobalLSAccount: p47f64p(globalLS),
			TopLSPosition:   p47f64p(topLSPos),
		})
	}
	return buckets
}

func makeCompleted1hBars(evalTime time.Time, completedCount int, basePrice, barTR float64, includeForming bool) []market.KlineBar {
	hourFloor := evalTime.UTC().Truncate(time.Hour)
	// Completed bars end at hourFloor, so open times are hourFloor - completedCount*1h .. hourFloor - 1h.
	bars := make([]market.KlineBar, 0, completedCount+1)
	for i := completedCount; i >= 1; i-- {
		openT := hourFloor.Add(-time.Duration(i) * time.Hour)
		bars = append(bars, market.KlineBar{
			Time:   openT.UnixMilli(),
			Open:   basePrice,
			High:   basePrice + barTR/2,
			Low:    basePrice - barTR/2,
			Close:  basePrice,
			Volume: 1000,
		})
	}
	if includeForming {
		// Forming bar at hourFloor (Time + 1h > evalTime when evalTime < hourFloor + 1h):
		// give it an extreme range to prove ComputeCompleted1hATR14 excludes forming bars.
		bars = append(bars, market.KlineBar{
			Time:   hourFloor.UnixMilli(),
			Open:   basePrice,
			High:   basePrice + 999.0,
			Low:    math.Max(0.01, basePrice-999.0),
			Close:  basePrice,
			Volume: 5000,
		})
	}
	return bars
}

func TestEvaluateP47H1LongAndShortTriggersVerbatim(t *testing.T) {
	evalTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	snapAt := evalTime.Add(-2 * time.Minute)

	// LONG: top - global = 1.25 - 0.95 = +0.30, funding = 0.0 (<= 0), 40 buckets > 0
	longSym := P47H1SymbolInput{
		Symbol:       "SOLUSDT",
		SnapshotAt:   snapAt,
		LastPrice:    100.0,
		QuoteVolume:  25_000_000,
		FundingRate:  0.0,
		FundingKnown: true,
		FlowBuckets:  make4hFlowBuckets(evalTime, 40, 10_000, 0.95, 1.25, 0),
		Bars1h:       makeCompleted1hBars(evalTime, 16, 100.0, 2.5, true), // ATR14 = 2.5 -> 1R = 5.0
	}

	// SHORT: global - top = 1.45 - 1.15 = +0.30, funding = +0.0002 (>= 0.0002), 36 buckets < 0
	shortSym := P47H1SymbolInput{
		Symbol:       "DOGEUSDT",
		SnapshotAt:   snapAt,
		LastPrice:    0.40,
		QuoteVolume:  10_000_000,
		FundingRate:  0.0002,
		FundingKnown: true,
		FlowBuckets:  make4hFlowBuckets(evalTime, 36, -5_000, 1.45, 1.15, 0),
		Bars1h:       makeCompleted1hBars(evalTime, 15, 0.40, 0.01, true), // ATR14 = 0.01 -> 1R = 0.02
	}

	out := EvaluateP47H1(P47H1EvalInput{
		EvalTime:             evalTime,
		EnforceHourlyCadence: true,
		Symbols:              []P47H1SymbolInput{longSym, shortSym},
	})
	if out.CycleSuppressed {
		t.Fatalf("unexpected cycle suppression: %s", out.CycleReason)
	}
	if len(out.Candidates) != 2 {
		t.Fatalf("expected 2 H1 candidates, got %d (suppressions=%+v)", len(out.Candidates), out.Suppressions)
	}

	// Tie-break at identical TriggerTime + SnapshotAt is deterministic by Symbol (DOGEUSDT, SOLUSDT).
	doge, sol := out.Candidates[0], out.Candidates[1]
	if doge.Symbol != "DOGEUSDT" || doge.Direction != "short" {
		t.Fatalf("unexpected first candidate: %+v", doge)
	}
	if math.Abs(doge.ATR14_1h-0.01) > 1e-9 || math.Abs(doge.StopDistance-0.02) > 1e-9 || math.Abs(doge.StopLoss-0.42) > 1e-9 {
		t.Fatalf("DOGE short ATR/stop mismatch (forming bar leaked?): atr=%.6f dist=%.6f sl=%.6f", doge.ATR14_1h, doge.StopDistance, doge.StopLoss)
	}

	if sol.Symbol != "SOLUSDT" || sol.Direction != "long" {
		t.Fatalf("unexpected second candidate: %+v", sol)
	}
	if math.Abs(sol.ATR14_1h-2.5) > 1e-9 || math.Abs(sol.StopDistance-5.0) > 1e-9 || math.Abs(sol.StopLoss-95.0) > 1e-9 {
		t.Fatalf("SOL long ATR/stop mismatch: atr=%.6f dist=%.6f sl=%.6f", sol.ATR14_1h, sol.StopDistance, sol.StopLoss)
	}
}

func TestEvaluateP47H1BoundarySuppressions(t *testing.T) {
	evalTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	snapAt := evalTime.Add(-1 * time.Minute)
	bars := makeCompleted1hBars(evalTime, 16, 100.0, 2.0, false)

	// 1. Snapshot stale (> 10m)
	staleSnap := P47H1SymbolInput{
		Symbol: "STALESNAPUSDT", SnapshotAt: evalTime.Add(-10*time.Minute - time.Second),
		LastPrice: 100, QuoteVolume: 20_000_000, FundingRate: -0.0001, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(evalTime, 40, 1000, 0.9, 1.3, 0), Bars1h: bars,
	}
	// 2. Low quote volume (< $10M)
	lowVol := P47H1SymbolInput{
		Symbol: "LOWVOLUSDT", SnapshotAt: snapAt,
		LastPrice: 100, QuoteVolume: 9_999_999, FundingRate: -0.0001, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(evalTime, 40, 1000, 0.9, 1.3, 0), Bars1h: bars,
	}
	// 3. Stale LS (> 2h)
	staleLSBuckets := make4hFlowBuckets(evalTime, 40, 1000, 0.9, 1.3, 2*time.Hour+time.Second)
	// Strip LS from index 0
	staleLSBuckets[0].GlobalLSAccount = nil
	staleLSBuckets[0].TopLSPosition = nil
	staleLS := P47H1SymbolInput{
		Symbol: "STALELSUSDT", SnapshotAt: snapAt,
		LastPrice: 100, QuoteVolume: 20_000_000, FundingRate: -0.0001, FundingKnown: true,
		FlowBuckets: staleLSBuckets, Bars1h: bars,
	}
	// 4. Bucket shortage (35 of 48 present, plus one at exact t-4h boundary which must be excluded by (t-4h, t])
	shortBuckets := make4hFlowBuckets(evalTime, 35, 1000, 0.9, 1.3, 0)
	shortBuckets = append(shortBuckets, P47H1FlowBucket{
		Ts:           evalTime.Add(-4 * time.Hour).Unix(), // exact t-4h must NOT count
		NetFlowQuote: p47f64p(999_999),
	})
	bucketShort := P47H1SymbolInput{
		Symbol: "SHORTBKTUSDT", SnapshotAt: snapAt,
		LastPrice: 100, QuoteVolume: 20_000_000, FundingRate: -0.0001, FundingKnown: true,
		FlowBuckets: shortBuckets, Bars1h: bars,
	}
	// 5. Net flow sign mismatch (LONG LS+funding, but 4h net flow <= 0)
	mismatchFlow := P47H1SymbolInput{
		Symbol: "MISMATCHUSDT", SnapshotAt: snapAt,
		LastPrice: 100, QuoteVolume: 20_000_000, FundingRate: -0.0001, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(evalTime, 40, -100, 0.9, 1.3, 0), Bars1h: bars,
	}
	// 6. Insufficient completed 1h bars (< 15 completed bars)
	noATR := P47H1SymbolInput{
		Symbol: "NOATRUSDT", SnapshotAt: snapAt,
		LastPrice: 100, QuoteVolume: 20_000_000, FundingRate: -0.0001, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(evalTime, 40, 1000, 0.9, 1.3, 0),
		Bars1h:      makeCompleted1hBars(evalTime, 14, 100.0, 2.0, true), // 14 completed + 1 forming -> insufficient!
	}

	out := EvaluateP47H1(P47H1EvalInput{
		EvalTime: evalTime,
		Symbols:  []P47H1SymbolInput{staleSnap, lowVol, staleLS, bucketShort, mismatchFlow, noATR},
	})
	if len(out.Candidates) != 0 {
		t.Fatalf("expected 0 candidates, got %+v", out.Candidates)
	}
	wantReasons := map[string]string{
		"STALESNAPUSDT": ReasonP47H1SnapshotStale,
		"LOWVOLUSDT":    ReasonP47H1LowQuoteVolume,
		"STALELSUSDT":   ReasonP47H1LSMissingOrStale,
		"SHORTBKTUSDT":  ReasonP47H1BucketShortage,
		"MISMATCHUSDT":  ReasonP47H1NetFlowMismatch,
		"NOATRUSDT":     ReasonP47H1ATRUnavailable,
	}
	gotBySym := make(map[string]string, len(out.Suppressions))
	for _, s := range out.Suppressions {
		gotBySym[s.Symbol] = s.Reason
	}
	for sym, want := range wantReasons {
		if gotBySym[sym] != want {
			t.Fatalf("%s suppression reason = %q, want %q (all=%+v)", sym, gotBySym[sym], want, out.Suppressions)
		}
	}
}

func TestEvaluateP47H1Cooldown12hPerSymbolDirectionAndFCFS(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	bars := makeCompleted1hBars(t0.Add(24*time.Hour), 40, 100.0, 2.0, false)

	// Verify FCFS by SnapshotAt (not ranked by LS divergence magnitude!):
	// EARLYUSDT has moderate LS divergence (+0.31) captured at t0 - 4m.
	// HUGEUSDT has huge LS divergence (+1.80) captured later at t0 - 1m.
	early := P47H1SymbolInput{
		Symbol: "ZEARLYUSDT", SnapshotAt: t0.Add(-4 * time.Minute),
		LastPrice: 100, QuoteVolume: 15_000_000, FundingRate: 0, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(t0, 40, 500, 1.00, 1.31, 0), Bars1h: bars,
	}
	huge := P47H1SymbolInput{
		Symbol: "AHUGEUSDT", SnapshotAt: t0.Add(-1 * time.Minute),
		LastPrice: 100, QuoteVolume: 500_000_000, FundingRate: -0.0010, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(t0, 40, 50_000, 0.80, 2.60, 0), Bars1h: bars,
	}
	out0 := EvaluateP47H1(P47H1EvalInput{
		EvalTime: t0,
		Symbols:  []P47H1SymbolInput{huge, early},
	})
	if len(out0.Candidates) != 2 {
		t.Fatalf("expected 2 candidates at t0, got %d", len(out0.Candidates))
	}
	if out0.Candidates[0].Symbol != "ZEARLYUSDT" || out0.Candidates[1].Symbol != "AHUGEUSDT" {
		t.Fatalf("expected strict FCFS ordering (ZEARLYUSDT before AHUGEUSDT), got [%s, %s]",
			out0.Candidates[0].Symbol, out0.Candidates[1].Symbol)
	}

	// At t0 + 11h: same direction LONG on ZEARLYUSDT must be suppressed by 12h cooldown,
	// while SHORT on ZEARLYUSDT is independent and MUST trigger.
	t11 := t0.Add(11 * time.Hour)
	earlyLong11 := early
	earlyLong11.SnapshotAt = t11.Add(-1 * time.Minute)
	earlyLong11.FlowBuckets = make4hFlowBuckets(t11, 40, 500, 1.00, 1.35, 0)
	out11Long := EvaluateP47H1(P47H1EvalInput{
		EvalTime:  t11,
		Symbols:   []P47H1SymbolInput{earlyLong11},
		Cooldowns: out0.NextCooldowns,
	})
	if len(out11Long.Candidates) != 0 || out11Long.ReasonCounts[ReasonP47H1CooldownActive] != 1 {
		t.Fatalf("expected 11h repeat LONG suppressed by cooldown, got cands=%d reasons=%v",
			len(out11Long.Candidates), out11Long.ReasonCounts)
	}

	earlyShort11 := P47H1SymbolInput{
		Symbol: "ZEARLYUSDT", SnapshotAt: t11.Add(-1 * time.Minute),
		LastPrice: 100, QuoteVolume: 15_000_000, FundingRate: 0.0003, FundingKnown: true,
		FlowBuckets: make4hFlowBuckets(t11, 40, -500, 1.50, 1.10, 0), Bars1h: bars,
	}
	out11Short := EvaluateP47H1(P47H1EvalInput{
		EvalTime:  t11,
		Symbols:   []P47H1SymbolInput{earlyShort11},
		Cooldowns: out0.NextCooldowns,
	})
	if len(out11Short.Candidates) != 1 || out11Short.Candidates[0].Direction != "short" {
		t.Fatalf("expected opposite direction SHORT allowed during LONG cooldown, got %+v", out11Short.Candidates)
	}

	// At exact t0 + 12h: LONG cooldown has expired -> re-trigger allowed!
	t12 := t0.Add(12 * time.Hour)
	earlyLong12 := earlyLong11
	earlyLong12.SnapshotAt = t12.Add(-1 * time.Minute)
	earlyLong12.FlowBuckets = make4hFlowBuckets(t12, 40, 500, 1.00, 1.35, 0)
	out12 := EvaluateP47H1(P47H1EvalInput{
		EvalTime:  t12,
		Symbols:   []P47H1SymbolInput{earlyLong12},
		Cooldowns: out0.NextCooldowns,
	})
	if len(out12.Candidates) != 1 {
		t.Fatalf("expected 12h expired cooldown to allow re-trigger, got cands=%d suppressions=%+v",
			len(out12.Candidates), out12.Suppressions)
	}
}

type memCooldownKV struct {
	data map[string]string
}

func (m *memCooldownKV) GetSystemConfig(key string) (string, error) {
	return m.data[key], nil
}
func (m *memCooldownKV) SetSystemConfig(key, value string) error {
	if m.data == nil {
		m.data = make(map[string]string)
	}
	m.data[key] = value
	return nil
}

func TestP47HourlyCadenceAndCooldownKVPersistence(t *testing.T) {
	// Off-hour evaluation suppressed when EnforceHourlyCadence=true
	offHour := time.Date(2026, 12, 10, 12, 25, 0, 0, time.UTC)
	outOff := EvaluateP47H1(P47H1EvalInput{
		EvalTime:             offHour,
		EnforceHourlyCadence: true,
	})
	if !outOff.CycleSuppressed || outOff.CycleReason != ReasonP47H1NotOnHour {
		t.Fatalf("expected off-hour suppression, got %+v", outOff)
	}

	// Same UTC hour already evaluated -> suppressed
	onHour := time.Date(2026, 12, 10, 12, 4, 0, 0, time.UTC)
	outDup := EvaluateP47H1(P47H1EvalInput{
		EvalTime:             onHour,
		EnforceHourlyCadence: true,
		LastEvaluatedHour:    time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	})
	if !outDup.CycleSuppressed || outDup.CycleReason != ReasonP47H1HourAlreadyEvaluated {
		t.Fatalf("expected duplicate-hour suppression, got %+v", outDup)
	}

	// Cooldown KV roundtrip across simulated backend restart
	kv := &memCooldownKV{}
	trig := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	eng1 := &StrategyEngine{}
	eng1.ConfigureP47H1Runtime(func() time.Time { return trig }, true, kv, "trader-p47")
	eng1.RecordP47H1Cooldown("SOLUSDT", "long", trig)

	eng2 := &StrategyEngine{}
	eng2.ConfigureP47H1Runtime(func() time.Time { return trig.Add(time.Hour) }, true, kv, "trader-p47")
	snap := eng2.P47H1CooldownSnapshot()
	if got, ok := snap[P47CooldownKey("SOLUSDT", "long")]; !ok || !got.Equal(trig) {
		t.Fatalf("expected persisted cooldown %s after restart, got %v (ok=%v)", trig, got, ok)
	}
}
