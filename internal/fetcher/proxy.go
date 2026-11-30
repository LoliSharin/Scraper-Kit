package fetcher

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	xproxy "golang.org/x/net/proxy"
)

type proxyEntry struct {
	raw        string
	parsed     *url.URL
	cooldownTo time.Time
	failCount  int
}

// ProxyPool manages configured HTTP/SOCKS5 proxies with health tracking and failover.
type ProxyPool struct {
	mu       sync.Mutex
	entries  []*proxyEntry
	cursor   int
	cooldown time.Duration
}

// NewProxyPool parses proxy URLs (http://, https://, socks5://) into a pool.
func NewProxyPool(rawURLs []string, cooldown time.Duration) (*ProxyPool, error) {
	if cooldown <= 0 {
		cooldown = 2 * time.Minute
	}
	entries := make([]*proxyEntry, 0, len(rawURLs))
	for _, raw := range rawURLs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL %q: %w", raw, err)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("unsupported proxy scheme %q in %q", u.Scheme, raw)
		}
		entries = append(entries, &proxyEntry{raw: raw, parsed: u})
	}
	return &ProxyPool{entries: entries, cooldown: cooldown}, nil
}

// Next returns the next healthy proxy URL, or nil if the pool is empty.
func (p *ProxyPool) Next() *url.URL {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	n := len(p.entries)
	if n == 0 {
		return nil
	}

	now := time.Now()
	for i := 0; i < n; i++ {
		idx := (p.cursor + i) % n
		e := p.entries[idx]
		if now.After(e.cooldownTo) {
			p.cursor = (idx + 1) % n
			return e.parsed
		}
	}

	// All proxies are in cooldown; pick the one whose cooldown expires earliest.
	bestIdx := 0
	for i := 1; i < n; i++ {
		if p.entries[i].cooldownTo.Before(p.entries[bestIdx].cooldownTo) {
			bestIdx = i
		}
	}
	p.cursor = (bestIdx + 1) % n
	return p.entries[bestIdx].parsed
}

// ReportFailure puts a failing proxy into temporary cooldown.
func (p *ProxyPool) ReportFailure(proxyURL *url.URL) {
	if p == nil || proxyURL == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, e := range p.entries {
		if e.parsed.String() == proxyURL.String() {
			e.failCount++
			e.cooldownTo = time.Now().Add(p.cooldown)
			return
		}
	}
}

// ReportSuccess resets the failure counter for a proxy.
func (p *ProxyPool) ReportSuccess(proxyURL *url.URL) {
	if p == nil || proxyURL == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, e := range p.entries {
		if e.parsed.String() == proxyURL.String() {
			e.failCount = 0
			e.cooldownTo = time.Time{}
			return
		}
	}
}

// TransportFor builds an *http.Transport configured for the given proxy URL (or direct when nil).
func TransportFor(proxyURL *url.URL) (*http.Transport, error) {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if proxyURL == nil {
		return tr, nil
	}

	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		tr.Proxy = http.ProxyURL(proxyURL)
	case "socks5", "socks5h":
		var auth *xproxy.Auth
		if proxyURL.User != nil {
			pwd, _ := proxyURL.User.Password()
			auth = &xproxy.Auth{
				User:     proxyURL.User.Username(),
				Password: pwd,
			}
		}
		socksDialer, err := xproxy.SOCKS5("tcp", proxyURL.Host, auth, dialer)
		if err != nil {
			return nil, fmt.Errorf("build socks5 dialer for %s: %w", proxyURL.Host, err)
		}
		if ctxDialer, ok := socksDialer.(xproxy.ContextDialer); ok {
			tr.DialContext = ctxDialer.DialContext
		} else {
			tr.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
				return socksDialer.Dial(network, addr)
			}
		}
	}

	return tr, nil
}
