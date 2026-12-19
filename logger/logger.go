package logger

import (
	"fmt"
	"io"
	stdlog "log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	defaultLogMaxBytes int64 = 25 * 1024 * 1024 // 25 MB per file
	defaultLogMaxFiles       = 5                // keep at most 5 files (active + 4 rotated)
)

var (
	// Log is the global logger instance
	Log *logrus.Logger
	// logWriter holds the active rotating log file writer
	logWriter *rotatingFileWriter
	logMu     sync.Mutex
)

type rotatingFileWriter struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	maxFiles int
	nowFunc  func() time.Time
	curDate  string
	curSize  int64
	file     *os.File
	seq      int
	closed   bool
}

func isFileLogEnabled() bool {
	v := strings.TrimSpace(os.Getenv("NOFX_FILE_LOG"))
	if v == "" {
		return true
	}
	return !strings.EqualFold(v, "false") && v != "0" && !strings.EqualFold(v, "no")
}

func newRotatingFileWriter(dir string, maxBytes int64, maxFiles int) (*rotatingFileWriter, error) {
	if maxBytes <= 0 {
		maxBytes = defaultLogMaxBytes
	}
	if maxFiles <= 0 {
		maxFiles = defaultLogMaxFiles
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	rw := &rotatingFileWriter{
		dir:      dir,
		maxBytes: maxBytes,
		maxFiles: maxFiles,
		nowFunc:  time.Now,
	}
	if err := rw.openActiveLocked(rw.nowFunc()); err != nil {
		return nil, err
	}
	return rw, nil
}

func (w *rotatingFileWriter) activePath(dateStr string) string {
	return filepath.Join(w.dir, fmt.Sprintf("nofx_%s.log", dateStr))
}

func (w *rotatingFileWriter) openActiveLocked(now time.Time) error {
	dateStr := now.Format("2006-01-02")
	path := w.activePath(dateStr)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	var size int64
	if info, statErr := f.Stat(); statErr == nil {
		size = info.Size()
	}
	w.curDate = dateStr
	w.curSize = size
	w.file = f
	w.pruneOldLogsLocked(path)
	return nil
}

func (w *rotatingFileWriter) rotateLocked(now time.Time) error {
	oldPath := ""
	if w.file != nil {
		oldPath = w.file.Name()
		_ = w.file.Close()
		w.file = nil
	}
	dateStr := now.Format("2006-01-02")
	// When rotating within the same day due to size, move the full file to a
	// timestamped archive name before opening a fresh daily file.
	if oldPath != "" && w.curDate == dateStr {
		w.seq++
		archiveName := fmt.Sprintf("nofx_%s_%s_%03d.log", dateStr, now.Format("150405"), w.seq)
		archivePath := filepath.Join(w.dir, archiveName)
		_ = os.Rename(oldPath, archivePath)
	}
	return w.openActiveLocked(now)
}

func (w *rotatingFileWriter) pruneOldLogsLocked(activePath string) {
	if w.maxFiles <= 0 {
		return
	}
	matches, err := filepath.Glob(filepath.Join(w.dir, "nofx_*.log"))
	if err != nil || len(matches) <= w.maxFiles {
		return
	}
	type logEntry struct {
		path    string
		modTime time.Time
	}
	others := make([]logEntry, 0, len(matches))
	for _, m := range matches {
		if m == activePath {
			continue
		}
		var mt time.Time
		if info, err := os.Stat(m); err == nil {
			mt = info.ModTime()
		}
		others = append(others, logEntry{path: m, modTime: mt})
	}
	keepArchived := w.maxFiles - 1
	if keepArchived < 0 {
		keepArchived = 0
	}
	if len(others) <= keepArchived {
		return
	}
	// Newest first; tie-break by filename descending so higher sequence/time wins.
	sort.Slice(others, func(i, j int) bool {
		if !others[i].modTime.Equal(others[j].modTime) {
			return others[i].modTime.After(others[j].modTime)
		}
		return others[i].path > others[j].path
	})
	for _, stale := range others[keepArchived:] {
		_ = os.Remove(stale.path)
	}
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return 0, os.ErrClosed
	}
	now := w.nowFunc()
	today := now.Format("2006-01-02")
	if today != w.curDate || (w.curSize > 0 && w.curSize+int64(len(p)) > w.maxBytes) {
		if err := w.rotateLocked(now); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.curSize += int64(n)
	return n, err
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// compactFormatter is a custom formatter for cleaner log output
type compactFormatter struct {
	logrus.TextFormatter
}

func (f *compactFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	level := strings.ToUpper(entry.Level.String())[0:4]
	timestamp := entry.Time.Format("01-02 15:04:05")

	// Skip frames to find actual caller (skip logrus + our wrapper functions)
	caller := ""
	for i := 3; i < 10; i++ {
		_, file, line, ok := runtime.Caller(i)
		if !ok {
			break
		}
		// Skip logrus internal and our logger.go
		if !strings.Contains(file, "logrus") && !strings.HasSuffix(file, "logger/logger.go") {
			// Get package name from path (e.g., "nofx/manager/trader_manager.go" -> "manager")
			dir := filepath.Dir(file)
			pkg := filepath.Base(dir)
			caller = fmt.Sprintf("%s/%s:%d", pkg, filepath.Base(file), line)
			break
		}
	}

	msg := fmt.Sprintf("%s [%s] %s %s\n", timestamp, level, caller, entry.Message)
	return []byte(msg), nil
}

func init() {
	// Auto-initialize default logger to ensure it works before Init is called
	Log = logrus.New()
	Log.SetLevel(logrus.InfoLevel)
	Log.SetFormatter(&compactFormatter{})
	Log.SetOutput(os.Stdout)
}

// ============================================================================
// Initialization functions
// ============================================================================

// Init initializes the global logger
// If config is nil, uses default configuration (console output, info level)
func Init(cfg *Config) error {
	logMu.Lock()
	defer logMu.Unlock()

	prevWriter := logWriter
	logWriter = nil

	Log = logrus.New()

	// Use default values if no config provided
	if cfg == nil {
		cfg = &Config{Level: "info"}
	}

	// Set default values
	cfg.SetDefaults()

	// Set log level
	level, err := logrus.ParseLevel(cfg.Level)
	if err != nil {
		level = logrus.InfoLevel
	}
	Log.SetLevel(level)

	// Set compact formatter
	Log.SetFormatter(&compactFormatter{})

	// Setup log file output (write to both stdout and rotated file when NOFX_FILE_LOG != false)
	if isFileLogEnabled() {
		if rw, err := newRotatingFileWriter("data", defaultLogMaxBytes, defaultLogMaxFiles); err == nil {
			logWriter = rw
			Log.SetOutput(io.MultiWriter(os.Stdout, rw))
		} else {
			Log.SetOutput(os.Stdout)
		}
	} else {
		Log.SetOutput(os.Stdout)
	}

	// Bridge standard library log.Printf (used by localdata, binancegate,
	// aggTrade, tracker, costmap, and notify) into the persistent log stream.
	stdlog.SetOutput(Log.Out)
	stdlog.SetFlags(stdlog.LstdFlags | stdlog.LUTC)

	if prevWriter != nil {
		_ = prevWriter.Close()
	}

	Log.SetReportCaller(true)

	return nil
}

// InitWithSimpleConfig initializes logger with simplified config
// Suitable for scenarios that only need basic functionality
func InitWithSimpleConfig(level string) error {
	return Init(&Config{Level: level})
}

// Shutdown gracefully shuts down the logger
func Shutdown() {
	logMu.Lock()
	defer logMu.Unlock()
	stdlog.SetOutput(os.Stdout)
	if Log != nil {
		Log.SetOutput(os.Stdout)
	}
	if logWriter != nil {
		_ = logWriter.Close()
		logWriter = nil
	}
}

// ============================================================================
// Logging functions
// ============================================================================

// WithFields creates logger entry with fields
func WithFields(fields logrus.Fields) *logrus.Entry {
	return Log.WithFields(fields)
}

// WithField creates logger entry with a single field
func WithField(key string, value interface{}) *logrus.Entry {
	return Log.WithField(key, value)
}

// add debug, info, warn
func Debug(args ...interface{}) {
	Log.Debug(args...)
}

func Info(args ...interface{}) {
	Log.Info(args...)
}

func Warn(args ...interface{}) {
	Log.Warn(args...)
}

func Debugf(format string, args ...interface{}) {
	Log.Debugf(format, args...)
}

func Infof(format string, args ...interface{}) {
	Log.Infof(format, args...)
}

func Warnf(format string, args ...interface{}) {
	Log.Warnf(format, args...)
}

func Error(args ...interface{}) {
	Log.Error(args...)
}

func Errorf(format string, args ...interface{}) {
	Log.Errorf(format, args...)
}

func Fatal(args ...interface{}) {
	Log.Fatal(args...)
}

func Fatalf(format string, args ...interface{}) {
	Log.Fatalf(format, args...)
}

func Panic(args ...interface{}) {
	Log.Panic(args...)
}

func Panicf(format string, args ...interface{}) {
	Log.Panicf(format, args...)
}

// ============================================================================
// MCP Logger adapter
// ============================================================================

// MCPLogger adapter that allows MCP package to use the global logger
// Implements mcp.Logger interface
type MCPLogger struct{}

// NewMCPLogger creates MCP log adapter
func NewMCPLogger() *MCPLogger {
	return &MCPLogger{}
}

func (l *MCPLogger) Debugf(format string, args ...any) {
	Log.Debugf(format, args...)
}

func (l *MCPLogger) Infof(format string, args ...any) {
	Log.Infof(format, args...)
}

func (l *MCPLogger) Warnf(format string, args ...any) {
	Log.Warnf(format, args...)
}

func (l *MCPLogger) Errorf(format string, args ...any) {
	Log.Errorf(format, args...)
}
