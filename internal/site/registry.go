package site

import (
	"fmt"
	"sync"

	"scraper-kit/internal/domain"
	"scraper-kit/internal/site/demo"
)

// Registry maps adapter names configured in config.yaml to their constructor factories.
type Registry struct {
	mu        sync.RWMutex
	factories map[string]domain.AdapterFactory
}

// NewRegistry creates an empty adapter registry.
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[string]domain.AdapterFactory),
	}
}

// NewDefaultRegistry creates a registry pre-populated with built-in adapters.
func NewDefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register("demo", demo.New)
	r.Register("generic", demo.New)
	return r
}

// Register associates an adapter name with its factory.
func (r *Registry) Register(name string, factory domain.AdapterFactory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[name] = factory
}

// Build instantiates a SiteAdapter for the given source configuration.
func (r *Registry) Build(cfg domain.SourceRuntimeConfig) (domain.SiteAdapter, error) {
	r.mu.RLock()
	factory, ok := r.factories[cfg.Adapter]
	r.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("unknown site adapter %q (register it in internal/site/registry.go)", cfg.Adapter)
	}
	return factory(cfg)
}
