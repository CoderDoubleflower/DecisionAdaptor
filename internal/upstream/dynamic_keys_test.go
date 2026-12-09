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
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
)

func boolValue(value bool) *bool { return &value }

func openTestManager(t *testing.T, keys ...string) *keyring.Manager {
	t.Helper()
	manager, err := keyring.Open(keyring.Options{InitialKeys: keys, Now: newFakeClock().Now})
	if err != nil {
		t.Fatal("could not open test key manager")
	}
	return manager
}

func TestSharedManagerCRUDChangesSubsequentSelections(t *testing.T) {
	var calls atomic.Int32
	var wantAuthorization atomic.Value
	wantAuthorization.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != wantAuthorization.Load().(string) {
			t.Error("request did not use the current administrative key selection")
		}
		_, _ = io.WriteString(w, successfulDecision)
	}))
	defer srv.Close()
	manager := openTestManager(t)
	client := NewWithManager(testConfig(srv.URL), manager)
	defer client.CloseIdleConnections()
	if client.KeyManager() != manager {
		t.Fatal("client copied or replaced the administrative key manager")
	}
	_, _, failure := client.Decide(context.Background(), decisionRequest())
	if failure == nil || failure.StatusCode != 503 || calls.Load() != 0 {
		t.Fatal("empty administrative manager unexpectedly used an environment key")
	}
	first, err := manager.Add("First", "dynamic-secret-a")
	if err != nil {
		t.Fatal("could not add the first key")
	}
	call := func(secret, id string) {
		t.Helper()
		wantAuthorization.Store("Bearer " + secret)
		before := calls.Load()
		result, meta, failure := client.Decide(context.Background(), decisionRequest())
		if failure != nil || result == nil || meta.KeyID != id || meta.KeyState != "ready" || calls.Load() != before+1 {
			t.Fatalf("unexpected dynamic-key result: %v %+v", failure, meta)
		}
	}
	call("dynamic-secret-a", first.ID)
	second, err := manager.Add("Second", "dynamic-secret-b")
	if err != nil {
		t.Fatal("could not add the second key")
	}
	call("dynamic-secret-a", first.ID) // Adding a key does not split traffic.
	if _, err := manager.Update(first.ID, nil, boolValue(false)); err != nil {
		t.Fatal("could not disable the first key")
	}
	call("dynamic-secret-b", second.ID)
	if err := manager.Delete(second.ID); err != nil {
		t.Fatal("could not delete the second key")
	}
	before := calls.Load()
	_, _, failure = client.Decide(context.Background(), decisionRequest())
	if failure == nil || failure.Code != "upstream_keys_unavailable" || failure.RetryAfter != "" || calls.Load() != before {
		t.Fatal("disabled or deleted key was still eligible")
	}
	if _, err := manager.Update(first.ID, nil, boolValue(true)); err != nil {
		t.Fatal("could not enable the first key")
	}
	call("dynamic-secret-a", first.ID)
	third, err := manager.Add("Third", "dynamic-secret-c")
	if err != nil || third.ID == second.ID {
		t.Fatal("a deleted key identity was reused")
	}
}

func TestRequestIDFiltersKeysAddedAfterClientConstruction(t *testing.T) {
	manager := openTestManager(t, "initial-private-key")
	cfg := testConfig("https://unused.example")
	cfg.OpenAIAPIKeys = []string{"initial-private-key"}
	client := NewWithManager(cfg, manager)
	defer client.CloseIdleConnections()
	if _, err := manager.Add("Added in management page", "new-private-admin-added-key"); err != nil {
		t.Fatal("could not add dynamic key")
	}
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer initial-private-key" {
			t.Error("new key unexpectedly preempted the active key")
		}
		return &http.Response{
			StatusCode: 500,
			Header:     http.Header{"X-Request-Id": []string{"req-new-private-admin-added-key"}},
			Body:       new(unreadBody),
		}, nil
	})
	_, meta, failure := client.Decide(context.Background(), decisionRequest())
	if failure == nil || meta.RequestID != "" || meta.KeyID != "key_1" {
		t.Fatal("an unused dynamically added key escaped in request-ID metadata")
	}
}

type dynamicOutcome struct {
	result *bridge.SystemOneResponse
	meta   Metadata
	err    *Error
}

func TestAdministrativeRemovalOrDisableDoesNotCancelInFlightRequest(t *testing.T) {
	for _, remove := range []bool{false, true} {
		name := "disable"
		if remove {
			name = "remove"
		}
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					if r.Header.Get("Authorization") != "Bearer added-after-construction-a" {
						t.Error("first request did not use its leased key")
					}
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					w.Header().Set("X-Request-ID", "req-added-after-construction-a")
				} else if r.Header.Get("Authorization") != "Bearer added-after-construction-b" {
					t.Error("new request selected a disabled or removed key")
				}
				_, _ = io.WriteString(w, successfulDecision)
			}))
			defer srv.Close()
			manager := openTestManager(t)
			cfg := testConfig(srv.URL)
			cfg.OpenAIAPIKey = ""
			cfg.Timeout = 5 * time.Second
			client := NewWithManager(cfg, manager)
			defer client.CloseIdleConnections()
			first, err := manager.Add("First", "added-after-construction-a")
			if err != nil {
				t.Fatal("could not add first key")
			}
			second, err := manager.Add("Second", "added-after-construction-b")
			if err != nil {
				t.Fatal("could not add second key")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan dynamicOutcome, 1)
			go func() {
				result, meta, failure := client.Decide(ctx, decisionRequest())
				done <- dynamicOutcome{result: result, meta: meta, err: failure}
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("first request did not start")
			}
			wantState := "disabled"
			if remove {
				err = manager.Delete(first.ID)
				wantState = "removed"
			} else {
				_, err = manager.Update(first.ID, nil, boolValue(false))
			}
			if err != nil {
				t.Fatal("administrative update failed")
			}
			_, meta, failure := client.Decide(context.Background(), decisionRequest())
			if failure != nil || meta.KeyID != second.ID {
				t.Fatalf("next request did not observe the administrative change: %v %+v", failure, meta)
			}
			close(release)
			select {
			case finished := <-done:
				if finished.err != nil || finished.result == nil || finished.meta.KeyID != first.ID || finished.meta.KeyState != wantState || finished.meta.RequestID != "" {
					t.Fatalf("in-flight request was canceled, misreported, or disclosed a removed key: %v %+v", finished.err, finished.meta)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight request did not finish")
			}
			if calls.Load() != 2 {
				t.Fatal("administrative change caused an automatic request retry")
			}
		})
	}
}

func TestLateAuthenticationFailureCannotUndoManualReenable(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret-a" {
			t.Error("manual re-enable did not retain the intended active key")
		}
		if call == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if call <= 2 {
			w.WriteHeader(401)
			return
		}
		_, _ = io.WriteString(w, successfulDecision)
	}))
	defer srv.Close()
	manager := openTestManager(t, "secret-a", "secret-b")
	cfg := testConfig(srv.URL)
	cfg.Timeout = 5 * time.Second
	client := NewWithManager(cfg, manager)
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan dynamicOutcome, 1)
	go func() {
		result, meta, failure := client.Decide(ctx, decisionRequest())
		done <- dynamicOutcome{result: result, meta: meta, err: failure}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first request did not start")
	}
	_, _, failure := client.Decide(context.Background(), decisionRequest())
	if failure == nil || failure.Code != "upstream_authentication_failed" || manager.State("key_1") != "auth_failed" {
		t.Fatal("authentication failure did not mark the key")
	}
	if _, err := manager.Update("key_1", nil, boolValue(true)); err != nil {
		t.Fatal("manual re-enable failed")
	}
	close(release)
	select {
	case finished := <-done:
		if finished.err == nil || finished.err.StatusCode != 502 || finished.meta.KeyState != "ready" || manager.State("key_1") != "ready" {
			t.Fatalf("old authentication failure undid manual re-enable: %v %+v", finished.err, finished.meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("late authentication failure did not finish")
	}
	_, meta, failure := client.Decide(context.Background(), decisionRequest())
	if failure != nil || meta.KeyID != "key_1" || meta.KeyState != "ready" || calls.Load() != 3 {
		t.Fatalf("re-enabled key was not available: %v %+v", failure, meta)
	}
}

func TestLegacyConstructorAllowsEmptyPoolWithoutHTTP(t *testing.T) {
	cfg := testConfig("https://unused.example")
	cfg.OpenAIAPIKey = ""
	cfg.OpenAIAPIKeys = nil
	client := New(cfg)
	defer client.CloseIdleConnections()
	var calls int
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, context.Canceled
	})
	_, _, failure := client.Decide(context.Background(), decisionRequest())
	if client.KeyManager() == nil || failure == nil || failure.StatusCode != 503 || failure.Code != "upstream_keys_unavailable" || calls != 0 {
		t.Fatal("empty configuration did not produce a safe in-memory empty pool")
	}
}

func TestLegacyConstructorProtectsManagementCredentialIncludingEmptyFallback(t *testing.T) {
	for _, invalidInitialKey := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback-%v", invalidInitialKey), func(t *testing.T) {
			cfg := testConfig("https://unused.example")
			cfg.AdminAPIKey = "independent-private-management-credential-32-plus"
			if invalidInitialKey {
				cfg.OpenAIAPIKey = "invalid initial key with whitespace"
			}
			client := New(cfg)
			defer client.CloseIdleConnections()
			for _, forbidden := range []string{cfg.AdapterAPIKey, cfg.AdminAPIKey} {
				if _, err := client.KeyManager().Add("Forbidden", forbidden); !errors.Is(err, keyring.ErrInvalidKey) {
					t.Fatal("a local authentication credential could be added to the upstream pool")
				}
			}
			if invalidInitialKey {
				if _, err := client.KeyManager().Add("Actual upstream", "usable-private-upstream-key"); err != nil {
					t.Fatal("could not populate the empty fallback pool")
				}
			}
			body := new(unreadBody)
			client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.Header.Get("Authorization"), cfg.AdminAPIKey) {
					t.Error("management credential was forwarded upstream")
				}
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"X-Request-Id": []string{"req-" + cfg.AdminAPIKey}},
					Body:       body,
				}, nil
			})
			_, meta, failure := client.Decide(context.Background(), decisionRequest())
			if failure == nil || meta.RequestID != "" || body.reads.Load() != 0 || body.closed.Load() != 1 {
				t.Fatal("management credential echo or error body escaped sanitization")
			}
			if strings.Contains(fmt.Sprintf("%+v %+v", meta, failure), cfg.AdminAPIKey) {
				t.Fatal("management credential escaped in metadata used for audit logging")
			}
		})
	}
}
