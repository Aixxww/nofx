package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const dataKeyFingerprintDomain = "nofx-key-id-v1:"

// SQLiteBackupMeta records verification and encryption-key identity metadata
// in `<dstPath>.meta.json` alongside an online SQLite backup.
type SQLiteBackupMeta struct {
	CreatedAtUTC          string `json:"created_at_utc"`
	SourceDBBytes         int64  `json:"source_db_bytes"`
	QuickCheck            string `json:"quick_check"`
	DataKeySHA256Prefix16 string `json:"data_key_sha256_prefix16"`
}

// DataKeyFingerprint computes the 16-character lowercase hex prefix of
// sha256("nofx-key-id-v1:" + key) so backups can be paired with their
// DATA_ENCRYPTION_KEY identity without ever recording raw key material.
func DataKeyFingerprint(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(dataKeyFingerprintDomain + trimmed))
	return hex.EncodeToString(sum[:])[:16]
}

func isLowerHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func normalizeDataKeyFingerprint(dataKeyFingerprint string) string {
	trimmed := strings.TrimSpace(dataKeyFingerprint)
	if trimmed == "" {
		if envKey := strings.TrimSpace(os.Getenv("DATA_ENCRYPTION_KEY")); envKey != "" {
			return DataKeyFingerprint(envKey)
		}
		return ""
	}
	if isLowerHex16(trimmed) {
		return trimmed
	}
	return DataKeyFingerprint(trimmed)
}

func validateAndPrepareBackupDst(dstPath string) (string, error) {
	if strings.TrimSpace(dstPath) == "" {
		return "", errors.New("backup destination path cannot be empty")
	}
	if strings.ContainsRune(dstPath, 0) {
		return "", errors.New("backup destination path contains NUL byte")
	}
	if strings.HasSuffix(dstPath, "/") || strings.HasSuffix(dstPath, string(filepath.Separator)) {
		return "", fmt.Errorf("backup destination path must be a file, not a directory: %q", dstPath)
	}

	// Reject any '..' traversal segment before filepath.Clean collapses it.
	for _, part := range strings.Split(filepath.ToSlash(dstPath), "/") {
		if part == ".." {
			return "", fmt.Errorf("backup destination path traversal is not allowed: %q", dstPath)
		}
	}

	cleaned := filepath.Clean(dstPath)
	if cleaned == "." || cleaned == ".." || cleaned == string(filepath.Separator) {
		return "", fmt.Errorf("invalid backup destination path: %q", dstPath)
	}
	for _, part := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if part == ".." {
			return "", fmt.Errorf("backup destination path traversal is not allowed: %q", dstPath)
		}
	}

	absDst, err := filepath.Abs(cleaned)
	if err != nil {
		return "", fmt.Errorf("resolve backup destination path: %w", err)
	}

	parentDir := filepath.Dir(absDst)
	parentCreated := false
	if _, statErr := os.Stat(parentDir); errors.Is(statErr, os.ErrNotExist) {
		parentCreated = true
	}
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup parent directory: %w", err)
	}
	if parentCreated {
		if err := os.Chmod(parentDir, 0o700); err != nil {
			return "", fmt.Errorf("chmod backup parent directory: %w", err)
		}
	}

	if _, err := os.Lstat(absDst); err == nil {
		return "", fmt.Errorf("backup destination path already exists: %s", dstPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat backup destination path: %w", err)
	}

	metaPath := absDst + ".meta.json"
	if _, err := os.Lstat(metaPath); err == nil {
		return "", fmt.Errorf("backup metadata path already exists: %s.meta.json", dstPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat backup metadata path: %w", err)
	}

	return absDst, nil
}

func inspectSQLiteSource(ctx context.Context, sqlDB *sql.DB) (mainFile string, sizeBytes int64, err error) {
	rows, qErr := sqlDB.QueryContext(ctx, "PRAGMA database_list;")
	if qErr != nil {
		return "", 0, fmt.Errorf("query sqlite database_list: %w", qErr)
	}
	for rows.Next() {
		var seq int
		var name, file string
		if sErr := rows.Scan(&seq, &name, &file); sErr != nil {
			_ = rows.Close()
			return "", 0, fmt.Errorf("scan sqlite database_list: %w", sErr)
		}
		if name == "main" {
			mainFile = file
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return "", 0, fmt.Errorf("iterate sqlite database_list: %w", rErr)
	}
	_ = rows.Close()

	if mainFile != "" {
		if fi, statErr := os.Stat(mainFile); statErr == nil {
			sizeBytes = fi.Size()
		}
	}
	if sizeBytes == 0 {
		var pageCount, pageSize int64
		if err := sqlDB.QueryRowContext(ctx, "PRAGMA page_count;").Scan(&pageCount); err != nil {
			return mainFile, 0, fmt.Errorf("query sqlite page_count: %w", err)
		}
		if err := sqlDB.QueryRowContext(ctx, "PRAGMA page_size;").Scan(&pageSize); err != nil {
			return mainFile, 0, fmt.Errorf("query sqlite page_size: %w", err)
		}
		sizeBytes = pageCount * pageSize
	}
	return mainFile, sizeBytes, nil
}

func sqliteReadOnlyURI(absPath string) string {
	return (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "mode=ro",
	}).String()
}

func verifySQLiteQuickCheckReadOnly(ctx context.Context, absDst string) error {
	roDB, err := sql.Open("sqlite", sqliteReadOnlyURI(absDst))
	if err != nil {
		return fmt.Errorf("open backup read-only: %w", err)
	}
	defer roDB.Close()
	roDB.SetMaxOpenConns(1)

	rows, err := roDB.QueryContext(ctx, "PRAGMA quick_check;")
	if err != nil {
		return fmt.Errorf("run PRAGMA quick_check on backup: %w", err)
	}
	defer rows.Close()

	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("scan PRAGMA quick_check result: %w", err)
		}
		results = append(results, strings.TrimSpace(line))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate PRAGMA quick_check results: %w", err)
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("backup failed PRAGMA quick_check: %v", results)
	}
	return nil
}

func writeBackupMetaFile(metaPath string, meta SQLiteBackupMeta) error {
	payload, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal backup metadata: %w", err)
	}
	payload = append(payload, '\n')

	f, err := os.OpenFile(metaPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create backup metadata file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(metaPath)
		return fmt.Errorf("chmod backup metadata file: %w", err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(metaPath)
		return fmt.Errorf("write backup metadata file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(metaPath)
		return fmt.Errorf("sync backup metadata file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(metaPath)
		return fmt.Errorf("close backup metadata file: %w", err)
	}
	return nil
}

// BackupSQLiteOnline takes a consistent online snapshot of the live SQLite
// database into dstPath via `VACUUM INTO`, verifies `PRAGMA quick_check == "ok"`
// through a separate read-only database/sql handle, and writes
// `<dstPath>.meta.json` (0600) pairing the snapshot with the SHA-256 prefix
// fingerprint of DATA_ENCRYPTION_KEY.
func (s *Store) BackupSQLiteOnline(ctx context.Context, dstPath string, dataKeyFingerprint string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return errors.New("store is nil")
	}
	if s.gdb != nil && s.gdb.Dialector != nil && s.gdb.Dialector.Name() != "sqlite" {
		return fmt.Errorf("online SQLite backup is unsupported on %s dialector", s.gdb.Dialector.Name())
	}
	if s.driver != nil && s.driver.Type != "" && s.driver.Type != DBTypeSQLite {
		return fmt.Errorf("online SQLite backup is unsupported on %s driver", s.driver.Type)
	}

	sqlDB := s.db
	if sqlDB == nil && s.gdb != nil {
		var err error
		sqlDB, err = s.gdb.DB()
		if err != nil {
			return fmt.Errorf("resolve underlying sql.DB: %w", err)
		}
	}
	if sqlDB == nil {
		return errors.New("store sql.DB is nil")
	}

	absDst, err := validateAndPrepareBackupDst(dstPath)
	if err != nil {
		return err
	}

	srcFile, srcBytes, err := inspectSQLiteSource(ctx, sqlDB)
	if err != nil {
		return err
	}
	if srcFile != "" {
		if absSrc, absErr := filepath.Abs(filepath.Clean(srcFile)); absErr == nil && absSrc == absDst {
			return errors.New("backup destination path cannot match active source database")
		}
	}

	if _, err := sqlDB.ExecContext(ctx, "VACUUM INTO ?", absDst); err != nil {
		_ = os.Remove(absDst)
		return fmt.Errorf("execute sqlite VACUUM INTO: %w", err)
	}
	_ = os.Chmod(absDst, 0o600)

	if err := verifySQLiteQuickCheckReadOnly(ctx, absDst); err != nil {
		_ = os.Remove(absDst)
		return err
	}

	// Re-stat source file if available so source_db_bytes reflects the post-snapshot size.
	if srcFile != "" {
		if fi, statErr := os.Stat(srcFile); statErr == nil && fi.Size() > 0 {
			srcBytes = fi.Size()
		}
	}

	meta := SQLiteBackupMeta{
		CreatedAtUTC:          time.Now().UTC().Format(time.RFC3339),
		SourceDBBytes:         srcBytes,
		QuickCheck:            "ok",
		DataKeySHA256Prefix16: normalizeDataKeyFingerprint(dataKeyFingerprint),
	}
	if err := writeBackupMetaFile(absDst+".meta.json", meta); err != nil {
		_ = os.Remove(absDst)
		return err
	}

	return nil
}
