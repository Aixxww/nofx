package kernel

import (
	"strings"
	"testing"
)

// P41: min_confidence becomes a real kernel gate. Until now the value
// was written into the prompt ("confidence ≥ N required") but never
// checked — a self-reported low confidence could open under any
// configured minimum.

func p41OpenDecision(confidence int) Decision {
	return Decision{
		Symbol:          "SOLUSDT",
		Action:          "open_long",
		Leverage:        5,
		PositionSizeUSD: 100,
		StopLoss:        90,
		TakeProfit:      130,
		Confidence:      confidence,
	}
}

func TestP41ConfidenceGateRejectsBelowMinimum(t *testing.T) {
	d := p41OpenDecision(79)
	gates := decisionGateParams{minConfidence: 80, minPositionSize: 12}
	err := validateDecision(&d, 1000, 10, 10, 3, 3, gates)
	if err == nil || !strings.Contains(err.Error(), "min_confidence") {
		t.Fatalf("conf 79 under min 80: err = %v, want min_confidence rejection", err)
	}
}

func TestP41ConfidenceGatePassesAtAndAboveMinimum(t *testing.T) {
	for _, conf := range []int{80, 85, 100} {
		d := p41OpenDecision(conf)
		gates := decisionGateParams{minConfidence: 80, minPositionSize: 12}
		if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
			t.Fatalf("conf %d at/above min 80: err = %v, want pass", conf, err)
		}
	}
}

func TestP41ConfidenceGateDisabledAtZero(t *testing.T) {
	d := p41OpenDecision(10)
	gates := decisionGateParams{minConfidence: 0, minPositionSize: 12}
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("gate disabled (0) with conf 10: err = %v, want pass", err)
	}
}

// The gate must also fire for signal-managed opens: the validator's
// signalManagedExit early return sits before the SL/TP checks, and
// the confidence check must not be trapped behind it (audit fix).
func TestP41ConfidenceGateAppliesToSignalManagedOpens(t *testing.T) {
	d := p41OpenDecision(40)
	d.TakeProfit = 0 // signal-managed opens carry no TP
	gates := decisionGateParams{minConfidence: 80, minPositionSize: 12}
	err := validateDecisionForMode(&d, 1000, 10, 10, 3, 3, true, gates)
	if err == nil || !strings.Contains(err.Error(), "min_confidence") {
		t.Fatalf("signal-managed conf 40 under min 80: err = %v, want min_confidence rejection", err)
	}
	d.Confidence = 90
	if err := validateDecisionForMode(&d, 1000, 10, 10, 3, 3, true, gates); err != nil {
		t.Fatalf("signal-managed conf 90: err = %v, want pass", err)
	}
}

func TestP41ConfidenceGateOnlyAppliesToOpens(t *testing.T) {
	d := Decision{Symbol: "SOLUSDT", Action: "close_long", Confidence: 0}
	gates := decisionGateParams{minConfidence: 80, minPositionSize: 12}
	if err := validateDecision(&d, 1000, 10, 10, 3, 3, gates); err != nil {
		t.Fatalf("close_long must not hit the confidence gate: err = %v", err)
	}
}
