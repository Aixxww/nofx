package kernel

import (
	"testing"
)

// P38: when no candidate survives the market-data/OI filters and
// there are no open positions, the engine must skip the AI call and
// return a successful empty decision. A nil AI client proves the
// skip happens before any AI call — reaching the call would panic.
func TestP38EmptyCycleSkipsAICall(t *testing.T) {
	ctx := &Context{
		Account:        AccountInfo{TotalEquity: 1000},
		CandidateCoins: []CandidateCoin{},
		Positions:      []PositionInfo{},
	}
	got, err := GetFullDecision(ctx, nil)
	if err != nil {
		t.Fatalf("empty cycle must succeed, got error: %v", err)
	}
	if got == nil || !got.Skipped {
		t.Fatalf("expected a skipped FullDecision, got %+v", got)
	}
	if got.SkipReason != "no_candidates_after_filters" {
		t.Fatalf("unexpected skip reason: %q", got.SkipReason)
	}
	if len(got.Decisions) != 0 {
		t.Fatalf("skipped cycle must carry no decisions, got %d", len(got.Decisions))
	}
}
