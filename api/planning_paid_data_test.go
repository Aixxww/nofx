package api

import (
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"nofx/planning/core"
	"nofx/planning/plugins"
	"strings"
	"testing"
)

func TestPlanningPaidDataIsUnavailableAfterGatewayRemoval(t *testing.T) {
	// No store or credentials are involved: every formerly-paid component is
	// skipped with a clear unavailable error instead of a purchase attempt.
	reader := (&Server{}).planningPaidData("alice")
	for _, id := range []string{"hyperdata_profit", "hyperdata_cost", "hyperdata_winrate"} {
		_, err := reader(context.Background(), id, plugins.Request{Venue: "hyperliquid", Symbol: "BTC"})
		if err == nil || !strings.Contains(err.Error(), "was removed") {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

func TestPlanningAI500CacheAndUserIsolation(t *testing.T) {
	reads := 0
	failReads := false
	p := &planningServices{ai500Read: func(_ context.Context) ([]byte, error) {
		reads++
		if failReads {
			return nil, errors.New("upstream unavailable")
		}
		return []byte(`{"success":true,"data":{"coins":[{"pair":"BTCUSDT","score":85},{"pair":"ETHUSDT","score":82},{"pair":"bad/symbol","score":99}]}}`), nil
	}}
	s := &Server{planning: p}
	s.planningOnce.Do(func() {})
	request := func(user string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("user_id", user)
		c.Request = httptest.NewRequest("GET", "/api/planning/ai500", nil)
		s.handlePlanningAI500(c)
		return w
	}
	for i := 0; i < 2; i++ {
		w := request("alice")
		if w.Code != 200 || !strings.Contains(w.Body.String(), "ETHUSDT") || strings.Contains(w.Body.String(), "bad/symbol") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	if reads != 1 {
		t.Fatalf("alice's board must be fetched once and cached, got %d reads", reads)
	}
	failReads = true
	for i := 0; i < 2; i++ {
		w := request("bob")
		if w.Code != 400 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	if reads != 2 {
		t.Fatalf("bob's failed fetch must be cached per user, got %d reads", reads)
	}
	for _, tc := range []struct {
		user, venue, symbol, group string
		restricted                 bool
	}{
		{"alice", "binance", "ETHUSDT", "", true},
		{"alice", "binance", "XMRUSDT", "", false},
		{"bob", "binance", "ETHUSDT", "", false},
		{"alice", "hyperliquid", "ETH", "", false},
		{"alice", "binance", "QUSDT", "ai500", true},
	} {
		limits := p.planningEntryPolicy(tc.user, tc.venue, tc.symbol, tc.group, core.Constraints{})
		if (limits.EntryPolicy == core.EntryAI500TrendLong) != tc.restricted {
			t.Fatalf("unexpected entry policy for %+v: %+v", tc, limits)
		}
	}
	if reads != 2 {
		t.Fatal("entry policy caused another data request")
	}
}
