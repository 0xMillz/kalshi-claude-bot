// Package kalshi is a client for the subset of the Kalshi Trade API v2 the
// bot needs: market data, portfolio reads, and V2 order placement.
package kalshi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DemoBaseURL = "https://external-api.demo.kalshi.co/trade-api/v2"
	ProdBaseURL = "https://external-api.kalshi.com/trade-api/v2"

	maxResponseBytes = 64 << 20
)

// RetryPolicy controls exponential backoff with full jitter.
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

var DefaultRetryPolicy = RetryPolicy{MaxAttempts: 5, BaseDelay: 250 * time.Millisecond, MaxDelay: 8 * time.Second}

func (p RetryPolicy) delay(attempt int) time.Duration {
	d := p.BaseDelay << attempt
	if d <= 0 || d > p.MaxDelay {
		d = p.MaxDelay
	}
	return time.Duration(rand.Int64N(int64(d) + 1))
}

// APIError is a non-2xx response from Kalshi.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Details    string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("kalshi: HTTP %d", e.StatusCode)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Message != "" && e.Message != e.Code {
		msg += ": " + e.Message
	}
	if e.Details != "" {
		msg += " (" + e.Details + ")"
	}
	return msg
}

// ErrOutcomeUnknown marks a write whose result could not be determined: a
// 408, a 5xx, or a transport failure. The exchange may have processed it, so
// the caller must read the order back instead of resubmitting.
var ErrOutcomeUnknown = errors.New("kalshi: request outcome unknown")

// ErrNoCredentials is returned by endpoints that need a signed request when
// the client was built without a signer.
var ErrNoCredentials = errors.New("kalshi: endpoint requires API credentials")

type Client struct {
	baseURL *url.URL
	http    *http.Client
	signer  *Signer
	retry   RetryPolicy
	pacers  *pacers
	logger  *slog.Logger
	now     func() time.Time
}

type Option func(*Client)

func WithHTTPClient(h *http.Client) Option  { return func(c *Client) { c.http = h } }
func WithRetryPolicy(p RetryPolicy) Option  { return func(c *Client) { c.retry = p } }
func WithRateLimits(l RateLimits) Option    { return func(c *Client) { c.pacers = newPacers(l) } }
func WithLogger(l *slog.Logger) Option      { return func(c *Client) { c.logger = l } }
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// NewClient builds a client for baseURL, which must include the API root
// (for example https://external-api.demo.kalshi.co/trade-api/v2). A nil
// signer yields a client limited to public market-data endpoints.
func NewClient(baseURL string, signer *Signer, opts ...Option) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("kalshi: parse base URL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("kalshi: base URL %q must be absolute", baseURL)
	}
	c := &Client{
		baseURL: u,
		http:    &http.Client{Timeout: 30 * time.Second},
		signer:  signer,
		retry:   DefaultRetryPolicy,
		pacers:  newPacers(DefaultRateLimits),
		logger:  slog.New(slog.DiscardHandler),
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

func (c *Client) Authenticated() bool { return c.signer != nil }

// IsDemo reports whether the client targets Kalshi's demo environment.
func (c *Client) IsDemo() bool { return strings.Contains(c.baseURL.Host, "demo") }

type request struct {
	method string
	path   string
	query  url.Values
	body   any
	// idempotent requests are retried on 5xx and transport errors. Writes are
	// only retried on 429, which guarantees the exchange did not process them.
	idempotent bool
	needsAuth  bool
}

func (c *Client) do(ctx context.Context, r request, out any) error {
	if r.needsAuth && c.signer == nil {
		return ErrNoCredentials
	}
	var payload []byte
	if r.body != nil {
		var err error
		if payload, err = json.Marshal(r.body); err != nil {
			return fmt.Errorf("kalshi: encode request: %w", err)
		}
	}
	u := *c.baseURL
	u.Path += r.path
	u.RawQuery = r.query.Encode()

	var lastErr error
	for attempt := 0; attempt < c.retry.MaxAttempts; attempt++ {
		if attempt > 0 {
			delay := c.retry.delay(attempt - 1)
			c.logger.Debug("retrying kalshi request", "method", r.method, "path", r.path, "attempt", attempt+1, "delay", delay, "error", lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := c.pacers.bucket(r).wait(ctx); err != nil {
			return err
		}
		retryable, err := c.attempt(ctx, r, u.String(), payload, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable {
			return err
		}
	}
	return fmt.Errorf("kalshi: %s %s failed after %d attempts: %w", r.method, r.path, c.retry.MaxAttempts, lastErr)
}

func (c *Client) attempt(ctx context.Context, r request, fullURL string, payload []byte, out any) (retryable bool, err error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, fullURL, body)
	if err != nil {
		return false, fmt.Errorf("kalshi: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.signer != nil {
		if err := c.signer.Apply(req, c.now()); err != nil {
			return false, err
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil && r.idempotent {
			return false, ctx.Err()
		}
		if r.idempotent {
			return true, fmt.Errorf("kalshi: %s %s: %w", r.method, r.path, err)
		}
		return false, fmt.Errorf("%w: %s %s: %w", ErrOutcomeUnknown, r.method, r.path, err)
	}
	defer resp.Body.Close()
	c.pacers.bucket(r).observe(resp.Header)

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if readErr != nil {
			if r.idempotent {
				return true, fmt.Errorf("kalshi: read response: %w", readErr)
			}
			return false, fmt.Errorf("%w: read response: %w", ErrOutcomeUnknown, readErr)
		}
		if out == nil || len(data) == 0 {
			return false, nil
		}
		if err := json.Unmarshal(data, out); err != nil {
			return false, fmt.Errorf("kalshi: decode %s %s response: %w", r.method, r.path, err)
		}
		return false, nil
	}

	apiErr := parseAPIError(resp.StatusCode, data)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		c.logger.Debug("kalshi rate limit hit", "path", r.path,
			"bucket_capacity", resp.Header.Get(headerRateLimit), "tokens_left", resp.Header.Get(headerRateRemaining),
			"request_cost", resp.Header.Get(headerRateCost), "seconds_to_full", resp.Header.Get(headerRateReset))
		return true, apiErr
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
		if r.idempotent {
			return true, apiErr
		}
		return false, fmt.Errorf("%w: %w", ErrOutcomeUnknown, apiErr)
	default:
		return false, apiErr
	}
}

// parseAPIError reads error.code first and falls back to a top-level code,
// the shape Kalshi uses for bodies it could not parse.
func parseAPIError(status int, data []byte) *APIError {
	type fields struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details string `json:"details"`
	}
	var body struct {
		Error *fields `json:"error"`
		fields
	}
	apiErr := &APIError{StatusCode: status}
	if json.Unmarshal(data, &body) == nil {
		f := body.fields
		if body.Error != nil {
			f = *body.Error
		}
		apiErr.Code, apiErr.Message, apiErr.Details = f.Code, f.Message, f.Details
	}
	if apiErr.Code == "" && apiErr.Message == "" {
		apiErr.Message = strings.TrimSpace(string(data[:min(len(data), 200)]))
	}
	return apiErr
}
