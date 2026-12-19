package store

import (
	"sort"
	"strings"
	"time"
)

// Scoring yardstick for the post-hoc signal scorer (P9b). This file is the
// pure math; the tracker service feeds it price paths and persists the
// results. The definitions are deliberately simple and fixed — they grade
// decisions after the fact, they are not a trading rule.
//
// Price path: point samples (the localdata snapshots land every 5
// minutes; kline closes fill gaps). A "hit" is the first sample that
// reaches or crosses the plan level; the exit is taken AT the plan price,
// per the task yardstick ("first-hit scoring + fee-net R at the plan's
// prices").
//
// Fees: SignalScoreFeeRatePerSide is charged on entry and on exit
// notional. 0.1% per side mirrors trader.takerFeeRate — the codebase's
// only standing fee assumption for hypothetical fills (the same constant
// the open path uses for margin sizing). Realized-fee statistics (P8) use
// actual exchange fees; hypothetical scores cannot, so they use this.
//
// R: one R is the plan's risk unit, |entry − stop_loss|. Fee-net R is the
// gross R minus the round-trip fee expressed in the same unit:
//
//	feeR   = feeRate × (entry + exit) / |entry − SL|
//	netR   = grossR − feeR
//
// Excursions are percentages of the entry price. For plan rows they are
// direction-aware (favorable = the position's profit direction). For
// horizon rows (no position was taken) they use the long perspective:
// MFE ≥ 0 is the best long excursion, MAE ≤ 0 the worst.
const SignalScoreFeeRatePerSide = 0.001

// PricePoint is one sample on a price path.
type PricePoint struct {
	T     time.Time
	Price float64
}

// PlanState is the incremental state of a plan row being tracked.
type PlanState struct {
	MFEPct     float64   // best direction-aware favorable excursion %, ≥ 0
	MAEPct     float64   // worst direction-aware excursion %, ≤ 0
	Hit        string    // "" | "tp_hit" | "sl_hit"
	HitAt      time.Time // sample time of the first hit
	ExitPrice  float64   // plan price at the hit (TP or SL)
	LastPrice  float64   // most recent sample price
	Samples    int       // samples consumed so far
}

func planDir(side string) float64 {
	if side == "short" {
		return -1
	}
	return 1
}

// AdvancePlan folds new path samples into a plan row's state. Samples must
// be newer than the state's previous samples and in time order; the caller
// owns that bookkeeping (LastAdvancedAt on the row). Once Hit is set the
// state is terminal and later samples are ignored.
func AdvancePlan(side string, entry, stopLoss, takeProfit float64, st PlanState, pts []PricePoint) PlanState {
	if entry <= 0 || stopLoss <= 0 || takeProfit < 0 {
		return st
	}
	dir := planDir(side)
	for _, p := range pts {
		if st.Hit != "" {
			break
		}
		if p.Price <= 0 {
			continue
		}
		st.Samples++
		st.LastPrice = p.Price
		fav := dir * (p.Price - entry) / entry * 100
		if fav > st.MFEPct {
			st.MFEPct = fav
		}
		if fav < st.MAEPct {
			st.MAEPct = fav
		}
		if side == "short" {
			if takeProfit > 0 && p.Price <= takeProfit {
				st.Hit, st.HitAt, st.ExitPrice = "tp_hit", p.T, takeProfit
			} else if p.Price >= stopLoss {
				st.Hit, st.HitAt, st.ExitPrice = "sl_hit", p.T, stopLoss
			}
		} else {
			if takeProfit > 0 && p.Price >= takeProfit {
				st.Hit, st.HitAt, st.ExitPrice = "tp_hit", p.T, takeProfit
			} else if p.Price <= stopLoss {
				st.Hit, st.HitAt, st.ExitPrice = "sl_hit", p.T, stopLoss
			}
		}
	}
	return st
}

// FeeNetR converts a plan outcome into gross and fee-net R multiples.
// ok=false when the plan geometry is degenerate (no risk unit).
func FeeNetR(side string, entry, stopLoss, exit float64) (grossR, netR float64, ok bool) {
	risk := entry - stopLoss
	if risk < 0 {
		risk = -risk
	}
	if entry <= 0 || risk <= 0 || exit <= 0 {
		return 0, 0, false
	}
	dir := planDir(side)
	grossR = dir * (exit - entry) / risk
	feeR := SignalScoreFeeRatePerSide * (entry + exit) / risk
	return grossR, grossR - feeR, true
}

// ReconcileHorizonExtremes enforces the mathematical invariant of a
// max/min-over-window metric across the horizons of one signal: a
// longer horizon's window contains every shorter horizon's window,
// so its final MFE can only be >= and its final MAE only <= the
// shorter horizons' finals. P38: horizon rows are seeded and advanced
// independently, and the kline-fallback path can feed them different
// samples — production showed MFE SHRINKING at longer horizons for
// the same signal (e.g. 0.272 at h=1 vs 0.253 at h=4), which is
// impossible for the same underlying path. Only finalized (done)
// rows participate; rows are mutated in place and the ones whose
// values changed are returned so the caller can persist them.
func ReconcileHorizonExtremes(rows []*SignalScore) []*SignalScore {
	done := make([]*SignalScore, 0, len(rows))
	for _, r := range rows {
		if r != nil && r.Status == SignalScoreDone {
			done = append(done, r)
		}
	}
	sort.SliceStable(done, func(i, j int) bool { return done[i].HorizonHours < done[j].HorizonHours })

	var changed []*SignalScore
	runMax := 0.0
	runMin := 0.0
	started := false
	for _, r := range done {
		if !started {
			runMax, runMin, started = r.MFEPct, r.MAEPct, true
			continue
		}
		dirty := false
		if r.MFEPct < runMax {
			r.MFEPct = runMax
			dirty = true
		} else if r.MFEPct > runMax {
			runMax = r.MFEPct
		}
		if r.MAEPct > runMin {
			r.MAEPct = runMin
			dirty = true
		} else if r.MAEPct < runMin {
			runMin = r.MAEPct
		}
		if dirty {
			changed = append(changed, r)
		}
	}
	return changed
}

// HorizonMetrics computes the fixed-horizon forward metrics for a
// watch-only candidate from its path samples (long perspective):
// forward return at the last sample, best and worst excursion.
func HorizonMetrics(entry float64, pts []PricePoint) (fwdPct, mfePct, maePct, lastPrice float64, n int) {
	return HorizonMetricsForSide("long", entry, pts)
}

// HorizonMetricsForSide computes fixed-horizon forward metrics from the
// specified direction ("short" negates returns and swaps MFE/MAE; any
// other value uses the long perspective).
func HorizonMetricsForSide(side string, entry float64, pts []PricePoint) (fwdPct, mfePct, maePct, lastPrice float64, n int) {
	if entry <= 0 {
		return 0, 0, 0, 0, 0
	}
	dir := planDir(strings.ToLower(strings.TrimSpace(side)))
	for _, p := range pts {
		if p.Price <= 0 {
			continue
		}
		n++
		lastPrice = p.Price
		pct := dir * (p.Price - entry) / entry * 100
		if pct > mfePct {
			mfePct = pct
		}
		if pct < maePct {
			maePct = pct
		}
	}
	if n > 0 {
		fwdPct = dir * (lastPrice - entry) / entry * 100
	}
	return fwdPct, mfePct, maePct, lastPrice, n
}
