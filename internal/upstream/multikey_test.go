package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
)

func TestAvailabilityFailoverWithinSameAudit(t *testing.T) {
	keys := []string{"first-private-upstream-key", "second-private-upstream-key"}
	statuses := []int{200, 200, 429, 200, 200, 403, 200, 401, 200}
	wantKeys := []int{0, 0, 0, 1, 1, 1, 0, 0, 1}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(calls.Add(1)) - 1
		if index >= len(statuses) {
			t.Error("unexpected extra upstream request")
			w.WriteHeader(500)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+keys[wantKeys[index]] {
			t.Errorf("request %d selected the wrong key", index+1)
		}
		if statuses[index] == 429 {
			w.Header().Set("Retry-After", "5")
		}
		w.WriteHeader(statuses[index])
		if statuses[index] == 200 {
			_, _ = io.WriteString(w, successfulDecision)
		} else {
			_, _ = io.WriteString(w, "private upstream body must not be disclosed")
		}
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.OpenAIAPIKeys = keys
	cfg.OpenAIKeyCooldown = 3 * time.Second
	clock := newFakeClock()
	client := newClientWithClock(t, cfg, clock.Now)
	call := func(wantHTTP int, keyID, keyState string, firstStatus int) {
		t.Helper()
		before := calls.Load()
		result, meta, failure := client.Decide(context.Background(), decisionRequest())
		if firstStatus != 0 {
			first := meta.FailoverFrom
			if first == nil || first.KeyID == keyID || first.StatusCode != firstStatus || calls.Load() != before+2 {
				t.Fatalf("wrong failover metadata or call count: %+v calls=%d", first, calls.Load()-before)
			}
		} else if meta.FailoverFrom != nil || calls.Load() != before+1 {
			t.Fatal("unexpected second attempt")
		}
		if meta.KeyID != keyID || meta.KeyState != keyState {
			t.Fatalf("wrong key metadata: id=%q state=%q", meta.KeyID, meta.KeyState)
		}
		if wantHTTP == 200 {
			if failure != nil || result == nil {
				t.Fatalf("successful decision failed: %v", failure)
			}
		} else if result != nil || failure == nil || failure.StatusCode != wantHTTP {
			t.Fatalf("wrong failure mapping: %v", failure)
		}
	}
	call(200, "key_1", "ready", 0)
	call(200, "key_1", "ready", 0)
	call(200, "key_2", "ready", 429)
	if client.keys.State("key_1") != "cooling_down" {
		t.Fatal("the first key did not cool down")
	}
	clock.Advance(6 * time.Second)
	call(200, "key_2", "ready", 0) // Recovery of key_1 does not preempt key_2.
	call(200, "key_1", "ready", 403)
	call(502, "key_1", "disabled", 0)
	before := calls.Load()
	result, meta, failure := client.Decide(context.Background(), decisionRequest())
	if result != nil || failure == nil || failure.StatusCode != 503 || failure.Code != "upstream_keys_unavailable" || failure.RetryAfter != "600" || meta.KeyID != "" || meta.KeyState != "" || meta.StatusCode != 0 || calls.Load() != before {
		t.Fatalf("unavailable pool reached upstream or returned incorrect metadata: %+v %+v", failure, meta)
	}
	clock.Advance(10 * time.Minute)
	call(200, "key_2", "ready", 0)
}

func TestSingleKeyCompatibilityAndDisabledPool(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-upstream-secret" {
			t.Error("legacy single key was not used")
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	client := New(testConfig(srv.URL))
	defer client.CloseIdleConnections()
	_, meta, failure := client.Decide(context.Background(), decisionRequest())
	if failure == nil || failure.StatusCode != 502 || failure.Code != "upstream_authentication_failed" || meta.KeyID != "key_1" || meta.KeyState != "disabled" {
		t.Fatalf("single-key authentication failure changed: %v, %+v", failure, meta)
	}
	_, meta, failure = client.Decide(context.Background(), decisionRequest())
	if failure == nil || failure.StatusCode != 503 || failure.Code != "upstream_keys_unavailable" || failure.RetryAfter != "" || calls.Load() != 1 || meta.KeyID != "" {
		t.Fatal("disabled single key was reused or advertised recovery before restart")
	}
	// A new process/client reconstructs disabled state from configuration.
	restarted := New(testConfig(srv.URL))
	defer restarted.CloseIdleConnections()
	_, _, _ = restarted.Decide(context.Background(), decisionRequest())
	if calls.Load() != 2 {
		t.Fatal("reconstructed client retained process-local disabled state")
	}
}

func TestLateSuccessfulRequestCannotClearConcurrentKeyFailure(t *testing.T) {
	for _, status := range []int{401, 403, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if call <= 2 && r.Header.Get("Authorization") != "Bearer secret-a" {
					t.Error("in-flight requests did not use the active key")
				}
				if call == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				if call == 2 {
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(status)
					return
				}
				if call >= 3 && r.Header.Get("Authorization") != "Bearer secret-b" {
					t.Error("subsequent request failed to switch to the second key")
				}
				_, _ = io.WriteString(w, successfulDecision)
			}))
			defer srv.Close()
			cfg := testConfig(srv.URL)
			cfg.OpenAIAPIKeys = []string{"secret-a", "secret-b"}
			cfg.Timeout = 5 * time.Second
			client := newClientWithClock(t, cfg, newFakeClock().Now)
			type outcome struct {
				result *bridge.SystemOneResponse
				meta   Metadata
				err    *Error
			}
			done := make(chan outcome, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				result, meta, failure := client.Decide(ctx, decisionRequest())
				done <- outcome{result: result, meta: meta, err: failure}
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("first request did not start")
			}
			// This completes while the first request remains in HTTP I/O, proving
			// that the pool lock does not cover the request lifetime.
			second, meta, failure := client.Decide(context.Background(), decisionRequest())
			close(release)
			if failure != nil || second == nil || meta.KeyID != "key_2" || meta.FailoverFrom == nil ||
				meta.FailoverFrom.KeyID != "key_1" || meta.FailoverFrom.StatusCode != status || calls.Load() != 3 {
				t.Fatalf("second request did not fail over while first was in flight: %v %+v", failure, meta)
			}
			var first outcome
			select {
			case first = <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("late successful request did not finish")
			}
			wantState := "cooling_down"
			if status == 401 {
				wantState = "disabled"
			}
			if first.err != nil || first.result == nil || first.meta.KeyID != "key_1" || first.meta.KeyState != wantState {
				t.Fatalf("late success erased or misreported concurrent failure: %+v", first.meta)
			}
			_, meta, failure = client.Decide(context.Background(), decisionRequest())
			if failure != nil || meta.KeyID != "key_2" || meta.KeyState != "ready" || calls.Load() != 4 {
				t.Fatalf("incorrect failover after late success: %v, %+v", failure, meta)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportAndInvalidResponsesDoNotRotateActiveKey(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{name: "network", err: errors.New("private transport error")},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "server", status: 500, body: "private response"},
		{name: "bad request", status: 400, body: "private response"},
		{name: "too large", status: 413, body: "private response"},
		{name: "unprocessable", status: 422, body: "private response"},
		{name: "invalid json", status: 200, body: "invalid json"},
		{name: "missing answers", status: 200, body: `{"model":"actual","answers":[]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig("https://unused.example")
			cfg.OpenAIAPIKeys = []string{"secret-a", "secret-b"}
			client := New(cfg)
			defer client.CloseIdleConnections()
			var calls int
			client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Authorization") != "Bearer secret-a" {
					t.Error("an unrelated failure rotated the active key")
				}
				if tt.err != nil {
					return nil, tt.err
				}
				return &http.Response{StatusCode: tt.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			})
			for i := 0; i < 2; i++ {
				_, meta, failure := client.Decide(context.Background(), decisionRequest())
				if failure == nil || meta.KeyID != "key_1" || meta.KeyState != "ready" {
					t.Fatalf("unrelated failure changed availability: %v, %+v", failure, meta)
				}
			}
			if calls != 2 {
				t.Fatal("client retried an upstream request")
			}
		})
	}
}

type unreadBody struct {
	reads, closed atomic.Int32
}

func (b *unreadBody) Read([]byte) (int, error) { b.reads.Add(1); return 0, io.EOF }
func (b *unreadBody) Close() error             { b.closed.Add(1); return nil }

func TestMultiKeyPrivacyFiltersEveryCredentialAndDoesNotReadErrorBody(t *testing.T) {
	keys := []string{"private-upstream-key-a", "private-upstream-key-b", "private-upstream-key-c"}
	cfg := testConfig("https://unused.example")
	cfg.OpenAIAPIKeys = keys
	for _, echoed := range append(append([]string(nil), keys...), cfg.AdapterAPIKey) {
		client := New(cfg)
		body := new(unreadBody)
		client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 429, Header: http.Header{"X-Request-Id": []string{"req-" + echoed}}, Body: body}, nil
		})
		_, meta, failure := client.Decide(context.Background(), decisionRequest())
		client.CloseIdleConnections()
		if failure == nil || meta.RequestID != "" || body.reads.Load() != 0 || body.closed.Load() != 2 || meta.KeyID != "key_2" || meta.KeyState != "cooling_down" {
			t.Fatal("unsafe request ID, error-body access, or incorrect key metadata")
		}
		public := fmt.Sprintf("%+v %+v", meta, failure)
		for _, secret := range append(append([]string(nil), keys...), cfg.AdapterAPIKey) {
			if strings.Contains(public, secret) {
				t.Fatal("a configured credential escaped into public metadata")
			}
		}
	}
}

func TestFailoverStopsAtTwoAttempts(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		keys, lastStatus, want int
		code, retryAfter       string
	}{
		{"all limited", 2, 429, 429, "upstream_rate_limited", "5"},
		{"spare after rate limit", 3, 429, 400, "upstream_failover_exhausted", ""},
		{"spare after auth failure", 3, 401, 400, "upstream_failover_exhausted", ""},
		{"spare after permission failure", 3, 403, 400, "upstream_failover_exhausted", ""},
		{"input error", 3, 422, 400, "upstream_invalid_request", ""},
		{"gateway error", 3, 500, 502, "upstream_http_error", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig("https://unused.example")
			cfg.OpenAIAPIKeys = []string{"secret-a", "secret-b", "secret-c"}[:tc.keys]
			clock := newFakeClock()
			client := newClientWithClock(t, cfg, clock.Now)
			var calls int
			var firstPayload string
			var deadline time.Time
			firstBody := new(unreadBody)
			client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				body, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil || len(body) == 0 {
					t.Fatal("missing decision body")
				}
				d, ok := r.Context().Deadline()
				if !ok {
					t.Fatal("missing audit deadline")
				}
				switch calls {
				case 1:
					firstPayload, deadline = string(body), d
					return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"5"}, "X-Request-Id": {"req-first"}}, Body: firstBody}, nil
				case 2:
					if !d.Equal(deadline) || string(body) != firstPayload || r.Header.Get("Authorization") != "Bearer secret-b" ||
						firstBody.reads.Load() != 0 || firstBody.closed.Load() != 1 {
						t.Fatal("failover changed the payload or deadline, reused a key, or mishandled the first body")
					}
					return &http.Response{StatusCode: tc.lastStatus, Header: http.Header{"Retry-After": {"60"}, "X-Request-Id": {"req-second"}}, Body: new(unreadBody)}, nil
				default:
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(successfulDecision))}, nil
				}
			})
			result, meta, failure := client.Decide(context.Background(), decisionRequest())
			if result != nil || calls != 2 || failure == nil || failure.StatusCode != tc.want ||
				failure.Code != tc.code || failure.RetryAfter != tc.retryAfter || meta.RequestID != "req-second" ||
				meta.StatusCode != tc.lastStatus || meta.KeyID != "key_2" {
				t.Fatalf("incorrect result after two attempts: calls=%d meta=%+v failure=%+v", calls, meta, failure)
			}
			if tc.keys == 2 {
				_, _, unavailable := client.Decide(context.Background(), decisionRequest())
				if unavailable == nil || unavailable.StatusCode != 503 || unavailable.RetryAfter != "5" || calls != 2 {
					t.Fatal("exhausted pool ignored the earliest recovery")
				}
				clock.Advance(5 * time.Second)
			}
			wantNext := "key_2"
			if tc.keys == 2 {
				wantNext = "key_1"
			} else if tc.code == "upstream_failover_exhausted" {
				wantNext = "key_3"
			}
			result, meta, failure = client.Decide(context.Background(), decisionRequest())
			if result == nil || failure != nil || calls != 3 || meta.KeyID != wantNext || meta.FailoverFrom != nil {
				t.Fatalf("next audit picked the wrong key: %+v", meta)
			}
		})
	}
}

func TestCanceledAuditDoesNotFailOver(t *testing.T) {
	cfg := testConfig("https://unused.example")
	cfg.OpenAIAPIKeys = []string{"secret-a", "secret-b"}
	client := New(cfg)
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return &http.Response{StatusCode: 429, Body: new(unreadBody)}, nil
	})
	_, meta, failure := client.Decide(ctx, decisionRequest())
	if calls != 1 || failure == nil || failure.Code != "request_canceled" || meta.KeyID != "key_1" ||
		meta.FailoverFrom != nil || client.keys.State("key_2") != "ready" {
		t.Fatalf("canceled audit reached the backup: calls=%d meta=%+v failure=%+v", calls, meta, failure)
	}
}

func TestRateLimitHintIncludesAlreadyCoolingKey(t *testing.T) {
	cfg := testConfig("https://unused.example")
	cfg.OpenAIAPIKeys = []string{"secret-a", "secret-b"}
	client := newClientWithClock(t, cfg, newFakeClock().Now)
	key, _, _ := client.keys.Select()
	client.keys.Observe(key, 429, "5")
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"600"}}, Body: new(unreadBody)}, nil
	})
	_, meta, failure := client.Decide(context.Background(), decisionRequest())
	if failure == nil || failure.StatusCode != 429 || failure.RetryAfter != "5" || meta.KeyID != "key_2" || meta.FailoverFrom != nil {
		t.Fatalf("expected the earliest pool recovery: %+v %+v", failure, meta)
	}
}
