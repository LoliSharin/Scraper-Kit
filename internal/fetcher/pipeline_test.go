package fetcher

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"scraper-kit/internal/domain"
)

type stubFetcher struct {
	mode  domain.FetchMode
	calls atomic.Int32
	fn    func(attempt int32, req domain.FetchRequest) (domain.FetchResponse, error)
}

func (s *stubFetcher) Mode() domain.FetchMode { return s.mode }
func (s *stubFetcher) Close() error           { return nil }
func (s *stubFetcher) Fetch(_ context.Context, req domain.FetchRequest) (domain.FetchResponse, error) {
	n := s.calls.Add(1)
	return s.fn(n, req)
}

func TestPipelineRateLimitRetryAndAIMD(t *testing.T) {
	httpStub := &stubFetcher{
		mode: domain.FetchModeHTTP,
		fn: func(attempt int32, req domain.FetchRequest) (domain.FetchResponse, error) {
			if attempt == 1 {
				return domain.FetchResponse{
					StatusCode: http.StatusTooManyRequests,
					Headers:    http.Header{"Retry-After": []string{"0"}},
					FinalURL:   req.URL,
				}, nil
			}
			return domain.FetchResponse{
				StatusCode: http.StatusOK,
				FinalURL:   req.URL,
				Body:       []byte("<html><body><h1>OK</h1></body></html>"),
				Latency:    10 * time.Millisecond,
			}, nil
		},
	}

	pipe := NewPipeline(PipelineConfig{
		Source:         "test",
		DefaultMode:    domain.FetchModeHTTP,
		InitialRPS:     10,
		MinRPS:         1,
		MaxRPS:         20,
		RetryMax:       2,
		RetryBaseDelay: 5 * time.Millisecond,
	}, map[domain.FetchMode]domain.Fetcher{
		domain.FetchModeHTTP: httpStub,
	}, DefaultResponseClassifier{}, nil)

	resp, err := pipe.Fetch(context.Background(), domain.FetchRequest{URL: "https://example.com"})
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if resp.StatusCode != http.StatusOK || httpStub.calls.Load() != 2 {
		t.Fatalf("unexpected response/calls: status=%d calls=%d", resp.StatusCode, httpStub.calls.Load())
	}
	if pipe.CurrentRPS() >= 10 {
		t.Fatalf("expected AIMD limiter to reduce RPS after 429, got %.2f", pipe.CurrentRPS())
	}
}

func TestPipelineEscalatesOnJSRenderRequired(t *testing.T) {
	const fallbackTestMode domain.FetchMode = "fallback"

	httpStub := &stubFetcher{
		mode: domain.FetchModeHTTP,
		fn: func(_ int32, req domain.FetchRequest) (domain.FetchResponse, error) {
			return domain.FetchResponse{
				StatusCode: http.StatusOK,
				FinalURL:   req.URL,
				Body:       []byte(`<html><body><div id="root"></div><noscript>You need to enable JavaScript</noscript></body></html>`),
			}, nil
		},
	}
	fallbackStub := &stubFetcher{
		mode: fallbackTestMode,
		fn: func(_ int32, req domain.FetchRequest) (domain.FetchResponse, error) {
			return domain.FetchResponse{
				StatusCode: http.StatusOK,
				FinalURL:   req.URL,
				Body:       []byte(`<html><body><article class="card">Rendered item</article></body></html>`),
				UsedMode:   fallbackTestMode,
			}, nil
		},
	}

	pipe := NewPipeline(PipelineConfig{
		Source:        "spa",
		DefaultMode:   domain.FetchModeHTTP,
		FallbackModes: []domain.FetchMode{fallbackTestMode},
		InitialRPS:    50,
		MaxRPS:        50,
	}, map[domain.FetchMode]domain.Fetcher{
		domain.FetchModeHTTP: httpStub,
		fallbackTestMode:     fallbackStub,
	}, DefaultResponseClassifier{}, nil)

	resp1, err := pipe.Fetch(context.Background(), domain.FetchRequest{URL: "https://spa.example/1"})
	if err != nil {
		t.Fatalf("expected escalation to fallback mode, got %v", err)
	}
	if resp1.UsedMode != fallbackTestMode {
		t.Fatalf("expected fallback mode, got %s", resp1.UsedMode)
	}

	// Second request should go directly to fallback mode thanks to cached escalation.
	_, err = pipe.Fetch(context.Background(), domain.FetchRequest{URL: "https://spa.example/2"})
	if err != nil {
		t.Fatalf("second fetch failed: %v", err)
	}
	if httpStub.calls.Load() != 1 || fallbackStub.calls.Load() != 2 {
		t.Fatalf("expected cached escalation (http=1, fallback=2), got http=%d fallback=%d",
			httpStub.calls.Load(), fallbackStub.calls.Load())
	}
}

func TestPipelineCircuitBreakerStopsOnAccessRestricted(t *testing.T) {
	httpStub := &stubFetcher{
		mode: domain.FetchModeHTTP,
		fn: func(_ int32, req domain.FetchRequest) (domain.FetchResponse, error) {
			return domain.FetchResponse{
				StatusCode: http.StatusForbidden,
				FinalURL:   req.URL,
				Body:       []byte("Access denied"),
			}, nil
		},
	}

	pipe := NewPipeline(PipelineConfig{
		Source:           "restricted",
		DefaultMode:      domain.FetchModeHTTP,
		InitialRPS:       50,
		MaxRPS:           50,
		RetryMax:         3,
		FailureThreshold: 5,
		Cooldown:         5 * time.Minute,
	}, map[domain.FetchMode]domain.Fetcher{
		domain.FetchModeHTTP: httpStub,
	}, DefaultResponseClassifier{}, nil)

	_, err := pipe.Fetch(context.Background(), domain.FetchRequest{URL: "https://protected.example"})
	if !domain.IsErrorKind(err, domain.ErrAccessRestricted) {
		t.Fatalf("expected ErrAccessRestricted, got %v", err)
	}
	// Must not retry 403.
	if httpStub.calls.Load() != 1 {
		t.Fatalf("expected 1 call without retries on 403, got %d", httpStub.calls.Load())
	}

	// Subsequent call must be blocked locally by circuit breaker without hitting target.
	_, err = pipe.Fetch(context.Background(), domain.FetchRequest{URL: "https://protected.example/page2"})
	if !domain.IsErrorKind(err, domain.ErrAccessRestricted) {
		t.Fatalf("expected circuit breaker ErrAccessRestricted, got %v", err)
	}
	if httpStub.calls.Load() != 1 {
		t.Fatalf("expected circuit breaker to prevent second network call, got %d calls", httpStub.calls.Load())
	}

	// ResetBreaker re-enables requests (used by /reload).
	pipe.ResetBreaker()
	_, _ = pipe.Fetch(context.Background(), domain.FetchRequest{URL: "https://protected.example/page3"})
	if httpStub.calls.Load() != 2 {
		t.Fatalf("expected ResetBreaker to allow probing again, got %d calls", httpStub.calls.Load())
	}
}
