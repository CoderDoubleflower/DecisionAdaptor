package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
)

const successfulDecision = `{"model":"actual-model-snapshot","answers":[{"name":"violence/graphic","type":"predicate","probability":1},{"name":"illicit","type":"predicate","probability":0}],"usage":{"input_tokens":41,"input_tokens_details":{"cached_tokens":12,"cache_write_tokens":3},"output_tokens":2,"total_tokens":43}}`

func decisionRequest() *bridge.DecisionRequest {
	return &bridge.DecisionRequest{
		Model: "configured-model",
		Input: "完整保留待审文本\nMultilingual audit text.",
		Questions: []bridge.DecisionQuestion{
			{Name: "illicit", Type: "predicate", Instructions: "保留原始审计规则一"},
			{Name: "violence/graphic", Type: "predicate", Instructions: "Preserve the second rule."},
		},
	}
}

func testConfig(baseURL string) config.Config {
	return config.Config{
		OpenAIBaseURL:         baseURL + "/v1",
		OpenAIAPIKey:          "test-upstream-secret",
		AdapterAPIKey:         "test-adapter-secret",
		OpenAIModel:           "configured-model",
		Timeout:               time.Second,
		MaxResponseBytes:      1 << 20,
		MaxConcurrentRequests: 4,
	}
}

func TestDecideHTTPProtocolAndCompleteMapping(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/decisions" {
			t.Errorf("unexpected request target: %s %s", r.Method, r.URL.RequestURI())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-upstream-secret" {
			t.Error("upstream did not receive its independent credential")
		}
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
			t.Error("unexpected content negotiation headers")
		}
		for _, values := range r.Header {
			for _, value := range values {
				if strings.Contains(value, "test-adapter-secret") {
					t.Error("adapter credential leaked upstream")
				}
			}
		}
		var request bridge.DecisionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		want := decisionRequest()
		if request.Model != want.Model || request.Input != want.Input || len(request.Questions) != 2 || request.Questions[0] != want.Questions[0] || request.Questions[1] != want.Questions[1] {
			t.Error("upstream payload was changed")
		}
		w.Header().Set("X-Request-ID", "req-unit-test-123")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, successfulDecision)
	}))
	defer srv.Close()
	client := New(testConfig(srv.URL))
	defer client.CloseIdleConnections()
	result, meta, failure := client.Decide(context.Background(), decisionRequest())
	if failure != nil {
		t.Fatal(failure)
	}
	if result.Model != "actual-model-snapshot" || len(result.Answers) != 2 || result.Answers["illicit"].Noul.String() != "0" || result.Answers["violence/graphic"].Noul.String() != "1" {
		t.Fatal("model, endpoint probabilities, or out-of-order answers were incorrectly mapped")
	}
	if result.Usage.InputTokens != 41 || result.Usage.OutputTokens != 2 || meta.UsageDetails.CachedTokens != 12 || meta.UsageDetails.CacheWriteTokens != 3 {
		t.Fatal("token usage mapping is incorrect")
	}
	if meta.StatusCode != http.StatusOK || meta.RequestID != "req-unit-test-123" || meta.Duration <= 0 || calls.Load() != 1 {
		t.Fatal("unexpected metadata or repeated upstream call")
	}
}

func TestSingleKeyHTTPErrorsAreSanitizedAndNotRetried(t *testing.T) {
	for _, status := range []int{400, 401, 403, 413, 422, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("X-Request-ID", "req-test-adapter-secret")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"private-user-text test-upstream-secret test-adapter-secret"}`)
			}))
			defer srv.Close()
			client := New(testConfig(srv.URL))
			defer client.CloseIdleConnections()
			result, meta, failure := client.Decide(context.Background(), decisionRequest())
			if result != nil || failure == nil {
				t.Fatal("unsuccessful upstream response became a successful audit")
			}
			wantStatus := http.StatusBadGateway
			wantCode := "upstream_http_error"
			if status == 400 || status == 413 || status == 422 {
				wantStatus = http.StatusBadRequest
				wantCode = "upstream_invalid_request"
			} else if status == 429 {
				wantStatus = http.StatusTooManyRequests
				wantCode = "upstream_rate_limited"
			} else if status == 401 || status == 403 {
				wantCode = "upstream_authentication_failed"
			}
			if failure.StatusCode != wantStatus || failure.Code != wantCode || failure.Type != "upstream_error" || meta.StatusCode != status {
				t.Fatalf("unexpected error mapping: %+v, HTTP %d", failure, meta.StatusCode)
			}
			for _, private := range []string{"private-user-text", "test-upstream-secret", "test-adapter-secret", srv.URL} {
				if strings.Contains(failure.Error(), private) || strings.Contains(failure.Message, private) || strings.Contains(meta.RequestID, private) {
					t.Error("upstream body, URL, or credentials escaped through a public error")
				}
			}
			if meta.RequestID != "" || calls.Load() != 1 {
				t.Fatal("unsafe metadata was retained or the failed request was retried")
			}
		})
	}
}

func TestRetryAfterValidationThroughHTTP(t *testing.T) {
	date := "Tue, 09 Dec 2025 12:00:00 GMT"
	for _, tt := range []struct{ raw, want string }{
		{"0", "0"}, {"12", "12"}, {" 123 ", "123"},
		{"4294967295", "4294967295"}, {date, date},
		{"", ""}, {"-1", ""}, {"1.5", ""}, {"4294967296", ""},
		{"upstream-secret", ""}, {strings.Repeat("9", 129), ""},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", tt.raw)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer srv.Close()
			client := New(testConfig(srv.URL))
			defer client.CloseIdleConnections()
			_, _, failure := client.Decide(context.Background(), decisionRequest())
			if failure == nil || failure.StatusCode != 429 || failure.RetryAfter != tt.want {
				t.Fatalf("invalid Retry-After handling: %+v", failure)
			}
		})
	}
}

func TestEveryRedirectIsRejectedWithoutFollowing(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, sameHost := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/same-host-%t", status, sameHost), func(t *testing.T) {
				var targetCalls atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					targetCalls.Add(1)
					_, _ = io.WriteString(w, successfulDecision)
				}))
				defer target.Close()
				var upstreamCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamCalls.Add(1)
					if r.URL.Path != "/v1/decisions" {
						targetCalls.Add(1)
						_, _ = io.WriteString(w, successfulDecision)
						return
					}
					location := target.URL + "/redirect-target"
					if sameHost {
						location = "/redirect-target"
					}
					w.Header().Set("Location", location)
					w.WriteHeader(status)
				}))
				defer srv.Close()
				client := New(testConfig(srv.URL))
				defer client.CloseIdleConnections()
				result, meta, failure := client.Decide(context.Background(), decisionRequest())
				if result != nil || failure == nil || failure.StatusCode != 502 || failure.Code != "upstream_redirect_rejected" || meta.StatusCode != status {
					t.Fatalf("redirect was not rejected: %+v", failure)
				}
				if targetCalls.Load() != 0 || upstreamCalls.Load() != 1 {
					t.Fatal("redirect target was contacted")
				}
			})
		}
	}
}

func TestTimeoutCoversHeadersBodyAndCallerDeadline(t *testing.T) {
	for _, mode := range []string{"headers", "body", "caller-deadline"} {
		t.Run(mode, func(t *testing.T) {
			canceled := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if mode == "body" {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-release:
				}
			}))
			defer srv.Close()
			defer close(release)
			cfg := testConfig(srv.URL)
			cfg.Timeout = 100 * time.Millisecond
			ctx := context.Background()
			if mode == "caller-deadline" {
				cfg.Timeout = time.Second
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			client := New(cfg)
			defer client.CloseIdleConnections()
			result, _, failure := client.Decide(ctx, decisionRequest())
			if result != nil || failure == nil || failure.StatusCode != 504 || failure.Code != "upstream_timeout" {
				t.Fatalf("timeout not mapped to 504: %+v", failure)
			}
			select {
			case <-canceled:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream did not observe request cancellation after timeout")
			}
		})
	}
}

func TestCallerCancellationReachesUpstream(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(entered)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	client := New(testConfig(srv.URL))
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan *Error, 1)
	go func() {
		_, _, failure := client.Decide(ctx, decisionRequest())
		finished <- failure
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request did not start")
	}
	cancel()
	select {
	case failure := <-finished:
		if failure == nil || failure.Code != "request_canceled" || failure.StatusCode != 502 {
			t.Fatalf("unexpected cancellation mapping: %+v", failure)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not stop after cancellation")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not observe cancellation")
	}
}

func TestResponseSizeLimitsForKnownAndStreamingBodies(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		for _, fits := range []bool{false, true} {
			t.Run(fmt.Sprintf("chunked-%t/fits-%t", chunked, fits), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if chunked {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					} else {
						w.Header().Set("Content-Length", fmt.Sprint(len(successfulDecision)))
					}
					_, _ = io.WriteString(w, successfulDecision)
				}))
				defer srv.Close()
				cfg := testConfig(srv.URL)
				cfg.MaxResponseBytes = int64(len(successfulDecision))
				if !fits {
					cfg.MaxResponseBytes--
				}
				client := New(cfg)
				defer client.CloseIdleConnections()
				result, _, failure := client.Decide(context.Background(), decisionRequest())
				if fits {
					if result == nil || failure != nil {
						t.Fatalf("response at exact byte limit was rejected: %+v", failure)
					}
				} else if result != nil || failure == nil || failure.StatusCode != 502 || failure.Code != "upstream_response_too_large" {
					t.Fatalf("oversized response was not rejected: %+v", failure)
				}
			})
		}
	}
}

func TestInvalidSuccessfulHTTPResponseFailsAudit(t *testing.T) {
	for _, tt := range []struct {
		body, code string
		status     int
	}{
		{"private-user-text is not JSON", "upstream_invalid_json", 502},
		{`{"model":"model","answers":[]}`, "upstream_invalid_answers", 502},
		{`{"model":"model","answers":[{"name":"illicit","type":"refusal"},{"name":"violence/graphic","type":"predicate","probability":0}]}`, "upstream_refusal", 400},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, tt.body)
		}))
		client := New(testConfig(srv.URL))
		result, meta, failure := client.Decide(context.Background(), decisionRequest())
		client.CloseIdleConnections()
		srv.Close()
		if result != nil || failure == nil || failure.StatusCode != tt.status || failure.Code != tt.code || meta.StatusCode != 200 {
			t.Fatalf("invalid successful response became a successful audit: %+v", failure)
		}
		if strings.Contains(failure.Error(), "private-user-text") {
			t.Fatal("invalid response text was disclosed")
		}
	}
}

func TestTLSRequiresTrustedCertificateByDefault(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("untrusted TLS endpoint should not receive an HTTP request")
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()
	client := New(testConfig(srv.URL))
	defer client.CloseIdleConnections()
	result, _, failure := client.Decide(context.Background(), decisionRequest())
	if result != nil || failure == nil || failure.StatusCode != 502 || failure.Code != "upstream_connection_failed" {
		t.Fatalf("untrusted certificate did not fail securely: %+v", failure)
	}
}

func TestHTTP2WithExplicitTestCertificateTrust(t *testing.T) {
	var protocol atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol.Store(int32(r.ProtoMajor))
		_, _ = io.WriteString(w, successfulDecision)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := New(testConfig(srv.URL))
	defer client.CloseIdleConnections()
	// Trust only this test certificate; production still uses normal system CAs.
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	transport := client.httpClient.Transport.(*http.Transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	result, _, failure := client.Decide(context.Background(), decisionRequest())
	if failure != nil || result == nil {
		t.Fatalf("HTTP/2 request failed: %+v", failure)
	}
	if protocol.Load() != 2 {
		t.Fatal("upstream transport did not negotiate HTTP/2")
	}
}

func TestRequestIDSanitization(t *testing.T) {
	cfg := testConfig("https://unused.example")
	client := New(cfg)
	defer client.CloseIdleConnections()
	for _, tt := range []struct{ input, want string }{
		{"req-abc_123.4", "req-abc_123.4"},
		{"", ""}, {"private text", ""}, {"req\nforged", ""},
		{strings.Repeat("a", 129), ""},
		{"req-test-upstream-secret", ""}, {"req-test-adapter-secret", ""},
	} {
		if got := client.KeyManager().SanitizeRequestID(tt.input, cfg.AdapterAPIKey); got != tt.want {
			t.Error("unsafe request ID handling")
		}
	}
}
