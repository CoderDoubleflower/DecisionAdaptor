// Package server exposes the authenticated System One adapter and local health.
package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/upstream"
)

type BuildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
}

type Server struct {
	cfg       config.Config
	upstream  *upstream.Client
	logger    *slog.Logger
	build     BuildInfo
	keyHash   [sha256.Size]byte
	adminAuth *sub2Authenticator
	manager   *keyring.Manager
	slots     chan struct{}
}

func New(cfg config.Config, client *upstream.Client, logger *slog.Logger, build BuildInfo) *Server {
	return &Server{cfg: cfg, upstream: client, logger: logger, build: build,
		keyHash: sha256.Sum256([]byte(cfg.AdapterAPIKey)), adminAuth: newSub2Authenticator(cfg),
		manager: client.KeyManager(), slots: make(chan struct{}, cfg.MaxConcurrentRequests)}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
		s.admin(w, r)
		return
	}
	switch r.URL.Path {
	case "/healthz":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.build.Version})
	case "/version":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, s.build)
	case "/v1/systemone":
		s.audit(w, r)
	default:
		writeError(w, http.StatusNotFound, "request_error", "not_found", "Endpoint not found")
	}
}

func allowMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "request_error", "method_not_allowed", "HTTP method not allowed")
	return false
}

type auditEvent struct {
	authenticated bool
	requestID     string
	status        int
	errorCode     string
	questionCount int
	requestBytes  int
	upstream      upstream.Metadata
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	event := auditEvent{status: http.StatusInternalServerError, errorCode: "internal_error"}
	defer func() {
		duration := time.Since(start)
		if event.authenticated {
			meta := event.upstream
			s.manager.Record(keyring.Call{RequestID: event.requestID, At: start.UTC(), KeyID: meta.KeyID,
				FailoverFrom: meta.FailoverFrom,
				Model:        s.cfg.OpenAIModel, StatusCode: event.status, UpstreamStatusCode: meta.StatusCode,
				UpstreamRequestID: meta.RequestID, DurationMS: duration.Milliseconds(), UpstreamDurationMS: meta.Duration.Milliseconds(),
				InputTokens: meta.InputTokens, OutputTokens: meta.OutputTokens, UsageStatus: meta.UsageStatus,
				CachedTokens: meta.CachedTokens, CacheWriteTokens: meta.CacheWriteTokens,
				AnsweredCount: meta.AnsweredCount, RefusalCount: meta.RefusalCount, Diagnostics: meta.Diagnostics,
				QuestionCount: event.questionCount, RequestBytes: event.requestBytes, ErrorCode: event.errorCode})
		}
		s.logAudit(r, event, duration)
	}()
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		writeError(w, event.status, "server_error", event.errorCode, "Could not create a request identifier")
		return
	}
	event.requestID = hex.EncodeToString(id[:])
	w.Header().Set("X-Request-ID", event.requestID)
	fail := func(status int, kind, code, message string) {
		event.status, event.errorCode = status, code
		writeError(w, status, kind, code, message)
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(http.StatusMethodNotAllowed, "request_error", "method_not_allowed", "HTTP method not allowed")
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="decisions-adapter"`)
		fail(http.StatusUnauthorized, "authentication_error", "invalid_api_key", "A valid adapter API key is required")
		return
	}
	event.authenticated = true
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		fail(http.StatusServiceUnavailable, "server_error", "concurrency_limit", "The adapter is at its concurrent request limit")
		return
	}
	// Sub2API freezes the shared audit credential on HTTP 413.
	tooLarge := func() {
		fail(http.StatusBadRequest, "request_error", "request_too_large", "Request body exceeded the size limit")
	}
	if r.ContentLength > s.cfg.MaxRequestBytes {
		tooLarge()
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestBytes)
	body, err := io.ReadAll(r.Body)
	event.requestBytes = len(body)
	if err != nil {
		var sizeError *http.MaxBytesError
		if errors.As(err, &sizeError) {
			tooLarge()
		} else {
			fail(http.StatusBadRequest, "request_error", "request_read_failed", "Could not read the request body")
		}
		return
	}
	decision, err := bridge.DecodeRequest(body, s.cfg.OpenAIModel)
	if err != nil {
		var invalid *bridge.ValidationError
		if errors.As(err, &invalid) {
			fail(http.StatusBadRequest, "invalid_request_error", invalid.Code, invalid.Message)
		} else {
			fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid System One request")
		}
		return
	}
	event.questionCount = len(decision.Questions)
	response, meta, failure := s.upstream.Decide(r.Context(), decision)
	event.upstream = meta
	if failure != nil {
		if failure.RetryAfter != "" {
			w.Header().Set("Retry-After", failure.RetryAfter)
		}
		fail(failure.StatusCode, failure.Type, failure.Code, failure.Message)
		return
	}
	event.status, event.errorCode = http.StatusOK, ""
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) authorized(r *http.Request) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	scheme, key, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || key == "" {
		return false
	}
	got := sha256.Sum256([]byte(key))
	return subtle.ConstantTimeCompare(got[:], s.keyHash[:]) == 1
}

func (s *Server) logAudit(r *http.Request, e auditEvent, duration time.Duration) {
	level := slog.LevelInfo
	if e.status >= 500 {
		level = slog.LevelError
	} else if e.status >= 400 {
		level = slog.LevelWarn
	}
	// Log the configured model, never text supplied in an upstream model field.
	s.logger.LogAttrs(r.Context(), level, "audit_request",
		slog.String("request_id", e.requestID), slog.String("upstream_request_id", e.upstream.RequestID),
		slog.String("upstream_key_id", e.upstream.KeyID), slog.String("upstream_key_state", e.upstream.KeyState),
		slog.Any("failover_from", e.upstream.FailoverFrom),
		slog.Int("status_code", e.status), slog.Int("upstream_status_code", e.upstream.StatusCode),
		slog.String("model", s.cfg.OpenAIModel), slog.Int64("duration_ms", duration.Milliseconds()),
		slog.Int64("upstream_duration_ms", e.upstream.Duration.Milliseconds()),
		slog.Int("question_count", e.questionCount), slog.Int("request_bytes", e.requestBytes),
		slog.Int("answered_count", e.upstream.AnsweredCount), slog.Int("refusal_count", e.upstream.RefusalCount),
		slog.Any("diagnostics", e.upstream.Diagnostics), slog.String("usage_status", e.upstream.UsageStatus),
		slog.Int64("input_tokens", e.upstream.InputTokens), slog.Int64("output_tokens", e.upstream.OutputTokens),
		slog.Int64("cached_tokens", e.upstream.CachedTokens),
		slog.Int64("cache_write_tokens", e.upstream.CacheWriteTokens),
		slog.String("error_code", e.errorCode))
}

func writeError(w http.ResponseWriter, status int, kind, code, message string) {
	writeJSON(w, status, struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}{Error: struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}{Message: message, Type: kind, Code: code}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		data = []byte(`{"error":{"message":"Could not encode response","type":"server_error","code":"response_encoding_failed"}}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}
