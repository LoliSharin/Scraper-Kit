package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"scraper-kit/internal/config"
	"scraper-kit/internal/domain"
	"scraper-kit/internal/engine"
	"scraper-kit/internal/exporter"
	"scraper-kit/internal/fetcher"
	"scraper-kit/internal/site"
	"scraper-kit/internal/storage"
)

type memoryNotifier struct {
	events []domain.Event
}

func (m *memoryNotifier) Notify(_ context.Context, _ string) error { return nil }
func (m *memoryNotifier) NotifyEvent(_ context.Context, ev domain.Event) error {
	m.events = append(m.events, ev)
	return nil
}
func (m *memoryNotifier) SendFile(_ context.Context, _ string, _ []byte, _ string) error { return nil }
func (m *memoryNotifier) StartBot(_ context.Context, _ domain.BotCommandHandler) error   { return nil }

func TestRunnerEndToEndSandboxPaginationDiffAndQualityGate(t *testing.T) {
	var mode atomic.Int32 // 0=normal, 1=price_drop, 2=broken_layout

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 2:
			_, _ = w.Write([]byte(`<html><body><div class="holiday-empty-layout">Happy New Year!</div></body></html>`))
			return
		}

		price1 := "£50.00"
		if mode.Load() == 1 {
			price1 = "£40.00" // 20% price drop
		}

		switch r.URL.Path {
		case "/", "/index.html":
			_, _ = fmt.Fprintf(w, `<html><body>
				<article class="product_pod">
					<p class="star-rating Three"></p>
					<h3><a href="catalogue/book-one/index.html" title="Book One">Book One</a></h3>
					<div class="product_price">
						<p class="price_color">%s</p>
						<p class="instock availability">In stock</p>
					</div>
				</article>
				<ul class="pager"><li class="next"><a href="page-2.html">next</a></li></ul>
			</body></html>`, price1)
		case "/page-2.html":
			_, _ = w.Write([]byte(`<html><body>
				<article class="product_pod">
					<p class="star-rating Five"></p>
					<h3><a href="catalogue/book-two/index.html" title="Book Two">Book Two</a></h3>
					<div class="product_price">
						<p class="price_color">£25.50</p>
						<p class="instock availability">In stock</p>
					</div>
				</article>
			</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	profilePath := filepath.Join("..", "..", "configs", "sites", "demo.yaml")

	cfg := &config.Config{
		App: config.AppConfig{
			Mode:           "batch",
			LogLevel:       "error",
			DebugDumpDir:   filepath.Join(tmpDir, "debug"),
			DebugDumpLimit: 10,
		},
		Defaults: config.DefaultsConfig{
			Interval:            time.Minute,
			Workers:             2,
			RPS:                 50,
			MinRPS:              1,
			MaxRPS:              100,
			RetryMax:            1,
			RetryBaseDelay:      5 * time.Millisecond,
			Timeout:             5 * time.Second,
			MinPriceDropPercent: 5,
			CircuitBreaker:      config.CircuitBreakerConfig{FailureThreshold: 3, Cooldown: time.Minute},
			QualityGate:         config.QualityGateConfig{MinItemsPerPage: 1, MinValidPriceRatio: 0.7, MaxPriceDropAnomaly: 95},
		},
		Export: config.ExportConfig{
			Format: "csv",
			Dir:    filepath.Join(tmpDir, "exports"),
		},
		Sources: []config.SourceConfig{
			{
				Name:                "demo",
				Adapter:             "demo",
				Enabled:             true,
				ProfilePath:         profilePath,
				Fetcher:             domain.FetchModeHTTP,
				StartURLs:           []string{srv.URL + "/index.html"},
				Workers:             2,
				RPS:                 50,
				MinRPS:              1,
				MaxRPS:              100,
				MaxPages:            5,
				MinPriceDropPercent: 5,
				ExportColumns:       []string{"rating"},
			},
		},
	}

	store, err := storage.NewSQLite(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer store.Close()
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	httpFetcher, err := fetcher.NewHTTPFetcher(fetcher.HTTPConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewHTTPFetcher: %v", err)
	}
	defer httpFetcher.Close()

	notif := &memoryNotifier{}
	exporters := map[string]domain.Exporter{
		"csv":  exporter.NewCSV(),
		"xlsx": exporter.NewXLSX(),
	}
	reg := site.NewDefaultRegistry()

	runner, err := engine.NewRunner(
		cfg,
		store,
		notif,
		exporters,
		map[domain.FetchMode]domain.Fetcher{domain.FetchModeHTTP: httpFetcher},
		reg.Build,
		nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx := context.Background()

	// Pass 1: initial batch scrape across 2 paginated pages.
	if err := runner.RunBatch(ctx, engine.RunOptions{}); err != nil {
		t.Fatalf("RunBatch pass 1: %v", err)
	}
	items, err := store.ListItems(ctx, "demo")
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items across 2 pages, got %d", len(items))
	}

	// Verify XLSX export via BotCommandHandler includes rows.
	fname, xlsxBytes, err := runner.ExportXLSX(ctx, "demo")
	if err != nil || !strings.HasSuffix(fname, ".xlsx") || len(xlsxBytes) == 0 {
		t.Fatalf("ExportXLSX failed: name=%q len=%d err=%v", fname, len(xlsxBytes), err)
	}

	// Verify CSV export includes custom "rating" attribute column.
	var csvBuf bytes.Buffer
	if err := exporters["csv"].Export(ctx, &csvBuf, items, []string{"rating"}); err != nil {
		t.Fatalf("CSV export: %v", err)
	}
	if !strings.Contains(csvBuf.String(), "rating") || !strings.Contains(csvBuf.String(), "Book One") {
		t.Fatalf("unexpected CSV output: %s", csvBuf.String())
	}

	// Pass 2: price drop from £50.00 -> £40.00 (20%) triggers EventPriceDropped.
	mode.Store(1)
	if err := runner.RunBatch(ctx, engine.RunOptions{}); err != nil {
		t.Fatalf("RunBatch pass 2: %v", err)
	}
	foundPriceDrop := false
	for _, ev := range notif.events {
		if ev.Type == domain.EventPriceDropped && ev.Title == "Book One" {
			foundPriceDrop = true
		}
	}
	if !foundPriceDrop {
		t.Fatalf("expected EventPriceDropped notification, got events: %+v", notif.events)
	}

	// Pass 3: layout completely breaks (0 items) -> Quality Gate rejects & emits EventParserDegraded,
	// preserving previously stored items intact.
	mode.Store(2)
	notif.events = nil
	if err := runner.RunBatch(ctx, engine.RunOptions{}); err != nil {
		t.Fatalf("RunBatch pass 3: %v", err)
	}
	foundDegraded := false
	for _, ev := range notif.events {
		if ev.Type == domain.EventParserDegraded {
			foundDegraded = true
		}
	}
	if !foundDegraded {
		t.Fatalf("expected EventParserDegraded alert on broken layout, got %+v", notif.events)
	}
	itemsAfterBreak, _ := store.ListItems(ctx, "demo")
	if len(itemsAfterBreak) != 2 {
		t.Fatalf("expected Quality Gate to preserve 2 items in DB, got %d", len(itemsAfterBreak))
	}
}
