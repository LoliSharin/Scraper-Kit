package extractor

import (
	"os"
	"path/filepath"
	"testing"

	"scraper-kit/internal/domain"
)

func TestParsePriceMinor(t *testing.T) {
	cases := []struct {
		raw      string
		defCur   string
		wantMin  int64
		wantCur  string
		wantOkay bool
	}{
		{"£51.77", "USD", 5177, "GBP", true},
		{"1 250 ₽", "RUB", 125000, "RUB", true},
		{"1,299.50 USD", "RUB", 129950, "USD", true},
		{"2.499,90 €", "RUB", 249990, "EUR", true},
		{"free", "RUB", 0, "RUB", false},
	}

	for _, tc := range cases {
		gotMin, gotCur, ok := ParsePriceMinor(tc.raw, tc.defCur)
		if ok != tc.wantOkay || gotMin != tc.wantMin || gotCur != tc.wantCur {
			t.Errorf("ParsePriceMinor(%q) = (%d, %q, %v), want (%d, %q, %v)",
				tc.raw, gotMin, gotCur, ok, tc.wantMin, tc.wantCur, tc.wantOkay)
		}
	}
}

func TestExtractorJSONLDPriority(t *testing.T) {
	html := `<!doctype html>
<html>
<head>
<script type="application/ld+json">
{
  "@context": "https://schema.org",
  "@type": "ItemList",
  "itemListElement": [
    {
      "@type": "ListItem",
      "item": {
        "@type": "Product",
        "sku": "SKU-42",
        "name": "Winter Jacket",
        "url": "/p/winter-jacket",
        "offers": {
          "@type": "Offer",
          "price": "4990.00",
          "priceCurrency": "RUB",
          "availability": "https://schema.org/InStock"
        }
      }
    }
  ]
}
</script>
</head>
<body><div class="completely-redesigned-holiday-dom"></div></body>
</html>`

	prof, err := ParseProfile([]byte(`
name: test
currency: RUB
strategy_order: [json_ld, dom]
dom:
  card_selectors: [".old-card"]
`))
	if err != nil {
		t.Fatalf("ParseProfile: %v", err)
	}

	ext := NewFromProfile(prof)
	out, err := ext.Extract("shop", domain.FetchResponse{
		FinalURL: "https://shop.example/catalog",
		Body:     []byte(html),
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if out.Result.StrategyUsed != "json_ld" {
		t.Fatalf("expected json_ld strategy, got %q", out.Result.StrategyUsed)
	}
	if len(out.Result.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(out.Result.Items))
	}
	it := out.Result.Items[0]
	if it.ExternalID != "SKU-42" || it.PriceMinor != 499000 || it.Currency != "RUB" || it.URL != "https://shop.example/p/winter-jacket" {
		t.Fatalf("unexpected item: %+v", it)
	}
}

func TestExtractorDOMFallbackAndHotReload(t *testing.T) {
	dir := t.TempDir()
	profilePath := filepath.Join(dir, "site.yaml")

	initialProfile := `
name: sandbox
currency: GBP
strategy_order: [json_ld, dom]
pagination:
  next_selectors: ["li.next a", ".holiday-next a"]
dom:
  card_selectors: ["article.product_pod", ".holiday-card"]
  fields:
    title:
      required: true
      selectors: ["h3 a", ".holiday-title"]
    url:
      required: true
      attr: href
      selectors: ["h3 a", "a"]
    price:
      required: true
      selectors: [".price_color"]
      regex_fallback: '£\s*\d+(?:\.\d{2})?'
    rating:
      required: false
      attr: class
      selectors: ["p.star-rating"]
      value_map:
        Three: "3"
`
	if err := os.WriteFile(profilePath, []byte(initialProfile), 0o644); err != nil {
		t.Fatal(err)
	}

	ext, err := NewFromFile(profilePath)
	if err != nil {
		t.Fatalf("NewFromFile: %v", err)
	}

	// Simulate a New Year redesign where primary card & price classes changed,
	// forcing fallback card selector + regex_fallback for price.
	redesignedHTML := `
<div class="holiday-card">
  <a class="holiday-title" href="catalogue/book-1/index.html">Festive Book</a>
  <span class="new-year-price-badge">Sale £19.99</span>
</div>
<div class="holiday-next"><a href="page-2.html">Next</a></div>
`
	out, err := ext.Extract("sandbox", domain.FetchResponse{
		FinalURL: "https://books.example/index.html",
		Body:     []byte(redesignedHTML),
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(out.Result.Items) != 1 {
		t.Fatalf("expected 1 item via fallback, got %d", len(out.Result.Items))
	}
	it := out.Result.Items[0]
	if it.Title != "Festive Book" || it.PriceMinor != 1999 || it.Currency != "GBP" {
		t.Fatalf("unexpected item: %+v", it)
	}
	if out.NextPageURL != "https://books.example/page-2.html" {
		t.Fatalf("unexpected next page URL: %q", out.NextPageURL)
	}

	// Hot-reload updated profile that promotes the new selector and maps a new custom attribute.
	updatedProfile := `
name: sandbox
currency: GBP
strategy_order: [dom]
dom:
  card_selectors: [".holiday-card"]
  fields:
    title:
      required: true
      selectors: [".holiday-title"]
    url:
      required: true
      attr: href
      selectors: ["a"]
    price:
      required: true
      selectors: [".new-year-price-badge"]
    badge:
      required: false
      selectors: [".new-year-price-badge"]
`
	if err := os.WriteFile(profilePath, []byte(updatedProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ext.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	out2, err := ext.Extract("sandbox", domain.FetchResponse{
		FinalURL: "https://books.example/index.html",
		Body:     []byte(redesignedHTML),
	})
	if err != nil {
		t.Fatalf("Extract after reload: %v", err)
	}
	if got := out2.Result.Items[0].Attributes["badge"]; got != "Sale £19.99" {
		t.Fatalf("expected reloaded badge attribute, got %v", got)
	}
}
