package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// insecureDefaultJWTSecret is the historical fallback value. Refusing to boot when
// JWT_SECRET matches it (or is missing) prevents the server from silently signing
// tokens with a well-known secret.
const insecureDefaultJWTSecret = "default-jwt-secret-change-in-production"

// minJWTSecretLength is the minimum byte length we accept for HS256 signing keys.
// HS256 keys shorter than 32 bytes are brute-forceable.
const minJWTSecretLength = 32

var insecureJWTSecretPlaceholders = []string{
	"your-jwt-secret",
	"change-this",
	"change-in-production",
	"example",
}

func findJWTSecretPlaceholder(secret string) (string, bool) {
	lower := strings.ToLower(secret)
	for _, sub := range insecureJWTSecretPlaceholders {
		if strings.Contains(lower, sub) {
			return sub, true
		}
	}
	return "", false
}

// BuildCommit is the git commit SHA injected at build time via
// -ldflags "-X nofx/config.BuildCommit=<sha>".
var BuildCommit = "dev"

// Global configuration instance
var global *Config

// Config is the global configuration (loaded from .env)
// Only contains truly global config, trading related config is at trader/strategy level
type Config struct {
	// Service configuration
	APIServerPort int
	JWTSecret     string

	// Database configuration
	DBType     string // sqlite or postgres
	DBPath     string // SQLite database file path
	DBHost     string // PostgreSQL host
	DBPort     int    // PostgreSQL port
	DBUser     string // PostgreSQL user
	DBPassword string // PostgreSQL password
	DBName     string // PostgreSQL database name
	DBSSLMode  string // PostgreSQL SSL mode

	// Security configuration
	// TransportEncryption enables browser-side encryption for API keys
	// Requires HTTPS or localhost. Set to false for HTTP access via IP.
	TransportEncryption bool

	// Market data provider API keys
	AlpacaAPIKey    string // Alpaca API key for US stocks
	AlpacaSecretKey string // Alpaca secret key
	TwelveDataKey   string // TwelveData API key for forex & metals

	// Flow statistics universe & tiered retention configuration (FLOW-DECOUPLE).
	// All flags default to current production behavior (pool mode, 7d retention,
	// hourly archive disabled) when unset.
	FlowUniverseMode         string
	FlowEnterQVUSD           float64
	FlowExitQVUSD            float64
	FlowMinTenureHours       float64
	FlowMinUniverse          int
	FlowMaxUniverse          int
	FlowShardCount           int
	FlowMaxWarmBackfills     int
	FlowAlignSnapshotOI      bool
	MarketRetentionDays      int
	FlowHourlyArchiveEnabled bool
	FlowArchiveRetentionDays int

	// Standalone Multi-Route BucketShadowService configuration (§5.4, §5.5).
	// 100% default-off: BUCKET_SHADOW_ENABLED=false and per-bucket flags empty.
	BucketShadowEnabled bool
	BucketShadowBuckets string // comma-separated bucket IDs, e.g. "p47_h1,b3_overhang_short"; empty = all OFF
	BucketShadowLogPath string // optional JSONL file path for shadow signal & coverage telemetry logging
}

// MustInit initializes global configuration or panics. Use from main() so the
// process refuses to start under an insecure config (e.g. default JWT secret).
func MustInit() {
	if err := initConfig(); err != nil {
		panic(fmt.Sprintf("config: %v", err))
	}
}

// Init initializes global configuration (from .env). Prefer MustInit from main.
func Init() {
	if err := initConfig(); err != nil {
		// Preserve historical fail-soft behavior for non-main callers (tests, tools);
		// the process can still observe the error via Get() returning nil.
		fmt.Fprintf(os.Stderr, "config init failed: %v\n", err)
	}
}

func initConfig() error {
	cfg := &Config{
		APIServerPort: 8080,
		// Database defaults
		DBType:    "sqlite",
		DBPath:    "data/data.db",
		DBHost:    "localhost",
		DBPort:    5432,
		DBUser:    "postgres",
		DBName:    "nofx",
		DBSSLMode: "disable",

		// Flow collection & retention defaults (byte-identical to baseline pool mode)
		FlowUniverseMode:         "pool",
		FlowEnterQVUSD:           10_000_000,
		FlowExitQVUSD:            7_000_000,
		FlowMinTenureHours:       6,
		FlowMinUniverse:          80,
		FlowMaxUniverse:          220,
		FlowShardCount:           3,
		FlowMaxWarmBackfills:     25,
		FlowAlignSnapshotOI:      false,
		MarketRetentionDays:      7,
		FlowHourlyArchiveEnabled: false,
		FlowArchiveRetentionDays: 365,

		BucketShadowEnabled: false,
		BucketShadowBuckets: "",
		BucketShadowLogPath: "",
	}

	// Load from environment variables
	if v := os.Getenv("JWT_SECRET"); v != "" {
		cfg.JWTSecret = strings.TrimSpace(v)
	}
	if cfg.JWTSecret == "" {
		return fmt.Errorf("JWT_SECRET is required (set a random %d+ byte value in .env)", minJWTSecretLength)
	}
	if cfg.JWTSecret == insecureDefaultJWTSecret {
		return fmt.Errorf("JWT_SECRET matches the insecure default; generate a fresh random value (e.g. `openssl rand -base64 48`)")
	}
	if placeholder, bad := findJWTSecretPlaceholder(cfg.JWTSecret); bad {
		return fmt.Errorf("JWT_SECRET contains an insecure placeholder (%q); generate a fresh random value (e.g. `openssl rand -base64 48`)", placeholder)
	}
	if len(cfg.JWTSecret) < minJWTSecretLength {
		return fmt.Errorf("JWT_SECRET must be at least %d bytes (got %d); generate via `openssl rand -base64 48`", minJWTSecretLength, len(cfg.JWTSecret))
	}

	if v := os.Getenv("API_SERVER_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil && port > 0 {
			cfg.APIServerPort = port
		}
	}

	// Transport encryption: default false for easier deployment
	// Set TRANSPORT_ENCRYPTION=true to enable (requires HTTPS or localhost)
	if v := os.Getenv("TRANSPORT_ENCRYPTION"); v != "" {
		cfg.TransportEncryption = strings.ToLower(v) == "true"
	}

	// Market data provider API keys
	cfg.AlpacaAPIKey = os.Getenv("ALPACA_API_KEY")
	cfg.AlpacaSecretKey = os.Getenv("ALPACA_SECRET_KEY")
	cfg.TwelveDataKey = os.Getenv("TWELVEDATA_API_KEY")

	// Database configuration
	if v := os.Getenv("DB_TYPE"); v != "" {
		cfg.DBType = strings.ToLower(v)
	}
	if v := os.Getenv("DB_PATH"); v != "" {
		cfg.DBPath = v
	}
	if v := os.Getenv("DB_HOST"); v != "" {
		cfg.DBHost = v
	}
	if v := os.Getenv("DB_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil && port > 0 {
			cfg.DBPort = port
		}
	}
	if v := os.Getenv("DB_USER"); v != "" {
		cfg.DBUser = v
	}
	if v := os.Getenv("DB_PASSWORD"); v != "" {
		cfg.DBPassword = v
	}
	if v := os.Getenv("DB_NAME"); v != "" {
		cfg.DBName = v
	}
	if v := os.Getenv("DB_SSLMODE"); v != "" {
		cfg.DBSSLMode = v
	}

	// Flow collection & market retention environment overrides
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_UNIVERSE_MODE"))); v != "" {
		switch v {
		case "pool", "shadow", "decoupled":
			cfg.FlowUniverseMode = v
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ENTER_QV_USD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			cfg.FlowEnterQVUSD = f
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_EXIT_QV_USD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			cfg.FlowExitQVUSD = f
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MIN_TENURE_HOURS")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			cfg.FlowMinTenureHours = f
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MIN_UNIVERSE")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.FlowMinUniverse = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MAX_UNIVERSE")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.FlowMaxUniverse = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_SHARD_COUNT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.FlowShardCount = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_MAX_WARM_BACKFILLS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.FlowMaxWarmBackfills = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ALIGN_SNAPSHOT_OI")); v != "" {
		cfg.FlowAlignSnapshotOI = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("MARKET_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.MarketRetentionDays = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_HOURLY_ARCHIVE_ENABLED")); v != "" {
		cfg.FlowHourlyArchiveEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ARCHIVE_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			cfg.FlowArchiveRetentionDays = n
		}
	}

	// Standalone BucketShadowService environment overrides (default OFF)
	if v := strings.TrimSpace(os.Getenv("BUCKET_SHADOW_ENABLED")); v != "" {
		cfg.BucketShadowEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("BUCKET_SHADOW_BUCKETS")); v != "" {
		cfg.BucketShadowBuckets = v
	}
	if v := strings.TrimSpace(os.Getenv("BUCKET_SHADOW_LOG_PATH")); v != "" {
		cfg.BucketShadowLogPath = v
	}

	global = cfg

	return nil
}

// Get returns the global configuration
func Get() *Config {
	if global == nil {
		Init()
	}
	return global
}
