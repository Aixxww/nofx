package kernel

import (
	"testing"

	"nofx/market"
)

// P40: the 0-survivor case — every candidate dropped during fetch, so
// MarketDataMap is allocated but EMPTY. prune must still empty
// CandidateCoins (the P38 skip and the drop annotations both depend on
// it); the pre-P40 length guard short-circuited exactly this case.
func TestP40PruneEmptiesCandidatesOnZeroSurvivors(t *testing.T) {
	ctx := &Context{
		CandidateCoins: []CandidateCoin{
			{Symbol: "AAAUSDT"}, {Symbol: "BBBUSDT"}, {Symbol: "CCCUSDT"},
		},
		MarketDataMap: map[string]*market.Data{},
	}
	pruneCandidateCoinsWithoutMarketData(ctx)
	if len(ctx.CandidateCoins) != 0 {
		t.Fatalf("0-survivor prune must empty CandidateCoins, got %d", len(ctx.CandidateCoins))
	}
	for _, sym := range []string{"AAAUSDT", "BBBUSDT", "CCCUSDT"} {
		if ctx.CandidateDrops[sym] != "no_market_data" {
			t.Fatalf("%s must carry the no_market_data drop reason, got %q", sym, ctx.CandidateDrops[sym])
		}
	}
}

// P40: prune stays a no-op when the map was never allocated (fetch
// has not run on this context at all).
func TestP40PruneSkipsUnallocatedMap(t *testing.T) {
	ctx := &Context{
		CandidateCoins: []CandidateCoin{{Symbol: "AAAUSDT"}},
	}
	pruneCandidateCoinsWithoutMarketData(ctx)
	if len(ctx.CandidateCoins) != 1 {
		t.Fatalf("nil map must leave candidates untouched, got %d", len(ctx.CandidateCoins))
	}
}

// P40: a fenced [] used as an EXAMPLE inside the reasoning prose must
// not shadow a real decision block later in the same response (the
// P38 check order did exactly that when no <decision> tag was used).
func TestP40EmptyFenceExampleDoesNotShadowRealDecisions(t *testing.T) {
	resp := "If nothing were tradeable I would answer:\n\n```json\n[]\n```\n\nBut PROM has a valid setup:\n\n```json\n[{\"symbol\":\"PROMUSDT\",\"action\":\"wait\",\"confidence\":50,\"reasoning\":\"watching\"}]\n```"
	got, err := extractDecisions(resp)
	if err != nil {
		t.Fatalf("real decision block must parse, got error: %v", err)
	}
	if len(got) != 1 || got[0].Symbol != "PROMUSDT" {
		t.Fatalf("expected the PROM decision, got %+v", got)
	}
}

// P40: bare empty arrays with interior whitespace are still an
// explicit "no action".
func TestP40BareEmptyArrayWithWhitespace(t *testing.T) {
	for _, resp := range []string{"[ ]", "[\n]", "  [  ]  "} {
		got, err := extractDecisions(resp)
		if err != nil {
			t.Fatalf("%q must succeed as no-action, got error: %v", resp, err)
		}
		if len(got) != 0 {
			t.Fatalf("%q must yield zero decisions, got %d", resp, len(got))
		}
	}
}
