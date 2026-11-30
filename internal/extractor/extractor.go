package extractor

import (
	"fmt"
	"sync"

	"scraper-kit/internal/domain"
)

// ExtractOutput wraps ParseResult together with an optional next page URL.
type ExtractOutput struct {
	Result      domain.ParseResult
	NextPageURL string
}

// Extractor applies a multi-strategy YAML profile with thread-safe hot-reload support.
type Extractor struct {
	mu          sync.RWMutex
	profilePath string
	profile     *Profile
}

// NewFromFile loads an Extractor from a YAML profile path on disk.
func NewFromFile(profilePath string) (*Extractor, error) {
	p, err := LoadProfile(profilePath)
	if err != nil {
		return nil, err
	}
	return &Extractor{
		profilePath: profilePath,
		profile:     p,
	}, nil
}

// NewFromProfile wraps an already-loaded Profile (useful for unit tests).
func NewFromProfile(p *Profile) *Extractor {
	return &Extractor{profile: p}
}

// Reload re-reads and validates the YAML profile from disk without stopping active workers.
func (e *Extractor) Reload() error {
	if e.profilePath == "" {
		return nil
	}
	p, err := LoadProfile(e.profilePath)
	if err != nil {
		return fmt.Errorf("reload extractor profile %q: %w", e.profilePath, err)
	}
	e.mu.Lock()
	e.profile = p
	e.mu.Unlock()
	return nil
}

// Extract runs strategies in profile.StrategyOrder (e.g. json_ld -> dom) and returns the first match.
func (e *Extractor) Extract(source string, resp domain.FetchResponse) (ExtractOutput, error) {
	e.mu.RLock()
	profile := e.profile
	e.mu.RUnlock()

	if profile == nil {
		return ExtractOutput{}, fmt.Errorf("extractor profile is not loaded")
	}

	var combinedWarnings []string
	var nextPageURL string

	for _, strategy := range profile.StrategyOrder {
		switch strategy {
		case "json_ld":
			items, warns := extractJSONLD(source, resp.FinalURL, resp.Body, profile.Currency)
			combinedWarnings = append(combinedWarnings, warns...)
			if len(items) > 0 {
				// Still extract pagination from DOM if configured so multi-page crawling works with JSON-LD.
				if len(profile.Pagination.NextSelectors) > 0 {
					if domOut, err := extractDOM(source, resp.FinalURL, resp.Body, profile); err == nil {
						nextPageURL = domOut.nextPageURL
					}
				}
				return ExtractOutput{
					Result: domain.ParseResult{
						Items:        items,
						Warnings:     combinedWarnings,
						StrategyUsed: "json_ld",
					},
					NextPageURL: nextPageURL,
				}, nil
			}
		case "dom":
			domOut, err := extractDOM(source, resp.FinalURL, resp.Body, profile)
			if err != nil {
				combinedWarnings = append(combinedWarnings, fmt.Sprintf("dom strategy error: %v", err))
				continue
			}
			combinedWarnings = append(combinedWarnings, domOut.warnings...)
			nextPageURL = domOut.nextPageURL
			return ExtractOutput{
				Result: domain.ParseResult{
					Items:        domOut.items,
					Warnings:     combinedWarnings,
					StrategyUsed: "dom",
					FieldStats:   domOut.fieldStats,
				},
				NextPageURL: nextPageURL,
			}, nil
		}
	}

	return ExtractOutput{
		Result: domain.ParseResult{
			Warnings:     combinedWarnings,
			StrategyUsed: "none",
		},
		NextPageURL: nextPageURL,
	}, nil
}
