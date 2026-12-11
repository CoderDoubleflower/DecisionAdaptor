// Package upstream performs time-bounded Decisions audits with key failover.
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
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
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
	bridge.ResponseMetadata
	StatusCode   int
	RequestID    string
	Duration     time.Duration
	KeyID        string
	KeyState     string
	FailoverFrom *keyring.FailedAttempt
}

type Client struct {
	httpClient       *http.Client
	endpoint         string
	keys             *keyring.Manager
	secrets          []string
	maxResponseBytes int64
}

func New(cfg config.Config) *Client {
	keys := append([]string(nil), cfg.OpenAIAPIKeys...)
	if len(keys) == 0 && cfg.OpenAIAPIKey != "" {
		// Preserve callers that construct the original single-key Config.
		keys = []string{cfg.OpenAIAPIKey}
	}
	forbidden := []string{cfg.AdapterAPIKey}
	manager, err := keyring.Open(keyring.Options{
		InitialKeys: keys, ForbiddenKeys: forbidden, Cooldown: cfg.OpenAIKeyCooldown,
	})
	if err != nil {
		// Config.Load validates production configurations. Keep this legacy
		// constructor safe for a direct caller with invalid or empty settings:
		// an empty in-memory pool returns 503 without sending credentials.
		manager, _ = keyring.Open(keyring.Options{ForbiddenKeys: forbidden, Cooldown: cfg.OpenAIKeyCooldown})
	}
	return NewWithManager(cfg, manager)
}

// NewWithManager shares the exact key manager used by the administration API.
// The caller opens and validates the persistent manager before serving HTTP.
func NewWithManager(cfg config.Config, manager *keyring.Manager) *Client {
	secrets := append([]string(nil), cfg.OpenAIAPIKeys...)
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
		keys:             manager,
		secrets:          secrets,
		maxResponseBytes: cfg.MaxResponseBytes,
	}
}

func (c *Client) CloseIdleConnections() { c.httpClient.CloseIdleConnections() }

// KeyManager returns the shared manager; no second scheduling state is kept in
// the HTTP client. Administrative changes apply to subsequent selections.
func (c *Client) KeyManager() *keyring.Manager { return c.keys }

// Decide allows one different key only after an explicit key failure. Both
// attempts share the caller's deadline and the configured audit timeout.
func (c *Client) Decide(ctx context.Context, decision *bridge.DecisionRequest) (result *bridge.SystemOneResponse, meta Metadata, failure *Error) {
	start := time.Now()
	defer func() { meta.Duration = time.Since(start) }()
	if timeout := c.httpClient.Timeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	body, err := json.Marshal(decision)
	if err != nil {
		return nil, meta, newError(http.StatusInternalServerError, "request_encoding_failed", "Could not encode the upstream request")
	}
	key, retryAfter, available := c.keys.Select()
	if !available {
		failure := newError(http.StatusServiceUnavailable, "upstream_keys_unavailable", "No upstream API key is currently available")
		failure.RetryAfter = retryAfter
		return nil, meta, failure
	}
	result, meta, failure = c.attempt(ctx, key, body, decision.Questions)
	if !keyring.IsKeyFailure(meta.StatusCode) {
		return result, meta, failure
	}
	if err := ctx.Err(); err != nil {
		return nil, meta, transportError(ctx, err)
	}
	if next, ok := c.keys.SelectAlternative(key); ok {
		first := &keyring.FailedAttempt{KeyID: key.ID, StatusCode: meta.StatusCode, DurationMS: time.Since(start).Milliseconds()}
		result, meta, failure = c.attempt(ctx, next, body, decision.Questions)
		meta.FailoverFrom = first
		if !keyring.IsKeyFailure(meta.StatusCode) {
			return result, meta, failure
		}
	}
	// Sub2API freezes its only adapter credential for every HTTP error
	// except 400. Do not signal a pool outage while another audit can run.
	if recovery, ready, count := c.keys.Availability(); ready {
		failure = newError(http.StatusBadRequest, "upstream_failover_exhausted", "No further upstream key attempts allowed for this audit")
	} else if count > 1 && meta.StatusCode == http.StatusTooManyRequests {
		// Another key may recover before this one's Retry-After. Preserve
		// the sanitized upstream header for legacy single-key deployments.
		failure.RetryAfter = recovery
	}
	return nil, meta, failure
}

// Each attempt owns its request body reader, response lifetime and metadata.
func (c *Client) attempt(ctx context.Context, key keyring.Lease, body []byte, questions []bridge.DecisionQuestion) (result *bridge.SystemOneResponse, meta Metadata, failure *Error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, meta, newError(http.StatusInternalServerError, "upstream_configuration_error", "Could not create the upstream request")
	}
	meta.KeyID = key.ID
	// A concurrent failure can make this key unavailable while this request
	// succeeds. Observe its latest state; success never clears that failure.
	defer func() {
		meta.KeyState = c.keys.State(key.ID)
		if meta.KeyState == "auth_failed" {
			meta.KeyState = "disabled" // Preserve the existing audit-log vocabulary.
		}
	}()
	req.Header.Set("Authorization", "Bearer "+key.Secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, meta, transportError(ctx, err)
	}
	defer resp.Body.Close()
	meta.StatusCode = resp.StatusCode
	extraSecrets := make([]string, 0, len(c.secrets)+1)
	extraSecrets = append(extraSecrets, c.secrets...)
	// A key may have been removed while this HTTP request was in flight.
	extraSecrets = append(extraSecrets, key.Secret)
	meta.RequestID = c.keys.SanitizeRequestID(resp.Header.Get("X-Request-ID"), extraSecrets...)
	c.keys.Observe(key, resp.StatusCode, resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusOK {
		// Do not read, return, or log an upstream error body. It can echo input.
		switch {
		case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge || resp.StatusCode == http.StatusUnprocessableEntity:
			// Only 400 terminates Sub2API retries without freezing its key.
			failure = newError(http.StatusBadRequest, "upstream_invalid_request", "Upstream rejected the decision request")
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
	result, meta.ResponseMetadata, err = bridge.DecodeResponse(responseBody, questions)
	if err != nil {
		var invalid *bridge.ValidationError
		if errors.As(err, &invalid) {
			// Sub2API stops retries on 400 without freezing the shared adapter
			// credential. A refusal is specific to the input, not a gateway
			// outage. Never turn it into a successful or partial score.
			if invalid.Code == "upstream_refusal" {
				return nil, meta, newError(http.StatusBadRequest, invalid.Code, invalid.Message)
			}
			return nil, meta, newError(http.StatusBadGateway, invalid.Code, invalid.Message)
		}
		return nil, meta, newError(http.StatusBadGateway, "invalid_upstream_response", "Upstream returned an incomplete or invalid decision response")
	}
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
