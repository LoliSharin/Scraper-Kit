package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"scraper-kit/internal/config"
	"scraper-kit/internal/domain"
	"scraper-kit/internal/engine"
	"scraper-kit/internal/exporter"
	"scraper-kit/internal/fetcher"
	"scraper-kit/internal/notifier"
	"scraper-kit/internal/site"
	"scraper-kit/internal/storage"
)

func main() {
	var (
		configPath = flag.String("config", "config.yaml", "Path to YAML config file")
		modeFlag   = flag.String("mode", "", "Override app.mode (batch or watch)")
		sourceFlag = flag.String("source", "", "Run only a specific source by name")
		dryRunFlag = flag.Bool("dry-run", false, "Scrape without writing to DB or sending Telegram alerts; print JSON")
		limitFlag  = flag.Int("limit", 0, "Maximum number of items to scrape per source (0 = config default)")
	)
	flag.Parse()

	loadDotEnv(".env")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}
	if *modeFlag != "" {
		cfg.App.Mode = *modeFlag
	}

	logger := newLogger(cfg.App.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store domain.Storage
	if !*dryRunFlag {
		sq, err := storage.NewSQLite(cfg.DBPath)
		if err != nil {
			logger.Error("failed to open sqlite storage", "path", cfg.DBPath, "error", err)
			os.Exit(1)
		}
		defer func() { _ = sq.Close() }()

		if err := sq.Migrate(ctx); err != nil {
			logger.Error("failed to run migrations", "error", err)
			os.Exit(1)
		}
		store = sq
	}

	proxyPool, err := fetcher.NewProxyPool(cfg.Proxies, 2*time.Minute)
	if err != nil {
		logger.Error("invalid proxy configuration", "error", err)
		os.Exit(1)
	}

	httpFetcher, err := fetcher.NewHTTPFetcher(fetcher.HTTPConfig{
		Timeout:    cfg.Defaults.Timeout,
		UserAgents: cfg.Defaults.UserAgents,
		Proxies:    proxyPool,
	})
	if err != nil {
		logger.Error("failed to init http fetcher", "error", err)
		os.Exit(1)
	}
	defer func() { _ = httpFetcher.Close() }()

	backends := map[domain.FetchMode]domain.Fetcher{
		domain.FetchModeHTTP: httpFetcher,
	}

	exporters := map[string]domain.Exporter{
		"csv":  exporter.NewCSV(),
		"xlsx": exporter.NewXLSX(),
	}

	var notif domain.Notifier
	if !*dryRunFlag {
		tg := notifier.NewTelegram(cfg.TelegramToken, cfg.TelegramChatID, logger)
		if tg.Enabled() {
			notif = tg
		}
	}

	registry := site.NewDefaultRegistry()
	runner, err := engine.NewRunner(
		cfg,
		store,
		notif,
		exporters,
		backends,
		registry.Build,
		logger,
	)
	if err != nil {
		logger.Error("failed to initialize engine", "error", err)
		os.Exit(1)
	}

	// Enable OS-level hot reload via SIGHUP on Unix platforms.
	watchReloadSignal(ctx, func() {
		msg, err := runner.Reload(ctx)
		if err != nil {
			logger.Warn("profile reload reported errors", "message", msg, "error", err)
		} else {
			logger.Info("profiles reloaded via signal", "message", msg)
		}
	})

	logger.Info("starting scraper-kit",
		"mode", cfg.App.Mode,
		"dry_run", *dryRunFlag,
		"source_filter", *sourceFlag,
		"limit", *limitFlag,
	)

	err = runner.Run(ctx, engine.RunOptions{
		SourceFilter: *sourceFlag,
		DryRun:       *dryRunFlag,
		Limit:        *limitFlag,
		DryRunOut:    os.Stdout,
	})
	if err != nil && ctx.Err() == nil {
		logger.Error("scraper terminated with error", "error", err)
		os.Exit(1)
	}
	logger.Info("scraper-kit stopped cleanly")
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: read %s: %v\n", path, err)
	}
}
