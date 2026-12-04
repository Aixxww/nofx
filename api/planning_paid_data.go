package api

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"nofx/planning/core"
	"nofx/planning/instrument"
	"nofx/planning/plugins"
	"nofx/provider/nofxos"
	"strings"
	"sync"
	"time"
)

// errPaidDataUnavailable is returned for every formerly-paid planning data
// component. The Claw402 data service was removed in P2, so paid components
// are skipped (the planning engine continues with free/local data) instead of
// being purchased. A local replacement for the AI500 board lands in P6.
var errPaidDataUnavailable = errors.New("paid market data is unavailable: the Claw402 data service was removed")

func (s *Server) planningPaidData(user string) func(context.Context, string, plugins.Request) ([]byte, error) {
	return func(ctx context.Context, id string, q plugins.Request) ([]byte, error) {
		return nil, errPaidDataUnavailable
	}
}

type planningAI500Cache struct {
	mu    sync.Mutex
	coins []nofxos.CoinData
	at    time.Time
	err   error
}

// planningEntryPolicy marks Binance symbols that appear on the cached AI500
// board with the AI500 trend-long entry policy. With no cached board (the
// upstream service is removed until the P6 local snapshot lands) the limits
// pass through unchanged.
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
			fetch = func(ctx context.Context) ([]byte, error) {
				return nil, errPaidDataUnavailable
			}
		}
		raw, e := fetch(c.Request.Context())
		coins := []nofxos.CoinData{}
		if e == nil {
			var envelope nofxos.AI500Response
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
		planningError(c, errors.New("AI500 data is unavailable: the upstream data service was removed (a local snapshot source replaces it in P6)"))
		return
	}
	c.JSON(200, gin.H{"coins": cached.coins, "source": "local-cache", "fetched_at": cached.at, "cache_seconds": 300})
}
