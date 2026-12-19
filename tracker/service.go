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

	// fallbackBudget caps kline-fallback HTTP fetches per Tick
	// (P32/#7): the fallback used to fire per row per tick — up to
	// ~500 exchange requests a minute from the trading IP.
	fallbackBudget int

	// seedAttempts counts consecutive seed failures per record ID so
	// a failing record is retried across ticks but cannot block the
	// watermark forever (P32/#39).
	seedAttempts map[int64]int

	// lastRetentionAt tracks the last UTC timestamp when daily tiered
	// retention pruning ran so Tick executes it at most once per 24h.
	lastRetentionAt time.Time
}

// maxKlineFallbackPerTick bounds exchange kline fetches in one Tick
// (seed + advance passes combined).
const maxKlineFallbackPerTick = 20

// maxSeedAttempts bounds in-run retries of one decision record before
// the watermark skips it (with a loud log).
const maxSeedAttempts = 5

// finalizeGrace is how long past a row's window end the scorer keeps
// waiting for late/backfilled snapshots before finalizing on possibly
// stale data or expiring a zero-sample row (P32/#40).
const finalizeGrace = 30 * time.Minute

// snapshotFreshnessSlack is the end-of-window freshness expected from
// the 5-minute snapshot cadence: a row whose last sample is older
// than windowEnd−slack is "stale" for finalization purposes.
const snapshotFreshnessSlack = 6 * time.Minute

// tieredRetentionInterval caps automated signal_scores (>45d) and
// trader_equity_snapshots (>90d) pruning to once per UTC day.
const tieredRetentionInterval = 24 * time.Hour

// consumeFallbackBudget reports whether one more kline-fallback fetch
// is allowed in this Tick.
func (s *Service) consumeFallbackBudget() bool {
	if s.fallbackBudget <= 0 {
		return false
	}
	s.fallbackBudget--
	return true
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
	return &Service{st: st, cfg: cfg, klineFallback: klinePoints, seedAttempts: make(map[int64]int)}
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

// Tick runs one seed + advance pass, plus daily tiered retention when due.
// Exported for tests and manual runs.
func (s *Service) Tick(ctx context.Context) {
	s.fallbackBudget = maxKlineFallbackPerTick
	if err := s.seedNewRecords(); err != nil {
		log.Printf("⚠️ signal scorer: seed pass failed: %v", err)
	}
	if err := s.advanceTracking(); err != nil {
		log.Printf("⚠️ signal scorer: advance pass failed: %v", err)
	}
	s.maybeRunTieredRetention(time.Now().UTC())
}

func (s *Service) maybeRunTieredRetention(now time.Time) {
	if !s.lastRetentionAt.IsZero() && now.Sub(s.lastRetentionAt) < tieredRetentionInterval {
		return
	}
	stats, err := s.st.RunTieredRetention(now)
	if err != nil {
		log.Printf("⚠️ signal scorer: tiered retention failed: %v", err)
		return
	}
	s.lastRetentionAt = now
	if !stats.Frozen && (stats.SignalScoresDeleted > 0 || stats.EquitySnapshotsDeleted > 0) {
		log.Printf("✓ tiered retention: pruned %d finalized/expired signal_scores (>45d) and %d equity_snapshots (>90d)",
			stats.SignalScoresDeleted, stats.EquitySnapshotsDeleted)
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
			if err := s.seedRecord(rec); err != nil {
				// P32/#39: a failed seed no longer vanishes behind an
				// unconditionally advanced watermark. The watermark
				// stays before this record so the next Tick retries
				// it (seeding is idempotent); after maxSeedAttempts
				// consecutive failures the record is skipped with a
				// loud log so one poison record cannot stall scoring
				// forever.
				if s.seedAttempts == nil {
					s.seedAttempts = make(map[int64]int)
				}
				s.seedAttempts[rec.ID]++
				if s.seedAttempts[rec.ID] < maxSeedAttempts {
					log.Printf("⚠️ signal scorer: seeding record %d failed (attempt %d/%d), will retry next tick: %v",
						rec.ID, s.seedAttempts[rec.ID], maxSeedAttempts, err)
					return nil
				}
				log.Printf("🛑 signal scorer: seeding record %d failed %d times, SKIPPING it permanently: %v",
					rec.ID, maxSeedAttempts, err)
				delete(s.seedAttempts, rec.ID)
			}
			if rec.ID > s.watermark {
				s.watermark = rec.ID
			}
		}
		if len(records) < 100 {
			return nil
		}
	}
}

// seedRecord seeds score rows for one decision record. It returns an
// error when any row failed to seed, so the caller can hold the
// watermark and retry (P32/#39).
func (s *Service) seedRecord(rec *store.DecisionRecord) error {
	// P32/#48/#93: a FAILED cycle seeds nothing. Its candidate list
	// was never acted on, and its timestamps/actions are unreliable —
	// pre-P32 it minted plan and horizon rows that the aggregates
	// counted as genuine samples.
	if !rec.Success {
		return nil
	}
	var seedErr error
	// First open action per symbol decides plan eligibility. Keys are
	// normalized (P32/#41): actions and candidates arrive in whatever
	// spelling the model or exchange used, while every price lookup
	// in this package normalizes — keying the map raw silently
	// demoted real opens (a "BTC" action against a "BTCUSDT"
	// candidate) to watch-only.
	actions := make(map[string]store.DecisionAction)
	for _, a := range rec.Decisions {
		if a.Action != "open_long" && a.Action != "open_short" {
			continue
		}
		key := market.Normalize(a.Symbol)
		if _, ok := actions[key]; !ok {
			actions[key] = a
		}
	}
	candidateSet := make(map[string]bool, len(rec.CandidateCoins))
	for _, symbol := range rec.CandidateCoins {
		candidateSet[market.Normalize(symbol)] = true
	}

	for _, symbol := range rec.CandidateCoins {
		nsym := market.Normalize(symbol)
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
		} else if meta, ok := rec.CandidateMeta[nsym]; ok {
			base.PatternTags = strings.Join(meta.Tags, ",")
			base.BoardSide = meta.Side
		}

		entry, entryOK := s.entryPrice(symbol, rec.Timestamp)

		// P32/#48: only an EXECUTED open becomes a plan. A
		// breaker-blocked or kernel-rejected action (Success=false)
		// never traded, so its SL/TP geometry must not be scored as
		// a taken plan; the symbol falls through to watch rows.
		// P32/#36: the geometry must also be sane against the
		// scorer's own entry price — a long whose SL sits ABOVE the
		// entry would otherwise record its stop-out as +1R
		// (sign-flipped), and SL == entry yields no R at all. Such
		// plans are not scored; the symbol falls through to watch
		// rows and the anomaly is logged.
		if act, ok := actions[nsym]; ok && act.Success && act.StopLoss > 0 && act.TakeProfit >= 0 {
			if entryOK && !planGeometryValid(act, entry) {
				log.Printf("⚠️ signal scorer: %s %s plan geometry invalid (SL %.6f / TP %.6f vs entry %.6f); watch rows only",
					symbol, act.Action, act.StopLoss, act.TakeProfit, entry)
			} else {
				row := base
				row.Kind = store.SignalScoreKindPlan
				row.Action = act.Action
				row.Side = "long"
				if act.Action == "open_short" {
					row.Side = "short"
				}
				row.HorizonHours = planHorizonHours(act.TakeProfit)
				row.StopLoss = act.StopLoss
				row.TakeProfit = act.TakeProfit
				if entryOK {
					row.PlanEntry = entry
				} else {
					row.Status = store.SignalScoreExpired
					row.Outcome = store.SignalOutcomeNoData
				}
				if _, err := s.st.SignalScore().Seed(&row); err != nil {
					log.Printf("⚠️ signal scorer: seed plan row failed (%s): %v", symbol, err)
					if seedErr == nil {
						seedErr = err
					}
				}
				continue
			}
		}

		// Watch-only candidate: single standardized 24h horizon row.
		for _, h := range []int{24} {
			row := base
			row.Kind = store.SignalScoreKindHorizon
			row.HorizonHours = h
			// Only an executed open is recorded as the row's action;
			// a rejected/blocked attempt is not a taken signal.
			if act, ok := actions[nsym]; ok && act.Success {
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
				if seedErr == nil {
					seedErr = err
				}
			}
		}
	}

	// P32/#41: an executed open on a symbol that never appeared in
	// CandidateCoins still traded — seed its plan row instead of
	// dropping it entirely (the candidate loop above never sees it).
	for key, act := range actions {
		if candidateSet[key] || !act.Success || act.StopLoss <= 0 || act.TakeProfit < 0 {
			continue
		}
		row := store.SignalScore{
			DecisionRecordID: rec.ID,
			TraderID:         rec.TraderID,
			CycleNumber:      rec.CycleNumber,
			Symbol:           act.Symbol,
			DecisionTime:     rec.Timestamp,
			Status:           store.SignalScoreTracking,
			LastAdvanced:     rec.Timestamp,
			Kind:             store.SignalScoreKindPlan,
			Action:           act.Action,
			Side:             "long",
			HorizonHours:     planHorizonHours(act.TakeProfit),
			StopLoss:         act.StopLoss,
			TakeProfit:       act.TakeProfit,
		}
		if act.Action == "open_short" {
			row.Side = "short"
		}
		if entry, ok := s.entryPrice(act.Symbol, rec.Timestamp); ok {
			if !planGeometryValid(act, entry) {
				log.Printf("⚠️ signal scorer: %s %s plan geometry invalid (SL %.6f / TP %.6f vs entry %.6f); plan not seeded",
					act.Symbol, act.Action, act.StopLoss, act.TakeProfit, entry)
				continue
			}
			row.PlanEntry = entry
		} else {
			row.Status = store.SignalScoreExpired
			row.Outcome = store.SignalOutcomeNoData
		}
		if _, err := s.st.SignalScore().Seed(&row); err != nil {
			log.Printf("⚠️ signal scorer: seed plan row failed (%s): %v", act.Symbol, err)
			if seedErr == nil {
				seedErr = err
			}
		}
	}
	return seedErr
}

// planHorizonHours returns 12h for time-exit plans (TakeProfit == 0, P47/Multi-Route)
// and 24h (PlanTrackingWindow) for fixed-TP plans.
func planHorizonHours(takeProfit float64) int {
	if takeProfit == 0 {
		return 12
	}
	return int(store.PlanTrackingWindow / time.Hour)
}

// planGeometryValid reports whether a plan's SL/TP straddle the
// entry on the correct sides for its direction (P32/#36): a long
// needs SL < entry (< TP when TP > 0), a short the mirror. Anything
// else makes the R denominator zero or sign-flipped. TakeProfit == 0
// is valid for time-exit plans (P47/Multi-Route).
func planGeometryValid(act store.DecisionAction, entry float64) bool {
	if act.StopLoss <= 0 || act.TakeProfit < 0 {
		return false
	}
	if act.Action == "open_short" {
		return entry < act.StopLoss && (act.TakeProfit == 0 || act.TakeProfit < entry)
	}
	return act.StopLoss < entry && (act.TakeProfit == 0 || entry < act.TakeProfit)
}

// entryPrice resolves the decision-time reference price causally:
// snapshot batch at-or-before t within 15m via SnapshotsAsOf first,
// causal kline fallback ([t-15m, t]) second (budgeted per Tick, P32/#7).
func (s *Service) entryPrice(symbol string, t time.Time) (float64, bool) {
	nsym := market.Normalize(symbol)
	if snaps, err := s.st.MarketData().SnapshotsAsOf(t, 15*time.Minute); err == nil {
		for _, snap := range snaps {
			if snap.Symbol == nsym && snap.LastPrice > 0 {
				return snap.LastPrice, true
			}
		}
	}
	if s.klineFallback != nil && s.consumeFallbackBudget() {
		pts, err := s.klineFallback(symbol, t.Add(-15*time.Minute), t)
		if err == nil && len(pts) > 0 {
			var best store.PricePoint
			found := false
			for _, p := range pts {
				if p.Price <= 0 || p.T.After(t) {
					continue
				}
				if !found || t.Sub(p.T) < t.Sub(best.T) {
					best = p
					found = true
				}
			}
			if found {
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

// pathPoints returns price points for a symbol in the incremental
// slice [from, to]. Coverage is judged over the row's FULL scoring
// window [covFrom, covTo] (P32/#7): if the symbol has ANY snapshot
// coverage in that window, the path is snapshots-only — an empty
// incremental slice just means "no new sample this tick" and must NOT
// trigger the kline fallback. The old slice-local check fell back on
// ~4 of 5 ticks (1-minute ticks vs 5-minute snapshots), firing up to
// ~500 exchange requests/minute and mixing 1m kline closes with
// snapshot prices inside one path. The kline fallback now serves only
// symbols with no snapshot coverage at all, under a per-Tick budget.
func (s *Service) pathPoints(symbol string, covFrom, covTo, from, to time.Time) []store.PricePoint {
	rows, err := s.st.MarketData().SnapshotSeries(market.Normalize(symbol), covFrom, covTo)
	if err == nil && len(rows) > 0 {
		return s.filterSnapshotPoints(rows, symbol, covFrom, covTo, from, to)
	}
	if s.klineFallback != nil && s.consumeFallbackBudget() {
		if pts, err := s.klineFallback(symbol, from, to); err == nil {
			return pts
		}
	}
	return nil
}

func (s *Service) filterSnapshotPoints(snaps []store.MarketSnapshot, symbol string, covFrom, covTo, from, to time.Time) []store.PricePoint {
	hasCov := false
	for _, r := range snaps {
		if !r.CapturedAt.Before(covFrom) && !r.CapturedAt.After(covTo) {
			hasCov = true
			break
		}
	}
	if hasCov {
		pts := make([]store.PricePoint, 0, len(snaps))
		for _, r := range snaps {
			if r.LastPrice > 0 && !r.CapturedAt.Before(from) && !r.CapturedAt.After(to) {
				pts = append(pts, store.PricePoint{T: r.CapturedAt, Price: r.LastPrice})
			}
		}
		return pts
	}
	if s.klineFallback != nil && s.consumeFallbackBudget() {
		if pts, err := s.klineFallback(symbol, from, to); err == nil {
			return pts
		}
	}
	return nil
}

func (s *Service) advanceTracking() error {
	trackingCount, err := s.st.SignalScore().CountAllTracking()
	if err != nil {
		return err
	}
	if trackingCount == 0 {
		return nil
	}
	rows, err := s.st.SignalScore().ListTracking(500)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	now := time.Now().UTC()
	uniqueSet := make(map[string]struct{}, len(rows))
	uniqueSyms := make([]string, 0, len(rows))
	minSince := rows[0].DecisionTime
	for _, row := range rows {
		if row.DecisionTime.Before(minSince) {
			minSince = row.DecisionTime
		}
		nsym := market.Normalize(row.Symbol)
		if _, ok := uniqueSet[nsym]; !ok {
			uniqueSet[nsym] = struct{}{}
			uniqueSyms = append(uniqueSyms, nsym)
		}
	}
	snapsBySym, err := s.st.MarketData().SnapshotsHistoryBatch(uniqueSyms, minSince, now)
	if err != nil {
		return err
	}

	for _, row := range rows {
		snaps := snapsBySym[market.Normalize(row.Symbol)]
		changed := false
		switch row.Kind {
		case store.SignalScoreKindPlan:
			changed = s.advancePlanWithSnaps(row, now, snaps)
		case store.SignalScoreKindHorizon:
			changed = s.advanceHorizonWithSnaps(row, now, snaps)
		}
		if changed {
			if err := s.st.SignalScore().SaveProgress(row); err != nil {
				log.Printf("⚠️ signal scorer: save row %d failed: %v", row.ID, err)
			}
		}
		// P38: whenever a horizon row finalizes, re-align the
		// finalized rows of its signal group (longer horizons inherit
		// the extremes of shorter ones — see
		// store.ReconcileHorizonExtremes).
		if row.Kind == store.SignalScoreKindHorizon && row.Status == store.SignalScoreDone {
			s.reconcileHorizonGroup(row)
		}
	}
	return nil
}

// reconcileHorizonGroup (P38) applies the cross-horizon MFE/MAE
// monotonicity invariant to the finalized horizon rows of one signal
// and backfills their Matured flags. Runs after the triggering row
// has been saved, so the sibling set read from the store includes it.
func (s *Service) reconcileHorizonGroup(row *store.SignalScore) {
	siblings, err := s.st.SignalScore().ListHorizonGroup(row.DecisionRecordID, row.Symbol)
	if err != nil {
		log.Printf("⚠️ signal scorer: horizon reconcile list failed for record %d %s: %v", row.DecisionRecordID, row.Symbol, err)
		return
	}
	changedSet := make(map[int64]bool)
	for _, r := range store.ReconcileHorizonExtremes(siblings) {
		changedSet[r.ID] = true
	}
	for _, sib := range siblings {
		needsSave := changedSet[sib.ID]
		if sib.Status == store.SignalScoreDone && !sib.Matured {
			sib.Matured = true
			needsSave = true
		}
		if !needsSave {
			continue
		}
		if err := s.st.SignalScore().SaveProgress(sib); err != nil {
			log.Printf("⚠️ signal scorer: horizon reconcile save row %d failed: %v", sib.ID, err)
		}
	}
}

func planWindowDuration(row *store.SignalScore) time.Duration {
	if row != nil && row.HorizonHours > 0 {
		return time.Duration(row.HorizonHours) * time.Hour
	}
	return store.PlanTrackingWindow
}

func horizonSide(row *store.SignalScore) string {
	if row != nil && (strings.EqualFold(row.BoardSide, "short") || strings.EqualFold(row.Side, "short") || row.Action == "open_short") {
		return "short"
	}
	return "long"
}

func (s *Service) advancePlanWithSnaps(row *store.SignalScore, now time.Time, snaps []store.MarketSnapshot) bool {
	windowEnd := row.DecisionTime.Add(planWindowDuration(row))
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
	pts := s.filterSnapshotPoints(snaps, row.Symbol, row.DecisionTime, windowEnd, from, to)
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
		row.Matured = true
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
		// Tracking window exhausted. P32/#40: finalization waits out
		// a grace period when the data is missing or stale — the old
		// code finalized a "24h return" from a LastPrice that could
		// be hours old, and expired zero-sample rows permanently even
		// when snapshots backfilled minutes later. During grace the
		// fetch above (capped at windowEnd) keeps consuming late
		// samples inside the window.
		if row.SamplesUsed == 0 {
			if now.Before(windowEnd.Add(finalizeGrace)) {
				return changed
			}
			row.Status = store.SignalScoreExpired
			row.Outcome = store.SignalOutcomeNoData
			return true
		}
		if row.LastAdvanced.Before(windowEnd.Add(-snapshotFreshnessSlack)) && now.Before(windowEnd.Add(finalizeGrace)) {
			return changed
		}
		exit := row.LastPrice
		if exit <= 0 {
			exit = row.PlanEntry
		}
		row.Status = store.SignalScoreDone
		row.Matured = true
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

func (s *Service) advanceHorizonWithSnaps(row *store.SignalScore, now time.Time, snaps []store.MarketSnapshot) bool {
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
	pts := s.filterSnapshotPoints(snaps, row.Symbol, row.DecisionTime, horizonEnd, from, to)
	changed := false
	if len(pts) > 0 {
		fwd, mfe, mae, last, n := store.HorizonMetricsForSide(horizonSide(row), row.PlanEntry, pts)
		if n > 0 {
			if mfe > row.MFEPct {
				row.MFEPct = mfe
			}
			if mae < row.MAEPct {
				row.MAEPct = mae
			}
			row.LastPrice = last
			row.SamplesUsed += n
			row.FwdReturnPct = fwd
			row.LastAdvanced = pts[len(pts)-1].T
			changed = true
		}
	}
	if !now.Before(horizonEnd) {
		// P32/#40: same grace discipline as plan rows — don't expire
		// a zero-sample row or finalize on a stale last price the
		// moment the horizon ends; late/backfilled snapshots inside
		// the window get the grace period to arrive.
		if row.SamplesUsed == 0 {
			if now.Before(horizonEnd.Add(finalizeGrace)) {
				return changed
			}
			row.Status = store.SignalScoreExpired
			row.Outcome = store.SignalOutcomeNoData
			return true
		}
		if row.LastAdvanced.Before(horizonEnd.Add(-snapshotFreshnessSlack)) && now.Before(horizonEnd.Add(finalizeGrace)) {
			return changed
		}
		row.Status = store.SignalScoreDone
		row.Matured = true
		row.Outcome = store.SignalOutcomeDone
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
