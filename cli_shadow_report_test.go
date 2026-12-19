package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nofx/store"
)

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestShadowReportCLIRunsReadOnly(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "shadow_ro.db")

	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	nowHour := time.Now().UTC().Truncate(time.Hour)
	if err := st.BucketShadow().UpsertSignal(&store.BucketShadowSignal{
		BucketID:      store.BucketIDP47H1,
		RuleHash:      "ro-rule-hash",
		Symbol:        "BTCUSDT",
		Direction:     "long",
		EvalHourUnix:  nowHour.Unix(),
		TriggerTime:   nowHour,
		SnapshotAt:    nowHour,
		EntryRefPrice: 91000,
		MarkPrice:     91000,
		TimeExitHours: 12,
	}); err != nil {
		t.Fatalf("UpsertSignal: %v", err)
	}
	if err := st.BucketShadow().SaveHourlyTelemetry(&store.BucketHourlyTelemetryRow{
		BucketID:                 store.BucketIDP47H1,
		RuleHash:                 "ro-rule-hash",
		EvalHourUnix:             nowHour.Unix(),
		UniverseTotal:            50,
		EligibleN:                45,
		DataReadyN:               45,
		GlobalDataReadyPct:       100,
		TargetCohortEligibleN:    3,
		TargetCohortReadyN:       3,
		TargetCohortDataReadyPct: 100,
		TriggeredN:               1,
		TriggeredLongN:           1,
		ConservationOK:           true,
	}); err != nil {
		t.Fatalf("SaveHourlyTelemetry: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	// Make DB file read-only on disk and snapshot its SHA-256 before running CLI.
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatalf("chmod 0444: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbPath, 0o644) })
	beforeHash := fileSHA256(t, dbPath)

	// Verify openReadOnlyStoreForCLI enforces read-only at SQLite level.
	roStore, err := openReadOnlyStoreForCLI(dbPath)
	if err != nil {
		t.Fatalf("openReadOnlyStoreForCLI: %v", err)
	}
	if writeErr := roStore.GormDB().Exec("DELETE FROM bucket_shadow_signals").Error; writeErr == nil {
		_ = roStore.Close()
		t.Fatalf("expected write query on read-only store to fail")
	}
	_ = roStore.Close()

	// Run text report from a temp CWD so we also verify no data/nofx_*.log is created.
	origWD, _ := os.Getwd()
	runWD := t.TempDir()
	if err := os.Chdir(runWD); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	var outBuf, errBuf bytes.Buffer
	if err := runShadowReportToWriter([]string{"--db", dbPath, "--since-hours", "168"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("runShadowReportToWriter(text): %v (stderr=%s)", err, errBuf.String())
	}
	textOut := outBuf.String()
	for _, want := range []string{
		"AggregateBucketPerformance",
		"TrailingCoverageSummary",
		"Recent Signals",
		store.BucketIDP47H1,
		"BTCUSDT",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("text output missing %q:\n%s", want, textOut)
		}
	}

	// Verify JSON mode as well.
	outBuf.Reset()
	errBuf.Reset()
	if err := runShadowReportToWriter([]string{"--db", dbPath, "--since-hours", "168", "--json"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("runShadowReportToWriter(json): %v (stderr=%s)", err, errBuf.String())
	}
	var parsed shadowReportPayload
	if err := json.Unmarshal(outBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal json report: %v\n%s", err, outBuf.String())
	}
	if len(parsed.Performance) != 1 || parsed.Performance[0].BucketID != store.BucketIDP47H1 {
		t.Fatalf("unexpected JSON performance: %+v", parsed.Performance)
	}
	if len(parsed.RecentSignals) != 1 || parsed.RecentSignals[0].Symbol != "BTCUSDT" {
		t.Fatalf("unexpected JSON signals: %+v", parsed.RecentSignals)
	}

	// Confirm database bytes are untouched and no logger side-effect files exist.
	afterHash := fileSHA256(t, dbPath)
	if afterHash != beforeHash {
		t.Fatalf("read-only shadow-report mutated DB hash: before=%s after=%s", beforeHash, afterHash)
	}
	if _, statErr := os.Stat(filepath.Join(runWD, "data")); !os.IsNotExist(statErr) {
		t.Fatalf("expected shadow-report not to create data/ log dir in CWD")
	}
}
