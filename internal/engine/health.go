package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"scraper-kit/internal/config"
	"scraper-kit/internal/domain"
)

// QualityVerdict summarizes page-level sanity checks before writing items to storage.
type QualityVerdict struct {
	Reject   bool
	Degraded bool
	Reasons  []string
}

// EvaluateQuality checks whether parsed results look healthy or indicate a layout breakage.
func EvaluateQuality(res domain.ParseResult, cfg config.QualityGateConfig) QualityVerdict {
	var v QualityVerdict

	if len(res.Items) == 0 {
		v.Reject = true
		v.Degraded = true
		v.Reasons = append(v.Reasons, "parsed 0 items from page (possible layout change or empty page)")
		return v
	}

	if cfg.MinItemsPerPage > 0 && len(res.Items) < cfg.MinItemsPerPage {
		v.Degraded = true
		v.Reasons = append(v.Reasons, fmt.Sprintf("parsed %d items, below expected minimum %d", len(res.Items), cfg.MinItemsPerPage))
	}

	validPrices := 0
	for _, it := range res.Items {
		if it.PriceMinor > 0 {
			validPrices++
		}
	}
	priceRatio := float64(validPrices) / float64(len(res.Items))
	if cfg.MinValidPriceRatio > 0 && priceRatio < cfg.MinValidPriceRatio {
		v.Degraded = true
		v.Reasons = append(v.Reasons, fmt.Sprintf("valid price ratio %.0f%% below threshold %.0f%%", priceRatio*100, cfg.MinValidPriceRatio*100))
		if validPrices == 0 {
			v.Reject = true
		}
	}

	for field, stat := range res.FieldStats {
		if stat.Total == 0 {
			continue
		}
		missRatio := float64(stat.Missing) / float64(stat.Total)
		if stat.Required && missRatio > 0.5 {
			v.Degraded = true
			v.Reasons = append(v.Reasons, fmt.Sprintf("required field %q missing on %.0f%% of cards", field, missRatio*100))
		}
	}

	return v
}

// DumpDebugHTML writes a raw response payload for troubleshooting and rotates old dumps.
func DumpDebugHTML(dir string, limit int, source string, body []byte) (string, error) {
	if strings.TrimSpace(dir) == "" || len(body) == 0 {
		return "", nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create debug dump dir %q: %w", dir, err)
	}

	safeSource := sanitizeFilename(source)
	name := fmt.Sprintf("%s_%s.html", safeSource, time.Now().UTC().Format("20060102_150405"))
	fullPath := filepath.Join(dir, name)
	if err := os.WriteFile(fullPath, body, 0o644); err != nil {
		return "", fmt.Errorf("write debug dump %q: %w", fullPath, err)
	}

	if limit > 0 {
		pruneOldFiles(dir, limit)
	}
	return fullPath, nil
}

func pruneOldFiles(dir string, limit int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= limit {
		return
	}
	type fileMeta struct {
		path    string
		modTime time.Time
	}
	var files []fileMeta
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileMeta{
			path:    filepath.Join(dir, e.Name()),
			modTime: info.ModTime(),
		})
	}
	if len(files) <= limit {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	for i := 0; i < len(files)-limit; i++ {
		_ = os.Remove(files[i].path)
	}
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "source"
	}
	return b.String()
}
