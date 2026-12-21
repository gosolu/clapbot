package fxembed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/httpr"
)

const (
	defaultMaxChars  = 20000
	maxResponseBytes = 4 * 1024 * 1024
	userAgent        = "Clapbot/1.0 (+https://github.com/gosolu/clapbot)"
)

// Option configures FxEmbed tools (twitter_* and bluesky_*).
type Option func(*options)

type options struct {
	cfg        config.FxEmbedConfig
	httpClient *http.Client
	maxChars   int
}

// WithConfig sets the FxEmbedConfig (base URLs and enablement).
func WithConfig(cfg config.FxEmbedConfig) Option {
	return func(o *options) {
		o.cfg = cfg
	}
}

// WithTwitterBaseURL overrides the FxTwitter API v2 base URL (e.g. for self-hosting or tests).
func WithTwitterBaseURL(baseURL string) Option {
	return func(o *options) {
		o.cfg.TwitterBaseURL = baseURL
	}
}

// WithBlueskyBaseURL overrides the FxBluesky API v2 base URL (e.g. for self-hosting or tests).
func WithBlueskyBaseURL(baseURL string) Option {
	return func(o *options) {
		o.cfg.BlueskyBaseURL = baseURL
	}
}

// WithHTTPClient sets the underlying *http.Client used by the httpr client.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		o.httpClient = c
	}
}

// WithMaxChars sets the maximum rune length for formatted tool outputs (default 20000).
func WithMaxChars(maxChars int) Option {
	return func(o *options) {
		o.maxChars = maxChars
	}
}

type client struct {
	twitterBaseURL string
	blueskyBaseURL string
	httpClient     *httpr.Client
	maxChars       int
}

func newClient(opts []Option) *client {
	var o options
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	retryPolicy := httpr.CombinePolicies(
		httpr.RetryOnNetworkErrors(),
		// Intentionally exclude 503 and 500: FxEmbed returns 503 for currently
		// unavailable features (e.g. Twitter search) and 500 for upstream-blocked
		// endpoints, which should fail fast rather than wasting retries.
		httpr.RetryOnStatusCodes(
			http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusGatewayTimeout,
		),
	)

	httprOpts := []httpr.Option{
		httpr.WithMaxRetries(2),
		httpr.WithPerAttemptTimeout(15 * time.Second),
		httpr.WithRetryPolicy(retryPolicy),
	}
	if o.httpClient != nil {
		httprOpts = append(httprOpts, httpr.WithHTTPClient(o.httpClient))
	}

	maxChars := o.maxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}

	return &client{
		twitterBaseURL: o.cfg.EffectiveTwitterBaseURL(),
		blueskyBaseURL: o.cfg.EffectiveBlueskyBaseURL(),
		httpClient:     httpr.NewClient(httprOpts...),
		maxChars:       maxChars,
	}
}

type apiEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *client) getTwitter(ctx context.Context, path string, query url.Values, out any) (bool, error) {
	return c.getJSON(ctx, "twitter", c.twitterBaseURL, path, query, out)
}

func (c *client) getBluesky(ctx context.Context, path string, query url.Values, out any) (bool, error) {
	return c.getJSON(ctx, "bluesky", c.blueskyBaseURL, path, query, out)
}

func (c *client) getJSON(ctx context.Context, platform, baseURL, path string, query url.Values, out any) (bool, error) {
	endpoint := strings.TrimRight(baseURL, "/") + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("fxembed %s request %s: %w", platform, path, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(ctx, req)
	if err != nil {
		slog.ErrorContext(ctx, "fxembed request failed", "platform", platform, "path", path, "error", err)
		return false, fmt.Errorf("fxembed %s %s: %w", platform, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNoContent {
		return true, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return false, fmt.Errorf("fxembed %s %s read body: %w", platform, path, err)
	}

	var env apiEnvelope
	_ = json.Unmarshal(body, &env)

	msg := strings.TrimSpace(env.Message)
	if msg == "" && resp.StatusCode >= 400 {
		msg = truncateRunes(strings.TrimSpace(string(body)), 300)
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}

	if resp.StatusCode == http.StatusServiceUnavailable || env.Code == http.StatusServiceUnavailable {
		return false, unavailableError(platform, path, msg)
	}
	if resp.StatusCode >= 400 {
		return false, fmt.Errorf("fxembed %s %s failed (HTTP %d): %s", platform, path, resp.StatusCode, msg)
	}
	if env.Code >= 400 {
		return false, fmt.Errorf("fxembed %s %s failed (code %d): %s", platform, path, env.Code, msg)
	}

	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return false, fmt.Errorf("fxembed %s %s decode response: %w", platform, path, err)
		}
	}
	return false, nil
}

func unavailableError(platform, path, msg string) error {
	msg = strings.TrimRight(strings.TrimSpace(msg), ".")
	if msg == "" {
		msg = "endpoint is currently unavailable"
	}
	return fmt.Errorf(
		"fxembed %s %s unavailable (HTTP 503): %s. Consider falling back to web_search, other %s_* tools, or configuring a self-hosted [fxembed] base URL",
		platform, path, msg, platform,
	)
}
