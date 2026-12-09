package kernel

import (
	"math"
	"strings"
	"testing"
)

// P42.1: fixes from the Gemini audit of P42 — trim visibility in the
// cycle record, the volume-mean label printing the real bar count,
// and prompt thresholds printed at full precision.

func TestP421TrimProducesValidationNote(t *testing.T) {
	resp := `<reasoning>test</reasoning><decision>[{"symbol":"SOLUSDT","action":"open_long","leverage":5,"position_size_usd":2000,"stop_loss":98,"take_profit":130,"confidence":90,"reasoning":"x"}]</decision>`
	gates := p42Gates()
	gates.maxRiskPerTradePct = 2.5 // trims 2000 → 1162.79 at price 100, stop 98 (P45/P1-3: 25/(2% + 0.15% fee buffer); pre-P45 it was 1250)
	fd, err := parseFullDecisionResponse(resp, 1000, 10, 10, 5, 5, gates)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(fd.Decisions) != 1 || math.Abs(fd.Decisions[0].PositionSizeUSD-1162.7907) > 0.01 {
		t.Fatalf("kept = %+v, want one decision trimmed to ~1162.79", fd.Decisions)
	}
	if len(fd.ValidationNotes) != 1 || !strings.Contains(fd.ValidationNotes[0], "2000.00 → 1162.79") {
		t.Fatalf("notes = %v, want one trim note 2000 → 1162.79", fd.ValidationNotes)
	}
}

func TestP421VolumeLabelUsesRealBarCount(t *testing.T) {
	d := p42SeriesData()
	// 16 klines → 15 completed → the mean covers 14 prior bars, and
	// the label must say 14, not the hard-coded 20 (production
	// Playbook fetches 16 primary bars).
	d.TimeframeData["15m"].Klines = d.TimeframeData["15m"].Klines[:16]
	d.TimeframeData["15m"].EMA20Values = d.TimeframeData["15m"].EMA20Values[:16]
	c := computePrimaryChecks(d, "15m")
	if !c.OK {
		t.Fatalf("checks not OK: %+v", c)
	}
	if c.VolBars != 14 {
		t.Fatalf("VolBars = %d, want 14", c.VolBars)
	}
	if line := formatComputedChecks(c); !strings.Contains(line, "vs 14-bar mean") {
		t.Fatalf("line = %q, want 'vs 14-bar mean'", line)
	}
}
