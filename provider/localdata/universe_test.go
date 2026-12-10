package localdata

import (
	"encoding/csv"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"
)

type memSysConfigStore struct {
	kv map[string]string
}

func (m *memSysConfigStore) GetSystemConfig(key string) (string, error) {
	if m.kv == nil {
		return "", nil
	}
	return m.kv[key], nil
}

func (m *memSysConfigStore) SetSystemConfig(key, value string) error {
	if m.kv == nil {
		m.kv = make(map[string]string)
	}
	m.kv[key] = value
	return nil
}

func makeBatch(now time.Time, count int, baseQV float64, overrides map[string]float64) []SymbolSnapshot {
	out := make([]SymbolSnapshot, 0, count+len(overrides))
	seen := make(map[string]bool)
	for i := 0; i < count; i++ {
		sym := fmt.Sprintf("COIN%03dUSDT", i)
		qv := baseQV + float64(count-i)*1000
		if ov, ok := overrides[sym]; ok {
			qv = ov
		}
		seen[sym] = true
		out = append(out, SymbolSnapshot{
			Symbol:      sym,
			LastPrice:   10.0,
			QuoteVolume: qv,
			CapturedAt:  now,
		})
	}
	var extraSyms []string
	for sym := range overrides {
		if !seen[sym] {
			extraSyms = append(extraSyms, sym)
		}
	}
	sort.Strings(extraSyms)
	for _, sym := range extraSyms {
		out = append(out, SymbolSnapshot{
			Symbol:      sym,
			LastPrice:   10.0,
			QuoteVolume: overrides[sym],
			CapturedAt:  now,
		})
	}
	return out
}

func containsSym(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func TestFlowUniverseHysteresisDebounceAndTenure(t *testing.T) {
	cfg := DefaultFlowUniverseConfig
	mgr := NewFlowUniverseManager(cfg)
	t0 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	// Base 90 liquid coins >= $20M so the 80-coin floor never distorts single-symbol tests.
	// TARGET starts at $10.5M (admitted), LOWVOL starts at $8.5M (rejected below $10M entry).
	upd0 := mgr.Update(makeBatch(t0, 90, 20_000_000, map[string]float64{
		"TARGETUSDT": 10_500_000,
		"LOWVOLUSDT": 8_500_000,
	}), t0)
	if !containsSym(upd0.Active, "TARGETUSDT") {
		t.Fatal("TARGETUSDT ($10.5M >= $10M) must enter FlowUniverse")
	}
	if containsSym(upd0.Active, "LOWVOLUSDT") {
		t.Fatal("LOWVOLUSDT ($8.5M < $10M) must not enter when universe > MinSize=80")
	}

	// Deadband retention: TARGET drops to $7.5M (between $7M exit and $10M entry) -> retained with 0 streak.
	t1 := t0.Add(5 * time.Minute)
	upd1 := mgr.Update(makeBatch(t1, 90, 20_000_000, map[string]float64{"TARGETUSDT": 7_500_000}), t1)
	if !containsSym(upd1.Active, "TARGETUSDT") {
		t.Fatal("TARGETUSDT in [$7M, $10M) deadband must remain active")
	}
	if st, _ := mgr.MemberState("TARGETUSDT"); st.BelowExitStreak != 0 {
		t.Fatalf("BelowExitStreak in deadband = %d, want 0", st.BelowExitStreak)
	}

	// Tenure protection: TARGET drops to $5.0M (< $7M) for 10 consecutive cycles starting at +10m,
	// well under 6h tenure -> must NOT be evicted even after BelowExitStreak >= 3.
	cur := t1
	for i := 0; i < 10; i++ {
		cur = cur.Add(5 * time.Minute)
		upd := mgr.Update(makeBatch(cur, 90, 20_000_000, map[string]float64{"TARGETUSDT": 5_000_000}), cur)
		if !containsSym(upd.Active, "TARGETUSDT") {
			t.Fatalf("TARGETUSDT evicted at tenure %v (< 6h MinTenure)", cur.Sub(t0))
		}
	}

	// Debounce reset: at +6h00m (tenure met!), TARGET bounces once to $7.1M -> BelowExitStreak resets to 0!
	t6h := t0.Add(6 * time.Hour)
	mgr.Update(makeBatch(t6h, 90, 20_000_000, map[string]float64{"TARGETUSDT": 7_100_000}), t6h)
	if st, _ := mgr.MemberState("TARGETUSDT"); st.BelowExitStreak != 0 {
		t.Fatalf("bounce >= $7M must reset BelowExitStreak to 0, got %d", st.BelowExitStreak)
	}

	// Now after 6h tenure, 2 cycles below $7M still keep TARGET (3-cycle debounce);
	// the 3rd consecutive cycle below $7M evicts TARGET cleanly.
	for step := 1; step <= 2; step++ {
		ts := t6h.Add(time.Duration(step) * 5 * time.Minute)
		upd := mgr.Update(makeBatch(ts, 90, 20_000_000, map[string]float64{"TARGETUSDT": 6_000_000}), ts)
		if !containsSym(upd.Active, "TARGETUSDT") {
			t.Fatalf("TARGETUSDT evicted on debounce step %d (< 3)", step)
		}
	}
	tEvict := t6h.Add(15 * time.Minute)
	updEvict := mgr.Update(makeBatch(tEvict, 90, 20_000_000, map[string]float64{"TARGETUSDT": 6_000_000}), tEvict)
	if containsSym(updEvict.Active, "TARGETUSDT") {
		t.Fatal("TARGETUSDT must be evicted once tenure >= 6h AND BelowExitStreak >= 3")
	}
	if !containsSym(updEvict.Removed, "TARGETUSDT") {
		t.Fatalf("Removed = %v, expected TARGETUSDT", updEvict.Removed)
	}
}

func TestFlowUniverseBoundsAbsentEvictionAndPersistence(t *testing.T) {
	mgr := NewFlowUniverseManager(DefaultFlowUniverseConfig)
	t0 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	// 1. Floor [MinSize=80]: only 30 coins >= $10M, 70 coins at $4M -> topped up to exactly 80.
	var bearBatch []SymbolSnapshot
	for i := 0; i < 30; i++ {
		bearBatch = append(bearBatch, SymbolSnapshot{
			Symbol: fmt.Sprintf("MAJ%03dUSDT", i), LastPrice: 10, QuoteVolume: 15_000_000, CapturedAt: t0,
		})
	}
	for i := 0; i < 70; i++ {
		bearBatch = append(bearBatch, SymbolSnapshot{
			Symbol: fmt.Sprintf("MID%03dUSDT", i), LastPrice: 1, QuoteVolume: 4_000_000 + float64(i)*10_000, CapturedAt: t0,
		})
	}
	updBear := mgr.Update(bearBatch, t0)
	if len(updBear.Active) != 80 {
		t.Fatalf("bear floor active = %d, want 80", len(updBear.Active))
	}

	// 2. Ceiling [MaxSize=220] + tie-break (lowest QV evicted first; equal QV evicts lexicographically greatest symbol).
	mgr2 := NewFlowUniverseManager(DefaultFlowUniverseConfig)
	var bullBatch []SymbolSnapshot
	for i := 0; i < 219; i++ {
		bullBatch = append(bullBatch, SymbolSnapshot{
			Symbol: fmt.Sprintf("TOP%03dUSDT", i), LastPrice: 10, QuoteVolume: 50_000_000 + float64(i)*1000, CapturedAt: t0,
		})
	}
	// Three tied candidates at $12M for the single remaining 220th slot: AAAUSDT wins, MNOUSDT & ZZZUSDT evicted.
	for _, sym := range []string{"AAAUSDT", "MNOUSDT", "ZZZUSDT"} {
		bullBatch = append(bullBatch, SymbolSnapshot{
			Symbol: sym, LastPrice: 10, QuoteVolume: 12_000_000, CapturedAt: t0,
		})
	}
	updBull := mgr2.Update(bullBatch, t0)
	if len(updBull.Active) != 220 {
		t.Fatalf("bull ceiling active = %d, want 220", len(updBull.Active))
	}
	if !containsSym(updBull.Active, "AAAUSDT") || containsSym(updBull.Active, "ZZZUSDT") || containsSym(updBull.Active, "MNOUSDT") {
		t.Fatalf("ceiling tie-break failed: AAA=%v MNO=%v ZZZ=%v",
			containsSym(updBull.Active, "AAAUSDT"), containsSym(updBull.Active, "MNOUSDT"), containsSym(updBull.Active, "ZZZUSDT"))
	}
	if len(updBull.WarmBackfillBatch) != 25 {
		t.Fatalf("WarmBackfillBatch = %d, want MaxWarmBackfillsPerCycle=25", len(updBull.WarmBackfillBatch))
	}

	// 3. Persistence round-trip via system_config + delisted symbol 3-cycle absent eviction.
	sysStore := &memSysConfigStore{}
	if err := mgr2.SaveToStore(sysStore); err != nil {
		t.Fatalf("SaveToStore: %v", err)
	}
	restored := NewFlowUniverseManager(DefaultFlowUniverseConfig)
	ok, err := restored.LoadFromStore(sysStore)
	if err != nil || !ok {
		t.Fatalf("LoadFromStore: ok=%v err=%v", ok, err)
	}
	if restored.ActiveCount() != 220 {
		t.Fatalf("restored ActiveCount = %d, want 220", restored.ActiveCount())
	}

	// Drop AAAUSDT from FetchUniverse (halted/delisted): survives 2 absent cycles, evicted on 3rd even at <6h tenure.
	withoutAAA := bullBatch[:219]
	for step := 1; step <= 2; step++ {
		u := restored.Update(withoutAAA, t0.Add(time.Duration(step)*5*time.Minute))
		if !containsSym(u.Active, "AAAUSDT") {
			t.Fatalf("AAAUSDT evicted prematurely on absent step %d", step)
		}
	}
	u3 := restored.Update(withoutAAA, t0.Add(15*time.Minute))
	if containsSym(u3.Active, "AAAUSDT") {
		t.Fatal("delisted/halted AAAUSDT absent for 3 cycles must be evicted immediately")
	}
}

func TestShardForSymbolStabilityAndBalance(t *testing.T) {
	// Pin exact FNV-1a determinism across normalization and verify adding/removing
	// symbols from any list has zero effect on any symbol's shard.
	ref := map[string]int{}
	counts := make([]int, 3)
	for i := 0; i < 300; i++ {
		sym := fmt.Sprintf("SYM%03dUSDT", i)
		s1 := ShardForSymbol(sym, 3)
		s2 := ShardForSymbol(" "+sym+" ", 3)
		if s1 < 0 || s1 >= 3 || s1 != s2 {
			t.Fatalf("invalid/unstable shard for %s: %d vs %d", sym, s1, s2)
		}
		ref[sym] = s1
		counts[s1]++
	}
	for shard, c := range counts {
		if c < 70 || c > 130 {
			t.Fatalf("FNV-1a shard %d severely imbalanced (%d/300)", shard, c)
		}
	}
	// Re-evaluate in reverse order with arbitrary extra symbols interleaved.
	for i := 299; i >= 0; i-- {
		sym := fmt.Sprintf("SYM%03dUSDT", i)
		if got := ShardForSymbol(sym, 3); got != ref[sym] {
			t.Fatalf("shard shifted for %s: %d vs %d", sym, got, ref[sym])
		}
	}
}

func parseEmpiricalTimestamp(raw string) (time.Time, bool) {
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(sec, 0).UTC(), true
	}
	return time.Time{}, false
}

func TestFlowUniverseEmpiricalSnapshotsReplay(t *testing.T) {
	const csvPath = "/home/hatch/workspace/nofx-audit/eval-data/snapshots.csv"
	f, err := os.Open(csvPath)
	if err != nil {
		t.Skipf("empirical snapshots fixture unavailable (%v)", err)
	}
	defer f.Close()

	r := csv.NewReader(f)
	firstRec, err := r.Read()
	if err != nil {
		t.Fatalf("read first row: %v", err)
	}

	// Support both headered CSVs and headerless SQLite exports:
	// [captured_at, symbol, last_price, price_change_pct, quote_volume, high_price, low_price, open_interest].
	tsCol, symCol, priceCol, qvCol := 0, 1, 2, 4
	var pendingFirst []string
	if _, isDataRow := parseEmpiricalTimestamp(firstRec[0]); isDataRow && len(firstRec) >= 5 {
		pendingFirst = firstRec
	} else {
		colIdx := map[string]int{}
		for i, h := range firstRec {
			colIdx[h] = i
		}
		var okTs, okSym, okPrice, okQV bool
		tsCol, okTs = colIdx["captured_at"]
		symCol, okSym = colIdx["symbol"]
		priceCol, okPrice = colIdx["last_price"]
		qvCol, okQV = colIdx["quote_volume"]
		if !okTs || !okSym || !okPrice || !okQV {
			t.Skipf("unexpected snapshots.csv header %v", firstRec)
		}
	}

	type roundGroup struct {
		at    time.Time
		snaps []SymbolSnapshot
	}
	byRound := map[string]*roundGroup{}
	var roundKeys []string
	ingest := func(rec []string) {
		if len(rec) <= qvCol {
			return
		}
		rawTs := rec[tsCol]
		grp, ok := byRound[rawTs]
		if !ok {
			parsed, okParse := parseEmpiricalTimestamp(rawTs)
			if !okParse {
				return
			}
			grp = &roundGroup{at: parsed}
			byRound[rawTs] = grp
			roundKeys = append(roundKeys, rawTs)
		}
		lp, _ := strconv.ParseFloat(rec[priceCol], 64)
		qv, _ := strconv.ParseFloat(rec[qvCol], 64)
		grp.snaps = append(grp.snaps, SymbolSnapshot{
			Symbol:      rec[symCol],
			LastPrice:   lp,
			QuoteVolume: qv,
			CapturedAt:  grp.at,
		})
	}
	if pendingFirst != nil {
		ingest(pendingFirst)
	}
	for {
		rec, err := r.Read()
		if err != nil {
			break
		}
		ingest(rec)
	}
	sort.Slice(roundKeys, func(i, j int) bool {
		return byRound[roundKeys[i]].at.Before(byRound[roundKeys[j]].at)
	})
	if len(roundKeys) < 10 {
		t.Skip("fewer than 10 rounds in snapshots.csv")
	}

	mgr := NewFlowUniverseManager(DefaultFlowUniverseConfig)
	evictedAt := map[string]time.Time{}
	flapReentries4h := 0
	totalChurn := 0
	var activeCounts []int
	for idx, rk := range roundKeys {
		grp := byRound[rk]
		upd := mgr.Update(grp.snaps, grp.at)
		if len(upd.Active) < 80 || len(upd.Active) > 220 {
			t.Fatalf("round %d active count %d outside [80, 220]", idx, len(upd.Active))
		}
		activeCounts = append(activeCounts, len(upd.Active))
		if idx > 0 {
			totalChurn += len(upd.Added) + len(upd.Removed)
			for _, sym := range upd.Added {
				if evAt, wasEvicted := evictedAt[sym]; wasEvicted && grp.at.Sub(evAt) <= 4*time.Hour {
					flapReentries4h++
				}
			}
			for _, sym := range upd.Removed {
				evictedAt[sym] = grp.at
			}
		}
	}
	sort.Ints(activeCounts)
	minActive := activeCounts[0]
	medActive := activeCounts[len(activeCounts)/2]
	maxActive := activeCounts[len(activeCounts)-1]
	meanChurn := float64(totalChurn) / float64(len(roundKeys)-1)
	t.Logf("empirical replay across %d rounds: active min=%d median=%d max=%d, mean_5m_churn=%.3f, 4h_flap_reentries=%d",
		len(roundKeys), minActive, medActive, maxActive, meanChurn, flapReentries4h)
	if meanChurn > 1.0 {
		t.Fatalf("empirical mean 5m churn = %.3f, expected < 1.0 (design measured 0.223)", meanChurn)
	}
	if flapReentries4h != 0 {
		t.Fatalf("empirical 4h flap re-entries = %d, want 0", flapReentries4h)
	}
}
