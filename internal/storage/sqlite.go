package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"scraper-kit/internal/domain"
	"scraper-kit/migrations"
)

// SQLiteStorage implements domain.Storage using pure-Go SQLite (WAL mode).
type SQLiteStorage struct {
	db *sql.DB
}

// NewSQLite opens (or creates) the SQLite database at dbPath and tunes pragmas for reliability.
func NewSQLite(dbPath string) (*SQLiteStorage, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dbPath, err)
	}

	// Single writer connection prevents SQLITE_BUSY under concurrent worker pools.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA synchronous=NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	return &SQLiteStorage{db: db}, nil
}

// Migrate executes all embedded SQL migration scripts in lexicographical order.
func (s *SQLiteStorage) Migrate(ctx context.Context) error {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	for _, name := range files {
		raw, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if _, err := s.db.ExecContext(ctx, string(raw)); err != nil {
			return fmt.Errorf("execute migration %s: %w", name, err)
		}
	}
	return nil
}

// CreateRun inserts a new running scrape execution record.
func (s *SQLiteStorage) CreateRun(ctx context.Context, source, mode string) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (source, mode, started_at, status)
		VALUES (?, ?, ?, ?)
	`, source, mode, now, string(domain.RunRunning))
	if err != nil {
		return 0, fmt.Errorf("create run: %w", err)
	}
	return res.LastInsertId()
}

// FinishRun updates counters and final status of a scrape run.
func (s *SQLiteStorage) FinishRun(ctx context.Context, stats domain.RunStats) error {
	finished := time.Now().UTC()
	if stats.FinishedAt != nil {
		finished = stats.FinishedAt.UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE runs
		SET finished_at = ?, status = ?, fetched_count = ?, items_count = ?,
		    error_count = ?, degraded_count = ?, last_error = ?
		WHERE id = ?
	`,
		finished.Format(time.RFC3339),
		string(stats.Status),
		stats.FetchedCount,
		stats.ItemsCount,
		stats.ErrorCount,
		stats.DegradedCount,
		stats.LastError,
		stats.ID,
	)
	if err != nil {
		return fmt.Errorf("finish run %d: %w", stats.ID, err)
	}
	return nil
}

// UpsertItem stores or updates an item, logs price history on change, and computes domain diff events.
func (s *SQLiteStorage) UpsertItem(ctx context.Context, item domain.Item, minDropPercent float64) (domain.Item, []domain.Event, error) {
	now := item.FetchedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if item.ContentHash == "" {
		item.ContentHash = item.ComputeHash()
	}
	if item.Status == "" {
		item.Status = "active"
	}

	attrBytes, err := json.Marshal(item.Attributes)
	if err != nil {
		attrBytes = []byte("{}")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return item, nil, fmt.Errorf("begin upsert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingID       int64
		existingPrice    int64
		existingCurrency string
		existingInStock  int
		firstSeenRaw     string
	)

	err = tx.QueryRowContext(ctx, `
		SELECT id, price_minor, currency, in_stock, first_seen_at
		FROM items
		WHERE source = ? AND external_id = ?
	`, item.Source, item.ExternalID).Scan(&existingID, &existingPrice, &existingCurrency, &existingInStock, &firstSeenRaw)

	var events []domain.Event
	nowStr := now.Format(time.RFC3339)

	if errors.Is(err, sql.ErrNoRows) {
		res, insErr := tx.ExecContext(ctx, `
			INSERT INTO items (
				source, external_id, url, title, category, price_minor, currency,
				in_stock, status, attributes_json, content_hash, degraded, first_seen_at, last_seen_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			item.Source, item.ExternalID, item.URL, item.Title, item.Category,
			item.PriceMinor, item.Currency, boolToInt(item.InStock), item.Status,
			string(attrBytes), item.ContentHash, boolToInt(item.Degraded), nowStr, nowStr,
		)
		if insErr != nil {
			return item, nil, fmt.Errorf("insert item: %w", insErr)
		}
		item.ID, _ = res.LastInsertId()
		item.FirstSeenAt = now
		item.LastSeenAt = now

		if _, histErr := tx.ExecContext(ctx, `
			INSERT INTO price_history (item_id, price_minor, currency, in_stock, recorded_at)
			VALUES (?, ?, ?, ?, ?)
		`, item.ID, item.PriceMinor, item.Currency, boolToInt(item.InStock), nowStr); histErr != nil {
			return item, nil, fmt.Errorf("insert initial price history: %w", histErr)
		}

		events = append(events, domain.Event{
			Source:        item.Source,
			ItemID:        item.ID,
			Type:          domain.EventItemCreated,
			Title:         item.Title,
			URL:           item.URL,
			NewPriceMinor: item.PriceMinor,
			Currency:      item.Currency,
			Message:       fmt.Sprintf("New item: %s (%.2f %s)", item.Title, item.PriceMajor(), item.Currency),
			CreatedAt:     now,
		})
	} else if err != nil {
		return item, nil, fmt.Errorf("query existing item: %w", err)
	} else {
		item.ID = existingID
		item.FirstSeenAt, _ = time.Parse(time.RFC3339, firstSeenRaw)
		item.LastSeenAt = now

		_, updErr := tx.ExecContext(ctx, `
			UPDATE items
			SET url = ?, title = ?, category = ?, price_minor = ?, currency = ?,
			    in_stock = ?, status = ?, attributes_json = ?, content_hash = ?,
			    degraded = ?, last_seen_at = ?
			WHERE id = ?
		`,
			item.URL, item.Title, item.Category, item.PriceMinor, item.Currency,
			boolToInt(item.InStock), item.Status, string(attrBytes), item.ContentHash,
			boolToInt(item.Degraded), nowStr, item.ID,
		)
		if updErr != nil {
			return item, nil, fmt.Errorf("update item %d: %w", item.ID, updErr)
		}

		wasInStock := existingInStock != 0
		priceChanged := existingPrice != item.PriceMinor || existingCurrency != item.Currency
		stockChanged := wasInStock != item.InStock

		if priceChanged || stockChanged {
			if _, histErr := tx.ExecContext(ctx, `
				INSERT INTO price_history (item_id, price_minor, currency, in_stock, recorded_at)
				VALUES (?, ?, ?, ?, ?)
			`, item.ID, item.PriceMinor, item.Currency, boolToInt(item.InStock), nowStr); histErr != nil {
				return item, nil, fmt.Errorf("insert price history: %w", histErr)
			}
		}

		if existingPrice > 0 && item.PriceMinor > 0 && item.PriceMinor < existingPrice {
			dropPct := (float64(existingPrice-item.PriceMinor) / float64(existingPrice)) * 100.0
			if dropPct >= minDropPercent {
				events = append(events, domain.Event{
					Source:        item.Source,
					ItemID:        item.ID,
					Type:          domain.EventPriceDropped,
					Title:         item.Title,
					URL:           item.URL,
					OldPriceMinor: existingPrice,
					NewPriceMinor: item.PriceMinor,
					Currency:      item.Currency,
					DropPercent:   dropPct,
					Message: fmt.Sprintf(
						"Price dropped %.1f%%: %s (%.2f -> %.2f %s)",
						dropPct, item.Title, float64(existingPrice)/100.0, item.PriceMajor(), item.Currency,
					),
					CreatedAt: now,
				})
			}
		}

		if !wasInStock && item.InStock {
			events = append(events, domain.Event{
				Source:        item.Source,
				ItemID:        item.ID,
				Type:          domain.EventBackInStock,
				Title:         item.Title,
				URL:           item.URL,
				NewPriceMinor: item.PriceMinor,
				Currency:      item.Currency,
				Message:       fmt.Sprintf("Back in stock: %s (%.2f %s)", item.Title, item.PriceMajor(), item.Currency),
				CreatedAt:     now,
			})
		} else if wasInStock && !item.InStock {
			events = append(events, domain.Event{
				Source:    item.Source,
				ItemID:    item.ID,
				Type:      domain.EventOutOfStock,
				Title:     item.Title,
				URL:       item.URL,
				Message:   fmt.Sprintf("Out of stock: %s", item.Title),
				CreatedAt: now,
			})
		}
	}

	if err := tx.Commit(); err != nil {
		return item, nil, fmt.Errorf("commit upsert tx: %w", err)
	}
	return item, events, nil
}

// SaveEvents persists domain events and returns them populated with assigned IDs.
func (s *SQLiteStorage) SaveEvents(ctx context.Context, runID int64, events []domain.Event) ([]domain.Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	saved := make([]domain.Event, 0, len(events))
	for _, ev := range events {
		if ev.CreatedAt.IsZero() {
			ev.CreatedAt = time.Now().UTC()
		}
		ev.RunID = runID
		res, err := s.db.ExecContext(ctx, `
			INSERT INTO events (
				run_id, source, item_id, type, title, url, old_price_minor,
				new_price_minor, currency, drop_percent, message, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			ev.RunID, ev.Source, ev.ItemID, string(ev.Type), ev.Title, ev.URL,
			ev.OldPriceMinor, ev.NewPriceMinor, ev.Currency, ev.DropPercent,
			ev.Message, ev.CreatedAt.UTC().Format(time.RFC3339),
		)
		if err != nil {
			return saved, fmt.Errorf("save event %s: %w", ev.Type, err)
		}
		ev.ID, _ = res.LastInsertId()
		saved = append(saved, ev)
	}
	return saved, nil
}

// MarkEventNotified records when an event was successfully dispatched to the notifier.
func (s *SQLiteStorage) MarkEventNotified(ctx context.Context, eventID int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `UPDATE events SET notified_at = ? WHERE id = ?`, now, eventID)
	return err
}

// ListItems returns all stored items, optionally filtered by source name.
func (s *SQLiteStorage) ListItems(ctx context.Context, source string) ([]domain.Item, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(source) != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, source, external_id, url, title, category, price_minor, currency,
			       in_stock, status, attributes_json, content_hash, degraded, first_seen_at, last_seen_at
			FROM items WHERE source = ? ORDER BY id ASC
		`, source)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, source, external_id, url, title, category, price_minor, currency,
			       in_stock, status, attributes_json, content_hash, degraded, first_seen_at, last_seen_at
			FROM items ORDER BY source ASC, id ASC
		`)
	}
	if err != nil {
		return nil, fmt.Errorf("list items: %w", err)
	}
	defer rows.Close()

	var items []domain.Item
	for rows.Next() {
		var (
			it           domain.Item
			inStockInt   int
			degradedInt  int
			attrJSON     string
			firstSeenRaw string
			lastSeenRaw  string
		)
		if err := rows.Scan(
			&it.ID, &it.Source, &it.ExternalID, &it.URL, &it.Title, &it.Category,
			&it.PriceMinor, &it.Currency, &inStockInt, &it.Status, &attrJSON,
			&it.ContentHash, &degradedInt, &firstSeenRaw, &lastSeenRaw,
		); err != nil {
			return nil, fmt.Errorf("scan item: %w", err)
		}
		it.InStock = inStockInt != 0
		it.Degraded = degradedInt != 0
		it.FirstSeenAt, _ = time.Parse(time.RFC3339, firstSeenRaw)
		it.LastSeenAt, _ = time.Parse(time.RFC3339, lastSeenRaw)
		it.Attributes = make(map[string]any)
		if attrJSON != "" {
			_ = json.Unmarshal([]byte(attrJSON), &it.Attributes)
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// GetSummary returns aggregated database counts and recent runs for /status reporting.
func (s *SQLiteStorage) GetSummary(ctx context.Context) (domain.StorageSummary, error) {
	summary := domain.StorageSummary{
		ItemsBySource: make(map[string]int),
	}

	rows, err := s.db.QueryContext(ctx, `SELECT source, COUNT(*) FROM items GROUP BY source`)
	if err != nil {
		return summary, fmt.Errorf("count items by source: %w", err)
	}
	for rows.Next() {
		var src string
		var cnt int
		if err := rows.Scan(&src, &cnt); err != nil {
			_ = rows.Close()
			return summary, err
		}
		summary.ItemsBySource[src] = cnt
		summary.TotalItems += cnt
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return summary, fmt.Errorf("iterate items by source: %w", err)
	}
	_ = rows.Close()

	runRows, err := s.db.QueryContext(ctx, `
		SELECT id, source, mode, started_at, finished_at, status,
		       fetched_count, items_count, error_count, degraded_count, last_error
		FROM runs
		ORDER BY id DESC
		LIMIT 5
	`)
	if err != nil {
		return summary, fmt.Errorf("query recent runs: %w", err)
	}
	defer runRows.Close()

	for runRows.Next() {
		var (
			rs          domain.RunStats
			startedRaw  string
			finishedRaw sql.NullString
			statusStr   string
		)
		if err := runRows.Scan(
			&rs.ID, &rs.Source, &rs.Mode, &startedRaw, &finishedRaw, &statusStr,
			&rs.FetchedCount, &rs.ItemsCount, &rs.ErrorCount, &rs.DegradedCount, &rs.LastError,
		); err != nil {
			return summary, err
		}
		rs.Status = domain.RunStatus(statusStr)
		rs.StartedAt, _ = time.Parse(time.RFC3339, startedRaw)
		if finishedRaw.Valid && finishedRaw.String != "" {
			t, _ := time.Parse(time.RFC3339, finishedRaw.String)
			rs.FinishedAt = &t
		}
		summary.LastRuns = append(summary.LastRuns, rs)
	}

	return summary, runRows.Err()
}

// Close closes the underlying database connection.
func (s *SQLiteStorage) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
