package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupSQLiteOnline_ConcurrentWritesPassIntegrityCheck(t *testing.T) {
	tmpDir := t.TempDir()
	srcDBPath := filepath.Join(tmpDir, "live.db")

	st, err := New(srcDBPath)
	if err != nil {
		t.Fatalf("open temp sqlite Store: %v", err)
	}
	defer st.Close()

	var journalMode string
	if err := st.DB().QueryRow("PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "delete") {
		t.Fatalf("expected journal_mode=delete, got %q", journalMode)
	}

	t0 := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	oi := 12500.0
	// Seed one initial batch before concurrent writes start so even an immediate
	// snapshot is guaranteed to observe committed rows.
	if err := st.MarketData().SaveSnapshots([]MarketSnapshot{
		{CapturedAt: t0.Add(-5 * time.Minute), Symbol: "BTCUSDT", LastPrice: 99500, OpenInterest: &oi},
		{CapturedAt: t0.Add(-5 * time.Minute), Symbol: "ETHUSDT", LastPrice: 3850, OpenInterest: &oi},
	}); err != nil {
		t.Fatalf("seed initial snapshot batch: %v", err)
	}

	const totalBatches = 200
	midStreamReady := make(chan struct{})
	writerErrCh := make(chan error, 1)

	go func() {
		for i := 0; i < totalBatches; i++ {
			at := t0.Add(time.Duration(i) * 5 * time.Minute)
			batch := []MarketSnapshot{
				{
					CapturedAt:   at,
					Symbol:       "BTCUSDT",
					LastPrice:    100000 + float64(i),
					QuoteVolume:  1_000_000 + float64(i*1000),
					OpenInterest: &oi,
				},
				{
					CapturedAt:   at,
					Symbol:       "ETHUSDT",
					LastPrice:    3900 + float64(i)*0.5,
					QuoteVolume:  500_000 + float64(i*500),
					OpenInterest: &oi,
				},
			}
			if err := st.MarketData().SaveSnapshots(batch); err != nil {
				if i < 15 {
					close(midStreamReady)
				}
				writerErrCh <- err
				return
			}
			if i == 14 {
				close(midStreamReady)
			}
		}
		writerErrCh <- nil
	}()

	<-midStreamReady

	rawSecretKey := "super-secret-aes-256-key-do-not-persist-raw"
	expectedFP := DataKeyFingerprint(rawSecretKey)
	if len(expectedFP) != 16 {
		t.Fatalf("expected 16-char hex fingerprint, got %q", expectedFP)
	}

	dstPath := filepath.Join(tmpDir, "backups", "snapshot_online.db")
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	if err := st.BackupSQLiteOnline(ctx, dstPath, expectedFP); err != nil {
		t.Fatalf("BackupSQLiteOnline during concurrent writes: %v", err)
	}

	if wErr := <-writerErrCh; wErr != nil {
		t.Fatalf("concurrent SaveSnapshots writer failed: %v", wErr)
	}

	// Verify backup parent dir permissions (0700).
	parentInfo, err := os.Stat(filepath.Dir(dstPath))
	if err != nil {
		t.Fatalf("stat backup parent dir: %v", err)
	}
	if gotPerm := parentInfo.Mode().Perm(); gotPerm != 0o700 {
		t.Fatalf("backup parent dir perm = %04o, want 0700", gotPerm)
	}

	// Open dstPath read-only and verify PRAGMA integrity_check == "ok" and non-zero rows.
	roDB, err := sql.Open("sqlite", sqliteReadOnlyURI(dstPath))
	if err != nil {
		t.Fatalf("open backup db read-only: %v", err)
	}
	defer roDB.Close()

	var integrity string
	if err := roDB.QueryRowContext(ctx, "PRAGMA integrity_check;").Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check on backup: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, want \"ok\"", integrity)
	}

	// Confirm read-only enforcement rejects writes against the roURI handle.
	if _, wErr := roDB.ExecContext(ctx, "CREATE TABLE should_fail_ro (id INT);"); wErr == nil {
		t.Fatalf("expected read-only SQLite URI to reject writes, but CREATE TABLE succeeded")
	}

	var snapshotCount int64
	if err := roDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM market_snapshots;").Scan(&snapshotCount); err != nil {
		t.Fatalf("count market_snapshots in backup: %v", err)
	}
	if snapshotCount <= 0 {
		t.Fatalf("expected non-zero market_snapshots rows in backup, got %d", snapshotCount)
	}
	if snapshotCount%2 != 0 {
		t.Fatalf("expected atomic 2-row batch count in snapshot, got odd count %d", snapshotCount)
	}

	// Verify .meta.json permissions (0600) and contents.
	metaPath := dstPath + ".meta.json"
	metaInfo, err := os.Stat(metaPath)
	if err != nil {
		t.Fatalf("stat meta file: %v", err)
	}
	if gotPerm := metaInfo.Mode().Perm(); gotPerm != 0o600 {
		t.Fatalf("meta file perm = %04o, want 0600", gotPerm)
	}

	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read meta file: %v", err)
	}
	if strings.Contains(string(rawMeta), rawSecretKey) {
		t.Fatalf("raw key leaked into .meta.json")
	}

	var meta SQLiteBackupMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal meta json: %v", err)
	}
	if meta.QuickCheck != "ok" {
		t.Fatalf("meta.quick_check = %q, want \"ok\"", meta.QuickCheck)
	}
	if meta.SourceDBBytes <= 0 {
		t.Fatalf("meta.source_db_bytes = %d, want > 0", meta.SourceDBBytes)
	}
	if meta.DataKeySHA256Prefix16 == "" || meta.DataKeySHA256Prefix16 != expectedFP {
		t.Fatalf("meta.data_key_sha256_prefix16 = %q, want %q", meta.DataKeySHA256Prefix16, expectedFP)
	}
	if _, err := time.Parse(time.RFC3339, meta.CreatedAtUTC); err != nil {
		t.Fatalf("meta.created_at_utc = %q is not valid RFC3339: %v", meta.CreatedAtUTC, err)
	}
}

func TestBackupSQLiteOnline_PathValidationAndRawKeyNormalization(t *testing.T) {
	tmpDir := t.TempDir()
	srcDBPath := filepath.Join(tmpDir, "source.db")

	st, err := New(srcDBPath)
	if err != nil {
		t.Fatalf("open temp sqlite Store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Empty / whitespace / directory / traversal paths must fail.
	badPaths := []string{
		"",
		"   ",
		".",
		"..",
		"../escaped.db",
		tmpDir + string(filepath.Separator) + "nested" + string(filepath.Separator) + ".." + string(filepath.Separator) + "escaped.db",
		filepath.Join(tmpDir, "trailing") + string(filepath.Separator),
		srcDBPath, // same as active source DB
	}
	for _, bad := range badPaths {
		if err := st.BackupSQLiteOnline(ctx, bad, "0123456789abcdef"); err == nil {
			t.Fatalf("expected BackupSQLiteOnline to reject path %q, got nil", bad)
		}
	}

	// Passing a raw key directly must hash with "nofx-key-id-v1:" domain and never write raw key.
	rawKey := "raw-base64-key-material-dGVzdC1hZXMta2V5LTI1Ng=="
	sum := sha256.Sum256([]byte("nofx-key-id-v1:" + rawKey))
	wantPrefix := hex.EncodeToString(sum[:])[:16]
	if got := DataKeyFingerprint(rawKey); got != wantPrefix {
		t.Fatalf("DataKeyFingerprint = %q, want %q", got, wantPrefix)
	}

	validDst := filepath.Join(tmpDir, "valid", "snap1.db")
	if err := st.BackupSQLiteOnline(ctx, validDst, rawKey); err != nil {
		t.Fatalf("BackupSQLiteOnline(validDst): %v", err)
	}

	rawMeta, err := os.ReadFile(validDst + ".meta.json")
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	if strings.Contains(string(rawMeta), rawKey) {
		t.Fatalf("raw key leaked into .meta.json: %s", string(rawMeta))
	}
	var meta SQLiteBackupMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta.DataKeySHA256Prefix16 != wantPrefix {
		t.Fatalf("meta fingerprint = %q, want %q", meta.DataKeySHA256Prefix16, wantPrefix)
	}

	// Existing destination path must be rejected without clobbering existing snapshot.
	if err := st.BackupSQLiteOnline(ctx, validDst, wantPrefix); err == nil {
		t.Fatalf("expected existing destination %q to be rejected", validDst)
	}
}
