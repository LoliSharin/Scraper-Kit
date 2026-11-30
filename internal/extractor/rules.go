package extractor

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Profile defines declarative, hot-reloadable extraction rules for a site.
type Profile struct {
	Name          string         `yaml:"name"`
	Currency      string         `yaml:"currency"`
	StrategyOrder []string       `yaml:"strategy_order"` // json_ld | dom
	Pagination    PaginationRule `yaml:"pagination"`
	DOM           DOMRule        `yaml:"dom"`
}

// PaginationRule defines fallback selectors for finding the next page link.
type PaginationRule struct {
	NextSelectors []string `yaml:"next_selectors"`
	Attr          string   `yaml:"attr"`
}

// DOMRule describes card containers and field extraction rules.
type DOMRule struct {
	CardSelectors []string             `yaml:"card_selectors"`
	Fields        map[string]FieldRule `yaml:"fields"`
}

// FieldRule configures resilient extraction for a single core or custom attribute field.
type FieldRule struct {
	Required      bool              `yaml:"required"`
	Selectors     []string          `yaml:"selectors"`
	Attr          string            `yaml:"attr"`
	Regex         string            `yaml:"regex"`
	RegexFallback string            `yaml:"regex_fallback"`
	TrueContains  []string          `yaml:"true_contains"`
	FalseContains []string          `yaml:"false_contains"`
	ValueMap      map[string]string `yaml:"value_map"`
	Default       string            `yaml:"default"`

	compiledRegex         *regexp.Regexp
	compiledRegexFallback *regexp.Regexp
}

// LoadProfile reads and compiles a YAML selector profile from disk.
func LoadProfile(path string) (*Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read profile %q: %w", path, err)
	}
	return ParseProfile(raw)
}

// ParseProfile unmarshals and compiles a YAML selector profile from bytes.
func ParseProfile(raw []byte) (*Profile, error) {
	var p Profile
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("parse profile yaml: %w", err)
	}

	if len(p.StrategyOrder) == 0 {
		p.StrategyOrder = []string{"json_ld", "dom"}
	}
	if p.Currency == "" {
		p.Currency = "RUB"
	}
	if p.Pagination.Attr == "" {
		p.Pagination.Attr = "href"
	}

	for name, rule := range p.DOM.Fields {
		if rule.Regex != "" {
			re, err := regexp.Compile(rule.Regex)
			if err != nil {
				return nil, fmt.Errorf("compile regex for field %q: %w", name, err)
			}
			rule.compiledRegex = re
		}
		if rule.RegexFallback != "" {
			re, err := regexp.Compile(rule.RegexFallback)
			if err != nil {
				return nil, fmt.Errorf("compile regex_fallback for field %q: %w", name, err)
			}
			rule.compiledRegexFallback = re
		}
		p.DOM.Fields[name] = rule
	}

	return &p, nil
}

var priceNumberRE = regexp.MustCompile(`(\d[\d\s\x{00A0},.]*)`)

// ParsePriceMinor parses localized price strings (e.g. "£51.77", "1 250 ₽", "1,299.50 USD")
// into minor currency units (cents/kopecks) and detects currency if present.
func ParsePriceMinor(raw string, defaultCurrency string) (minor int64, currency string, ok bool) {
	currency = detectCurrency(raw, defaultCurrency)
	m := priceNumberRE.FindStringSubmatch(raw)
	if len(m) < 2 {
		return 0, currency, false
	}

	num := strings.TrimSpace(m[1])
	num = strings.ReplaceAll(num, " ", "")
	num = strings.ReplaceAll(num, "\u00a0", "")

	// Normalize thousand vs decimal separators.
	lastDot := strings.LastIndex(num, ".")
	lastComma := strings.LastIndex(num, ",")

	switch {
	case lastDot >= 0 && lastComma >= 0:
		if lastDot > lastComma {
			// 1,234.56 -> remove commas
			num = strings.ReplaceAll(num, ",", "")
		} else {
			// 1.234,56 -> remove dots, comma -> dot
			num = strings.ReplaceAll(num, ".", "")
			num = strings.ReplaceAll(num, ",", ".")
		}
	case lastComma >= 0:
		// If 1 or 2 digits follow the comma, treat as decimal; otherwise thousand separator.
		fracLen := len(num) - lastComma - 1
		if fracLen == 1 || fracLen == 2 {
			num = strings.ReplaceAll(num, ",", ".")
		} else {
			num = strings.ReplaceAll(num, ",", "")
		}
	}

	val, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, currency, false
	}

	return int64(math.Round(val * 100)), currency, true
}

func detectCurrency(raw, fallback string) string {
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(raw, "£") || strings.Contains(lower, "gbp"):
		return "GBP"
	case strings.Contains(raw, "₽") || strings.Contains(lower, "руб") || strings.Contains(lower, "rub"):
		return "RUB"
	case strings.Contains(raw, "€") || strings.Contains(lower, "eur"):
		return "EUR"
	case strings.Contains(raw, "¥") || strings.Contains(lower, "cny") || strings.Contains(lower, "rmb"):
		return "CNY"
	case strings.Contains(raw, "$") || strings.Contains(lower, "usd"):
		return "USD"
	default:
		if fallback != "" {
			return fallback
		}
		return "RUB"
	}
}
