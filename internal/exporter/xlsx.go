package exporter

import (
	"context"
	"fmt"
	"io"

	"github.com/xuri/excelize/v2"

	"scraper-kit/internal/domain"
)

// XLSXExporter writes items into a formatted Excel workbook.
type XLSXExporter struct{}

// NewXLSX creates an XLSXExporter.
func NewXLSX() *XLSXExporter {
	return &XLSXExporter{}
}

// Format returns "xlsx".
func (e *XLSXExporter) Format() string {
	return "xlsx"
}

// Export builds an Excel sheet with base columns and configured extra attribute columns.
func (e *XLSXExporter) Export(_ context.Context, w io.Writer, items []domain.Item, extraColumns []string) error {
	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	const sheet = "Items"
	defaultSheet := f.GetSheetName(0)
	if err := f.SetSheetName(defaultSheet, sheet); err != nil {
		return fmt.Errorf("rename sheet: %w", err)
	}

	headers := append([]string{
		"Source", "ExternalID", "Title", "Category", "Price", "Currency", "InStock", "URL", "Degraded", "LastSeenAt",
	}, extraColumns...)

	headerStyle, _ := f.NewStyle(&excelize.Style{
		Font: &excelize.Font{Bold: true},
		Fill: excelize.Fill{Type: "pattern", Color: []string{"#E8EEF5"}, Pattern: 1},
	})

	for colIdx, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(colIdx+1, 1)
		_ = f.SetCellValue(sheet, cell, h)
		if headerStyle != 0 {
			_ = f.SetCellStyle(sheet, cell, cell, headerStyle)
		}
	}

	for rowIdx, it := range items {
		r := rowIdx + 2
		vals := []any{
			it.Source,
			it.ExternalID,
			it.Title,
			it.Category,
			it.PriceMajor(),
			it.Currency,
			it.InStock,
			it.URL,
			it.Degraded,
			formatTime(it.LastSeenAt),
		}
		for _, col := range extraColumns {
			vals = append(vals, attrString(it.Attributes, col))
		}
		for colIdx, val := range vals {
			cell, _ := excelize.CoordinatesToCellName(colIdx+1, r)
			_ = f.SetCellValue(sheet, cell, val)
		}
	}

	if len(headers) > 0 {
		lastCol, _ := excelize.ColumnNumberToName(len(headers))
		_ = f.AutoFilter(sheet, fmt.Sprintf("A1:%s1", lastCol), nil)
		_ = f.SetColWidth(sheet, "A", lastCol, 18)
		_ = f.SetColWidth(sheet, "C", "C", 40)
		_ = f.SetColWidth(sheet, "H", "H", 45)
	}

	if err := f.Write(w); err != nil {
		return fmt.Errorf("write xlsx: %w", err)
	}
	return nil
}
