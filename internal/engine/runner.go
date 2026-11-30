package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"scraper-kit/internal/config"
	"scraper-kit/internal/domain"
	"scraper-kit/internal/fetcher"
)

// RunOptions controls CLI overrides such as dry-run or filtering to one source.
type RunOptions struct {
	SourceFilter string
	DryRun       bool
	Limit        int
	DryRunOut    io.Writer
}

type sourceUnit struct {
	cfg      config.SourceConfig
	adapter  domain.SiteAdapter
	pipeline *fetcher.Pipeline
}

// Runner orchestrates batch and watch scraping across all configured sources.
type Runner struct {
	cfg       *config.Config
	storage   domain.Storage
	notifier  domain.Notifier
	exporters map[string]domain.Exporter
	logger    *slog.Logger

	mu      sync.RWMutex
	units   map[string]*sourceUnit
	order   []string
	paused  atomic.Bool
	started time.Time
}

// NewRunner wires sources, adapters, fetch pipelines, storage, exporters, and notifier.
func NewRunner(
	cfg *config.Config,
	store domain.Storage,
	notifier domain.Notifier,
	exporters map[string]domain.Exporter,
	backends map[domain.FetchMode]domain.Fetcher,
	resolveAdapter func(domain.SourceRuntimeConfig) (domain.SiteAdapter, error),
	logger *slog.Logger,
) (*Runner, error) {
	if logger == nil {
		logger = slog.Default()
	}

	r := &Runner{
		cfg:       cfg,
		storage:   store,
		notifier:  notifier,
		exporters: exporters,
		logger:    logger,
		units:     make(map[string]*sourceUnit),
		started:   time.Now().UTC(),
	}

	for _, sc := range cfg.Sources {
		if !sc.Enabled {
			continue
		}
		adapter, err := resolveAdapter(sc.RuntimeConfig())
		if err != nil {
			return nil, fmt.Errorf("init adapter for source %q: %w", sc.Name, err)
		}

		pCfg := fetcher.PipelineConfig{
			Source:           sc.Name,
			DefaultMode:      sc.Fetcher,
			FallbackModes:    sc.FallbackFetchers,
			InitialRPS:       sc.RPS,
			MinRPS:           sc.MinRPS,
			MaxRPS:           sc.MaxRPS,
			RetryMax:         cfg.Defaults.RetryMax,
			RetryBaseDelay:   cfg.Defaults.RetryBaseDelay,
			FailureThreshold: cfg.Defaults.CircuitBreaker.FailureThreshold,
			Cooldown:         cfg.Defaults.CircuitBreaker.Cooldown,
		}
		pipe := fetcher.NewPipeline(pCfg, backends, fetcher.DefaultResponseClassifier{}, logger)

		r.units[sc.Name] = &sourceUnit{
			cfg:      sc,
			adapter:  adapter,
			pipeline: pipe,
		}
		r.order = append(r.order, sc.Name)
	}

	if len(r.units) == 0 {
		return nil, fmt.Errorf("no enabled sources configured")
	}
	return r, nil
}

// Run executes either batch or watch mode depending on config and options.
func (r *Runner) Run(ctx context.Context, opts RunOptions) error {
	if opts.DryRun || r.cfg.App.Mode == "batch" {
		return r.RunBatch(ctx, opts)
	}
	return r.RunWatch(ctx, opts)
}

// RunBatch executes one full scrape pass over enabled (or filtered) sources and exports results.
func (r *Runner) RunBatch(ctx context.Context, opts RunOptions) error {
	targets, err := r.selectUnits(opts.SourceFilter)
	if err != nil {
		return err
	}

	for _, u := range targets {
		items, stats, runErr := r.scrapeSource(ctx, u, "batch", opts)
		if runErr != nil {
			r.logger.Error("batch source failed", "source", u.cfg.Name, "error", runErr)
		}
		r.logger.Info("batch source finished",
			"source", u.cfg.Name,
			"status", stats.Status,
			"fetched", stats.FetchedCount,
			"items", stats.ItemsCount,
			"errors", stats.ErrorCount,
			"degraded", stats.DegradedCount,
		)

		if opts.DryRun {
			out := opts.DryRunOut
			if out == nil {
				out = os.Stdout
			}
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			if err := enc.Encode(items); err != nil {
				return fmt.Errorf("encode dry-run json: %w", err)
			}
			continue
		}

		if err := r.writeBatchExport(ctx, u.cfg); err != nil {
			r.logger.Error("batch export failed", "source", u.cfg.Name, "error", err)
		}
	}

	return nil
}

// RunWatch runs continuous scheduled monitoring alongside the interactive Telegram bot.
func (r *Runner) RunWatch(ctx context.Context, opts RunOptions) error {
	targets, err := r.selectUnits(opts.SourceFilter)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup

	if r.notifier != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.notifier.StartBot(ctx, r); err != nil && ctx.Err() == nil {
				r.logger.Error("telegram bot stopped with error", "error", err)
			}
		}()
	}

	for _, u := range targets {
		unit := u
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.watchLoop(ctx, unit, opts)
		}()
	}

	<-ctx.Done()
	wg.Wait()
	return nil
}

func (r *Runner) watchLoop(ctx context.Context, u *sourceUnit, opts RunOptions) {
	ticker := time.NewTicker(u.cfg.Interval)
	defer ticker.Stop()

	runOnce := func() {
		if r.paused.Load() {
			r.logger.Info("monitoring paused, skipping cycle", "source", u.cfg.Name)
			return
		}
		_, stats, err := r.scrapeSource(ctx, u, "watch", opts)
		if err != nil {
			r.logger.Warn("watch cycle ended with error", "source", u.cfg.Name, "error", err)
		}
		r.logger.Info("watch cycle complete",
			"source", u.cfg.Name,
			"status", stats.Status,
			"fetched", stats.FetchedCount,
			"items", stats.ItemsCount,
			"errors", stats.ErrorCount,
			"rps", fmt.Sprintf("%.2f", u.pipeline.CurrentRPS()),
		)
	}

	runOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}

func (r *Runner) scrapeSource(ctx context.Context, u *sourceUnit, mode string, opts RunOptions) ([]domain.Item, domain.RunStats, error) {
	stats := domain.RunStats{
		Source:    u.cfg.Name,
		Mode:      mode,
		StartedAt: time.Now().UTC(),
		Status:    domain.RunRunning,
	}

	if !opts.DryRun && r.storage != nil {
		id, err := r.storage.CreateRun(ctx, u.cfg.Name, mode)
		if err != nil {
			return nil, stats, fmt.Errorf("create run: %w", err)
		}
		stats.ID = id
	}

	seed, err := u.adapter.SeedTasks(ctx, u.cfg.RuntimeConfig())
	if err != nil {
		stats.Status = domain.RunFailed
		stats.LastError = err.Error()
		r.finishRun(ctx, opts.DryRun, stats)
		return nil, stats, err
	}

	maxItems := u.cfg.MaxItems
	if opts.Limit > 0 && (maxItems <= 0 || opts.Limit < maxItems) {
		maxItems = opts.Limit
	}

	qgCfg := r.cfg.EffectiveQualityGate(u.cfg)
	pool := NewPool(u.cfg.Workers, u.cfg.MaxPages)

	var (
		mu             sync.Mutex
		collectedItems []domain.Item
		pendingEvents  []domain.Event
		blocked        bool
	)

	pool.Run(ctx, seed, func(taskCtx context.Context, task domain.Task) ([]domain.Task, bool) {
		resp, fetchErr := u.pipeline.Fetch(taskCtx, task.Request)
		if fetchErr != nil {
			mu.Lock()
			stats.ErrorCount++
			stats.LastError = fetchErr.Error()
			isBlocked := domain.IsErrorKind(fetchErr, domain.ErrAccessRestricted)
			if isBlocked {
				blocked = true
				pendingEvents = append(pendingEvents, domain.Event{
					Source:    u.cfg.Name,
					Type:      domain.EventAccessBlocked,
					URL:       task.Request.URL,
					Message:   fmt.Sprintf("Source %s paused: %v", u.cfg.Name, fetchErr),
					CreatedAt: time.Now().UTC(),
				})
			}
			mu.Unlock()

			if isBlocked && len(resp.Body) > 0 && !opts.DryRun {
				_, _ = DumpDebugHTML(r.cfg.App.DebugDumpDir, r.cfg.App.DebugDumpLimit, u.cfg.Name+"_blocked", resp.Body)
			}
			r.logger.Warn("task fetch failed", "source", u.cfg.Name, "url", task.Request.URL, "error", fetchErr)
			return nil, isBlocked
		}

		res, parseErr := u.adapter.Handle(taskCtx, task, resp)
		if parseErr != nil {
			mu.Lock()
			stats.FetchedCount++
			stats.ErrorCount++
			stats.LastError = parseErr.Error()
			mu.Unlock()
			if !opts.DryRun {
				_, _ = DumpDebugHTML(r.cfg.App.DebugDumpDir, r.cfg.App.DebugDumpLimit, u.cfg.Name+"_parseerr", resp.Body)
			}
			return nil, false
		}

		if res.StrategyUsed != "" {
			r.logger.Debug("page parsed",
				"source", u.cfg.Name,
				"url", task.Request.URL,
				"strategy", res.StrategyUsed,
				"items", len(res.Items),
			)
		}
		for _, w := range res.Warnings {
			r.logger.Warn("parse warning",
				"source", u.cfg.Name,
				"url", task.Request.URL,
				"warning", w,
			)
		}

		verdict := EvaluateQuality(res, qgCfg)
		if verdict.Degraded || verdict.Reject {
			dumpPath := ""
			if !opts.DryRun {
				dumpPath, _ = DumpDebugHTML(r.cfg.App.DebugDumpDir, r.cfg.App.DebugDumpLimit, u.cfg.Name+"_degraded", resp.Body)
			}
			reasonText := strings.Join(verdict.Reasons, "; ")
			if dumpPath != "" {
				reasonText += fmt.Sprintf(" (debug: %s)", dumpPath)
			}
			r.logger.Warn("quality gate warning",
				"source", u.cfg.Name,
				"url", task.Request.URL,
				"reject", verdict.Reject,
				"reasons", reasonText,
			)
			mu.Lock()
			stats.DegradedCount++
			pendingEvents = append(pendingEvents, domain.Event{
				Source:    u.cfg.Name,
				Type:      domain.EventParserDegraded,
				URL:       task.Request.URL,
				Message:   fmt.Sprintf("Parser degraded on %s: %s", u.cfg.Name, reasonText),
				CreatedAt: time.Now().UTC(),
			})
			mu.Unlock()

			if verdict.Reject {
				mu.Lock()
				stats.FetchedCount++
				mu.Unlock()
				return nil, false
			}
		}

		mu.Lock()
		stats.FetchedCount++
		limitReached := false
		for _, item := range res.Items {
			if maxItems > 0 && stats.ItemsCount >= maxItems {
				limitReached = true
				break
			}
			for _, w := range item.Warnings {
				r.logger.Debug("item parse warning",
					"source", u.cfg.Name,
					"external_id", item.ExternalID,
					"warning", w,
				)
			}
			stats.ItemsCount++
			if opts.DryRun {
				collectedItems = append(collectedItems, item)
				continue
			}
			if r.storage != nil {
				saved, evs, upErr := r.storage.UpsertItem(taskCtx, item, u.cfg.MinPriceDropPercent)
				if upErr != nil {
					stats.ErrorCount++
					stats.LastError = upErr.Error()
					continue
				}
				collectedItems = append(collectedItems, saved)
				for _, ev := range evs {
					if ev.Type == domain.EventPriceDropped && ev.DropPercent >= qgCfg.MaxPriceDropAnomaly {
						r.logger.Warn("suppressing anomalous price drop alert",
							"source", u.cfg.Name,
							"item", saved.Title,
							"drop_percent", ev.DropPercent,
						)
						continue
					}
					pendingEvents = append(pendingEvents, ev)
				}
			}
		}
		mu.Unlock()

		if limitReached {
			return nil, true
		}
		return res.NextTasks, false
	})

	now := time.Now().UTC()
	stats.FinishedAt = &now
	switch {
	case blocked:
		stats.Status = domain.RunPausedBlocked
	case stats.DegradedCount > 0:
		stats.Status = domain.RunDegraded
	case stats.ErrorCount > 0 && stats.ItemsCount == 0:
		stats.Status = domain.RunFailed
	default:
		stats.Status = domain.RunCompleted
	}

	r.finishRun(ctx, opts.DryRun, stats)

	if !opts.DryRun && len(pendingEvents) > 0 {
		r.dispatchEvents(ctx, stats.ID, mode, pendingEvents)
	}

	return collectedItems, stats, nil
}

func (r *Runner) finishRun(ctx context.Context, dryRun bool, stats domain.RunStats) {
	if dryRun || r.storage == nil || stats.ID == 0 {
		return
	}
	if err := r.storage.FinishRun(ctx, stats); err != nil {
		r.logger.Error("failed to persist run finish", "run_id", stats.ID, "error", err)
	}
}

func (r *Runner) dispatchEvents(ctx context.Context, runID int64, mode string, events []domain.Event) {
	if r.storage != nil {
		saved, err := r.storage.SaveEvents(ctx, runID, events)
		if err != nil {
			r.logger.Error("save events failed", "error", err)
		} else {
			events = saved
		}
	}

	if r.notifier == nil {
		return
	}

	for _, ev := range events {
		// In batch mode only alert on operational issues, not every newly imported catalog item.
		if mode == "batch" && ev.Type == domain.EventItemCreated {
			continue
		}
		if err := r.notifier.NotifyEvent(ctx, ev); err != nil {
			r.logger.Warn("notify event failed", "event_type", ev.Type, "error", err)
			continue
		}
		if r.storage != nil && ev.ID > 0 {
			_ = r.storage.MarkEventNotified(ctx, ev.ID)
		}
	}
}

func (r *Runner) writeBatchExport(ctx context.Context, sc config.SourceConfig) error {
	if r.storage == nil {
		return nil
	}
	format := strings.ToLower(r.cfg.Export.Format)
	exp, ok := r.exporters[format]
	if !ok {
		return fmt.Errorf("exporter format %q not registered", format)
	}

	items, err := r.storage.ListItems(ctx, sc.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.cfg.Export.Dir, 0o755); err != nil {
		return fmt.Errorf("create export dir: %w", err)
	}

	filename := fmt.Sprintf("%s_%s.%s", sanitizeFilename(sc.Name), time.Now().UTC().Format("20060102_150405"), exp.Format())
	fullPath := filepath.Join(r.cfg.Export.Dir, filename)

	f, err := os.Create(fullPath)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := exp.Export(ctx, f, items, sc.ExportColumns); err != nil {
		return err
	}
	r.logger.Info("exported batch file", "source", sc.Name, "path", fullPath, "rows", len(items))
	return nil
}

func (r *Runner) selectUnits(filter string) ([]*sourceUnit, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	filter = strings.TrimSpace(filter)
	if filter != "" {
		u, ok := r.units[filter]
		if !ok {
			return nil, fmt.Errorf("source %q not found or disabled", filter)
		}
		return []*sourceUnit{u}, nil
	}

	out := make([]*sourceUnit, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.units[name])
	}
	return out, nil
}

// --- domain.BotCommandHandler implementation ---

// Status returns a concise operational report for Telegram /status.
func (r *Runner) Status(ctx context.Context) (string, error) {
	state := "running"
	if r.paused.Load() {
		state = "paused"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Scraper Kit (%s)\nUptime: %s\n", state, time.Since(r.started).Round(time.Second))

	if r.storage != nil {
		summary, err := r.storage.GetSummary(ctx)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "Total items in DB: %d\n", summary.TotalItems)
		for src, cnt := range summary.ItemsBySource {
			fmt.Fprintf(&b, "  - %s: %d\n", src, cnt)
		}
		if len(summary.LastRuns) > 0 {
			b.WriteString("\nRecent runs:\n")
			for _, run := range summary.LastRuns {
				fmt.Fprintf(&b, "  #%d [%s] %s: %d items, %d errs (%s)\n",
					run.ID, run.Source, run.Status, run.ItemsCount, run.ErrorCount,
					run.StartedAt.Format("15:04:05"),
				)
			}
		}
	}
	return b.String(), nil
}

// ExportXLSX generates an in-memory .xlsx export for Telegram /export.
func (r *Runner) ExportXLSX(ctx context.Context, source string) (string, []byte, error) {
	exp, ok := r.exporters["xlsx"]
	if !ok {
		return "", nil, fmt.Errorf("xlsx exporter is not registered")
	}
	items, err := r.storage.ListItems(ctx, source)
	if err != nil {
		return "", nil, err
	}

	var extraCols []string
	if source != "" {
		r.mu.RLock()
		if u, ok := r.units[source]; ok {
			extraCols = u.cfg.ExportColumns
		}
		r.mu.RUnlock()
	} else {
		seen := make(map[string]struct{})
		r.mu.RLock()
		for _, name := range r.order {
			for _, col := range r.units[name].cfg.ExportColumns {
				if _, exists := seen[col]; !exists {
					seen[col] = struct{}{}
					extraCols = append(extraCols, col)
				}
			}
		}
		r.mu.RUnlock()
	}

	var buf bytes.Buffer
	if err := exp.Export(ctx, &buf, items, extraCols); err != nil {
		return "", nil, err
	}

	label := "all"
	if source != "" {
		label = sanitizeFilename(source)
	}
	filename := fmt.Sprintf("scraper_%s_%s.xlsx", label, time.Now().UTC().Format("20060102_1504"))
	return filename, buf.Bytes(), nil
}

// TogglePause switches monitoring pause state and returns the new value.
func (r *Runner) TogglePause(_ context.Context) bool {
	for {
		old := r.paused.Load()
		if r.paused.CompareAndSwap(old, !old) {
			return !old
		}
	}
}

// Reload hot-reloads YAML selector profiles for all active adapters and resets circuit breakers.
func (r *Runner) Reload(_ context.Context) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var reloaded []string
	var errs []string

	for _, name := range r.order {
		u := r.units[name]
		if err := u.adapter.Reload(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		u.pipeline.ResetBreaker()
		reloaded = append(reloaded, name)
	}

	if len(errs) > 0 {
		return fmt.Sprintf("Reloaded: [%s]; Errors: %s", strings.Join(reloaded, ", "), strings.Join(errs, "; ")),
			fmt.Errorf("partial reload failure")
	}
	return fmt.Sprintf("Profiles reloaded and circuit breakers reset for: %s", strings.Join(reloaded, ", ")), nil
}
