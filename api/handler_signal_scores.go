package api

import (
	"net/http"
	"nofx/store"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// handleSignalScores returns the post-hoc candidate scoreboard (P9b) for
// one trader: finalized plan rows aggregated into win rate / average
// fee-net R, and finalized 24h horizon rows into average forward return
// and excursions — grouped by coin source and by symbol.
//
// Query: ?trader_id=<EXACT trader_id>&days=<1..90, default 30>
func (s *Server) handleSignalScores(c *gin.Context) {
	_, traderID, err := s.getTraderFromQuery(c)
	if err != nil {
		SafeBadRequest(c, "Invalid trader ID")
		return
	}
	if _, err := s.traderManager.GetTrader(traderID); err != nil {
		SafeNotFound(c, "Trader")
		return
	}

	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 90 {
		days = d
	}
	since := time.Now().UTC().AddDate(0, 0, -days)

	bySource, bySymbol, err := s.store.SignalScore().AggregateScores(traderID, since)
	if err != nil {
		SafeInternalError(c, "Aggregate signal scores", err)
		return
	}
	tracking, _ := s.store.SignalScore().CountTracking(traderID)

	if bySource == nil {
		bySource = []store.SignalScoreGroup{}
	}
	if bySymbol == nil {
		bySymbol = []store.SignalScoreGroup{}
	}
	c.JSON(http.StatusOK, gin.H{
		"trader_id": traderID,
		"days":      days,
		"tracking":  tracking,
		"by_source": bySource,
		"by_symbol": bySymbol,
	})
}
