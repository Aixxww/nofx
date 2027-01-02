package kernel

import (
	"nofx/market"
	"testing"
)

func shadowTestData() *market.Data {
	return &market.Data{
		Symbol:       "AAVEUSDT",
		CurrentPrice: 88.23,
		TimeframeData: map[string]*market.TimeframeSeriesData{
			"5m": {Klines: []market.KlineBar{
				{Open: 88.37, High: 88.39, Low: 87.45, Close: 87.53},
				{Open: 87.76, High: 88.08, Low: 87.70, Close: 87.99},
			}},
			"15m": {ATR14: 0.60},
		},
	}
}

func TestShadowFormingReboundATRShort(t *testing.T) {
	v, ok := shadowFormingReboundATR(shadowTestData(), "short")
	if !ok {
		t.Fatal("expected ok")
	}
	// (87.99-87.70)/0.60 = 0.483
	if v < 0.47 || v > 0.50 {
		t.Fatalf("rebound=%v want ~0.483", v)
	}
}

func TestShadowFormingReboundATRMissing(t *testing.T) {
	if _, ok := shadowFormingReboundATR(nil, "short"); ok {
		t.Fatal("nil data must not be ok")
	}
	d := shadowTestData()
	d.TimeframeData["15m"].ATR14 = 0
	if _, ok := shadowFormingReboundATR(d, "short"); ok {
		t.Fatal("zero ATR must not be ok")
	}
}

func TestShadowExtensionFlag(t *testing.T) {
	c := &primaryChecks{OK: true, DistATR: -2.54, RSI1h: 25.8}
	if v, ok := shadowExtensionFlag(c, "short"); !ok || v != 1 {
		t.Fatalf("short extended: v=%d ok=%v want 1/true", v, ok)
	}
	c.DistATR = -1.0
	if v, ok := shadowExtensionFlag(c, "short"); !ok || v != 0 {
		t.Fatalf("short normal: v=%d ok=%v want 0/true", v, ok)
	}
	c.DistATR, c.RSI1h = 2.6, 75
	if v, ok := shadowExtensionFlag(c, "long"); !ok || v != 1 {
		t.Fatalf("long extended: v=%d ok=%v want 1/true", v, ok)
	}
	if _, ok := shadowExtensionFlag(nil, "short"); ok {
		t.Fatal("nil checks must not be ok")
	}
}
