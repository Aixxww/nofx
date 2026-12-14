package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"nofx/api"
	"nofx/auth"
	"nofx/crypto"
	"nofx/manager"
	"nofx/notify"
	"nofx/store"
)

type recordingStopManager struct {
	onStop func()
}

func (m *recordingStopManager) StopAll() {
	if m.onStop != nil {
		m.onStop()
	}
}

type delayedShutdownSink struct {
	delay  time.Duration
	onDone func()
}

func (s *delayedShutdownSink) Notify(notify.Event) {
	time.Sleep(s.delay)
	if s.onDone != nil {
		s.onDone()
	}
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitHTTPReady(url string, timeout time.Duration) error {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("server at %s did not become ready within %v", url, timeout)
}

func TestHelperRunMainProcess(t *testing.T) {
	if os.Getenv("NOFX_TEST_RUN_MAIN") != "1" {
		return
	}
	// Strip "-test.*" flags so main.go does not treat os.Args[1] as DBPath.
	os.Args = []string{"nofx"}
	main()
	os.Exit(0)
}

func TestGracefulShutdownDrainsWorkersAndIgnoresErrServerClosed(t *testing.T) {
	if isFatalServerStartError(nil) {
		t.Fatal("nil error must not be treated as fatal server error")
	}
	if isFatalServerStartError(http.ErrServerClosed) {
		t.Fatal("http.ErrServerClosed must not be treated as fatal server error")
	}
	if isFatalServerStartError(fmt.Errorf("wrapped: %w", http.ErrServerClosed)) {
		t.Fatal("wrapped http.ErrServerClosed must not be treated as fatal server error")
	}
	if !isFatalServerStartError(errors.New("bind: address already in use")) {
		t.Fatal("real listen failure must be treated as fatal server error")
	}

	t.Run("drains_http_traders_bg_workers_and_notify_before_closing_store", func(t *testing.T) {
		privPEM, _, err := crypto.GenerateKeyPair()
		if err != nil {
			t.Fatalf("GenerateKeyPair: %v", err)
		}
		rawKey := make([]byte, 32)
		for i := range rawKey {
			rawKey[i] = byte(i + 1)
		}
		t.Setenv(crypto.EnvRSAPrivateKey, privPEM)
		t.Setenv("DATA_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(rawKey))
		t.Setenv("NOFX_API_BIND_ADDRESS", "127.0.0.1")
		auth.SetJWTSecret("0123456789abcdef0123456789abcdef0123456789abcdef")

		cryptoSvc, err := crypto.NewCryptoService()
		if err != nil {
			t.Fatalf("NewCryptoService: %v", err)
		}
		crypto.SetGlobalCryptoService(cryptoSvc)

		tmpDir := t.TempDir()
		st, err := store.New(filepath.Join(tmpDir, "shutdown.db"))
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		var storeClosed atomic.Bool

		port := freeLocalPort(t)
		srv := api.NewServer(manager.NewTraderManager(), st, cryptoSvc, port)

		serverExitErrCh := make(chan error, 1)
		var fatalTriggered atomic.Bool
		go func() {
			err := srv.Start()
			if isFatalServerStartError(err) {
				fatalTriggered.Store(true)
			}
			serverExitErrCh <- err
		}()

		healthURL := fmt.Sprintf("http://127.0.0.1:%d/api/health", port)
		if err := waitHTTPReady(healthURL, 5*time.Second); err != nil {
			t.Fatalf("API server failed to start: %v", err)
		}

		var seqMu sync.Mutex
		var events []string
		record := func(ev string) {
			seqMu.Lock()
			events = append(events, ev)
			seqMu.Unlock()
		}

		var bgWg sync.WaitGroup
		var bgWriteErr atomic.Value

		startMockWorker := func(name string, doSQLiteWriteOnCancel bool) context.CancelFunc {
			ctx, cancel := context.WithCancel(context.Background())
			bgWg.Add(1)
			go func() {
				defer bgWg.Done()
				<-ctx.Done()
				time.Sleep(25 * time.Millisecond)
				if doSQLiteWriteOnCancel {
					if storeClosed.Load() {
						bgWriteErr.Store(errors.New("store closed before bgWg worker finished"))
					} else if err := st.SetSystemConfig("shutdown.worker."+name, "flushed"); err != nil {
						bgWriteErr.Store(err)
					}
				}
				record("bg_done:" + name)
			}()
			return cancel
		}

		stopMarket := startMockWorker("market", true)
		stopScorer := startMockWorker("scorer", false)
		stopCostmap := startMockWorker("costmap", false)
		stopShadow := startMockWorker("shadow", true)

		dispatcher := notify.NewDispatcher(16)
		dispatcher.Register(&delayedShutdownSink{
			delay: 25 * time.Millisecond,
			onDone: func() {
				if storeClosed.Load() {
					bgWriteErr.Store(errors.New("store closed before notify sink finished"))
				}
				record("notify_delivered")
			},
		})
		dispatcher.Emit(notify.Event{Kind: notify.KindTraderError, UserID: "u1", Err: "drain-check"})

		tm := &recordingStopManager{
			onStop: func() { record("traders_stopped") },
		}

		runGracefulShutdown(shutdownDeps{
			server:           srv,
			traderManager:    tm,
			stopMarketData:   stopMarket,
			stopScorer:       stopScorer,
			stopCostmap:      stopCostmap,
			stopBucketShadow: stopShadow,
			bgWg:             &bgWg,
			bgTimeout:        5 * time.Second,
			notifyTimeout:    2 * time.Second,
			notifyShutdown:   dispatcher.Shutdown,
			closeStore: func() error {
				// Verify persisted worker writes landed cleanly prior to close.
				val, err := st.GetSystemConfig("shutdown.worker.shadow")
				if err != nil || val != "flushed" {
					bgWriteErr.Store(fmt.Errorf("expected shadow flush before st.Close, val=%q err=%v", val, err))
				}
				storeClosed.Store(true)
				record("store_closed")
				return st.Close()
			},
			shutdownLogger: func() {
				record("logger_shutdown")
			},
		})

		select {
		case exitErr := <-serverExitErrCh:
			if !errors.Is(exitErr, http.ErrServerClosed) {
				t.Fatalf("expected server.Start() to return http.ErrServerClosed, got %v", exitErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("server.Start() goroutine did not return after server.Shutdown()")
		}
		if fatalTriggered.Load() {
			t.Fatal("isFatalServerStartError triggered on graceful server.Shutdown()")
		}
		if v := bgWriteErr.Load(); v != nil {
			t.Fatalf("background/notify drain violated store lifecycle: %v", v)
		}

		seqMu.Lock()
		got := append([]string(nil), events...)
		seqMu.Unlock()

		indexOf := func(prefix string) int {
			for i, s := range got {
				if strings.HasPrefix(s, prefix) {
					return i
				}
			}
			return -1
		}
		tradersIdx := indexOf("traders_stopped")
		shadowIdx := indexOf("bg_done:shadow")
		marketIdx := indexOf("bg_done:market")
		notifyIdx := indexOf("notify_delivered")
		storeIdx := indexOf("store_closed")
		loggerIdx := indexOf("logger_shutdown")

		if tradersIdx < 0 || shadowIdx < 0 || marketIdx < 0 || notifyIdx < 0 || storeIdx < 0 || loggerIdx < 0 {
			t.Fatalf("missing expected shutdown lifecycle steps in %v", got)
		}
		if !(tradersIdx < shadowIdx && shadowIdx < storeIdx && marketIdx < storeIdx && notifyIdx < storeIdx && storeIdx < loggerIdx) {
			t.Fatalf("shutdown ordering violated: %v", got)
		}
	})

	t.Run("SIGTERM_on_main_process_exits_0_and_logs_safe_shutdown", func(t *testing.T) {
		tmpDir := t.TempDir()
		port := freeLocalPort(t)
		privPEM, _, err := crypto.GenerateKeyPair()
		if err != nil {
			t.Fatalf("GenerateKeyPair: %v", err)
		}
		rawKey := make([]byte, 32)
		for i := range rawKey {
			rawKey[i] = byte(0xA0 + i)
		}

		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperRunMainProcess$")
		cmd.Dir = tmpDir
		cmd.Env = append(os.Environ(),
			"NOFX_TEST_RUN_MAIN=1",
			"RSA_PRIVATE_KEY="+privPEM,
			"JWT_SECRET=9f8e7d6c5b4a392817263544536271809f8e7d6c5b4a3928",
			"DATA_ENCRYPTION_KEY="+base64.StdEncoding.EncodeToString(rawKey),
			"DB_TYPE=sqlite",
			"DB_PATH="+filepath.Join(tmpDir, "data", "data.db"),
			fmt.Sprintf("API_SERVER_PORT=%d", port),
			"NOFX_API_BIND_ADDRESS=127.0.0.1",
			"BUCKET_SHADOW_ENABLED=false",
			// Isolate external network calls so unit test never touches live Binance endpoints.
			"HTTP_PROXY=http://127.0.0.1:1",
			"HTTPS_PROXY=http://127.0.0.1:1",
			"NO_PROXY=127.0.0.1,localhost",
		)
		outBytes := &strings.Builder{}
		var outMu sync.Mutex
		writer := writerFunc(func(p []byte) (int, error) {
			outMu.Lock()
			outBytes.Write(p)
			outMu.Unlock()
			return len(p), nil
		})
		cmd.Stdout = writer
		cmd.Stderr = writer

		if err := cmd.Start(); err != nil {
			t.Fatalf("start main subprocess: %v", err)
		}

		healthURL := fmt.Sprintf("http://127.0.0.1:%d/api/health", port)
		if err := waitHTTPReady(healthURL, 45*time.Second); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			outMu.Lock()
			logs := outBytes.String()
			outMu.Unlock()
			t.Fatalf("subprocess /api/health never became ready: %v\noutput:\n%s", err, logs)
		}

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("send SIGTERM: %v", err)
		}

		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()

		select {
		case err := <-waitCh:
			outMu.Lock()
			logs := outBytes.String()
			outMu.Unlock()
			if err != nil {
				t.Fatalf("expected SIGTERM exit code 0, got err=%v\noutput:\n%s", err, logs)
			}
			if !strings.Contains(logs, "✅ System shut down safely") {
				t.Fatalf("expected safe shutdown message in stdout, got:\n%s", logs)
			}
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("subprocess did not exit within 15s of SIGTERM")
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
