package trader

import (
	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

// syncMultiRouteBookContext feeds observed live positions, resting in-flight
// Post-Only maker intents, unrealized R, and 6h post-stop-loss cooldowns into
// StrategyEngine prior to multi-route candidate selection (§3.1–§3.3, §7.2).
// Invoked ONLY when at.isMultiRouteEnabled() is true; default-off traders never
// execute this path.
func (at *AutoTrader) syncMultiRouteBookContext(positions []kernel.PositionInfo) {
	if at == nil || at.strategyEngine == nil {
		return
	}
	now := at.p47Now()

	openLCByKey := make(map[string]*store.PositionLifecycle)
	var inFlightLCs []*store.PositionLifecycle
	if at.store != nil {
		if active, err := at.store.Lifecycle().ListActiveByTrader(at.id); err == nil {
			for _, lc := range active {
				if lc == nil {
					continue
				}
				key := market.Normalize(lc.Symbol) + "|" + strings.ToLower(strings.TrimSpace(lc.Side))
				switch lc.State {
				case store.LifecycleStateOpen:
					openLCByKey[key] = lc
				case store.LifecycleStateIntent:
					if at.isInFlightP47MakerIntent(lc.ID) {
						inFlightLCs = append(inFlightLCs, lc)
					}
				}
			}
		}
	}

	routePos := make([]kernel.RouteOpenPosition, 0, len(positions)+len(inFlightLCs))
	seenSym := make(map[string]bool, len(positions)+len(inFlightLCs))
	for _, p := range positions {
		sym := market.Normalize(p.Symbol)
		dir := strings.ToLower(strings.TrimSpace(p.Side))
		if sym == "" || (dir != "long" && dir != "short") {
			continue
		}
		seenSym[sym] = true
		rp := kernel.RouteOpenPosition{
			Symbol:    sym,
			Direction: dir,
		}
		if p.UpdateTime > 0 {
			rp.OpenedAt = time.UnixMilli(p.UpdateTime).UTC()
		}
		if lc := openLCByKey[sym+"|"+dir]; lc != nil {
			rp.BucketID = lc.BucketID
			if lc.EntryTime > 0 {
				rp.OpenedAt = time.UnixMilli(lc.EntryTime).UTC()
			}
			entry := p.EntryPrice
			if entry <= 0 {
				entry = lc.EntryPrice
			}
			if entry > 0 && p.MarkPrice > 0 && lc.StopLoss > 0 {
				var risk float64
				var pnl float64
				if dir == "long" && entry > lc.StopLoss {
					risk = entry - lc.StopLoss
					pnl = p.MarkPrice - entry
				} else if dir == "short" && lc.StopLoss > entry {
					risk = lc.StopLoss - entry
					pnl = entry - p.MarkPrice
				}
				if risk > 0 {
					rp.UnrealizedR = pnl / risk
					rp.HasUnrealizedR = true
				}
			}
		}
		routePos = append(routePos, rp)
	}

	for _, lc := range inFlightLCs {
		sym := market.Normalize(lc.Symbol)
		if sym == "" || seenSym[sym] {
			continue
		}
		seenSym[sym] = true
		routePos = append(routePos, kernel.RouteOpenPosition{
			Symbol:     sym,
			Direction:  strings.ToLower(strings.TrimSpace(lc.Side)),
			BucketID:   lc.BucketID,
			OpenedAt:   lc.CreatedAt.UTC(),
			IsInFlight: true,
		})
	}

	postStop := make(map[string]time.Time)
	if at.store != nil {
		sinceMs := now.Add(-kernel.RoutePostStopCooldownDuration).UnixMilli()
		if stops, err := at.store.Lifecycle().ListRecentStopLossCloses(at.id, sinceMs); err == nil {
			for _, lc := range stops {
				if lc == nil || lc.ExitTime <= 0 {
					continue
				}
				key := kernel.P47CooldownKey(lc.Symbol, lc.Side)
				exitAt := time.UnixMilli(lc.ExitTime).UTC()
				if prev, ok := postStop[key]; !ok || exitAt.After(prev) {
					postStop[key] = exitAt
				}
			}
		}
	}

	at.strategyEngine.SetMultiRouteLiveBookContext(routePos, postStop)
}
