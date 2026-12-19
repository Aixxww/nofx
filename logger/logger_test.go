package logger

import (
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoggerInitBridgesStdlibLogPrintfToPersistentOutput(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	origStdOut := stdlog.Writer()
	origStdFlags := stdlog.Flags()

	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir temp dir: %v", err)
	}
	t.Cleanup(func() {
		Shutdown()
		stdlog.SetOutput(origStdOut)
		stdlog.SetFlags(origStdFlags)
		_ = os.Chdir(origWD)
	})

	if err := Init(&Config{Level: "info"}); err != nil {
		t.Fatalf("logger.Init: %v", err)
	}

	const wantFlags = stdlog.LstdFlags | stdlog.LUTC
	if gotFlags := stdlog.Flags(); gotFlags&wantFlags != wantFlags {
		t.Fatalf("expected stdlib log flags to include LstdFlags|LUTC (%d), got %d", wantFlags, gotFlags)
	}

	Infof("logrus-persistent-check-%d", 101)
	stdlog.Printf("[FLOW-TELEMETRY] cycle=7 ws_comp=98.4%% universe=decoupled")
	stdlog.Printf("[CRITICAL][418-BAN] binancegate cooldown active")

	matches, err := filepath.Glob(filepath.Join(tmpDir, "data", "nofx_*.log"))
	if err != nil {
		t.Fatalf("glob log files: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected 1 persistent log file in data/, found %v", matches)
	}

	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read persistent log file: %v", err)
	}
	content := string(raw)

	for _, marker := range []string{
		"logrus-persistent-check-101",
		"[FLOW-TELEMETRY] cycle=7 ws_comp=98.4% universe=decoupled",
		"[CRITICAL][418-BAN] binancegate cooldown active",
	} {
		if !strings.Contains(content, marker) {
			t.Fatalf("persistent log %s missing %q; content:\n%s", matches[0], marker, content)
		}
	}

	// Shutdown must detach file output cleanly so later stdlib logs do not write
	// to a closed file handle.
	Shutdown()
	stdlog.Printf("post-shutdown-stdlib-line")

	rawAfter, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read persistent log after shutdown: %v", err)
	}
	if strings.Contains(string(rawAfter), "post-shutdown-stdlib-line") {
		t.Fatalf("expected post-shutdown stdlib log not to append to closed file")
	}
}

func TestLoggerRotationCapsSizeAndFileCount(t *testing.T) {
	dir := t.TempDir()
	rw, err := newRotatingFileWriter(dir, 180, 5)
	if err != nil {
		t.Fatalf("newRotatingFileWriter: %v", err)
	}
	t.Cleanup(func() { _ = rw.Close() })

	fixedDay := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tick := 0
	rw.nowFunc = func() time.Time {
		tick++
		return fixedDay.Add(time.Duration(tick) * time.Second)
	}

	line := []byte(strings.Repeat("x", 99) + "\n") // 100 bytes per line; rotates after every 1 line
	for i := 0; i < 12; i++ {
		if _, err := rw.Write(line); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	matches, err := filepath.Glob(filepath.Join(dir, "nofx_*.log"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) > 5 {
		t.Fatalf("expected at most 5 rotated log files, got %d (%v)", len(matches), matches)
	}
	if len(matches) < 2 {
		t.Fatalf("expected rotation to produce multiple log files, got %d (%v)", len(matches), matches)
	}
	for _, m := range matches {
		info, statErr := os.Stat(m)
		if statErr != nil {
			t.Fatalf("stat %s: %v", m, statErr)
		}
		if info.Size() > 180 {
			t.Fatalf("log file %s exceeded 180B cap: %d", m, info.Size())
		}
	}
}

func TestLoggerFileLogDisabledViaEnv(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	origStdOut := stdlog.Writer()
	origStdFlags := stdlog.Flags()

	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		Shutdown()
		stdlog.SetOutput(origStdOut)
		stdlog.SetFlags(origStdFlags)
		_ = os.Chdir(origWD)
	})

	t.Setenv("NOFX_FILE_LOG", "false")
	if err := Init(&Config{Level: "info"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	Infof("stdout-only-line")

	if _, statErr := os.Stat(filepath.Join(tmpDir, "data")); !os.IsNotExist(statErr) {
		t.Fatalf("expected NOFX_FILE_LOG=false not to create data/ log directory")
	}
}
