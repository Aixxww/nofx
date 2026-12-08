package kernel

import (
	"strings"
	"testing"

	"nofx/store"
)

// P42.5: volume doctrine rewrite (gray release, user-approved
// 2026-12-08). The old discipline treated "volume below its mean"
// as a generic soft fail; the system's own matured-candidate study
// (volume_study.py, n=243 long-board) showed quiet bars on pullback
// candidates were the best forward bucket and the 1.0-1.5 ratio
// range the worst. The prompt now reads volume per playbook, adds
// the chasing guard, and requires a three-part volume citation on
// every open.

func TestP425VolumeDoctrineInPrompt(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	prompt := NewStrategyEngine(&cfg).BuildSystemPrompt(1000, "balanced")

	for _, want := range []string{
		"is CONTEXT, not a grade",
		"healthy shape of a pullback",
		"distribution, not a dip",
		"on a quiet bar (ratio < 0.6) is unconfirmed",
		"Chasing guard",
		"worst forward record of any volume regime",
		"(a) the volume regime (quiet < 0.6 / normal 0.6-1.0 / chasing 1.0-1.5 / expanding >= 1.5)",
		"An open whose reasoning lacks (a)-(c) is an audit failure",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing volume-doctrine text %q", want)
		}
	}
	for _, gone := range []string{
		"A failed SOFT condition (volume confirmation)",
		"volume below its mean",
	} {
		if strings.Contains(prompt, gone) {
			t.Errorf("prompt still contains retired volume wording %q", gone)
		}
	}
	// The stop-placement rule moved from 4 to 5; the pricing-mode
	// cross-reference must follow it.
	if !strings.Contains(prompt, "5. Stop placement order:") {
		t.Error("stop placement rule not renumbered to 5")
	}
}
