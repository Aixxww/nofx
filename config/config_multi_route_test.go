package config

import (
	"testing"
)

func TestBucketShadowEnvConfigDefaultsOffAndOverrides(t *testing.T) {
	t.Setenv("JWT_SECRET", "unit-test-jwt-secret-with-at-least-32-bytes!!")
	t.Setenv("BUCKET_SHADOW_ENABLED", "")
	t.Setenv("BUCKET_SHADOW_BUCKETS", "")
	t.Setenv("BUCKET_SHADOW_LOG_PATH", "")

	if err := initConfig(); err != nil {
		t.Fatalf("initConfig default: %v", err)
	}
	cfg := Get()
	if cfg.BucketShadowEnabled || cfg.BucketShadowBuckets != "" || cfg.BucketShadowLogPath != "" {
		t.Fatalf("expected all BUCKET_SHADOW_* flags default OFF/empty, got enabled=%v buckets=%q path=%q",
			cfg.BucketShadowEnabled, cfg.BucketShadowBuckets, cfg.BucketShadowLogPath)
	}

	t.Setenv("BUCKET_SHADOW_ENABLED", "true")
	t.Setenv("BUCKET_SHADOW_BUCKETS", "p47_h1,b3_overhang_short")
	t.Setenv("BUCKET_SHADOW_LOG_PATH", "/tmp/bucket_shadow.jsonl")
	if err := initConfig(); err != nil {
		t.Fatalf("initConfig override: %v", err)
	}
	cfg = Get()
	if !cfg.BucketShadowEnabled || cfg.BucketShadowBuckets != "p47_h1,b3_overhang_short" || cfg.BucketShadowLogPath != "/tmp/bucket_shadow.jsonl" {
		t.Fatalf("unexpected overridden shadow config: %+v", cfg)
	}
}
