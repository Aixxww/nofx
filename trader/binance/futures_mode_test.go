package binance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"nofx/hook"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/adshao/go-binance/v2/futures"
)

func withMockBinanceHook(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	hook.RegisterHook(hook.NEW_BINANCE_TRADER, func(args ...any) any {
		c := args[1].(*futures.Client)
		c.BaseURL = srv.URL
		c.HTTPClient = srv.Client()
		return &hook.NewBinanceTraderResult{Client: c}
	})
	t.Cleanup(func() {
		delete(hook.Hooks, hook.NEW_BINANCE_TRADER)
		srv.Close()
	})
	return srv
}

func TestStoppedFuturesTraderMakesZeroPositionModeCallsAtConstruct(t *testing.T) {
	t.Run("construct_makes_zero_positionSide_dual_requests", func(t *testing.T) {
		var timeCalls atomic.Int64
		var dualGetCalls atomic.Int64
		var dualPostCalls atomic.Int64

		withMockBinanceHook(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/time":
				timeCalls.Add(1)
				_, _ = w.Write([]byte(`{"serverTime":1765735200000}`))
			case "/fapi/v1/positionSide/dual":
				if r.Method == http.MethodGet {
					dualGetCalls.Add(1)
				} else {
					dualPostCalls.Add(1)
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":-1000,"msg":"unexpected call during stopped construction"}`))
			default:
				t.Errorf("unexpected endpoint during construction: %s %s", r.Method, r.URL.Path)
			}
		})

		ft := NewFuturesTraderWithTestnet("test-api-key", "test-secret-key", "user-stopped", false)
		if ft == nil {
			t.Fatal("expected non-nil FuturesTrader")
		}
		if timeCalls.Load() != 1 {
			t.Fatalf("expected 1 /fapi/v1/time sync call at construction, got %d", timeCalls.Load())
		}
		if dualGetCalls.Load() != 0 || dualPostCalls.Load() != 0 {
			t.Fatalf("expected 0 /fapi/v1/positionSide/dual calls at construction, got GET=%d POST=%d",
				dualGetCalls.Load(), dualPostCalls.Load())
		}
	})

	t.Run("EnsureHedgeMode_already_dual_makes_zero_POST", func(t *testing.T) {
		var dualGetCalls atomic.Int64
		var dualPostCalls atomic.Int64

		withMockBinanceHook(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/time":
				_, _ = w.Write([]byte(`{"serverTime":1765735200000}`))
			case "/fapi/v1/positionSide/dual":
				if r.Method == http.MethodGet {
					dualGetCalls.Add(1)
					_, _ = w.Write([]byte(`{"dualSidePosition":true}`))
					return
				}
				dualPostCalls.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-4059,"msg":"should not POST when already in Hedge Mode"}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{})
			}
		})

		ft := NewFuturesTrader("test-api-key", "test-secret-key", "user-1")
		if err := ft.EnsureHedgeMode(); err != nil {
			t.Fatalf("EnsureHedgeMode returned unexpected error: %v", err)
		}
		if dualGetCalls.Load() != 1 || dualPostCalls.Load() != 0 {
			t.Fatalf("expected GET=1 POST=0 when dualSidePosition==true, got GET=%d POST=%d",
				dualGetCalls.Load(), dualPostCalls.Load())
		}
	})

	t.Run("EnsureHedgeMode_one_way_switches_via_POST_and_handles_no_need_to_change", func(t *testing.T) {
		var mu sync.Mutex
		var postDualValues []string
		returnNoNeed := false

		withMockBinanceHook(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/time":
				_, _ = w.Write([]byte(`{"serverTime":1765735200000}`))
			case "/fapi/v1/positionSide/dual":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"dualSidePosition":false}`))
					return
				}
				_ = r.ParseForm()
				mu.Lock()
				postDualValues = append(postDualValues, r.Form.Get("dualSidePosition"))
				noNeed := returnNoNeed
				mu.Unlock()
				if noNeed {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":-4059,"msg":"No need to change position side."}`))
					return
				}
				_, _ = w.Write([]byte(`{"code":200,"msg":"success"}`))
			}
		})

		ft := NewFuturesTrader("test-api-key", "test-secret-key", "user-1")
		if err := ft.EnsureHedgeMode(); err != nil {
			t.Fatalf("EnsureHedgeMode failed to switch One-Way -> Hedge Mode: %v", err)
		}

		mu.Lock()
		returnNoNeed = true
		mu.Unlock()
		if err := ft.EnsureHedgeMode(); err != nil {
			t.Fatalf("EnsureHedgeMode should treat -4059 No need to change as nil, got: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(postDualValues) != 2 || strings.ToLower(postDualValues[0]) != "true" {
			t.Fatalf("expected 2 POST calls with dualSidePosition=true, got %v", postDualValues)
		}
	})

	t.Run("EnsureHedgeMode_fails_closed_when_switch_rejected", func(t *testing.T) {
		withMockBinanceHook(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/time":
				_, _ = w.Write([]byte(`{"serverTime":1765735200000}`))
			case "/fapi/v1/positionSide/dual":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"dualSidePosition":false}`))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-4068,"msg":"Position side cannot be changed if there exists open orders."}`))
			}
		})

		ft := NewFuturesTrader("test-api-key", "test-secret-key", "user-1")
		err := ft.EnsureHedgeMode()
		if err == nil {
			t.Fatal("expected EnsureHedgeMode to fail closed when Binance rejects mode switch")
		}
		if !strings.Contains(err.Error(), "-4068") && !strings.Contains(err.Error(), "open orders") {
			t.Fatalf("expected upstream -4068 context in error, got: %v", err)
		}
	})
}
