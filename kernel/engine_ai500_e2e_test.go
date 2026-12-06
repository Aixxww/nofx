package kernel

import (
	"os"
	"testing"

	"nofx/provider/localdata"
	"nofx/store"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// TestAI500EngineE2ELive is an env-gated end-to-end over a copy of the
// production database (P30_E2E_DB): store -> localdata provider ->
// strategy engine candidate selection, on real snapshot rounds.
//
//   - a default ai500 strategy's candidates equal the stored official
//     board Top-10 (the engine-level regression gate);
//   - a custom-weights + pattern-screen strategy produces a different,
//     screen-conforming candidate set whose coins carry pattern tags
//     and board sides.
func TestAI500EngineE2ELive(t *testing.T) {
	path := os.Getenv("P30_E2E_DB")
	if path == "" {
		t.Skip("P30_E2E_DB not set; engine e2e skipped")
	}
	gdb, err := gorm.Open(sqlite.Open("file:"+path+"?mode=ro"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open e2e db: %v", err)
	}
	marketStore := store.NewMarketDataStore(gdb)
	localdata.Init(marketStore)

	board, err := localdata.Default().GetTopRatedCoins(10)
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	if len(board) != 10 {
		t.Fatalf("stored board Top-10 has %d coins", len(board))
	}

	// Default strategy: engine candidates == stored board, in order.
	defCfg := &store.StrategyConfig{}
	defCfg.CoinSource.SourceType = "ai500"
	defCfg.CoinSource.UseAI500 = true
	defCfg.CoinSource.AI500Limit = 10
	defCfg.NormalizeProductSchema()
	defEngine := NewStrategyEngine(defCfg)
	defCoins, err := defEngine.GetCandidateCoins()
	if err != nil {
		t.Fatalf("default candidates: %v", err)
	}
	if len(defCoins) != len(board) {
		t.Fatalf("default candidates = %d, board = %d", len(defCoins), len(board))
	}
	for i := range board {
		if defCoins[i].Symbol != board[i] {
			t.Fatalf("rank %d: engine %s vs board %s", i+1, defCoins[i].Symbol, board[i])
		}
		if defCoins[i].BoardSide != "long" {
			t.Fatalf("rank %d: board side = %q, want long", i+1, defCoins[i].BoardSide)
		}
	}

	// Custom strategy: momentum-only weights + breakout screen + split
	// direction. Every returned coin must carry the breakout tag; the
	// set must differ from the default board.
	customCfg := &store.StrategyConfig{}
	customCfg.CoinSource.SourceType = "ai500"
	customCfg.CoinSource.UseAI500 = true
	customCfg.CoinSource.AI500Limit = 10
	zero, one := 0.0, 1.0
	customCfg.CoinSource.AI500Weights = &store.AI500ScoreWeights{
		Liquidity: &zero, Momentum24h: &one, Momentum1h: &zero, OIDelta1h: &zero, Volatility: &zero,
	}
	customCfg.CoinSource.AI500Patterns = []string{localdata.PatternStrongBreakout}
	customCfg.CoinSource.AI500Direction = localdata.DirectionLongShortSplit
	customCfg.NormalizeProductSchema()
	customEngine := NewStrategyEngine(customCfg)
	customCoins, err := customEngine.GetCandidateCoins()
	if err != nil {
		t.Fatalf("custom candidates: %v", err)
	}
	if len(customCoins) == 0 {
		t.Fatal("custom selection returned no candidates on production data")
	}
	same := len(customCoins) == len(defCoins)
	if same {
		for i := range customCoins {
			if customCoins[i].Symbol != defCoins[i].Symbol {
				same = false
				break
			}
		}
	}
	if same {
		t.Fatal("custom selection is identical to the default board; params had no effect")
	}
	sawShort := false
	for _, c := range customCoins {
		found := false
		for _, tag := range c.PatternTags {
			if tag == localdata.PatternStrongBreakout {
				found = true
			}
		}
		if !found {
			t.Fatalf("candidate %s lacks the breakout tag: %v", c.Symbol, c.PatternTags)
		}
		if c.BoardSide == "short" {
			sawShort = true
		}
	}
	t.Logf("default Top-10 == board; custom selection: %d coins, short side present: %v", len(customCoins), sawShort)
}
