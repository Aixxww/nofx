package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nofx/auth"
	"nofx/config"
	"nofx/crypto"
	"nofx/logger"
	"nofx/store"

	"github.com/joho/godotenv"
	"golang.org/x/term"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// minResetPasswordLen mirrors the minimum enforced on the authenticated
// password-change path (PUT /api/user/password).
const minResetPasswordLen = 8

// runCLISubcommand dispatches local admin subcommands.
//
// SECURITY: account recovery (reset-password, reset-account) is intentionally
// NOT exposed over HTTP. Performing it requires running this binary on the host,
// which in turn requires shell/file access to the server. A remote attacker on a
// public-facing deployment has only the network — they can reach the API but not
// a local process — so recovery cannot be triggered remotely. This is what makes
// the recovery path safe even when NOFX is deployed on the public internet.
//
// Returns true if a subcommand was recognized and handled (caller should exit).
// Unknown first args fall through to false to preserve the historical behavior
// where `nofx <dbpath>` overrides the SQLite path.
func runCLISubcommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "reset-password":
		runResetPassword(args[1:])
		return true
	case "reset-account":
		runResetAccount(args[1:])
		return true
	case "shadow-report":
		runShadowReport(args[1:])
		return true
	default:
		return false
	}
}

// openStoreForCLI loads config + encryption and opens the same database the
// server uses, so subcommands operate on the live data.
func openStoreForCLI(dbPathOverride string) (*store.Store, error) {
	_ = godotenv.Load()
	logger.Init(nil)
	config.MustInit()
	cfg := config.Get()
	if strings.TrimSpace(dbPathOverride) != "" {
		cfg.DBPath = dbPathOverride
	}

	cryptoService, err := crypto.NewCryptoService()
	if err != nil {
		return nil, fmt.Errorf("initialize encryption service: %w", err)
	}
	crypto.SetGlobalCryptoService(cryptoService)

	if cfg.DBType == "sqlite" {
		if dir := filepath.Dir(cfg.DBPath); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create data directory: %w", err)
			}
		}
	}

	dbType := store.DBTypeSQLite
	if cfg.DBType == "postgres" {
		dbType = store.DBTypePostgres
	}
	return store.NewWithConfig(store.DBConfig{
		Type:     dbType,
		Path:     cfg.DBPath,
		Host:     cfg.DBHost,
		Port:     cfg.DBPort,
		User:     cfg.DBUser,
		Password: cfg.DBPassword,
		DBName:   cfg.DBName,
		SSLMode:  cfg.DBSSLMode,
	})
}

// openReadOnlyStoreForCLI opens the database strictly read-only without calling
// AutoMigrate, initDefaultData, or logger.Init so diagnostic commands never
// mutate the live SQLite database or require server secrets.
func openReadOnlyStoreForCLI(dbPathOverride string) (*store.Store, error) {
	_ = godotenv.Load()
	dbType := strings.ToLower(strings.TrimSpace(os.Getenv("DB_TYPE")))
	if dbType == "" {
		dbType = string(store.DBTypeSQLite)
	}

	var gdb *gorm.DB
	var err error
	gormCfg := &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	switch store.DBType(dbType) {
	case store.DBTypeSQLite:
		dbPath := strings.TrimSpace(dbPathOverride)
		if dbPath == "" {
			dbPath = strings.TrimSpace(os.Getenv("DB_PATH"))
		}
		if dbPath == "" {
			dbPath = "data/data.db"
		}
		if _, statErr := os.Stat(dbPath); statErr != nil {
			return nil, fmt.Errorf("database file %q not accessible: %w", dbPath, statErr)
		}
		absPath, absErr := filepath.Abs(dbPath)
		if absErr != nil {
			absPath = dbPath
		}
		roURI := (&url.URL{
			Scheme:   "file",
			Path:     filepath.ToSlash(absPath),
			RawQuery: "mode=ro&_busy_timeout=5000",
		}).String()
		gdb, err = gorm.Open(sqlite.Open(roURI), gormCfg)
		if err != nil {
			return nil, fmt.Errorf("open read-only sqlite %q: %w", dbPath, err)
		}
		if sqlDB, dbErr := gdb.DB(); dbErr == nil {
			sqlDB.SetMaxOpenConns(1)
			sqlDB.SetMaxIdleConns(1)
		}
		if err := gdb.Exec("PRAGMA query_only = ON").Error; err != nil {
			if sqlDB, dbErr := gdb.DB(); dbErr == nil {
				_ = sqlDB.Close()
			}
			return nil, fmt.Errorf("enable PRAGMA query_only: %w", err)
		}
	case store.DBTypePostgres:
		host := strings.TrimSpace(os.Getenv("DB_HOST"))
		if host == "" {
			host = "localhost"
		}
		port := strings.TrimSpace(os.Getenv("DB_PORT"))
		if port == "" {
			port = "5432"
		}
		user := strings.TrimSpace(os.Getenv("DB_USER"))
		if user == "" {
			user = "postgres"
		}
		password := os.Getenv("DB_PASSWORD")
		dbname := strings.TrimSpace(os.Getenv("DB_NAME"))
		if dbname == "" {
			dbname = "nofx"
		}
		sslmode := strings.TrimSpace(os.Getenv("DB_SSLMODE"))
		if sslmode == "" {
			sslmode = "disable"
		}
		dsn := fmt.Sprintf(
			"host=%s port=%s user=%s password=%s dbname=%s sslmode=%s default_transaction_read_only=on",
			host, port, user, password, dbname, sslmode,
		)
		gdb, err = gorm.Open(postgres.Open(dsn), gormCfg)
		if err != nil {
			return nil, fmt.Errorf("open read-only postgres: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported DB_TYPE: %s", dbType)
	}

	st, err := store.NewFromGorm(gdb)
	if err != nil {
		if sqlDB, dbErr := gdb.DB(); dbErr == nil {
			_ = sqlDB.Close()
		}
		return nil, fmt.Errorf("wrap read-only store: %w", err)
	}
	return st, nil
}

type shadowReportPayload struct {
	GeneratedAt   string                                `json:"generated_at"`
	SinceHours    int                                   `json:"since_hours"`
	SinceUnix     int64                                 `json:"since_unix"`
	Performance   []store.BucketShadowPerfSummary       `json:"performance"`
	Coverage6h    []store.BucketTrailingCoverageSummary `json:"coverage_6h"`
	RecentSignals []store.BucketShadowSignal            `json:"recent_signals"`
}

func runShadowReport(args []string) {
	if err := runShadowReportToWriter(args, os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
		os.Exit(1)
	}
}

func runShadowReportToWriter(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("shadow-report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sinceHours := fs.Int("since-hours", 168, "lookback window in hours for AggregateBucketPerformance")
	bucketFilter := fs.String("bucket", "", "optional bucket_id filter")
	limit := fs.Int("limit", 20, "maximum recent signals to print from ListSignalsByBucket")
	dbPath := fs.String("db", "", "override SQLite DB path (defaults to DB_PATH or data/data.db)")
	asJSON := fs.Bool("json", false, "output JSON instead of text summary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sinceHours <= 0 {
		return fmt.Errorf("--since-hours must be positive (got %d)", *sinceHours)
	}
	if *limit <= 0 {
		return fmt.Errorf("--limit must be positive (got %d)", *limit)
	}

	st, err := openReadOnlyStoreForCLI(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	now := time.Now().UTC()
	sinceUnix := now.Add(-time.Duration(*sinceHours) * time.Hour).Unix()
	covSinceUnix := now.Add(-6 * time.Hour).Unix()
	normBucket := strings.ToLower(strings.TrimSpace(*bucketFilter))

	bs := st.BucketShadow()
	perf, err := bs.AggregateBucketPerformance(sinceUnix)
	if err != nil {
		return err
	}
	if normBucket != "" {
		filtered := make([]store.BucketShadowPerfSummary, 0, len(perf))
		for _, p := range perf {
			if p.BucketID == normBucket {
				filtered = append(filtered, p)
			}
		}
		perf = filtered
	}

	var bucketIDs []string
	if normBucket != "" {
		bucketIDs = []string{normBucket}
	} else {
		seen := make(map[string]struct{}, len(store.AllKnownRouteBucketIDs))
		for _, b := range store.AllKnownRouteBucketIDs {
			seen[b] = struct{}{}
			bucketIDs = append(bucketIDs, b)
		}
		for _, p := range perf {
			if _, ok := seen[p.BucketID]; !ok {
				seen[p.BucketID] = struct{}{}
				bucketIDs = append(bucketIDs, p.BucketID)
			}
		}
	}

	coverages := make([]store.BucketTrailingCoverageSummary, 0, len(bucketIDs))
	for _, b := range bucketIDs {
		cov, err := bs.TrailingCoverageSummary(b, covSinceUnix)
		if err != nil {
			return err
		}
		coverages = append(coverages, cov)
	}

	signals, err := bs.ListSignalsByBucket(normBucket, *limit)
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(shadowReportPayload{
			GeneratedAt:   now.Format(time.RFC3339),
			SinceHours:    *sinceHours,
			SinceUnix:     sinceUnix,
			Performance:   perf,
			Coverage6h:    coverages,
			RecentSignals: signals,
		})
	}

	fmt.Fprintf(stdout, "NOFX Bucket Shadow Report (read-only, generated=%s, since_hours=%d)\n\n", now.Format(time.RFC3339), *sinceHours)
	fmt.Fprintln(stdout, "== AggregateBucketPerformance ==")
	if len(perf) == 0 {
		fmt.Fprintln(stdout, "(no shadow signals in window)")
	} else {
		for _, p := range perf {
			fmt.Fprintf(stdout, "bucket=%s total=%d graded=%d pending=%d expired=%d taker_pos=%d avg_taker_net_r=%s maker_fill=%d(%.1f%%) avg_maker_net_r=%s\n",
				p.BucketID, p.TotalSignals, p.SignalsGraded12h, p.SignalsPending12h, p.SignalsExpired12h,
				p.TakerPositiveN, formatOptFloat(p.AvgTakerNetR),
				p.MakerFill10mN, p.MakerFillRatePct, formatOptFloat(p.AvgMakerNetR))
		}
	}

	fmt.Fprintln(stdout, "\n== TrailingCoverageSummary (6h) ==")
	for _, cov := range coverages {
		fmt.Fprintf(stdout, "bucket=%s hours=%d eligible=%d ready=%d global_ready=%.1f%% target_eligible=%d target_ready=%d target_ready_pct=%.1f%% triggered=%d compromised=%d paradox=%d\n",
			cov.BucketID, cov.HoursEvaluated6h, cov.EligibleSum6h, cov.DataReadySum6h, cov.GlobalDataReadyPct,
			cov.TargetEligibleSum6h, cov.TargetReadySum6h, cov.TargetCohortDataReadyPct,
			cov.TriggeredSum6h, cov.CompromisedHours6h, cov.ParadoxHours6h)
	}

	fmt.Fprintf(stdout, "\n== Recent Signals (limit=%d) ==\n", *limit)
	if len(signals) == 0 {
		fmt.Fprintln(stdout, "(no shadow signals)")
	} else {
		for _, sig := range signals {
			fmt.Fprintf(stdout, "id=%d bucket=%s symbol=%s dir=%s hour=%s status=%s veto=%s taker_net_r=%s maker_status=%s maker_net_r=%s\n",
				sig.ID, sig.BucketID, sig.Symbol, sig.Direction,
				time.Unix(sig.EvalHourUnix, 0).UTC().Format("2006-01-02T15:04Z"),
				sig.Status, sig.VetoStatus, formatOptFloat(sig.TakerNetR),
				sig.MakerSimStatus, formatOptFloat(sig.MakerNetR))
		}
	}
	return nil
}

func formatOptFloat(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.4f", *v)
}

// runResetPassword resets the password for a single account from the command
// line. Usage: `nofx reset-password --email you@example.com`.
func runResetPassword(args []string) {
	fs := flag.NewFlagSet("reset-password", flag.ExitOnError)
	email := fs.String("email", "", "email of the account to reset (required)")
	password := fs.String("password", "", "new password (min 8 chars); omit to enter it interactively")
	dbPath := fs.String("db", "", "override SQLite DB path (defaults to config / DB_PATH)")
	_ = fs.Parse(args)

	if strings.TrimSpace(*email) == "" {
		fmt.Fprintln(os.Stderr, "error: --email is required")
		fmt.Fprintln(os.Stderr, "usage: nofx reset-password --email you@example.com")
		os.Exit(2)
	}

	st, err := openStoreForCLI(*dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	user, err := st.User().GetByEmail(strings.TrimSpace(*email))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: no account found for %q\n", strings.TrimSpace(*email))
		os.Exit(1)
	}

	newPassword, err := resolveNewPassword(*password)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	hash, err := auth.HashPassword(newPassword)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to hash password: %v\n", err)
		os.Exit(1)
	}
	if err := st.User().UpdatePassword(user.ID, hash); err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to update password: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("✓ Password reset for %s. Log in with the new password.\n", user.Email)
}

// runResetAccount wipes the database back to an uninitialized state. This is the
// destructive "forgot everything" recovery, moved off the public API.
func runResetAccount(args []string) {
	fs := flag.NewFlagSet("reset-account", flag.ExitOnError)
	dbPath := fs.String("db", "", "override SQLite DB path (defaults to config / DB_PATH)")
	yes := fs.Bool("yes", false, "skip the interactive confirmation prompt")
	_ = fs.Parse(args)

	if !*yes {
		fmt.Print("This permanently deletes ALL users, traders, strategies, AI models and\n" +
			"exchanges — including wallet keys and exchange credentials.\n" +
			"Type 'wipe' to confirm: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != "wipe" {
			fmt.Fprintln(os.Stderr, "aborted")
			os.Exit(1)
		}
	}

	st, err := openStoreForCLI(*dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	err = st.Transaction(func(tx *gorm.DB) error {
		tables := []struct {
			name  string
			model interface{}
		}{
			{"traders", &store.Trader{}},
			{"strategies", &store.Strategy{}},
			{"AI models", &store.AIModel{}},
			{"exchanges", &store.Exchange{}},
			{"MFA configs", &store.MFAConfig{}},
			{"Telegram configs", &store.TelegramNotifyConfig{}},
			{"revoked sessions", &store.RevokedSession{}},
			{"users", &store.User{}},
		}
		for _, item := range tables {
			if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(item.model).Error; err != nil {
				return fmt.Errorf("failed to delete %s: %w", item.name, err)
			}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to reset account: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("✓ System wiped. Register a fresh account and re-import everything.")
}

// resolveNewPassword returns the new password from the --password flag, or
// prompts for it (hidden) on a TTY, or reads a single line from piped stdin.
func resolveNewPassword(flagValue string) (string, error) {
	if flagValue != "" {
		if len(flagValue) < minResetPasswordLen {
			return "", fmt.Errorf("password must be at least %d characters", minResetPasswordLen)
		}
		return flagValue, nil
	}

	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Printf("New password (min %d chars): ", minResetPasswordLen)
		first, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return "", fmt.Errorf("failed to read password: %w", err)
		}
		fmt.Print("Confirm new password: ")
		second, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return "", fmt.Errorf("failed to read password: %w", err)
		}
		if string(first) != string(second) {
			return "", errors.New("passwords do not match")
		}
		if len(first) < minResetPasswordLen {
			return "", fmt.Errorf("password must be at least %d characters", minResetPasswordLen)
		}
		return string(first), nil
	}

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return "", fmt.Errorf("no password provided on stdin: %w", err)
	}
	if len(password) < minResetPasswordLen {
		return "", fmt.Errorf("password must be at least %d characters", minResetPasswordLen)
	}
	return password, nil
}
