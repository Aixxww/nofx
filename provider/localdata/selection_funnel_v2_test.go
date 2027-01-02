package localdata

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"nofx/store"
)

type funnelTestRepo struct {
	latest    []store.MarketSnapshot
	batches   [][]store.MarketSnapshot
	flowBatch map[string][]store.FlowStatsSnapshot
	kv        map[string]string
}

func (r *funnelTestRepo) LatestSnapshots() ([]store.MarketSnapshot, error) {
	return r.latest, nil
}

func (r *funnelTestRepo) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
	// Intentionally mimic store.SnapshotsNear (which can fall back to earliest/future batch)
	// when SnapshotsAsOf is not used, while causal interface below tests SnapshotsAsOf.
	var best []store.MarketSnapshot
	var bestAt time.Time
	for _, b := range r.batches {
		if len(b) == 0 {
			continue
		}
		bt := batchTime(b)
		if !bt.After(t) && (best == nil || bt.After(bestAt)) {
			best = b
			bestAt = bt
		}
	}
	if best == nil && len(r.batches) > 0 {
		return r.batches[0], nil
	}
	return best, nil
}

func (r *funnelTestRepo) SnapshotsAsOf(t time.Time, maxStale time.Duration) ([]store.MarketSnapshot, error) {
	var best []store.MarketSnapshot
	var bestAt time.Time
	for _, b := range r.batches {
		if len(b) == 0 {
			continue
		}
		bt := batchTime(b)
		if bt.After(t) {
			continue
		}
		if maxStale > 0 && t.Sub(bt) > maxStale {
			continue
		}
		if best == nil || bt.After(bestAt) {
			best = b
			bestAt = bt
		}
	}
	return best, nil
}

func (r *funnelTestRepo) LatestPool() ([]store.AI500PoolEntry, error) { return nil, nil }
func (r *funnelTestRepo) FlowStatsSince(string, string, time.Time) ([]store.FlowStatsSnapshot, error) {
	return nil, nil
}
func (r *funnelTestRepo) FlowStatsWindowBatch(_ string, symbols []string, since, until time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	out := make(map[string][]store.FlowStatsSnapshot)
	for _, s := range symbols {
		for _, row := range r.flowBatch[s] {
			// Repository window query may return rows up to until; caller must also enforce ts <= roundAt.
			if row.Ts >= since.Unix() && row.Ts <= until.Unix()+600 {
				out[s] = append(out[s], row)
			}
		}
	}
	return out, nil
}
func (r *funnelTestRepo) GetSystemConfig(key string) (string, error) {
	if r.kv == nil {
		return "", nil
	}
	return r.kv[key], nil
}
func (r *funnelTestRepo) SetSystemConfig(key, value string) error {
	if r.kv == nil {
		r.kv = make(map[string]string)
	}
	r.kv[key] = value
	return nil
}

func f64p(v float64) *float64 { return &v }

func makeFunnelSnap(sym string, last, mom24, qv, oiUSD, ampPct, clv, funding float64) SymbolSnapshot {
	// Derive LowPrice & HighPrice so (High-Low)/Last*100 == ampPct and (Last-Low)/(High-Low) == clv.
	span := last * (ampPct / 100.0)
	low := last - clv*span
	high := low + span
	var oiPtr, oiValPtr *float64
	if oiUSD > 0 {
		oi := oiUSD / last
		oiPtr = &oi
		oiValPtr = f64p(oiUSD)
	}
	return SymbolSnapshot{
		Symbol:          sym,
		LastPrice:       last,
		MarkPrice:       last,
		PriceChangePct:  mom24,
		QuoteVolume:     qv,
		HighPrice:       high,
		LowPrice:        low,
		FundingRate:     funding,
		OpenInterest:    oiPtr,
		OpenInterestVal: oiValPtr,
	}
}

func TestStage0Regime_BreadthAndHysteresis(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	var snaps []SymbolSnapshot
	m1 := make(map[string]float64)
	m4 := make(map[string]float64)

	// 10 symbols >= $5M: 8 positive 4h (+2.0%), 2 negative (-1.0%) -> B4=0.80, M4=+2.0, B1=0.70 -> UP.
	for i := 0; i < 10; i++ {
		sym := fmt.Sprintf("COIN%02dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, 5, 6_000_000, 9_000_000, 12, 0.70, 0.0001))
		if i < 8 {
			m4[sym] = 2.0
		} else {
			m4[sym] = -1.0
		}
		if i < 7 {
			m1[sym] = 0.6
		} else {
			m1[sym] = -0.3
		}
	}
	// Thin <$5M coins must NOT pollute Stage 0 breadth even if crashing.
	for i := 0; i < 10; i++ {
		sym := fmt.Sprintf("THIN%02dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, -15, 2_000_000, 2_000_000, 15, 0.2, 0))
		m4[sym] = -12.0
		m1[sym] = -4.0
	}

	st := newFunnelV2State()
	r1 := advanceStage0RegimeHysteresis(st, t0, ComputeStage0Regime(snaps, m1, m4, true))
	if r1.Regime != FunnelRegimeUP || r1.EligibleCount != 10 {
		t.Fatalf("expected UP with 10 eligible $5M coins, got %+v", r1)
	}

	// Dip B4 to 0.60 (6/10 positive, M4 > 0): exit band [0.60, 0.65) must HOLD UP without switching.
	m4[fmt.Sprintf("COIN%02dUSDT", 6)] = -0.5
	m4[fmt.Sprintf("COIN%02dUSDT", 7)] = -0.5
	r2 := advanceStage0RegimeHysteresis(st, t0.Add(5*time.Minute), ComputeStage0Regime(snaps, m1, m4, true))
	if r2.Regime != FunnelRegimeUP {
		t.Fatalf("expected UP held at B4=0.60 exit band, got %+v", r2)
	}

	// Drop B4 to 0.50 (CHOP): 1st cycle stays UP (2-cycle debounce), 2nd consecutive cycle switches to CHOP.
	m4[fmt.Sprintf("COIN%02dUSDT", 5)] = -0.5
	r3 := advanceStage0RegimeHysteresis(st, t0.Add(10*time.Minute), ComputeStage0Regime(snaps, m1, m4, true))
	if r3.Regime != FunnelRegimeUP {
		t.Fatalf("1st CHOP cycle must debounce and remain UP, got %+v", r3)
	}
	r4 := advanceStage0RegimeHysteresis(st, t0.Add(15*time.Minute), ComputeStage0Regime(snaps, m1, m4, true))
	if r4.Regime != FunnelRegimeCHOP {
		t.Fatalf("2nd consecutive CHOP cycle must switch to CHOP, got %+v", r4)
	}

	// Cold-start missing 4h deltas degrades to CHOP with DegradedNo4hSnap=true.
	rCold := ComputeStage0Regime(snaps, m1, nil, true)
	if rCold.Regime != FunnelRegimeCHOP || !rCold.DegradedNo4hSnap {
		t.Fatalf("expected cold-start CHOP + DegradedNo4hSnap, got %+v", rCold)
	}
}

func makeStage0BreadthUniverse(n int) []SymbolSnapshot {
	snaps := make([]SymbolSnapshot, 0, n)
	for i := 0; i < n; i++ {
		sym := fmt.Sprintf("S0COIN%02dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, 0, 8_000_000, 10_000_000, 12, 0.50, 0.0))
	}
	return snaps
}

func setBreadthDeltas(snaps []SymbolSnapshot, pos4h int, posVal4h, negVal4h float64, pos1h int, posVal1h, negVal1h float64) (m1, m4 map[string]float64) {
	m1 = make(map[string]float64, len(snaps))
	m4 = make(map[string]float64, len(snaps))
	for i, s := range snaps {
		if i < pos4h {
			m4[s.Symbol] = posVal4h
		} else {
			m4[s.Symbol] = negVal4h
		}
		if i < pos1h {
			m1[s.Symbol] = posVal1h
		} else {
			m1[s.Symbol] = negVal1h
		}
	}
	return m1, m4
}

func TestStage0Regime_M1ClassificationSignGate(t *testing.T) {
	snaps := makeStage0BreadthUniverse(10)

	// 1. Deep 4h DOWN (B4=0.20 <= 0.35, M4=-2.0% <= -0.80%) at B1=0.50 boundary (5 up, 5 down):
	//    - M1 > 0 (+0.8% vs -0.2% -> M1=+0.30%) breaks raw DOWN -> CHOP.
	//    - M1 == 0 (+0.5% vs -0.5% -> M1=0.00%) fails M1 < 0 -> CHOP.
	//    - M1 < 0 (+0.2% vs -0.8% -> M1=-0.30%) confirms raw DOWN -> DOWN.
	m1FlipPos, m4Down := setBreadthDeltas(snaps, 2, 1.0, -2.0, 5, 0.8, -0.2)
	if r := ComputeStage0Regime(snaps, m1FlipPos, m4Down, true); r.RawRegime != FunnelRegimeCHOP {
		t.Fatalf("expected M1=+0.30%% > 0 at B1=0.50 to break raw DOWN into CHOP, got %+v", r)
	}
	m1Flat, _ := setBreadthDeltas(snaps, 2, 1.0, -2.0, 5, 0.5, -0.5)
	if r := ComputeStage0Regime(snaps, m1Flat, m4Down, true); r.RawRegime != FunnelRegimeCHOP {
		t.Fatalf("expected flat M1=0.00%% at B1=0.50 to reject raw DOWN into CHOP, got %+v", r)
	}
	m1Bear, _ := setBreadthDeltas(snaps, 2, 1.0, -2.0, 5, 0.2, -0.8)
	if r := ComputeStage0Regime(snaps, m1Bear, m4Down, true); r.RawRegime != FunnelRegimeDOWN {
		t.Fatalf("expected M1=-0.30%% < 0 at B1=0.50 to confirm raw DOWN, got %+v", r)
	}

	// 2. Mirror deep 4h UP (B4=0.80 >= 0.65, M4=+2.0% >= +0.80%) at B1=0.50 boundary:
	//    - M1 < 0 (+0.2% vs -0.8% -> M1=-0.30%) breaks raw UP -> CHOP.
	//    - M1 == 0 (+0.5% vs -0.5% -> M1=0.00%) fails M1 > 0 -> CHOP.
	//    - M1 > 0 (+0.8% vs -0.2% -> M1=+0.30%) confirms raw UP -> UP.
	m1FlipNeg, m4Up := setBreadthDeltas(snaps, 8, 2.0, -1.0, 5, 0.2, -0.8)
	if r := ComputeStage0Regime(snaps, m1FlipNeg, m4Up, true); r.RawRegime != FunnelRegimeCHOP {
		t.Fatalf("expected M1=-0.30%% < 0 at B1=0.50 to break raw UP into CHOP, got %+v", r)
	}
	if r := ComputeStage0Regime(snaps, m1Flat, m4Up, true); r.RawRegime != FunnelRegimeCHOP {
		t.Fatalf("expected flat M1=0.00%% at B1=0.50 to reject raw UP into CHOP, got %+v", r)
	}
	m1Bull, _ := setBreadthDeltas(snaps, 8, 2.0, -1.0, 5, 0.8, -0.2)
	if r := ComputeStage0Regime(snaps, m1Bull, m4Up, true); r.RawRegime != FunnelRegimeUP {
		t.Fatalf("expected M1=+0.30%% > 0 at B1=0.50 to confirm raw UP, got %+v", r)
	}
}

func TestStage0Regime_Incident20270102_FastExitOn1hFlip(t *testing.T) {
	// Reproduce 2027-01-02 16:44..17:04 CST (08:44..09:04 UTC) 10-minute cycles:
	// Confirmed DOWN, then B1/M1 flip positive at 16:54 CST while B4/M4 remain deep
	// in 4h DOWN (B4 <= 0.35, M4 <= -0.80%). Confirmed must exit DOWN within <=2 cycles.
	t0 := time.Date(2027, 1, 2, 8, 44, 0, 0, time.UTC)
	snaps := makeStage0BreadthUniverse(10)
	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
	}
	st := newFunnelV2State()

	// 16:44 CST: deep DOWN (B4=0.20, M4=-2.2%, B1=0.20, M1=-0.8%) -> confirmed DOWN (0L/12S).
	m1R0, m4R0 := setBreadthDeltas(snaps, 2, 0.6, -2.2, 2, 0.3, -0.8)
	rep0 := SelectFunnelFromSnapshots(snaps, t0, m1R0, m4R0, nil, params, st)
	if rep0.Stage0.Regime != FunnelRegimeDOWN || rep0.LongDepth != 0 || rep0.ShortDepth != 12 {
		t.Fatalf("16:44 expected confirmed DOWN (0L/12S), got stage0=%+v quotas=(%d,%d)", rep0.Stage0, rep0.LongDepth, rep0.ShortDepth)
	}

	// 16:54 CST (cycle 1 after B1/M1 flip): B1=0.60 > 0.50, M1=+0.60% > 0, while 4h still trends DOWN (B4=0.20, M4=-1.9%).
	m1R1, m4R1 := setBreadthDeltas(snaps, 2, 0.8, -1.9, 6, 0.6, -0.2)
	rep1 := SelectFunnelFromSnapshots(snaps, t0.Add(10*time.Minute), m1R1, m4R1, nil, params, st)
	if rep1.Stage0.RawRegime != FunnelRegimeCHOP {
		t.Fatalf("16:54 expected raw CHOP on B1/M1 flip, got %+v", rep1.Stage0)
	}
	if rep1.Stage0.Regime != FunnelRegimeDOWN {
		t.Fatalf("16:54 (cycle 1 of exit signal) expected 2-cycle debounce to hold DOWN once, got %+v", rep1.Stage0)
	}

	// 17:04 CST (cycle 2 after B1/M1 flip): B1=0.70 > 0.50, M1=+0.70% > 0, while 4h STILL trends DOWN (B4=0.30 <= 0.35, M4=-1.5% <= -0.80%).
	m1R2, m4R2 := setBreadthDeltas(snaps, 3, 0.9, -1.5, 7, 0.7, -0.2)
	rep2 := SelectFunnelFromSnapshots(snaps, t0.Add(20*time.Minute), m1R2, m4R2, nil, params, st)
	if rep2.Stage0.Regime != FunnelRegimeCHOP || rep2.LongDepth != 6 || rep2.ShortDepth != 6 {
		t.Fatalf("17:04 (cycle 2 of B1>0.50 && M1>0) must exit DOWN to CHOP (6L/6S), got stage0=%+v quotas=(%d,%d)",
			rep2.Stage0, rep2.LongDepth, rep2.ShortDepth)
	}

	// Mirror UP -> CHOP fast exit: confirmed UP exits within 2 cycles when B1 < 0.50 && M1 < 0,
	// even while 4h B4 >= 0.65 and M4 >= +0.80% still trend UP.
	stUp := newFunnelV2State()
	m1Up0, m4Up0 := setBreadthDeltas(snaps, 8, 2.2, -0.6, 8, 0.8, -0.2)
	rUp0 := SelectFunnelFromSnapshots(snaps, t0, m1Up0, m4Up0, nil, params, stUp)
	if rUp0.Stage0.Regime != FunnelRegimeUP {
		t.Fatalf("expected initial confirmed UP, got %+v", rUp0.Stage0)
	}
	m1UpExit, m4UpStill := setBreadthDeltas(snaps, 7, 1.5, -0.8, 3, 0.2, -0.6) // B4=0.70, M4=+1.5%, B1=0.30 < 0.50, M1=-0.60% < 0
	rUp1 := SelectFunnelFromSnapshots(snaps, t0.Add(10*time.Minute), m1UpExit, m4UpStill, nil, params, stUp)
	if rUp1.Stage0.Regime != FunnelRegimeUP {
		t.Fatalf("cycle 1 of UP 1h exit signal must debounce, got %+v", rUp1.Stage0)
	}
	rUp2 := SelectFunnelFromSnapshots(snaps, t0.Add(20*time.Minute), m1UpExit, m4UpStill, nil, params, stUp)
	if rUp2.Stage0.Regime != FunnelRegimeCHOP {
		t.Fatalf("cycle 2 of B1<0.50 && M1<0 must exit UP to CHOP, got %+v", rUp2.Stage0)
	}

	// Verify exit-to-CHOP works directly from the B1/M1 exit signal even if a caller
	// supplies a synthetic Stage0RegimeResult without RawRegime==CHOP, and also when
	// an exit cycle (CHOP) accelerates into raw UP on cycle 2.
	stSynth := &FunnelV2State{Version: 1, LastRoundAt: t0, ConfirmedRegime: FunnelRegimeDOWN}
	s1 := advanceStage0RegimeHysteresis(stSynth, t0.Add(5*time.Minute), Stage0RegimeResult{
		RawRegime: FunnelRegimeDOWN, B4: 0.25, M4: -1.6, B1: 0.58, M1: 0.35, Valid4hCount: 10,
	})
	stSynth.LastRoundAt = t0.Add(5 * time.Minute)
	s2 := advanceStage0RegimeHysteresis(stSynth, t0.Add(10*time.Minute), Stage0RegimeResult{
		RawRegime: FunnelRegimeDOWN, B4: 0.28, M4: -1.4, B1: 0.62, M1: 0.45, Valid4hCount: 10,
	})
	if s1.Regime != FunnelRegimeDOWN || s2.Regime != FunnelRegimeCHOP {
		t.Fatalf("expected 2-cycle exit to CHOP without requiring RawRegime==CHOP, got s1=%s s2=%s", s1.Regime, s2.Regime)
	}

	stAccel := &FunnelV2State{Version: 1, LastRoundAt: t0, ConfirmedRegime: FunnelRegimeDOWN}
	a1 := advanceStage0RegimeHysteresis(stAccel, t0.Add(5*time.Minute), Stage0RegimeResult{
		RawRegime: FunnelRegimeCHOP, B4: 0.32, M4: -1.1, B1: 0.60, M1: 0.40, Valid4hCount: 10,
	})
	stAccel.LastRoundAt = t0.Add(5 * time.Minute)
	a2 := advanceStage0RegimeHysteresis(stAccel, t0.Add(10*time.Minute), Stage0RegimeResult{
		RawRegime: FunnelRegimeUP, B4: 0.68, M4: 1.0, B1: 0.75, M1: 0.90, Valid4hCount: 10,
	})
	if a1.Regime != FunnelRegimeDOWN || a2.Regime != FunnelRegimeCHOP {
		t.Fatalf("expected accelerating bounce (CHOP -> raw UP) to exit DOWN to CHOP by cycle 2, got a1=%s a2=%s", a1.Regime, a2.Regime)
	}
}

func TestStage0Regime_AntiFlapAlternatingExitAndHold(t *testing.T) {
	t0 := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	snaps := makeStage0BreadthUniverse(10)
	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
	}

	// 1. Confirmed DOWN: alternate 1h exit signal (B1=0.60, M1=+0.50%) with 4h hysteresis-band
	//    hold signal (B4=0.40 <= 0.40, M4=-0.40% < 0, B1=0.40 <= 0.50, M1=-0.30% < 0).
	//    Must NEVER oscillate out of DOWN.
	stDown := newFunnelV2State()
	m1InitDown, m4InitDown := setBreadthDeltas(snaps, 2, 0.5, -2.0, 2, 0.3, -0.8)
	if rep := SelectFunnelFromSnapshots(snaps, t0, m1InitDown, m4InitDown, nil, params, stDown); rep.Stage0.Regime != FunnelRegimeDOWN {
		t.Fatalf("expected initial DOWN, got %+v", rep.Stage0)
	}
	m1DownExit, m4DownDeep := setBreadthDeltas(snaps, 2, 0.5, -1.8, 6, 0.5, -0.2) // B1=0.60, M1=+0.50 -> exit signal
	m1DownHold, m4DownBand := setBreadthDeltas(snaps, 4, 0.3, -0.4, 4, 0.2, -0.3) // B4=0.40, M4=-0.40, B1=0.40, M1=-0.30 -> hold
	for cycle := 1; cycle <= 8; cycle++ {
		ts := t0.Add(time.Duration(cycle) * 10 * time.Minute)
		var rep *FunnelRoundReport
		if cycle%2 == 1 {
			rep = SelectFunnelFromSnapshots(snaps, ts, m1DownExit, m4DownDeep, nil, params, stDown)
		} else {
			rep = SelectFunnelFromSnapshots(snaps, ts, m1DownHold, m4DownBand, nil, params, stDown)
		}
		if rep.Stage0.Regime != FunnelRegimeDOWN {
			t.Fatalf("DOWN flap test cycle %d oscillated to %s (stage0=%+v, pending=%s/%d)",
				cycle, rep.Stage0.Regime, rep.Stage0, stDown.PendingRegime, stDown.PendingStreak)
		}
	}

	// 2. Mirror confirmed UP: alternate 1h bearish exit signal (B1=0.30, M1=-0.50%) with
	//    4h hysteresis-band hold signal (B4=0.60 >= 0.60, M4=+0.40% > 0, B1=0.60 >= 0.50, M1=+0.30% > 0).
	stUp := newFunnelV2State()
	m1InitUp, m4InitUp := setBreadthDeltas(snaps, 8, 2.0, -0.5, 8, 0.8, -0.3)
	if rep := SelectFunnelFromSnapshots(snaps, t0, m1InitUp, m4InitUp, nil, params, stUp); rep.Stage0.Regime != FunnelRegimeUP {
		t.Fatalf("expected initial UP, got %+v", rep.Stage0)
	}
	m1UpExit, m4UpDeep := setBreadthDeltas(snaps, 8, 1.8, -0.5, 3, 0.2, -0.5) // B1=0.30, M1=-0.50 -> exit signal
	m1UpHold, m4UpBand := setBreadthDeltas(snaps, 6, 0.4, -0.3, 6, 0.3, -0.2) // B4=0.60, M4=+0.40, B1=0.60, M1=+0.30 -> hold
	for cycle := 1; cycle <= 8; cycle++ {
		ts := t0.Add(time.Duration(cycle) * 10 * time.Minute)
		var rep *FunnelRoundReport
		if cycle%2 == 1 {
			rep = SelectFunnelFromSnapshots(snaps, ts, m1UpExit, m4UpDeep, nil, params, stUp)
		} else {
			rep = SelectFunnelFromSnapshots(snaps, ts, m1UpHold, m4UpBand, nil, params, stUp)
		}
		if rep.Stage0.Regime != FunnelRegimeUP {
			t.Fatalf("UP flap test cycle %d oscillated to %s (stage0=%+v, pending=%s/%d)",
				cycle, rep.Stage0.Regime, rep.Stage0, stUp.PendingRegime, stUp.PendingStreak)
		}
	}
}

func TestStage0Regime_DirectReversalColdStartDegradedAndStateCompat(t *testing.T) {
	t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	snaps := makeStage0BreadthUniverse(10)
	m1Down, m4Down := setBreadthDeltas(snaps, 2, 0.5, -2.0, 2, 0.2, -0.8)
	m1Up, m4Up := setBreadthDeltas(snaps, 8, 2.0, -0.5, 8, 0.8, -0.2)

	// 1. Cold start initializes directly to raw DOWN without 2-cycle delay.
	st := newFunnelV2State()
	r0 := advanceStage0RegimeHysteresis(st, t0, ComputeStage0Regime(snaps, m1Down, m4Down, true))
	st.LastRoundAt = t0
	if r0.Regime != FunnelRegimeDOWN || st.PendingStreak != 0 {
		t.Fatalf("expected cold-start immediate DOWN, got %+v (state=%+v)", r0, st)
	}

	// 2. Direct reversal DOWN -> UP in 2 consecutive raw UP cycles (skipping confirmed CHOP).
	r1 := advanceStage0RegimeHysteresis(st, t0.Add(5*time.Minute), ComputeStage0Regime(snaps, m1Up, m4Up, true))
	st.LastRoundAt = t0.Add(5 * time.Minute)
	if r1.Regime != FunnelRegimeDOWN || st.PendingRegime != FunnelRegimeUP || st.PendingStreak != 1 {
		t.Fatalf("direct reversal cycle 1 expected DOWN with pending UP/1, got %+v (state=%+v)", r1, st)
	}
	r2 := advanceStage0RegimeHysteresis(st, t0.Add(10*time.Minute), ComputeStage0Regime(snaps, m1Up, m4Up, true))
	st.LastRoundAt = t0.Add(10 * time.Minute)
	if r2.Regime != FunnelRegimeUP || st.PendingRegime != "" || st.PendingStreak != 0 {
		t.Fatalf("direct reversal cycle 2 expected immediate UP, got %+v (state=%+v)", r2, st)
	}

	// 3. Mirror direct reversal UP -> DOWN in 2 consecutive raw DOWN cycles.
	r3 := advanceStage0RegimeHysteresis(st, t0.Add(15*time.Minute), ComputeStage0Regime(snaps, m1Down, m4Down, true))
	st.LastRoundAt = t0.Add(15 * time.Minute)
	if r3.Regime != FunnelRegimeUP || st.PendingRegime != FunnelRegimeDOWN || st.PendingStreak != 1 {
		t.Fatalf("UP->DOWN cycle 1 expected UP with pending DOWN/1, got %+v (state=%+v)", r3, st)
	}
	r4 := advanceStage0RegimeHysteresis(st, t0.Add(20*time.Minute), ComputeStage0Regime(snaps, m1Down, m4Down, true))
	st.LastRoundAt = t0.Add(20 * time.Minute)
	if r4.Regime != FunnelRegimeDOWN || st.PendingRegime != "" || st.PendingStreak != 0 {
		t.Fatalf("UP->DOWN cycle 2 expected immediate DOWN, got %+v (state=%+v)", r4, st)
	}

	// 4. Stale >30m outage gap jumps directly to raw UP on 1 cycle; degraded missing-4h
	//    snapshot immediately resets confirmed regime to CHOP and clears pending state.
	rGap := advanceStage0RegimeHysteresis(st, t0.Add(55*time.Minute), ComputeStage0Regime(snaps, m1Up, m4Up, true))
	st.LastRoundAt = t0.Add(55 * time.Minute)
	if rGap.Regime != FunnelRegimeUP {
		t.Fatalf("expected >30m outage gap to re-initialize directly to UP, got %+v", rGap)
	}
	// Seed a pending streak, then hit degraded no-4h-snapshot.
	_ = advanceStage0RegimeHysteresis(st, t0.Add(60*time.Minute), ComputeStage0Regime(snaps, m1Down, m4Down, true))
	st.LastRoundAt = t0.Add(60 * time.Minute)
	rDeg := advanceStage0RegimeHysteresis(st, t0.Add(65*time.Minute), ComputeStage0Regime(snaps, m1Up, nil, true))
	if !rDeg.DegradedNo4hSnap || rDeg.Regime != FunnelRegimeCHOP || st.ConfirmedRegime != FunnelRegimeCHOP || st.PendingRegime != "" || st.PendingStreak != 0 {
		t.Fatalf("expected degraded no-4h-snap to force CHOP and clear pending state, got r=%+v state=%+v", rDeg, st)
	}

	// 5. Existing persisted FunnelV2State JSON backward compatibility.
	const legacyJSON = `{"version":1,"last_round_at":"2027-01-02T08:54:00Z","confirmed_regime":"DOWN","pending_regime":"CHOP","pending_streak":1}`
	var loaded FunnelV2State
	if err := json.Unmarshal([]byte(legacyJSON), &loaded); err != nil {
		t.Fatalf("failed to unmarshal legacy FunnelV2State JSON: %v", err)
	}
	loaded.ensureMaps()
	m1Bounce, m4StillDown := setBreadthDeltas(snaps, 3, 0.7, -1.5, 7, 0.6, -0.2)
	rCompat := advanceStage0RegimeHysteresis(&loaded, time.Date(2027, 1, 2, 9, 4, 0, 0, time.UTC), ComputeStage0Regime(snaps, m1Bounce, m4StillDown, true))
	if rCompat.Regime != FunnelRegimeCHOP || loaded.ConfirmedRegime != FunnelRegimeCHOP || loaded.PendingStreak != 0 {
		t.Fatalf("expected legacy persisted pending CHOP state to confirm CHOP on next bounce cycle, got r=%+v state=%+v", rCompat, loaded)
	}
	encoded, err := json.Marshal(&loaded)
	if err != nil {
		t.Fatalf("failed to marshal FunnelV2State: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(encoded, &rawMap); err != nil {
		t.Fatalf("failed to decode marshaled FunnelV2State map: %v", err)
	}
	for k := range rawMap {
		switch k {
		case "version", "last_round_at", "confirmed_regime", "pending_regime", "pending_streak",
			"long_members", "short_members", "exit_at", "stop_cooldown_until":
		default:
			t.Fatalf("unexpected new persisted JSON field %q in FunnelV2State: %s", k, string(encoded))
		}
	}
}

func TestStage1Corridors_LongShortArchetypesAndShadowQuotas(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	// Construct an UP regime universe (8 of 10 breadth coins positive 4h) PLUS specific test candidates.
	var snaps []SymbolSnapshot
	m1 := map[string]float64{}
	m4 := map[string]float64{}

	// 3 huge pumps (+40..+45%) to occupy top-3 gainers (must be excluded from LongPool).
	for i, sym := range []string{"PUMP1USDT", "PUMP2USDT", "PUMP3USDT"} {
		snaps = append(snaps, makeFunnelSnap(sym, 10, 40+float64(i), 25_000_000, 15_000_000, 35, 0.90, 0.0001))
		m4[sym] = 12.0
		m1[sym] = 2.0
	}
	// Valid UP-regime longs:
	// - BREAKHIGHUSDT: CLV=0.96 (allowed in UP because UP removes 0.92 CLV ceiling!)
	// - HEALTHYLONGUSDT: CLV=0.72, Nil OI (#81+ rank exemption in Stage 1), good amp=14% (ReachScore=1)
	snaps = append(snaps,
		makeFunnelSnap("BREAKHIGHUSDT", 10, 12.0, 20_000_000, 12_000_000, 15.0, 0.96, 0.0002),
		makeFunnelSnap("HEALTHYLONGUSDT", 10, 8.0, 15_000_000, 0 /*nil OI*/, 14.0, 0.72, 0.0001),
		// Bad longs: high funding (+0.06%), low turnover (QV=10M, OI=50M -> 0.20 < 0.30), flow trap (TBR=0.40)
		makeFunnelSnap("CROWDEDFUNDUSDT", 10, 8.0, 18_000_000, 12_000_000, 14.0, 0.70, 0.0006),
		makeFunnelSnap("ZOMBIEOIUSDT", 10, 8.0, 10_000_000, 50_000_000, 14.0, 0.70, 0.0001),
		makeFunnelSnap("FLOWTRAPUSDT", 10, 8.0, 18_000_000, 12_000_000, 14.0, 0.70, 0.0001),
	)
	for _, sym := range []string{"BREAKHIGHUSDT", "HEALTHYLONGUSDT", "CROWDEDFUNDUSDT", "ZOMBIEOIUSDT", "FLOWTRAPUSDT"} {
		m4[sym] = 4.5
		m1[sym] = 1.2
	}

	// Counter-trend short in UP regime: Stage 1 keeps a 6-slot probe pool (12L / 6S)
	// when send quota >= 2 (including auto=0 -> 1L+1S), while quota=1 closes the
	// counter-trend live pool and records it in ShadowClosedCoins per Opus §2.3 D7.
	// Note mom24 = +2.0% (> 0, turning down early: mom4h = -3.5%, rel4h << -1.0, CLV = 0.25):
	// verifies deletion of the old negative-mom24 requirement!
	snaps = append(snaps, makeFunnelSnap("EARLYTURNSHORTUSDT", 10, 2.0, 16_000_000, 10_000_000, 12.0, 0.25, 0.0001))
	m4["EARLYTURNSHORTUSDT"] = -3.5
	m1["EARLYTURNSHORTUSDT"] = -0.8

	flow := map[string]*FunnelV2FlowFacts{
		"FLOWTRAPUSDT": {TakerBuyShare1h: f64p(0.40)},
	}

	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
	}
	rep := SelectFunnelFromSnapshots(snaps, t0, m1, m4, flow, params, nil)
	if rep.Stage0.Regime != FunnelRegimeUP {
		t.Fatalf("expected UP regime, got %+v", rep.Stage0)
	}
	if rep.LongDepth != 12 || rep.ShortDepth != 6 {
		t.Fatalf("expected UP Stage 1 quotas (12, 6), got (%d, %d)", rep.LongDepth, rep.ShortDepth)
	}

	gotLive := map[string]string{}
	for _, c := range rep.LiveCoins {
		gotLive[c.Symbol] = c.Side
	}
	if gotLive["BREAKHIGHUSDT"] != "long" || gotLive["HEALTHYLONGUSDT"] != "long" || gotLive["EARLYTURNSHORTUSDT"] != "short" || len(rep.LiveCoins) != 3 {
		t.Fatalf("expected BREAKHIGHUSDT & HEALTHYLONGUSDT live longs plus EARLYTURNSHORTUSDT probe short, got %+v", rep.LiveCoins)
	}
	for _, bad := range []string{"PUMP1USDT", "CROWDEDFUNDUSDT", "ZOMBIEOIUSDT", "FLOWTRAPUSDT"} {
		if _, ok := gotLive[bad]; ok {
			t.Fatalf("expected %s excluded from live pool in UP regime", bad)
		}
	}
	if len(rep.ShadowShortPool) != 1 || rep.ShadowShortPool[0].Symbol != "EARLYTURNSHORTUSDT" || rep.ShadowShortPool[0].Archetype != PatternShortDowntrend {
		t.Fatalf("expected EARLYTURNSHORTUSDT recorded in ShadowShortPool as short_downtrend, got %+v", rep.ShadowShortPool)
	}
	if len(rep.ShadowClosedCoins) != 0 {
		t.Fatalf("expected empty ShadowClosedCoins when counter-trend probe arm is open, got %+v", rep.ShadowClosedCoins)
	}

	// With FunnelSendQuota=1 (trend-only, no probe), counter-trend short arm is closed and recorded in ShadowClosedCoins.
	paramsQ1 := params
	paramsQ1.FunnelSendQuota = 1
	repQ1 := SelectFunnelFromSnapshots(snaps, t0, m1, m4, flow, paramsQ1, nil)
	if repQ1.LongDepth != 12 || repQ1.ShortDepth != 0 || len(repQ1.LiveCoins) != 2 {
		t.Fatalf("expected UP quota=1 to close live shorts (12,0) with 2 live longs, got (%d,%d) live=%+v",
			repQ1.LongDepth, repQ1.ShortDepth, repQ1.LiveCoins)
	}
	if len(repQ1.ShadowClosedCoins) != 1 || repQ1.ShadowClosedCoins[0].Reason != "funnel_regime_closed_UP" {
		t.Fatalf("expected quota=1 ShadowClosedCoins reason funnel_regime_closed_UP, got %+v", repQ1.ShadowClosedCoins)
	}

	// Turn regime_gate OFF: mixed mode merges live longs and live shorts by score!
	params.FunnelRegimeGate = false
	repUngated := SelectFunnelFromSnapshots(snaps, t0, m1, m4, flow, params, nil)
	if len(repUngated.LiveCoins) != 3 {
		t.Fatalf("expected 3 merged live coins (2L + 1S) when regime_gate=false, got %+v", repUngated.LiveCoins)
	}
	for i := 1; i < len(repUngated.LiveCoins); i++ {
		if repUngated.LiveCoins[i].Score > repUngated.LiveCoins[i-1].Score {
			t.Fatalf("expected mixed LiveCoins sorted by Score descending: %+v", repUngated.LiveCoins)
		}
	}
}

func TestStage1ShortCorridor_DownRegimeZeroCLVAndDistributionCap(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC)
	var snaps []SymbolSnapshot
	m1 := map[string]float64{}
	m4 := map[string]float64{}

	// 8 bearish breadth coins + 1 relative-strength long -> DOWN regime (B4 = 1/11 <= 0.35, B1 <= 0.50, M4 <= -0.8).
	// Include:
	// - NEWLOWUSDT: CLV = 0.01 (making fresh 24h lows — allowed in DOWN because 0.10 CLV floor was deleted!)
	// - 4 distribution shorts (mom24 >= +8%, mom4h <= -1.5%, CLV <= 0.75) -> capped at <= 3 slots!
	// - DOWNRELSTRENGTHUSDT: counter-trend long survivor (mom24=+6%, mom4h=+1.5%, rel4h>=+1.0%, CLV=0.62)
	//   closed from live routing in DOWN (0L/12S Stage 1 -> 0L/2S Stage 2) and shadow-logged only!
	snaps = append(snaps, makeFunnelSnap("NEWLOWUSDT", 10, -8.0, 20_000_000, 12_000_000, 14.0, 0.01, 0.0000))
	m4["NEWLOWUSDT"] = -5.0
	m1["NEWLOWUSDT"] = -1.2

	snaps = append(snaps, makeFunnelSnap("DOWNRELSTRENGTHUSDT", 10, 6.0, 20_000_000, 12_000_000, 14.0, 0.62, 0.0001))
	m4["DOWNRELSTRENGTHUSDT"] = 1.5
	m1["DOWNRELSTRENGTHUSDT"] = 0.6

	for i := 1; i <= 4; i++ {
		sym := fmt.Sprintf("DIST%dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, 12.0+float64(i), 20_000_000, 12_000_000, 18.0, 0.60, 0.0001))
		m4[sym] = -2.5 - float64(i)*0.2
		m1[sym] = -1.0
	}
	for i := 1; i <= 5; i++ {
		sym := fmt.Sprintf("BEAR%dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, -5.0, 15_000_000, 10_000_000, 12.0, 0.30, -0.0001))
		m4[sym] = -2.0
		m1[sym] = -0.5
	}

	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
	}
	rep := SelectFunnelFromSnapshots(snaps, t0, m1, m4, nil, params, nil)
	if rep.Stage0.Regime != FunnelRegimeDOWN {
		t.Fatalf("expected DOWN regime, got %+v", rep.Stage0)
	}
	if rep.LongDepth != 6 || rep.ShortDepth != 12 {
		t.Fatalf("expected DOWN Stage 1 quotas (6, 12) keeping probe longs open, got (%d, %d)", rep.LongDepth, rep.ShortDepth)
	}
	if len(rep.ShadowLongPool) != 1 || rep.ShadowLongPool[0].Symbol != "DOWNRELSTRENGTHUSDT" {
		t.Fatalf("expected DOWNRELSTRENGTHUSDT recorded in ShadowLongPool, got %+v", rep.ShadowLongPool)
	}
	if len(rep.ShadowClosedCoins) != 0 {
		t.Fatalf("expected empty ShadowClosedCoins when DOWN probe long arm is open, got %+v", rep.ShadowClosedCoins)
	}
	distCount := 0
	longCount := 0
	foundNewLow := false
	foundProbeLong := false
	for _, c := range rep.LiveCoins {
		if c.Side == "long" {
			longCount++
			if c.Symbol == "DOWNRELSTRENGTHUSDT" {
				foundProbeLong = true
			}
		}
		if c.Symbol == "NEWLOWUSDT" && c.Side == "short" {
			foundNewLow = true
		}
		if c.Archetype == PatternShortDistribution {
			distCount++
		}
	}
	if longCount != 1 || !foundProbeLong {
		t.Fatalf("expected DOWNRELSTRENGTHUSDT admitted as live probe long in DOWN regime, got %+v", rep.LiveCoins)
	}
	if !foundNewLow {
		t.Fatalf("expected fresh-low coin NEWLOWUSDT (CLV=0.01) admitted in DOWN regime")
	}
	if distCount != funnelV2ShortDistMaxSlots {
		t.Fatalf("expected short_distribution capped at %d, got %d", funnelV2ShortDistMaxSlots, distCount)
	}

	// Verify quota=1 closes live probe longs in DOWN and records ShadowClosedCoins.
	paramsDownQ1 := params
	paramsDownQ1.FunnelSendQuota = 1
	repDownQ1 := SelectFunnelFromSnapshots(snaps, t0, m1, m4, nil, paramsDownQ1, nil)
	if repDownQ1.LongDepth != 0 || repDownQ1.ShortDepth != 12 {
		t.Fatalf("expected DOWN quota=1 Stage 1 quotas (0, 12), got (%d, %d)", repDownQ1.LongDepth, repDownQ1.ShortDepth)
	}
	if len(repDownQ1.ShadowClosedCoins) != 1 || repDownQ1.ShadowClosedCoins[0].Coin.Symbol != "DOWNRELSTRENGTHUSDT" || repDownQ1.ShadowClosedCoins[0].Reason != "funnel_regime_closed_DOWN" {
		t.Fatalf("expected quota=1 ShadowClosedCoins funnel_regime_closed_DOWN for DOWNRELSTRENGTHUSDT, got %+v", repDownQ1.ShadowClosedCoins)
	}

	// Stateful distribution cap check in DOWN: when ShortMembers already holds 2 distribution
	// incumbents and 3 new distribution entrants arrive on the next 5m round, total live
	// short_distribution slots (incumbents + new entrants) must still be capped at distMaxSlots (3).
	stDown := newFunnelV2State()
	stDown.ConfirmedRegime = FunnelRegimeDOWN
	stDown.LastRoundAt = t0
	stDown.ShortMembers["DIST1USDT"] = FunnelPoolMemberState{Symbol: "DIST1USDT", Side: "short", Archetype: PatternShortDistribution, EnteredAt: t0, TenureCycles: 1, LastScore: 0.90}
	stDown.ShortMembers["DIST2USDT"] = FunnelPoolMemberState{Symbol: "DIST2USDT", Side: "short", Archetype: PatternShortDistribution, EnteredAt: t0, TenureCycles: 1, LastScore: 0.88}
	snaps = append(snaps, makeFunnelSnap("DIST5USDT", 10, 18.0, 20_000_000, 12_000_000, 18.0, 0.58, 0.0001))
	m4["DIST5USDT"] = -3.8
	m1["DIST5USDT"] = -1.2
	repDownStateful := SelectFunnelFromSnapshots(snaps, t0.Add(5*time.Minute), m1, m4, nil, params, stDown)
	statefulDistCount := 0
	for _, c := range repDownStateful.LiveCoins {
		if c.Archetype == PatternShortDistribution {
			statefulDistCount++
		}
	}
	if statefulDistCount != funnelV2ShortDistMaxSlots {
		t.Fatalf("expected stateful short_distribution capped at %d, got %d (live=%+v)", funnelV2ShortDistMaxSlots, statefulDistCount, repDownStateful.LiveCoins)
	}
}

func TestStage1ChopLongTightening_CLVMom4hAndTBR(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC)
	// Build a balanced CHOP universe (B4 ~ 0.50) with 3 >35% top gainers so test candidates are not top-3 excluded.
	// With CHOP long tightening removed (relaxed to UP corridor + non-UP rel4h>=+1.0% & CLV<=0.92 + symmetric mom24>=-25%),
	// candidates previously blocked by CLV<0.70, mom4h in [0.8%,2.0%) (meeting rel4h>=1.0%), mom4h in (8.0%,18.0%],
	// TBR in [0.44,0.50), or mom24 in [-25%,0%) all pass Stage 1 in CHOP.
	snaps := []SymbolSnapshot{
		makeFunnelSnap("PUMP1USDT", 10, 41.0, 20_000_000, 12_000_000, 35.0, 0.90, 0.0001),
		makeFunnelSnap("PUMP2USDT", 10, 42.0, 20_000_000, 12_000_000, 35.0, 0.90, 0.0001),
		makeFunnelSnap("PUMP3USDT", 10, 43.0, 20_000_000, 12_000_000, 35.0, 0.90, 0.0001),
		// 1. CHOPLOWCLVUSDT: CLV = 0.62 in [0.55, 0.92] -> PASSES relaxed CHOP floor!
		makeFunnelSnap("CHOPLOWCLVUSDT", 10, 7.0, 18_000_000, 11_000_000, 14.0, 0.62, 0.0001),
		// 2. CHOPWEAKMOMUSDT: mom4h = +1.6% in [0.8%, 18.0%] with rel4h >= +1.0% -> PASSES relaxed CHOP floor!
		makeFunnelSnap("CHOPWEAKMOMUSDT", 10, 7.0, 18_000_000, 11_000_000, 14.0, 0.78, 0.0001),
		// 3. CHOPHOTMOMUSDT: mom4h = +9.2% in [0.8%, 18.0%] -> PASSES relaxed CHOP ceiling!
		makeFunnelSnap("CHOPHOTMOMUSDT", 10, 14.0, 18_000_000, 11_000_000, 18.0, 0.80, 0.0001),
		// 4. CHOPLOWTBRUSDT: CLV = 0.78, mom4h = +3.5%, TBR_1h = 0.47 in [0.44, 0.50) -> PASSES relaxed CHOP TBR!
		makeFunnelSnap("CHOPLOWTBRUSDT", 10, 7.0, 18_000_000, 11_000_000, 14.0, 0.78, 0.0001),
		// 5. CHOPPASSUSDT: early-reversal negative mom24 = -8.0% (>= -25%), CLV = 0.78, mom4h = +3.5%, TBR_1h = 0.53 -> PASSES!
		makeFunnelSnap("CHOPPASSUSDT", 10, -8.0, 18_000_000, 11_000_000, 14.0, 0.78, 0.0001),
	}
	m1 := map[string]float64{
		"PUMP1USDT": 2.0, "PUMP2USDT": 2.0, "PUMP3USDT": 2.0,
		"CHOPLOWCLVUSDT": 0.8, "CHOPWEAKMOMUSDT": 0.6, "CHOPHOTMOMUSDT": 1.8,
		"CHOPLOWTBRUSDT": 0.8, "CHOPPASSUSDT": 1.0,
	}
	m4 := map[string]float64{
		"PUMP1USDT": 10.0, "PUMP2USDT": 10.0, "PUMP3USDT": 10.0,
		"CHOPLOWCLVUSDT": 3.5, "CHOPWEAKMOMUSDT": 1.6, "CHOPHOTMOMUSDT": 9.2,
		"CHOPLOWTBRUSDT": 3.5, "CHOPPASSUSDT": 3.5,
	}
	// Add 8 mildly negative breadth coins so 8/16 positive -> B4 = 0.50, M4 = +0.55 -> CHOP.
	for i := 1; i <= 8; i++ {
		sym := fmt.Sprintf("CHOPNEG%dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, -0.4, 12_000_000, 9_000_000, 10.0, 0.45, 0.0))
		m4[sym] = -0.5
		m1[sym] = -0.2
	}
	flow := map[string]*FunnelV2FlowFacts{
		"CHOPLOWCLVUSDT":  {TakerBuyShare1h: f64p(0.55)},
		"CHOPWEAKMOMUSDT": {TakerBuyShare1h: f64p(0.55)},
		"CHOPHOTMOMUSDT":  {TakerBuyShare1h: f64p(0.55)},
		"CHOPLOWTBRUSDT":  {TakerBuyShare1h: f64p(0.47)},
		"CHOPPASSUSDT":    {TakerBuyShare1h: f64p(0.53)},
	}
	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: false,
		FunnelRegimeGate:   true,
	}
	rep := SelectFunnelFromSnapshots(snaps, t0, m1, m4, flow, params, nil)
	if rep.Stage0.Regime != FunnelRegimeCHOP {
		t.Fatalf("expected CHOP regime, got %+v", rep.Stage0)
	}
	wantLongs := []string{"CHOPLOWCLVUSDT", "CHOPWEAKMOMUSDT", "CHOPHOTMOMUSDT", "CHOPLOWTBRUSDT", "CHOPPASSUSDT"}
	gotLongs := map[string]bool{}
	for _, c := range rep.LiveCoins {
		gotLongs[c.Symbol] = true
	}
	if len(rep.LiveCoins) != len(wantLongs) {
		t.Fatalf("expected all %d relaxed CHOP longs to pass, got %+v", len(wantLongs), rep.LiveCoins)
	}
	for _, sym := range wantLongs {
		if !gotLongs[sym] {
			t.Fatalf("expected %s admitted in relaxed CHOP long corridor, got %+v", sym, rep.LiveCoins)
		}
	}

	// Also verify FUNNEL-BACKTEST-0101 §7.2 in CHOP with both sides enabled and regime_gate=true:
	// CHOP keeps 6L/6S side quotas, admits short_downtrend into LiveCoins, and demotes
	// short_distribution in CHOP to shadow-only (ShadowShortPool + ShadowClosedCoins).
	snaps = append(snaps,
		makeFunnelSnap("CHOPDOWNSHORTUSDT", 10, -6.0, 18_000_000, 11_000_000, 14.0, 0.20, 0.0001),
		makeFunnelSnap("CHOPDISTSHORTUSDT", 10, 14.0, 18_000_000, 11_000_000, 16.0, 0.55, 0.0001),
	)
	m4["CHOPDOWNSHORTUSDT"] = -3.5
	m1["CHOPDOWNSHORTUSDT"] = -1.0
	m4["CHOPDISTSHORTUSDT"] = -3.8
	m1["CHOPDISTSHORTUSDT"] = -1.2
	// Add 2 mildly positive breadth coins (CLV=0.45 so they stay pure breadth coins) to keep B4 = 10/20 = 0.50 -> CHOP.
	for i := 1; i <= 2; i++ {
		sym := fmt.Sprintf("CHOPPOS%dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, 1.0, 6_000_000, 5_000_000, 8.0, 0.45, 0.0))
		m4[sym] = 0.4
		m1[sym] = 0.1
	}
	params.FunnelShortEnabled = true
	repBoth := SelectFunnelFromSnapshots(snaps, t0, m1, m4, flow, params, nil)
	if repBoth.Stage0.Regime != FunnelRegimeCHOP || repBoth.LongDepth != 6 || repBoth.ShortDepth != 6 {
		t.Fatalf("expected CHOP (6, 6), got regime=%s (%d, %d)", repBoth.Stage0.Regime, repBoth.LongDepth, repBoth.ShortDepth)
	}
	liveSyms := map[string]string{}
	for _, c := range repBoth.LiveCoins {
		liveSyms[c.Symbol] = c.Archetype
	}
	for _, sym := range wantLongs {
		if liveSyms[sym] != PatternFunnelLong {
			t.Fatalf("expected %s live as funnel_long in CHOP, got %+v", sym, repBoth.LiveCoins)
		}
	}
	if liveSyms["CHOPDOWNSHORTUSDT"] != PatternShortDowntrend || len(repBoth.LiveCoins) != 6 {
		t.Fatalf("expected 5 CHOP longs + CHOPDOWNSHORTUSDT (short_distribution excluded from CHOP live), got %+v", repBoth.LiveCoins)
	}
	foundShadowDist := false
	for _, sc := range repBoth.ShadowClosedCoins {
		if sc.Coin.Symbol == "CHOPDISTSHORTUSDT" && sc.Reason == "funnel_chop_short_distribution_shadow" {
			foundShadowDist = true
		}
	}
	if !foundShadowDist {
		t.Fatalf("expected CHOPDISTSHORTUSDT recorded in ShadowClosedCoins as funnel_chop_short_distribution_shadow, got %+v", repBoth.ShadowClosedCoins)
	}

	// Stateful hysteresis regression test for selectSideWithQuotaAndHysteresis new-entrant loop:
	// when ShortMembers is already non-empty in CHOP (round 1 admitted CHOPDOWNSHORTUSDT),
	// a new short_distribution entrant on round 2 (+5m) must ALSO respect distMaxSlots=0
	// rather than leaking through via funnelV2ShortDistMaxSlots.
	stChop := newFunnelV2State()
	repChopR1 := SelectFunnelFromSnapshots(snaps, t0, m1, m4, flow, params, stChop)
	if len(stChop.ShortMembers) == 0 {
		t.Fatalf("expected round 1 CHOP to populate ShortMembers, got %+v (live=%+v)", stChop.ShortMembers, repChopR1.LiveCoins)
	}
	snaps = append(snaps, makeFunnelSnap("CHOPNEWDIST2USDT", 10, 16.0, 20_000_000, 12_000_000, 18.0, 0.50, 0.0001))
	m4["CHOPNEWDIST2USDT"] = -4.2
	m1["CHOPNEWDIST2USDT"] = -1.4
	// Balance breadth with 1 mildly positive coin so B4 stays 0.50 -> CHOP.
	snaps = append(snaps, makeFunnelSnap("CHOPPOS3USDT", 10, 1.0, 6_000_000, 5_000_000, 8.0, 0.55, 0.0))
	m4["CHOPPOS3USDT"] = 0.4
	m1["CHOPPOS3USDT"] = 0.1

	repChopR2 := SelectFunnelFromSnapshots(snaps, t0.Add(5*time.Minute), m1, m4, flow, params, stChop)
	if repChopR2.Stage0.Regime != FunnelRegimeCHOP {
		t.Fatalf("expected CHOP regime on round 2, got %+v", repChopR2.Stage0)
	}
	for _, c := range repChopR2.LiveCoins {
		if c.Archetype == PatternShortDistribution {
			t.Fatalf("expected 0 live short_distribution in stateful CHOP round 2 (distMaxSlots=0), got %+v in %+v", c, repChopR2.LiveCoins)
		}
	}
	foundNewShadowDist := false
	for _, sc := range repChopR2.ShadowClosedCoins {
		if sc.Coin.Symbol == "CHOPNEWDIST2USDT" && sc.Reason == "funnel_chop_short_distribution_shadow" {
			foundNewShadowDist = true
		}
	}
	if !foundNewShadowDist {
		t.Fatalf("expected stateful new entrant CHOPNEWDIST2USDT shadow-logged as funnel_chop_short_distribution_shadow, got %+v", repChopR2.ShadowClosedCoins)
	}
}

func TestSelectAI500Funnel_CausalityAndCooldownPersistence(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	mkBatch := func(ts time.Time, priceScale float64) []store.MarketSnapshot {
		var rows []store.MarketSnapshot
		for i := 0; i < 6; i++ {
			sym := fmt.Sprintf("ALT%dUSDT", i)
			p := 10.0 * priceScale
			oi := 1_200_000.0
			oiv := oi * p
			rows = append(rows, store.MarketSnapshot{
				Symbol:          sym,
				LastPrice:       p,
				MarkPrice:       p,
				PriceChangePct:  8.0 + float64(i)*3.0, // ALT3..ALT5 are top-3 gainers; ALT0..ALT2 in corridor
				QuoteVolume:     20_000_000,
				HighPrice:       p * 1.04,
				LowPrice:        p * 0.90, // amp=14%, CLV = 0.10/0.14 = 0.714
				FundingRate:     0.0001,
				OpenInterest:    &oi,
				OpenInterestVal: &oiv,
				CapturedAt:      ts,
			})
		}
		return rows
	}

	batch4h := mkBatch(now.Add(-4*time.Hour), 0.95) // -> +5.26% 4h move
	batch1h := mkBatch(now.Add(-1*time.Hour), 0.99) // -> +1.01% 1h move
	batchNow := mkBatch(now, 1.00)
	// Inject contaminated future snapshot (+5m) and future flow (+5m) trying to poison ALT0USDT!
	batchFuture := mkBatch(now.Add(5*time.Minute), 2.50)

	futureFlow := map[string][]store.FlowStatsSnapshot{}
	for k := 0; k < 12; k++ {
		ts := now.Add(-time.Duration(11-k) * 5 * time.Minute).Unix()
		futureFlow["ALT0USDT"] = append(futureFlow["ALT0USDT"], store.FlowStatsSnapshot{
			Exchange:            "binance",
			Symbol:              "ALT0USDT",
			Ts:                  ts,
			BucketQuoteVolume:   f64p(100_000),
			BucketTakerBuyQuote: f64p(55_000), // healthy 0.55 causal TBR
		})
	}
	// Future poison row at now + 5m with 0 taker buy trying to drag TBR < 0.44: must be ignored!
	futureFlow["ALT0USDT"] = append(futureFlow["ALT0USDT"], store.FlowStatsSnapshot{
		Exchange:            "binance",
		Symbol:              "ALT0USDT",
		Ts:                  now.Add(5 * time.Minute).Unix(),
		BucketQuoteVolume:   f64p(10_000_000),
		BucketTakerBuyQuote: f64p(0),
	})

	repo := &funnelTestRepo{
		latest:    batchNow,
		batches:   [][]store.MarketSnapshot{batch4h, batch1h, batchNow, batchFuture},
		flowBatch: futureFlow,
		kv:        map[string]string{},
	}
	prov := NewProviderWithClock(repo, func() time.Time { return now })

	// 1. Legacy mode must NOT write FunnelV2SystemConfigKey.
	legacyCoins, err := prov.SelectAI500Coins(SelectionParams{}, 5)
	if err != nil || len(legacyCoins) != 5 {
		t.Fatalf("legacy SelectAI500Coins failed: %v (%d)", err, len(legacyCoins))
	}
	if _, wrote := repo.kv[FunnelV2SystemConfigKey]; wrote {
		t.Fatalf("legacy mode must never write %s", FunnelV2SystemConfigKey)
	}

	// 2. Funnel mode: future rows ignored, ALT0USDT survives, state persisted.
	fParams := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
	}
	rep, err := prov.SelectAI500Funnel(fParams)
	if err != nil {
		t.Fatalf("SelectAI500Funnel error: %v", err)
	}
	if rep.Stage0.Regime != FunnelRegimeUP {
		t.Fatalf("expected UP regime from causal -4h/-1h snapshots, got %+v", rep.Stage0)
	}
	foundAlt0 := false
	for _, c := range rep.LiveCoins {
		if c.Symbol == "ALT0USDT" {
			foundAlt0 = true
			if c.TakerBuyShare1h == nil || *c.TakerBuyShare1h < 0.54 {
				t.Fatalf("future flow row leaked into TakerBuyShare1h: %v", c.TakerBuyShare1h)
			}
		}
	}
	if !foundAlt0 {
		t.Fatalf("expected ALT0USDT in LiveCoins, got %+v", rep.LiveCoins)
	}
	if repo.kv[FunnelV2SystemConfigKey] == "" {
		t.Fatalf("expected funnel hysteresis state persisted to system_config")
	}

	// 3. Record 3h post-stop cooldown on (ALT0USDT, long) -> blocked on next 5m round!
	prov.RecordFunnelStopCooldown("ALT0USDT", "long", now)
	now2 := now.Add(5 * time.Minute)
	repo.latest = mkBatch(now2, 1.002)
	repo.batches = append(repo.batches, repo.latest)
	prov2 := NewProviderWithClock(repo, func() time.Time { return now2 })
	rep2, err := prov2.SelectAI500Funnel(fParams)
	if err != nil {
		t.Fatalf("SelectAI500Funnel round 2 error: %v", err)
	}
	for _, c := range rep2.LiveCoins {
		if c.Symbol == "ALT0USDT" {
			t.Fatalf("ALT0USDT must be blocked by 3h post-stop cooldown, got %+v", rep2.LiveCoins)
		}
	}
}

func TestReachScoreAndStage1HysteresisFlipCooldown(t *testing.T) {
	// 1. ReachScore trapezoid geometry (Opus §5.2).
	if got := ReachScore(4.5); got != 0 {
		t.Fatalf("ReachScore(4.5) = %v, want 0", got)
	}
	if got := ReachScore(6.5); got < 0.49 || got > 0.51 {
		t.Fatalf("ReachScore(6.5) = %v, want 0.5", got)
	}
	if got := ReachScore(15.0); got != 1.0 {
		t.Fatalf("ReachScore(15.0) = %v, want 1.0", got)
	}
	if got := ReachScore(37.5); got < 0.49 || got > 0.51 {
		t.Fatalf("ReachScore(37.5) = %v, want 0.5", got)
	}
	if got := ReachScore(52.0); got != 0 {
		t.Fatalf("ReachScore(52.0) = %v, want 0", got)
	}

	// 2. Incumbent min-tenure (3 cycles) + 1h flip-side cooldown (with short_distribution exemption).
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	st := newFunnelV2State()
	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   false, // both sides active to test flip cooldown
	}

	// Round 1: INCUMBENTUSDT enters LongPool in CHOP (M4 = 0, mom4h = +2.5 >= +1.0 rel4h).
	// Include 3 >35% top gainers (so INCUMBENTUSDT at +6% is not in top-3 gainers) + 3 negative coins so B4=0.50 -> CHOP.
	snaps := []SymbolSnapshot{
		makeFunnelSnap("INCUMBENTUSDT", 10, 6.0, 15_000_000, 10_000_000, 12.0, 0.70, 0.0001),
		makeFunnelSnap("PUMP1USDT", 10, 41.0, 15_000_000, 10_000_000, 38.0, 0.90, 0.0001),
		makeFunnelSnap("PUMP2USDT", 10, 42.0, 15_000_000, 10_000_000, 38.0, 0.90, 0.0001),
		makeFunnelSnap("PUMP3USDT", 10, 43.0, 15_000_000, 10_000_000, 38.0, 0.90, 0.0001),
		makeFunnelSnap("NEUTRAL1USDT", 10, -0.2, 15_000_000, 10_000_000, 10.0, 0.50, 0.0),
		makeFunnelSnap("NEUTRAL2USDT", 10, -0.3, 15_000_000, 10_000_000, 10.0, 0.50, 0.0),
		makeFunnelSnap("NEUTRAL3USDT", 10, -0.4, 15_000_000, 10_000_000, 10.0, 0.50, 0.0),
		makeFunnelSnap("NEUTRAL4USDT", 10, -0.5, 15_000_000, 10_000_000, 10.0, 0.50, 0.0),
	}
	m1 := map[string]float64{
		"INCUMBENTUSDT": 0.5, "PUMP1USDT": 2.0, "PUMP2USDT": 2.0, "PUMP3USDT": 2.0,
		"NEUTRAL1USDT": -0.1, "NEUTRAL2USDT": -0.1, "NEUTRAL3USDT": -0.1, "NEUTRAL4USDT": -0.1,
	}
	m4 := map[string]float64{
		"INCUMBENTUSDT": 2.5, "PUMP1USDT": 8.0, "PUMP2USDT": 8.0, "PUMP3USDT": 8.0,
		"NEUTRAL1USDT": -0.2, "NEUTRAL2USDT": -0.2, "NEUTRAL3USDT": -0.2, "NEUTRAL4USDT": -0.2,
	}

	r1 := SelectFunnelFromSnapshots(snaps, t0, m1, m4, nil, params, st)
	if len(r1.LiveCoins) != 1 || r1.LiveCoins[0].Symbol != "INCUMBENTUSDT" {
		t.Fatalf("round 1 expected INCUMBENTUSDT admitted, got %+v", r1.LiveCoins)
	}

	// Round 2 (+5m): soft dip (mom4h drops to +0.3%, below holdPass +0.6%, while mom1h=-0.3% is NOT a hard safety reversal):
	// Min-tenure (TenureCycles=1 < 3) must retain INCUMBENTUSDT!
	m4["INCUMBENTUSDT"] = 0.3
	m1["INCUMBENTUSDT"] = -0.3
	r2 := SelectFunnelFromSnapshots(snaps, t0.Add(5*time.Minute), m1, m4, nil, params, st)
	if len(r2.LiveCoins) != 1 || r2.LiveCoins[0].Symbol != "INCUMBENTUSDT" {
		t.Fatalf("round 2 expected min-tenure buffer to retain INCUMBENTUSDT, got %+v", r2.LiveCoins)
	}

	// Round 3 (+10m): hard 1h reversal (mom1h = -2.5% < -2.0%) immediately evicts INCUMBENTUSDT from LongPool,
	// recording ExitAt["INCUMBENTUSDT:long"] = t0+10m, AND 1h flip-side cooldown blocks immediate short_downtrend flip!
	snaps[0] = makeFunnelSnap("INCUMBENTUSDT", 10, -3.0, 15_000_000, 10_000_000, 12.0, 0.25, 0.0000)
	m4["INCUMBENTUSDT"] = -3.0
	m1["INCUMBENTUSDT"] = -2.5
	r3 := SelectFunnelFromSnapshots(snaps, t0.Add(10*time.Minute), m1, m4, nil, params, st)
	for _, c := range r3.LiveCoins {
		if c.Symbol == "INCUMBENTUSDT" {
			t.Fatalf("round 3 expected hard reversal eviction + 1h flip cooldown block on short_downtrend, got %+v", r3.LiveCoins)
		}
	}

	// After 65 minutes (> 1h flip cooldown), short_downtrend is allowed!
	r4 := SelectFunnelFromSnapshots(snaps, t0.Add(75*time.Minute), m1, m4, nil, params, st)
	if len(r4.LiveCoins) != 1 || r4.LiveCoins[0].Symbol != "INCUMBENTUSDT" || r4.LiveCoins[0].Side != "short" {
		t.Fatalf("round 4 (+75m) expected INCUMBENTUSDT admitted on short side after 1h flip cooldown, got %+v", r4.LiveCoins)
	}
}

func TestResolveFunnelSendQuotas_AutoCustomClampAndPoolCap(t *testing.T) {
	type tc struct {
		name                  string
		regime                string
		longOn, shortOn, gate bool
		poolDepth, sendQuota  int
		wantL, wantS, wantTot int
		wantMerge             bool
	}
	cases := []tc{
		// Auto (0): total 2 preserved as 1 trend + 1 probe in UP/DOWN, 1L/1S in CHOP; ungated mixed 4 merged
		{name: "auto_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 0, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},
		{name: "auto_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 0, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},
		{name: "auto_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 0, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},
		{name: "auto_ungated_mixed", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: false, poolDepth: 0, sendQuota: 0, wantL: 4, wantS: 4, wantTot: 4, wantMerge: true},

		// Odd N=1: trend side only (no probe): UP 1L/0S, DOWN 0L/1S, CHOP ceil(1/2)L+ceil(1/2)S = 1L+1S
		{name: "N1_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 1, wantL: 1, wantS: 0, wantTot: 1, wantMerge: false},
		{name: "N1_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 1, wantL: 0, wantS: 1, wantTot: 1, wantMerge: false},
		{name: "N1_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 1, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},

		// Even N=2: UP 1L+1S, DOWN 1L+1S, CHOP 1L+1S
		{name: "N2_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 2, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},
		{name: "N2_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 2, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},
		{name: "N2_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 2, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},

		// Odd N=3: UP 2L+1S, DOWN 1L+2S, CHOP ceil(3/2)L+ceil(3/2)S = 2L+2S
		{name: "N3_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 3, wantL: 2, wantS: 1, wantTot: 3, wantMerge: false},
		{name: "N3_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 3, wantL: 1, wantS: 2, wantTot: 3, wantMerge: false},
		{name: "N3_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 3, wantL: 2, wantS: 2, wantTot: 4, wantMerge: false},

		// Even N=4: UP 3L+1S, DOWN 1L+3S, CHOP 2L+2S
		{name: "N4_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 4, wantL: 3, wantS: 1, wantTot: 4, wantMerge: false},
		{name: "N4_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 4, wantL: 1, wantS: 3, wantTot: 4, wantMerge: false},
		{name: "N4_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 4, wantL: 2, wantS: 2, wantTot: 4, wantMerge: false},

		// Odd N=5: UP 4L+1S, DOWN 1L+4S, CHOP 3L+3S
		{name: "N5_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 5, wantL: 4, wantS: 1, wantTot: 5, wantMerge: false},
		{name: "N5_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 5, wantL: 1, wantS: 4, wantTot: 5, wantMerge: false},
		{name: "N5_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 5, wantL: 3, wantS: 3, wantTot: 6, wantMerge: false},

		// Clamping: <0 -> auto (0 -> 1+1); >8 -> 8 (UP 7L+1S, DOWN 1L+7S, CHOP 4L+4S)
		{name: "clamp_neg_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: -4, wantL: 1, wantS: 1, wantTot: 2, wantMerge: false},
		{name: "clamp_12_UP", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 12, wantL: 7, wantS: 1, wantTot: 8, wantMerge: false},
		{name: "clamp_12_DOWN", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 12, wantL: 1, wantS: 7, wantTot: 8, wantMerge: false},
		{name: "clamp_12_CHOP", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 0, sendQuota: 12, wantL: 4, wantS: 4, wantTot: 8, wantMerge: false},

		// Pool-depth cap: poolDepth=3 caps UP (7L+1S) -> 3L+1S, DOWN (1L+7S) -> 1L+3S, CHOP 4L+4S -> 3L+3S
		{name: "pool3_cap_UP_N8", regime: FunnelRegimeUP, longOn: true, shortOn: true, gate: true, poolDepth: 3, sendQuota: 8, wantL: 3, wantS: 1, wantTot: 4, wantMerge: false},
		{name: "pool3_cap_DOWN_N8", regime: FunnelRegimeDOWN, longOn: true, shortOn: true, gate: true, poolDepth: 3, sendQuota: 8, wantL: 1, wantS: 3, wantTot: 4, wantMerge: false},
		{name: "pool3_cap_CHOP_N8", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: true, poolDepth: 3, sendQuota: 8, wantL: 3, wantS: 3, wantTot: 6, wantMerge: false},

		// Side disabled + ungated custom quota
		{name: "long_only_UP_N4", regime: FunnelRegimeUP, longOn: true, shortOn: false, gate: true, poolDepth: 0, sendQuota: 4, wantL: 4, wantS: 0, wantTot: 4, wantMerge: false},
		{name: "long_only_DOWN_N4", regime: FunnelRegimeDOWN, longOn: true, shortOn: false, gate: true, poolDepth: 0, sendQuota: 4, wantL: 1, wantS: 0, wantTot: 1, wantMerge: false},
		{name: "long_only_DOWN_N1", regime: FunnelRegimeDOWN, longOn: true, shortOn: false, gate: true, poolDepth: 0, sendQuota: 1, wantL: 0, wantS: 0, wantTot: 0, wantMerge: false},
		{name: "long_only_CHOP_N5", regime: FunnelRegimeCHOP, longOn: true, shortOn: false, gate: true, poolDepth: 0, sendQuota: 5, wantL: 3, wantS: 0, wantTot: 3, wantMerge: false},
		{name: "both_off", regime: FunnelRegimeUP, longOn: false, shortOn: false, gate: true, poolDepth: 0, sendQuota: 4, wantL: 0, wantS: 0, wantTot: 0, wantMerge: false},
		{name: "ungated_mixed_N6_CHOP_auto_pool6", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: false, poolDepth: 0, sendQuota: 6, wantL: 6, wantS: 6, wantTot: 6, wantMerge: true},
		{name: "ungated_mixed_N8_pool3", regime: FunnelRegimeCHOP, longOn: true, shortOn: true, gate: false, poolDepth: 3, sendQuota: 8, wantL: 3, wantS: 3, wantTot: 6, wantMerge: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotL, gotS, gotTot, gotMerge := ResolveFunnelSendQuotas(c.regime, c.longOn, c.shortOn, c.gate, c.poolDepth, c.sendQuota)
			if gotL != c.wantL || gotS != c.wantS || gotTot != c.wantTot || gotMerge != c.wantMerge {
				t.Fatalf("ResolveFunnelSendQuotas(%s, L=%v, S=%v, gate=%v, pool=%d, send=%d) = (%d,%d,%d,%v), want (%d,%d,%d,%v)",
					c.regime, c.longOn, c.shortOn, c.gate, c.poolDepth, c.sendQuota,
					gotL, gotS, gotTot, gotMerge, c.wantL, c.wantS, c.wantTot, c.wantMerge)
			}
		})
	}

	// Verify SelectFunnelFromSnapshots records resolved send quotas on FunnelRoundReport.
	rep := SelectFunnelFromSnapshots(nil, time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), nil, nil, nil, SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
		FunnelSendQuota:    5,
	}, nil)
	// Empty universe degrades to CHOP -> ceil(5/2) = 3L + 3S = 6.
	if rep.LongSendQuota != 3 || rep.ShortSendQuota != 3 || rep.TotalSendQuota != 6 {
		t.Fatalf("expected empty CHOP report send quotas (3,3,6), got (%d,%d,%d)", rep.LongSendQuota, rep.ShortSendQuota, rep.TotalSendQuota)
	}
}

func TestRegimeProbeQuotas_Stage1CounterDepthAndSendSplits(t *testing.T) {
	t0 := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

	// 1. Stage 1 counter-side pool depth > 0 in UP and DOWN (and unchanged when regime gate is OFF).
	if l, s := ResolveFunnelStage1Quotas(FunnelRegimeUP, true, true, true, 0); l != 12 || s != 6 {
		t.Fatalf("UP gated Stage 1 quotas = (%d, %d), want (12, 6) with counter-side depth > 0", l, s)
	}
	if l, s := ResolveFunnelStage1Quotas(FunnelRegimeDOWN, true, true, true, 0); l != 6 || s != 12 {
		t.Fatalf("DOWN gated Stage 1 quotas = (%d, %d), want (6, 12) with counter-side depth > 0", l, s)
	}
	if l, s := ResolveFunnelStage1Quotas(FunnelRegimeCHOP, true, true, true, 0); l != 6 || s != 6 {
		t.Fatalf("CHOP gated Stage 1 quotas = (%d, %d), want (6, 6)", l, s)
	}
	if l, s := ResolveFunnelStage1Quotas(FunnelRegimeUP, true, true, false, 0); l != 12 || s != 12 {
		t.Fatalf("UP ungated Stage 1 quotas = (%d, %d), want (12, 12)", l, s)
	}
	if l, s := ResolveFunnelStage1Quotas(FunnelRegimeDOWN, true, true, false, 0); l != 12 || s != 12 {
		t.Fatalf("DOWN ungated Stage 1 quotas = (%d, %d), want (12, 12)", l, s)
	}

	// 2. Send-quota splits for funnel_send_quota=4, auto (0), quota=1, and regime gate OFF.
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeDOWN, true, true, true, 0, 4); l != 1 || s != 3 || tot != 4 || merge {
		t.Fatalf("DOWN quota=4 = (%d,%d,%d,%v), want (1,3,4,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeUP, true, true, true, 0, 4); l != 3 || s != 1 || tot != 4 || merge {
		t.Fatalf("UP quota=4 = (%d,%d,%d,%v), want (3,1,4,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeCHOP, true, true, true, 0, 4); l != 2 || s != 2 || tot != 4 || merge {
		t.Fatalf("CHOP quota=4 = (%d,%d,%d,%v), want (2,2,4,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeDOWN, true, true, true, 0, 0); l != 1 || s != 1 || tot != 2 || merge {
		t.Fatalf("DOWN auto(0) = (%d,%d,%d,%v), want (1,1,2,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeUP, true, true, true, 0, 0); l != 1 || s != 1 || tot != 2 || merge {
		t.Fatalf("UP auto(0) = (%d,%d,%d,%v), want (1,1,2,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeDOWN, true, true, true, 0, 1); l != 0 || s != 1 || tot != 1 || merge {
		t.Fatalf("DOWN quota=1 = (%d,%d,%d,%v), want (0,1,1,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeUP, true, true, true, 0, 1); l != 1 || s != 0 || tot != 1 || merge {
		t.Fatalf("UP quota=1 = (%d,%d,%d,%v), want (1,0,1,false)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeDOWN, true, true, false, 0, 4); l != 4 || s != 4 || tot != 4 || !merge {
		t.Fatalf("DOWN gate=false quota=4 = (%d,%d,%d,%v), want (4,4,4,true)", l, s, tot, merge)
	}
	if l, s, tot, merge := ResolveFunnelSendQuotas(FunnelRegimeUP, true, false, false, 0, 0); l != 2 || s != 0 || tot != 2 || merge {
		t.Fatalf("UP gate=false long-only auto = (%d,%d,%d,%v), want (2,0,2,false)", l, s, tot, merge)
	}

	// 3. End-to-end SelectFunnelFromSnapshots in DOWN with 3 top-gainer decoys (>35%),
	// 8 counter-trend probe longs, and 18 trend shorts (B4 = 11/35 = 0.314 <= 0.35, B1 <= 0.50, M4 <= -0.8 -> DOWN):
	// verifies Stage 1 counter-side depth = 6 populates 6 live probe longs while ShadowLongPool holds all 8.
	var downSnaps []SymbolSnapshot
	m1 := map[string]float64{}
	m4 := map[string]float64{}
	for i := 1; i <= 3; i++ {
		sym := fmt.Sprintf("TOPG%dUSDT", i)
		downSnaps = append(downSnaps, makeFunnelSnap(sym, 10, 40.0+float64(i), 20_000_000, 12_000_000, 35.0, 0.90, 0.0001))
		m4[sym] = 10.0
		m1[sym] = 2.0
	}
	for i := 1; i <= 8; i++ {
		sym := fmt.Sprintf("PROBELONG%dUSDT", i)
		downSnaps = append(downSnaps, makeFunnelSnap(sym, 10, 5.0+float64(i), 20_000_000, 12_000_000, 14.0, 0.70, 0.0001))
		m4[sym] = 1.5 + float64(i)*0.2
		m1[sym] = 0.6
	}
	for i := 1; i <= 24; i++ {
		sym := fmt.Sprintf("TRENDSHORT%02dUSDT", i)
		downSnaps = append(downSnaps, makeFunnelSnap(sym, 10, -6.0, 20_000_000, 12_000_000, 14.0, 0.25, 0.0000))
		m4[sym] = -3.0 - float64(i)*0.05
		m1[sym] = -0.8
	}

	repDown4 := SelectFunnelFromSnapshots(downSnaps, t0, m1, m4, nil, SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: true,
		FunnelRegimeGate:   true,
		FunnelSendQuota:    4,
	}, nil)
	if repDown4.Stage0.Regime != FunnelRegimeDOWN {
		t.Fatalf("expected DOWN regime, got %+v", repDown4.Stage0)
	}
	if repDown4.LongDepth != 6 || repDown4.ShortDepth != 12 || repDown4.LongSendQuota != 1 || repDown4.ShortSendQuota != 3 || repDown4.TotalSendQuota != 4 {
		t.Fatalf("unexpected DOWN N=4 report quotas: depth=(%d,%d) send=(%d,%d,%d)",
			repDown4.LongDepth, repDown4.ShortDepth, repDown4.LongSendQuota, repDown4.ShortSendQuota, repDown4.TotalSendQuota)
	}
	liveLongs, liveShorts := 0, 0
	for _, c := range repDown4.LiveCoins {
		if c.Side == "long" {
			liveLongs++
		} else if c.Side == "short" {
			liveShorts++
		}
	}
	if liveLongs != 6 || liveShorts != 12 {
		t.Fatalf("expected 6 live probe longs and 12 live trend shorts in DOWN Stage 1, got %dL / %dS", liveLongs, liveShorts)
	}
	if len(repDown4.ShadowLongPool) != 8 {
		t.Fatalf("expected ShadowLongPool to retain all 8 passing probe longs, got %d", len(repDown4.ShadowLongPool))
	}
	if len(repDown4.ShadowClosedCoins) != 0 {
		t.Fatalf("expected 0 ShadowClosedCoins when DOWN probe slot is active, got %+v", repDown4.ShadowClosedCoins)
	}
}

func TestStage1ChopLongCorridor_BoundariesHysteresisAndMom24Floor(t *testing.T) {
	oiFloor := 8_000_000.0
	baseSnap := func() SymbolSnapshot {
		// Exact CLV = (115 - 100) / (120 - 100) = 15/20 = 0.75; amp24 = 20/115*100 = 17.39%.
		oi := 10_000_000.0 / 115.0
		oiVal := 10_000_000.0
		return SymbolSnapshot{
			Symbol:          "TESTUSDT",
			LastPrice:       115.0,
			MarkPrice:       115.0,
			PriceChangePct:  5.0,
			QuoteVolume:     18_000_000.0,
			LowPrice:        100.0,
			HighPrice:       120.0,
			FundingRate:     0.0001,
			OpenInterest:    &oi,
			OpenInterestVal: &oiVal,
		}
	}

	// Stage0 CHOP with M4 = -0.50 so mom4h = +0.80 has rel4h = +1.30 >= +1.00 (isolating mom4h floor from rel4h).
	chopLowM4 := Stage0RegimeResult{Regime: FunnelRegimeCHOP, RawRegime: FunnelRegimeCHOP, B4: 0.48, B1: 0.50, M4: -0.50, Valid4hCount: 100}
	// Stage0 CHOP with M4 = +0.25 so rel4h boundaries (1.25 - 0.25 = 1.00 strict; 1.00 - 0.25 = 0.75 hold) are exact in IEEE-754.
	chopPosM4 := Stage0RegimeResult{Regime: FunnelRegimeCHOP, RawRegime: FunnelRegimeCHOP, B4: 0.52, B1: 0.50, M4: 0.25, Valid4hCount: 100}
	upStage0 := Stage0RegimeResult{Regime: FunnelRegimeUP, RawRegime: FunnelRegimeUP, B4: 0.70, B1: 0.60, M4: 1.50, Valid4hCount: 100}

	type boundaryCase struct {
		name      string
		stage0    Stage0RegimeResult
		mutate    func(*SymbolSnapshot)
		isTopGain bool
		mom4h     float64
		mom1h     float64
		tbr       *float64
		isHold    bool
		wantPass  bool
	}

	cases := []boundaryCase{
		// 1. mom4h strict [0.8, 18.0] and maintenance [0.6, 18.0] in CHOP
		{name: "chop_mom4h_strict_below_0.8", stage0: chopLowM4, mom4h: 0.79, mom1h: 0.5, wantPass: false},
		{name: "chop_mom4h_strict_at_0.8", stage0: chopLowM4, mom4h: 0.80, mom1h: 0.5, wantPass: true},
		{name: "chop_mom4h_strict_at_18.0", stage0: chopLowM4, mom4h: 18.00, mom1h: 0.5, wantPass: true},
		{name: "chop_mom4h_strict_above_18.0", stage0: chopLowM4, mom4h: 18.01, mom1h: 0.5, wantPass: false},
		{name: "chop_mom4h_hold_below_0.6", stage0: chopLowM4, mom4h: 0.59, mom1h: 0.5, isHold: true, wantPass: false},
		{name: "chop_mom4h_hold_at_0.6", stage0: chopLowM4, mom4h: 0.60, mom1h: 0.5, isHold: true, wantPass: true},
		{name: "chop_mom4h_hold_at_18.0", stage0: chopLowM4, mom4h: 18.00, mom1h: 0.5, isHold: true, wantPass: true},
		{name: "chop_mom4h_hold_above_18.0", stage0: chopLowM4, mom4h: 18.01, mom1h: 0.5, isHold: true, wantPass: false},

		// 2. rel4h = mom4h - M4 >= +1.0% (strict) and >= +0.75% (hold) still enforced in CHOP
		{name: "chop_rel4h_strict_below_1.0", stage0: chopPosM4, mom4h: 1.24, mom1h: 0.5, wantPass: false},
		{name: "chop_rel4h_strict_at_1.0", stage0: chopPosM4, mom4h: 1.25, mom1h: 0.5, wantPass: true},
		{name: "chop_rel4h_hold_below_0.75", stage0: chopPosM4, mom4h: 0.99, mom1h: 0.5, isHold: true, wantPass: false},
		{name: "chop_rel4h_hold_at_0.75", stage0: chopPosM4, mom4h: 1.00, mom1h: 0.5, isHold: true, wantPass: true},

		// 3. CLV [0.55, 0.92] in CHOP (vs unbounded ceiling in UP) using exact binary fractions
		{
			name: "chop_clv_below_0.55", stage0: chopLowM4, mom4h: 2.0, mom1h: 0.5, wantPass: false,
			mutate: func(s *SymbolSnapshot) {
				s.LowPrice, s.HighPrice, s.LastPrice, s.MarkPrice = 100.0, 120.0, 110.98, 110.98
			}, // 0.549
		},
		{
			name: "chop_clv_at_0.55", stage0: chopLowM4, mom4h: 2.0, mom1h: 0.5, wantPass: true,
			mutate: func(s *SymbolSnapshot) {
				s.LowPrice, s.HighPrice, s.LastPrice, s.MarkPrice = 100.0, 120.0, 111.0, 111.0
			}, // 11/20 = 0.55 exact
		},
		{
			name: "chop_clv_hold_below_0.55", stage0: chopLowM4, mom4h: 2.0, mom1h: 0.5, isHold: true, wantPass: false,
			mutate: func(s *SymbolSnapshot) {
				s.LowPrice, s.HighPrice, s.LastPrice, s.MarkPrice = 100.0, 120.0, 110.98, 110.98
			}, // 0.549
		},
		{
			name: "chop_clv_at_0.92", stage0: chopLowM4, mom4h: 2.0, mom1h: 0.5, wantPass: true,
			mutate: func(s *SymbolSnapshot) {
				s.LowPrice, s.HighPrice, s.LastPrice, s.MarkPrice = 100.0, 125.0, 123.0, 123.0
			}, // 23/25 = 0.92 exact
		},
		{
			name: "chop_clv_above_0.92", stage0: chopLowM4, mom4h: 2.0, mom1h: 0.5, wantPass: false,
			mutate: func(s *SymbolSnapshot) {
				s.LowPrice, s.HighPrice, s.LastPrice, s.MarkPrice = 100.0, 125.0, 123.05, 123.05
			}, // 0.922 > 0.92
		},
		{
			name: "up_clv_above_0.92_allowed", stage0: upStage0, mom4h: 2.0, mom1h: 0.5, wantPass: true,
			mutate: func(s *SymbolSnapshot) {
				s.LowPrice, s.HighPrice, s.LastPrice, s.MarkPrice = 100.0, 125.0, 123.05, 123.05
			},
		},

		// 4. TakerBuyShare in [0.44, 0.50) passes CHOP Stage 1; < 0.44 with mom1h > 0 trap-vetoes
		{name: "chop_tbr_at_0.44_mom1h_pos_passes", stage0: chopLowM4, mom4h: 2.0, mom1h: 1.0, tbr: f64p(0.44), wantPass: true},
		{name: "chop_tbr_0.47_in_0.44_0.50_passes", stage0: chopLowM4, mom4h: 2.0, mom1h: 1.0, tbr: f64p(0.47), wantPass: true},
		{name: "chop_tbr_hold_0.45_passes", stage0: chopLowM4, mom4h: 2.0, mom1h: 1.0, tbr: f64p(0.45), isHold: true, wantPass: true},
		{name: "chop_tbr_below_0.44_mom1h_pos_trap_veto", stage0: chopLowM4, mom4h: 2.0, mom1h: 1.0, tbr: f64p(0.439), wantPass: false},
		{name: "chop_tbr_below_0.44_mom1h_neg_no_trap", stage0: chopLowM4, mom4h: 2.0, mom1h: -0.4, tbr: f64p(0.40), wantPass: true},

		// 5. mom24 symmetric floor [-25.0%, +35.0%] + top-3 gainer exclusion across regimes
		{
			name: "chop_mom24_negative_early_reversal_passes", stage0: chopLowM4, mom4h: 2.5, mom1h: 1.2, wantPass: true,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = -12.0 },
		},
		{
			name: "chop_mom24_at_minus_25_passes", stage0: chopLowM4, mom4h: 2.5, mom1h: 1.2, wantPass: true,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = -25.0 },
		},
		{
			name: "chop_mom24_below_minus_25_fails", stage0: chopLowM4, mom4h: 2.5, mom1h: 1.2, wantPass: false,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = -25.01 },
		},
		{
			name: "up_mom24_at_minus_25_passes", stage0: upStage0, mom4h: 2.5, mom1h: 1.2, wantPass: true,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = -25.0 },
		},
		{
			name: "up_mom24_below_minus_25_fails", stage0: upStage0, mom4h: 2.5, mom1h: 1.2, wantPass: false,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = -25.01 },
		},
		{
			name: "chop_mom24_at_plus_35_passes", stage0: chopLowM4, mom4h: 6.0, mom1h: 1.2, wantPass: true,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = 35.0 },
		},
		{
			name: "chop_mom24_above_plus_35_fails", stage0: chopLowM4, mom4h: 6.0, mom1h: 1.2, wantPass: false,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = 35.01 },
		},
		{
			name: "chop_mom24_top_gainer_excluded", stage0: chopLowM4, mom4h: 6.0, mom1h: 1.2, isTopGain: true, wantPass: false,
			mutate: func(s *SymbolSnapshot) { s.PriceChangePct = 20.0 },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := baseSnap()
			if tc.mutate != nil {
				tc.mutate(&snap)
			}
			var fl *FunnelV2FlowFacts
			if tc.tbr != nil {
				fl = &FunnelV2FlowFacts{TakerBuyShare1h: tc.tbr}
			}
			m4, m1 := tc.mom4h, tc.mom1h
			_, got := evalFunnelV2LongCorridor(snap, tc.stage0, oiFloor, tc.isTopGain, &m4, &m1, fl, tc.isHold)
			if got != tc.wantPass {
				t.Fatalf("%s: evalFunnelV2LongCorridor pass = %v, want %v (mom24=%.2f mom4h=%.2f M4=%.2f isHold=%v)",
					tc.name, got, tc.wantPass, snap.PriceChangePct, m4, tc.stage0.M4, tc.isHold)
			}
		})
	}

	// End-to-end stateful CHOP check: an early-reversal long (mom24 = -14.0%) enters on round 1,
	// advances past min-tenure (3 rounds), and holds cleanly via relaxed holdPass on round 4
	// at mom4h = +0.65% (rel4h = +1.15% >= +0.75%), CLV = 0.56, TBR = 0.45 (FailStreak stays 0!).
	t0 := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	st := newFunnelV2State()
	params := SelectionParams{
		FunnelV2Mode:       true,
		FunnelLongEnabled:  true,
		FunnelShortEnabled: false,
		FunnelRegimeGate:   true,
	}
	snaps := []SymbolSnapshot{
		makeFunnelSnap("PUMP1USDT", 10, 40.0, 20_000_000, 12_000_000, 35.0, 0.90, 0.0001),
		makeFunnelSnap("PUMP2USDT", 10, 41.0, 20_000_000, 12_000_000, 35.0, 0.90, 0.0001),
		makeFunnelSnap("PUMP3USDT", 10, 42.0, 20_000_000, 12_000_000, 35.0, 0.90, 0.0001),
		makeFunnelSnap("EARLYREVUSDT", 10, -14.0, 18_000_000, 10_000_000, 15.0, 0.58, 0.0001),
		makeFunnelSnap("DEEPDUMPUSDT", 10, -26.0, 18_000_000, 10_000_000, 30.0, 0.60, 0.0001),
	}
	m1 := map[string]float64{"PUMP1USDT": 1.5, "PUMP2USDT": 1.5, "PUMP3USDT": 1.5, "EARLYREVUSDT": 0.9, "DEEPDUMPUSDT": 0.9}
	m4 := map[string]float64{"PUMP1USDT": 8.0, "PUMP2USDT": 8.0, "PUMP3USDT": 8.0, "EARLYREVUSDT": 1.2, "DEEPDUMPUSDT": 2.5}
	for i := 1; i <= 5; i++ {
		sym := fmt.Sprintf("NEG%dUSDT", i)
		snaps = append(snaps, makeFunnelSnap(sym, 10, -2.0, 10_000_000, 8_000_000, 10.0, 0.40, 0.0))
		m4[sym] = -1.5
		m1[sym] = -0.3
	}
	flow := map[string]*FunnelV2FlowFacts{
		"EARLYREVUSDT": {TakerBuyShare1h: f64p(0.46)},
	}
	for r := 0; r < 3; r++ {
		repR := SelectFunnelFromSnapshots(snaps, t0.Add(time.Duration(r)*5*time.Minute), m1, m4, flow, params, st)
		if repR.Stage0.Regime != FunnelRegimeCHOP {
			t.Fatalf("round %d expected CHOP, got %+v", r+1, repR.Stage0)
		}
		if len(repR.LiveCoins) != 1 || repR.LiveCoins[0].Symbol != "EARLYREVUSDT" {
			t.Fatalf("round %d expected ONLY EARLYREVUSDT (DEEPDUMPUSDT at -26%% excluded), got %+v", r+1, repR.LiveCoins)
		}
	}
	// Round 4 (past 3-cycle min-tenure): dip to hold band (mom4h=+0.65%, CLV=0.56, TBR=0.45, M4=-0.425 -> rel4h=+1.075%).
	snaps[3] = makeFunnelSnap("EARLYREVUSDT", 10, -14.5, 9_000_000, 10_000_000, 15.0, 0.56, 0.0001)
	m4["EARLYREVUSDT"] = 0.65
	flow["EARLYREVUSDT"] = &FunnelV2FlowFacts{TakerBuyShare1h: f64p(0.45)}
	repR4 := SelectFunnelFromSnapshots(snaps, t0.Add(15*time.Minute), m1, m4, flow, params, st)
	if len(repR4.LiveCoins) != 1 || repR4.LiveCoins[0].Symbol != "EARLYREVUSDT" {
		t.Fatalf("round 4 expected EARLYREVUSDT held via UP-equivalent maintenance corridor in CHOP, got %+v", repR4.LiveCoins)
	}
	if st.LongMembers["EARLYREVUSDT"].FailStreak != 0 {
		t.Fatalf("expected EARLYREVUSDT to pass holdPass directly (FailStreak=0), got %+v", st.LongMembers["EARLYREVUSDT"])
	}
}
