package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"nofx/planning/instrument"
	"nofx/provider/localdata"
)

// handlePlanningCoinFlow serves one coin's P11 flow section (official
// exchange statistics, computed kline order flow, estimated size-bucket
// flow — each labeled with its provenance in the payload). Read-only: it
// serves the local snapshot archive and never triggers collection or
// trading. A symbol with no archived flow yet returns the symbol-only
// shape, not an error.
func (s *Server) handlePlanningCoinFlow(c *gin.Context) {
	symbol := strings.ToUpper(strings.TrimSpace(c.Query("symbol")))
	if !instrument.ValidSymbol(symbol) || !strings.HasSuffix(symbol, "USDT") {
		planningError(c, errors.New("Select a USDT market symbol"))
		return
	}
	flow, err := localdata.Default().GetCoinFlow(symbol)
	if err != nil {
		planningError(c, errors.New("Flow data is unavailable: the local snapshot source returned an error"))
		return
	}
	c.JSON(http.StatusOK, flow)
}
