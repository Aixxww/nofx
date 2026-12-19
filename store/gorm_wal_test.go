package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteInitGormEnablesWALAndJournalSizeLimit(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "wal-gorm.db")

	gdb, err := InitGorm(dbPath)
	if err != nil {
		t.Fatalf("InitGorm: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("gdb.DB(): %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	var journalMode string
	if err := gdb.Raw("PRAGMA journal_mode;").Scan(&journalMode).Error; err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("InitGorm journal_mode = %q, want wal", journalMode)
	}

	var syncMode int
	if err := gdb.Raw("PRAGMA synchronous;").Scan(&syncMode).Error; err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if syncMode != 1 {
		t.Fatalf("InitGorm synchronous = %d, want 1 (NORMAL)", syncMode)
	}

	var busyTimeout int
	if err := gdb.Raw("PRAGMA busy_timeout;").Scan(&busyTimeout).Error; err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 10000 {
		t.Fatalf("InitGorm busy_timeout = %d, want 10000", busyTimeout)
	}

	var autoCheckpoint int
	if err := gdb.Raw("PRAGMA wal_autocheckpoint;").Scan(&autoCheckpoint).Error; err != nil {
		t.Fatalf("PRAGMA wal_autocheckpoint: %v", err)
	}
	if autoCheckpoint != 1000 {
		t.Fatalf("InitGorm wal_autocheckpoint = %d, want 1000", autoCheckpoint)
	}

	var journalSizeLimit int64
	if err := gdb.Raw("PRAGMA journal_size_limit;").Scan(&journalSizeLimit).Error; err != nil {
		t.Fatalf("PRAGMA journal_size_limit: %v", err)
	}
	if journalSizeLimit != 67108864 {
		t.Fatalf("InitGorm journal_size_limit = %d, want 67108864", journalSizeLimit)
	}

	var foreignKeys int
	if err := gdb.Raw("PRAGMA foreign_keys;").Scan(&foreignKeys).Error; err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("InitGorm foreign_keys = %d, want 1", foreignKeys)
	}

	// Verify openSQLite via NewDBDriver configures identical WAL + limits.
	drvPath := filepath.Join(dir, "wal-driver.db")
	drv, err := NewDBDriver(DBConfig{Type: DBTypeSQLite, Path: drvPath})
	if err != nil {
		t.Fatalf("NewDBDriver: %v", err)
	}
	t.Cleanup(func() { _ = drv.Close() })

	var drvJM string
	if err := drv.DB().QueryRow("PRAGMA journal_mode;").Scan(&drvJM); err != nil {
		t.Fatalf("driver PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(drvJM, "wal") {
		t.Fatalf("driver journal_mode = %q, want wal", drvJM)
	}
	var drvSync, drvBusy, drvAC int
	var drvLimit int64
	if err := drv.DB().QueryRow("PRAGMA synchronous;").Scan(&drvSync); err != nil {
		t.Fatalf("driver PRAGMA synchronous: %v", err)
	}
	if err := drv.DB().QueryRow("PRAGMA busy_timeout;").Scan(&drvBusy); err != nil {
		t.Fatalf("driver PRAGMA busy_timeout: %v", err)
	}
	if err := drv.DB().QueryRow("PRAGMA wal_autocheckpoint;").Scan(&drvAC); err != nil {
		t.Fatalf("driver PRAGMA wal_autocheckpoint: %v", err)
	}
	if err := drv.DB().QueryRow("PRAGMA journal_size_limit;").Scan(&drvLimit); err != nil {
		t.Fatalf("driver PRAGMA journal_size_limit: %v", err)
	}
	if drvSync != 1 || drvBusy != 10000 || drvAC != 1000 || drvLimit != 67108864 {
		t.Fatalf("driver pragmas mismatch: sync=%d busy=%d ac=%d limit=%d", drvSync, drvBusy, drvAC, drvLimit)
	}
}
