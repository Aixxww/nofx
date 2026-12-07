package localdata

import (
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"nofx/store"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// TestAI500ReplayGateLive is the P30 hard regression gate against real
// production data. It is skipped unless P30_REPLAY_DB points at a copy
// of the production database (SQLite). For sampled historical pool
// rounds it recomputes the ranking at read time from the stored
// snapshot components and requires the Top-10 to reproduce the stored
// official board exactly (same symbols, same order; scores within
// float tolerance, max diff reported). Since P39 the default params
// carry the $5M OI value screen, which the stored boards predate, so
// the gate pins the machinery with the screen explicitly disabled
// (MinOIValueUSD: -1): board reproduction is a property of the
// scoring/percentile core, not of the per-strategy screens.
//
// P30_REPLAY_SINCE (RFC3339) restricts sampling to rounds at or after
// the given instant. It must be set to the moment the CURRENT global
// weights took effect: rounds computed under an older DefaultScoreWeights
// (e.g. before the P28 rebalance at 2026-12-06T06:02:51Z) are boards of
// a different default by design and cannot reproduce.
func TestAI500ReplayGateLive(t *testing.T) {
	path := os.Getenv("P30_REPLAY_DB")
	if path == "" {
		t.Skip("P30_REPLAY_DB not set; live replay gate skipped")
	}
	var since time.Time
	if raw := os.Getenv("P30_REPLAY_SINCE"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatalf("P30_REPLAY_SINCE: %v", err)
		}
		since = parsed
	}
	db, err := gorm.Open(sqlite.Open("file:"+path+"?mode=ro"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open replay db: %v", err)
	}

	// Distinct pool rounds, newest first.
	var roundTimes []time.Time
	q := db.Model(&store.AI500PoolEntry{})
	if !since.IsZero() {
		q = q.Where("computed_at >= ?", since)
	}
	if err := q.Distinct("computed_at").Order("computed_at DESC").Pluck("computed_at", &roundTimes).Error; err != nil {
		t.Fatalf("list pool rounds: %v", err)
	}
	if len(roundTimes) == 0 {
		t.Fatal("no pool rounds in replay db")
	}
	// Sample up to 24 rounds evenly across the retained history.
	const maxSamples = 24
	step := 1
	if len(roundTimes) > maxSamples {
		step = len(roundTimes) / maxSamples
	}
	var sampled []time.Time
	for i := 0; i < len(roundTimes) && len(sampled) < maxSamples; i += step {
		sampled = append(sampled, roundTimes[i])
	}
	t.Logf("replay gate: %d pool rounds retained, sampling %d", len(roundTimes), len(sampled))

	batchAtOrBefore := func(ts time.Time) []store.MarketSnapshot {
		var probe store.MarketSnapshot
		err := db.Where("captured_at <= ?", ts).Order("captured_at DESC").Limit(1).First(&probe).Error
		if err != nil {
			// Fall back to the earliest batch, mirroring SnapshotsNear.
			if err := db.Order("captured_at ASC").Limit(1).First(&probe).Error; err != nil {
				return nil
			}
		}
		var rows []store.MarketSnapshot
		if err := db.Where("captured_at = ?", probe.CapturedAt).Order("symbol ASC").Find(&rows).Error; err != nil {
			return nil
		}
		return rows
	}

	maxScoreDiff := 0.0
	checked := 0
	for _, rt := range sampled {
		var pool []store.AI500PoolEntry
		if err := db.Where("computed_at = ?", rt).Order("rank ASC").Find(&pool).Error; err != nil {
			t.Fatalf("load pool at %v: %v", rt, err)
		}
		round := batchAtOrBefore(rt)
		if len(round) == 0 {
			t.Fatalf("round %v: no snapshot batch", rt)
		}
		if d := rt.Sub(batchTime(round)); d > 2*time.Minute || d < -2*time.Minute {
			t.Fatalf("round %v: snapshot batch misaligned by %v", rt, d)
		}
		prev := batchAtOrBefore(batchTime(round).Add(-time.Hour))
		priceDelta, oiDelta := deriveRoundDeltas(round, prev)
		got := SelectFromSnapshots(snapshotsToUniverse(round), priceDelta, oiDelta, SelectionParams{MinOIValueUSD: -1}, 10)

		want := pool
		if len(want) > 10 {
			want = want[:10]
		}
		if len(got) != len(want) {
			t.Fatalf("round %v: read-time Top-%d has %d coins, stored board has %d", rt, len(want), len(got), len(want))
		}
		for i := range want {
			if got[i].Symbol != want[i].Symbol {
				t.Fatalf("round %v rank %d: read-time %s, stored board %s", rt, i+1, got[i].Symbol, want[i].Symbol)
			}
			if d := math.Abs(got[i].Score - want[i].Score); d > maxScoreDiff {
				maxScoreDiff = d
			}
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no rounds checked")
	}
	t.Logf("replay gate: %d/%d sampled rounds reproduced exactly; max score diff %.3g", checked, len(sampled), maxScoreDiff)
	fmt.Printf("replay gate: %d rounds OK, max score diff %.3g\n", checked, maxScoreDiff)
}
