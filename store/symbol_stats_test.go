package store

import (
	"math"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestGetSymbolStatsIncludesFeesAndNetPnL pins the per-symbol fee chain:
// TotalPnL is the gross price PnL as stored on closed positions, TotalFee
// is the summed accumulated commission, and NetPnL = TotalPnL - TotalFee.
// Win rate keeps the existing gross-PnL definition (RealizedPnL > 0).
func TestGetSymbolStatsIncludesFeesAndNetPnL(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}

	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}

	now := time.Now().UnixMilli()
	rows := []*TraderPosition{
		// BTC: one win, one loss. Gross +80, fees 5.5 → net +74.5.
		{TraderID: "trader-1", Symbol: "BTCUSDT", Side: "LONG", Quantity: 1, EntryPrice: 100, EntryTime: now - 7200000, ExitPrice: 110, ExitTime: now - 3600000, RealizedPnL: 100, Fee: 3.5, Status: "CLOSED"},
		{TraderID: "trader-1", Symbol: "BTCUSDT", Side: "SHORT", Quantity: 1, EntryPrice: 100, EntryTime: now - 3500000, ExitPrice: 102, ExitTime: now - 3400000, RealizedPnL: -20, Fee: 2, Status: "CLOSED"},
		// ETH: one win. Gross +50, fees 1.25 → net +48.75.
		{TraderID: "trader-1", Symbol: "ETHUSDT", Side: "LONG", Quantity: 2, EntryPrice: 50, EntryTime: now - 3000000, ExitPrice: 75, ExitTime: now - 2000000, RealizedPnL: 50, Fee: 1.25, Status: "CLOSED"},
		// An OPEN position must not leak into the closed-trade stats.
		{TraderID: "trader-1", Symbol: "BTCUSDT", Side: "LONG", Quantity: 1, EntryPrice: 100, EntryTime: now - 1000000, RealizedPnL: 999, Fee: 99, Status: "OPEN"},
		// Another trader's closed position must not leak either.
		{TraderID: "trader-2", Symbol: "BTCUSDT", Side: "LONG", Quantity: 1, EntryPrice: 100, EntryTime: now - 3000000, ExitPrice: 200, ExitTime: now - 2000000, RealizedPnL: 777, Fee: 77, Status: "CLOSED"},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create position: %v", err)
		}
	}

	stats, err := positions.GetSymbolStats("trader-1", 10)
	if err != nil {
		t.Fatalf("get symbol stats: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("expected 2 symbols, got %d", len(stats))
	}

	bySymbol := make(map[string]SymbolStats, len(stats))
	for _, s := range stats {
		bySymbol[s.Symbol] = s
	}

	btc := bySymbol["BTCUSDT"]
	if btc.TotalTrades != 2 || btc.WinTrades != 1 {
		t.Fatalf("BTC counts wrong: trades=%d wins=%d", btc.TotalTrades, btc.WinTrades)
	}
	if math.Abs(btc.WinRate-50) > 1e-9 {
		t.Fatalf("BTC win rate: got %.4f want 50", btc.WinRate)
	}
	if math.Abs(btc.TotalPnL-80) > 1e-9 || math.Abs(btc.TotalFee-5.5) > 1e-9 || math.Abs(btc.NetPnL-74.5) > 1e-9 {
		t.Fatalf("BTC pnl chain wrong: gross=%.4f fee=%.4f net=%.4f", btc.TotalPnL, btc.TotalFee, btc.NetPnL)
	}

	eth := bySymbol["ETHUSDT"]
	if eth.TotalTrades != 1 || math.Abs(eth.TotalPnL-50) > 1e-9 || math.Abs(eth.TotalFee-1.25) > 1e-9 || math.Abs(eth.NetPnL-48.75) > 1e-9 {
		t.Fatalf("ETH stats wrong: %+v", eth)
	}
}
