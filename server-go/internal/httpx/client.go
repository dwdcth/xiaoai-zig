package httpx

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ClientOptions configures a shared HTTP client builder for streaming and standard API calls.
type ClientOptions struct {
	Proxy                 string
	Timeout               time.Duration // Total request timeout (0 disables; avoid for long SSE streams).
	ResponseHeaderTimeout time.Duration // Max time to wait for response headers (safe for SSE streams).
}

// NewClient builds an *http.Client with an isolated cloned Transport, optional proxy URL,
// and either ResponseHeaderTimeout (preferred for streaming) or total Timeout.
func NewClient(opts ClientOptions) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 16
	transport.IdleConnTimeout = 120 * time.Second
	transport.DisableCompression = true
	if p := strings.TrimSpace(opts.Proxy); p != "" {
		proxyURL, err := url.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy url %q: %w", opts.Proxy, err)
		}
		if proxyURL.Scheme == "" || proxyURL.Host == "" {
			return nil, fmt.Errorf("invalid proxy url %q: missing scheme or host", opts.Proxy)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	if opts.ResponseHeaderTimeout > 0 {
		transport.ResponseHeaderTimeout = opts.ResponseHeaderTimeout
	}
	return &http.Client{
		Transport: transport,
		Timeout:   opts.Timeout,
	}, nil
}
