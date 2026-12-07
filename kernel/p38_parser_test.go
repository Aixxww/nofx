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
