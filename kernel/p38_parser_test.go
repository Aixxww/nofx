package kernel

import (
	"strings"
	"testing"
)

// P38: the decision-response parser fixes — a well-formed empty array
// is an explicit "no action" (production cycles 10/19 failed on it),
// and the structural format checks must not scan free text inside
// JSON string literals (production cycle 29 failed on a "~" inside
// its reason). A missing/malformed array must still fail (P32/#51).

func TestP38ExtractDecisionsEmptyArray(t *testing.T) {
	cases := map[string]string{
		"fenced in decision tag": "<decision>\n```json\n[]\n```\n</decision>",
		"bare in decision tag":   "<decision>[]</decision>",
		"bare whole response":    "[]",
		"fenced whole response":  "```json\n[]\n```",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := extractDecisions(raw)
			if err != nil {
				t.Fatalf("well-formed [] must parse as no-action, got error: %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("well-formed [] must yield zero decisions, got %d", len(got))
			}
		})
	}
}

func TestP38ExtractDecisionsRangeSymbolInsideReason(t *testing.T) {
	raw := `<decision>
` + "```json" + `
[{"symbol":"PROMUSDT","action":"wait","reasoning":"price extended (~4.88 ATR) above EMA20, waiting for pullback"}]
` + "```" + `
</decision>`
	got, err := extractDecisions(raw)
	if err != nil {
		t.Fatalf("~ inside a reason string must not fail the cycle: %v", err)
	}
	if len(got) != 1 || got[0].Action != "wait" {
		t.Fatalf("expected one wait decision, got %+v", got)
	}
}

func TestP38ValidateJSONFormatStringAwareness(t *testing.T) {
	// ~ and thousand separators inside string literals are fine.
	ok := `[{"symbol":"XUSDT","action":"wait","reasoning":"range ~4.88, volume 1,000 contracts"}]`
	if err := validateJSONFormat(ok); err != nil {
		t.Fatalf("string contents must be ignored by structural checks: %v", err)
	}

	// ~ in the structural region is still rejected.
	bad := `[{"symbol":"XUSDT","action":"wait"}] ~`
	if err := validateJSONFormat(bad); err == nil || !strings.Contains(err.Error(), "range symbol") {
		t.Fatalf("structural ~ must still be rejected, got: %v", err)
	}

	// A thousand separator in a numeric literal is still rejected.
	badNum := `[{"symbol":"XUSDT","action":"open_long","position_size_usd":1,000}]`
	if err := validateJSONFormat(badNum); err == nil || !strings.Contains(err.Error(), "thousand separator") {
		t.Fatalf("numeric thousand separator must still be rejected, got: %v", err)
	}

	// The empty array validates.
	if err := validateJSONFormat("[]"); err != nil {
		t.Fatalf("[] must validate: %v", err)
	}
}

func TestP38StripJSONStringContents(t *testing.T) {
	in := `{"a":"x\"~y,000","b":2}`
	out := stripJSONStringContents(in)
	if strings.Contains(out, "~") || strings.Contains(out, ",000") {
		t.Fatalf("string contents must be blanked, got: %s", out)
	}
	if !strings.Contains(out, `:2}`) {
		t.Fatalf("structure outside string literals must be preserved, got: %s", out)
	}
	if len(out) != len(in) {
		t.Fatalf("stripping must preserve length: %d != %d", len(out), len(in))
	}
}

func TestExtractDecisions_SmartQuotesAndClosingBracketInsideReasoningString(t *testing.T) {
	t.Run("raw valid JSON with smart quotes and }] inside reasoning", func(t *testing.T) {
		// Unfenced JSON inside <decision> with smart quotes “...” and fake closing `}]`
		// inside the first object's reasoning string, followed by a second object.
		// Old unconditional fixMissingQuotes turned “...” into unescaped "..." (breaking JSON)
		// and old non-greedy reJSONArray truncated prematurely at the inner `}]`.
		raw := "<reasoning>Checking [1h/4h] structure</reasoning>\n<decision>\n" +
			`[` +
			`{"symbol":"BTCUSDT","action":"wait","reasoning":"Model saw \u201cbull_trap\u201d and “fakeout” near [95000, 96000] with payload {a:1}] before pullback"},` +
			`{"symbol":"ETHUSDT","action":"hold","reasoning":"Trend intact despite “chop” and [{nested}] noise"}` +
			`]` +
			"\n</decision>"
		// Also embed literal UTF-8 smart quotes \u201c and \u201d directly in raw string:
		rawWithLiteralSmart := strings.ReplaceAll(raw, `\u201cbull_trap\u201d`, "“bull_trap”")

		got, err := extractDecisions(rawWithLiteralSmart)
		if err != nil {
			t.Fatalf("valid JSON with smart quotes and }] inside reasoning failed: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("expected 2 decisions (no premature }] truncation), got %d: %+v", len(got), got)
		}
		if got[0].Symbol != "BTCUSDT" || !strings.Contains(got[0].Reasoning, "“bull_trap”") || !strings.Contains(got[0].Reasoning, "{a:1}]") {
			t.Fatalf("first decision reasoning corrupted: %+v", got[0])
		}
		if got[1].Symbol != "ETHUSDT" || !strings.Contains(got[1].Reasoning, "“chop”") {
			t.Fatalf("second decision reasoning corrupted: %+v", got[1])
		}
	})

	t.Run("fenced valid JSON with smart quotes and }] inside reasoning", func(t *testing.T) {
		raw := "<decision>\n```json\n" +
			"[{\"symbol\":\"SOLUSDT\",\"action\":\"wait\",\"reasoning\":\"Rejected “chase” setup; prior array [{x:1}] ``` ended early\"},{\"symbol\":\"DOGEUSDT\",\"action\":\"wait\",\"reasoning\":\"ok\"}]" +
			"\n```\n</decision>"
		got, err := extractDecisions(raw)
		if err != nil {
			t.Fatalf("fenced valid JSON failed: %v", err)
		}
		if len(got) != 2 || got[0].Symbol != "SOLUSDT" || got[1].Symbol != "DOGEUSDT" {
			t.Fatalf("expected 2 fenced decisions, got %+v", got)
		}
	})

	t.Run("malformed unquoted and full-width punctuation outside strings repaired without corrupting inner smart quotes", func(t *testing.T) {
		// Full-width brackets/braces/colons/commas and smart quotes used as structural delimiters
		// outside ASCII strings, while ASCII "reasoning" string simultaneously holds “inner” and }].
		malformed := "<decision>［｛“symbol”：“BTCUSDT”，“action”：“wait”，\"reasoning\"：\"kept “inner” and }] intact\"｝，｛\"symbol\"：\"ETHUSDT\"，\"action\"：\"hold\"｝］</decision>"
		got, err := extractDecisions(malformed)
		if err != nil {
			t.Fatalf("expected malformed structural punctuation outside strings to be repaired, got error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("expected 2 repaired decisions, got %d: %+v", len(got), got)
		}
		if got[0].Symbol != "BTCUSDT" || got[0].Action != "wait" {
			t.Fatalf("unexpected first decision: %+v", got[0])
		}
		if !strings.Contains(got[0].Reasoning, "“inner”") || !strings.Contains(got[0].Reasoning, "}]") {
			t.Fatalf("inner smart quotes / brackets inside ASCII string must be preserved: %q", got[0].Reasoning)
		}
		if got[1].Symbol != "ETHUSDT" || got[1].Action != "hold" {
			t.Fatalf("unexpected second decision: %+v", got[1])
		}
	})
}

func TestParseFullDecisionResponse_DuplicateSymbolFailsClosedToVeto(t *testing.T) {
	t.Run("routeMode duplicate symbol fails closed to veto", func(t *testing.T) {
		solRoute := RouteSignal{
			Symbol:        "SOLUSDT",
			BucketID:      "B1",
			Direction:     "long",
			EntryRefPrice: 100.0,
			StopLoss:      95.0,
			StopDistance:  5.0,
			ATR14_1h:      2.5,
			FundingKnown:  true,
		}
		ethRoute := RouteSignal{
			Symbol:        "ETHUSDT",
			BucketID:      "B1",
			Direction:     "long",
			EntryRefPrice: 2000.0,
			StopLoss:      1900.0,
			StopDistance:  100.0,
			ATR14_1h:      50.0,
			FundingKnown:  true,
		}
		routes := []RouteSignal{solRoute, ethRoute}
		bySym := map[string]*RouteSignal{
			"SOLUSDT": &solRoute,
			"ETHUSDT": &ethRoute,
		}
		// LLM emits wait + open_long (with unnormalized sol_usdt) for SOLUSDT, and a single valid PASS for ETHUSDT.
		resp := `<decision>[
			{"symbol":"sol_usdt","action":"wait","reasoning":"uncertain"},
			{"symbol":"SOLUSDT","action":"open_long","leverage":5,"position_size_usd":200,"stop_loss":95,"confidence":85,"reasoning":"PASS"},
			{"symbol":"ETHUSDT","action":"PASS","leverage":5,"position_size_usd":200,"stop_loss":1900,"take_profit":2200,"confidence":85,"reasoning":"clean"}
		]</decision>`

		fd, err := parseFullDecisionResponse(resp, 1000.0, 5, 5, 5.0, 1.0, decisionGateParams{
			minPositionSize:    12,
			minConfidence:      80,
			maxRiskPerTradePct: 2.0,
			routeMode:          true,
			routeCandidates:    routes,
			routeCandidateOf: func(sym string) (*RouteSignal, bool) {
				c, ok := bySym[sym]
				return c, ok
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sawEthOpen := false
		for _, d := range fd.Decisions {
			if d.Symbol == "SOLUSDT" && d.Action != "wait" {
				t.Fatalf("duplicate SOLUSDT must fail-closed to wait, got %+v", d)
			}
			if d.Symbol == "ETHUSDT" && d.Action == "open_long" {
				sawEthOpen = true
			}
		}
		if !sawEthOpen {
			t.Fatalf("expected non-duplicate ETHUSDT PASS decision to survive, got %+v", fd.Decisions)
		}
		if len(fd.VetoedDecisions) != 1 || fd.VetoedDecisions[0].Symbol != "SOLUSDT" ||
			!strings.Contains(fd.VetoedDecisions[0].Reason, "duplicate symbol in LLM batch; fail-closed to veto") {
			t.Fatalf("expected single SOLUSDT duplicate-veto entry (no implicit-omission double count), got %+v", fd.VetoedDecisions)
		}
		if len(fd.DroppedDecisions) < 1 || !strings.Contains(fd.DroppedDecisions[0].Reason, "duplicate symbol in LLM batch; fail-closed to veto") {
			t.Fatalf("expected duplicate rows recorded in DroppedDecisions, got %+v", fd.DroppedDecisions)
		}
	})

	t.Run("p47H1Mode duplicate open_long rows fail closed to veto", func(t *testing.T) {
		solCand := P47H1Candidate{
			Symbol:        "SOLUSDT",
			Direction:     "long",
			EntryRefPrice: 100.0,
			StopLoss:      95.0,
			StopDistance:  5.0,
			ATR14_1h:      2.5,
		}
		resp := `<decision>[
			{"symbol":"SOLUSDT","action":"open_long","leverage":5,"position_size_usd":200,"stop_loss":95,"confidence":85,"reasoning":"PASS 1"},
			{"symbol":"SOLUSDT","action":"open_long","leverage":5,"position_size_usd":200,"stop_loss":95,"confidence":85,"reasoning":"PASS 2"}
		]</decision>`
		fd, err := parseFullDecisionResponse(resp, 1000.0, 5, 5, 5.0, 1.0, decisionGateParams{
			minPositionSize:    12,
			minConfidence:      80,
			maxRiskPerTradePct: 2.0,
			p47H1Mode:          true,
			p47ExitMode:        true,
			p47H1Candidates:    []P47H1Candidate{solCand},
			p47H1CandidateOf: func(sym string) (*P47H1Candidate, bool) {
				if sym == "SOLUSDT" {
					return &solCand, true
				}
				return nil, false
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, d := range fd.Decisions {
			if strings.HasPrefix(d.Action, "open_") {
				t.Fatalf("duplicate symbol must never admit an open_* in p47H1Mode, got %+v", d)
			}
		}
		if len(fd.VetoedDecisions) != 1 || fd.VetoedDecisions[0].Reason != "duplicate symbol in LLM batch; fail-closed to veto" {
			t.Fatalf("expected 1 fail-closed veto entry, got %+v", fd.VetoedDecisions)
		}
	})

	t.Run("discretionary mode keeps single close_* and rejects duplicate or contradictory open_*", func(t *testing.T) {
		resp := `<decision>[
			{"symbol":"BTCUSDT","action":"open_long","leverage":5,"position_size_usd":200,"stop_loss":90000,"take_profit":105000,"confidence":90,"reasoning":"re-enter"},
			{"symbol":"BTCUSDT","action":"close_long","reasoning":"reduce risk"},
			{"symbol":"BTCUSDT","action":"hold","reasoning":"maybe hold"},
			{"symbol":"ETHUSDT","action":"open_long","leverage":5,"position_size_usd":200,"stop_loss":1900,"take_profit":2200,"confidence":90,"reasoning":"long"},
			{"symbol":"ETHUSDT","action":"open_short","leverage":5,"position_size_usd":200,"stop_loss":2100,"take_profit":1800,"confidence":90,"reasoning":"short"}
		]</decision>`
		fd, err := parseFullDecisionResponse(resp, 1000.0, 10, 10, 10.0, 10.0, decisionGateParams{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(fd.Decisions) != 1 || fd.Decisions[0].Symbol != "BTCUSDT" || fd.Decisions[0].Action != "close_long" {
			t.Fatalf("expected only single BTCUSDT close_long kept and contradictory ETHUSDT opens rejected, got %+v", fd.Decisions)
		}
		if len(fd.DroppedDecisions) != 4 {
			t.Fatalf("expected 4 dropped duplicate/contradictory decisions, got %d: %+v", len(fd.DroppedDecisions), fd.DroppedDecisions)
		}
	})
}
