package exporter

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"time"

	"scraper-kit/internal/domain"
)

// CSVExporter writes items to RFC 4180 CSV with UTF-8 BOM for clean Excel opening.
type CSVExporter struct{}

// NewCSV creates a CSVExporter.
func NewCSV() *CSVExporter {
	return &CSVExporter{}
}

// Format returns "csv".
func (e *CSVExporter) Format() string {
	return "csv"
}

// Export serializes items and configured extra attribute columns to w.
func (e *CSVExporter) Export(_ context.Context, w io.Writer, items []domain.Item, extraColumns []string) error {
	// Write UTF-8 BOM so Excel recognizes Cyrillic/Unicode characters properly.
	if _, err := w.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		return err
	}

	cw := csv.NewWriter(w)
	headers := append([]string{
		"Source", "ExternalID", "Title", "Category", "Price", "Currency", "InStock", "URL", "Degraded", "LastSeenAt",
	}, extraColumns...)

	if err := cw.Write(headers); err != nil {
		return err
	}

	for _, it := range items {
		row := make([]string, 0, len(headers))
		row = append(row,
			it.Source,
			it.ExternalID,
			it.Title,
			it.Category,
			fmt.Sprintf("%.2f", it.PriceMajor()),
			it.Currency,
			strconv.FormatBool(it.InStock),
			it.URL,
			strconv.FormatBool(it.Degraded),
			formatTime(it.LastSeenAt),
		)
		for _, col := range extraColumns {
			row = append(row, attrString(it.Attributes, col))
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}

	cw.Flush()
	return cw.Error()
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func attrString(attrs map[string]any, key string) string {
	if attrs == nil {
		return ""
	}
	v, ok := attrs[key]
	if !ok || v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}
