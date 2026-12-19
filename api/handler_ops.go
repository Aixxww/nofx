package api

import (
	"context"
	"math"
	"net/http"
	"nofx/config"
	"nofx/market/binancegate"
	"nofx/provider/localdata"
	"nofx/store"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var processStartedAt = time.Now().UTC()

// OpsActiveEnv reports the active flow/retention/shadow configuration flags.
type OpsActiveEnv struct {
	FlowUniverseMode    string `json:"flow_universe_mode"`
	FlowAlignSnapshotOI bool   `json:"flow_align_snapshot_oi"`
	MarketRetentionDays int    `json:"market_retention_days"`
	BucketShadowEnabled bool   `json:"bucket_shadow_enabled"`
	BucketShadowBuckets string `json:"bucket_shadow_buckets"`
}

// OpsStatusResponse is the payload returned by GET /api/ops/status.
type OpsStatusResponse struct {
	GitSHA           string                               `json:"git_sha"`
	StartedAt        string                               `json:"started_at"`
	DBPingMs         float64                              `json:"db_ping_ms"`
	DBSizeBytes      int64                                `json:"db_size_bytes"`
	ActiveEnv        OpsActiveEnv                         `json:"active_env"`
	FlowTelemetry    localdata.FlowTelemetrySummary       `json:"flow_telemetry"`
	BinanceGate      binancegate.Snapshot                 `json:"binance_gate"`
	ShadowCoverage6h []store.BucketTrailingCoverageSummary `json:"shadow_coverage_6h"`
	ShadowPerf       []store.BucketShadowPerfSummary      `json:"shadow_perf"`
}

func resolveOpsActiveEnv() OpsActiveEnv {
	env := OpsActiveEnv{
		FlowUniverseMode:    "pool",
		FlowAlignSnapshotOI: false,
		MarketRetentionDays: 7,
		BucketShadowEnabled: false,
		BucketShadowBuckets: "",
	}
	if cfg := config.Get(); cfg != nil {
		if cfg.FlowUniverseMode != "" {
			env.FlowUniverseMode = cfg.FlowUniverseMode
		}
		env.FlowAlignSnapshotOI = cfg.FlowAlignSnapshotOI
		if cfg.MarketRetentionDays > 0 {
			env.MarketRetentionDays = cfg.MarketRetentionDays
		}
		env.BucketShadowEnabled = cfg.BucketShadowEnabled
		env.BucketShadowBuckets = cfg.BucketShadowBuckets
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_UNIVERSE_MODE"))); v == "pool" || v == "shadow" || v == "decoupled" {
		env.FlowUniverseMode = v
	}
	if v := strings.TrimSpace(os.Getenv("FLOW_ALIGN_SNAPSHOT_OI")); v != "" {
		env.FlowAlignSnapshotOI = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("MARKET_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			env.MarketRetentionDays = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("BUCKET_SHADOW_ENABLED")); v != "" {
		env.BucketShadowEnabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v, ok := os.LookupEnv("BUCKET_SHADOW_BUCKETS"); ok {
		env.BucketShadowBuckets = strings.TrimSpace(v)
	}
	return env
}

func measureDBPingAndSize(ctx context.Context, st *store.Store) (pingMs float64, sizeBytes int64) {
	if st == nil || st.GormDB() == nil {
		return -1, 0
	}
	gdb := st.GormDB()
	sqlDB, err := gdb.DB()
	if err != nil || sqlDB == nil {
		return -1, 0
	}

	pingCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	start := time.Now()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		return -1, 0
	}
	pingMs = math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
	sizeBytes = queryDatabaseSizeBytes(gdb, st.DBType())
	return pingMs, sizeBytes
}

func queryDatabaseSizeBytes(gdb *gorm.DB, dbType store.DBType) int64 {
	if gdb == nil {
		return 0
	}
	if dbType == store.DBTypePostgres {
		var size int64
		if err := gdb.Raw("SELECT pg_database_size(current_database())").Scan(&size).Error; err == nil && size > 0 {
			return size
		}
		return 0
	}

	type dbListRow struct {
		Seq  int    `gorm:"column:seq"`
		Name string `gorm:"column:name"`
		File string `gorm:"column:file"`
	}
	var dbs []dbListRow
	if err := gdb.Raw("PRAGMA database_list").Scan(&dbs).Error; err == nil {
		for _, row := range dbs {
			if row.Name == "main" && strings.TrimSpace(row.File) != "" {
				if info, statErr := os.Stat(row.File); statErr == nil {
					return info.Size()
				}
			}
		}
	}

	var pageCount, pageSize int64
	if err := gdb.Raw("PRAGMA page_count").Scan(&pageCount).Error; err == nil {
		if err := gdb.Raw("PRAGMA page_size").Scan(&pageSize).Error; err == nil {
			return pageCount * pageSize
		}
	}
	return 0
}

func collectShadowBuckets(activeBuckets string) []string {
	seen := make(map[string]struct{}, len(store.AllKnownRouteBucketIDs))
	buckets := make([]string, 0, len(store.AllKnownRouteBucketIDs))
	for _, b := range store.AllKnownRouteBucketIDs {
		norm := strings.ToLower(strings.TrimSpace(b))
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			buckets = append(buckets, norm)
		}
	}
	for _, part := range strings.Split(activeBuckets, ",") {
		norm := strings.ToLower(strings.TrimSpace(part))
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			buckets = append(buckets, norm)
		}
	}
	return buckets
}

// handleOpsStatus returns authenticated read-only operational diagnostics.
func (s *Server) handleOpsStatus(c *gin.Context) {
	gitSHA := strings.TrimSpace(config.BuildCommit)
	if gitSHA == "" {
		gitSHA = "dev"
	}
	startedAt := s.startedAt
	if startedAt.IsZero() {
		startedAt = processStartedAt
	}

	activeEnv := resolveOpsActiveEnv()
	pingMs, sizeBytes := measureDBPingAndSize(c.Request.Context(), s.store)

	now := time.Now().UTC()
	since6hUnix := now.Add(-6 * time.Hour).Unix()
	sincePerfUnix := now.Add(-168 * time.Hour).Unix()

	shadowCoverage := make([]store.BucketTrailingCoverageSummary, 0)
	shadowPerf := make([]store.BucketShadowPerfSummary, 0)

	if s.store != nil && s.store.GormDB() != nil {
		bs := s.store.BucketShadow()
		for _, bucketID := range collectShadowBuckets(activeEnv.BucketShadowBuckets) {
			if cov, err := bs.TrailingCoverageSummary(bucketID, since6hUnix); err == nil {
				shadowCoverage = append(shadowCoverage, cov)
			}
		}
		if perf, err := bs.AggregateBucketPerformance(sincePerfUnix); err == nil && perf != nil {
			shadowPerf = perf
		}
	}

	c.JSON(http.StatusOK, OpsStatusResponse{
		GitSHA:           gitSHA,
		StartedAt:        startedAt.UTC().Format(time.RFC3339),
		DBPingMs:         pingMs,
		DBSizeBytes:      sizeBytes,
		ActiveEnv:        activeEnv,
		FlowTelemetry:    localdata.GlobalLastTelemetry(),
		BinanceGate:      binancegate.Shared().Stats(false),
		ShadowCoverage6h: shadowCoverage,
		ShadowPerf:       shadowPerf,
	})
}
