package localdata

import (
	"math"
	"testing"
	"time"

	"nofx/store"
)

func snap(symbol string, price, changePct, quoteVol, high, low float64) SymbolSnapshot {
	return SymbolSnapshot{
		Symbol: symbol, LastPrice: price, PriceChangePct: changePct,
		QuoteVolume: quoteVol, HighPrice: high, LowPrice: low,
		CapturedAt: time.Now(),
	}
}

func TestScoreSnapshotsRankingAndEligibility(t *testing.T) {
	cfg := DefaultScoreConfig
	cfg.PoolSize = 10
	universe := []SymbolSnapshot{
		// Strong on every factor: most liquid, best momentum, wide range.
		snap("AAAUSDT", 100, 20, 900_000_000, 110, 90),
		// Middle of the pack everywhere.
		snap("BBBUSDT", 50, 5, 100_000_000, 52, 48),
		// Weakest: negative momentum, least liquid, tight range.
		snap("CCCUSDT", 10, -8, 10_000_000, 10.2, 9.8),
		// Below the liquidity floor: excluded despite huge momentum.
		snap("DUSTUSDT", 1, 90, 1_000_000, 1.5, 0.5),
		// Zero price: excluded.
		snap("DEADUSDT", 0, 50, 500_000_000, 0, 0),
	}
	scored := ScoreSnapshots(universe, nil, nil, cfg)
	if len(scored) != 3 {
		t.Fatalf("scored %d coins, want 3 (DUST below floor, DEAD priceless): %+v", len(scored), scored)
	}
	if scored[0].Symbol != "AAAUSDT" || scored[2].Symbol != "CCCUSDT" {
		t.Fatalf("unexpected ranking: %+v", scored)
	}
	for _, c := range scored {
		if c.Score <= 0 || c.Score > 100 {
			t.Fatalf("score out of range for %s: %v", c.Symbol, c.Score)
		}
	}
	if !(scored[0].Score > scored[1].Score && scored[1].Score > scored[2].Score) {
		t.Fatalf("scores not strictly ordered: %+v", scored)
	}
}

func TestScoreSnapshotsDeterministic(t *testing.T) {
	cfg := DefaultScoreConfig
	universe := []SymbolSnapshot{
		snap("BBBUSDT", 50, 5, 100_000_000, 52, 48),
		snap("AAAUSDT", 100, 20, 900_000_000, 110, 90),
		snap("CCCUSDT", 10, -8, 10_000_000, 10.2, 9.8),
	}
	first := ScoreSnapshots(universe, nil, nil, cfg)
	// Reversed input order must not change the output.
	reversed := []SymbolSnapshot{universe[2], universe[1], universe[0]}
	second := ScoreSnapshots(reversed, nil, nil, cfg)
	if len(first) != len(second) {
		t.Fatalf("length mismatch: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("nondeterministic at %d: %+v vs %+v", i, first[i], second[i])
		}
	}
}

func TestScoreSnapshotsOptionalFactorsRenormalize(t *testing.T) {
	cfg := DefaultScoreConfig
	universe := []SymbolSnapshot{
		snap("AAAUSDT", 100, 20, 900_000_000, 110, 90),
		snap("BBBUSDT", 50, 5, 100_000_000, 52, 48),
		snap("CCCUSDT", 10, -8, 10_000_000, 10.2, 9.8),
	}
	base := ScoreSnapshots(universe, nil, nil, cfg)
	baseScore := map[string]float64{}
	for _, c := range base {
		baseScore[c.Symbol] = c.Score
	}

	// Give only the weakest coin a huge OI surge. Its score must rise
	// (the factor has real effect) but stay last (its weight is bounded),
	// and the untouched middle coin's score must be bit-identical: a
	// missing optional factor renormalizes away instead of penalizing.
	withOI := ScoreSnapshots(universe, nil, map[string]float64{"CCCUSDT": 500.0}, cfg)
	if len(withOI) != 3 || withOI[2].Symbol != "CCCUSDT" {
		t.Fatalf("OI surge must not catapult the weakest coin: %+v", withOI)
	}
	got := map[string]float64{}
	for _, c := range withOI {
		got[c.Symbol] = c.Score
	}
	if got["CCCUSDT"] <= baseScore["CCCUSDT"] {
		t.Fatalf("OI factor had no effect on CCC: %v -> %v", baseScore["CCCUSDT"], got["CCCUSDT"])
	}
	if got["BBBUSDT"] != baseScore["BBBUSDT"] {
		t.Fatalf("unaffected BBB score changed: %v -> %v", baseScore["BBBUSDT"], got["BBBUSDT"])
	}
	if got["AAAUSDT"] != baseScore["AAAUSDT"] {
		t.Fatalf("unaffected AAA score changed: %v -> %v", baseScore["AAAUSDT"], got["AAAUSDT"])
	}
}

// TestDefaultScoreWeightsPinned locks the 2026-12-06 rebalanced weights
// (AI500-LIVE-EVAL-20261206) so an accidental edit cannot silently revert
// to the pre-evaluation board.
func TestDefaultScoreWeightsPinned(t *testing.T) {
	want := ScoreWeights{
		Liquidity:   0.10,
		Momentum24h: 0.35,
		Momentum1h:  0.10,
		OIDelta1h:   0.30,
		Volatility:  0.05,
	}
	if DefaultScoreWeights != want {
		t.Fatalf("DefaultScoreWeights = %+v, want %+v", DefaultScoreWeights, want)
	}
}

// TestScoreSnapshotsRebalanceFlipsRanking proves the 2026-12-06 weight
// rebalance moves the board in the intended direction: under the old
// weights a hyper-liquid, low-momentum coin outranks a high-momentum /
// high-OI-growth coin; under the shipped weights the order flips.
func TestScoreSnapshotsRebalanceFlipsRanking(t *testing.T) {
	universe := []SymbolSnapshot{
		// Most liquid by far, but only +2% on the day and a mid range.
		snap("WHALEUSDT", 100, 2, 900_000_000, 103, 97),
		// Barely above the $5M gate, but +30% momentum and +50% OI growth.
		snap("MOMUSDT", 10, 30, 6_000_000, 10.25, 9.75),
		// Fillers so the cross-sectional percentiles are meaningful.
		snap("FILL1USDT", 50, 4, 100_000_000, 52.5, 47.5),
		snap("FILL2USDT", 20, -2, 50_000_000, 20.8, 19.2),
	}
	oiDelta := map[string]float64{"MOMUSDT": 50, "FILL1USDT": 5, "FILL2USDT": -10}

	rankOf := func(scored []ScoredCoin, symbol string) int {
		for i, c := range scored {
			if c.Symbol == symbol {
				return i
			}
		}
		return -1
	}

	oldCfg := DefaultScoreConfig
	oldCfg.Weights = ScoreWeights{
		Liquidity: 0.30, Momentum24h: 0.25, Momentum1h: 0.10,
		OIDelta1h: 0.20, Volatility: 0.15,
	}
	oldBoard := ScoreSnapshots(universe, nil, oiDelta, oldCfg)
	if !(rankOf(oldBoard, "WHALEUSDT") < rankOf(oldBoard, "MOMUSDT")) {
		t.Fatalf("old weights should rank WHALE above MOM: %+v", oldBoard)
	}

	newBoard := ScoreSnapshots(universe, nil, oiDelta, DefaultScoreConfig)
	if !(rankOf(newBoard, "MOMUSDT") < rankOf(newBoard, "WHALEUSDT")) {
		t.Fatalf("rebalanced weights should rank MOM above WHALE: %+v", newBoard)
	}
}

func TestScoreSnapshotsPoolTruncation(t *testing.T) {
	cfg := DefaultScoreConfig
	cfg.PoolSize = 2
	universe := []SymbolSnapshot{
		snap("AAAUSDT", 100, 20, 900_000_000, 110, 90),
		snap("BBBUSDT", 50, 5, 100_000_000, 52, 48),
		snap("CCCUSDT", 10, -8, 10_000_000, 10.2, 9.8),
	}
	scored := ScoreSnapshots(universe, nil, nil, cfg)
	if len(scored) != 2 || scored[0].Symbol != "AAAUSDT" || scored[1].Symbol != "BBBUSDT" {
		t.Fatalf("pool truncation wrong: %+v", scored)
	}
}

func TestDeriveRoundDeltasRejects4hOutageGapAndWeightedScoreNeutralOnNilOI(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)

	// 1. deriveRoundDeltas must reject a 4h outage gap (> 90m) rather than
	// mislabeling a 4h move as "1h", while accepting [30m, 90m].
	prev4h := []store.MarketSnapshot{batchRow(t0, "BTCUSDT", 100, 0, 1000)}
	round := []store.MarketSnapshot{batchRow(t0.Add(4*time.Hour), "BTCUSDT", 120, 20, 1500)}
	if p, oi := deriveRoundDeltas(round, prev4h); p != nil || oi != nil {
		t.Fatalf("4h gap must yield nil/nil deltas, got price=%v oi=%v", p, oi)
	}
	prev91m := []store.MarketSnapshot{batchRow(t0.Add(4*time.Hour-91*time.Minute), "BTCUSDT", 100, 0, 1000)}
	if p, oi := deriveRoundDeltas(round, prev91m); p != nil || oi != nil {
		t.Fatalf("91m gap must yield nil/nil deltas, got price=%v oi=%v", p, oi)
	}
	prev60m := []store.MarketSnapshot{batchRow(t0.Add(3*time.Hour), "BTCUSDT", 100, 0, 1000)}
	if p, oi := deriveRoundDeltas(round, prev60m); math.Abs(p["BTCUSDT"]-20) > 1e-9 || math.Abs(oi["BTCUSDT"]-50) > 1e-9 {
		t.Fatalf("60m comparison wrong: price=%v oi=%v", p, oi)
	}

	// 2. SelectAI500Coins rejects LatestSnapshots() older than 15m.
	now := t0.Add(4*time.Hour + 16*time.Minute)
	p := NewProvider(&fakeRepo{batches: [][]store.MarketSnapshot{prev60m, round}})
	p.nowFunc = func() time.Time { return now }
	if staleSel, err := p.SelectAI500Coins(SelectionParams{}, 10); err != nil || len(staleSel) != 0 {
		t.Fatalf("expected empty board for >15m stale snapshots, got len=%d err=%v", len(staleSel), err)
	}

	// 3. weightedScore imputes neutral 0.50 percentile when f.oiDelta1h == nil
	// so unsampled #81+ coins match median-OI sampled coins and never outrank
	// identical above-median OI coins via weight-renormalization boost.
	oiVal := 20_000_000.0
	mkCoin := func(sym string, changePct float64, sampled bool) SymbolSnapshot {
		s := snap(sym, 100, changePct, 100_000_000, 105, 95)
		if sampled {
			s.OpenInterestVal = &oiVal
		}
		return s
	}
	universe := []SymbolSnapshot{
		mkCoin("SAMPLEDHIGHUSDT", 10, true),  // OI +20% (pct 1.0)
		mkCoin("SAMPLEDMEDUSDT", 10, true),   // OI +5%  (pct 2/3 -> wait: let's test 3 sampled + 1 unsampled)
		mkCoin("SAMPLEDLOWUSDT", 10, true),   // OI -5%  (pct 1/3)
		mkCoin("UNSAMPLEDUSDT", 10, false),   // OI nil  -> neutral 0.50
		mkCoin("NEGATIVEDIRUSDT", -10, true), // negative 24h momentum -> DirectionBoth Side="short"
	}
	// With 4 sampled OI coins (-5%, 0%, +5%, +20%), let's make SAMPLEDMED sit between 0% and +5% or
	// compare exact weightedScore math: 3 sampled (-5%=1/3, +5%=2/3, +20%=1.0) vs UNSAMPLED=0.50.
	oiDelta := map[string]float64{
		"SAMPLEDHIGHUSDT": 20,
		"SAMPLEDMEDUSDT":  5,
		"SAMPLEDLOWUSDT":  -5,
		"NEGATIVEDIRUSDT": -10,
	}
	scored := ScoreSnapshots(universe, nil, oiDelta, DefaultScoreConfig)
	scoreBySym := make(map[string]float64, len(scored))
	for _, c := range scored {
		scoreBySym[c.Symbol] = c.Score
	}
	if !(scoreBySym["SAMPLEDHIGHUSDT"] > scoreBySym["UNSAMPLEDUSDT"]) {
		t.Fatalf("unsampled coin (%v) must not outrank identical-momentum high-OI sampled coin (%v)",
			scoreBySym["UNSAMPLEDUSDT"], scoreBySym["SAMPLEDHIGHUSDT"])
	}
	// Also verify exact neutral 0.50 imputation via weightedScore directly:
	fNil := symbolFeatures{symbol: "NIL", liquidity: 8, momentum24h: 10, volatility: 5, oiDelta1h: nil}
	fMed := symbolFeatures{symbol: "MED", liquidity: 8, momentum24h: 10, volatility: 5, oiDelta1h: new(float64)}
	pcts := factorPcts{
		liq:   []float64{0.8, 0.8},
		mom24: []float64{0.7, 0.7},
		vol:   []float64{0.6, 0.6},
		mom1h: []float64{0.0, 0.0},
		oi:    []float64{0.0, 0.50},
	}
	sNil, okNil := weightedScore(fNil, pcts, 0, DefaultScoreWeights)
	sMed, okMed := weightedScore(fMed, pcts, 1, DefaultScoreWeights)
	if !okNil || !okMed || math.Abs(sNil-sMed) > 1e-9 {
		t.Fatalf("nil OI score (%v) must equal median 0.50 OI score (%v)", sNil, sMed)
	}

	// 4. Non-funnel DirectionBoth derives Side from sign of mom24Raw.
	freshSel := SelectFromSnapshots(universe, nil, oiDelta, SelectionParams{Direction: DirectionBoth}, 10)
	sideBySym := make(map[string]string, len(freshSel))
	for _, c := range freshSel {
		sideBySym[c.Symbol] = c.Side
	}
	if sideBySym["SAMPLEDHIGHUSDT"] != "long" || sideBySym["NEGATIVEDIRUSDT"] != "short" {
		t.Fatalf("DirectionBoth sides wrong: %+v", sideBySym)
	}
}
