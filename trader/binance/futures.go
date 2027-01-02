package binance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"nofx/logger"
	"strings"
	"sync"
	"time"

	"github.com/adshao/go-binance/v2/futures"
)

// clientIDPrefix tags locally generated client order IDs. It carries no
// broker attribution (cleaned build: the upstream "x-<broker-id>" scheme was
// removed). legacyBrokerPrefix is still accepted when verifying persisted
// order IDs created by older builds.
const clientIDPrefix = "nf"
const legacyBrokerPrefix = "x-KzrpZaP9"

// getBrOrderID generates unique order ID (for futures contracts)
// Format: nf{TIMESTAMP}{RANDOM}
// Futures limit is 32 characters, use this limit consistently
// Uses nanosecond timestamp + random number to ensure global uniqueness (collision probability < 10^-20)
func getBrOrderID() string {
	// Allocation: 13-digit timestamp + 8-digit random = 21 characters
	timestamp := time.Now().UnixNano() % 10000000000000 // 13-digit nanosecond timestamp

	// Generate 4-byte random number (8 hex digits)
	randomBytes := make([]byte, 4)
	rand.Read(randomBytes)
	randomHex := hex.EncodeToString(randomBytes)

	// Format: nf{13-digit timestamp}{8-digit random} (23 characters)
	orderID := fmt.Sprintf("%s%d%s", clientIDPrefix, timestamp, randomHex)

	// Ensure not exceeding 32-character limit
	if len(orderID) > 32 {
		orderID = orderID[:32]
	}

	return orderID
}

// FuturesTrader Binance futures trader
type FuturesTrader struct {
	client *futures.Client

	// Balance cache
	cachedBalance     map[string]interface{}
	balanceCacheTime  time.Time
	balanceCacheMutex sync.RWMutex

	// Position cache
	cachedPositions     []map[string]interface{}
	positionsCacheTime  time.Time
	positionsCacheMutex sync.RWMutex

	// Cache validity period (15 seconds)
	cacheDuration time.Duration

	// P2-T1: 1h exchangeInfo symbol-filter cache (zero value usable).
	rulesCache symbolRulesCache

	// P2-T1 (C-OPT4): last known per-symbol leverage, seeded from the
	// /fapi/v2/account snapshot and updated on successful leverage changes.
	leverageMu    sync.Mutex
	leverageCache map[string]int

	// DL-1: ~60s cache for UTC-day net transfers (/fapi/v1/income), preserving
	// the last known same-day value as fallback on transient Income API errors.
	transferCacheMu    sync.Mutex
	transferCacheDay   string
	transferCacheVal   float64
	transferCacheValid bool
	transferCacheAt    time.Time
	transferCacheTTL   time.Duration
	nowFn              func() time.Time
}

// NewFuturesTrader creates futures trader
func NewFuturesTrader(apiKey, secretKey string, userId string) *FuturesTrader {
	return newFuturesTrader(apiKey, secretKey, userId, false)
}

// NewFuturesTraderWithTestnet is NewFuturesTrader honoring the exchange's
// testnet flag: the REST endpoint is switched to the futures testnet before
// the server-time sync, so calibration and trading stay on one network.
func NewFuturesTraderWithTestnet(apiKey, secretKey string, userId string, testnet bool) *FuturesTrader {
	return newFuturesTrader(apiKey, secretKey, userId, testnet)
}

func newFuturesTrader(apiKey, secretKey string, userId string, testnet bool) *FuturesTrader {
	trader := NewExecutionTraderWithTestnet(apiKey, secretKey, userId, testnet)
	syncBinanceServerTime(trader.client)
	return trader
}

// EnsureHedgeMode verifies that the Binance Futures account is in Hedge Mode
// (dualSidePosition == true). If the account is already in Hedge Mode, it
// returns nil with zero POST mutations; otherwise it enables Hedge Mode via
// POST /fapi/v1/positionSide/dual and fails closed on any non-"No need to change" error.
func (t *FuturesTrader) EnsureHedgeMode() error {
	if t == nil || t.client == nil {
		return fmt.Errorf("binance futures client is not initialized")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mode, err := t.client.NewGetPositionModeService().Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to query Binance position mode: %w", err)
	}
	if mode != nil && mode.DualSidePosition {
		logger.Infof("  ✓ Account is already in dual-side position mode (Hedge Mode)")
		return nil
	}

	return t.setDualSidePositionWithContext(ctx)
}

// setDualSidePosition sets dual-side position mode (Hedge Mode).
func (t *FuturesTrader) setDualSidePosition() error {
	return t.setDualSidePositionWithContext(context.Background())
}

func (t *FuturesTrader) setDualSidePositionWithContext(ctx context.Context) error {
	// Try to set dual-side position mode
	err := t.client.NewChangePositionModeService().
		DualSide(true). // true = dual-side position (Hedge Mode)
		Do(ctx)

	if err != nil {
		// If error message contains "No need to change", it means already in dual-side position mode
		if strings.Contains(err.Error(), "No need to change position side") || strings.Contains(err.Error(), "No need to change") {
			logger.Infof("  ✓ Account is already in dual-side position mode (Hedge Mode)")
			return nil
		}
		return fmt.Errorf("failed to enable Binance dual-side position mode (Hedge Mode): %w", err)
	}

	logger.Infof("  ✓ Account has been switched to dual-side position mode (Hedge Mode)")
	logger.Infof("  ℹ️  Dual-side position mode allows holding both long and short positions simultaneously")
	return nil
}

// syncBinanceServerTime syncs Binance server time to ensure request timestamps are valid
func syncBinanceServerTime(client *futures.Client) {
	serverTime, err := client.NewServerTimeService().Do(context.Background())
	if err != nil {
		logger.Infof("⚠️ Failed to sync Binance server time: %v", err)
		return
	}

	now := time.Now().UnixMilli()
	offset := now - serverTime
	client.TimeOffset = offset
	logger.Infof("⏱ Binance server time synced, offset %dms", offset)
}

// Helper functions

func contains(s, substr string) bool {
	return len(s) >= len(substr) && stringContains(s, substr)
}

func stringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// calculatePrecision calculates precision from stepSize
func calculatePrecision(stepSize string) int {
	// Remove trailing zeros
	stepSize = trimTrailingZeros(stepSize)

	// Find decimal point
	dotIndex := -1
	for i := 0; i < len(stepSize); i++ {
		if stepSize[i] == '.' {
			dotIndex = i
			break
		}
	}

	// If no decimal point or decimal point is at the end, precision is 0
	if dotIndex == -1 || dotIndex == len(stepSize)-1 {
		return 0
	}

	// Return number of digits after decimal point
	return len(stepSize) - dotIndex - 1
}

// trimTrailingZeros removes trailing zeros
func trimTrailingZeros(s string) string {
	// If no decimal point, return directly
	if !stringContains(s, ".") {
		return s
	}

	// Iterate backwards to remove trailing zeros
	for len(s) > 0 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}

	// If last character is decimal point, remove it too
	if len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}

	return s
}
