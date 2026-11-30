package domain

import (
	"context"
	"io"
)

// Fetcher retrieves raw content for a FetchRequest using a specific transport backend.
type Fetcher interface {
	Mode() FetchMode
	Fetch(ctx context.Context, req FetchRequest) (FetchResponse, error)
	Close() error
}

// ResponseClassifier inspects a FetchResponse and returns a classified *ScraperError
// when the response indicates a transient error, rate limit, JS-only shell, or access block.
type ResponseClassifier interface {
	Classify(resp FetchResponse) error
}

// SiteAdapter encapsulates all site-specific URL generation and response parsing logic.
type SiteAdapter interface {
	Name() string
	SeedTasks(ctx context.Context, cfg SourceRuntimeConfig) ([]Task, error)
	Handle(ctx context.Context, task Task, resp FetchResponse) (ParseResult, error)
	Reload() error
}

// AdapterFactory constructs a SiteAdapter for a given runtime configuration.
type AdapterFactory func(cfg SourceRuntimeConfig) (SiteAdapter, error)

// Storage persists items, price history, runs, and notification events.
type Storage interface {
	Migrate(ctx context.Context) error
	CreateRun(ctx context.Context, source, mode string) (int64, error)
	FinishRun(ctx context.Context, stats RunStats) error
	UpsertItem(ctx context.Context, item Item, minDropPercent float64) (Item, []Event, error)
	SaveEvents(ctx context.Context, runID int64, events []Event) ([]Event, error)
	MarkEventNotified(ctx context.Context, eventID int64) error
	ListItems(ctx context.Context, source string) ([]Item, error)
	GetSummary(ctx context.Context) (StorageSummary, error)
	Close() error
}

// Exporter serializes items into a downloadable format (CSV, XLSX, etc.).
type Exporter interface {
	Format() string
	Export(ctx context.Context, w io.Writer, items []Item, extraColumns []string) error
}

// BotCommandHandler exposes engine operations to interactive notification channels (e.g. Telegram).
type BotCommandHandler interface {
	Status(ctx context.Context) (string, error)
	ExportXLSX(ctx context.Context, source string) (filename string, data []byte, err error)
	TogglePause(ctx context.Context) bool
	Reload(ctx context.Context) (string, error)
}

// Notifier delivers alerts and runs optional bot command loops.
type Notifier interface {
	NotifyEvent(ctx context.Context, ev Event) error
	StartBot(ctx context.Context, handler BotCommandHandler) error
}
