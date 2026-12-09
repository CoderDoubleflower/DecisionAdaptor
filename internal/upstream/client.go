// Package upstream performs one bounded Decisions request per audit.
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
)

// Error contains only fixed, public-safe messages. Never include the upstream
// body, a transport error (which may contain a proxy password), or a URL in it.
type Error struct {
	StatusCode int
	Type       string
	Code       string
	Message    string
	RetryAfter string
}

func (e *Error) Error() string { return e.Message }

type Metadata struct {
	StatusCode   int
	RequestID    string
	Duration     time.Duration
	UsageDetails bridge.UsageDetails
	KeyID        string
	KeyState     string
}

type Client struct {
	httpClient       *http.Client
	endpoint         string
	keys             *keyPool
	secrets          []string
	maxResponseBytes int64
}

func New(cfg config.Config) *Client {
	keys := append([]string(nil), cfg.OpenAIAPIKeys...)
	if len(keys) == 0 && cfg.OpenAIAPIKey != "" {
		// Preserve callers that construct the original single-key Config.
		keys = []string{cfg.OpenAIAPIKey}
	}
	secrets := append([]string(nil), keys...)
	secrets = append(secrets, cfg.AdapterAPIKey, cfg.OpenAIAPIKey)
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   min(cfg.Timeout, 5*time.Second),
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           2 * cfg.MaxConcurrentRequests,
		MaxIdleConnsPerHost:    cfg.MaxConcurrentRequests,
		MaxConnsPerHost:        cfg.MaxConcurrentRequests,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    min(cfg.Timeout, 5*time.Second),
		ResponseHeaderTimeout:  cfg.Timeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 32 << 10,
	}
	return &Client{
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   cfg.Timeout,
			// Return the original 3xx response without contacting Location.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint:         cfg.OpenAIBaseURL + "/decisions",
		keys:             newKeyPool(keys, cfg.OpenAIKeyCooldown, time.Now),
		secrets:          secrets,
		maxResponseBytes: cfg.MaxResponseBytes,
	}
}

func (c *Client) CloseIdleConnections() { c.httpClient.CloseIdleConnections() }

// Decide returns success only after the entire response has passed bridge
// validation. It deliberately has no retry, cache, or partial-result path.
func (c *Client) Decide(ctx context.Context, decision *bridge.DecisionRequest) (result *bridge.SystemOneResponse, meta Metadata, failure *Error) {
	start := time.Now()
	defer func() { meta.Duration = time.Since(start) }()
	body, err := json.Marshal(decision)
	if err != nil {
		return nil, meta, newError(http.StatusInternalServerError, "request_encoding_failed", "Could not encode the upstream request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, meta, newError(http.StatusInternalServerError, "upstream_configuration_error", "Could not create the upstream request")
	}
	key, retryAfter, available := c.keys.selectKey()
	if !available {
		failure := newError(http.StatusServiceUnavailable, "upstream_keys_unavailable", "No upstream API key is currently available")
		failure.RetryAfter = retryAfter
		return nil, meta, failure
	}
	meta.KeyID = key.id
	// A concurrent failure can make this key unavailable while this request
	// succeeds. Observe its latest state; success never clears that failure.
	defer func() { meta.KeyState = c.keys.state(key.index) }()
	req.Header.Set("Authorization", "Bearer "+key.secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, meta, transportError(ctx, err)
	}
	defer resp.Body.Close()
	meta.StatusCode = resp.StatusCode
	meta.RequestID = safeRequestID(resp.Header.Get("X-Request-ID"), c.secrets...)
	c.keys.observeStatus(key.index, resp.StatusCode, resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusOK {
		// Do not read, return, or log an upstream error body. It can echo input.
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			failure = newError(http.StatusTooManyRequests, "upstream_rate_limited", "Upstream rate limit exceeded")
			failure.RetryAfter = safeRetryAfter(resp.Header.Get("Retry-After"))
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			failure = newError(http.StatusBadGateway, "upstream_authentication_failed", "Upstream authentication or permission failed")
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			failure = newError(http.StatusBadGateway, "upstream_redirect_rejected", "Upstream redirects are not allowed")
		default:
			failure = newError(http.StatusBadGateway, "upstream_http_error", "Upstream returned an unsuccessful response")
		}
		return nil, meta, failure
	}
	if resp.ContentLength > c.maxResponseBytes {
		return nil, meta, responseTooLarge()
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		return nil, meta, transportError(ctx, err)
	}
	if int64(len(responseBody)) > c.maxResponseBytes {
		return nil, meta, responseTooLarge()
	}
	result, details, err := bridge.DecodeResponse(responseBody, decision.Questions)
	if err != nil {
		var invalid *bridge.ValidationError
		if errors.As(err, &invalid) {
			return nil, meta, newError(http.StatusBadGateway, invalid.Code, invalid.Message)
		}
		return nil, meta, newError(http.StatusBadGateway, "invalid_upstream_response", "Upstream returned an incomplete or invalid decision response")
	}
	meta.UsageDetails = details
	return result, meta, nil
}

func newError(status int, code, message string) *Error {
	return &Error{StatusCode: status, Type: "upstream_error", Code: code, Message: message}
}

func responseTooLarge() *Error {
	return newError(http.StatusBadGateway, "upstream_response_too_large", "Upstream response exceeded the size limit")
}

func transportError(ctx context.Context, err error) *Error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return newError(http.StatusBadGateway, "request_canceled", "The calling request was canceled")
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return newError(http.StatusGatewayTimeout, "upstream_timeout", "Upstream request timed out")
	}
	return newError(http.StatusBadGateway, "upstream_connection_failed", "Could not complete the upstream request")
}

func safeRetryAfter(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 128 {
		return ""
	}
	digits := true
	for _, c := range value {
		if c < '0' || c > '9' {
			digits = false
			break
		}
	}
	if digits {
		if _, err := strconv.ParseUint(value, 10, 32); err == nil {
			return value
		}
		return ""
	}
	if t, err := http.ParseTime(value); err == nil {
		return t.UTC().Format(http.TimeFormat)
	}
	return ""
}

func safeRequestID(value string, secrets ...string) string {
	if len(value) == 0 || len(value) > 128 {
		return ""
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			return ""
		}
	}
	for _, c := range value {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return ""
		}
	}
	return value
}
