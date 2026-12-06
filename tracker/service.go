// Package tracker implements the post-hoc signal scorer (P9b): every
// decision cycle's candidate coins get score rows that are tracked forward
// against the local market snapshot path, so strategies and coin sources
// can be graded on evidence instead of impressions.
//
// Two row kinds (yardstick in store/signal_score_math.go):
//   - plan rows: candidates the LLM turned into an open action with
//     explicit SL/TP — first-hit scoring at the plan's prices, fee-net R.
//   - horizon rows: watch-only candidates — standardized forward return /
//     MFE / MAE at 1h, 4h and 24h, long perspective.
//
// Price paths come FIRST from the P6 localdata snapshot tables
// (market_snapshots, 5-minute point samples already in the DB). The
// market kline provider is consulted only when a symbol has no snapshot
// coverage at all (e.g. Hyperliquid xyz assets that Binance snapshots do
// not cover). The service never places orders and never polls exchanges
// on its own loop.
package tracker

import (
	"context"
	"log"
	"strings"
	"time"

	"nofx/market"
	"nofx/store"
)

// Service is the background scorer loop, started from main like the
// localdata refresh service and stopped by context cancellation.
type Service struct {
	st  *store.Store
	cfg Config

	// watermark is the highest decision record ID seeded so far. It is
	// in-memory only: on restart it rewinds by SeedLookback and seeding
	// is idempotent, so rescans are harmless.
	watermark int64

	// klineFallback fetches close-price points for symbols without
	// snapshot coverage. Nil disables the fallback (used in tests).
	klineFallback func(symbol string, from, to time.Time) ([]store.PricePoint, error)
}

// Config controls the scorer loop.
type Config struct {
	TickInterval time.Duration
	SeedLookback int64 // decision records rescanned on startup
}

// DefaultConfig is the shipped configuration: advance every minute (the
// snapshot cadence is 5 minutes, so rows progress in near-real time).
var DefaultConfig = Config{
	TickInterval: time.Minute,
	SeedLookback: 500,
}

// NewService builds a scorer over the given store.
func NewService(st *store.Store, cfg Config) *Service {
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = DefaultConfig.TickInterval
	}
	if cfg.SeedLookback <= 0 {
		cfg.SeedLookback = DefaultConfig.SeedLookback
	}
	return &Service{st: st, cfg: cfg, klineFallback: klinePoints}
}

// Run seeds and advances immediately, then on every tick, until ctx is
// cancelled. Failures are logged, never fatal: scoring is evidence
// collection, not part of the trading path.
func (s *Service) Run(ctx context.Context) {
	if maxID, err := s.st.Decision().MaxRecordID(); err == nil {
		s.watermark = maxID - s.cfg.SeedLookback
		if s.watermark < 0 {
			s.watermark = 0
		}
	}
	s.Tick(ctx)
	ticker := time.NewTicker(s.cfg.TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("📴 signal scorer service stopped")
			return
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// Tick runs one seed + advance pass. Exported for tests and manual runs.
func (s *Service) Tick(ctx context.Context) {
	if err := s.seedNewRecords(); err != nil {
		log.Printf("⚠️ signal scorer: seed pass failed: %v", err)
	}
	if err := s.advanceTracking(); err != nil {
		log.Printf("⚠️ signal scorer: advance pass failed: %v", err)
	}
}

// ── Seeding ──────────────────────────────────────────────────────────────

// primarySource picks the grouping source for a candidate: the local
// AI500 pool outranks the other boards so the pool's own quality check
// (the point of the source grouping) is not diluted by co-membership.
func primarySource(sources []string) string {
	priority := []string{"ai500", "oi_top", "oi_low", "hyper_main", "hyper_all", "static"}
	for _, p := range priority {
		for _, s := range sources {
			if s == p {
				return p
			}
		}
	}
	if len(sources) > 0 {
		return sources[0]
	}
	return ""
}

func (s *Service) seedNewRecords() error {
	for {
		records, err := s.st.Decision().ListRecordsAfter(s.watermark, 100)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			return nil
		}
		for _, rec := range records {
			s.seedRecord(rec)
			if rec.ID > s.watermark {
				s.watermark = rec.ID
			}
		}
		if len(records) < 100 {
			return nil
		}
	}
}

func (s *Service) seedRecord(rec *store.DecisionRecord) {
	if len(rec.CandidateCoins) == 0 {
		return
	}
	// First open action per symbol decides plan eligibility.
	actions := make(map[string]store.DecisionAction)
	for _, a := range rec.Decisions {
		if a.Action != "open_long" && a.Action != "open_short" {
			continue
		}
		if _, ok := actions[a.Symbol]; !ok {
			actions[a.Symbol] = a
		}
	}

	for _, symbol := range rec.CandidateCoins {
		sources := rec.CandidateSources[symbol]
		base := store.SignalScore{
			DecisionRecordID: rec.ID,
			TraderID:         rec.TraderID,
			CycleNumber:      rec.CycleNumber,
			Symbol:           symbol,
			Source:           primarySource(sources),
			Sources:          strings.Join(sources, ","),
			DecisionTime:     rec.Timestamp,
			Status:           store.SignalScoreTracking,
			LastAdvanced:     rec.Timestamp,
		}
		// P30: carry the ai500 pattern tags + board side from the
		// decision record so forward returns can be grouped by tag.
		if meta, ok := rec.CandidateMeta[symbol]; ok {
			base.PatternTags = strings.Join(meta.Tags, ",")
			base.BoardSide = meta.Side
		}

		if act, ok := actions[symbol]; ok && act.StopLoss > 0 && act.TakeProfit > 0 {
			row := base
			row.Kind = store.SignalScoreKindPlan
			row.Action = act.Action
			row.Side = "long"
			if act.Action == "open_short" {
				row.Side = "short"
			}
			row.HorizonHours = int(store.PlanTrackingWindow / time.Hour)
			row.StopLoss = act.StopLoss
			row.TakeProfit = act.TakeProfit
			if entry, ok := s.entryPrice(symbol, rec.Timestamp); ok {
				row.PlanEntry = entry
			} else {
				row.Status = store.SignalScoreExpired
				row.Outcome = store.SignalOutcomeNoData
			}
			if _, err := s.st.SignalScore().Seed(&row); err != nil {
				log.Printf("⚠️ signal scorer: seed plan row failed (%s): %v", symbol, err)
			}
			continue
		}

		// Watch-only candidate: one row per standardized horizon.
		entry, entryOK := s.entryPrice(symbol, rec.Timestamp)
		for _, h := range []int{1, 4, 24} {
			row := base
			row.Kind = store.SignalScoreKindHorizon
			row.HorizonHours = h
			if act, ok := actions[symbol]; ok {
				row.Action = act.Action
			}
			if entryOK {
				row.PlanEntry = entry
			} else {
				row.Status = store.SignalScoreExpired
				row.Outcome = store.SignalOutcomeNoData
			}
			if _, err := s.st.SignalScore().Seed(&row); err != nil {
				log.Printf("⚠️ signal scorer: seed horizon row failed (%s): %v", symbol, err)
			}
		}
	}
}

// entryPrice resolves the decision-time reference price for a candidate:
// snapshot price near the decision first, kline fallback second.
func (s *Service) entryPrice(symbol string, t time.Time) (float64, bool) {
	if price, _, ok := s.st.MarketData().SnapshotPriceNear(market.Normalize(symbol), t, 15*time.Minute); ok {
		return price, true
	}
	if s.klineFallback != nil {
		pts, err := s.klineFallback(symbol, t.Add(-15*time.Minute), t.Add(15*time.Minute))
		if err == nil && len(pts) > 0 {
			best := pts[0]
			for _, p := range pts {
				if absDur(p.T.Sub(t)) < absDur(best.T.Sub(t)) {
					best = p
				}
			}
			if best.Price > 0 {
				return best.Price, true
			}
		}
	}
	return 0, false
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// ── Advancing ────────────────────────────────────────────────────────────

// pathPoints returns price points for a symbol in [from, to]: snapshot
// samples first; the kline fallback only when snapshots have no coverage
// of the symbol at all in the scoring window.
func (s *Service) pathPoints(symbol string, from, to time.Time) []store.PricePoint {
	rows, err := s.st.MarketData().SnapshotSeries(market.Normalize(symbol), from, to)
	if err == nil && len(rows) > 0 {
		pts := make([]store.PricePoint, 0, len(rows))
		for _, r := range rows {
			if r.LastPrice > 0 {
				pts = append(pts, store.PricePoint{T: r.CapturedAt, Price: r.LastPrice})
			}
		}
		if len(pts) > 0 {
			return pts
		}
	}
	if s.klineFallback != nil {
		if pts, err := s.klineFallback(symbol, from, to); err == nil {
			return pts
		}
	}
	return nil
}

func (s *Service) advanceTracking() error {
	rows, err := s.st.SignalScore().ListTracking(500)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, row := range rows {
		changed := false
		switch row.Kind {
		case store.SignalScoreKindPlan:
			changed = s.advancePlan(row, now)
		case store.SignalScoreKindHorizon:
			changed = s.advanceHorizon(row, now)
		}
		if changed {
			if err := s.st.SignalScore().SaveProgress(row); err != nil {
				log.Printf("⚠️ signal scorer: save row %d failed: %v", row.ID, err)
			}
		}
	}
	return nil
}

func (s *Service) advancePlan(row *store.SignalScore, now time.Time) bool {
	windowEnd := row.DecisionTime.Add(store.PlanTrackingWindow)
	to := now
	if windowEnd.Before(to) {
		to = windowEnd
	}
	from := row.LastAdvanced
	if from.Before(row.DecisionTime) {
		from = row.DecisionTime
	}
	if row.SamplesUsed > 0 {
		from = from.Add(time.Second) // boundary sample already consumed
	}
	pts := s.pathPoints(row.Symbol, from, to)
	st := store.PlanState{
		MFEPct:    row.MFEPct,
		MAEPct:    row.MAEPct,
		LastPrice: row.LastPrice,
		Samples:   row.SamplesUsed,
	}
	st = store.AdvancePlan(row.Side, row.PlanEntry, row.StopLoss, row.TakeProfit, st, pts)
	changed := st.Samples != row.SamplesUsed || st.MFEPct != row.MFEPct || st.MAEPct != row.MAEPct
	row.MFEPct, row.MAEPct = st.MFEPct, st.MAEPct
	row.SamplesUsed = st.Samples
	if st.LastPrice > 0 {
		row.LastPrice = st.LastPrice
	}
	if len(pts) > 0 {
		row.LastAdvanced = pts[len(pts)-1].T
		changed = true
	}

	dir := 1.0
	if row.Side == "short" {
		dir = -1
	}
	if st.Hit != "" {
		row.Status = store.SignalScoreDone
		row.Outcome = st.Hit
		hitAt := st.HitAt
		row.FirstHitAt = &hitAt
		row.ExitPrice = st.ExitPrice
		row.FwdReturnPct = dir * (st.ExitPrice - row.PlanEntry) / row.PlanEntry * 100
		if gross, net, ok := store.FeeNetR(row.Side, row.PlanEntry, row.StopLoss, st.ExitPrice); ok {
			row.GrossR = &gross
			row.FeeNetR = &net
		}
		return true
	}
	if !now.Before(windowEnd) {
		// Tracking window exhausted.
		if row.SamplesUsed == 0 {
			row.Status = store.SignalScoreExpired
			row.Outcome = store.SignalOutcomeNoData
			return true
		}
		exit := row.LastPrice
		if exit <= 0 {
			exit = row.PlanEntry
		}
		row.Status = store.SignalScoreDone
		row.Outcome = store.SignalOutcomeTimeout
		row.ExitPrice = exit
		row.FwdReturnPct = dir * (exit - row.PlanEntry) / row.PlanEntry * 100
		if gross, net, ok := store.FeeNetR(row.Side, row.PlanEntry, row.StopLoss, exit); ok {
			row.GrossR = &gross
			row.FeeNetR = &net
		}
		return true
	}
	return changed
}

func (s *Service) advanceHorizon(row *store.SignalScore, now time.Time) bool {
	horizonEnd := row.DecisionTime.Add(time.Duration(row.HorizonHours) * time.Hour)
	to := now
	if horizonEnd.Before(to) {
		to = horizonEnd
	}
	from := row.LastAdvanced
	if from.Before(row.DecisionTime) {
		from = row.DecisionTime
	}
	if row.SamplesUsed > 0 {
		from = from.Add(time.Second) // boundary sample already consumed
	}
	pts := s.pathPoints(row.Symbol, from, to)
	changed := false
	if len(pts) > 0 {
		_, mfe, mae, last, n := store.HorizonMetrics(row.PlanEntry, pts)
		if n > 0 {
			if mfe > row.MFEPct {
				row.MFEPct = mfe
			}
			if mae < row.MAEPct {
				row.MAEPct = mae
			}
			row.LastPrice = last
			row.SamplesUsed += n
			row.FwdReturnPct = (last - row.PlanEntry) / row.PlanEntry * 100
			row.LastAdvanced = pts[len(pts)-1].T
			changed = true
		}
	}
	if !now.Before(horizonEnd) {
		if row.SamplesUsed == 0 {
			row.Status = store.SignalScoreExpired
			row.Outcome = store.SignalOutcomeNoData
		} else {
			row.Status = store.SignalScoreDone
			row.Outcome = store.SignalOutcomeDone
		}
		return true
	}
	return changed
}

// klinePoints is the default fallback path source: 1-minute kline closes
// from the market provider, for symbols the snapshot tables do not cover.
func klinePoints(symbol string, from, to time.Time) ([]store.PricePoint, error) {
	klines, err := market.GetKlinesRange(symbol, "1m", from, to)
	if err != nil {
		return nil, err
	}
	pts := make([]store.PricePoint, 0, len(klines))
	for _, k := range klines {
		if k.Close > 0 {
			pts = append(pts, store.PricePoint{
				T:     time.UnixMilli(k.CloseTime).UTC(),
				Price: k.Close,
			})
		}
	}
	return pts, nil
}
