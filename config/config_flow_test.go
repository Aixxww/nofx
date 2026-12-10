package config

import "testing"

func TestConfigFlowDecoupleDefaultsAndEnvOverrides(t *testing.T) {
	t.Setenv("JWT_SECRET", "0123456789abcdef0123456789abcdef-test-secret")
	t.Setenv("FLOW_UNIVERSE_MODE", "")
	t.Setenv("FLOW_ENTER_QV_USD", "")
	t.Setenv("FLOW_EXIT_QV_USD", "")
	t.Setenv("FLOW_MIN_TENURE_HOURS", "")
	t.Setenv("FLOW_MAX_UNIVERSE", "")
	t.Setenv("FLOW_SHARD_COUNT", "")
	t.Setenv("FLOW_ALIGN_SNAPSHOT_OI", "")
	t.Setenv("MARKET_RETENTION_DAYS", "")
	t.Setenv("FLOW_HOURLY_ARCHIVE_ENABLED", "")

	if err := initConfig(); err != nil {
		t.Fatalf("initConfig defaults: %v", err)
	}
	cfg := Get()
	if cfg.FlowUniverseMode != "pool" ||
		cfg.FlowEnterQVUSD != 10_000_000 ||
		cfg.FlowExitQVUSD != 7_000_000 ||
		cfg.FlowMinTenureHours != 6 ||
		cfg.FlowMinUniverse != 80 ||
		cfg.FlowMaxUniverse != 220 ||
		cfg.FlowShardCount != 3 ||
		cfg.FlowMaxWarmBackfills != 25 ||
		cfg.FlowAlignSnapshotOI ||
		cfg.MarketRetentionDays != 7 ||
		cfg.FlowHourlyArchiveEnabled ||
		cfg.FlowArchiveRetentionDays != 365 {
		t.Fatalf("unexpected default config values: %+v", cfg)
	}

	t.Setenv("FLOW_UNIVERSE_MODE", "shadow")
	t.Setenv("FLOW_ENTER_QV_USD", "12000000")
	t.Setenv("FLOW_EXIT_QV_USD", "8000000")
	t.Setenv("FLOW_MIN_TENURE_HOURS", "8")
	t.Setenv("FLOW_MAX_UNIVERSE", "180")
	t.Setenv("FLOW_SHARD_COUNT", "4")
	t.Setenv("FLOW_ALIGN_SNAPSHOT_OI", "true")
	t.Setenv("MARKET_RETENTION_DAYS", "45")
	t.Setenv("FLOW_HOURLY_ARCHIVE_ENABLED", "true")

	if err := initConfig(); err != nil {
		t.Fatalf("initConfig overrides: %v", err)
	}
	cfg = Get()
	if cfg.FlowUniverseMode != "shadow" ||
		cfg.FlowEnterQVUSD != 12_000_000 ||
		cfg.FlowExitQVUSD != 8_000_000 ||
		cfg.FlowMinTenureHours != 8 ||
		cfg.FlowMaxUniverse != 180 ||
		cfg.FlowShardCount != 4 ||
		!cfg.FlowAlignSnapshotOI ||
		cfg.MarketRetentionDays != 45 ||
		!cfg.FlowHourlyArchiveEnabled {
		t.Fatalf("unexpected overridden config values: %+v", cfg)
	}
}
