package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// FetchMode defines which transport backend handles a request.
type FetchMode string

const (
	FetchModeHTTP FetchMode = "http"
)

// ErrorKind classifies failures so the engine can choose the right fallback scenario.
type ErrorKind string

const (
	ErrTransient        ErrorKind = "transient"
	ErrRateLimited      ErrorKind = "rate_limited"
	ErrJSRenderRequired ErrorKind = "js_render_required"
	ErrAccessRestricted ErrorKind = "access_restricted"
	ErrInvalidConfig    ErrorKind = "invalid_config"
)

// ScraperError carries structured context about a failure.
type ScraperError struct {
	Kind       ErrorKind
	StatusCode int
	RetryAfter time.Duration
	Message    string
	Err        error
}

func (e *ScraperError) Error() string {
	if e == nil {
		return ""
	}
	if e.StatusCode > 0 {
		if e.Err != nil {
			return fmt.Sprintf("%s (HTTP %d): %s: %v", e.Kind, e.StatusCode, e.Message, e.Err)
		}
		return fmt.Sprintf("%s (HTTP %d): %s", e.Kind, e.StatusCode, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Kind, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Message)
}

func (e *ScraperError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewError builds a classified ScraperError.
func NewError(kind ErrorKind, message string, err error) *ScraperError {
	return &ScraperError{
		Kind:    kind,
		Message: message,
		Err:     err,
	}
}

// ErrorKindOf returns the ErrorKind if err wraps a *ScraperError.
func ErrorKindOf(err error) (ErrorKind, bool) {
	var se *ScraperError
	if errors.As(err, &se) {
		return se.Kind, true
	}
	return "", false
}

// IsErrorKind checks whether err matches a specific ErrorKind.
func IsErrorKind(err error, kind ErrorKind) bool {
	got, ok := ErrorKindOf(err)
	return ok && got == kind
}

// FetchRequest describes an outgoing fetch instruction independent of transport.
type FetchRequest struct {
	URL     string
	Method  string
	Headers map[string]string
	Body    []byte
	Mode    FetchMode
	Timeout time.Duration
}

// FetchResponse is the normalized result returned by any Fetcher implementation.
type FetchResponse struct {
	StatusCode int
	FinalURL   string
	Headers    http.Header
	Body       []byte
	FetchedAt  time.Time
	Latency    time.Duration
	UsedMode   FetchMode
}

// TaskType identifies the role of a scrape task in a site workflow.
type TaskType string

const (
	TaskListing TaskType = "listing"
)

// Task represents one unit of scraping work produced by an adapter.
type Task struct {
	Key     string
	Source  string
	Type    TaskType
	Request FetchRequest
	Depth   int
	Page    int
}

// Item is the canonical, site-agnostic scraped entity.
type Item struct {
	ID          int64
	Source      string
	ExternalID  string
	URL         string
	Title       string
	Category    string
	PriceMinor  int64
	Currency    string
	InStock     bool
	Status      string
	Attributes  map[string]any
	ContentHash string
	Degraded    bool
	Warnings    []string
	FirstSeenAt time.Time
	LastSeenAt  time.Time
	FetchedAt   time.Time
}

// ComputeHash produces a deterministic hash of the item's core content and attributes.
func (i Item) ComputeHash() string {
	type hashPayload struct {
		ExternalID string `json:"external_id"`
		URL        string `json:"url"`
		Title      string `json:"title"`
		Category   string `json:"category"`
		PriceMinor int64  `json:"price_minor"`
		Currency   string `json:"currency"`
		InStock    bool   `json:"in_stock"`
		Status     string `json:"status"`
		AttrKeys   []string
		AttrValues []string
	}

	keys := make([]string, 0, len(i.Attributes))
	for k := range i.Attributes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := make([]string, 0, len(keys))
	for _, k := range keys {
		vals = append(vals, fmt.Sprintf("%v", i.Attributes[k]))
	}

	b, _ := json.Marshal(hashPayload{
		ExternalID: i.ExternalID,
		URL:        i.URL,
		Title:      i.Title,
		Category:   i.Category,
		PriceMinor: i.PriceMinor,
		Currency:   i.Currency,
		InStock:    i.InStock,
		Status:     i.Status,
		AttrKeys:   keys,
		AttrValues: vals,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// PriceMajor returns price formatted as a floating-point major unit (e.g., 1299 -> 12.99).
func (i Item) PriceMajor() float64 {
	return float64(i.PriceMinor) / 100.0
}

// FieldStat tracks extraction hit/miss rates for a single field on a page.
type FieldStat struct {
	Total     int
	Extracted int
	Missing   int
	Required  bool
}

// ParseResult holds items and follow-up tasks generated from one FetchResponse.
type ParseResult struct {
	Items        []Item
	NextTasks    []Task
	Warnings     []string
	StrategyUsed string
	FieldStats   map[string]FieldStat
}

// EventType enumerates domain events produced during scraping and monitoring.
type EventType string

const (
	EventItemCreated    EventType = "item_created"
	EventPriceDropped   EventType = "price_dropped"
	EventBackInStock    EventType = "back_in_stock"
	EventOutOfStock     EventType = "out_of_stock"
	EventParserDegraded EventType = "parser_degraded"
	EventAccessBlocked  EventType = "access_blocked"
)

// Event represents a notable change or operational alert.
type Event struct {
	ID            int64
	RunID         int64
	Source        string
	ItemID        int64
	Type          EventType
	Title         string
	URL           string
	OldPriceMinor int64
	NewPriceMinor int64
	Currency      string
	DropPercent   float64
	Message       string
	CreatedAt     time.Time
	NotifiedAt    *time.Time
}

// RunStatus reflects the outcome of a single scrape cycle.
type RunStatus string

const (
	RunRunning       RunStatus = "running"
	RunCompleted     RunStatus = "completed"
	RunDegraded      RunStatus = "degraded"
	RunPausedBlocked RunStatus = "paused_blocked"
	RunFailed        RunStatus = "failed"
)

// RunStats records metrics for a scrape execution.
type RunStats struct {
	ID            int64
	Source        string
	Mode          string
	StartedAt     time.Time
	FinishedAt    *time.Time
	Status        RunStatus
	FetchedCount  int
	ItemsCount    int
	ErrorCount    int
	DegradedCount int
	LastError     string
}

// StorageSummary aggregates repository metrics for status reporting.
type StorageSummary struct {
	TotalItems    int
	ItemsBySource map[string]int
	LastRuns      []RunStats
}

// SourceRuntimeConfig passes site-specific parameters to adapters without coupling domain to config.
type SourceRuntimeConfig struct {
	Name                string
	Adapter             string
	ProfilePath         string
	DefaultMode         FetchMode
	FallbackModes       []FetchMode
	StartURLs           []string
	MaxPages            int
	MaxItems            int
	MinPriceDropPercent float64
	ExportColumns       []string
}
