package costmap

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"nofx/market"
)

// fakeSources serves deterministic fixture candles: a gentle sine walk
// around 100 with steady volume, so the profile is smooth and centred.
type fakeSources struct {
	klinesErr error
}

func (f *fakeSources) Klines(symbol string, from, to time.Time) ([]market.Kline, error) {
	if f.klinesErr != nil {
		return nil, f.klinesErr
	}
	var out []market.Kline
	for t := from; t.Before(to); t = t.Add(time.Hour) {
		phase := float64(t.Unix()) / 3600
		mid := 100 + 8*math.Sin(phase/24)
		o := mid
		c := 100 + 8*math.Sin((phase+1)/24)
		h := math.Max(o, c) + 0.8
		l := math.Min(o, c) - 0.8
		out = append(out, market.Kline{
			OpenTime: t.UnixMilli(), Open: o, High: h, Low: l, Close: c,
			Volume: 500, QuoteVolume: 500 * mid, CloseTime: t.Add(time.Hour).UnixMilli() - 1,
		})
	}
	return out, nil
}

func (f *fakeSources) MarkOI(symbol string) (float64, float64, bool) {
	return 100, 5e8, true
}

func (f *fakeSources) OIHistory(symbol string, from, to time.Time) []OIHourPoint {
	return nil
}

func TestServiceComputesCalibratedPayloadAndCaches(t *testing.T) {
	svc := NewService(DefaultConfig, &fakeSources{})
	ctx := context.Background()

	p, err := svc.Get(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !p.Estimate {
		t.Fatal("payload must carry estimate=true")
	}
	if len(p.Bins) != DefaultConfig.BinCount {
		t.Fatalf("bins = %d, want %d", len(p.Bins), DefaultConfig.BinCount)
	}
	if !p.Meta.OICalibrated || p.Meta.OIUsed != 5e8 {
		t.Fatalf("meta calibration = %v / %.0f, want true / 5e8", p.Meta.OICalibrated, p.Meta.OIUsed)
	}
	// Each side's cost total ≈ OI notional (3-sig-fig rounding slack 2%).
	var sumL, sumS float64
	for _, b := range p.Bins {
		sumL += b.LongCost
		sumS += b.ShortCost
	}
	if math.Abs(sumL/5e8-1) > 0.02 || math.Abs(sumS/5e8-1) > 0.02 {
		t.Fatalf("calibrated totals = %.0f / %.0f, want ≈5e8 each", sumL, sumS)
	}
	// Liquidation series populated on both sides.
	var liq float64
	for _, b := range p.Bins {
		liq += b.LongLiq + b.ShortLiq
	}
	if liq <= 0 {
		t.Fatal("liquidation estimator produced no fuel")
	}

	p2, err := svc.Get(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("Get (cached): %v", err)
	}
	if !p2.Meta.Cached {
		t.Fatal("second Get within TTL must be served from cache")
	}

	sum := svc.SummaryFor("BTCUSDT")
	if sum == "" {
		t.Fatal("SummaryFor must return the digest for a computed symbol")
	}
	if !strings.Contains(sum, "MODEL ESTIMATE") {
		t.Fatalf("summary must label itself a model estimate, got:\n%s", sum)
	}
	lines := 0
	for _, ch := range sum {
		if ch == '\n' {
			lines++
		}
	}
	if lines < 5 || lines > 9 {
		t.Fatalf("summary lines = %d, want 5–8 content lines (+ trailing newline)", lines)
	}
}

func TestServiceNoData(t *testing.T) {
	svc := NewService(DefaultConfig, &fakeSources{klinesErr: errors.New("boom")})
	if _, err := svc.Get(context.Background(), "BTCUSDT"); err == nil {
		t.Fatal("expected an error when the kline source fails and no cache exists")
	}
	if got := svc.SummaryFor("BTCUSDT"); got != "" {
		t.Fatalf("SummaryFor on failure = %q, want empty", got)
	}
}

// universeSources extends fakeSources with a futures symbol set that
// does not contain the requested symbol.
type universeSources struct {
	fakeSources
	set map[string]bool
}

func (u *universeSources) FuturesSymbols() (map[string]bool, error) {
	return u.set, nil
}

func TestServiceNotSupportedViaUniverseSet(t *testing.T) {
	svc := NewService(DefaultConfig, &universeSources{set: map[string]bool{"BTCUSDT": true}})
	_, err := svc.Get(context.Background(), "SP500")
	if !errors.Is(err, ErrNotSupported) {
		t.Fatalf("err = %v, want ErrNotSupported", err)
	}
}

func TestServiceNotSupportedViaInvalidSymbol(t *testing.T) {
	svc := NewService(DefaultConfig, &fakeSources{klinesErr: market.ErrInvalidSymbol})
	_, err := svc.Get(context.Background(), "SP500")
	if !errors.Is(err, ErrNotSupported) {
		t.Fatalf("err = %v, want ErrNotSupported", err)
	}
}

func TestServiceRealFailureStaysError(t *testing.T) {
	boom := errors.New("boom")
	svc := NewService(DefaultConfig, &fakeSources{klinesErr: boom})
	_, err := svc.Get(context.Background(), "BTCUSDT")
	if !errors.Is(err, boom) || errors.Is(err, ErrNotSupported) {
		t.Fatalf("err = %v, want the original failure", err)
	}
}
