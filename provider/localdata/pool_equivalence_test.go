package localdata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nofx/store"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

// TestPoolModeEquivalenceAgainstBaselinePlan verifies the hard boundary:
// when FLOW_UNIVERSE_MODE is unset or =pool, the symbol set subscribed on WS,
// the exact ordered Binance & OKX HTTP request plan (paths + query parameters),
// and the persisted flow_stats_snapshots rows match baseline d0357cb4 even when
// market_snapshots contains extra $50M+ symbols that FlowUniverse would admit.
func TestPoolModeEquivalenceAgainstBaselinePlan(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := base.Add(12 * time.Minute) // 00:00 and 00:05 closed; 00:10 still open

	for _, envVal := range []string{"", "pool"} {
		t.Run("env_"+envVal, func(t *testing.T) {
			t.Setenv("FLOW_UNIVERSE_MODE", envVal)

			var (
				mu          sync.Mutex
				binanceReqs []string
				okxReqs     []string
			)

			binSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				binanceReqs = append(binanceReqs, r.URL.RequestURI())
				mu.Unlock()
				sym := r.URL.Query().Get("symbol")
				switch r.URL.Path {
				case "/futures/data/openInterestHist":
					fmt.Fprintf(w, `[{"symbol":%q,"sumOpenInterest":"100","sumOpenInterestValue":"10000","timestamp":%d}]`, sym, base.UnixMilli())
				case "/futures/data/globalLongShortAccountRatio",
					"/futures/data/topLongShortAccountRatio",
					"/futures/data/topLongShortPositionRatio":
					fmt.Fprintf(w, `[{"symbol":%q,"longShortRatio":"1.25","timestamp":%d}]`, sym, base.UnixMilli())
				case "/futures/data/takerlongshortRatio":
					fmt.Fprintf(w, `[{"symbol":%q,"buySellRatio":"1.10","buyVol":"55","sellVol":"50","timestamp":%d}]`, sym, base.UnixMilli())
				case "/fapi/v1/klines":
					fmt.Fprintf(w, `[[%d,"100","101","99","100","10",%d,"1000",10,"7","700","0"]]`,
						base.UnixMilli(), base.Add(5*time.Minute).UnixMilli()-1)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(binSrv.Close)

			okxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				okxReqs = append(okxReqs, r.URL.RequestURI())
				mu.Unlock()
				if r.URL.Path == "/api/v5/rubik/stat/taker-volume-contract" {
					fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%d","40","60"]]}`, base.UnixMilli())
					return
				}
				if r.URL.Path == "/api/v5/rubik/stat/contracts/open-interest-history" {
					fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%d","90","9000"]]}`, base.UnixMilli())
					return
				}
				fmt.Fprintf(w, `{"code":"0","msg":"","data":[["%d","1.30"]]}`, base.UnixMilli())
			}))
			t.Cleanup(okxSrv.Close)

			st, err := store.New(filepath.Join(t.TempDir(), "equiv.db"))
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			defer st.Close()
			mds := st.MarketData()

			// Pool fixture (unsorted rank order -> baseline sorts symbols alphabetically: BTCUSDT, SOLUSDT).
			if err := mds.SavePool([]store.AI500PoolEntry{
				{ComputedAt: now, Symbol: "SOLUSDT", Rank: 1, Score: 95},
				{ComputedAt: now, Symbol: "BTCUSDT", Rank: 2, Score: 90},
			}); err != nil {
				t.Fatalf("SavePool: %v", err)
			}
			// Seed 100 high-liquidity $50M non-pool symbols into market_snapshots — pool mode MUST ignore them!
			var snaps []store.MarketSnapshot
			for i := 0; i < 100; i++ {
				snaps = append(snaps, store.MarketSnapshot{
					CapturedAt:  now,
					Symbol:      fmt.Sprintf("EXTRA%03dUSDT", i),
					LastPrice:   10,
					QuoteVolume: 50_000_000,
				})
			}
			if err := mds.SaveSnapshots(snaps); err != nil {
				t.Fatalf("SaveSnapshots: %v", err)
			}

			cfg := ServiceConfigFromEnv()
			if cfg.UniverseMode != FlowUniverseModePool {
				t.Fatalf("ServiceConfigFromEnv mode = %q, want pool", cfg.UniverseMode)
			}
			if cfg.Retention != 14*24*time.Hour || cfg.HourlyArchiveEnabled || cfg.AlignSnapshotOI {
				t.Fatalf("unexpected default flags: %+v", cfg)
			}

			svc := NewService(mds, cfg)
			svc.fetcher = testFetcher(binSrv.URL)
			svc.okx = testOKXClient(okxSrv.URL)

			if err := svc.RefreshFlowOnce(context.Background()); err != nil {
				t.Fatalf("RefreshFlowOnce: %v", err)
			}

			// 1. Exact WS subscribed symbol set.
			wantSyms := []string{"BTCUSDT", "SOLUSDT"}
			if gotSyms := svc.collector.currentSymbols(); !reflect.DeepEqual(gotSyms, wantSyms) {
				t.Fatalf("WS symbols = %v, want %v", gotSyms, wantSyms)
			}

			// 2. Exact ordered Binance request plan (limit=12 on 5-pack, limit=13 on klines, serial per symbol).
			var wantBinanceReqs []string
			for _, sym := range wantSyms {
				wantBinanceReqs = append(wantBinanceReqs,
					fmt.Sprintf("/futures/data/openInterestHist?symbol=%s&period=5m&limit=12", sym),
					fmt.Sprintf("/futures/data/globalLongShortAccountRatio?symbol=%s&period=5m&limit=12", sym),
					fmt.Sprintf("/futures/data/topLongShortAccountRatio?symbol=%s&period=5m&limit=12", sym),
					fmt.Sprintf("/futures/data/topLongShortPositionRatio?symbol=%s&period=5m&limit=12", sym),
					fmt.Sprintf("/futures/data/takerlongshortRatio?symbol=%s&period=5m&limit=12", sym),
					fmt.Sprintf("/fapi/v1/klines?symbol=%s&interval=5m&limit=13", sym),
				)
			}
			if !reflect.DeepEqual(binanceReqs, wantBinanceReqs) {
				t.Fatalf("Binance request plan mismatch:\ngot:  %v\nwant: %v", binanceReqs, wantBinanceReqs)
			}

			// 3. Exact ordered OKX request plan (5 Rubik endpoints per pool symbol, no &limit= alteration).
			var wantOKXReqs []string
			for _, inst := range []string{"BTC-USDT-SWAP", "SOL-USDT-SWAP"} {
				wantOKXReqs = append(wantOKXReqs,
					"/api/v5/rubik/stat/taker-volume-contract?instId="+inst+"&period=5m",
					"/api/v5/rubik/stat/contracts/long-short-account-ratio-contract?instId="+inst+"&period=5m",
					"/api/v5/rubik/stat/contracts/long-short-account-ratio-contract-top-trader?instId="+inst+"&period=5m",
					"/api/v5/rubik/stat/contracts/long-short-position-ratio-contract-top-trader?instId="+inst+"&period=5m",
					"/api/v5/rubik/stat/contracts/open-interest-history?instId="+inst+"&period=5m",
				)
			}
			if !reflect.DeepEqual(okxReqs, wantOKXReqs) {
				t.Fatalf("OKX request plan mismatch:\ngot:  %v\nwant: %v", okxReqs, wantOKXReqs)
			}

			// 4. Exact rows written: only BTCUSDT and SOLUSDT exist in flow_stats_snapshots (0 EXTRA* rows, 0 fake 0-trade WS rows).
			var totalRows int64
			if err := st.GormDB().Model(&store.FlowStatsSnapshot{}).Count(&totalRows).Error; err != nil {
				t.Fatalf("count rows: %v", err)
			}
			if totalRows != 4 { // 2 binance + 2 okx
				t.Fatalf("total flow_stats_snapshots rows = %d, want 4", totalRows)
			}
		})
	}
}
