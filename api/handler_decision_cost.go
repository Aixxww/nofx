package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// handleDecisionCost returns the per-trader AI burn-rate summary (P9c):
// tokens today / last 7 days, per-decision averages over measured
// cycles, average decision latency, decisions per day. There is no
// money runway: no LLM provider client in this codebase exposes a
// fetchable balance, and per-model prices are not hardcoded — see
// store.DecisionStore.CostStats.
//
// Query: ?trader_id=<EXACT trader_id>
func (s *Server) handleDecisionCost(c *gin.Context) {
	_, traderID, err := s.getTraderFromQuery(c)
	if err != nil {
		SafeBadRequest(c, "Invalid trader ID")
		return
	}
	if _, err := s.traderManager.GetTrader(traderID); err != nil {
		SafeNotFound(c, "Trader")
		return
	}
	stats, err := s.store.Decision().CostStats(traderID, time.Now())
	if err != nil {
		SafeInternalError(c, "Aggregate decision costs", err)
		return
	}
	c.JSON(http.StatusOK, stats)
}
