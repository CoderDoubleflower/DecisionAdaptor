package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func serverAddress(t *testing.T, serverURL string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func TestHealthcheckUsesLocalHealthRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/healthz" {
			t.Errorf("unexpected health probe: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("health probe must not send an API key")
		}
		_, _ = io.WriteString(w, `{"status":"ok","version":"0.1.0"}`)
	}))
	defer srv.Close()
	addr := serverAddress(t, srv.URL)
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	for _, listenAddr := range []string{addr, ":" + port, "0.0.0.0:" + port} {
		if err := healthcheck(listenAddr); err != nil {
			t.Errorf("healthcheck %q failed: %v", listenAddr, err)
		}
	}
}

func TestHealthcheckRejectsUnhealthyAndInvalidBodies(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{"unhealthy status", 503, `{"status":"ok"}`},
		{"wrong route response", 404, `{"error":"not found"}`},
		{"empty", 200, ""},
		{"invalid JSON", 200, "not JSON"},
		{"missing status", 200, `{}`},
		{"not ok", 200, `{"status":"unhealthy"}`},
		{"null", 200, `null`},
		{"array", 200, `[{"status":"ok"}]`},
		{"trailing JSON", 200, `{"status":"ok"}{"status":"ok"}`},
		{"oversized", 200, `{"status":"ok","padding":"` + strings.Repeat("x", 1024) + `"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			if err := healthcheck(serverAddress(t, srv.URL)); err == nil {
				t.Fatal("healthcheck accepted an invalid response")
			}
		})
	}
}

func TestHealthcheckAcceptsBodyAtExactLimit(t *testing.T) {
	body := `{"status":"ok"}`
	body += strings.Repeat(" ", 1024-len(body))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	if err := healthcheck(serverAddress(t, srv.URL)); err != nil {
		t.Fatal(err)
	}
}

func TestHealthcheckNeverFollowsRedirects(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer target.Close()
	for _, status := range []int{301, 302, 307, 308} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", target.URL+"/healthz")
			w.WriteHeader(status)
		}))
		err := healthcheck(serverAddress(t, srv.URL))
		srv.Close()
		if err == nil {
			t.Errorf("healthcheck accepted HTTP %d", status)
		}
	}
	if targetCalls.Load() != 0 {
		t.Fatal("healthcheck followed an upstream redirect")
	}
}

func TestHealthcheckDoesNotRequireKeysOrUseEnvironmentProxy(t *testing.T) {
	var proxyCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_API_KEYS", "")
	t.Setenv("ADAPTER_API_KEY", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer srv.Close()
	t.Setenv("LISTEN_ADDR", serverAddress(t, srv.URL))
	code, _, stderr := runWithArguments(t, "healthcheck")
	if code != 0 {
		t.Fatalf("healthcheck required service credentials or failed: %s", stderr)
	}
	if proxyCalls.Load() != 0 {
		t.Fatal("local health probe traveled through an environment proxy")
	}
}

func TestHealthcheckSupportsIPv6Wildcard(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("IPv6 loopback is unavailable")
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	_ = srv.Listener.Close()
	srv.Listener = listener
	srv.Start()
	defer srv.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := healthcheck("[::]:" + port); err != nil {
		t.Fatal(err)
	}
}

func TestHealthcheckInvalidListenAddress(t *testing.T) {
	for _, addr := range []string{"missing-port", "http://localhost:8080", "[invalid", "localhost:not-a-port"} {
		if err := healthcheck(addr); err == nil {
			t.Errorf("healthcheck accepted invalid listen address %q", addr)
		}
	}
}

func TestCommandExitCodesAndVersion(t *testing.T) {
	code, stdout, stderr := runWithArguments(t, "version")
	if code != 0 || stderr != "" {
		t.Fatalf("version command failed: %d %s", code, stderr)
	}
	var info struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.Unmarshal([]byte(stdout), &info); err != nil || info.Version != version || info.Commit != commit {
		t.Fatal("version command returned invalid build metadata")
	}
	for _, args := range [][]string{{"unknown"}, {"healthcheck", "unexpected-argument"}} {
		code, _, stderr := runWithArguments(t, args...)
		if code != 2 || !strings.Contains(stderr, "Usage:") {
			t.Fatal("invalid CLI arguments did not return usage exit code 2")
		}
	}
	t.Setenv("LISTEN_ADDR", "invalid")
	code, _, stderr = runWithArguments(t, "healthcheck")
	if code != 1 || stderr != "Local healthcheck failed\n" {
		t.Fatal("failed healthcheck did not return sanitized failure and exit code 1")
	}
}

func runWithArguments(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdoutRead.Close()
	defer stdoutWrite.Close()
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stderrRead.Close()
	defer stderrWrite.Close()
	originalArgs, originalStdout, originalStderr := os.Args, os.Stdout, os.Stderr
	defer func() { os.Args, os.Stdout, os.Stderr = originalArgs, originalStdout, originalStderr }()
	os.Args = append([]string{"adapter"}, args...)
	os.Stdout, os.Stderr = stdoutWrite, stderrWrite
	code := run()
	_ = stdoutWrite.Close()
	_ = stderrWrite.Close()
	stdout, err := io.ReadAll(stdoutRead)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := io.ReadAll(stderrRead)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(stdout), string(stderr)
}
