package localdata

import (
	"fmt"
	"math"
	"testing"
	"time"

	"nofx/store"
)

// fixtureA is a five-coin universe whose percentiles are computable by
// hand (n=5, percentile = rank/5):
//
//	coin  liq(qv)  mom24  vol%        mom1h  oi1h
//	AAA   900M     +20    20          +2     +10
//	BBB   100M     +5     8           +1     +2
//	CCC   10M      −8     4           −1     −5
//	DDD   50M      +12    10          +3     +1
//	EEE   200M     −20    6.67        −3     +20
//
// Percentiles: liq  CCC .2 DDD .4 BBB .6 EEE .8 AAA 1.0
// mom24: EEE .2 CCC .4 BBB .6 DDD .8 AAA 1.0
// vol:   CCC .2 EEE .4 BBB .6 DDD .8 AAA 1.0
// mom1h: EEE .2 CCC .4 BBB .6 AAA .8 DDD 1.0
// oi:    CCC .2 DDD .4 BBB .6 AAA .8 EEE 1.0
func fixtureA() (universe []SymbolSnapshot, priceDelta, oiDelta map[string]float64) {
	universe = []SymbolSnapshot{
		snap("AAAUSDT", 100, 20, 900_000_000, 110, 90),
		snap("BBBUSDT", 50, 5, 100_000_000, 52, 48),
		snap("CCCUSDT", 10, -8, 10_000_000, 10.2, 9.8),
		snap("DDDUSDT", 20, 12, 50_000_000, 21, 19),
		snap("EEEUSDT", 30, -20, 200_000_000, 31, 29),
	}
	priceDelta = map[string]float64{"AAAUSDT": 2, "BBBUSDT": 1, "CCCUSDT": -1, "DDDUSDT": 3, "EEEUSDT": -3}
	oiDelta = map[string]float64{"AAAUSDT": 10, "BBBUSDT": 2, "CCCUSDT": -5, "DDDUSDT": 1, "EEEUSDT": 20}
	return universe, priceDelta, oiDelta
}

func symbolsOf(coins []SelectedCoin) []string {
	out := make([]string, len(coins))
	for i, c := range coins {
		out[i] = c.Symbol
	}
	return out
}

func eqStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Default params reproduce the write-time board ranking, and one coin's
// score verifies by hand: AAA = 100*(.10*1 + .35*1 + .05*1 + .10*.8 +
// .30*.8)/.90 = 100*0.82/0.90 = 91.111…
func TestSelectDefaultMatchesHandComputedScores(t *testing.T) {
	universe, pd, oi := fixtureA()
	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{}, 5)
	wantOrder := []string{"AAAUSDT", "DDDUSDT", "BBBUSDT", "EEEUSDT", "CCCUSDT"}
	if !eqStrings(symbolsOf(got), wantOrder) {
		t.Fatalf("default order = %v, want %v", symbolsOf(got), wantOrder)
	}
	if math.Abs(got[0].Score-100*0.82/0.90) > 1e-9 {
		t.Fatalf("AAA score = %v, want %v (hand-computed)", got[0].Score, 100*0.82/0.90)
	}
	if math.Abs(got[4].Score-30.0) > 1e-9 {
		t.Fatalf("CCC score = %v, want 30 (hand-computed)", got[4].Score)
	}
	for _, c := range got {
		wantSide := "long"
		if c.Symbol == "EEEUSDT" || c.Symbol == "CCCUSDT" {
			wantSide = "short"
		}
		if c.Side != wantSide {
			t.Fatalf("default side for %s = %q, want %q", c.Symbol, c.Side, wantSide)
		}
	}
	// Cross-check against the write-time scorer on the same inputs.
	board := ScoreSnapshots(universe, pd, oi, DefaultScoreConfig)
	if len(board) != len(got) {
		t.Fatalf("board has %d coins, selection %d", len(board), len(got))
	}
	for i := range board {
		if board[i].Symbol != got[i].Symbol || math.Abs(board[i].Score-got[i].Score) > 1e-9 {
			t.Fatalf("rank %d: board %+v vs selection %+v", i, board[i], got[i])
		}
	}
}

// A momentum-only weight set must change the ranking: EEE (worst 24h
// momentum, best OI) falls from 4th to last.
func TestSelectCustomWeightsChangeRanking(t *testing.T) {
	universe, pd, oi := fixtureA()
	w := ScoreWeights{Momentum24h: 1}
	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{Weights: &w}, 5)
	wantOrder := []string{"AAAUSDT", "DDDUSDT", "BBBUSDT", "CCCUSDT", "EEEUSDT"}
	if !eqStrings(symbolsOf(got), wantOrder) {
		t.Fatalf("momentum-only order = %v, want %v", symbolsOf(got), wantOrder)
	}
	if math.Abs(got[0].Score-100) > 1e-9 || math.Abs(got[4].Score-20) > 1e-9 {
		t.Fatalf("momentum-only scores: first %v last %v, want 100/20", got[0].Score, got[4].Score)
	}
}

func TestSelectLongOnlyFiltersNegativeMomentum(t *testing.T) {
	universe, pd, oi := fixtureA()
	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{Direction: DirectionLongOnly}, 5)
	if !eqStrings(symbolsOf(got), []string{"AAAUSDT", "DDDUSDT", "BBBUSDT"}) {
		t.Fatalf("long_only = %v, want [AAA DDD BBB]", symbolsOf(got))
	}
}

func TestSelectSplitEmitsBothEnds(t *testing.T) {
	universe, pd, oi := fixtureA()
	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{Direction: DirectionLongShortSplit}, 5)
	// P32/#28: the short board is filled from the tail of the ranked
	// list (worst composite first) and only from negative-momentum
	// candidates — CCC ranks below EEE, so CCC leads the short board.
	if !eqStrings(symbolsOf(got), []string{"AAAUSDT", "DDDUSDT", "BBBUSDT", "CCCUSDT", "EEEUSDT"}) {
		t.Fatalf("split(5) = %v", symbolsOf(got))
	}
	wantSides := []string{"long", "long", "long", "short", "short"}
	for i, c := range got {
		if c.Side != wantSides[i] {
			t.Fatalf("split(5) side[%d] for %s = %q, want %q", i, c.Symbol, c.Side, wantSides[i])
		}
	}
	got4 := SelectFromSnapshots(universe, pd, oi, SelectionParams{Direction: DirectionLongShortSplit}, 4)
	if !eqStrings(symbolsOf(got4), []string{"AAAUSDT", "DDDUSDT", "CCCUSDT", "EEEUSDT"}) {
		t.Fatalf("split(4) = %v, want 2 long + 2 short", symbolsOf(got4))
	}
}

// Pattern screens on fixture A: AAA matches breakout+trend; DDD and BBB
// match trend (BBB sits exactly on the 0.60 percentile threshold). A
// screen that leaves fewer than the limit returns only the matches —
// no backfill.
func TestSelectPatternScreensNarrowWithoutRelaxing(t *testing.T) {
	universe, pd, oi := fixtureA()

	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{IncludePatterns: []string{PatternStrongBreakout}}, 5)
	if !eqStrings(symbolsOf(got), []string{"AAAUSDT"}) {
		t.Fatalf("breakout screen = %v, want [AAA]", symbolsOf(got))
	}
	if !eqStrings(got[0].Tags, []string{PatternStrongBreakout, PatternTrendContinuation, PatternTopGainer}) {
		t.Fatalf("AAA tags = %v, want [strong_breakout trend_continuation top_gainer]", got[0].Tags)
	}

	got = SelectFromSnapshots(universe, pd, oi, SelectionParams{IncludePatterns: []string{PatternTrendContinuation}}, 5)
	if !eqStrings(symbolsOf(got), []string{"AAAUSDT", "DDDUSDT", "BBBUSDT"}) {
		t.Fatalf("trend screen = %v, want [AAA DDD BBB] (3 < limit 5, no relax)", symbolsOf(got))
	}

	// A screen nothing matches returns empty, not the unfiltered board.
	got = SelectFromSnapshots(universe, pd, oi, SelectionParams{IncludePatterns: []string{PatternOversoldBounce}}, 5)
	if len(got) != 0 {
		t.Fatalf("oversold screen = %v, want empty", symbolsOf(got))
	}
}

// Overheated: HOT has the top momentum percentile and the top funding
// percentile. It is tagged by default and dropped only when the
// exclusion is on.
func TestSelectOverheatedTagAndExclusion(t *testing.T) {
	mk := func(symbol string, changePct, funding float64) SymbolSnapshot {
		s := snap(symbol, 100, changePct, 100_000_000, 102, 98)
		s.FundingRate = funding
		return s
	}
	universe := []SymbolSnapshot{
		mk("HOTUSDT", 30, 0.001),
		mk("MIDUSDT", 10, 0.0003),
		mk("CALMUSDT", 2, 0.0002),
		mk("DOWNUSDT", -5, 0.0001),
		mk("DEADUSDT", -15, 0.00005),
	}
	got := SelectFromSnapshots(universe, nil, nil, SelectionParams{}, 5)
	var hot *SelectedCoin
	for i := range got {
		if got[i].Symbol == "HOTUSDT" {
			hot = &got[i]
		}
	}
	if hot == nil {
		t.Fatalf("HOT missing from default selection: %v", symbolsOf(got))
	}
	found := false
	for _, tag := range hot.Tags {
		if tag == PatternOverheated {
			found = true
		}
	}
	if !found {
		t.Fatalf("HOT tags = %v, want overheated among them", hot.Tags)
	}

	got = SelectFromSnapshots(universe, nil, nil, SelectionParams{ExcludeOverheated: true}, 5)
	for _, c := range got {
		if c.Symbol == "HOTUSDT" {
			t.Fatalf("HOT survived the overheated exclusion: %v", symbolsOf(got))
		}
	}
	if len(got) != 4 {
		t.Fatalf("exclusion left %d coins, want 4", len(got))
	}
}

// Top gainer (P31): in fixture A the raw 24h gains rank AAA +20, DDD
// +12, BBB +5, CCC −8, EEE −20 — exactly AAA/DDD/BBB are tagged. The
// tag works as an include screen and as an exclusion; with both set
// the exclusion wins (exclusions run first).
func TestSelectTopGainerTagIncludeExclude(t *testing.T) {
	universe, pd, oi := fixtureA()

	got := SelectFromSnapshots(universe, pd, oi, SelectionParams{}, 5)
	tagged := map[string]bool{}
	for _, c := range got {
		for _, tag := range c.Tags {
			if tag == PatternTopGainer {
				tagged[c.Symbol] = true
			}
		}
	}
	for _, sym := range []string{"AAAUSDT", "DDDUSDT", "BBBUSDT"} {
		if !tagged[sym] {
			t.Fatalf("%s missing top_gainer tag in %v", sym, got)
		}
	}
	for _, sym := range []string{"CCCUSDT", "EEEUSDT"} {
		if tagged[sym] {
			t.Fatalf("%s unexpectedly carries top_gainer in %v", sym, got)
		}
	}

	// Include screen: only the tagged coins, in score order.
	got = SelectFromSnapshots(universe, pd, oi, SelectionParams{IncludePatterns: []string{PatternTopGainer}}, 5)
	if !eqStrings(symbolsOf(got), []string{"AAAUSDT", "DDDUSDT", "BBBUSDT"}) {
		t.Fatalf("top_gainer include = %v, want [AAA DDD BBB]", symbolsOf(got))
	}

	// Exclusion: the three gainers are gone, the rest stays in order.
	got = SelectFromSnapshots(universe, pd, oi, SelectionParams{ExcludeTopGainer: true}, 5)
	if !eqStrings(symbolsOf(got), []string{"EEEUSDT", "CCCUSDT"}) {
		t.Fatalf("top_gainer exclude = %v, want [EEE CCC]", symbolsOf(got))
	}

	// Both set: exclusion wins — nothing can be selected via the tag.
	got = SelectFromSnapshots(universe, pd, oi, SelectionParams{
		IncludePatterns:  []string{PatternTopGainer},
		ExcludeTopGainer: true,
	}, 5)
	if len(got) != 0 {
		t.Fatalf("top_gainer include+exclude = %v, want empty (exclude wins)", symbolsOf(got))
	}

	// The gain must be strictly positive: with only two gainers in the
	// round, the third-ranked coin (a loser) is NOT tagged.
	down := []SymbolSnapshot{
		snap("UP1USDT", 100, 30, 100_000_000, 102, 98),
		snap("UP2USDT", 100, 2, 100_000_000, 102, 98),
		snap("DN1USDT", 100, -1, 100_000_000, 102, 98),
		snap("DN2USDT", 100, -5, 100_000_000, 102, 98),
	}
	got = SelectFromSnapshots(down, nil, nil, SelectionParams{IncludePatterns: []string{PatternTopGainer}}, 4)
	if !eqStrings(symbolsOf(got), []string{"UP1USDT", "UP2USDT"}) {
		t.Fatalf("top_gainer with 2 gainers = %v, want [UP1 UP2]", symbolsOf(got))
	}
}

// Tiered percentiles: 40 coins — 30 majors (top liquidity), 10 alts.
// MAJ30 has the best 24h momentum among majors (+2) but 29 alts'-worth
// of pooled competition puts it at pooled percentile 30/40 = 0.75;
// tiered, it is the majors' top at 1.0.
func TestTieredPercentilesWithinTier(t *testing.T) {
	var universe []SymbolSnapshot
	for i := 1; i <= 30; i++ {
		change := -2.0
		if i == 30 {
			change = 2
		}
		universe = append(universe, snap(fmt.Sprintf("MAJ%02dUSDT", i), 100, change, float64(300-i)*10_000_000, 102, 98))
	}
	for i := 1; i <= 10; i++ {
		change := float64(i + 2) // +3 .. +12; ALT10 set below to +50
		if i == 10 {
			change = 50
		}
		universe = append(universe, snap(fmt.Sprintf("ALT%02dUSDT", i), 100, change, float64(i)*1_000_000+5_000_000, 102, 98))
	}
	features := extractFeatures(universe, nil, nil, DefaultScoreConfig.MinQuoteVolume)
	if len(features) != 40 {
		t.Fatalf("features = %d, want 40", len(features))
	}
	idx := make(map[string]int)
	for i, f := range features {
		idx[f.symbol] = i
	}
	pooled := computeFactorPcts(features, false)
	tiered := computeFactorPcts(features, true)

	if got := pooled.mom24[idx["MAJ30USDT"]]; math.Abs(got-0.75) > 1e-9 {
		t.Fatalf("pooled MAJ30 mom24 pct = %v, want 0.75", got)
	}
	if got := tiered.mom24[idx["MAJ30USDT"]]; math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("tiered MAJ30 mom24 pct = %v, want 1.0 (top of majors)", got)
	}
	// P32/#27: percentiles use average-rank ties. MAJ01..MAJ29 all sit
	// at -2, so the 29 tied majors share ranks 1..29 and each gets the
	// mean rank 15 → 15/30 = 0.5 (the pre-P32 code handed each tied
	// coin its arbitrary sorted position, down to 1/30).
	if got := tiered.mom24[idx["MAJ01USDT"]]; math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("tiered MAJ01 mom24 pct = %v, want 0.5 (average rank of the 29-way tie)", got)
	}
	if got := tiered.mom24[idx["ALT10USDT"]]; math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("tiered ALT10 mom24 pct = %v, want 1.0 (top of alts)", got)
	}

	// Scoring consequence: with momentum-only weights, tiered mode lifts
	// MAJ30 into the top 2 (tied at 100 with ALT10, symbol order wins);
	// pooled mode keeps it out.
	w := ScoreWeights{Momentum24h: 1}
	pooledTop := SelectFromSnapshots(universe, nil, nil, SelectionParams{Weights: &w}, 2)
	for _, c := range pooledTop {
		if c.Symbol == "MAJ30USDT" {
			t.Fatalf("pooled top2 unexpectedly contains MAJ30: %v", symbolsOf(pooledTop))
		}
	}
	tieredTop := SelectFromSnapshots(universe, nil, nil, SelectionParams{Weights: &w, Tiered: true}, 2)
	if !eqStrings(symbolsOf(tieredTop), []string{"ALT10USDT", "MAJ30USDT"}) {
		t.Fatalf("tiered top2 = %v, want [ALT10 MAJ30]", symbolsOf(tieredTop))
	}
}

// deriveRoundDeltas mirrors the write-time derivation on stored rows,
// and the cold-start guard suppresses deltas when the previous batch is
// younger than 30 minutes against the round.
func TestDeriveRoundDeltas(t *testing.T) {
	t0 := testT0
	t1 := testT0.Add(time.Hour)
	prev := []store.MarketSnapshot{
		batchRow(t0, "BTCUSDT", 100, 1.0, 1000),
		batchRow(t0, "ETHUSDT", 50, 0.5, 5000),
	}
	round := []store.MarketSnapshot{
		batchRow(t1, "BTCUSDT", 110, 2.5, 1200),
		batchRow(t1, "ETHUSDT", 45, -1.0, 4000),
	}
	pricePct, oiPct := deriveRoundDeltas(round, prev)
	if math.Abs(pricePct["BTCUSDT"]-10) > 1e-9 || math.Abs(oiPct["BTCUSDT"]-20) > 1e-9 {
		t.Fatalf("BTC deltas = price %v oi %v, want +10/+20", pricePct["BTCUSDT"], oiPct["BTCUSDT"])
	}
	if math.Abs(pricePct["ETHUSDT"]+10) > 1e-9 || math.Abs(oiPct["ETHUSDT"]+20) > 1e-9 {
		t.Fatalf("ETH deltas = price %v oi %v, want −10/−20", pricePct["ETHUSDT"], oiPct["ETHUSDT"])
	}

	recent := []store.MarketSnapshot{batchRow(t1.Add(-10*time.Minute), "BTCUSDT", 105, 2.0, 1100)}
	pricePct, oiPct = deriveRoundDeltas(round, recent)
	if pricePct != nil || oiPct != nil {
		t.Fatalf("cold-start guard: deltas = %v/%v, want nil/nil", pricePct, oiPct)
	}
}

// Regression gate (fixture level): with default params, the provider's
// read-time selection reproduces the stored official board Top-10
// exactly — same symbols, same order, same scores.
func TestProviderDefaultSelectionReproducesStoredBoard(t *testing.T) {
	t0 := testT0
	t1 := testT0.Add(time.Hour)
	// 12 coins with spread-out factors so the board has a full Top-10.
	// P39: OI is sized so OI x price clears the default $5M selection
	// floor (100k coins x ~$100 = $10M+); the per-coin scaling matches
	// the old fixture's, so the derived OI deltas are unchanged.
	var prev, round []store.MarketSnapshot
	for i := 0; i < 12; i++ {
		sym := fmt.Sprintf("C%02dUSDT", i)
		prev = append(prev, batchRow(t0, sym, 100, 0, 100_000))
		row := batchRow(t1, sym, 100+float64(i), float64(i-4), 100_000+float64(i)*10_000)
		row.QuoteVolume = float64(20+i*7) * 1_000_000
		row.FundingRate = 0.0001 * float64(i%3)
		round = append(round, row)
	}
	priceDelta, oiDelta := deriveRoundDeltas(round, prev)
	board := ScoreSnapshots(snapshotsToUniverse(round), priceDelta, oiDelta, DefaultScoreConfig)
	if len(board) < 10 {
		t.Fatalf("fixture board has %d coins, want ≥10", len(board))
	}
	pool := make([]store.AI500PoolEntry, len(board))
	for i, c := range board {
		pool[i] = store.AI500PoolEntry{ComputedAt: t1, Symbol: c.Symbol, Rank: i + 1, Score: c.Score}
	}
	repo := &fakeRepo{batches: [][]store.MarketSnapshot{prev, round}, pool: pool}
	p := NewProvider(repo)
	p.nowFunc = func() time.Time { return t1 }
	got, err := p.SelectAI500Coins(SelectionParams{}, 10)
	if err != nil {
		t.Fatalf("SelectAI500Coins: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("selection = %d coins, want 10", len(got))
	}
	for i := 0; i < 10; i++ {
		if got[i].Symbol != board[i].Symbol {
			t.Fatalf("rank %d: selection %s vs board %s", i+1, got[i].Symbol, board[i].Symbol)
		}
		if math.Abs(got[i].Score-board[i].Score) > 1e-9 {
			t.Fatalf("rank %d (%s): selection score %v vs board %v", i+1, got[i].Symbol, got[i].Score, board[i].Score)
		}
	}
}
