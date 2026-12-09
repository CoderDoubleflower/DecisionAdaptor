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

func TestAvailabilityFailoverThroughHTTPWithoutRequestRetries(t *testing.T) {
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
	client := New(cfg)
	defer client.CloseIdleConnections()
	clock := newFakeClock()
	client.keys.now = clock.Now
	call := func(wantHTTP int, keyID, keyState string) *Error {
		t.Helper()
		before := calls.Load()
		result, meta, failure := client.Decide(context.Background(), decisionRequest())
		if calls.Load() != before+1 {
			t.Fatal("a Decide invocation did not make exactly one upstream request")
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
		return failure
	}
	call(200, "key_1", "ready")
	call(200, "key_1", "ready")
	if failure := call(429, "key_1", "cooling_down"); failure.RetryAfter != "5" || failure.Code != "upstream_rate_limited" {
		t.Fatal("rate limit did not retain its existing response mapping")
	}
	call(200, "key_2", "ready")
	clock.Advance(6 * time.Second)
	call(200, "key_2", "ready") // Recovery of key_1 does not preempt key_2.
	call(502, "key_2", "cooling_down")
	call(200, "key_1", "ready")
	call(502, "key_1", "disabled")
	before := calls.Load()
	result, meta, failure := client.Decide(context.Background(), decisionRequest())
	if result != nil || failure == nil || failure.StatusCode != 503 || failure.Code != "upstream_keys_unavailable" || failure.RetryAfter != "600" || meta.KeyID != "" || meta.KeyState != "" || meta.StatusCode != 0 || calls.Load() != before {
		t.Fatalf("unavailable pool reached upstream or returned incorrect metadata: %+v %+v", failure, meta)
	}
	clock.Advance(10 * time.Minute)
	call(200, "key_2", "ready")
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
				if call == 3 && r.Header.Get("Authorization") != "Bearer secret-b" {
					t.Error("subsequent request failed to switch to the second key")
				}
				_, _ = io.WriteString(w, successfulDecision)
			}))
			defer srv.Close()
			cfg := testConfig(srv.URL)
			cfg.OpenAIAPIKeys = []string{"secret-a", "secret-b"}
			cfg.Timeout = 5 * time.Second
			client := New(cfg)
			defer client.CloseIdleConnections()
			client.keys.now = newFakeClock().Now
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
			_, _, failure := client.Decide(context.Background(), decisionRequest())
			if failure == nil {
				t.Fatal("second request unexpectedly succeeded")
			}
			close(release)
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
			_, meta, failure := client.Decide(context.Background(), decisionRequest())
			if failure != nil || meta.KeyID != "key_2" || meta.KeyState != "ready" || calls.Load() != 3 {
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
		if failure == nil || meta.RequestID != "" || body.reads.Load() != 0 || body.closed.Load() != 1 || meta.KeyID != "key_1" || meta.KeyState != "cooling_down" {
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
