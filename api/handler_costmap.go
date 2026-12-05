package api

import (
	"net/http"

	"nofx/market"
	"nofx/provider/costmap"

	"github.com/gin-gonic/gin"
)

// handleCostMap returns the local model-estimated cost/liquidation map
// for one Binance USDT perpetual (P10): per-bucket long/short cost basis
// and liquidation fuel, the five derived structure signals, and the key
// levels. The data is computed in-process from public klines and the P6
// snapshot tables — no upstream feed — and every payload is flagged
// estimate=true with its model metadata.
//
// Query: ?symbol=<e.g. BTCUSDT>
func (s *Server) handleCostMap(c *gin.Context) {
	symbol := c.Query("symbol")
	if symbol == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "symbol parameter is required"})
		return
	}
	svc := costmap.Default()
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "cost map service unavailable"})
		return
	}
	payload, err := svc.Get(c.Request.Context(), market.Normalize(symbol))
	if err != nil {
		SafeInternalError(c, "Compute cost map", err)
		return
	}
	c.JSON(http.StatusOK, payload)
}
