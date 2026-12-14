package api

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nofx/auth"
	"nofx/market"
	"nofx/provider/costmap"
	"nofx/store"

	"github.com/gin-gonic/gin"
)

// costmapFixtureSources serves deterministic candles (sine walk around
// 100) so the endpoint test runs fully offline — sandbox egress to
// Binance is geo-blocked, and the handler must be exercised through the
// real route with stubbed sources instead.
type costmapFixtureSources struct{}

func (costmapFixtureSources) Klines(symbol string, from, to time.Time) ([]market.Kline, error) {
	var out []market.Kline
	for t := from; t.Before(to); t = t.Add(time.Hour) {
		phase := float64(t.Unix()) / 3600
		mid := 100 + 8*math.Sin(phase/24)
		c := 100 + 8*math.Sin((phase+1)/24)
		h := math.Max(mid, c) + 0.8
		l := math.Min(mid, c) - 0.8
		out = append(out, market.Kline{
			OpenTime: t.UnixMilli(), Open: mid, High: h, Low: l, Close: c,
			Volume: 500, QuoteVolume: 500 * mid, CloseTime: t.Add(time.Hour).UnixMilli() - 1,
		})
	}
	return out, nil
}

func (costmapFixtureSources) MarkOI(symbol string) (float64, float64, bool) {
	return 100, 5e8, true
}

func (costmapFixtureSources) OIHistory(symbol string, from, to time.Time) []costmap.OIHourPoint {
	return nil
}

func TestHandleCostMapEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	costmap.SetDefault(costmap.NewService(costmap.DefaultConfig, costmapFixtureSources{}))
	defer costmap.SetDefault(nil)

	// Full server: the request travels the real route table (protected by
	// authMiddleware by default when NOFX_PUBLIC_ARENA is unset/false).
	securityJWTSecret(t)
	st, err := store.New(t.TempDir() + "/costmap.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.User().Create(&store.User{ID: "costmap-user", Email: "costmap@example.test", PasswordHash: "test"}); err != nil {
		t.Fatal(err)
	}
	token, err := auth.GenerateJWT("costmap-user", "costmap@example.test", 0)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil, st, nil, 0)
	router := s.router

	// Unauthenticated → 401.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/market/costmap?symbol=BTCUSDT", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated costmap: status = %d, want 401", w.Code)
	}

	// Missing symbol → 400.
	w = httptest.NewRecorder()
	reqMissing := httptest.NewRequest(http.MethodGet, "/api/market/costmap", nil)
	reqMissing.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(w, reqMissing)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing symbol: status = %d, want 400", w.Code)
	}

	// Valid symbol → full payload through the real handler + engine.
	w = httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodGet, "/api/market/costmap?symbol=BTCUSDT", nil)
	reqOK.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(w, reqOK)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var p costmap.Payload
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if !p.Estimate {
		t.Fatal("payload must be flagged estimate=true")
	}
	if p.Symbol != "BTCUSDT" || p.MarkPrice != 100 {
		t.Fatalf("symbol/mark = %s/%.2f, want BTCUSDT/100", p.Symbol, p.MarkPrice)
	}
	if len(p.Bins) != costmap.DefaultConfig.BinCount {
		t.Fatalf("bins = %d, want %d", len(p.Bins), costmap.DefaultConfig.BinCount)
	}
	if !p.Meta.OICalibrated || p.Meta.AssumptionsVersion != "levmix-v1" {
		t.Fatalf("meta = %+v, want OI-calibrated levmix-v1", p.Meta)
	}
	if p.KeyLevels.DensestCostPrice <= 0 {
		t.Fatal("densest cost key level missing")
	}
	var fuel float64
	for _, b := range p.Bins {
		fuel += b.LongLiq + b.ShortLiq
	}
	if fuel <= 0 {
		t.Fatal("liquidation series empty in endpoint payload")
	}
}
