package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"nofx/auth"
	"nofx/config"
	"nofx/manager"
	"nofx/provider/localdata"
	"nofx/store"
)

func TestOpsStatusRequiresAuthAndReturnsTelemetryAndGitSHA(t *testing.T) {
	securityJWTSecret(t)
	st := securityStore(t)

	if err := st.User().Create(&store.User{
		ID:           "ops-user-1",
		Email:        "ops@example.test",
		PasswordHash: "hashed",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := auth.GenerateJWT("ops-user-1", "ops@example.test", 0)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}

	prevCommit := config.BuildCommit
	config.BuildCommit = "deadbeef"
	t.Cleanup(func() { config.BuildCommit = prevCommit })

	t.Setenv("FLOW_UNIVERSE_MODE", "decoupled")
	t.Setenv("FLOW_ALIGN_SNAPSHOT_OI", "true")
	t.Setenv("MARKET_RETENTION_DAYS", "21")
	t.Setenv("BUCKET_SHADOW_ENABLED", "true")
	t.Setenv("BUCKET_SHADOW_BUCKETS", "p47_h1,p47_h5")

	restoreTel := localdata.SetGlobalLastTelemetryForTest(localdata.FlowTelemetrySummary{
		UpdatedAt:   time.Now().UTC(),
		TotalCycles: 12,
		Latest: localdata.FlowCycleTelemetry{
			Mode:      localdata.FlowUniverseModeDecoupled,
			Cycle:     12,
			FlowOKPct: 97.5,
		},
	})
	t.Cleanup(restoreTel)

	nowHour := time.Now().UTC().Truncate(time.Hour)
	if err := st.BucketShadow().UpsertSignal(&store.BucketShadowSignal{
		BucketID:      store.BucketIDP47H1,
		RuleHash:      "test-rule",
		Symbol:        "BTCUSDT",
		Direction:     "long",
		EvalHourUnix:  nowHour.Unix(),
		TriggerTime:   nowHour,
		SnapshotAt:    nowHour,
		EntryRefPrice: 90000,
		MarkPrice:     90000,
		TimeExitHours: 12,
	}); err != nil {
		t.Fatalf("UpsertSignal: %v", err)
	}
	if err := st.BucketShadow().SaveHourlyTelemetry(&store.BucketHourlyTelemetryRow{
		BucketID:                 store.BucketIDP47H1,
		RuleHash:                 "test-rule",
		EvalHourUnix:             nowHour.Unix(),
		UniverseTotal:            100,
		EligibleN:                90,
		DataReadyN:               88,
		GlobalDataReadyPct:       97.78,
		TargetCohortEligibleN:    2,
		TargetCohortReadyN:       2,
		TargetCohortDataReadyPct: 100,
		TriggeredN:               1,
		TriggeredLongN:           1,
		ConservationOK:           true,
	}); err != nil {
		t.Fatalf("SaveHourlyTelemetry: %v", err)
	}

	s := NewServer(manager.NewTraderManager(), st, nil, 0)

	// 1. Unauthenticated request must be rejected with 401.
	wUnauth := securityRequest(s.router, http.MethodGet, "/api/ops/status", "", "")
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/ops/status = %d, want 401 (body=%s)", wUnauth.Code, wUnauth.Body.String())
	}

	// 2. Authenticated request returns full diagnostic payload.
	wAuth := securityRequest(s.router, http.MethodGet, "/api/ops/status", "", token)
	if wAuth.Code != http.StatusOK {
		t.Fatalf("authenticated GET /api/ops/status = %d, want 200 (body=%s)", wAuth.Code, wAuth.Body.String())
	}

	var resp OpsStatusResponse
	if err := json.Unmarshal(wAuth.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal /api/ops/status response: %v", err)
	}

	if resp.GitSHA != "deadbeef" {
		t.Fatalf("git_sha = %q, want %q", resp.GitSHA, "deadbeef")
	}
	if _, err := time.Parse(time.RFC3339, resp.StartedAt); err != nil {
		t.Fatalf("started_at %q invalid RFC3339: %v", resp.StartedAt, err)
	}
	if resp.DBPingMs < 0 {
		t.Fatalf("db_ping_ms = %v, want >= 0", resp.DBPingMs)
	}
	if resp.DBSizeBytes <= 0 {
		t.Fatalf("db_size_bytes = %d, want > 0", resp.DBSizeBytes)
	}
	if resp.ActiveEnv.FlowUniverseMode != "decoupled" ||
		!resp.ActiveEnv.FlowAlignSnapshotOI ||
		resp.ActiveEnv.MarketRetentionDays != 21 ||
		!resp.ActiveEnv.BucketShadowEnabled ||
		resp.ActiveEnv.BucketShadowBuckets != "p47_h1,p47_h5" {
		t.Fatalf("unexpected active_env: %+v", resp.ActiveEnv)
	}
	if resp.FlowTelemetry.TotalCycles != 12 || resp.FlowTelemetry.Latest.FlowOKPct != 97.5 {
		t.Fatalf("unexpected flow_telemetry: %+v", resp.FlowTelemetry)
	}

	foundCov := false
	for _, cov := range resp.ShadowCoverage6h {
		if cov.BucketID == store.BucketIDP47H1 {
			foundCov = true
			if cov.HoursEvaluated6h != 1 || cov.TriggeredSum6h != 1 {
				t.Fatalf("unexpected p47_h1 coverage: %+v", cov)
			}
		}
	}
	if !foundCov {
		t.Fatalf("shadow_coverage_6h missing %q: %+v", store.BucketIDP47H1, resp.ShadowCoverage6h)
	}

	if len(resp.ShadowPerf) != 1 || resp.ShadowPerf[0].BucketID != store.BucketIDP47H1 || resp.ShadowPerf[0].TotalSignals != 1 {
		t.Fatalf("unexpected shadow_perf: %+v", resp.ShadowPerf)
	}
}
