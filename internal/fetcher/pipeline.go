package fetcher

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"scraper-kit/internal/domain"
)

// PipelineConfig controls retries, escalation, rate limiting, and circuit breaking for a source.
type PipelineConfig struct {
	Source           string
	DefaultMode      domain.FetchMode
	FallbackModes    []domain.FetchMode
	InitialRPS       float64
	MinRPS           float64
	MaxRPS           float64
	RetryMax         int
	RetryBaseDelay   time.Duration
	FailureThreshold int
	Cooldown         time.Duration
	EscalationTTL    time.Duration
}

// Pipeline orchestrates multi-stage fetching with adaptive rate limiting, retries,
// circuit breaking, and automatic mode escalation (e.g. HTTP -> Browser on SPA shells).
type Pipeline struct {
	cfg        PipelineConfig
	backends   map[domain.FetchMode]domain.Fetcher
	classifier domain.ResponseClassifier
	limiter    *AdaptiveLimiter
	breaker    *CircuitBreaker
	logger     *slog.Logger

	mu             sync.Mutex
	escalatedMode  domain.FetchMode
	escalatedUntil time.Time
}

// NewPipeline constructs a resilient fetch pipeline for a single source.
func NewPipeline(
	cfg PipelineConfig,
	backends map[domain.FetchMode]domain.Fetcher,
	classifier domain.ResponseClassifier,
	logger *slog.Logger,
) *Pipeline {
	if cfg.DefaultMode == "" {
		cfg.DefaultMode = domain.FetchModeHTTP
	}
	if cfg.RetryMax <= 0 {
		cfg.RetryMax = 3
	}
	if cfg.RetryBaseDelay <= 0 {
		cfg.RetryBaseDelay = 1 * time.Second
	}
	if cfg.EscalationTTL <= 0 {
		cfg.EscalationTTL = 30 * time.Minute
	}
	if classifier == nil {
		classifier = DefaultResponseClassifier{}
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Pipeline{
		cfg:        cfg,
		backends:   backends,
		classifier: classifier,
		limiter:    NewAdaptiveLimiter(cfg.InitialRPS, cfg.MinRPS, cfg.MaxRPS),
		breaker:    NewCircuitBreaker(cfg.FailureThreshold, cfg.Cooldown),
		logger:     logger,
	}
}

// Fetch executes a request through circuit breaker, adaptive limiter, retries, and fallback modes.
func (p *Pipeline) Fetch(ctx context.Context, req domain.FetchRequest) (domain.FetchResponse, error) {
	if err := p.breaker.Allow(); err != nil {
		return domain.FetchResponse{}, err
	}

	modes := p.resolveModes(req.Mode)
	var lastErr error

	for modeIdx, mode := range modes {
		backend, ok := p.backends[mode]
		if !ok {
			lastErr = domain.NewError(domain.ErrInvalidConfig, fmt.Sprintf("fetcher mode %q is not registered", mode), nil)
			continue
		}

		reqCopy := req
		reqCopy.Mode = mode

		resp, err := p.fetchWithRetry(ctx, backend, reqCopy)
		if err == nil {
			p.breaker.RecordSuccess()
			if modeIdx > 0 {
				p.cacheEscalation(mode)
			}
			return resp, nil
		}

		lastErr = err
		kind, _ := domain.ErrorKindOf(err)

		switch kind {
		case domain.ErrAccessRestricted:
			// Never loop or attempt to bypass access controls: trip circuit breaker immediately.
			p.breaker.RecordFailure(err.Error(), true)
			return resp, err
		case domain.ErrJSRenderRequired:
			// Escalate cleanly to the next mode if configured.
			p.logger.Warn("escalating fetch mode after JS-only response",
				"source", p.cfg.Source,
				"url", req.URL,
				"from_mode", mode,
			)
			continue
		default:
			p.breaker.RecordFailure(err.Error(), false)
			return resp, err
		}
	}

	return domain.FetchResponse{}, lastErr
}

func (p *Pipeline) fetchWithRetry(ctx context.Context, backend domain.Fetcher, req domain.FetchRequest) (domain.FetchResponse, error) {
	var lastResp domain.FetchResponse
	var lastErr error

	for attempt := 0; attempt <= p.cfg.RetryMax; attempt++ {
		if err := p.limiter.Wait(ctx); err != nil {
			return domain.FetchResponse{}, err
		}

		resp, err := backend.Fetch(ctx, req)
		if err == nil {
			err = p.classifier.Classify(resp)
		}
		if err == nil {
			p.limiter.OnSuccess(resp.Latency)
			return resp, nil
		}

		lastResp = resp
		lastErr = err

		kind, _ := domain.ErrorKindOf(err)
		if kind == domain.ErrAccessRestricted || kind == domain.ErrJSRenderRequired ||
			kind == domain.ErrInvalidConfig {
			return lastResp, lastErr
		}

		if kind == domain.ErrRateLimited {
			var retryAfter time.Duration
			if se, ok := err.(*domain.ScraperError); ok {
				retryAfter = se.RetryAfter
			}
			p.limiter.OnRateLimit(retryAfter)
			p.logger.Warn("rate limited, reducing RPS",
				"source", p.cfg.Source,
				"url", req.URL,
				"new_rps", p.limiter.CurrentRPS(),
				"retry_after", retryAfter,
			)
		}

		if attempt == p.cfg.RetryMax {
			break
		}

		delay := p.backoffDelay(attempt, err)
		p.logger.Debug("retrying fetch",
			"source", p.cfg.Source,
			"url", req.URL,
			"attempt", attempt+1,
			"delay", delay,
			"error", err,
		)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastResp, ctx.Err()
		case <-timer.C:
		}
	}

	return lastResp, lastErr
}

func (p *Pipeline) backoffDelay(attempt int, err error) time.Duration {
	if se, ok := err.(*domain.ScraperError); ok && se.RetryAfter > 0 {
		return se.RetryAfter
	}
	base := p.cfg.RetryBaseDelay * time.Duration(1<<min(attempt, 5))
	jitter := time.Duration(rand.Int64N(int64(base/2 + 1)))
	return base + jitter
}

func (p *Pipeline) resolveModes(requested domain.FetchMode) []domain.FetchMode {
	p.mu.Lock()
	escalated := p.escalatedMode
	if time.Now().After(p.escalatedUntil) {
		escalated = ""
	}
	p.mu.Unlock()

	primary := requested
	if primary == "" {
		primary = p.cfg.DefaultMode
	}
	if escalated != "" {
		primary = escalated
	}

	modes := []domain.FetchMode{primary}
	for _, fb := range p.cfg.FallbackModes {
		if fb != "" && fb != primary {
			modes = append(modes, fb)
		}
	}
	return modes
}

func (p *Pipeline) cacheEscalation(mode domain.FetchMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.escalatedMode = mode
	p.escalatedUntil = time.Now().Add(p.cfg.EscalationTTL)
}

// ResetBreaker clears an open circuit breaker and cached mode escalation (e.g. on /reload).
func (p *Pipeline) ResetBreaker() {
	p.breaker.Reset()
	p.mu.Lock()
	p.escalatedMode = ""
	p.escalatedUntil = time.Time{}
	p.mu.Unlock()
}

// CurrentRPS exposes the active adaptive rate for status reporting.
func (p *Pipeline) CurrentRPS() float64 {
	return p.limiter.CurrentRPS()
}
