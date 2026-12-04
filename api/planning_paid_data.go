package api

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"nofx/planning/core"
	"nofx/planning/instrument"
	"nofx/planning/plugins"
	"nofx/provider/localdata"
	"strings"
	"sync"
	"time"
)

// errPaidDataUnavailable is returned for every formerly-paid planning data
// component. The Claw402 data service was removed in P2, so paid components
// are skipped (the planning engine continues with free/local data) instead
// of being purchased. The AI500 board is not one of them: it is served by
// the local snapshot provider (P6, see localAI500Read below).
var errPaidDataUnavailable = errors.New("paid market data is unavailable: the Claw402 data service was removed")

func (s *Server) planningPaidData(user string) func(context.Context, string, plugins.Request) ([]byte, error) {
	return func(ctx context.Context, id string, q plugins.Request) ([]byte, error) {
		return nil, errPaidDataUnavailable
	}
}

// localAI500Read is the default AI500 board source for the planning API:
// the local snapshot provider's current board, marshaled in the envelope
// shape the handler has always consumed. The board is computed in-process
// from Binance public snapshots — no HTTP self-call, no upstream service.
func localAI500Read(ctx context.Context) ([]byte, error) {
	coins, err := localdata.Default().GetAI500List()
	if err != nil {
		return nil, err
	}
	var envelope localdata.AI500Response
	envelope.Success = true
	envelope.Data.Coins = coins
	envelope.Data.Count = len(coins)
	return json.Marshal(envelope)
}

type planningAI500Cache struct {
	mu    sync.Mutex
	coins []localdata.CoinData
	at    time.Time
	err   error
}

// planningEntryPolicy marks Binance symbols that appear on the cached AI500
// board with the AI500 trend-long entry policy. With no cached board the
// limits pass through unchanged.
func (p *planningServices) planningEntryPolicy(user, venue, symbol, group string, limits core.Constraints) core.Constraints {
	if venue != "binance" {
		return limits
	}
	if group == "ai500" {
		limits.EntryPolicy = core.EntryAI500TrendLong
		return limits
	}
	value, ok := p.ai500.Load(user)
	if !ok {
		return limits
	}
	cached := value.(*planningAI500Cache)
	cached.mu.Lock()
	defer cached.mu.Unlock()
	if cached.err != nil || cached.at.IsZero() || time.Since(cached.at) >= 5*time.Minute {
		return limits
	}
	for _, coin := range cached.coins {
		if strings.EqualFold(coin.Pair, strings.TrimSpace(symbol)) {
			limits.EntryPolicy = core.EntryAI500TrendLong
			break
		}
	}
	return limits
}

func (s *Server) handlePlanningAI500(c *gin.Context) {
	user := c.GetString("user_id")
	p, err := s.planningService()
	if err != nil {
		planningError(c, err)
		return
	}
	value, _ := p.ai500.LoadOrStore(user, &planningAI500Cache{})
	cached := value.(*planningAI500Cache)
	cached.mu.Lock()
	defer cached.mu.Unlock()
	if cached.at.IsZero() || time.Since(cached.at) >= 5*time.Minute {
		fetch := p.ai500Read
		if fetch == nil {
			fetch = localAI500Read
		}
		raw, e := fetch(c.Request.Context())
		coins := []localdata.CoinData{}
		if e == nil {
			var envelope localdata.AI500Response
			if json.Unmarshal(raw, &envelope) != nil || !envelope.Success {
				e = errors.New("Invalid AI500 response")
			} else {
				for _, coin := range envelope.Data.Coins {
					coin.Pair = strings.ToUpper(strings.TrimSpace(coin.Pair))
					if instrument.ValidSymbol(coin.Pair) && strings.HasSuffix(coin.Pair, "USDT") {
						coins = append(coins, coin)
					}
				}
			}
		}
		cached.coins = coins
		cached.err = e
		cached.at = time.Now().UTC()
	}
	if cached.err != nil {
		planningError(c, errors.New("AI500 data is unavailable: the local snapshot source returned an error"))
		return
	}
	// fetched_at/stale describe the underlying board, not this handler's
	// cache, so the UI shows the snapshot's real age. On the ai500Read
	// override path (tests) there is no provider board; fall back to the
	// cache timestamp and never report stale.
	fetchedAt := cached.at
	stale := false
	if computedAt, ok := localdata.Default().PoolComputedAt(); ok {
		fetchedAt = computedAt
		stale = time.Since(computedAt) > 2*localdata.DefaultServiceConfig.RefreshInterval
	}
	c.JSON(200, gin.H{"coins": cached.coins, "source": "local-binance-snapshot", "fetched_at": fetchedAt, "cache_seconds": 300, "stale": stale})
}
