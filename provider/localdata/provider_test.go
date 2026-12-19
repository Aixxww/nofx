package localdata

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"nofx/store"
)

func approxEq(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// fakeRepo is an in-memory Repository with the same batch semantics as
// store.MarketDataStore: batches ascend by CapturedAt.
type fakeRepo struct {
	batches [][]store.MarketSnapshot
	pool    []store.AI500PoolEntry
	flow    []store.FlowStatsSnapshot
}

func (f *fakeRepo) FlowStatsSince(exchange, symbol string, since time.Time) ([]store.FlowStatsSnapshot, error) {
	var out []store.FlowStatsSnapshot
	for _, r := range f.flow {
		if r.Exchange == exchange && r.Symbol == symbol && r.Ts >= since.Unix() {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeRepo) FlowStatsWindowBatch(exchange string, symbols []string, since, until time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	want := make(map[string]bool, len(symbols))
	for _, s := range symbols {
		want[s] = true
	}
	out := make(map[string][]store.FlowStatsSnapshot, len(symbols))
	sinceUnix, untilUnix := since.Unix(), until.Unix()
	for _, r := range f.flow {
		if r.Exchange == exchange && want[r.Symbol] && r.Ts >= sinceUnix && r.Ts <= untilUnix {
			out[r.Symbol] = append(out[r.Symbol], r)
		}
	}
	for sym := range out {
		rows := out[sym]
		sort.Slice(rows, func(i, j int) bool { return rows[i].Ts < rows[j].Ts })
		out[sym] = rows
	}
	return out, nil
}

func (f *fakeRepo) LatestSnapshots() ([]store.MarketSnapshot, error) {
	if len(f.batches) == 0 {
		return nil, nil
	}
	return f.batches[len(f.batches)-1], nil
}

func (f *fakeRepo) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
	var best []store.MarketSnapshot
	for _, b := range f.batches {
		if len(b) > 0 && !b[0].CapturedAt.After(t) {
			best = b
		}
	}
	if best == nil && len(f.batches) > 0 {
		return f.batches[0], nil
	}
	return best, nil
}

func (f *fakeRepo) LatestPool() ([]store.AI500PoolEntry, error) { return f.pool, nil }

var testT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func batchRow(at time.Time, symbol string, price, changePct, oi float64) store.MarketSnapshot {
	row := store.MarketSnapshot{
		CapturedAt: at, Symbol: symbol, LastPrice: price, PriceChangePct: changePct,
		QuoteVolume: 100_000_000, HighPrice: price * 1.02, LowPrice: price * 0.98,
	}
	if oi > 0 {
		v := oi
		row.OpenInterest = &v
		val := oi * price
		row.OpenInterestVal = &val
	}
	return row
}

func twoBatchRepo() *fakeRepo {
	t0 := testT0
	t1 := testT0.Add(time.Hour)
	return &fakeRepo{batches: [][]store.MarketSnapshot{
		{batchRow(t0, "BTCUSDT", 100, 1.0, 1000), batchRow(t0, "ETHUSDT", 50, 0.5, 5000), batchRow(t0, "SOLUSDT", 20, 0.0, 2000)},
		{batchRow(t1, "BTCUSDT", 110, 2.5, 1200), batchRow(t1, "ETHUSDT", 45, -1.0, 4000), batchRow(t1, "SOLUSDT", 20, 0.5, 2000)},
	}}
}

func TestProviderAI500Board(t *testing.T) {
	repo := &fakeRepo{pool: []store.AI500PoolEntry{
		{ComputedAt: testT0, Symbol: "BTCUSDT", Rank: 1, Score: 91.5, StartTime: testT0.Unix(), StartPrice: 100, LastScore: 90, MaxScore: 92, MaxPrice: 111, IncreasePct: 10},
		{ComputedAt: testT0, Symbol: "ETHUSDT", Rank: 2, Score: 80, StartTime: testT0.Unix(), StartPrice: 50, LastScore: 81, MaxScore: 81, MaxPrice: 51, IncreasePct: -2},
	}}
	p := NewProvider(repo)

	coins, err := p.GetAI500List()
	if err != nil || len(coins) != 2 {
		t.Fatalf("GetAI500List: coins=%d err=%v", len(coins), err)
	}
	if coins[0].Pair != "BTCUSDT" || coins[0].Score != 91.5 || coins[0].IncreasePercent != 10 || !coins[0].IsAvailable {
		t.Fatalf("coin mapping wrong: %+v", coins[0])
	}

	top, err := p.GetTopRatedCoins(1)
	if err != nil || len(top) != 1 || top[0] != "BTCUSDT" {
		t.Fatalf("GetTopRatedCoins(1) = %v err=%v", top, err)
	}
	all, err := p.GetAvailableCoins()
	if err != nil || len(all) != 2 {
		t.Fatalf("GetAvailableCoins = %v err=%v", all, err)
	}
	if at, ok := p.PoolComputedAt(); !ok || !at.Equal(testT0) {
		t.Fatalf("PoolComputedAt = %v %v", at, ok)
	}
}

func TestProviderUninitializedServesEmpty(t *testing.T) {
	p := NewProvider(nil)
	coins, err := p.GetAI500List()
	if err != nil || len(coins) != 0 {
		t.Fatalf("nil repo board: coins=%d err=%v", len(coins), err)
	}
	if _, err := p.GetOIRanking("1h", 10); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("nil repo OI ranking err = %v, want ErrNoSnapshot", err)
	}
}

func TestProviderOIRanking(t *testing.T) {
	p := NewProvider(twoBatchRepo())
	data, err := p.GetOIRanking("1h", 10)
	if err != nil {
		t.Fatalf("GetOIRanking: %v", err)
	}
	if len(data.TopPositions) == 0 || data.TopPositions[0].Symbol != "BTCUSDT" {
		t.Fatalf("top OI = %+v", data.TopPositions)
	}
	top := data.TopPositions[0]
	if !approxEq(top.OIDeltaPercent, 20) || !approxEq(top.OIDeltaValue, 200*110) || !approxEq(top.PriceDeltaPercent, 10) {
		t.Fatalf("BTC OI deltas wrong: %+v", top)
	}
	if len(data.LowPositions) == 0 || data.LowPositions[0].Symbol != "ETHUSDT" || !approxEq(data.LowPositions[0].OIDeltaPercent, -20) {
		t.Fatalf("low OI = %+v", data.LowPositions)
	}

	topSymbols, err := p.GetOITopSymbols()
	if err != nil || len(topSymbols) == 0 || topSymbols[0] != "BTCUSDT" {
		t.Fatalf("GetOITopSymbols = %v err=%v", topSymbols, err)
	}
}

func TestProviderOIRankingNeedsHistory(t *testing.T) {
	repo := &fakeRepo{batches: [][]store.MarketSnapshot{
		{batchRow(testT0, "BTCUSDT", 100, 1.0, 1000)},
	}}
	p := NewProvider(repo)
	if _, err := p.GetOIRanking("1h", 10); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("single batch OI ranking err = %v, want ErrNoSnapshot", err)
	}
}

func TestProviderPriceRanking(t *testing.T) {
	p := NewProvider(twoBatchRepo())
	data, err := p.GetPriceRanking("1h,24h", 10)
	if err != nil {
		t.Fatalf("GetPriceRanking: %v", err)
	}
	h1 := data.Durations["1h"]
	if h1 == nil || len(h1.Top) == 0 || h1.Top[0].Symbol != "BTC" || !approxEq(h1.Top[0].PriceDelta, 0.10) {
		t.Fatalf("1h ranking wrong: %+v", h1)
	}
	if len(h1.Low) == 0 || h1.Low[0].Symbol != "ETH" || !approxEq(h1.Low[0].PriceDelta, -0.10) {
		t.Fatalf("1h losers wrong: %+v", h1.Low)
	}
	d24 := data.Durations["24h"]
	if d24 == nil || len(d24.Top) == 0 || d24.Top[0].Symbol != "BTC" || !approxEq(d24.Top[0].PriceDelta, 0.025) {
		t.Fatalf("24h ranking wrong: %+v", d24)
	}
}

func TestProviderCoinData(t *testing.T) {
	p := NewProvider(twoBatchRepo())
	data, err := p.GetCoinData("BTC", "netflow,oi,price")
	if err != nil {
		t.Fatalf("GetCoinData: %v", err)
	}
	if data.Symbol != "BTCUSDT" || data.Price != 110 {
		t.Fatalf("coin identity wrong: %+v", data)
	}
	if !approxEq(data.PriceChange["24h"], 0.025) || !approxEq(data.PriceChange["1h"], 0.10) {
		t.Fatalf("price changes wrong: %+v", data.PriceChange)
	}
	oi := data.OI["binance"]
	if oi == nil || oi.CurrentOI != 1200 {
		t.Fatalf("OI wrong: %+v", data.OI)
	}
	if oi.Delta["1h"] == nil || !approxEq(oi.Delta["1h"].OIDeltaPercent, 20) {
		t.Fatalf("OI delta wrong: %+v", oi.Delta)
	}
	if data.Netflow != nil {
		t.Fatalf("netflow must stay nil locally: %+v", data.Netflow)
	}
	if _, err := p.GetCoinData("NOPE", "oi,price"); err == nil {
		t.Fatal("unknown symbol must error")
	}
}

func TestProviderNetFlowUnavailable(t *testing.T) {
	p := NewProvider(twoBatchRepo())
	if _, err := p.GetNetFlowRanking("1h", 10); !errors.Is(err, ErrNetFlowUnavailable) {
		t.Fatalf("netflow err = %v, want ErrNetFlowUnavailable", err)
	}
}

type countingRepository struct {
	inner                Repository
	latestSnapshotsCalls atomic.Int64
	snapshotsNearCalls   atomic.Int64
	latestPoolCalls      atomic.Int64
	flowStatsSinceCalls  atomic.Int64
	flowWindowBatchCalls atomic.Int64
}

func (c *countingRepository) LatestSnapshots() ([]store.MarketSnapshot, error) {
	c.latestSnapshotsCalls.Add(1)
	return c.inner.LatestSnapshots()
}

func (c *countingRepository) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
	c.snapshotsNearCalls.Add(1)
	return c.inner.SnapshotsNear(t)
}

func (c *countingRepository) LatestPool() ([]store.AI500PoolEntry, error) {
	c.latestPoolCalls.Add(1)
	return c.inner.LatestPool()
}

func (c *countingRepository) FlowStatsSince(exchange, symbol string, since time.Time) ([]store.FlowStatsSnapshot, error) {
	c.flowStatsSinceCalls.Add(1)
	return c.inner.FlowStatsSince(exchange, symbol, since)
}

func (c *countingRepository) FlowStatsWindowBatch(exchange string, symbols []string, since, until time.Time) (map[string][]store.FlowStatsSnapshot, error) {
	c.flowWindowBatchCalls.Add(1)
	return c.inner.FlowStatsWindowBatch(exchange, symbols, since, until)
}

func TestGetCoinDataBatchMatchesSingleSymbolOutputInConstantQueries(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "batch.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	mds := st.MarketData()

	now := time.Now().UTC().Truncate(5 * time.Minute)
	t4h := now.Add(-4 * time.Hour)
	t1h := now.Add(-time.Hour)

	const numSymbols = 10
	querySyms := make([]string, 0, numSymbols+2)
	var b4h, b1h, bCur []store.MarketSnapshot
	var flowRows []store.FlowStatsSnapshot

	for i := 0; i < numSymbols; i++ {
		sym := fmt.Sprintf("COIN%02dUSDT", i)
		if i%2 == 0 {
			querySyms = append(querySyms, fmt.Sprintf("COIN%02d", i))
		} else {
			querySyms = append(querySyms, sym)
		}
		b4h = append(b4h, batchRow(t4h, sym, 80+float64(i), 1.0, 1000+float64(i)*10))
		b1h = append(b1h, batchRow(t1h, sym, 95+float64(i), 2.0, 1100+float64(i)*10))
		bCur = append(bCur, batchRow(now, sym, 100+float64(i), 3.0+float64(i)*0.5, 1200+float64(i)*15))

		for j := 0; j < 7; j++ {
			nf := 100.0 + float64(i*10+j)
			cvd := float64(j+1) * nf
			ts := now.Add(time.Duration(j-6) * 5 * time.Minute).Unix()
			r := store.FlowStatsSnapshot{
				Exchange:     "binance",
				Symbol:       sym,
				Ts:           ts,
				NetFlowQuote: &nf,
				CVDQuote:     &cvd,
			}
			if j == 6 {
				gls := 1.2 + float64(i)*0.05
				bVol := 500_000.0 + float64(i)*1000
				complete := true
				r.GlobalLSAccount = &gls
				r.BucketQuoteVolume = &bVol
				r.BucketComplete = &complete
				r.BucketSource = "aggtrade_ws"
			}
			flowRows = append(flowRows, r)
		}
		okxGLS := 1.3 + float64(i)*0.03
		flowRows = append(flowRows, store.FlowStatsSnapshot{
			Exchange:        "okx",
			Symbol:          sym,
			Ts:              now.Unix(),
			GlobalLSAccount: &okxGLS,
		})
	}
	querySyms = append(querySyms, "NOPEUSDT", "COIN00USDT") // unknown + duplicate

	for _, batch := range [][]store.MarketSnapshot{b4h, b1h, bCur} {
		if err := mds.SaveSnapshots(batch); err != nil {
			t.Fatalf("SaveSnapshots: %v", err)
		}
	}
	if err := mds.SaveFlowStats(flowRows, append(append(append([]string{}, store.FlowStatsOfficialColumns...), store.FlowStatsComputedColumns...), store.FlowStatsBucketColumns...)); err != nil {
		t.Fatalf("SaveFlowStats: %v", err)
	}

	cRepo := &countingRepository{inner: mds}
	p := NewProvider(cRepo)
	p.nowFunc = func() time.Time { return now }

	gotBatch := p.GetCoinDataBatch(querySyms, "oi,price")
	if len(gotBatch) != numSymbols {
		t.Fatalf("batch len = %d, want %d", len(gotBatch), numSymbols)
	}

	if gotLatest := cRepo.latestSnapshotsCalls.Load(); gotLatest != 1 {
		t.Fatalf("LatestSnapshots calls = %d, want 1", gotLatest)
	}
	if gotNear := cRepo.snapshotsNearCalls.Load(); gotNear != 2 {
		t.Fatalf("SnapshotsNear calls = %d, want 2 (-1h and -4h)", gotNear)
	}
	if gotSince := cRepo.flowStatsSinceCalls.Load(); gotSince != 0 {
		t.Fatalf("FlowStatsSince calls = %d, want 0 (must use FlowStatsWindowBatch)", gotSince)
	}
	if gotBatchFlow := cRepo.flowWindowBatchCalls.Load(); gotBatchFlow != 2 {
		t.Fatalf("FlowStatsWindowBatch calls = %d, want 2 (binance + okx)", gotBatchFlow)
	}

	for i := 0; i < numSymbols; i++ {
		pair := fmt.Sprintf("COIN%02dUSDT", i)
		single, err := p.GetCoinData(pair, "oi,price")
		if err != nil {
			t.Fatalf("GetCoinData(%s): %v", pair, err)
		}
		if !reflect.DeepEqual(gotBatch[pair], single) {
			t.Fatalf("GetCoinDataBatch[%s] != GetCoinData(%s):\nbatch:  %+v\nsingle: %+v", pair, pair, gotBatch[pair], single)
		}
	}
}
