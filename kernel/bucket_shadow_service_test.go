package kernel

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestGradeShadowSignal1m_MakerMaturityClosedBarsCompletenessAnd95BpsPlusFunding(t *testing.T) {
	if DefaultShadowMaturityBuffer != 12*time.Minute {
		t.Fatalf("DefaultShadowMaturityBuffer = %s, want 12m0s", DefaultShadowMaturityBuffer)
	}
	if math.Abs(DefaultShadowMakerRoundTripFee-0.00095) > 1e-12 {
		t.Fatalf("DefaultShadowMakerRoundTripFee = %.8f, want 0.00095 (9.5 bps)", DefaultShadowMakerRoundTripFee)
	}

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "shadow_grader_p1t3.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	// -------------------------------------------------------------------------
	// Part 1: End-to-end SQLite GradePendingOnce maturity buffer (+12h12m),
	// closed-bar filter, late t0+9m Maker fill catching t0+12h07m SL wick,
	// takerBars[0].Open entry/SL anchor vs resting sig.EntryRefPrice Maker limit,
	// 9.5 bps Maker friction, and realized hold-period funding deduction.
	// -------------------------------------------------------------------------
	t0 := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC) // 04:00 UTC -> crosses 08:00 & 16:00 UTC settlements!
	md := st.MarketData()

	// Seed continuous 5m market_snapshots across [03:50, 16:15] so 8h funding
	// boundary crossings at 08:00 (+0.0004) and 16:00 (+0.0002) are resolved
	// while off-boundary 5m polling rows (e.g. 12:00 = +0.0099) are not double-counted.
	var snapBatch []store.MarketSnapshot
	for m := -10; m <= 735; m += 5 {
		at := t0.Add(time.Duration(m) * time.Minute)
		rate := 0.0009 // off-boundary accruing rate
		switch at {
		case t0.Add(4 * time.Hour), t0.Add(4*time.Hour - 5*time.Minute): // 08:00 UTC settlement
			rate = 0.0004
		case t0.Add(12 * time.Hour), t0.Add(12*time.Hour - 5*time.Minute): // 16:00 UTC settlement
			rate = 0.0002
		}
		snapBatch = append(snapBatch,
			store.MarketSnapshot{
				CapturedAt:  at,
				Symbol:      "LATEFILLUSDT",
				LastPrice:   100.0,
				MarkPrice:   100.0,
				QuoteVolume: 40_000_000,
				FundingRate: rate,
			},
			store.MarketSnapshot{
				CapturedAt:  at,
				Symbol:      "CARRYWINUSDT",
				LastPrice:   100.0,
				MarkPrice:   100.0,
				QuoteVolume: 40_000_000,
				FundingRate: rate,
			},
			store.MarketSnapshot{
				CapturedAt:  at,
				Symbol:      "INCOMPUSDT",
				LastPrice:   100.0,
				MarkPrice:   100.0,
				QuoteVolume: 40_000_000,
				FundingRate: 0.0001,
			},
		)
	}
	if err := md.SaveSnapshots(snapBatch); err != nil {
		t.Fatalf("save funding snapshots: %v", err)
	}

	// Signal A (`LATEFILLUSDT`, LONG):
	//   - Pre-hour snapshot EntryRefPrice = 100.00, StopDistance = 4.00 (sig.StopLoss = 96.00).
	//   - Minute 0 (04:00): Open = 100.50 (> 100.00, so BUY GTX @ 100.00 does NOT cross!).
	//     Taker anchors entry to open0 = 100.50 and Taker SL to 100.50 - 4.00 = 96.50.
	//   - Minute 5 (04:05): Low = 96.40 (<= 96.50 Taker SL -> Taker stops out at 04:06 before 08:00 funding!),
	//     which ALSO touches/crosses 100.00 so Maker fills at minute 9? Wait: if minute 5 hits 96.40 <= 100.00,
	//     Maker would fill at minute 5! To test Maker filling specifically at minute 9 (t0+9m = 04:09):
	//     * Minutes 0..8: price stays in [100.10, 101.00] (above 100.00).
	//     * Minute 9 (04:09): Low = 99.95 <= 100.00 -> Maker fills at t0+9m (04:09:00)!
	//     * Minute 30 (04:30): Low = 96.40 (<= 96.50 Taker SL, > 96.00 Maker SL!) -> Taker stops out at 04:31
	//       (0 funding crossings in (04:00, 04:31]), while Maker (SL = 96.00) survives!
	//     * Minute 727 (16:07 = t0 + 12h07m, inside Maker's [04:09, 16:09) 12h hold window!):
	//       Low = 95.80 <= 96.00 -> Maker hits SL at 16:08 (crossing BOTH 08:00 and 16:00 funding settlements!).
	sigLate := &store.BucketShadowSignal{
		BucketID:             store.BucketIDP47H1,
		RuleHash:             "p1t3_test",
		Symbol:               "LATEFILLUSDT",
		Direction:            "long",
		EvalHourUnix:         t0.Unix(),
		TriggerTime:          t0.Add(15 * time.Second),
		SnapshotAt:           t0.Add(-1 * time.Minute),
		EntryRefPrice:        100.0,
		MarkPrice:            100.0,
		ATR14_1h:             2.0,
		StopDistance:         4.0,
		StopLoss:             96.0,
		TimeExitHours:        12.0,
		MakerEntryConfigured: true,
		QuoteVolume24h:       40_000_000,
		FundingRate:          -0.0001,
	}
	if err := st.BucketShadow().UpsertSignal(sigLate); err != nil {
		t.Fatalf("upsert sigLate: %v", err)
	}

	// Signal B (`CARRYWINUSDT`, LONG):
	//   - EntryRefPrice = 100.00, open0 = 100.00, StopDistance = 4.00 (stopPct = 0.04).
	//   - Maker fills at t0+2m (04:02); both Taker (16:00) and Maker (16:02) exit at Close = 108.00 (+2.00R gross).
	//   - Both cross 08:00 (+0.0004) and 16:00 (+0.0002) -> total rate = +0.0006 -> fundingR = 0.0006 / 0.04 = +0.015R.
	//   - TakerNetR = 2.00 - (0.0015 / 0.04) - 0.015 = 1.9475R.
	//   - MakerNetR = 2.00 - (0.00095 / 0.04) - 0.015 = 1.96125R.
	sigWin := *sigLate
	sigWin.ID = 0
	sigWin.Symbol = "CARRYWINUSDT"
	if err := st.BucketShadow().UpsertSignal(&sigWin); err != nil {
		t.Fatalf("upsert sigWin: %v", err)
	}

	// Signal C (`INCOMPUSDT`, LONG):
	//   - Only 500 1m bars returned (< 648 = 90% of 720) with no SL touch -> must stay 'pending' up to +48h, then expire!
	sigIncomp := *sigLate
	sigIncomp.ID = 0
	sigIncomp.Symbol = "INCOMPUSDT"
	if err := st.BucketShadow().UpsertSignal(&sigIncomp); err != nil {
		t.Fatalf("upsert sigIncomp: %v", err)
	}

	currentNow := t0.Add(12*time.Hour + 3*time.Minute)
	svc := NewBucketShadowService(st, localdata.NewProvider(md), BucketShadowConfig{
		Enabled:        true,
		EnabledBuckets: map[string]bool{store.BucketIDP47H1: true},
		NowFunc:        func() time.Time { return currentNow },
		Fetch1mKlines: func(symbol string, startMs, endMs int64, limit int) ([]market.Kline, error) {
			var kl []market.Kline
			switch symbol {
			case "LATEFILLUSDT":
				for m := 0; m < 735; m++ {
					ot := t0.UnixMilli() + int64(m)*60_000
					b := market.Kline{OpenTime: ot, Open: 100.40, High: 100.80, Low: 100.15, Close: 100.40, Volume: 100}
					switch m {
					case 0:
						b.Open, b.High, b.Low, b.Close = 100.50, 100.90, 100.20, 100.45
					case 9:
						b.Low = 99.95 // fills resting BUY GTX @ 100.00 at t0+9m
					case 30:
						b.Low = 96.40 // <= 96.50 Taker SL (open0-1R), > 96.00 Maker SL (entryRef-1R)
					case 727:
						b.Low = 95.80 // <= 96.00 Maker SL at t0+12h07m!
					}
					kl = append(kl, b)
				}
				// Append an unclosed forming candle right at currentNow (OpenTime + 60_000 > currentNow)
				// with wild values to prove unclosed bars are stripped.
				unclosedOpenMs := currentNow.Truncate(time.Minute).UnixMilli()
				kl = append(kl, market.Kline{
					OpenTime: unclosedOpenMs, Open: 100.0, High: 999999.0, Low: 0.01, Close: 999999.0, Volume: 1,
				})
			case "CARRYWINUSDT":
				for m := 0; m < 732; m++ {
					ot := t0.UnixMilli() + int64(m)*60_000
					b := market.Kline{OpenTime: ot, Open: 100.0, High: 108.5, Low: 99.5, Close: 108.0, Volume: 100}
					if m < 2 {
						b.Low = 100.05 // Maker fills on minute 2 when Low dips to 99.5 <= 100.0
						b.Open = 100.0
					}
					kl = append(kl, b)
				}
				// Poison unclosed bar right at currentNow
				unclosedOpenMs := currentNow.Truncate(time.Minute).UnixMilli()
				kl = append(kl, market.Kline{
					OpenTime: unclosedOpenMs, Open: 108.0, High: 109.0, Low: 1.0, Close: 1.0, Volume: 1,
				})
			case "INCOMPUSDT":
				for m := 0; m < 500; m++ {
					ot := t0.UnixMilli() + int64(m)*60_000
					kl = append(kl, market.Kline{OpenTime: ot, Open: 100.0, High: 102.0, Low: 99.0, Close: 101.0, Volume: 50})
				}
			}
			return kl, nil
		},
	})

	// 1. At t0 + 12h03m and t0 + 12h11m59s (< t0 + 12h12m), NO signals may be released!
	for _, early := range []time.Time{
		t0.Add(12*time.Hour + 3*time.Minute),
		t0.Add(12*time.Hour + 11*time.Minute + 59*time.Second),
	} {
		currentNow = early
		n, gErr := svc.GradePendingOnce(early)
		if gErr != nil || n != 0 {
			t.Fatalf("at %s (< t0+12h12m), expected 0 graded signals, got n=%d err=%v", early.Format(time.RFC3339), n, gErr)
		}
	}

	// 2. At exact t0 + 12h12m30s (so 16:12 candle is forming at 16:12:00..16:13:00 and stripped,
	//    while all [04:00..16:11] 1m bars are closed): LATEFILLUSDT and CARRYWINUSDT grade cleanly,
	//    while INCOMPUSDT (500 < 648 bars) stays 'pending'!
	currentNow = t0.Add(12*time.Hour + 12*time.Minute + 30*time.Second)
	n, err := svc.GradePendingOnce(currentNow)
	if err != nil || n != 2 {
		t.Fatalf("at t0+12h12m30s, expected 2 graded signals (INCOMPUSDT kept pending), got n=%d err=%v", n, err)
	}

	rows, err := st.BucketShadow().ListSignalsByBucket(store.BucketIDP47H1, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("expected 3 rows in DB, got %d err=%v", len(rows), err)
	}
	bySym := make(map[string]store.BucketShadowSignal, len(rows))
	for _, r := range rows {
		bySym[r.Symbol] = r
	}

	// Verify LATEFILLUSDT:
	//   - Taker anchored to open0=100.50 -> SL at 96.50 hit at minute 30 (04:31 exit, 0 funding settlements):
	//     TakerGrossR = -1.0, TakerStopPct = 4.0/100.50, TakerNetR = -1.0 - 0.0015/(4.0/100.50), FundingR = 0.
	//   - Maker filled at minute 9 (04:09) @ 100.00 -> survived minute 30 (96.40 > 96.00) -> hit SL at minute 727 (16:07, exit 16:08):
	//     MakerGrossR = -1.0, MakerStopPct = 0.04, MakerFundingR = (0.0004+0.0002)/0.04 = +0.015,
	//     MakerNetR = -1.0 - (0.00095/0.04) - 0.015 = -1.0 - 0.02375 - 0.015 = -1.03875!
	lateRow := bySym["LATEFILLUSDT"]
	if lateRow.Status != store.BucketShadowStatusGraded {
		t.Fatalf("LATEFILLUSDT expected graded, got %+v", lateRow)
	}
	wantLateTakerNet := -1.0 - (0.0015 / (4.0 / 100.50))
	wantLateMakerNet := -1.0 - (0.00095 / 0.04) - 0.015
	if lateRow.TakerExitReason != "stop_loss" ||
		math.Abs(lateRow.TakerExitPrice-96.50) > 1e-6 ||
		lateRow.TakerGrossR == nil || math.Abs(*lateRow.TakerGrossR-(-1.0)) > 1e-6 ||
		lateRow.TakerNetR == nil || math.Abs(*lateRow.TakerNetR-wantLateTakerNet) > 1e-6 ||
		math.Abs(lateRow.FundingR-0.0) > 1e-9 {
		t.Fatalf("LATEFILLUSDT Taker anchor/SL/funding mismatch: %+v (wantNet=%.6f)", lateRow, wantLateTakerNet)
	}
	if !lateRow.MakerSimFilled || lateRow.MakerSimStatus != store.MakerSimStatusFilled ||
		lateRow.MakerFillTimeUnix != t0.Add(9*time.Minute).Unix() ||
		lateRow.MakerExitReason != "stop_loss" ||
		math.Abs(lateRow.MakerExitPrice-96.0) > 1e-6 ||
		lateRow.MakerGrossR == nil || math.Abs(*lateRow.MakerGrossR-(-1.0)) > 1e-6 ||
		lateRow.MakerNetR == nil || math.Abs(*lateRow.MakerNetR-wantLateMakerNet) > 1e-6 {
		t.Fatalf("LATEFILLUSDT Maker 12h07m SL / 9.5bps+funding mismatch: %+v (wantMakerNet=%.6f)", lateRow, wantLateMakerNet)
	}

	// Verify CARRYWINUSDT:
	//   - FundingR = (0.0004 + 0.0002) / 0.04 = +0.015 persisted to SQLite `funding_r`.
	//   - TakerNetR = 2.00 - 0.0375 - 0.015 = 1.9475.
	//   - MakerNetR = 2.00 - 0.02375 - 0.015 = 1.96125.
	winRow := bySym["CARRYWINUSDT"]
	if winRow.Status != store.BucketShadowStatusGraded ||
		math.Abs(winRow.FundingR-0.015) > 1e-6 ||
		winRow.TakerNetR == nil || math.Abs(*winRow.TakerNetR-1.9475) > 1e-6 ||
		winRow.MakerNetR == nil || math.Abs(*winRow.MakerNetR-1.96125) > 1e-6 {
		t.Fatalf("CARRYWINUSDT 9.5bps + funding_r persistence mismatch: %+v", winRow)
	}

	// Verify INCOMPUSDT remains 'pending' at +20h, then transitions to 'expired' past +12h+48h!
	if bySym["INCOMPUSDT"].Status != store.BucketShadowStatusPending {
		t.Fatalf("INCOMPUSDT (<648 bars) must stay pending, got %+v", bySym["INCOMPUSDT"])
	}
	currentNow = t0.Add(20 * time.Hour)
	if n20, err20 := svc.GradePendingOnce(currentNow); err20 != nil || n20 != 0 {
		t.Fatalf("INCOMPUSDT must stay pending inside 48h retry grace: n=%d err=%v", n20, err20)
	}
	currentNow = t0.Add(12*time.Hour + 48*time.Hour + 2*time.Minute)
	_, _ = svc.GradePendingOnce(currentNow)
	rowsAfterExp, _ := st.BucketShadow().ListSignalsByBucket(store.BucketIDP47H1, 10)
	for _, r := range rowsAfterExp {
		if r.Symbol == "INCOMPUSDT" && r.Status != store.BucketShadowStatusExpired {
			t.Fatalf("expected INCOMPUSDT expired past +48h grace, got %+v", r)
		}
	}

	// -------------------------------------------------------------------------
	// Part 2: Pure GradeShadowSignal1m edge cases:
	//   (a) Contiguous prefix SL exception (<648 bars allowed ONLY when prefix from t0 is contiguous),
	//   (b) 4h funding boundary crossings (04:00/08:00/12:00) & SHORT positive-funding rebate (`fundingR < 0`),
	//   (c) Unclosed forming bar exclusion on time_exit.
	// -------------------------------------------------------------------------
	shortSig := store.BucketShadowSignal{
		Symbol:        "SHORT4HUSDT",
		Direction:     "short",
		EvalHourUnix:  time.Date(2026, 12, 12, 2, 0, 0, 0, time.UTC).Unix(), // 02:00 -> 14:00 UTC
		EntryRefPrice: 50.0,
		StopDistance:  2.0, // 4% stop
		StopLoss:      52.0,
		TimeExitHours: 12.0,
	}
	tShort0 := time.Unix(shortSig.EvalHourUnix, 0).UTC()

	// Contiguous 20-bar prefix hitting SHORT SL (High >= 52.0) at minute 5 with Maker wouldCross (Open 50.2 > 50.0):
	var contigSLBars []market.Kline
	for m := 0; m < 20; m++ {
		ot := tShort0.UnixMilli() + int64(m)*60_000
		b := market.Kline{OpenTime: ot, Open: 50.0, High: 50.4, Low: 49.8, Close: 50.1}
		if m == 0 {
			b.Open = 50.20 // Open > 50.0 -> SELL GTX wouldCross! (Taker SL = 50.20 + 2.0 = 52.20)
		}
		if m == 5 {
			b.High = 52.30 // >= 52.20 Taker SL
		}
		contigSLBars = append(contigSLBars, b)
	}
	gContig, okContig := GradeShadowSignal1m(shortSig, contigSLBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, tShort0.Add(12*time.Hour+15*time.Minute))
	if !okContig || gContig.TakerExitReason != "stop_loss" || gContig.MakerSimStatus != store.MakerSimStatusWouldCross {
		t.Fatalf("expected contiguous prefix SL (<648 bars) to grade cleanly, got ok=%v grade=%+v", okContig, gContig)
	}

	// Remove minute 2 from the 20-bar prefix -> non-contiguous gap BEFORE SL on <648 bars must return ok=false!
	gappedSLBars := append([]market.Kline{}, contigSLBars[:2]...)
	gappedSLBars = append(gappedSLBars, contigSLBars[3:]...)
	if _, okGap := GradeShadowSignal1m(shortSig, gappedSLBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, tShort0.Add(12*time.Hour+15*time.Minute)); okGap {
		t.Fatalf("expected non-contiguous <648-bar prefix before SL to return ok=false")
	}

	// Full 720-bar SHORT hold [02:00, 14:00] with 4h settled funding rows at 04:00 (+0.0002), 08:00 (+0.0003), 12:00 (+0.0001):
	// SHORT receives positive funding -> fundingR = -(0.0002 + 0.0003 + 0.0001) / 0.04 = -0.015R (rebate increases NetR!).
	var fullShortBars []market.Kline
	for m := 0; m < 720; m++ {
		ot := tShort0.UnixMilli() + int64(m)*60_000
		b := market.Kline{OpenTime: ot, Open: 50.0, High: 50.1, Low: 47.9, Close: 48.0} // +1.00R gross
		if m > 0 {
			b.High = 49.5
		}
		fullShortBars = append(fullShortBars, b)
	}
	discrete4hSnaps := []store.MarketSnapshot{
		{CapturedAt: time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC), Symbol: "SHORT4HUSDT", FundingRate: 0.0002},
		{CapturedAt: time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC), Symbol: "SHORT4HUSDT", FundingRate: 0.0003},
		{CapturedAt: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC), Symbol: "SHORT4HUSDT", FundingRate: 0.0001},
	}
	g4h, ok4h := GradeShadowSignal1m(shortSig, fullShortBars, DefaultShadowTakerRoundTripFee, DefaultShadowMakerRoundTripFee, 10, tShort0.Add(12*time.Hour+12*time.Minute), discrete4hSnaps...)
	if !ok4h {
		t.Fatalf("expected 720-bar 4h-funding SHORT to grade cleanly")
	}
	// Gross = +1.00R; fundingR = -0.0006 / 0.04 = -0.015R;
	// TakerNetR = 1.00 - 0.0375 - (-0.015) = 0.9775R; MakerNetR = 1.00 - 0.02375 - (-0.015) = 0.99125R.
	if math.Abs(g4h.FundingR-(-0.015)) > 1e-6 ||
		math.Abs(g4h.TakerNetR-0.9775) > 1e-6 ||
		g4h.MakerNetR == nil || math.Abs(*g4h.MakerNetR-0.99125) > 1e-6 {
		t.Fatalf("4h SHORT funding rebate mismatch: %+v (makerNet=%v)", g4h, g4h.MakerNetR)
	}
}

func TestBucketShadow_B2B5TargetCohortDetectsMissingOIAndRetriesTransient1hError(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "shadow_h5_guard_p1t3.db")
	jsonlPath := filepath.Join(tmpDir, "shadow_h5_guard.jsonl")

	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	logBuf := &syncLogBuffer{}
	prevOut := logger.Log.Out
	logger.Log.SetOutput(io.MultiWriter(prevOut, logBuf))
	defer logger.Log.SetOutput(prevOut)

	md := st.MarketData()
	evalHour := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// Seed universe for Hour 12:00 UTC (with ZERO pre-populated Bars1h):
	//   - 4 B2 compressed coils (QV=$15M, High24-Low24=6.0, ATR14=1.2, ATR56=1.8 -> ATR14/56=0.667<=0.80, Range/56=3.33<=3.8):
	//       * COILREADY1USDT, COILREADY2USDT: complete 6h OI (+5% >= +3%) + LS + 48 flow buckets (both ready; COILREADY1 fires B2 LONG!)
	//       * COILMISSOI1USDT, COILMISSOI2USDT: nil OI in both tables -> must enter B2 TargetCohortEligibleN (4) while keeping TargetCohortReadyN = 2 (50.0%!)
	//   - 4 B5 >=2.5 ATR 4h movers (QV=$25M, t-4h price=106 -> t price=100, ATR14=2.0 -> |zDP|=3.0>=2.5):
	//       * MOVERREADY1USDT, MOVERREADY2USDT: complete 4h OI (-7% <= -5%) + 12 closed 1h flow buckets (both ready; MOVERREADY1 fires B5 LONG!)
	//       * MOVERMISSOI1USDT, MOVERMISSOI2USDT: nil OI in both tables -> must enter B5 TargetCohortEligibleN (4) while keeping TargetCohortReadyN = 2 (50.0%!)
	seedUniverseAtHour := func(h time.Time) {
		oi100 := 100_000.0
		oi105 := 105_000.0
		oiVal105 := 10_500_000.0
		oi93 := 93_000.0
		oiVal93 := 9_300_000.0

		// Historical t-6h (for B2) and t-4h (for B5) snapshots
		hist6h := []store.MarketSnapshot{
			{CapturedAt: h.Add(-6 * time.Hour), Symbol: "COILREADY1USDT", LastPrice: 99.5, QuoteVolume: 15_000_000, OpenInterest: &oi100},
			{CapturedAt: h.Add(-6 * time.Hour), Symbol: "COILREADY2USDT", LastPrice: 99.5, QuoteVolume: 15_000_000, OpenInterest: &oi100},
			{CapturedAt: h.Add(-6 * time.Hour), Symbol: "COILMISSOI1USDT", LastPrice: 99.5, QuoteVolume: 15_000_000},
			{CapturedAt: h.Add(-6 * time.Hour), Symbol: "COILMISSOI2USDT", LastPrice: 99.5, QuoteVolume: 15_000_000},
		}
		hist4h := []store.MarketSnapshot{
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "MOVERREADY1USDT", LastPrice: 106.0, QuoteVolume: 25_000_000, OpenInterest: &oi100},
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "MOVERREADY2USDT", LastPrice: 106.0, QuoteVolume: 25_000_000, OpenInterest: &oi100},
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "MOVERMISSOI1USDT", LastPrice: 106.0, QuoteVolume: 25_000_000},
			{CapturedAt: h.Add(-4 * time.Hour), Symbol: "MOVERMISSOI2USDT", LastPrice: 106.0, QuoteVolume: 25_000_000},
		}
		curAt := h.Add(-30 * time.Second)
		curSnaps := []store.MarketSnapshot{
			// Coils ($15M QV < $20M B5 floor, so coils are eligible ONLY in B2, keeping B2 and B5 target cohorts clean!)
			{CapturedAt: curAt, Symbol: "COILREADY1USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 103.0, LowPrice: 97.0, QuoteVolume: 15_000_000, FundingRate: 0.0001, OpenInterest: &oi105, OpenInterestVal: &oiVal105},
			{CapturedAt: curAt, Symbol: "COILREADY2USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 103.0, LowPrice: 97.0, QuoteVolume: 15_000_000, FundingRate: 0.0004, OpenInterest: &oi105, OpenInterestVal: &oiVal105}, // ready DB, funding outside B2 calm band -> no fire
			{CapturedAt: curAt, Symbol: "COILMISSOI1USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 103.0, LowPrice: 97.0, QuoteVolume: 15_000_000, FundingRate: 0.0001},
			{CapturedAt: curAt, Symbol: "COILMISSOI2USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 103.0, LowPrice: 97.0, QuoteVolume: 15_000_000, FundingRate: 0.0001},
			// 4h Movers ($25M QV, wide 24h range High=115 Low=90 -> Range/56 = 12.5 > 3.8 so NOT compressed coils in B2!)
			{CapturedAt: curAt, Symbol: "MOVERREADY1USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 115.0, LowPrice: 90.0, QuoteVolume: 25_000_000, FundingRate: -0.0001, OpenInterest: &oi93, OpenInterestVal: &oiVal93},
			{CapturedAt: curAt, Symbol: "MOVERREADY2USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 115.0, LowPrice: 90.0, QuoteVolume: 25_000_000, FundingRate: -0.0001, OpenInterest: &oi93, OpenInterestVal: &oiVal93},
			{CapturedAt: curAt, Symbol: "MOVERMISSOI1USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 115.0, LowPrice: 90.0, QuoteVolume: 25_000_000, FundingRate: -0.0001},
			{CapturedAt: curAt, Symbol: "MOVERMISSOI2USDT", LastPrice: 100.0, MarkPrice: 100.0, HighPrice: 115.0, LowPrice: 90.0, QuoteVolume: 25_000_000, FundingRate: -0.0001},
		}
		for _, b := range [][]store.MarketSnapshot{hist6h, hist4h, curSnaps} {
			if sErr := md.SaveSnapshots(b); sErr != nil {
				t.Fatalf("save snapshots for %s: %v", h, sErr)
			}
		}

		var flowRows []store.FlowStatsSnapshot
		allSyms := []string{
			"COILREADY1USDT", "COILREADY2USDT", "COILMISSOI1USDT", "COILMISSOI2USDT",
			"MOVERREADY1USDT", "MOVERREADY2USDT", "MOVERMISSOI1USDT", "MOVERMISSOI2USDT",
		}
		for i := 0; i < 48; i++ {
			ts := h.Add(-time.Duration(i+1) * 5 * time.Minute).Unix()
			for _, sym := range allSyms {
				nf := 5_000.0
				if sym == "MOVERREADY2USDT" {
					nf = -5_000.0 // same sign as dP<0 -> ready DB, does not fire B5 reversal
				}
				flowRows = append(flowRows, store.FlowStatsSnapshot{
					Exchange: "binance", Symbol: sym, Ts: ts, NetFlowQuote: &nf,
				})
			}
		}
		if fErr := md.SaveFlowStats(flowRows, store.FlowStatsComputedColumns); fErr != nil {
			t.Fatalf("save flow computed: %v", fErr)
		}
		gls, tls := 1.00, 1.18 // top - global = +0.18 >= 0.10
		var lsRows []store.FlowStatsSnapshot
		for _, sym := range allSyms {
			lsRows = append(lsRows, store.FlowStatsSnapshot{
				Exchange: "binance", Symbol: sym, Ts: h.Add(-5 * time.Minute).Unix(),
				GlobalLSAccount: &gls, TopLSPosition: &tls,
			})
		}
		if lErr := md.SaveFlowStats(lsRows, store.FlowStatsCoreOfficialColumns); lErr != nil {
			t.Fatalf("save flow official LS: %v", lErr)
		}
	}

	seedUniverseAtHour(evalHour)

	var (
		fetchMu        sync.Mutex
		callsBySym     = make(map[string][]int) // symbol -> requested limits
		failSym        = "COILREADY1USDT"
		shouldFailSym  = true
		activeWorkers  atomic.Int32
		maxSeenWorkers atomic.Int32
		curWallClock   = evalHour.Add(15 * time.Second)
	)

	svc := NewBucketShadowService(st, localdata.NewProvider(md), BucketShadowConfig{
		Enabled: true,
		EnabledBuckets: map[string]bool{
			store.BucketIDP47H5:     true,
			store.BucketIDB5OIFlush: true,
		},
		LogFilePath: jsonlPath,
		NowFunc:     func() time.Time { return curWallClock },
		Fetch1hKlines: func(symbol string, limit int) ([]market.Kline, error) {
			cur := activeWorkers.Add(1)
			for {
				prev := maxSeenWorkers.Load()
				if cur <= prev || maxSeenWorkers.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond) // overlap goroutines to exercise N=4 semaphore bound
			activeWorkers.Add(-1)

			fetchMu.Lock()
			callsBySym[symbol] = append(callsBySym[symbol], limit)
			failNow := shouldFailSym && symbol == failSym
			hAnchor := curWallClock.UTC().Truncate(time.Hour)
			fetchMu.Unlock()

			if failNow {
				return nil, fmt.Errorf("simulated transient HTTP 503 on %s", symbol)
			}

			isCoil := strings.HasPrefix(symbol, "COIL")
			totalBars := limit
			if totalBars < 3 {
				totalBars = 3
			}
			// Build `totalBars` completed 1h bars ending at hAnchor (plus 1 forming bar at hAnchor to verify stripping).
			kl := make([]market.Kline, 0, totalBars+1)
			for i := totalBars; i >= 1; i-- {
				ot := hAnchor.Add(-time.Duration(i) * time.Hour).UnixMilli()
				tr := 2.0
				if isCoil && i <= 14 {
					tr = 1.2 // ATR14 = 1.2, ATR56 = 1.8 -> ratio = 0.667 <= 0.80
				}
				kl = append(kl, market.Kline{
					OpenTime: ot, Open: 100.0, High: 100.0 + tr/2, Low: 100.0 - tr/2, Close: 100.0, Volume: 1000,
				})
			}
			// Poison forming bar at hAnchor
			kl = append(kl, market.Kline{
				OpenTime: hAnchor.UnixMilli(), Open: 100.0, High: 99999.0, Low: 1.0, Close: 50000.0, Volume: 9999,
			})
			return kl, nil
		},
	})

	// 1. Tick 1 at 12:00:15 (< HH:04:30): COILREADY1USDT (a Pass-1 B2 candidate) fails Fetch1hKlines!
	//    Must return Deferred=true WITHOUT advancing lastEvaluatedHour, log deduplicated deferral,
	//    and respect bounded N=4 worker semaphore.
	rep1, err := svc.EvaluateHourOnce(curWallClock)
	if err != nil || !rep1.Deferred || rep1.SignalsSaved != 0 {
		t.Fatalf("Tick 1 expected Deferred=true on transient 1h error before HH:04:30, got rep=%+v err=%v", rep1, err)
	}
	if maxSeen := maxSeenWorkers.Load(); maxSeen > DefaultShadow1hFetchConcurrency || maxSeen < 2 {
		t.Fatalf("expected parallel N<=4 1h fetch workers (2..4), saw max=%d", maxSeen)
	}
	// Duplicate tick with identical defer reason at 12:00:30 must deduplicate JSONL/log output.
	curWallClock = evalHour.Add(30 * time.Second)
	rep1Dup, err := svc.EvaluateHourOnce(curWallClock)
	if err != nil || !rep1Dup.Deferred {
		t.Fatalf("Tick 1b expected Deferred=true, got rep=%+v err=%v", rep1Dup, err)
	}
	if strings.Count(logBuf.String(), "deferred at") != 1 {
		t.Fatalf("expected deduplicated logger.Infof deferral line (count=1), got logs:\n%s", logBuf.String())
	}

	// 2. Tick 2 at 12:00:45: transient 1h kline failure clears -> retries ONLY COILREADY1USDT
	//    (7 siblings are already warm in bars1hCache!), saves B2 + B5 signals, and catches
	//    50.0% target-cohort OI starvation on BOTH B2 and B5 ("The H5 Guard")!
	fetchMu.Lock()
	shouldFailSym = false
	callsBeforeTick2 := len(callsBySym["COILMISSOI1USDT"])
	fetchMu.Unlock()

	curWallClock = evalHour.Add(45 * time.Second)
	rep2, err := svc.EvaluateHourOnce(curWallClock)
	if err != nil || rep2.Deferred || rep2.SignalsSaved != 2 {
		t.Fatalf("Tick 2 expected 2 signals saved (COILREADY1 B2 + MOVERREADY1 B5), got rep=%+v err=%v", rep2, err)
	}

	fetchMu.Lock()
	if len(callsBySym["COILMISSOI1USDT"]) != callsBeforeTick2 {
		t.Fatalf("expected warm bars1hCache hit (0 re-fetches) for COILMISSOI1USDT on Tick 2, got %v", callsBySym["COILMISSOI1USDT"])
	}
	if gotCalls := callsBySym["COILREADY1USDT"]; len(gotCalls) != 3 { // Tick 1, Tick 1b, Tick 2
		t.Fatalf("expected COILREADY1USDT retried across ticks until success (3 calls), got %v", gotCalls)
	}
	fetchMu.Unlock()

	b2Tel := rep2.BucketTelemetry[store.BucketIDP47H5]
	if b2Tel.TargetCohortEligibleN != 4 || b2Tel.TargetCohortReadyN != 2 ||
		math.Abs(b2Tel.TargetCohortDataReadyPct-50.0) > 1e-6 || !b2Tel.CoverageCompromised || !b2Tel.ConservationOK {
		t.Fatalf("B2 H5 Guard failed to detect missing OI on non-surviving coils (want 2/4 = 50.0%%, compromised=true): %+v", b2Tel)
	}

	b5Tel := rep2.BucketTelemetry[store.BucketIDB5OIFlush]
	if b5Tel.TargetCohortEligibleN != 4 || b5Tel.TargetCohortReadyN != 2 ||
		math.Abs(b5Tel.TargetCohortDataReadyPct-50.0) > 1e-6 || !b5Tel.CoverageCompromised || !b5Tel.ConservationOK {
		t.Fatalf("B5 target-cohort guard failed to detect missing OI on non-surviving 4h movers (want 2/4 = 50.0%%, compromised=true): %+v", b5Tel)
	}

	// 3. Next Hour (13:00:15 UTC): latest cached completed 1h bar is 11:00 == evalHour - 2h ->
	//    must refresh incrementally with limit=3 (DefaultShadow1hIncrementalLimit) instead of limit=180!
	nextHour := evalHour.Add(time.Hour)
	seedUniverseAtHour(nextHour)
	curWallClock = nextHour.Add(15 * time.Second)
	rep3, err := svc.EvaluateHourOnce(curWallClock)
	if err != nil || rep3.Deferred {
		t.Fatalf("Hour 13:00 evaluation failed: rep=%+v err=%v", rep3, err)
	}
	fetchMu.Lock()
	coilHistory := callsBySym["COILMISSOI1USDT"]
	if len(coilHistory) != 2 || coilHistory[0] != DefaultShadow1hKlineLimit || coilHistory[1] != DefaultShadow1hIncrementalLimit {
		t.Fatalf("expected [180, 3] warm + incremental limits on COILMISSOI1USDT, got %v", coilHistory)
	}
	fetchMu.Unlock()

	// 4. Past HH:04:30 (15:05:00 UTC, cold 2h gap so cache requires refresh) with persistent 1h error:
	//    must NOT defer past HH:04:30, and must decrement DataReadyN instead of overwriting to 100%!
	hour15 := evalHour.Add(4 * time.Hour) // 16:00 UTC (>3h gap from 13:00 forces fresh fetch)
	seedUniverseAtHour(hour15)
	fetchMu.Lock()
	failSym = "COILREADY1USDT"
	shouldFailSym = true
	fetchMu.Unlock()
	curWallClock = hour15.Add(5 * time.Minute) // 16:05:00 >= HH:04:30
	rep4, err := svc.EvaluateHourOnce(curWallClock)
	if err != nil || rep4.Deferred {
		t.Fatalf("past HH:04:30 must proceed without deferring: rep=%+v err=%v", rep4, err)
	}
	// Out of 2 B2 DB-ready symbols (COILREADY1, COILREADY2 with 6h OI), COILREADY1 failed 1h fetch ->
	// B2 DataReadyN must decrement from 2 to 1 (and TargetCohortReadyN from 2 to 1), never overwritten to 2!
	if rep4.BucketTelemetry[store.BucketIDP47H5].DataReadyN != 1 ||
		rep4.BucketTelemetry[store.BucketIDP47H5].TargetCohortReadyN != 1 {
		t.Fatalf("expected failed 1h fetch past HH:04:30 to decrement B2 DataReadyN/TargetCohortReadyN from 2 to 1, got %+v",
			rep4.BucketTelemetry[store.BucketIDP47H5])
	}

	// 5. Verify TrailingCoverageSummary when TargetEligibleSum6h == 0 falls back to GlobalDataReadyPct
	//    and sets TargetCohortEmpty = true (never claiming 100.0% on 0/0!).
	if err := st.BucketShadow().SaveHourlyTelemetry(&store.BucketHourlyTelemetryRow{
		BucketID:              "empty_cohort_bucket",
		RuleHash:              "test",
		EvalHourUnix:          hour15.Unix(),
		UniverseTotal:         10,
		EligibleN:             10,
		DataReadyN:            6,
		GlobalDataReadyPct:    60.0,
		TargetCohortEligibleN: 0,
		TargetCohortReadyN:    0,
		ConservationOK:        true,
	}); err != nil {
		t.Fatalf("save empty cohort telemetry: %v", err)
	}
	trailEmpty, err := st.BucketShadow().TrailingCoverageSummary("empty_cohort_bucket", hour15.Unix())
	if err != nil || !trailEmpty.TargetCohortEmpty || math.Abs(trailEmpty.TargetCohortDataReadyPct-60.0) > 1e-6 {
		t.Fatalf("expected TargetCohortEmpty=true and TargetCohortDataReadyPct=60.0%% (globalPct), got %+v err=%v", trailEmpty, err)
	}

	// 6. Verify missed-hour [CRITICAL][BUCKET-SHADOW-MISSED-HOUR] alert (deduplicated) when now >= hourStart + 10m
	//    and lastEvaluatedHour (16:00) < hourStart (17:00)!
	curWallClock = hour15.Add(time.Hour + 10*time.Minute + 5*time.Second) // 17:10:05 UTC
	svc.tickOnce()
	curWallClock = curWallClock.Add(30 * time.Second)
	svc.tickOnce() // second tick in same missed hour must deduplicate

	logs := logBuf.String()
	if gotCount := strings.Count(logs, "[CRITICAL][BUCKET-SHADOW-MISSED-HOUR]"); gotCount != 1 {
		t.Fatalf("expected exactly 1 deduplicated [CRITICAL][BUCKET-SHADOW-MISSED-HOUR] error log, got %d in:\n%s", gotCount, logs)
	}
	jsonlBytes, err := os.ReadFile(jsonlPath)
	if err != nil || !strings.Contains(string(jsonlBytes), `"bucket_shadow_deferred"`) || !strings.Contains(string(jsonlBytes), `"bucket_shadow_missed_hour"`) {
		t.Fatalf("expected JSONL log to contain bucket_shadow_deferred and bucket_shadow_missed_hour, err=%v content=%s", err, string(jsonlBytes))
	}
}
