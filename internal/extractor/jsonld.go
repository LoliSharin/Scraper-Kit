package extractor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"scraper-kit/internal/domain"
)

// extractJSONLD scans <script type="application/ld+json"> blocks for Schema.org
// Product, Service, or ItemList entries, which survive most visual redesigns.
func extractJSONLD(source string, baseURL string, body []byte, defaultCurrency string) ([]domain.Item, []string) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, []string{fmt.Sprintf("json_ld parse document: %v", err)}
	}

	var items []domain.Item
	var warnings []string
	now := time.Now().UTC()

	doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
		raw := strings.TrimSpace(s.Text())
		if raw == "" {
			return
		}
		var payload any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			warnings = append(warnings, fmt.Sprintf("invalid json-ld block skipped: %v", err))
			return
		}
		collectJSONLDNodes(payload, source, baseURL, defaultCurrency, now, &items)
	})

	return items, warnings
}

func collectJSONLDNodes(node any, source, baseURL, defaultCurrency string, now time.Time, out *[]domain.Item) {
	switch v := node.(type) {
	case []any:
		for _, elem := range v {
			collectJSONLDNodes(elem, source, baseURL, defaultCurrency, now, out)
		}
	case map[string]any:
		if graph, ok := v["@graph"]; ok {
			collectJSONLDNodes(graph, source, baseURL, defaultCurrency, now, out)
		}

		typ := strings.ToLower(stringVal(v["@type"]))
		switch typ {
		case "itemlist":
			if elems, ok := v["itemListElement"]; ok {
				collectJSONLDNodes(elems, source, baseURL, defaultCurrency, now, out)
			}
		case "listitem":
			if inner, ok := v["item"]; ok {
				collectJSONLDNodes(inner, source, baseURL, defaultCurrency, now, out)
			}
		case "product", "service", "book", "offer":
			if item, ok := mapJSONLDItem(v, source, baseURL, defaultCurrency, now); ok {
				*out = append(*out, item)
			}
		}
	}
}

func mapJSONLDItem(m map[string]any, source, baseURL, defaultCurrency string, now time.Time) (domain.Item, bool) {
	title := strings.TrimSpace(stringVal(m["name"]))
	if title == "" {
		return domain.Item{}, false
	}

	rawURL := strings.TrimSpace(stringVal(m["url"]))
	resolvedURL := resolveURL(baseURL, rawURL)
	if resolvedURL == "" {
		resolvedURL = baseURL
	}

	extID := firstNonEmpty(
		stringVal(m["sku"]),
		stringVal(m["productID"]),
		stringVal(m["@id"]),
		resolvedURL,
	)

	var priceMinor int64
	currency := defaultCurrency
	inStock := true

	offers := m["offers"]
	if offerMap := firstOfferMap(offers); offerMap != nil {
		if cur := stringVal(offerMap["priceCurrency"]); cur != "" {
			currency = cur
		}
		if pRaw := stringVal(offerMap["price"]); pRaw != "" {
			if minor, cur, ok := ParsePriceMinor(pRaw, currency); ok {
				priceMinor = minor
				currency = cur
			}
		}
		if avail := strings.ToLower(stringVal(offerMap["availability"])); avail != "" {
			inStock = !strings.Contains(avail, "outofstock") && !strings.Contains(avail, "discontinued")
		}
	} else if pRaw := stringVal(m["price"]); pRaw != "" {
		if minor, cur, ok := ParsePriceMinor(pRaw, currency); ok {
			priceMinor = minor
			currency = cur
		}
	}

	attrs := make(map[string]any)
	if brand := extractBrand(m["brand"]); brand != "" {
		attrs["brand"] = brand
	}
	if rating, ok := m["aggregateRating"].(map[string]any); ok {
		if rv := stringVal(rating["ratingValue"]); rv != "" {
			attrs["rating"] = rv
		}
	}

	item := domain.Item{
		Source:     source,
		ExternalID: extID,
		URL:        resolvedURL,
		Title:      title,
		Category:   stringVal(m["category"]),
		PriceMinor: priceMinor,
		Currency:   currency,
		InStock:    inStock,
		Status:     "active",
		Attributes: attrs,
		FetchedAt:  now,
	}
	item.ContentHash = item.ComputeHash()
	return item, true
}

func firstOfferMap(v any) map[string]any {
	switch o := v.(type) {
	case map[string]any:
		return o
	case []any:
		for _, elem := range o {
			if m, ok := elem.(map[string]any); ok {
				return m
			}
		}
	}
	return nil
}

func extractBrand(v any) string {
	switch b := v.(type) {
	case string:
		return strings.TrimSpace(b)
	case map[string]any:
		return strings.TrimSpace(stringVal(b["name"]))
	}
	return ""
}

func stringVal(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return fmt.Sprintf("%g", t)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func resolveURL(baseRaw, refRaw string) string {
	refRaw = strings.TrimSpace(refRaw)
	if refRaw == "" {
		return ""
	}
	ref, err := url.Parse(refRaw)
	if err != nil {
		return refRaw
	}
	if ref.IsAbs() {
		return ref.String()
	}
	base, err := url.Parse(baseRaw)
	if err != nil {
		return refRaw
	}
	return base.ResolveReference(ref).String()
}
