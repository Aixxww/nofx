package kernel

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"nofx/logger"
	"nofx/market"
	"nofx/provider/localdata"
	"nofx/store"
	"sort"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Multi-Route Arbitration, Same-Symbol Conflict Matrix & Engine Wiring
// (MULTI-ROUTE-DESIGN.md §3.1, §3.2, §3.3, §5.1, §7.1, §7.2, §7.3)
//
// Invariant: The router is 100% INERT unless CoinSource.MultiRouteEnabled is
// true AND at least one bucket in CoinSource.Routes has mode "live_probation"
// or "live_full".
//
// Note on Gap G-S1 (cross-side same-symbol execution lock):
// ArbitrateRoutes enforces strict per-symbol exclusivity across both sides and
// resting maker intents at candidate-selection/routing time (Cases 1–4). At
// order-placement time, AutoTrader relies on the open-path position checks in
// trader/auto_trader_orders.go and trader/p47_execution.go (where the Gap G-S1
// cross-side lock fix is tracked separately in gs1-wt).
// ============================================================================

const (
	RouteDispositionSelected                = "selected"
	RouteDispositionStandaloneShadow        = "standalone"
	RouteDispositionRouterDisabled          = "router_disabled"
	RouteDispositionInactiveBucket          = "inactive_bucket_mode"
	RouteDispositionCancelledOpposingBucket = "cancelled_opposing_bucket" // §3.1 Case 1 (live): MUTUAL_CANCEL
	RouteDispositionConflictOpposite        = "conflict_opposite"         // §3.1 Case 1 (shadow)
	RouteDispositionDedupMerged             = "dedup_merged_into_primary" // §3.1 Case 2: DEDUP_SINGLE_SLOT
	RouteDispositionDedupCoFireShadow       = "dedup_co_fire"             // §3.1 Case 2 (shadow)
	RouteDispositionBlockedOpposingPos      = "blocked_opposing_position" // §3.1 Case 3: HOLD_INCUMBENT_DROP_CHALLENGER
	RouteDispositionBlockedSamePos          = "blocked_same_position"     // §3.1 Case 4: NO_PYRAMID_DROP
	RouteDispositionBlockedPostStopCooldown = "blocked_post_stop_cooldown"
	RouteDispositionBlockedSameSideBleeding = "blocked_same_side_bleeding"
	RouteDispositionCappedMaxPositions      = "capped_max_positions"
	RouteDispositionCappedBreadthStorm      = "capped_breadth_storm"
	RouteDispositionCappedProbationSlots    = "capped_probation_bucket_slots"
	RouteDispositionCappedBucketSlots       = "capped_bucket_slots"
	RouteDispositionCappedSameSideBucket    = "capped_same_side_per_bucket"
	RouteDispositionCappedSameSideHour      = "capped_same_side_per_hour"
	RouteDispositionCappedBucketHour        = "capped_bucket_per_hour"
	RouteDispositionCappedBucketDay         = "capped_bucket_per_day"

	RouteCascadeBleedThresholdR       = -0.50 // §3.3 & §7.1 #1: block 2nd same-side open when Slot 1 <= -0.50R
	RouteProbationMaxSlots            = 1     // §3.3: LIVE_PROBATION max 1 concurrent slot
	RouteFullMaxSlots                 = 2     // §3.3: LIVE_FULL max 2 concurrent slots
	RouteRepeatedStopWindow           = 36 * time.Hour
	RouteRepeatedStopThreshold        = 2
	RouteRepeatedStopCooldownDuration = 24 * time.Hour
	AmpRouterMaxOpensPerHour          = 1 // MOMENTUM-PREREG §5: max 1 open/UTC hour for amp_momentum
	AmpRouterMaxOpensPerDayTotal      = 4 // MOMENTUM-PREREG §5: max 4 opens/UTC day across amp_momentum family
	AmpRouterMaxOpensPerDayLeg        = 3 // MOMENTUM-PREREG §5: max 3 opens/UTC day per amp_momentum leg
	PRMRouterMaxOpensPerHour          = 1 // MOMENTUM-ROUTING-PREREG §2.3: max 1 open/UTC hour for pos_retest_momentum
	PRMRouterMaxOpensPerDayTotal      = 4 // MOMENTUM-ROUTING-PREREG §2.3: max 4 opens/UTC day across pos_retest_momentum family
	PRMRouterMaxOpensPerDayLeg        = 3 // MOMENTUM-ROUTING-PREREG §2.3: max 3 opens/UTC day per pos_retest_momentum leg
	ASMRouterMaxOpensPerHour          = 1 // AMP-STRUCTURE-PREREG-V1 §5: max 1 open/UTC hour for amp_structure_momentum
	ASMRouterMaxOpensPerDayTotal      = 4 // AMP-STRUCTURE-PREREG-V1 §5: max 4 opens/UTC day across amp_structure_momentum family
	ASMRouterMaxOpensPerDayLeg        = 3 // AMP-STRUCTURE-PREREG-V1 §5: max 3 opens/UTC day per amp_structure_momentum leg
)

// RouteOpenPosition describes one currently open live position or resting
// in-flight maker intent on the account at evaluation tick H (§3.1, §3.2).
type RouteOpenPosition struct {
	Symbol         string
	Direction      string // "long" | "short"
	BucketID       string
	OpenedAt       time.Time
	UnrealizedR    float64
	HasUnrealizedR bool
	IsInFlight     bool
}

// RouteHourlyOpen records an open (or maker submission) already executed in the
// current UTC hour across any bucket, enforcing max_same_side_opens_per_hour.
type RouteHourlyOpen struct {
	Symbol    string
	Direction string
	BucketID  string
	EvalHour  time.Time
}

// RouteSignalDecision records the router's deterministic disposition for every
// raw input signal.
type RouteSignalDecision struct {
	Signal      RouteSignal
	Disposition string
	Detail      string
	TieKey      uint64
}

// RouteArbitrationInput configures one pure zero-lookahead multi-route
// arbitration pass at UTC hour EvalHour (§3.1–§3.3).
type RouteArbitrationInput struct {
	MultiRouteEnabled       bool
	TraderID                string
	EvalHour                time.Time
	MaxPositions            int
	MaxSameSidePerBucket    int     // 0 => auto (1 when >=2 live buckets, else MaxPositions)
	MaxSameSideOpensPerHour int     // >0 enforces hourly same-side cap (recommended 1 per §3.3)
	BreadthStormCapSlots    bool    // when true, caps total slots to <= 1 during breadth storms (§7.1 #2)
	ProbationRiskPct        float64 // 0 => 0.75%
	FullRiskPct             float64 // 0 => 1.50%
	BucketConfigs           map[string]store.RouteBucketConfig
	RawSignals              []RouteSignal
	OpenPositions           []RouteOpenPosition
	OpensThisHour           []RouteHourlyOpen
	OpensToday              []RouteHourlyOpen      // optional UTC-day opens for per-family/leg daily quota enforcement
	PostStopCooldowns       map[string]time.Time   // keyed by P47CooldownKey(sym, dir) -> last stop_loss exit time
	RecentSymbolStops       map[string][]time.Time // optional stop timestamps per normalized symbol (or SYM|dir) for >=2 stops in 36h -> 24h cooldown
}

// RouteArbitrationOutput is the deterministic output of ArbitrateRoutes.
type RouteArbitrationOutput struct {
	Inert     bool
	EvalHour  time.Time
	Selected  []RouteSignal
	Decisions []RouteSignalDecision
	Counts    map[string]int
}

// HasActiveLiveRouteBuckets reports whether multi-route mode is enabled AND at
// least one bucket is configured for live routing ("live_probation" or "live_full").
func HasActiveLiveRouteBuckets(cs store.CoinSourceConfig) bool {
	if !cs.MultiRouteEnabled || len(cs.Routes) == 0 {
		return false
	}
	for _, cfg := range cs.Routes {
		if cfg.IsLive() {
			return true
		}
	}
	return false
}

// CountLiveRouteBuckets counts how many buckets in routes have a live mode.
func CountLiveRouteBuckets(routes map[string]store.RouteBucketConfig) int {
	n := 0
	for _, cfg := range routes {
		if cfg.IsLive() {
			n++
		}
	}
	return n
}

// RouteTieKey computes the §3.2 Tier-3 deterministic hour-salted FNV-1a 64-bit
// hash permutation key:
//
//	fnv64a(trader_id + "|" + H.UTC().Truncate(time.Hour).Format(time.RFC3339) + "|" + bucket_id + "|" + symbol)
//
// Zero future data, zero alphabetical bias, zero market-cap bias.
func RouteTieKey(traderID string, evalHour time.Time, bucketID, symbol string) uint64 {
	h := fnv.New64a()
	hourStr := evalHour.UTC().Truncate(time.Hour).Format(time.RFC3339)
	payload := strings.TrimSpace(traderID) + "|" +
		hourStr + "|" +
		strings.ToLower(strings.TrimSpace(bucketID)) + "|" +
		market.Normalize(strings.TrimSpace(symbol))
	_, _ = h.Write([]byte(payload))
	return h.Sum64()
}

// arbitratedCandidate wraps a conflict-free surviving signal with its Tier-1
// maturity rank and Tier-3 fnv64a hash key during slot allocation.
type arbitratedCandidate struct {
	sig    RouteSignal
	tier1  int
	tieKey uint64
}

func governanceTierRank(mode string) int {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case store.RouteModeLiveFull:
		return 0 // LIVE_FULL outranks LIVE_PROBATION (§3.2 Tier 1)
	case store.RouteModeLiveProbation:
		return 1
	default:
		return 2
	}
}

// ArbitrateRoutes executes the §3.1 4-case same-symbol conflict matrix, §3.2
// 3-tier zero-lookahead priority & fnv64a slot arbitrator, and §3.3/§7.1/§7.2
// per-bucket & portfolio risk caps.
func ArbitrateRoutes(in RouteArbitrationInput) RouteArbitrationOutput {
	evalHour := in.EvalHour.UTC().Truncate(time.Hour)
	out := RouteArbitrationOutput{
		EvalHour: evalHour,
		Counts:   make(map[string]int),
	}

	recordDecision := func(sig RouteSignal, disp, detail string, tie uint64) {
		out.Decisions = append(out.Decisions, RouteSignalDecision{
			Signal:      sig,
			Disposition: disp,
			Detail:      detail,
			TieKey:      tie,
		})
		out.Counts[disp]++
	}

	liveBucketCount := CountLiveRouteBuckets(in.BucketConfigs)
	if !in.MultiRouteEnabled || liveBucketCount == 0 {
		out.Inert = true
		disp := RouteDispositionRouterDisabled
		if in.MultiRouteEnabled && liveBucketCount == 0 {
			disp = RouteDispositionInactiveBucket
		}
		for _, sig := range in.RawSignals {
			recordDecision(sig, disp, "router inert (multi_route_enabled=false or no live buckets)", 0)
		}
		return out
	}

	maxPositions := in.MaxPositions
	if maxPositions <= 0 {
		maxPositions = 2
	}
	probRisk := in.ProbationRiskPct
	if probRisk <= 0 {
		probRisk = store.DefaultRouteProbationRiskPct
	}
	fullRisk := in.FullRiskPct
	if fullRisk <= 0 {
		fullRisk = store.DefaultRouteFullRiskPct
	}
	maxSameSidePerBucket := in.MaxSameSidePerBucket
	if maxSameSidePerBucket <= 0 {
		if liveBucketCount >= 2 {
			maxSameSidePerBucket = 1 // §3.3: max 1 per direction per bucket when K >= 2
		} else {
			maxSameSidePerBucket = maxPositions
		}
	}
	maxSameSideOpensPerHour := in.MaxSameSideOpensPerHour
	if maxSameSideOpensPerHour == 0 && in.MultiRouteEnabled {
		maxSameSideOpensPerHour = 1 // §3.3: default 1 same-side open/hour under MultiRouteEnabled (< 0 disables)
	}

	rc := store.RiskControlConfig{
		MaxPositions:          maxPositions,
		MaxRiskPerTradePct:    fullRisk,
		RouteProbationRiskPct: probRisk,
	}

	// Index incumbent open positions & in-flight maker intents by normalized symbol.
	incumbentBySym := make(map[string]RouteOpenPosition, len(in.OpenPositions))
	openLongs, openShorts := 0, 0
	openSlotsByBucket := make(map[string]int)
	openSameSideByBucket := make(map[string]map[string]int)
	bleedingByDir := map[string]bool{"long": false, "short": false}
	opensThisHourByDir := map[string]int{"long": 0, "short": 0}
	opensThisHourByBucket := make(map[string]int)
	opensTodayByBucket := make(map[string]int)
	opensTodayByBucketDir := make(map[string]map[string]int)
	seenDayOpens := make(map[string]bool)
	evalDay := evalHour.Truncate(24 * time.Hour)
	hasBreadthStorm := false

	recordDayOpen := func(sym, dir, bucketID string, ts time.Time) {
		if bucketID == "" || ts.IsZero() {
			return
		}
		h := ts.UTC().Truncate(time.Hour)
		if !h.Truncate(24 * time.Hour).Equal(evalDay) {
			return
		}
		key := bucketID + "|" + sym + "|" + dir + "|" + h.Format(time.RFC3339)
		if seenDayOpens[key] {
			return
		}
		seenDayOpens[key] = true
		opensTodayByBucket[bucketID]++
		if opensTodayByBucketDir[bucketID] == nil {
			opensTodayByBucketDir[bucketID] = make(map[string]int)
		}
		opensTodayByBucketDir[bucketID][dir]++
	}

	addBookSlot := func(sym, dir, bucketID string, openedAt time.Time, hasR bool, unrealR float64) {
		dir = strings.ToLower(strings.TrimSpace(dir))
		bucketID = strings.ToLower(strings.TrimSpace(bucketID))
		if dir == "short" {
			openShorts++
		} else if dir == "long" {
			openLongs++
		}
		if bucketID != "" {
			openSlotsByBucket[bucketID]++
			if openSameSideByBucket[bucketID] == nil {
				openSameSideByBucket[bucketID] = make(map[string]int)
			}
			openSameSideByBucket[bucketID][dir]++
		}
		if !openedAt.IsZero() && openedAt.UTC().Truncate(time.Hour).Equal(evalHour) {
			opensThisHourByDir[dir]++
			if bucketID != "" {
				opensThisHourByBucket[bucketID]++
			}
		}
		recordDayOpen(sym, dir, bucketID, openedAt)
		if hasR && unrealR <= RouteCascadeBleedThresholdR {
			bleedingByDir[dir] = true
		}
	}

	for _, pos := range in.OpenPositions {
		sym := market.Normalize(strings.TrimSpace(pos.Symbol))
		if sym == "" {
			continue
		}
		pos.Symbol = sym
		pos.Direction = strings.ToLower(strings.TrimSpace(pos.Direction))
		incumbentBySym[sym] = pos
		addBookSlot(sym, pos.Direction, pos.BucketID, pos.OpenedAt, pos.HasUnrealizedR, pos.UnrealizedR)
	}
	for _, ho := range in.OpensThisHour {
		hoHour := evalHour
		if !ho.EvalHour.IsZero() {
			hoHour = ho.EvalHour.UTC().Truncate(time.Hour)
		}
		dir := strings.ToLower(strings.TrimSpace(ho.Direction))
		bID := strings.ToLower(strings.TrimSpace(ho.BucketID))
		sym := market.Normalize(strings.TrimSpace(ho.Symbol))
		recordDayOpen(sym, dir, bID, hoHour)
		if hoHour.Equal(evalHour) {
			// Avoid double-counting if already present in OpenPositions opened this hour.
			if inc, exists := incumbentBySym[sym]; exists && !inc.OpenedAt.IsZero() && inc.OpenedAt.UTC().Truncate(time.Hour).Equal(evalHour) {
				continue
			}
			opensThisHourByDir[dir]++
			if bID != "" {
				opensThisHourByBucket[bID]++
			}
		}
	}
	for _, do := range in.OpensToday {
		if do.EvalHour.IsZero() {
			continue
		}
		dir := strings.ToLower(strings.TrimSpace(do.Direction))
		bID := strings.ToLower(strings.TrimSpace(do.BucketID))
		sym := market.Normalize(strings.TrimSpace(do.Symbol))
		recordDayOpen(sym, dir, bID, do.EvalHour)
	}

	// Step A: Filter to live-enabled buckets & attach configured execution profiles.
	bySymbol := make(map[string][]RouteSignal)
	var symbolOrder []string
	for _, raw := range in.RawSignals {
		sig := *raw.Clone()
		sig.Symbol = market.Normalize(strings.TrimSpace(sig.Symbol))
		sig.Direction = strings.ToLower(strings.TrimSpace(sig.Direction))
		sig.BucketID = strings.ToLower(strings.TrimSpace(sig.BucketID))
		sig.EvalHour = evalHour
		if sig.Symbol == "" || (sig.Direction != "long" && sig.Direction != "short") {
			continue
		}
		bcfg, hasCfg := in.BucketConfigs[sig.BucketID]
		if !hasCfg || !bcfg.IsLive() {
			recordDecision(sig, RouteDispositionInactiveBucket,
				fmt.Sprintf("bucket %s mode=%q not live", sig.BucketID, bcfg.EffectiveMode()), 0)
			continue
		}
		ApplyBucketConfigToSignal(&sig, bcfg, rc)
		if sig.IsBreadthStorm {
			hasBreadthStorm = true
		}
		if _, seen := bySymbol[sig.Symbol]; !seen {
			symbolOrder = append(symbolOrder, sig.Symbol)
		}
		bySymbol[sig.Symbol] = append(bySymbol[sig.Symbol], sig)
	}
	sort.Strings(symbolOrder)

	// Step B: Four-Case Same-Symbol Conflict Matrix (§3.1) + 6h Post-Stop Cooldown (§7.2 #2).
	survivors := make([]arbitratedCandidate, 0, len(symbolOrder))

	for _, sym := range symbolOrder {
		sigs := bySymbol[sym]

		// Case 3 & Case 4: Check incumbent open position or in-flight maker intent on SYM (any side).
		if inc, hasInc := incumbentBySym[sym]; hasInc {
			for _, s := range sigs {
				tie := RouteTieKey(in.TraderID, evalHour, s.BucketID, s.Symbol)
				if inc.Direction != s.Direction {
					recordDecision(s, RouteDispositionBlockedOpposingPos,
						fmt.Sprintf("incumbent %s %s active (in_flight=%v): HOLD_INCUMBENT_DROP_CHALLENGER", sym, inc.Direction, inc.IsInFlight), tie)
				} else {
					recordDecision(s, RouteDispositionBlockedSamePos,
						fmt.Sprintf("incumbent %s %s active (in_flight=%v): NO_PYRAMID_DROP", sym, inc.Direction, inc.IsInFlight), tie)
				}
			}
			continue
		}

		// Filter out signals under 6h cross-bucket post-stop-loss cooldown (§7.2 #2),
		// escalating to 24h when the symbol suffers >= 2 stops within 36h (MOMENTUM-PREREG §5).
		var latestStopIn36h time.Time
		stopsIn36h := 0
		if len(in.RecentSymbolStops) > 0 {
			seenStops := make(map[int64]bool)
			for _, key := range []string{sym, P47CooldownKey(sym, "long"), P47CooldownKey(sym, "short")} {
				for _, stAt := range in.RecentSymbolStops[key] {
					if stAt.IsZero() {
						continue
					}
					u := stAt.UTC()
					if !evalHour.Before(u) && evalHour.Sub(u) <= RouteRepeatedStopWindow && !seenStops[u.UnixNano()] {
						seenStops[u.UnixNano()] = true
						stopsIn36h++
						if u.After(latestStopIn36h) {
							latestStopIn36h = u
						}
					}
				}
			}
		}

		postStopChecked := make([]RouteSignal, 0, len(sigs))
		for _, s := range sigs {
			if stopsIn36h >= RouteRepeatedStopThreshold && !evalHour.Before(latestStopIn36h) &&
				evalHour.Sub(latestStopIn36h) < RouteRepeatedStopCooldownDuration {
				tie := RouteTieKey(in.TraderID, evalHour, s.BucketID, s.Symbol)
				rem := RouteRepeatedStopCooldownDuration - evalHour.Sub(latestStopIn36h)
				recordDecision(s, RouteDispositionBlockedPostStopCooldown,
					fmt.Sprintf("24h escalated post-stop cooldown active (%d stops within 36h, %s remaining)", stopsIn36h, rem.Round(time.Minute)), tie)
				continue
			}
			cdKey := P47CooldownKey(s.Symbol, s.Direction)
			if stopAt, hasStop := in.PostStopCooldowns[cdKey]; hasStop && !evalHour.Before(stopAt) && evalHour.Sub(stopAt) < RoutePostStopCooldownDuration {
				tie := RouteTieKey(in.TraderID, evalHour, s.BucketID, s.Symbol)
				rem := RoutePostStopCooldownDuration - evalHour.Sub(stopAt)
				recordDecision(s, RouteDispositionBlockedPostStopCooldown,
					fmt.Sprintf("6h post-stop cooldown active (%s remaining)", rem.Round(time.Minute)), tie)
				continue
			}
			postStopChecked = append(postStopChecked, s)
		}
		if len(postStopChecked) == 0 {
			continue
		}

		hasLong, hasShort := false, false
		for _, s := range postStopChecked {
			if s.Direction == "long" {
				hasLong = true
			} else if s.Direction == "short" {
				hasShort = true
			}
		}

		// Case 1: Simultaneous Opposite-Side Clash -> MUTUAL_CANCEL (emit neither!).
		if hasLong && hasShort {
			for _, s := range postStopChecked {
				tie := RouteTieKey(in.TraderID, evalHour, s.BucketID, s.Symbol)
				recordDecision(s, RouteDispositionCancelledOpposingBucket,
					fmt.Sprintf("simultaneous opposite-side signals on %s at %s: MUTUAL_CANCEL", sym, evalHour.Format(time.RFC3339)), tie)
			}
			continue
		}

		// Case 2: Single signal or Simultaneous Same-Side Co-Fire -> DEDUP_SINGLE_SLOT (1.0x risk, never 2.0x!).
		sort.SliceStable(postStopChecked, func(i, j int) bool {
			ti := governanceTierRank(postStopChecked[i].GovernanceMode)
			tj := governanceTierRank(postStopChecked[j].GovernanceMode)
			if ti != tj {
				return ti < tj
			}
			ki := RouteTieKey(in.TraderID, evalHour, postStopChecked[i].BucketID, postStopChecked[i].Symbol)
			kj := RouteTieKey(in.TraderID, evalHour, postStopChecked[j].BucketID, postStopChecked[j].Symbol)
			if ki != kj {
				return ki < kj
			}
			return postStopChecked[i].BucketID < postStopChecked[j].BucketID
		})

		primary := *postStopChecked[0].Clone()
		if len(postStopChecked) > 1 {
			coSet := make(map[string]bool, len(postStopChecked))
			for _, s := range postStopChecked {
				coSet[s.BucketID] = true
			}
			coBuckets := make([]string, 0, len(coSet))
			for b := range coSet {
				coBuckets = append(coBuckets, b)
			}
			sort.Strings(coBuckets)
			primary.CoBuckets = coBuckets

			for k := 1; k < len(postStopChecked); k++ {
				sec := postStopChecked[k]
				tie := RouteTieKey(in.TraderID, evalHour, sec.BucketID, sec.Symbol)
				recordDecision(sec, RouteDispositionDedupMerged,
					fmt.Sprintf("same-side co-fire merged into primary bucket %s (1.0x single-slot risk)", primary.BucketID), tie)
			}
		}

		survivors = append(survivors, arbitratedCandidate{
			sig:    primary,
			tier1:  governanceTierRank(primary.GovernanceMode),
			tieKey: RouteTieKey(in.TraderID, evalHour, primary.BucketID, primary.Symbol),
		})
	}

	// Step C & D: Iterative 3-Tier Zero-Lookahead Slot Allocation (§3.2, §3.3, §7.1).
	// Re-evaluates dynamic Tier-2A (delta-balanced) and Tier-2B (bucket-diversified)
	// complementarity after each allocated slot so Slot 2 naturally diversifies Slot 1.
	effectiveMaxPos := maxPositions
	if in.BreadthStormCapSlots && hasBreadthStorm && effectiveMaxPos > 1 {
		effectiveMaxPos = 1
	}

	allocated := make([]bool, len(survivors))
	for {
		totalOccupied := openLongs + openShorts
		// Find highest-priority eligible candidate among unallocated survivors.
		bestIdx := -1
		for idx := range survivors {
			if allocated[idx] {
				continue
			}
			c := &survivors[idx]

			// Check slot & risk caps first: if permanently blocked for this tick,
			// mark allocated=true and emit exact cap disposition immediately.
			if totalOccupied >= effectiveMaxPos {
				disp := RouteDispositionCappedMaxPositions
				detail := fmt.Sprintf("occupied_slots=%d >= max_positions=%d", totalOccupied, maxPositions)
				if in.BreadthStormCapSlots && hasBreadthStorm && maxPositions > 1 && totalOccupied >= 1 {
					disp = RouteDispositionCappedBreadthStorm
					detail = "breadth storm active (>=10% universe same-side): total exposure capped to 1 slot"
				}
				recordDecision(c.sig, disp, detail, c.tieKey)
				allocated[idx] = true
				continue
			}

			bucketCap := RouteFullMaxSlots
			capDisp := RouteDispositionCappedBucketSlots
			if c.sig.GovernanceMode == store.RouteModeLiveProbation {
				bucketCap = RouteProbationMaxSlots
				capDisp = RouteDispositionCappedProbationSlots
			}
			if openSlotsByBucket[c.sig.BucketID] >= bucketCap {
				recordDecision(c.sig, capDisp,
					fmt.Sprintf("bucket %s (%s) already holds %d/%d slots", c.sig.BucketID, c.sig.GovernanceMode, openSlotsByBucket[c.sig.BucketID], bucketCap), c.tieKey)
				allocated[idx] = true
				continue
			}

			if openSameSideByBucket[c.sig.BucketID][c.sig.Direction] >= maxSameSidePerBucket {
				recordDecision(c.sig, RouteDispositionCappedSameSideBucket,
					fmt.Sprintf("bucket %s already holds %d %s slot(s) (cap %d)", c.sig.BucketID, openSameSideByBucket[c.sig.BucketID][c.sig.Direction], c.sig.Direction, maxSameSidePerBucket), c.tieKey)
				allocated[idx] = true
				continue
			}

			if maxSameSideOpensPerHour > 0 && opensThisHourByDir[c.sig.Direction] >= maxSameSideOpensPerHour {
				recordDecision(c.sig, RouteDispositionCappedSameSideHour,
					fmt.Sprintf("already opened %d %s position(s) in hour %s (cap %d)", opensThisHourByDir[c.sig.Direction], c.sig.Direction, evalHour.Format(time.RFC3339), maxSameSideOpensPerHour), c.tieKey)
				allocated[idx] = true
				continue
			}

			if c.sig.BucketID == store.BucketIDAmpMomentum ||
				c.sig.BucketID == store.BucketIDPosRetestMomentum ||
				c.sig.BucketID == store.BucketIDAmpStructureMomentum {
				maxPerHour := AmpRouterMaxOpensPerHour
				maxPerDayTotal := AmpRouterMaxOpensPerDayTotal
				maxPerDayLeg := AmpRouterMaxOpensPerDayLeg
				if c.sig.BucketID == store.BucketIDPosRetestMomentum {
					maxPerHour = PRMRouterMaxOpensPerHour
					maxPerDayTotal = PRMRouterMaxOpensPerDayTotal
					maxPerDayLeg = PRMRouterMaxOpensPerDayLeg
				} else if c.sig.BucketID == store.BucketIDAmpStructureMomentum {
					maxPerHour = ASMRouterMaxOpensPerHour
					maxPerDayTotal = ASMRouterMaxOpensPerDayTotal
					maxPerDayLeg = ASMRouterMaxOpensPerDayLeg
				}
				if opensThisHourByBucket[c.sig.BucketID] >= maxPerHour {
					recordDecision(c.sig, RouteDispositionCappedBucketHour,
						fmt.Sprintf("bucket %s already opened %d position(s) in hour %s (cap %d)",
							c.sig.BucketID, opensThisHourByBucket[c.sig.BucketID], evalHour.Format(time.RFC3339), maxPerHour), c.tieKey)
					allocated[idx] = true
					continue
				}
				if opensTodayByBucket[c.sig.BucketID] >= maxPerDayTotal {
					recordDecision(c.sig, RouteDispositionCappedBucketDay,
						fmt.Sprintf("bucket %s already opened %d/%d positions on UTC day %s",
							c.sig.BucketID, opensTodayByBucket[c.sig.BucketID], maxPerDayTotal, evalDay.Format("2006-01-02")), c.tieKey)
					allocated[idx] = true
					continue
				}
				if opensTodayByBucketDir[c.sig.BucketID][c.sig.Direction] >= maxPerDayLeg {
					recordDecision(c.sig, RouteDispositionCappedBucketDay,
						fmt.Sprintf("bucket %s %s leg already opened %d/%d positions on UTC day %s",
							c.sig.BucketID, c.sig.Direction, opensTodayByBucketDir[c.sig.BucketID][c.sig.Direction], maxPerDayLeg, evalDay.Format("2006-01-02")), c.tieKey)
					allocated[idx] = true
					continue
				}
			}

			sameSideOpenCount := openLongs
			if c.sig.Direction == "short" {
				sameSideOpenCount = openShorts
			}
			if sameSideOpenCount > 0 && bleedingByDir[c.sig.Direction] {
				recordDecision(c.sig, RouteDispositionBlockedSameSideBleeding,
					fmt.Sprintf("existing %s slot bleeding <= %.2fR: blocking 2nd same-side open", c.sig.Direction, RouteCascadeBleedThresholdR), c.tieKey)
				allocated[idx] = true
				continue
			}

			if bestIdx == -1 || compareArbitratedCandidates(c, &survivors[bestIdx], openLongs, openShorts, openSlotsByBucket) < 0 {
				bestIdx = idx
			}
		}

		if bestIdx == -1 {
			break
		}

		chosen := survivors[bestIdx]
		allocated[bestIdx] = true
		out.Selected = append(out.Selected, chosen.sig)
		recordDecision(chosen.sig, RouteDispositionSelected,
			fmt.Sprintf("selected slot #%d (mode=%s risk=%.2f%% tie_key=%016x)", len(out.Selected), chosen.sig.GovernanceMode, chosen.sig.RiskPctOverride, chosen.tieKey),
			chosen.tieKey)
		addBookSlot(chosen.sig.Symbol, chosen.sig.Direction, chosen.sig.BucketID, evalHour, false, 0)
	}

	return out
}

// compareArbitratedCandidates orders two eligible candidates strictly according
// to §3.2's 3-Tier Zero-Lookahead Priority Arbitrator:
//   - Tier 1: LIVE_FULL (0) before LIVE_PROBATION (1)
//   - Tier 2A: delta-balanced direction opposite to current book net exposure
//   - Tier 2B: bucket currently holding fewer open slots (0 before >= 1)
//   - Tier 3: fnv64a(trader_id|H|bucket_id|symbol) ascending
func compareArbitratedCandidates(a, b *arbitratedCandidate, openLongs, openShorts int, openSlotsByBucket map[string]int) int {
	// Tier 1: Governance maturity
	if a.tier1 != b.tier1 {
		if a.tier1 < b.tier1 {
			return -1
		}
		return 1
	}

	// Tier 2A: Delta-balanced open-book complementarity
	netBook := openLongs - openShorts
	aComp := (netBook > 0 && a.sig.Direction == "short") || (netBook < 0 && a.sig.Direction == "long")
	bComp := (netBook > 0 && b.sig.Direction == "short") || (netBook < 0 && b.sig.Direction == "long")
	if aComp != bComp {
		if aComp {
			return -1
		}
		return 1
	}

	// Tier 2B: Bucket diversification (0 open slots before >= 1)
	aHasZero := openSlotsByBucket[a.sig.BucketID] == 0
	bHasZero := openSlotsByBucket[b.sig.BucketID] == 0
	if aHasZero != bHasZero {
		if aHasZero {
			return -1
		}
		return 1
	}
	if openSlotsByBucket[a.sig.BucketID] != openSlotsByBucket[b.sig.BucketID] {
		if openSlotsByBucket[a.sig.BucketID] < openSlotsByBucket[b.sig.BucketID] {
			return -1
		}
		return 1
	}

	// Tier 2C (amp_momentum / amp_structure_momentum / pos_retest_momentum internal selection):
	// rank competing same-bucket candidates by ExpScore / RetestScore descending (tie-broken by Symbol ASC).
	if (a.sig.BucketID == store.BucketIDAmpMomentum && b.sig.BucketID == store.BucketIDAmpMomentum) ||
		(a.sig.BucketID == store.BucketIDAmpStructureMomentum && b.sig.BucketID == store.BucketIDAmpStructureMomentum) {
		ea, okA := extractSignalFeatureValue(a.sig, "exp_score")
		eb, okB := extractSignalFeatureValue(b.sig, "exp_score")
		if okA && okB {
			if ea != eb {
				if ea > eb {
					return -1
				}
				return 1
			}
			if a.sig.Symbol != b.sig.Symbol {
				if a.sig.Symbol < b.sig.Symbol {
					return -1
				}
				return 1
			}
		}
	}
	if a.sig.BucketID == store.BucketIDPosRetestMomentum && b.sig.BucketID == store.BucketIDPosRetestMomentum {
		ra, okA := extractSignalFeatureValue(a.sig, "retest_score")
		rb, okB := extractSignalFeatureValue(b.sig, "retest_score")
		if okA && okB {
			if ra != rb {
				if ra > rb {
					return -1
				}
				return 1
			}
			if a.sig.Symbol != b.sig.Symbol {
				if a.sig.Symbol < b.sig.Symbol {
					return -1
				}
				return 1
			}
		}
	}

	// Tier 3: Deterministic hour-salted fnv64a tie-break
	if a.tieKey != b.tieKey {
		if a.tieKey < b.tieKey {
			return -1
		}
		return 1
	}
	if a.sig.BucketID != b.sig.BucketID {
		if a.sig.BucketID < b.sig.BucketID {
			return -1
		}
		return 1
	}
	if a.sig.Symbol < b.sig.Symbol {
		return -1
	}
	if a.sig.Symbol > b.sig.Symbol {
		return 1
	}
	return 0
}

func extractSignalFeatureValue(sig RouteSignal, key string) (float64, bool) {
	for i := range sig.Features {
		if sig.Features[i].Key == key {
			v := sig.Features[i].Value
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				return v, true
			}
		}
	}
	return 0, false
}

// ComputeShadowDispositions labels a batch of shadow signals at one UTC hour
// with their §3.1 cross-bucket conflict dispositions ("conflict_opposite",
// "dedup_co_fire", "blocked_opposing_position", "blocked_same_position", or
// "standalone") WITHOUT dropping any signal, because shadow mode grades every
// bucket's marginal distribution uninterrupted (§3.1).
func ComputeShadowDispositions(signals []RouteSignal, openPositions []RouteOpenPosition) map[string]string {
	// Keyed by bucket_id + "|" + symbol + "|" + direction
	out := make(map[string]string, len(signals))
	incBySym := make(map[string]string, len(openPositions))
	for _, p := range openPositions {
		sym := market.Normalize(strings.TrimSpace(p.Symbol))
		if sym != "" {
			incBySym[sym] = strings.ToLower(strings.TrimSpace(p.Direction))
		}
	}

	type sideCounts struct {
		longs  int
		shorts int
	}
	bySym := make(map[string]sideCounts)
	for _, s := range signals {
		sym := market.Normalize(strings.TrimSpace(s.Symbol))
		sc := bySym[sym]
		if strings.EqualFold(s.Direction, "short") {
			sc.shorts++
		} else {
			sc.longs++
		}
		bySym[sym] = sc
	}

	for _, s := range signals {
		sym := market.Normalize(strings.TrimSpace(s.Symbol))
		dir := strings.ToLower(strings.TrimSpace(s.Direction))
		key := strings.ToLower(strings.TrimSpace(s.BucketID)) + "|" + sym + "|" + dir

		if incDir, hasInc := incBySym[sym]; hasInc {
			if incDir != dir {
				out[key] = RouteDispositionBlockedOpposingPos
			} else {
				out[key] = RouteDispositionBlockedSamePos
			}
			continue
		}
		sc := bySym[sym]
		if sc.longs > 0 && sc.shorts > 0 {
			out[key] = RouteDispositionConflictOpposite
		} else if (dir == "long" && sc.longs > 1) || (dir == "short" && sc.shorts > 1) {
			out[key] = RouteDispositionDedupCoFireShadow
		} else {
			out[key] = RouteDispositionStandaloneShadow
		}
	}
	return out
}

// ============================================================================
// Multi-Route Runtime State & StrategyEngine Integration (Default-Off)
// ============================================================================

// MultiRouteRuntimeState persists per-bucket 12h cooldowns, hourly evaluation
// watermarks, hourly open counters, and transient live-book snapshots for a
// trader when CoinSource.MultiRouteEnabled is true.
type MultiRouteRuntimeState struct {
	mu                     sync.Mutex
	nowFunc                func() time.Time
	enforceHourlyCadence   bool
	onHourWindow           time.Duration
	lastEvaluatedHour      time.Time
	bucketCooldowns        map[string]map[string]time.Time // bucketID -> "SYM|dir" -> triggerTime
	opensThisHour          []RouteHourlyOpen
	openPositions          []RouteOpenPosition
	postStopCooldowns      map[string]time.Time // "SYM|dir" -> last stop_loss exit time
	traderID               string
	kv                     P47CooldownKV
	kvKey                  string
	cycleSyncCheck         func(evalTime, evalHour, latestSnapAt time.Time) (ready bool, reason string)
	pass1DataReadyByBucket map[string]int
}

// NewMultiRouteRuntimeState creates runtime state for multi-route evaluation.
func NewMultiRouteRuntimeState() *MultiRouteRuntimeState {
	return &MultiRouteRuntimeState{
		nowFunc:                func() time.Time { return time.Now().UTC() },
		enforceHourlyCadence:   true,
		onHourWindow:           RouteOnHourWindow,
		bucketCooldowns:        make(map[string]map[string]time.Time),
		postStopCooldowns:      make(map[string]time.Time),
		pass1DataReadyByBucket: make(map[string]int),
	}
}

func (e *StrategyEngine) ensureRouteState() *MultiRouteRuntimeState {
	if e.routeState == nil {
		e.routeState = NewMultiRouteRuntimeState()
	}
	return e.routeState
}

// CarryOverRouteState preserves active multi-route cooldowns and hourly cadence
// state across live StrategyEngine config reloads.
func (e *StrategyEngine) CarryOverRouteState(prev *StrategyEngine) {
	if e == nil || prev == nil || prev.routeState == nil {
		return
	}
	e.routeState = prev.routeState
}

// ConfigureMultiRouteRuntime wires clock injection, hourly cadence enforcement,
// traderID (for fnv64a tie-breaking), and optional KV cooldown persistence.
func (e *StrategyEngine) ConfigureMultiRouteRuntime(nowFunc func() time.Time, enforceHourly bool, kv P47CooldownKV, traderID string) {
	if e == nil {
		return
	}
	st := e.ensureRouteState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if nowFunc != nil {
		st.nowFunc = nowFunc
	}
	st.enforceHourlyCadence = enforceHourly
	if st.cycleSyncCheck == nil && enforceHourly {
		st.cycleSyncCheck = func(evalTime, evalHour, latestSnapAt time.Time) (bool, string) {
			return CheckPostRestartCycleSyncBarrier(evalTime, evalHour, latestSnapAt, localdata.IsGlobalTelemetryArmed())
		}
	}
	if strings.TrimSpace(traderID) != "" {
		st.traderID = strings.TrimSpace(traderID)
	}
	if kv != nil && st.traderID != "" {
		st.kv = kv
		st.kvKey = "multi_route_state:" + st.traderID
		st.loadFromKVLocked()
	}
}

// SetMultiRouteLiveBookContext updates the account's observed live open
// positions, in-flight maker intents, and 6h post-stop cooldowns prior to a
// GetCandidateCoins / GetFullDecisionWithStrategy cycle.
func (e *StrategyEngine) SetMultiRouteLiveBookContext(openPositions []RouteOpenPosition, postStopCooldowns map[string]time.Time) {
	if e == nil {
		return
	}
	st := e.ensureRouteState()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.openPositions = append([]RouteOpenPosition(nil), openPositions...)
	st.postStopCooldowns = make(map[string]time.Time, len(postStopCooldowns))
	for k, v := range postStopCooldowns {
		st.postStopCooldowns[k] = v
	}
}

// RecordMultiRouteOpen commits a 12h per-(bucket, symbol, direction) cooldown
// and records the hourly open for max_same_side_opens_per_hour enforcement.
// Deduplicates opensThisHour by (symbol, direction, evalHour) so co-fired
// merged buckets and resting-maker acceptance followed by fill confirmation
// never double-count hourly open quota.
func (e *StrategyEngine) RecordMultiRouteOpen(bucketID, symbol, direction string, triggerTime time.Time) {
	if e == nil {
		return
	}
	st := e.ensureRouteState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if triggerTime.IsZero() {
		triggerTime = st.nowFunc().UTC()
	} else {
		triggerTime = triggerTime.UTC()
	}
	bucketID = strings.ToLower(strings.TrimSpace(bucketID))
	if st.bucketCooldowns[bucketID] == nil {
		st.bucketCooldowns[bucketID] = make(map[string]time.Time)
	}
	st.bucketCooldowns[bucketID][P47CooldownKey(symbol, direction)] = triggerTime
	evalHour := triggerTime.Truncate(time.Hour)
	st.pruneHourlyOpensLocked(evalHour)
	normSym := market.Normalize(symbol)
	normDir := strings.ToLower(strings.TrimSpace(direction))
	alreadyRecorded := false
	for _, ho := range st.opensThisHour {
		if ho.Symbol == normSym && ho.Direction == normDir && ho.EvalHour.UTC().Truncate(time.Hour).Equal(evalHour) {
			alreadyRecorded = true
			break
		}
	}
	if !alreadyRecorded {
		st.opensThisHour = append(st.opensThisHour, RouteHourlyOpen{
			Symbol:    normSym,
			Direction: normDir,
			BucketID:  bucketID,
			EvalHour:  evalHour,
		})
	}
	st.saveToKVLocked(triggerTime)
}

// MultiRouteCooldownSnapshot returns a deep copy of currently active per-bucket
// 12h cooldown timestamps (bucketID -> "SYMBOL|dir" -> triggerTime).
func (e *StrategyEngine) MultiRouteCooldownSnapshot() map[string]map[string]time.Time {
	if e == nil || e.routeState == nil {
		return nil
	}
	e.routeState.mu.Lock()
	defer e.routeState.mu.Unlock()
	out := make(map[string]map[string]time.Time, len(e.routeState.bucketCooldowns))
	for bID, m := range e.routeState.bucketCooldowns {
		sub := make(map[string]time.Time, len(m))
		for k, v := range m {
			sub[k] = v
		}
		out[bID] = sub
	}
	return out
}

// MultiRouteHourlyOpensSnapshot returns a copy of currently recorded hourly
// opens in MultiRouteRuntimeState.
func (e *StrategyEngine) MultiRouteHourlyOpensSnapshot() []RouteHourlyOpen {
	if e == nil || e.routeState == nil {
		return nil
	}
	e.routeState.mu.Lock()
	defer e.routeState.mu.Unlock()
	return append([]RouteHourlyOpen(nil), e.routeState.opensThisHour...)
}

func (s *MultiRouteRuntimeState) pruneHourlyOpensLocked(evalHour time.Time) {
	kept := st.FilterHourlyOpens(s.opensThisHour, evalHour)
	s.opensThisHour = kept
}

var st = struct {
	FilterHourlyOpens func([]RouteHourlyOpen, time.Time) []RouteHourlyOpen
}{
	FilterHourlyOpens: func(list []RouteHourlyOpen, evalHour time.Time) []RouteHourlyOpen {
		if len(list) == 0 {
			return nil
		}
		h := evalHour.UTC().Truncate(time.Hour)
		kept := make([]RouteHourlyOpen, 0, len(list))
		for _, item := range list {
			if item.EvalHour.UTC().Truncate(time.Hour).Equal(h) {
				kept = append(kept, item)
			}
		}
		return kept
	},
}

func (s *MultiRouteRuntimeState) loadFromKVLocked() {
	if s.kv == nil || s.kvKey == "" {
		return
	}
	raw, err := s.kv.GetSystemConfig(s.kvKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return
	}
	var persisted struct {
		LastEvaluatedHour int64                       `json:"last_evaluated_hour"`
		BucketCooldowns   map[string]map[string]int64 `json:"bucket_cooldowns"`
		OpensThisHour     []RouteHourlyOpen           `json:"opens_this_hour"`
	}
	if err := json.Unmarshal([]byte(raw), &persisted); err != nil {
		return
	}
	if persisted.LastEvaluatedHour > 0 {
		t := time.Unix(persisted.LastEvaluatedHour, 0).UTC()
		if t.After(s.lastEvaluatedHour) {
			s.lastEvaluatedHour = t
		}
	}
	for bID, cdMap := range persisted.BucketCooldowns {
		if s.bucketCooldowns[bID] == nil {
			s.bucketCooldowns[bID] = make(map[string]time.Time, len(cdMap))
		}
		for k, ts := range cdMap {
			t := time.Unix(ts, 0).UTC()
			if cur, ok := s.bucketCooldowns[bID][k]; !ok || t.After(cur) {
				s.bucketCooldowns[bID][k] = t
			}
		}
	}
	s.opensThisHour = append(s.opensThisHour, persisted.OpensThisHour...)
}

func (s *MultiRouteRuntimeState) saveToKVLocked(now time.Time) {
	if s.kv == nil || s.kvKey == "" {
		return
	}
	payload := struct {
		LastEvaluatedHour int64                       `json:"last_evaluated_hour"`
		BucketCooldowns   map[string]map[string]int64 `json:"bucket_cooldowns"`
		OpensThisHour     []RouteHourlyOpen           `json:"opens_this_hour,omitempty"`
	}{
		BucketCooldowns: make(map[string]map[string]int64, len(s.bucketCooldowns)),
		OpensThisHour:   s.opensThisHour,
	}
	if !s.lastEvaluatedHour.IsZero() {
		payload.LastEvaluatedHour = s.lastEvaluatedHour.Unix()
	}
	for bID, cdMap := range s.bucketCooldowns {
		outMap := make(map[string]int64, len(cdMap))
		for k, t := range cdMap {
			if !now.IsZero() && now.Sub(t) > 2*RouteCooldownDuration {
				delete(cdMap, k)
				continue
			}
			outMap[k] = t.Unix()
		}
		if len(outMap) > 0 {
			payload.BucketCooldowns[bID] = outMap
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := s.kv.SetSystemConfig(s.kvKey, string(raw)); err != nil {
		logger.Warnf("⚠️ [MultiRoute] failed to persist route cooldown state: %v", err)
	}
}

// BuildRouteSymbolInputs converts localdata.RouteUniverseData rows into pure
// []RouteSymbolInput slices ready for BucketEvaluator.Evaluate.
func BuildRouteSymbolInputs(uData *localdata.RouteUniverseData) []RouteSymbolInput {
	if uData == nil || len(uData.Snapshots) == 0 {
		return nil
	}
	out := make([]RouteSymbolInput, 0, len(uData.Snapshots))
	for i := range uData.Snapshots {
		s := &uData.Snapshots[i]
		normSym := localdata.NormalizeSymbol(s.Symbol)

		histRows := uData.HistoryBySymbol[normSym]
		histPts := make([]RouteSnapshotPoint, len(histRows))
		for j := range histRows {
			hr := &histRows[j]
			histPts[j] = RouteSnapshotPoint{
				CapturedAt:           hr.CapturedAt,
				LastPrice:            hr.LastPrice,
				MarkPrice:            hr.MarkPrice,
				High24h:              hr.HighPrice,
				Low24h:               hr.LowPrice,
				Range24hKnown:        hr.HighPrice > 0 && hr.LowPrice > 0,
				PriceChange24hPct:    hr.PriceChangePct,
				QuoteVolume24h:       hr.QuoteVolume,
				FundingRate:          hr.FundingRate,
				FundingKnown:         hr.MarkPrice > 0,
				OpenInterestBase:     hr.OpenInterest,
				OpenInterestValueUSD: hr.OpenInterestVal,
			}
		}

		flowRows := uData.FlowBySymbol[normSym]
		buckets := make([]RouteFlowBucket, len(flowRows))
		for j := range flowRows {
			fr := &flowRows[j]
			buckets[j] = RouteFlowBucket{
				Ts:                fr.Ts,
				OpenInterest:      fr.OpenInterest,
				OpenInterestValue: fr.OpenInterestValue,
				GlobalLSAccount:   fr.GlobalLSAccount,
				TopLSPosition:     fr.TopLSPosition,
				NetFlowQuote:      fr.NetFlowQuote,
			}
		}

		out = append(out, RouteSymbolInput{
			Symbol:               s.Symbol,
			SnapshotAt:           s.CapturedAt,
			LastPrice:            s.LastPrice,
			MarkPrice:            s.MarkPrice,
			High24h:              s.HighPrice,
			Low24h:               s.LowPrice,
			Range24hKnown:        s.HighPrice > 0 && s.LowPrice > 0,
			PriceChange24hPct:    s.PriceChangePct,
			QuoteVolume24h:       s.QuoteVolume,
			FundingRate:          s.FundingRate,
			FundingKnown:         s.MarkPrice > 0,
			OpenInterestBase:     s.OpenInterest,
			OpenInterestValueUSD: s.OpenInterestVal,
			HistorySnapshots:     histPts,
			FlowBuckets:          buckets,
		})
	}
	return out
}

// CheckPostRestartCycleSyncBarrier implements §7.3 #2: within [HH:00, HH:04:30)
// UTC, if localdata has not completed a refresh cycle or warm backfills are
// pending or newest market_snapshots.captured_at < evalHour - 6m, defer hourly
// bucket evaluation before committing lastEvaluatedHour. Within [HH:00, HH:02:15)
// UTC, also wait for localdata's top-of-hour [XX:55, HH:00) 5m flow flush.
func CheckPostRestartCycleSyncBarrier(evalTime, evalHour, latestSnapshotAt time.Time, checkLocaldataTelemetry bool) (ready bool, reason string) {
	u := evalTime.UTC()
	h := evalHour.UTC().Truncate(time.Hour)
	deadline := h.Add(4*time.Minute + 30*time.Second)
	if !u.Before(deadline) {
		// Past HH:04:30 retry ceiling: proceed with available data and log honesty metrics.
		return true, ""
	}
	if latestSnapshotAt.IsZero() || latestSnapshotAt.Before(h.Add(-6*time.Minute)) {
		return false, fmt.Sprintf("newest_snapshot=%s older than evalHour-6m (%s)", latestSnapshotAt.UTC().Format(time.RFC3339), h.Add(-6*time.Minute).Format(time.RFC3339))
	}
	if checkLocaldataTelemetry {
		tel := localdata.GlobalLastTelemetry()
		if tel.TotalCycles == 0 {
			return false, "localdata.TotalCycles == 0 (post-restart initial cycle pending)"
		}
		if tel.Latest.WarmPending > 0 {
			return false, fmt.Sprintf("localdata.WarmPending == %d (gap backfill still running)", tel.Latest.WarmPending)
		}
		flowFlushDeadline := h.Add(2*time.Minute + 15*time.Second)
		if !u.Before(h) && u.Before(flowFlushDeadline) {
			var latestClosedBucketEnd time.Time
			if !tel.Latest.Timestamp.IsZero() && !(tel.Latest.AbortedByCooldown && tel.Latest.BinanceRows == 0) {
				latestClosedBucketEnd = tel.Latest.Timestamp.UTC().Truncate(5 * time.Minute)
			}
			if latestClosedBucketEnd.IsZero() || latestClosedBucketEnd.Before(h) {
				return false, fmt.Sprintf("waiting for [XX:55, HH:00) 5m flow flush (latest_flow_ts=%s, closed_bucket_end=%s < %s)",
					tel.Latest.Timestamp.UTC().Format(time.RFC3339),
					latestClosedBucketEnd.UTC().Format(time.RFC3339),
					h.Format(time.RFC3339))
			}
		}
	}
	return true, ""
}

// selectMultiRouteCandidates runs the DB-backed pre-fetch multi-route pass across
// all live-enabled buckets when CoinSource.MultiRouteEnabled is true.
// Inert (returns empty slice) whenever MultiRouteEnabled is false or all buckets
// are "off" / "shadow".
func (e *StrategyEngine) selectMultiRouteCandidates() ([]CandidateCoin, error) {
	if e == nil || e.config == nil || !HasActiveLiveRouteBuckets(e.config.CoinSource) {
		return []CandidateCoin{}, nil
	}
	if e.board == nil {
		return []CandidateCoin{}, nil
	}

	rs := e.ensureRouteState()
	rs.mu.Lock()
	evalTime := rs.nowFunc().UTC()
	enforceHourly := rs.enforceHourlyCadence
	onHourWin := rs.onHourWindow
	lastHour := rs.lastEvaluatedHour
	syncCheck := rs.cycleSyncCheck
	cdCopy := make(map[string]map[string]time.Time, len(rs.bucketCooldowns))
	for bID, m := range rs.bucketCooldowns {
		sub := make(map[string]time.Time, len(m))
		for k, v := range m {
			sub[k] = v
		}
		cdCopy[bID] = sub
	}
	rs.mu.Unlock()

	evalHour := evalTime.Truncate(time.Hour)
	if enforceHourly {
		if !IsOnUTCHourWindow(evalTime, onHourWin) {
			logger.Infof("⏸️ [MultiRoute] cycle suppressed at %s: outside UTC top-of-hour window (%s)", evalTime.Format(time.RFC3339), onHourWin)
			return []CandidateCoin{}, nil
		}
		if !lastHour.IsZero() && lastHour.UTC().Truncate(time.Hour).Equal(evalHour) {
			logger.Infof("⏸️ [MultiRoute] cycle suppressed at %s: hour %s already evaluated", evalTime.Format(time.RFC3339), evalHour.Format(time.RFC3339))
			return []CandidateCoin{}, nil
		}
	}

	uData, err := e.board.LoadRouteUniverseData(evalTime, P47H1MinQuoteVolumeUSD, RouteMaxSnapshotStaleness, localdata.RouteLookbackWindow)
	if err != nil {
		return nil, fmt.Errorf("multi-route universe load failed: %w", err)
	}
	if uData == nil || len(uData.Snapshots) == 0 {
		logger.Infof("ℹ️ [MultiRoute] no causal market snapshots available at %s", evalTime.Format(time.RFC3339))
		return []CandidateCoin{}, nil
	}

	if syncCheck == nil && enforceHourly {
		syncCheck = func(evalTime, evalHour, latestSnapAt time.Time) (bool, string) {
			return CheckPostRestartCycleSyncBarrier(evalTime, evalHour, latestSnapAt, localdata.IsGlobalTelemetryArmed())
		}
	}
	if syncCheck != nil {
		if ready, reason := syncCheck(evalTime, evalHour, uData.LatestCapturedAt); !ready {
			logger.Infof("⏳ [MultiRoute] deferring hourly evaluation at %s (cycle-sync barrier): %s", evalTime.Format(time.RFC3339), reason)
			return []CandidateCoin{}, nil
		}
	}

	excluded := make(map[string]bool, len(e.config.CoinSource.ExcludedCoins))
	for _, c := range e.config.CoinSource.ExcludedCoins {
		excluded[market.Normalize(c)] = true
	}

	symInputs := BuildRouteSymbolInputs(uData)

	// Run pre-ATR DB screening across each live-enabled bucket so we only fetch
	// 1h klines for symbols that survived DB positioning/flow/OI gates.
	bySymbolSignals := make(map[string][]RouteSignal)
	pass1DataReady := make(map[string]int)
	var symbolOrder []string
	for _, ev := range DefaultBucketEvaluators() {
		bcfg, ok := e.config.CoinSource.Routes[ev.BucketID()]
		if !ok || !bcfg.IsLive() {
			continue
		}
		res := ev.Evaluate(RouteEvalInput{
			EvalTime:             evalTime,
			EnforceHourlyCadence: enforceHourly,
			OnHourWindow:         onHourWin,
			LastEvaluatedHour:    lastHour,
			Symbols:              symInputs,
			ExcludedSymbols:      excluded,
			Cooldowns:            cdCopy[ev.BucketID()],
			DeferATR:             true,
		})
		pass1DataReady[ev.BucketID()] = res.Telemetry.DataReadyN
		logger.Infof("📊 [MultiRoute][%s] pre-ATR eval=%s signals=%d eligible=%d ready=%d (%.1f%%) target_ready=%.1f%% reasons=%v",
			ev.BucketID(), evalTime.Format(time.RFC3339), len(res.Signals),
			res.Telemetry.EligibleN, res.Telemetry.DataReadyN, res.Telemetry.GlobalDataReadyPct,
			res.Telemetry.TargetCohortDataReadyPct, res.ReasonCounts)
		for _, sig := range res.Signals {
			sig.Pass1DataReadyN = res.Telemetry.DataReadyN
			ApplyBucketConfigToSignal(&sig, bcfg, e.config.RiskControl)
			if _, seen := bySymbolSignals[sig.Symbol]; !seen {
				symbolOrder = append(symbolOrder, sig.Symbol)
			}
			bySymbolSignals[sig.Symbol] = append(bySymbolSignals[sig.Symbol], sig)
		}
	}

	rs.mu.Lock()
	if rs.pass1DataReadyByBucket == nil {
		rs.pass1DataReadyByBucket = make(map[string]int, len(pass1DataReady))
	}
	for bID, n := range pass1DataReady {
		rs.pass1DataReadyByBucket[bID] = n
	}
	if enforceHourly && !uData.LatestCapturedAt.IsZero() {
		rs.lastEvaluatedHour = evalHour
		rs.saveToKVLocked(evalTime)
	}
	rs.mu.Unlock()

	sort.Strings(symbolOrder)
	// Store all pre-ATR signals per symbol; finalizeMultiRouteCandidates resolves
	// 1h klines (ATR14, ATR56, maturity, stop ceiling) and runs ArbitrateRoutes!
	candidates := make([]CandidateCoin, 0, len(symbolOrder))
	for _, sym := range symbolOrder {
		sigs := bySymbolSignals[sym]
		sources := make([]string, 0, len(sigs))
		for _, s := range sigs {
			sources = append(sources, s.BucketID)
		}
		primary := sigs[0]
		// P2-T2 (MF-29): carry every pre-arbitration signal in-process via
		// PendingRoutes (json:"-") instead of smuggling JSON through
		// PatternTags, which leaked "__route_sig__:" blobs into
		// decision_records.candidate_meta.tags.
		pending := make([]RouteSignal, 0, len(sigs))
		for i := range sigs {
			pending = append(pending, *sigs[i].Clone())
		}
		candidates = append(candidates, CandidateCoin{
			Symbol:        sym,
			Sources:       dedupRouteSources(sources...),
			BoardSide:     primary.Direction,
			Route:         &primary,
			PendingRoutes: pending,
		})
	}
	return candidates, nil
}

// dedupRouteSources returns ids with empty strings and duplicates removed,
// preserving first-seen order (P2-T2: Case-2 co-fire CoBuckets already
// contains the primary bucket, so Sources used to list it twice).
func dedupRouteSources(ids ...string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// pendingRouteSignals returns the pre-arbitration route signals attached to
// a Multi-Route candidate (falls back to the single primary Route).
func pendingRouteSignals(coin CandidateCoin) []RouteSignal {
	if len(coin.PendingRoutes) > 0 {
		out := make([]RouteSignal, 0, len(coin.PendingRoutes))
		for i := range coin.PendingRoutes {
			out = append(out, *coin.PendingRoutes[i].Clone())
		}
		return out
	}
	if coin.Route != nil {
		return []RouteSignal{*coin.Route.Clone()}
	}
	return nil
}

// finalizeMultiRouteCandidates runs after fetchMarketDataWithStrategy when
// CoinSource.MultiRouteEnabled is true:
//  1. Verifies completed 1h bar maturity, ATR14(1h)/ATR56(1h) compression (B2),
//     4h ATR displacement (B5), and 15% stop-width ceiling on fetched 1h klines.
//  2. Runs pure ArbitrateRoutes (Cases 1–4 conflict matrix + 3-tier fnv64a slot
//     allocation + per-bucket/hourly risk caps).
//  3. Queues surviving routed candidates for veto/execution without burning 12h
//     cooldowns or opensThisHour ahead of exchange order acceptance.
func finalizeMultiRouteCandidates(ctx *Context, engine *StrategyEngine) {
	if ctx == nil || engine == nil || engine.GetConfig() == nil || !engine.GetConfig().CoinSource.MultiRouteEnabled {
		return
	}
	if len(ctx.CandidateCoins) == 0 {
		pruneFunnelMarketDataMap(ctx)
		return
	}

	cfg := engine.GetConfig()
	rc := cfg.RiskControl
	var verifiedSignals []RouteSignal
	var evalHour time.Time

	for _, coin := range ctx.CandidateCoins {
		data, hasData := ctx.MarketDataMap[coin.Symbol]
		if !hasData || data == nil {
			recordCandidateDrop(ctx, coin.Symbol, "no_market_data")
			continue
		}
		s1h, ok1h := data.TimeframeData["1h"]
		if !ok1h || s1h == nil {
			recordCandidateDrop(ctx, coin.Symbol, ReasonRouteATRUnavailable)
			continue
		}
		bars1h := seriesBarsForChecks(s1h)

		rawSigs := pendingRouteSignals(coin)
		for _, sig := range rawSigs {
			h := sig.EvalHour
			if h.IsZero() {
				if !sig.TriggerTime.IsZero() {
					h = sig.TriggerTime.UTC().Truncate(time.Hour)
				} else {
					h = time.Now().UTC().Truncate(time.Hour)
				}
				sig.EvalHour = h
			}
			evalHour = h

			atr14, atr56, completedBars, ok14, ok56 := ComputeCompleted1hATRs(bars1h, h)
			if !ok14 || atr14 <= 0 {
				recordCandidateDrop(ctx, coin.Symbol, ReasonRouteATRUnavailable)
				continue
			}

			// Bucket-specific post-kline verification for deferred 1h gates:
			switch sig.BucketID {
			case store.BucketIDP47H5:
				if !ok56 || atr56 <= 0 {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteATRUnavailable)
					continue
				}
				if (atr14 / atr56) > P47H5ATRCompMax {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteRuleNotMatched)
					continue
				}
				range24Raw := -1.0
				for _, f := range sig.Features {
					if f.Key == "range_24h" {
						range24Raw = f.Value
						break
					}
				}
				if range24Raw < 0 || (range24Raw/atr56) > P47H5Range24Max {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteRuleNotMatched)
					continue
				}
				for idx := range sig.Features {
					switch sig.Features[idx].Key {
					case "atr14_to_atr56":
						r := atr14 / atr56
						sig.Features[idx].Value = r
						sig.Features[idx].Display = fmt.Sprintf("%.4f", r)
					case "range24_to_atr56":
						r := range24Raw / atr56
						sig.Features[idx].Value = r
						sig.Features[idx].Display = fmt.Sprintf("%.4f", r)
					}
				}
			case store.BucketIDB3OverhangShort:
				if completedBars < RouteMinShortMaturity1hBars {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteInsufficientMaturity)
					continue
				}
			case store.BucketIDB5OIFlush:
				reqBars := RouteMinLongMaturity1hBars
				if sig.Direction == "short" {
					reqBars = RouteMinShortMaturity1hBars
				}
				if completedBars < reqBars {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteInsufficientMaturity)
					continue
				}
				// Re-verify exact |Price(t) - Price(t-4h)| / ATR14(1h) >= 2.5
				price4h := 0.0
				for _, f := range sig.Features {
					if f.Key == "price_4h_ago" {
						price4h = f.Value
						break
					}
				}
				if price4h <= 0 {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteHistPriceMissing)
					continue
				}
				zDP := (sig.EntryRefPrice - price4h) / atr14
				if (sig.Direction == "long" && zDP > -B5DisplacementATRMin) ||
					(sig.Direction == "short" && zDP < B5DisplacementATRMin) {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteRuleNotMatched)
					continue
				}
				for idx := range sig.Features {
					if sig.Features[idx].Key == "price_disp_4h_atr" {
						sig.Features[idx].Value = zDP
						sig.Features[idx].Display = fmt.Sprintf("%+.2f", zDP)
					}
				}
			}

			sig.ATR14_1h = atr14
			sig.StopDistance = RouteStopATRMultiple * atr14
			if sig.EntryRefPrice <= 0 || (sig.StopDistance/sig.EntryRefPrice) > RouteMaxStopWidthRatio {
				recordCandidateDrop(ctx, coin.Symbol, ReasonRouteStopWidthExceeded)
				continue
			}
			if sig.Direction == "long" {
				sig.StopLoss = sig.EntryRefPrice - sig.StopDistance
			} else {
				sig.StopLoss = sig.EntryRefPrice + sig.StopDistance
			}
			if sig.StopLoss <= 0 {
				recordCandidateDrop(ctx, coin.Symbol, ReasonRouteInvalidStopGeometry)
				continue
			}
			// Populate OI value from fetched market.Data if snapshot OI was nil (Top-80 gap fallback).
			if sig.OpenInterestValueUSD == nil && data.OpenInterest != nil && data.OpenInterest.Latest > 0 && sig.EntryRefPrice > 0 {
				v := data.OpenInterest.Latest * sig.EntryRefPrice
				sig.OpenInterestValueUSD = &v
			}
			if sig.Direction == "short" {
				minOI := RouteMinShortOIValueUSD
				if sig.BucketID == store.BucketIDB5OIFlush {
					minOI = B5MinOIValueUSD
				}
				if sig.OpenInterestValueUSD == nil || *sig.OpenInterestValueUSD < minOI {
					recordCandidateDrop(ctx, coin.Symbol, ReasonRouteOIMissingOrLow)
					continue
				}
			}
			if ctx.Account.TotalEquity > 0 {
				minPositionSize := rc.MinPositionSize
				if minPositionSize <= 0 {
					minPositionSize = store.MinPositionSize
				}
				riskOverride := sig.RiskPctOverride
				if riskOverride <= 0 {
					if bcfg, hasCfg := cfg.CoinSource.Routes[strings.ToLower(strings.TrimSpace(sig.BucketID))]; hasCfg && bcfg.IsLive() {
						tmpSig := sig
						ApplyBucketConfigToSignal(&tmpSig, bcfg, rc)
						riskOverride = tmpSig.RiskPctOverride
					}
				}
				_, sizeUSD := engine.computeRouteRecommendedSizing(coin.Symbol, sig.EntryRefPrice, sig.StopDistance, ctx.Account.TotalEquity, riskOverride)
				if sizeUSD < minPositionSize {
					logger.Infof("🚫 [MultiRoute] suppressed %s (%s/%s): reason=risk_budget_below_min_size (size=%.2f < min=%.2f USDT)",
						coin.Symbol, sig.BucketID, sig.Direction, sizeUSD, minPositionSize)
					recordCandidateDrop(ctx, coin.Symbol, "risk_budget_below_min_size")
					continue
				}
			}

			verifiedSignals = append(verifiedSignals, sig)
		}
	}

	if len(verifiedSignals) == 0 {
		ctx.CandidateCoins = nil
		pruneFunnelMarketDataMap(ctx)
		return
	}

	rs := engine.ensureRouteState()
	rs.mu.Lock()
	traderID := rs.traderID
	openPos := append([]RouteOpenPosition(nil), rs.openPositions...)
	postStop := make(map[string]time.Time, len(rs.postStopCooldowns))
	for k, v := range rs.postStopCooldowns {
		postStop[k] = v
	}
	pass1DataReady := make(map[string]int, len(rs.pass1DataReadyByBucket))
	for bID, n := range rs.pass1DataReadyByBucket {
		pass1DataReady[bID] = n
	}
	rs.pruneHourlyOpensLocked(evalHour)
	opensThisHour := append([]RouteHourlyOpen(nil), rs.opensThisHour...)
	rs.mu.Unlock()

	// Recompute IsBreadthStorm per bucket on post-ATR verifiedSignals against
	// Pass-1 DataReadyN so inflated pre-ATR B2/B5 triggers cannot trigger false
	// breadth-storm slot caps after 1h kline verification.
	type bucketDirCounts struct {
		longs  int
		shorts int
	}
	postATRCounts := make(map[string]bucketDirCounts)
	for i := range verifiedSignals {
		bID := strings.ToLower(strings.TrimSpace(verifiedSignals[i].BucketID))
		if verifiedSignals[i].Pass1DataReadyN > 0 {
			if prev, ok := pass1DataReady[bID]; !ok || prev <= 0 {
				pass1DataReady[bID] = verifiedSignals[i].Pass1DataReadyN
			}
		}
		cnt := postATRCounts[bID]
		if strings.EqualFold(verifiedSignals[i].Direction, "short") {
			cnt.shorts++
		} else {
			cnt.longs++
		}
		postATRCounts[bID] = cnt
	}
	for i := range verifiedSignals {
		bID := strings.ToLower(strings.TrimSpace(verifiedSignals[i].BucketID))
		if readyN, hasDenom := pass1DataReady[bID]; hasDenom {
			cnt := postATRCounts[bID]
			breadthLong := roundPct(cnt.longs, readyN)
			breadthShort := roundPct(cnt.shorts, readyN)
			isShort := strings.EqualFold(verifiedSignals[i].Direction, "short")
			verifiedSignals[i].IsBreadthStorm = readyN > 0 &&
				((!isShort && breadthLong >= RouteBreadthStormThresholdPct) ||
					(isShort && breadthShort >= RouteBreadthStormThresholdPct))
		}
	}

	// Fallback: if SetMultiRouteLiveBookContext was not called explicitly, derive
	// open positions directly from ctx.Positions (enriched with UnrealizedR when
	// available) so slot/conflict arbitration and the -0.50R bleed guard still hold!
	if len(openPos) == 0 && len(ctx.Positions) > 0 {
		for _, p := range ctx.Positions {
			sym := market.Normalize(p.Symbol)
			dir := strings.ToLower(strings.TrimSpace(p.Side))
			rp := RouteOpenPosition{
				Symbol:    sym,
				Direction: dir,
				BucketID:  p.BucketID,
			}
			if p.HasUnrealizedR {
				rp.UnrealizedR = p.UnrealizedR
				rp.HasUnrealizedR = true
			} else if p.EntryPrice > 0 && p.MarkPrice > 0 {
				var risk float64
				if p.StopLoss > 0 {
					if dir == "long" && p.EntryPrice > p.StopLoss {
						risk = p.EntryPrice - p.StopLoss
					} else if dir == "short" && p.StopLoss > p.EntryPrice {
						risk = p.StopLoss - p.EntryPrice
					}
				}
				if risk <= 0 && ctx.MarketDataMap != nil {
					if md := ctx.MarketDataMap[sym]; md != nil {
						if atr1h, ok := ComputeCompleted1hATR14FromMarketData(md, evalHour); ok && atr1h > 0 {
							risk = RouteStopATRMultiple * atr1h
						} else if s1h := md.TimeframeData["1h"]; s1h != nil && s1h.ATR14 > 0 {
							risk = RouteStopATRMultiple * s1h.ATR14
						}
					}
				}
				if risk > 0 {
					pnl := p.MarkPrice - p.EntryPrice
					if dir == "short" {
						pnl = p.EntryPrice - p.MarkPrice
					}
					rp.UnrealizedR = pnl / risk
					rp.HasUnrealizedR = true
				}
			}
			openPos = append(openPos, rp)
		}
	}

	arbOut := ArbitrateRoutes(RouteArbitrationInput{
		MultiRouteEnabled:       cfg.CoinSource.MultiRouteEnabled,
		TraderID:                traderID,
		EvalHour:                evalHour,
		MaxPositions:            rc.MaxPositions,
		MaxSameSidePerBucket:    rc.MaxSameSidePerBucket,
		MaxSameSideOpensPerHour: rc.EffectiveMaxSameSideOpensPerHour(cfg.CoinSource.MultiRouteEnabled),
		BreadthStormCapSlots:    rc.EffectiveBreadthStormCapSlots(cfg.CoinSource.MultiRouteEnabled),
		ProbationRiskPct:        rc.RouteProbationRiskPct,
		FullRiskPct:             rc.MaxRiskPerTradePct,
		BucketConfigs:           cfg.CoinSource.Routes,
		RawSignals:              verifiedSignals,
		OpenPositions:           openPos,
		OpensThisHour:           opensThisHour,
		PostStopCooldowns:       postStop,
	})

	for _, d := range arbOut.Decisions {
		if d.Disposition != RouteDispositionSelected {
			recordCandidateDrop(ctx, d.Signal.Symbol, d.Disposition)
		}
	}

	kept := make([]CandidateCoin, 0, len(arbOut.Selected))
	for _, sel := range arbOut.Selected {
		if len(kept) >= store.MaxCandidateCoins {
			recordCandidateDrop(ctx, sel.Symbol, ReasonRoutePromptCap)
			continue
		}
		sigCopy := *sel.Clone()

		logger.Infof("✅ [MultiRoute SELECT] bucket=%s co=%v %s dir=%s mode=%s veto=%s maker=%v risk=%.2f%% entry=%.6g sl=%.6g (1R=%.2f%%)",
			sigCopy.BucketID, sigCopy.CoBuckets, sigCopy.Symbol, strings.ToUpper(sigCopy.Direction),
			sigCopy.GovernanceMode, sigCopy.VetoMode, sigCopy.MakerEntry, sigCopy.RiskPctOverride,
			sigCopy.EntryRefPrice, sigCopy.StopLoss, (sigCopy.StopDistance/math.Max(sigCopy.EntryRefPrice, 1e-12))*100)

		kept = append(kept, CandidateCoin{
			Symbol:    sigCopy.Symbol,
			Sources:   dedupRouteSources(append([]string{sigCopy.BucketID}, sigCopy.CoBuckets...)...),
			BoardSide: sigCopy.Direction,
			Route:     &sigCopy,
		})
	}

	ctx.CandidateCoins = kept
	pruneFunnelMarketDataMap(ctx)
}
