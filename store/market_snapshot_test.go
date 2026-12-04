package store

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newMarketDataStore(t *testing.T) *MarketDataStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	s := NewMarketDataStore(db)
	if err := s.initTables(); err != nil {
		t.Fatalf("init market tables: %v", err)
	}
	return s
}

func f64(v float64) *float64 { return &v }

func TestMarketSnapshotsLatestAndNear(t *testing.T) {
	s := newMarketDataStore(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t0.Add(2 * time.Hour)

	for _, batch := range []struct {
		at    time.Time
		price float64
	}{
		{t0, 100}, {t1, 110}, {t2, 121},
	} {
		err := s.SaveSnapshots([]MarketSnapshot{
			{CapturedAt: batch.at, Symbol: "BTCUSDT", LastPrice: batch.price, OpenInterest: f64(1000)},
			{CapturedAt: batch.at, Symbol: "ETHUSDT", LastPrice: batch.price / 10, OpenInterest: f64(5000)},
		})
		if err != nil {
			t.Fatalf("save batch %v: %v", batch.at, err)
		}
	}

	latest, err := s.LatestSnapshots()
	if err != nil || len(latest) != 2 {
		t.Fatalf("latest: rows=%d err=%v", len(latest), err)
	}
	if !latest[0].CapturedAt.Equal(t2) {
		t.Fatalf("latest batch time = %v, want %v", latest[0].CapturedAt, t2)
	}

	// Near(t1 + 30m) must resolve to the t1 batch (greatest at-or-before).
	near, err := s.SnapshotsNear(t1.Add(30 * time.Minute))
	if err != nil || len(near) != 2 {
		t.Fatalf("near: rows=%d err=%v", len(near), err)
	}
	if !near[0].CapturedAt.Equal(t1) || near[0].LastPrice != 110 {
		t.Fatalf("near batch = %v price %v, want t1/110", near[0].CapturedAt, near[0].LastPrice)
	}

	// Near before any batch falls back to the earliest batch.
	early, err := s.SnapshotsNear(t0.Add(-time.Hour))
	if err != nil || len(early) != 2 || !early[0].CapturedAt.Equal(t0) {
		t.Fatalf("early fallback: rows=%d err=%v at=%v", len(early), err, early[0].CapturedAt)
	}
}

func TestAI500PoolLatestAndPrune(t *testing.T) {
	s := newMarketDataStore(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)

	if err := s.SavePool([]AI500PoolEntry{
		{ComputedAt: t0, Symbol: "BTCUSDT", Rank: 1, Score: 90},
		{ComputedAt: t0, Symbol: "ETHUSDT", Rank: 2, Score: 80},
	}); err != nil {
		t.Fatalf("save pool t0: %v", err)
	}
	if err := s.SavePool([]AI500PoolEntry{
		{ComputedAt: t1, Symbol: "SOLUSDT", Rank: 1, Score: 95},
	}); err != nil {
		t.Fatalf("save pool t1: %v", err)
	}

	pool, err := s.LatestPool()
	if err != nil || len(pool) != 1 || pool[0].Symbol != "SOLUSDT" {
		t.Fatalf("latest pool = %+v err=%v", pool, err)
	}

	// Snapshots + pool older than the cutoff are pruned; newer rows survive.
	if err := s.SaveSnapshots([]MarketSnapshot{{CapturedAt: t0, Symbol: "BTCUSDT"}}); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}
	if err := s.PruneMarketData(t1); err != nil {
		t.Fatalf("prune: %v", err)
	}
	pool, err = s.LatestPool()
	if err != nil || len(pool) != 1 || pool[0].Symbol != "SOLUSDT" {
		t.Fatalf("pool after prune = %+v err=%v", pool, err)
	}
	snaps, err := s.LatestSnapshots()
	if err != nil || len(snaps) != 0 {
		t.Fatalf("snapshots after prune = %d rows err=%v, want 0", len(snaps), err)
	}
}

func TestMarketDataEmptyStore(t *testing.T) {
	s := newMarketDataStore(t)
	if rows, err := s.LatestSnapshots(); err != nil || len(rows) != 0 {
		t.Fatalf("latest snapshots on empty store: rows=%d err=%v", len(rows), err)
	}
	if rows, err := s.SnapshotsNear(time.Now()); err != nil || len(rows) != 0 {
		t.Fatalf("near on empty store: rows=%d err=%v", len(rows), err)
	}
	if rows, err := s.LatestPool(); err != nil || len(rows) != 0 {
		t.Fatalf("latest pool on empty store: rows=%d err=%v", len(rows), err)
	}
}
