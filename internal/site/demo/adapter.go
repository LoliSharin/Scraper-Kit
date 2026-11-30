package demo

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"

	"scraper-kit/internal/domain"
	"scraper-kit/internal/extractor"
)

// Adapter is a YAML-profile-driven SiteAdapter tested against the books.toscrape.com sandbox
// and reusable as a generic starting point for catalog sites.
type Adapter struct {
	name        string
	defaultMode domain.FetchMode
	maxPages    int
	ext         *extractor.Extractor
}

// New constructs a profile-backed adapter for a source.
func New(cfg domain.SourceRuntimeConfig) (domain.SiteAdapter, error) {
	if strings.TrimSpace(cfg.ProfilePath) == "" {
		return nil, fmt.Errorf("source %q requires a YAML selector profile path", cfg.Name)
	}
	ext, err := extractor.NewFromFile(cfg.ProfilePath)
	if err != nil {
		return nil, err
	}
	mode := cfg.DefaultMode
	if mode == "" {
		mode = domain.FetchModeHTTP
	}
	return &Adapter{
		name:        cfg.Name,
		defaultMode: mode,
		maxPages:    cfg.MaxPages,
		ext:         ext,
	}, nil
}

// Name returns the configured source name.
func (a *Adapter) Name() string {
	return a.name
}

// SeedTasks creates initial listing tasks from start_urls.
func (a *Adapter) SeedTasks(_ context.Context, cfg domain.SourceRuntimeConfig) ([]domain.Task, error) {
	if len(cfg.StartURLs) == 0 {
		return nil, fmt.Errorf("source %q has no start_urls configured", cfg.Name)
	}
	tasks := make([]domain.Task, 0, len(cfg.StartURLs))
	for _, u := range cfg.StartURLs {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		tasks = append(tasks, domain.Task{
			Key:    fmt.Sprintf("%s:listing:%s", a.name, u),
			Source: a.name,
			Type:   domain.TaskListing,
			Page:   1,
			Request: domain.FetchRequest{
				URL:  u,
				Mode: a.defaultMode,
			},
		})
	}
	return tasks, nil
}

// Handle extracts items and pagination tasks using the hot-reloadable YAML profile.
func (a *Adapter) Handle(_ context.Context, task domain.Task, resp domain.FetchResponse) (domain.ParseResult, error) {
	out, err := a.ext.Extract(a.name, resp)
	if err != nil {
		return domain.ParseResult{}, err
	}

	// Normalize stable ExternalID from URL path slug when the profile does not set an explicit ID.
	for i := range out.Result.Items {
		it := &out.Result.Items[i]
		if it.ExternalID == "" || it.ExternalID == it.URL {
			if slug := slugFromURL(it.URL); slug != "" {
				it.ExternalID = slug
				it.ContentHash = it.ComputeHash()
			}
		}
	}

	if out.NextPageURL != "" && (a.maxPages <= 0 || task.Page < a.maxPages) {
		out.Result.NextTasks = append(out.Result.NextTasks, domain.Task{
			Key:    fmt.Sprintf("%s:listing:%s", a.name, out.NextPageURL),
			Source: a.name,
			Type:   domain.TaskListing,
			Depth:  task.Depth + 1,
			Page:   task.Page + 1,
			Request: domain.FetchRequest{
				URL:  out.NextPageURL,
				Mode: a.defaultMode,
			},
		})
	}

	return out.Result, nil
}

// Reload hot-reloads the YAML selector profile from disk.
func (a *Adapter) Reload() error {
	return a.ext.Reload()
}

func slugFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	cleaned := strings.TrimSuffix(u.Path, "/index.html")
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" {
		return ""
	}
	return path.Base(cleaned)
}
