package extractor

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"scraper-kit/internal/domain"
)

var coreFieldNames = map[string]bool{
	"external_id": true,
	"title":       true,
	"url":         true,
	"price":       true,
	"in_stock":    true,
	"category":    true,
}

type domExtractOutput struct {
	items       []domain.Item
	nextPageURL string
	warnings    []string
	fieldStats  map[string]domain.FieldStat
}

// extractDOM executes fallback card and field selector chains defined in the YAML profile.
func extractDOM(source string, baseURL string, body []byte, profile *Profile) (domExtractOutput, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return domExtractOutput{}, fmt.Errorf("parse html document: %w", err)
	}

	out := domExtractOutput{
		fieldStats: make(map[string]domain.FieldStat, len(profile.DOM.Fields)),
	}

	// Extract pagination next page URL via fallback selector chain.
	for idx, sel := range profile.Pagination.NextSelectors {
		node := doc.Find(sel).First()
		if node.Length() == 0 {
			continue
		}
		if rawHref, ok := node.Attr(profile.Pagination.Attr); ok && strings.TrimSpace(rawHref) != "" {
			out.nextPageURL = resolveURL(baseURL, rawHref)
			if idx > 0 {
				out.warnings = append(out.warnings, fmt.Sprintf("pagination used fallback selector #%d (%s)", idx+1, sel))
			}
			break
		}
	}

	// Find cards using the ordered fallback card selector chain.
	var cards *goquery.Selection
	for idx, cardSel := range profile.DOM.CardSelectors {
		found := doc.Find(cardSel)
		if found.Length() > 0 {
			cards = found
			if idx > 0 {
				out.warnings = append(out.warnings, fmt.Sprintf("cards matched fallback selector #%d (%s)", idx+1, cardSel))
			}
			break
		}
	}

	if cards == nil || cards.Length() == 0 {
		out.warnings = append(out.warnings, "no cards matched any configured card_selectors")
		return out, nil
	}

	// Initialize field stats.
	for name, rule := range profile.DOM.Fields {
		out.fieldStats[name] = domain.FieldStat{
			Total:    cards.Length(),
			Required: rule.Required,
		}
	}

	now := time.Now().UTC()
	cards.Each(func(_ int, card *goquery.Selection) {
		item := domain.Item{
			Source:     source,
			Currency:   profile.Currency,
			InStock:    true,
			Status:     "active",
			Attributes: make(map[string]any),
			FetchedAt:  now,
		}

		cardText := strings.TrimSpace(card.Text())

		for fieldName, rule := range profile.DOM.Fields {
			val, usedFallback, found := extractField(card, cardText, rule)
			stat := out.fieldStats[fieldName]
			if found && val != "" {
				stat.Extracted++
			} else {
				stat.Missing++
				if rule.Required {
					item.Degraded = true
					item.Warnings = append(item.Warnings, fmt.Sprintf("missing required field %q", fieldName))
				}
			}
			out.fieldStats[fieldName] = stat

			if usedFallback {
				item.Warnings = append(item.Warnings, fmt.Sprintf("field %q used fallback rule", fieldName))
			}

			applyFieldValue(&item, fieldName, val, baseURL, profile.Currency, rule)
		}

		// Ensure ExternalID falls back to resolved URL or title if not explicitly mapped.
		if item.ExternalID == "" {
			if item.URL != "" {
				item.ExternalID = item.URL
			} else {
				item.ExternalID = item.Title
			}
		}

		if item.Title == "" && item.ExternalID == "" {
			return
		}

		item.ContentHash = item.ComputeHash()
		out.items = append(out.items, item)
	})

	return out, nil
}

func extractField(card *goquery.Selection, cardText string, rule FieldRule) (val string, usedFallback bool, found bool) {
	for idx, sel := range rule.Selectors {
		node := card.Find(sel).First()
		if node.Length() == 0 {
			continue
		}

		var raw string
		if rule.Attr != "" {
			if attrVal, ok := node.Attr(rule.Attr); ok {
				raw = strings.TrimSpace(attrVal)
			}
		} else {
			raw = strings.TrimSpace(node.Text())
		}
		if raw == "" {
			continue
		}

		if rule.compiledRegex != nil {
			raw = applyRegex(rule.compiledRegex, raw)
			if raw == "" {
				continue
			}
		}

		raw = applyValueMap(raw, rule.ValueMap)
		return raw, idx > 0, true
	}

	// Ultimate fallback: regex over full card text when CSS classes changed completely.
	if rule.compiledRegexFallback != nil {
		if matched := applyRegex(rule.compiledRegexFallback, cardText); matched != "" {
			matched = applyValueMap(matched, rule.ValueMap)
			return matched, true, true
		}
	}

	if rule.Default != "" {
		return rule.Default, true, true
	}

	return "", false, false
}

func applyRegex(re interface {
	FindStringSubmatch(string) []string
}, raw string) string {
	m := re.FindStringSubmatch(raw)
	if len(m) == 0 {
		return ""
	}
	if len(m) > 1 && strings.TrimSpace(m[1]) != "" {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(m[0])
}

func applyValueMap(raw string, valueMap map[string]string) string {
	if len(valueMap) == 0 {
		return raw
	}
	lower := strings.ToLower(raw)
	for needle, mapped := range valueMap {
		if strings.Contains(lower, strings.ToLower(needle)) {
			return mapped
		}
	}
	return raw
}

func applyFieldValue(item *domain.Item, fieldName, val, baseURL, defaultCurrency string, rule FieldRule) {
	if val == "" {
		return
	}
	switch fieldName {
	case "external_id":
		item.ExternalID = val
	case "title":
		item.Title = val
	case "url":
		item.URL = resolveURL(baseURL, val)
	case "category":
		item.Category = val
	case "price":
		if minor, cur, ok := ParsePriceMinor(val, defaultCurrency); ok {
			item.PriceMinor = minor
			item.Currency = cur
		} else {
			item.Degraded = true
			item.Warnings = append(item.Warnings, fmt.Sprintf("could not parse price %q", val))
		}
	case "in_stock":
		lower := strings.ToLower(val)
		for _, f := range rule.FalseContains {
			if strings.Contains(lower, strings.ToLower(f)) {
				item.InStock = false
				return
			}
		}
		for _, t := range rule.TrueContains {
			if strings.Contains(lower, strings.ToLower(t)) {
				item.InStock = true
				return
			}
		}
	default:
		if !coreFieldNames[fieldName] {
			item.Attributes[fieldName] = val
		}
	}
}
