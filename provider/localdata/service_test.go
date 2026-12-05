package localdata

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"nofx/store"
)

// fakeServiceStore is an in-memory ServiceStore with real batch semantics.
type fakeServiceStore struct {
	batches [][]store.MarketSnapshot
	pools   [][]store.AI500PoolEntry
	pruned  int
	flow    map[string]*store.FlowStatsSnapshot // key: exchange|symbol|ts
}

// SaveFlowStats mirrors the real store's column-scoped upsert: only the
// named column groups are copied onto the merged row.
func (f *fakeServiceStore) SaveFlowStats(rows []store.FlowStatsSnapshot, updateColumns []string) error {
	if f.flow == nil {
		f.flow = make(map[string]*store.FlowStatsSnapshot)
	}
	cols := make(map[string]bool, len(updateColumns))
	for _, c := range updateColumns {
		cols[c] = true
	}
	for _, row := range rows {
		key := row.Exchange + "|" + row.Symbol + "|" + fmt.Sprint(row.Ts)
		cur, ok := f.flow[key]
		if !ok {
			cp := row
			f.flow[key] = &cp
			continue
		}
		if cols["open_interest"] {
			cur.OpenInterest, cur.OpenInterestValue = row.OpenInterest, row.OpenInterestValue
		}
		if cols["global_ls_account"] {
			cur.GlobalLSAccount = row.GlobalLSAccount
		}
		if cols["top_ls_account"] {
			cur.TopLSAccount = row.TopLSAccount
		}
		if cols["top_ls_position"] {
			cur.TopLSPosition = row.TopLSPosition
		}
		if cols["taker_ls_ratio"] {
			cur.TakerLSRatio, cur.TakerBuyVol, cur.TakerSellVol = row.TakerLSRatio, row.TakerBuyVol, row.TakerSellVol
		}
		if cols["net_flow_quote"] {
			cur.NetFlowQuote = row.NetFlowQuote
		}
		if cols["cvd_quote"] {
			cur.CVDQuote = row.CVDQuote
		}
		if cols["bucket_quote_volume"] {
			cur.BucketQuoteVolume, cur.BucketTakerBuyQuote = row.BucketQuoteVolume, row.BucketTakerBuyQuote
			cur.BucketNetSmall, cur.BucketNetMid, cur.BucketNetLarge = row.BucketNetSmall, row.BucketNetMid, row.BucketNetLarge
			cur.BucketComplete, cur.BucketSource = row.BucketComplete, row.BucketSource
		}
	}
	return nil
}

func (f *fakeServiceStore) FlowCVDAnchor(exchange, symbol string, before time.Time) (float64, bool, error) {
	var best *store.FlowStatsSnapshot
	for _, r := range f.flow {
		if r.Exchange == exchange && r.Symbol == symbol && r.CVDQuote != nil && r.Ts < before.Unix() {
			if best == nil || r.Ts > best.Ts {
				best = r
			}
		}
	}
	if best == nil {
		return 0, false, nil
	}
	return *best.CVDQuote, true, nil
}

// flowRows returns the merged flow rows for assertions, ts ascending.
func (f *fakeServiceStore) flowRows(exchange, symbol string) []store.FlowStatsSnapshot {
	var out []store.FlowStatsSnapshot
	for _, r := range f.flow {
		if r.Exchange == exchange && r.Symbol == symbol {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts < out[j].Ts })
	return out
}

func (f *fakeServiceStore) SaveSnapshots(rows []store.MarketSnapshot) error {
	cp := make([]store.MarketSnapshot, len(rows))
	copy(cp, rows)
	f.batches = append(f.batches, cp)
	return nil
}

func (f *fakeServiceStore) LatestSnapshots() ([]store.MarketSnapshot, error) {
	if len(f.batches) == 0 {
		return nil, nil
	}
	return f.batches[len(f.batches)-1], nil
}

func (f *fakeServiceStore) SnapshotsNear(t time.Time) ([]store.MarketSnapshot, error) {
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

func (f *fakeServiceStore) LatestPool() ([]store.AI500PoolEntry, error) {
	if len(f.pools) == 0 {
		return nil, nil
	}
	return f.pools[len(f.pools)-1], nil
}

func (f *fakeServiceStore) SavePool(entries []store.AI500PoolEntry) error {
	cp := make([]store.AI500PoolEntry, len(entries))
	copy(cp, entries)
	f.pools = append(f.pools, cp)
	return nil
}

func (f *fakeServiceStore) PruneMarketData(before time.Time) error {
	f.pruned++
	return nil
}

func TestServiceRefreshOnceBuildsBoard(t *testing.T) {
	srv := fixtureBinance(t)
	st := &fakeServiceStore{}
	svc := NewService(st, DefaultServiceConfig)
	svc.fetcher = testFetcher(srv.URL)

	if err := svc.RefreshOnce(context.Background()); err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if len(st.batches) != 1 || len(st.batches[0]) != 3 {
		t.Fatalf("snapshot batches = %+v", st.batches)
	}
	if len(st.pools) != 1 || len(st.pools[0]) != 3 {
		t.Fatalf("pools = %+v", st.pools)
	}
	pool := st.pools[0]
	// Board order follows the fixture: SOL has the best momentum, BTC the
	// deepest liquidity, ETH negative momentum. Ranks must be 1..3 in
	// score order with tenure fields initialized from the first sighting.
	for i, e := range pool {
		if e.Rank != i+1 {
			t.Fatalf("rank mismatch at %d: %+v", i, pool)
		}
		if e.StartTime == 0 || e.StartPrice == 0 || e.MaxScore != e.Score {
			t.Fatalf("tenure fields not initialized: %+v", e)
		}
		if i > 0 && pool[i-1].Score < e.Score {
			t.Fatalf("pool not sorted by score: %+v", pool)
		}
	}

	// Second refresh against the same fixture: tenure carries forward —
	// StartTime/StartPrice are preserved for symbols still on the board.
	firstStart := map[string]int64{}
	for _, e := range pool {
		firstStart[e.Symbol] = e.StartTime
	}
	if err := svc.RefreshOnce(context.Background()); err != nil {
		t.Fatalf("second RefreshOnce: %v", err)
	}
	pool2 := st.pools[1]
	for _, e := range pool2 {
		if e.StartTime != firstStart[e.Symbol] {
			t.Fatalf("start time not carried for %s: %d vs %d", e.Symbol, e.StartTime, firstStart[e.Symbol])
		}
		if e.LastScore == 0 {
			t.Fatalf("last score not carried for %s: %+v", e.Symbol, e)
		}
	}
}

func TestServiceRefreshFailureKeepsOldBoard(t *testing.T) {
	st := &fakeServiceStore{}
	svc := NewService(st, DefaultServiceConfig)
	svc.fetcher = testFetcher("http://127.0.0.1:1") // unreachable

	if err := svc.RefreshOnce(context.Background()); err == nil {
		t.Fatal("unreachable API must surface an error from RefreshOnce")
	}
	if len(st.batches) != 0 || len(st.pools) != 0 {
		t.Fatal("failed refresh must not persist partial state")
	}
	// The provider over the same store keeps serving the (empty) last good
	// state without error — engine degradation is silent, not a crash.
	p := NewProvider(&fakeRepo{})
	if coins, err := p.GetAI500List(); err != nil || len(coins) != 0 {
		t.Fatalf("provider after failed refresh: coins=%d err=%v", len(coins), err)
	}
}
