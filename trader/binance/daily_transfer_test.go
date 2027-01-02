package binance

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestFuturesTraderGetDailyNetTransfer_SumsTypesCaches60sAndFallsBackOnError(t *testing.T) {
	dayStart := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	dayStartMs := dayStart.UnixMilli()

	var (
		incomeCalls atomic.Int64
		failIncome  atomic.Bool
		extraAmount atomic.Int64 // integer USDT delta added to TRANSFER on later refreshes
	)

	withMockBinanceHook(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/time":
			_, _ = w.Write([]byte(`{"serverTime":1798848000000}`))
		case "/fapi/v1/income":
			incomeCalls.Add(1)
			if failIncome.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":-1000,"msg":"An unknown error occurred while processing the request."}`))
				return
			}
			gotStart := r.URL.Query().Get("startTime")
			if gotStart != strconv.FormatInt(dayStartMs, 10) {
				// Next-day query uses nextDayStartMs; allow both exact UTC day starts.
				nextDayMs := dayStart.Add(24 * time.Hour).UnixMilli()
				if gotStart != strconv.FormatInt(nextDayMs, 10) {
					t.Errorf("unexpected startTime=%s, want %d or %d", gotStart, dayStartMs, nextDayMs)
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{})
				return
			}
			switch r.URL.Query().Get("incomeType") {
			case "TRANSFER":
				base := -25.0 + float64(extraAmount.Load())
				_ = json.NewEncoder(w).Encode([]map[string]any{
					// Prior-day record (before dayStartMs) must be ignored.
					{"incomeType": "TRANSFER", "income": "-100.00", "asset": "USDT", "time": dayStartMs - 1000, "tranId": 100},
					{"incomeType": "TRANSFER", "income": strconv.FormatFloat(base, 'f', 2, 64), "asset": "USDT", "time": dayStartMs + 60_000, "tranId": 101},
				})
			case "INTERNAL_TRANSFER":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"incomeType": "INTERNAL_TRANSFER", "income": "10.00", "asset": "USDT", "time": dayStartMs + 120_000, "tranId": 202},
				})
			case "CROSS_COLLATERAL_TRANSFER":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"incomeType": "CROSS_COLLATERAL_TRANSFER", "income": "-5.00", "asset": "USDT", "time": dayStartMs + 180_000, "tranId": 303},
				})
			default:
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	})

	ft := NewFuturesTrader("test-key", "test-secret", "user-dl1")
	now := dayStart.Add(2 * time.Hour)
	ft.nowFn = func() time.Time { return now }

	// 1. Initial call queries TRANSFER (-25) + INTERNAL_TRANSFER (+10) +
	//    CROSS_COLLATERAL_TRANSFER (-5) = -20.00 (ignoring pre-midnight -100).
	net, err := ft.GetDailyNetTransfer(dayStart)
	if err != nil {
		t.Fatalf("GetDailyNetTransfer initial call failed: %v", err)
	}
	if math.Abs(net-(-20.0)) > 1e-9 {
		t.Fatalf("expected net transfer = -20.0, got %.4f", net)
	}
	firstCalls := incomeCalls.Load()
	if firstCalls != 3 {
		t.Fatalf("expected 3 /fapi/v1/income calls (one per transfer type), got %d", firstCalls)
	}

	// 2. Within 60s TTL (+30s): served from cache with 0 new API calls.
	now = now.Add(30 * time.Second)
	extraAmount.Store(50) // would change result if API were hit
	netCached, err := ft.GetDailyNetTransfer(dayStart)
	if err != nil {
		t.Fatalf("GetDailyNetTransfer cached call failed: %v", err)
	}
	if math.Abs(netCached-(-20.0)) > 1e-9 || incomeCalls.Load() != firstCalls {
		t.Fatalf("expected cached -20.0 with %d API calls, got %.4f with %d calls",
			firstCalls, netCached, incomeCalls.Load())
	}

	// 3. After 60s TTL (+31s more = +61s total) with Income API failing:
	//    falls back to the last cached value (-20.0) for the UTC day.
	now = now.Add(31 * time.Second)
	failIncome.Store(true)
	netFallback, err := ft.GetDailyNetTransfer(dayStart)
	if err != nil {
		t.Fatalf("expected fallback to cached same-day net transfer on API error, got err=%v", err)
	}
	if math.Abs(netFallback-(-20.0)) > 1e-9 {
		t.Fatalf("expected fallback net transfer = -20.0, got %.4f", netFallback)
	}
	if incomeCalls.Load() <= firstCalls {
		t.Fatal("expected expired cache to attempt an API refresh before falling back")
	}

	// 4. API recovers: next call refreshes immediately (since failed refresh did
	//    not advance transferCacheAt) and picks up extraAmount (+50 => net +30).
	failIncome.Store(false)
	netRecovered, err := ft.GetDailyNetTransfer(dayStart)
	if err != nil {
		t.Fatalf("GetDailyNetTransfer after recovery failed: %v", err)
	}
	if math.Abs(netRecovered-30.0) > 1e-9 {
		t.Fatalf("expected refreshed net transfer = +30.0, got %.4f", netRecovered)
	}

	// 5. Next UTC day rollover: previous day's +30.0 cache is NOT reused.
	nextDay := dayStart.Add(24 * time.Hour)
	now = nextDay.Add(10 * time.Minute)
	netNextDay, err := ft.GetDailyNetTransfer(nextDay)
	if err != nil {
		t.Fatalf("GetDailyNetTransfer on next UTC day failed: %v", err)
	}
	if netNextDay != 0 {
		t.Fatalf("expected 0 net transfer on new UTC day, got %.4f", netNextDay)
	}
}
