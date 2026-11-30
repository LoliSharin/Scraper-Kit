package fetcher

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"scraper-kit/internal/domain"
)

const maxResponseBytes = 10 << 20 // 10 MiB safety limit

// HTTPConfig configures the standard HTTPFetcher.
type HTTPConfig struct {
	Timeout    time.Duration
	UserAgents []string
	Proxies    *ProxyPool
}

// HTTPFetcher implements domain.Fetcher using net/http with cookie jar, proxy failover, and gzip.
type HTTPFetcher struct {
	timeout    time.Duration
	userAgents []string
	proxies    *ProxyPool
	jar        http.CookieJar
	uaCounter  atomic.Uint64

	mu         sync.Mutex
	transports map[string]*http.Transport
}

// NewHTTPFetcher initializes a reusable HTTPFetcher.
func NewHTTPFetcher(cfg HTTPConfig) (*HTTPFetcher, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	uas := cfg.UserAgents
	if len(uas) == 0 {
		uas = []string{"ScraperKit/1.0"}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("create cookie jar: %w", err)
	}

	return &HTTPFetcher{
		timeout:    cfg.Timeout,
		userAgents: uas,
		proxies:    cfg.Proxies,
		jar:        jar,
		transports: make(map[string]*http.Transport),
	}, nil
}

// Mode returns FetchModeHTTP.
func (f *HTTPFetcher) Mode() domain.FetchMode {
	return domain.FetchModeHTTP
}

// Fetch performs an HTTP request and returns a normalized FetchResponse.
func (f *HTTPFetcher) Fetch(ctx context.Context, req domain.FetchRequest) (domain.FetchResponse, error) {
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}

	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, req.URL, bodyReader)
	if err != nil {
		return domain.FetchResponse{}, domain.NewError(domain.ErrInvalidConfig, "build http request", err)
	}

	httpReq.Header.Set("User-Agent", f.nextUserAgent())
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,application/json;q=0.8,*/*;q=0.7")
	httpReq.Header.Set("Accept-Encoding", "gzip")
	httpReq.Header.Set("Accept-Language", "en-US,en;q=0.9,ru;q=0.8")
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}

	proxyURL := f.proxies.Next()
	tr, err := f.transportFor(proxyURL)
	if err != nil {
		return domain.FetchResponse{}, domain.NewError(domain.ErrTransient, "prepare proxy transport", err)
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = f.timeout
	}
	client := &http.Client{
		Transport: tr,
		Jar:       f.jar,
		Timeout:   timeout,
	}

	start := time.Now()
	resp, err := client.Do(httpReq)
	latency := time.Since(start)
	if err != nil {
		f.proxies.ReportFailure(proxyURL)
		return domain.FetchResponse{}, domain.NewError(domain.ErrTransient, "http request failed", err)
	}
	defer resp.Body.Close()
	f.proxies.ReportSuccess(proxyURL)

	var reader io.Reader = io.LimitReader(resp.Body, maxResponseBytes)
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, gzErr := gzip.NewReader(reader)
		if gzErr != nil {
			return domain.FetchResponse{}, domain.NewError(domain.ErrTransient, "open gzip stream", gzErr)
		}
		defer gz.Close()
		reader = io.LimitReader(gz, maxResponseBytes)
	}

	rawBody, err := io.ReadAll(reader)
	if err != nil {
		return domain.FetchResponse{}, domain.NewError(domain.ErrTransient, "read response body", err)
	}

	finalURL := req.URL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	return domain.FetchResponse{
		StatusCode: resp.StatusCode,
		FinalURL:   finalURL,
		Headers:    resp.Header.Clone(),
		Body:       rawBody,
		FetchedAt:  time.Now().UTC(),
		Latency:    latency,
		UsedMode:   domain.FetchModeHTTP,
	}, nil
}

// Close shuts down idle connections across all cached transports.
func (f *HTTPFetcher) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tr := range f.transports {
		tr.CloseIdleConnections()
	}
	return nil
}

func (f *HTTPFetcher) nextUserAgent() string {
	idx := f.uaCounter.Add(1) - 1
	return f.userAgents[int(idx)%len(f.userAgents)]
}

func (f *HTTPFetcher) transportFor(proxyURL *url.URL) (*http.Transport, error) {
	key := "direct"
	if proxyURL != nil {
		key = proxyURL.String()
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if tr, ok := f.transports[key]; ok {
		return tr, nil
	}
	tr, err := TransportFor(proxyURL)
	if err != nil {
		return nil, err
	}
	f.transports[key] = tr
	return tr, nil
}
