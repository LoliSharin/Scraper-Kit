package fetcher

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"scraper-kit/internal/domain"
)

// AdaptiveLimiter implements an AIMD (Additive Increase, Multiplicative Decrease) rate limiter.
type AdaptiveLimiter struct {
	mu           sync.Mutex
	limiter      *rate.Limiter
	currentRPS   float64
	minRPS       float64
	maxRPS       float64
	successCount int
	pauseUntil   time.Time
}

// NewAdaptiveLimiter constructs a rate limiter bounded between minRPS and maxRPS.
func NewAdaptiveLimiter(initialRPS, minRPS, maxRPS float64) *AdaptiveLimiter {
	if initialRPS <= 0 {
		initialRPS = 1.0
	}
	if minRPS <= 0 {
		minRPS = 0.2
	}
	if maxRPS < initialRPS {
		maxRPS = initialRPS
	}
	if initialRPS < minRPS {
		initialRPS = minRPS
	}
	return &AdaptiveLimiter{
		limiter:    rate.NewLimiter(rate.Limit(initialRPS), max(1, int(math.Ceil(initialRPS)))),
		currentRPS: initialRPS,
		minRPS:     minRPS,
		maxRPS:     maxRPS,
	}
}

// Wait blocks until the next request slot is permitted or ctx is cancelled.
func (a *AdaptiveLimiter) Wait(ctx context.Context) error {
	a.mu.Lock()
	pause := time.Until(a.pauseUntil)
	lim := a.limiter
	a.mu.Unlock()

	if pause > 0 {
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}

	return lim.Wait(ctx)
}

// OnSuccess gradually ramps RPS back up after sustained healthy responses.
func (a *AdaptiveLimiter) OnSuccess(latency time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if latency > 5*time.Second {
		a.decreaseLocked(0.8, 0)
		return
	}

	a.successCount++
	if a.successCount >= 10 && a.currentRPS < a.maxRPS {
		a.successCount = 0
		next := math.Min(a.maxRPS, a.currentRPS*1.1)
		a.setRPSLocked(next)
	}
}

// OnRateLimit cuts RPS in half and applies optional Retry-After pause.
func (a *AdaptiveLimiter) OnRateLimit(retryAfter time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.decreaseLocked(0.5, retryAfter)
}

// CurrentRPS returns the active requests-per-second limit.
func (a *AdaptiveLimiter) CurrentRPS() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.currentRPS
}

func (a *AdaptiveLimiter) decreaseLocked(factor float64, retryAfter time.Duration) {
	a.successCount = 0
	next := math.Max(a.minRPS, a.currentRPS*factor)
	a.setRPSLocked(next)
	if retryAfter > 0 {
		until := time.Now().Add(retryAfter)
		if until.After(a.pauseUntil) {
			a.pauseUntil = until
		}
	}
}

func (a *AdaptiveLimiter) setRPSLocked(rps float64) {
	a.currentRPS = rps
	a.limiter.SetLimit(rate.Limit(rps))
	a.limiter.SetBurst(max(1, int(math.Ceil(rps))))
}

// CircuitBreaker pauses a source after repeated failures or an explicit access restriction.
type CircuitBreaker struct {
	mu               sync.Mutex
	failureThreshold int
	cooldown         time.Duration
	failures         int
	openUntil        time.Time
	lastReason       string
}

// NewCircuitBreaker constructs a circuit breaker for one source.
func NewCircuitBreaker(threshold int, cooldown time.Duration) *CircuitBreaker {
	if threshold <= 0 {
		threshold = 5
	}
	if cooldown <= 0 {
		cooldown = 15 * time.Minute
	}
	return &CircuitBreaker{
		failureThreshold: threshold,
		cooldown:         cooldown,
	}
}

// Allow checks whether requests may proceed. Returns an error when the circuit is open.
func (cb *CircuitBreaker) Allow() error {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if time.Now().Before(cb.openUntil) {
		remaining := time.Until(cb.openUntil).Round(time.Second)
		return &domain.ScraperError{
			Kind:    domain.ErrAccessRestricted,
			Message: fmt.Sprintf("circuit breaker open for %s (%s)", remaining, cb.lastReason),
		}
	}
	return nil
}

// RecordSuccess resets the consecutive failure counter.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures = 0
	cb.lastReason = ""
}

// RecordFailure updates failure state; immediate=true trips the breaker right away.
func (cb *CircuitBreaker) RecordFailure(reason string, immediate bool) (tripped bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.failures++
	cb.lastReason = reason
	if immediate || cb.failures >= cb.failureThreshold {
		cb.openUntil = time.Now().Add(cb.cooldown)
		return true
	}
	return false
}

// Reset manually closes the breaker (for example, after /reload or operator action).
func (cb *CircuitBreaker) Reset() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures = 0
	cb.openUntil = time.Time{}
	cb.lastReason = ""
}

// DefaultResponseClassifier inspects HTTP status and body signatures to classify failures cleanly.
type DefaultResponseClassifier struct{}

// Classify returns nil for usable responses or a structured *domain.ScraperError.
func (DefaultResponseClassifier) Classify(resp domain.FetchResponse) error {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &domain.ScraperError{
			Kind:       domain.ErrRateLimited,
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Headers.Get("Retry-After")),
			Message:    "target returned HTTP 429 Too Many Requests",
		}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &domain.ScraperError{
			Kind:       domain.ErrAccessRestricted,
			StatusCode: resp.StatusCode,
			Message:    "target restricted access (check credentials, API access, or rate policy)",
		}
	case resp.StatusCode >= 500:
		return &domain.ScraperError{
			Kind:       domain.ErrTransient,
			StatusCode: resp.StatusCode,
			Message:    "target returned server error",
		}
	case resp.StatusCode >= 400:
		return &domain.ScraperError{
			Kind:       domain.ErrTransient,
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode),
		}
	}

	lower := bytes.ToLower(resp.Body)

	// Detect explicit challenge / login wall pages so the engine stops gracefully instead of looping.
	accessMarkers := [][]byte{
		[]byte("g-recaptcha"),
		[]byte("h-captcha"),
		[]byte("cf-turnstile"),
		[]byte("verify you are human"),
		[]byte("access denied"),
		[]byte("captcha"),
	}
	if len(lower) < 65536 {
		for _, m := range accessMarkers {
			if bytes.Contains(lower, m) && !bytes.Contains(lower, []byte("application/ld+json")) {
				return &domain.ScraperError{
					Kind:       domain.ErrAccessRestricted,
					StatusCode: resp.StatusCode,
					Message:    fmt.Sprintf("response indicates challenge or access restriction (%s)", string(m)),
				}
			}
		}
	}

	// Detect empty client-side SPA shells that require JS rendering.
	if looksLikeSPAShell(lower) {
		return &domain.ScraperError{
			Kind:       domain.ErrJSRenderRequired,
			StatusCode: resp.StatusCode,
			Message:    "response appears to be an empty client-side SPA shell requiring browser rendering",
		}
	}

	return nil
}

func looksLikeSPAShell(lower []byte) bool {
	if len(lower) == 0 || len(lower) > 20000 {
		return false
	}
	hasShellMarker := bytes.Contains(lower, []byte(`<div id="root"></div>`)) ||
		bytes.Contains(lower, []byte(`<div id="app"></div>`)) ||
		bytes.Contains(lower, []byte(`enable javascript to run this app`)) ||
		bytes.Contains(lower, []byte(`you need to enable javascript`))
	if !hasShellMarker {
		return false
	}
	// If meaningful structured content is already embedded, HTTP parsing can still handle it.
	if bytes.Contains(lower, []byte(`__next_data__`)) || bytes.Contains(lower, []byte(`application/ld+json`)) {
		return false
	}
	return true
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
