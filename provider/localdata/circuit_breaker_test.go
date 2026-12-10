package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nofx/market/binancegate"
	"nofx/store"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCircuitBreakerAbortsImmediatelyInPoolAndDecoupledModes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       FlowUniverseMode
		statusCode int
	}{
		{"pool_429", FlowUniverseModePool, http.StatusTooManyRequests},
		{"pool_418", FlowUniverseModePool, http.StatusTeapot},
		{"decoupled_429", FlowUniverseModeDecoupled, http.StatusTooManyRequests},
		{"decoupled_418", FlowUniverseModeDecoupled, http.StatusTeapot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var binanceHits atomic.Int32
			binSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := binanceHits.Add(1)
				if n == 2 {
					// Trip on the 2nd HTTP call (2nd leg of the 1st symbol).
					w.Header().Set("X-MBX-USED-WEIGHT-1M", "1100")
					w.WriteHeader(tc.statusCode)
					fmt.Fprint(w, `{"code":-1003,"msg":"rate limit / ban"}`)
					return
				}
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, `[]`)
			}))
			t.Cleanup(binSrv.Close)

			okxSrv := dynamicOKX(t)
			dbPath := filepath.Join(t.TempDir(), "cb.db")
			st, err := store.New(dbPath)
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			defer st.Close()
			mds := st.MarketData()

			now := time.Now().UTC()
			_ = mds.SavePool([]store.AI500PoolEntry{
				{ComputedAt: now, Symbol: "BTCUSDT", Rank: 1, Score: 95},
				{ComputedAt: now, Symbol: "ETHUSDT", Rank: 2, Score: 90},
				{ComputedAt: now, Symbol: "SOLUSDT", Rank: 3, Score: 85},
			})
			var snaps []store.MarketSnapshot
			for i := 0; i < 85; i++ {
				snaps = append(snaps, store.MarketSnapshot{
					CapturedAt:  now,
					Symbol:      fmt.Sprintf("COIN%03dUSDT", i),
					LastPrice:   10,
					QuoteVolume: 25_000_000,
				})
			}
			_ = mds.SaveSnapshots(snaps)

			cfg := DefaultServiceConfig
			cfg.UniverseMode = tc.mode
			svc := NewService(mds, cfg)
			svc.fetcher = testFetcher(binSrv.URL)
			svc.okx = testOKXClient(okxSrv.URL)

			err = svc.RefreshFlowOnce(context.Background())
			if !binancegate.IsCooldown(err) {
				t.Fatalf("expected CooldownError from RefreshFlowOnce, got %v", err)
			}
			if got := binanceHits.Load(); got != 2 {
				t.Fatalf("expected immediate abort on 2nd call (0 follow-on legs/symbols), got %d calls", got)
			}

			// A follow-up cycle while cooldown is active must issue ZERO Binance calls.
			err2 := svc.RefreshFlowOnce(context.Background())
			if !binancegate.IsCooldown(err2) {
				t.Fatalf("expected active cooldown on follow-up cycle, got %v", err2)
			}
			if got := binanceHits.Load(); got != 2 {
				t.Fatalf("expected 0 calls during active cooldown, total calls = %d", got)
			}
		})
	}
}

func TestWeightHeaderClampsAlignedSnapshotOILimitTo80(t *testing.T) {
	var oiCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/fapi/v1/exchangeInfo", func(w http.ResponseWriter, r *http.Request) {
		// Emit X-MBX-USED-WEIGHT-1M = 1700 (>= 1600 clamp threshold).
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "1700")
		var b strings.Builder
		b.WriteString(`{"symbols":[`)
		for i := 0; i < 120; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"symbol":"SYM%03dUSDT","status":"TRADING","contractType":"PERPETUAL","quoteAsset":"USDT"}`, i)
		}
		b.WriteString(`]}`)
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/fapi/v1/ticker/24hr", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteByte('[')
		for i := 0; i < 120; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"symbol":"SYM%03dUSDT","lastPrice":"10","priceChangePercent":"1","quoteVolume":"20000000","volume":"2000000","highPrice":"11","lowPrice":"9"}`, i)
		}
		b.WriteByte(']')
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/fapi/v1/premiumIndex", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/fapi/v1/openInterest", func(w http.ResponseWriter, r *http.Request) {
		oiCalls.Add(1)
		fmt.Fprintf(w, `{"symbol":%q,"openInterest":"1000"}`, r.URL.Query().Get("symbol"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	f := testFetcher(srv.URL)
	f.SetOICandidateLimit(120) // as if FLOW_ALIGN_SNAPSHOT_OI=true raised limit to 120

	snaps, err := f.FetchUniverse(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("FetchUniverse: %v", err)
	}
	if len(snaps) != 120 {
		t.Fatalf("snapshots = %d, want 120", len(snaps))
	}
	// Weight=1700 must clamp OI sampling back from 120 down to 80 (§4.4 #1, §6.4).
	if got := oiCalls.Load(); got != 80 {
		t.Fatalf("OI calls under weight=1700 = %d, want clamped 80", got)
	}
}
