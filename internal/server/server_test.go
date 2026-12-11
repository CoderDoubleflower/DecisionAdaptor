package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/upstream"
)

const (
	adapterSecret = "test-adapter-secret-unique"
	openAISecret  = "test-openai-secret-unique"
	auditText     = "私密用户文本 NEVER-LOG-USER-INPUT 🧪"
	auditRule     = "私密规则 NEVER-LOG-INSTRUCTIONS，请判断风险"
)

func requestBody(t *testing.T) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model": "gpt-6-luna", "state": auditText,
		"questions": map[string]any{
			"illicit/violent": map[string]string{"type": "noul", "instructions": auditRule},
			"custom":          map[string]string{"type": "noul", "instructions": "自定义规则"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

const validResponse = `{"model":"gpt-6-luna-actual","answers":[{"name":"illicit/violent","type":"predicate","probability":0},{"name":"custom","type":"predicate","probability":1}],"usage":{"input_tokens":42,"output_tokens":3,"input_tokens_details":{"cached_tokens":12,"cache_write_tokens":4}}}`

func newTestServer(t *testing.T, handler http.HandlerFunc, mutate func(*config.Config)) (*Server, *bytes.Buffer) {
	t.Helper()
	remote := httptest.NewServer(handler)
	t.Cleanup(remote.Close)
	cfg, err := config.LoadFrom(func(key string) string {
		return map[string]string{"OPENAI_API_KEY": openAISecret, "ADAPTER_API_KEY": adapterSecret, "OPENAI_BASE_URL": remote.URL + "/v1"}[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&cfg)
	}
	client := upstream.New(cfg)
	t.Cleanup(client.CloseIdleConnections)
	logs := new(bytes.Buffer)
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	return New(cfg, client, logger, BuildInfo{Version: "test", Commit: "abc", BuildTime: "now"}), logs
}

func auditRequest(body, key string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/systemone", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope struct {
		Error struct{ Code, Message, Type string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("non-JSON error: %s", w.Body.String())
	}
	if envelope.Error.Code == "" || envelope.Error.Message == "" || envelope.Error.Type == "" {
		t.Fatalf("incomplete error: %s", w.Body.String())
	}
	return envelope.Error.Code
}

func TestAuditRoundTripAndPrivateLogs(t *testing.T) {
	var calls atomic.Int32
	s, logs := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/decisions" || r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+openAISecret {
			t.Error("wrong upstream credential")
		}
		if r.Header.Get("X-User-Secret") != "" || r.Header.Get("X-Request-ID") != "" || r.Header.Get("Cookie") != "" {
			t.Error("forwarded caller headers")
		}
		var body struct {
			Model, Input string
			Questions    []struct{ Name, Type, Instructions string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Input != auditText || body.Model != "gpt-6-luna" || len(body.Questions) != 2 {
			t.Errorf("unexpected request: %+v", body)
		}
		if len(body.Questions) == 2 && (body.Questions[0].Name != "custom" || body.Questions[1].Name != "illicit/violent" || body.Questions[1].Instructions != auditRule || body.Questions[1].Type != "predicate") {
			t.Error("changed question mapping or instructions")
		}
		w.Header().Set("X-Request-ID", "req_remote-123")
		_, _ = io.WriteString(w, validResponse)
	}, nil)
	r := auditRequest(requestBody(t), adapterSecret)
	r.Header.Set("X-User-Secret", "NEVER-FORWARD")
	r.Header.Set("X-Request-ID", "caller-controlled-id")
	r.Header.Set("Cookie", "sensitive=cookie")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("got %d upstream calls", calls.Load())
	}
	if id := w.Header().Get("X-Request-ID"); len(id) != 32 || id == "caller-controlled-id" {
		t.Errorf("invalid generated request id: %q", id)
	}
	var got struct {
		Model   string
		Answers map[string]struct {
			Type string
			Noul float64
		}
		Usage struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "gpt-6-luna-actual" || len(got.Answers) != 2 || got.Answers["custom"].Noul != 1 || got.Answers["illicit/violent"].Noul != 0 || got.Answers["custom"].Type != "noul" || got.Usage.InputTokens != 42 || got.Usage.OutputTokens != 3 {
		t.Fatalf("wrong response: %s", w.Body.String())
	}
	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("invalid log: %s", logs.String())
	}
	if event["status_code"] != float64(200) || event["upstream_status_code"] != float64(200) || event["upstream_request_id"] != "req_remote-123" || event["question_count"] != float64(2) || event["input_tokens"] != float64(42) || event["cached_tokens"] != float64(12) || event["cache_write_tokens"] != float64(4) {
		t.Fatalf("missing log metadata: %s", logs.String())
	}
	for _, secret := range []string{adapterSecret, openAISecret, auditText, auditRule, "NEVER-FORWARD", "sensitive=cookie", "caller-controlled-id"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("private value leaked to log: %q", secret)
		}
	}
}

func TestAuthenticationAndValidation(t *testing.T) {
	var calls atomic.Int32
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, validResponse)
	}, nil)
	for _, tc := range []struct {
		name, key, body string
		status          int
		edit            func(*http.Request)
	}{
		{name: "missing key", body: requestBody(t), status: 401},
		{name: "wrong key", key: "wrong", body: requestBody(t), status: 401},
		{name: "upstream key cannot authenticate", key: openAISecret, body: requestBody(t), status: 401},
		{name: "trailing space", key: adapterSecret + " ", body: requestBody(t), status: 401},
		{name: "duplicate authorization", key: adapterSecret, body: requestBody(t), status: 401, edit: func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+adapterSecret) }},
		{name: "malformed JSON", key: adapterSecret, body: `{"state":"` + auditText, status: 400},
		{name: "wrong model", key: adapterSecret, body: strings.Replace(requestBody(t), "gpt-6-luna", "different-model", 1), status: 400},
		{name: "wrong type", key: adapterSecret, body: strings.ReplaceAll(requestBody(t), "noul", "score"), status: 400},
		{name: "empty questions", key: adapterSecret, body: `{"state":"hello","questions":{}}`, status: 400},
		{name: "empty text", key: adapterSecret, body: `{"state":"","questions":{"x":{"type":"noul","instructions":"rule"}}}`, status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := auditRequest(tc.body, tc.key)
			if tc.edit != nil {
				tc.edit(r)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			_ = errorCode(t, w)
			if strings.Contains(w.Body.String(), auditText) || strings.Contains(w.Body.String(), openAISecret) || strings.Contains(w.Body.String(), adapterSecret) {
				t.Error("sensitive value in error")
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid requests reached upstream %d times", calls.Load())
	}
}

func TestEndpoints(t *testing.T) {
	var calls atomic.Int32
	s, _ := newTestServer(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) }, nil)
	for _, tc := range []struct {
		method, path string
		status       int
		allow        string
	}{
		{"GET", "/healthz", 200, ""}, {"GET", "/version", 200, ""},
		{"POST", "/healthz", 405, "GET"}, {"POST", "/version", 405, "GET"},
		{"GET", "/v1/systemone", 405, "POST"}, {"PUT", "/v1/systemone", 405, "POST"},
		{"POST", "/v1/systemone/", 404, ""}, {"POST", "/v1/decisions", 404, ""},
		{"POST", "/v1/chat/completions", 404, ""}, {"GET", "/", 404, ""},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status || w.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s: %d Allow=%q", tc.method, tc.path, w.Code, w.Header().Get("Allow"))
		}
		if w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Errorf("missing response headers: %v", w.Header())
		}
		if tc.status != 200 {
			_ = errorCode(t, w)
		} else if !strings.Contains(w.Body.String(), `"version":"test"`) {
			t.Errorf("missing version: %s", w.Body.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatal("health or unsupported route contacted upstream")
	}
}

func TestBodyLimits(t *testing.T) {
	var calls atomic.Int32
	body := requestBody(t)
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, validResponse)
	}, func(c *config.Config) { c.MaxRequestBytes = int64(len(body)) })
	for _, chunked := range []bool{false, true} {
		for _, extra := range []string{"", " "} {
			r := auditRequest(body+extra, adapterSecret)
			if chunked {
				r.ContentLength = -1
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			want := 200
			if extra != "" {
				want = 400
				if errorCode(t, w) != "request_too_large" {
					t.Error("wrong error for oversized audit")
				}
			}
			if w.Code != want {
				t.Errorf("chunked=%v extra=%q got %d: %s", chunked, extra, w.Code, w.Body.String())
			}
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("wrong upstream call count: %d", calls.Load())
	}
}

func TestConcurrencyRejectsImmediatelyAndRecovers(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		_, _ = io.WriteString(w, validResponse)
	}, func(c *config.Config) { c.MaxConcurrentRequests = 1 })
	body := requestBody(t)
	first := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { s.ServeHTTP(first, auditRequest(body, adapterSecret)); close(done) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("upstream did not start")
	}
	second := httptest.NewRecorder()
	s.ServeHTTP(second, auditRequest(body, adapterSecret))
	if second.Code != 503 || errorCode(t, second) != "concurrency_limit" {
		t.Errorf("did not reject full capacity: %d %s", second.Code, second.Body.String())
	}
	health := httptest.NewRecorder()
	s.ServeHTTP(health, httptest.NewRequest("GET", "/healthz", nil))
	if health.Code != 200 {
		t.Error("healthcheck blocked by audit capacity")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("first request stuck")
	}
	if first.Code != 200 {
		t.Errorf("first request: %d %s", first.Code, first.Body.String())
	}
	third := httptest.NewRecorder()
	s.ServeHTTP(third, auditRequest(body, adapterSecret))
	if third.Code != 200 || calls.Load() != 2 {
		t.Errorf("slot not returned: %d calls=%d", third.Code, calls.Load())
	}
}

func TestUpstreamFailuresNeverBecomeSafeResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"input", 400, auditText, 400},
		{"oversized", 413, auditText, 400},
		{"unprocessable", 422, auditText, 400},
		{"auth", 401, auditText + openAISecret + adapterSecret, 502},
		{"permission", 403, auditText, 502},
		{"limited", 429, auditText, 429},
		{"server", 500, auditText, 502},
		{"malformed", 200, "invalid " + auditText, 502},
		{"missing answer", 200, `{"model":"m","answers":[{"type":"predicate","name":"custom","probability":0}]}`, 502},
		{"refused", 200, `{"model":"m","answers":[{"type":"refusal","name":"custom"},{"type":"predicate","name":"illicit/violent","probability":0}]}`, 400},
		{"null answers refusal", 200, `{"model":"m","refusal":"private","answers":null}`, 400},
		{"structured refusal", 200, `{"model":"m","answers":[{"type":"refusal","name":"custom","refusal":{"reason":"private"}},{"type":"predicate","name":"illicit/violent","probability":0}]}`, 400},
		{"missing probability", 200, `{"model":"m","answers":[{"type":"predicate","name":"custom"},{"type":"predicate","name":"illicit/violent","probability":0}]}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, logs := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, nil)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, auditRequest(requestBody(t), adapterSecret))
			if w.Code != tc.want {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			code := errorCode(t, w)
			if tc.want == 400 {
				wantCode := "upstream_invalid_request"
				if tc.status == 200 {
					wantCode = "upstream_refusal"
				}
				if code != wantCode || w.Header().Get("Retry-After") != "" || s.manager.Snapshot().Recent[0].UpstreamStatusCode != tc.status {
					t.Errorf("missing or incorrect request-scoped failure: %s", w.Body)
				}
			}
			if strings.Contains(w.Body.String(), `"answers"`) {
				t.Error("returned partial audit results")
			}
			if tc.want == 429 && w.Header().Get("Retry-After") != "3" {
				t.Error("lost Retry-After")
			}
			for _, secret := range []string{auditText, auditRule, openAISecret, adapterSecret} {
				if strings.Contains(logs.String(), secret) || strings.Contains(w.Body.String(), secret) {
					t.Error("sensitive error body leaked")
				}
			}
		})
	}
}

func TestRefusalIsRequestScopedAndRetainsPrivateAccounting(t *testing.T) {
	var calls atomic.Int32
	s, logs := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+openAISecret {
			t.Error("a refusal must not rotate the upstream key")
		}
		if calls.Add(1) == 1 {
			w.Header().Set("X-Request-ID", "req_refused123")
			_, _ = io.WriteString(w, `{"model":"m","answers":[
				{"type":"refusal","name":"illicit/violent","refusal":"private-reason-must-not-leak"},
				{"type":"predicate","name":"custom","probability":0.3}
			],"usage":{"input_tokens":123,"output_tokens":4,"input_tokens_details":{"cached_tokens":11,"cache_write_tokens":7}}}`)
			return
		}
		_, _ = io.WriteString(w, strings.Replace(validResponse, `"probability":0`, `"probability":0,"refusal":""`, 1))
	}, func(c *config.Config) {
		c.OpenAIAPIKeys = []string{openAISecret, "unused-backup-key"}
	})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(requestBody(t), adapterSecret))
	if w.Code != http.StatusBadRequest || errorCode(t, w) != "upstream_refusal" || w.Header().Get("Retry-After") != "" || calls.Load() != 1 {
		t.Fatalf("expected one non-retryable refusal, got %d %s", w.Code, w.Body)
	}
	for _, field := range []string{"answers", "usage", "diagnostics", "req_refused123", "illicit/violent"} {
		if strings.Contains(w.Body.String(), field) {
			t.Fatalf("returned partial scores or private metadata: %s", w.Body)
		}
	}
	var line struct {
		Status         int    `json:"status_code"`
		UpstreamStatus int    `json:"upstream_status_code"`
		UpstreamID     string `json:"upstream_request_id"`
		UsageStatus    string `json:"usage_status"`
		Input          int    `json:"input_tokens"`
		Output         int    `json:"output_tokens"`
		Cached         int    `json:"cached_tokens"`
		Written        int    `json:"cache_write_tokens"`
		Answered       int    `json:"answered_count"`
		Refused        int    `json:"refusal_count"`
		Diagnostics    []struct {
			Category, Source string
			Refused          bool
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line.Status != 400 || line.UpstreamStatus != 200 || line.UpstreamID != "req_refused123" ||
		line.Answered != 1 || line.Refused != 1 || line.UsageStatus != "reported" ||
		line.Input != 123 || line.Output != 4 || line.Cached != 11 || line.Written != 7 ||
		len(line.Diagnostics) != 1 || line.Diagnostics[0].Category != "illicit/violent" ||
		line.Diagnostics[0].Source != "type" || !line.Diagnostics[0].Refused {
		t.Fatalf("incomplete refusal log: %+v", line)
	}
	snap := s.manager.Snapshot()
	if len(snap.Recent) != 1 || snap.ActiveKeyID != "key_1" || snap.Keys[0].Status != "ready" {
		t.Fatal("refusal changed upstream key availability")
	}
	rec := snap.Recent[0]
	if rec.UpstreamRequestID != line.UpstreamID || rec.ErrorCode != "upstream_refusal" ||
		rec.AnsweredCount != 1 || rec.RefusalCount != 1 || len(rec.Diagnostics) != 1 ||
		rec.InputTokens != 123 || rec.OutputTokens != 4 || rec.CachedTokens != 11 || rec.CacheWriteTokens != 7 {
		t.Fatalf("management metadata lost: %+v", rec)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-reason-must-not-leak", auditText, auditRule, openAISecret, adapterSecret} {
		if strings.Contains(logs.String()+w.Body.String()+string(data), secret) {
			t.Fatal("sensitive refusal content escaped")
		}
	}
	// A subsequent, valid zero probability with an empty placeholder must
	// succeed on the same key immediately, with no invented classifications.
	next := httptest.NewRecorder()
	s.ServeHTTP(next, auditRequest(requestBody(t), adapterSecret))
	snap = s.manager.Snapshot()
	if next.Code != http.StatusOK || !strings.Contains(next.Body.String(), `"noul":0`) ||
		calls.Load() != 2 || snap.Totals.Requests != 2 || snap.Totals.Failures != 1 || snap.Totals.Successes != 1 ||
		snap.Totals.InputTokens != 165 || snap.Totals.OutputTokens != 7 || snap.Keys[0].Stats.InputTokens != 165 {
		t.Fatalf("next request or accounting failed: %s %+v", next.Body, snap.Totals)
	}
}

func TestAvailabilitySelectionAndPrivateLogs(t *testing.T) {
	keys := []string{"test-pool-secret-first", "test-pool-secret-second", "test-pool-secret-third"}
	steps := []struct {
		keyIndex, upstreamStatus, responseStatus int
		state, code                              string
	}{
		{0, 200, 200, "ready", ""},
		{0, 200, 200, "ready", ""},
		{0, 401, 0, "", ""},
		{1, 200, 200, "ready", ""},
		{1, 200, 200, "ready", ""},
		{1, 429, 0, "", ""},
		{2, 200, 200, "ready", ""},
		{2, 403, 502, "cooling_down", "upstream_authentication_failed"},
	}
	var calls atomic.Int32
	s, logs := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		index := int(calls.Add(1)) - 1
		if index >= len(steps) {
			t.Error("unavailable pool or internal retry contacted upstream")
			w.WriteHeader(500)
			return
		}
		step := steps[index]
		if r.Header.Get("Authorization") != "Bearer "+keys[step.keyIndex] {
			t.Errorf("request %d selected the wrong configured key index", index+1)
		}
		// A remote ID that echoes an unselected key must also be discarded.
		w.Header().Set("X-Request-ID", keys[(step.keyIndex+1)%len(keys)])
		if step.upstreamStatus == 429 {
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(step.upstreamStatus)
		if step.upstreamStatus == 200 {
			_, _ = io.WriteString(w, validResponse)
		} else {
			_, _ = io.WriteString(w, strings.Join(keys, ",")+adapterSecret+auditText+auditRule)
		}
	}, func(cfg *config.Config) {
		cfg.OpenAIAPIKey = ""
		cfg.OpenAIAPIKeys = keys
	})
	body := requestBody(t)
	// A zero response status is an intermediate failure, never sent to Sub2API.
	for index, step := range steps {
		if step.responseStatus == 0 {
			continue
		}
		logs.Reset()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, auditRequest(body, adapterSecret))
		if w.Code != step.responseStatus || calls.Load() != int32(index+1) {
			t.Fatalf("request %d: status=%d calls=%d", index+1, w.Code, calls.Load())
		}
		if step.code != "" && errorCode(t, w) != step.code {
			t.Errorf("request %d: unexpected failure code", index+1)
		}
		if w.Header().Get("Retry-After") != "" {
			t.Error("leaked intermediate Retry-After")
		}
		var event struct {
			First *struct {
				KeyID  string `json:"key_id"`
				Status int    `json:"status_code"`
			} `json:"failover_from"`
			KeyID     string `json:"upstream_key_id"`
			KeyState  string `json:"upstream_key_state"`
			RequestID string `json:"upstream_request_id"`
		}
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
			t.Fatal("invalid audit log JSON")
		}
		ids := []string{"key_1", "key_2", "key_3"}
		wantID := ids[step.keyIndex]
		if index > 0 && steps[index-1].responseStatus == 0 {
			prev := steps[index-1]
			if event.First == nil || event.First.KeyID != ids[prev.keyIndex] || event.First.Status != prev.upstreamStatus {
				t.Error("missing intermediate key failure in audit log")
			}
		} else if event.First != nil {
			t.Error("unexpected failover logged")
		}
		if event.KeyID != wantID || event.KeyState != step.state || event.RequestID != "" {
			t.Errorf("request %d: incorrect key metadata or unsanitized remote ID", index+1)
		}
		for _, private := range append(append([]string{}, keys...), adapterSecret, auditText, auditRule) {
			if strings.Contains(logs.String(), private) || strings.Contains(w.Body.String(), private) {
				t.Error("credential or private audit data leaked")
			}
		}
	}
	snap := s.manager.Snapshot()
	var hourlyRequests int64
	for _, bucket := range snap.Buckets {
		hourlyRequests += bucket.Requests
	}
	if snap.Totals.Requests != 6 || snap.Totals.Successes != 5 || snap.Totals.InputTokens != 5*42 ||
		len(snap.Recent) != 6 || hourlyRequests != 6 {
		t.Fatalf("counted attempts as audits: %+v", snap.Totals)
	}
	for i, want := range []int64{3, 3, 2} {
		if stats := snap.Keys[i].Stats; stats.Requests != want || stats.Failures != 1 {
			t.Errorf("incorrect per-key attempt stats: %+v", stats)
		}
	}
	logs.Reset()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(body, adapterSecret))
	if w.Code != 503 || errorCode(t, w) != "upstream_keys_unavailable" || calls.Load() != int32(len(steps)) {
		t.Fatalf("unavailable pool did not fail without an upstream call: status=%d calls=%d", w.Code, calls.Load())
	}
	if w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), `"answers"`) {
		t.Error("unavailable pool lost recovery hint or returned audit answers")
	}
	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event["upstream_key_id"] != "" || event["upstream_status_code"] != float64(0) {
		t.Error("pool exhaustion log claimed a selected key or an upstream response")
	}
	// Local liveness must remain independent of credential availability.
	health := httptest.NewRecorder()
	s.ServeHTTP(health, httptest.NewRequest("GET", "/healthz", nil))
	if health.Code != 200 || calls.Load() != int32(len(steps)) {
		t.Error("healthcheck depended on upstream availability")
	}
}

func TestAllCredentialsDisabledReturnsNoRetryHint(t *testing.T) {
	var calls atomic.Int32
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}, func(cfg *config.Config) {
		cfg.OpenAIAPIKey = ""
		cfg.OpenAIAPIKeys = []string{"disabled-test-key-one", "disabled-test-key-two"}
	})
	body := requestBody(t)
	for attempt := 0; attempt < 4; attempt++ {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, auditRequest(body, adapterSecret))
		want := http.StatusBadGateway
		if attempt >= 1 {
			want = http.StatusServiceUnavailable
		}
		if w.Code != want || w.Header().Get("Retry-After") != "" {
			t.Fatalf("attempt %d: status=%d unexpected retry hint=%t", attempt+1, w.Code, w.Header().Get("Retry-After") != "")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("disabled credentials reused: calls=%d", calls.Load())
	}
}

func TestInvalidUsageNeverDiscardsScoresOrAddsPartialCounts(t *testing.T) {
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Replace(validResponse, `"cache_write_tokens":4`, `"cache_write_tokens":-1`, 1))
	}, nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(requestBody(t), adapterSecret))
	var response struct {
		Answers map[string]struct{ Noul *float64 }
		Usage   map[string]int64
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	score := response.Answers["custom"].Noul
	if w.Code != 200 || len(response.Answers) != 2 || score == nil || *score != 1 ||
		response.Usage["input_tokens"] != 0 || response.Usage["output_tokens"] != 0 {
		t.Fatalf("valid scores lost or invalid counts exposed: %s", w.Body)
	}
	snap := s.manager.Snapshot()
	if snap.Totals.Successes != 1 || snap.Totals.InputTokens != 0 || snap.Totals.OutputTokens != 0 ||
		snap.Keys[0].Stats.InputTokens != 0 || snap.Recent[0].UsageStatus != "invalid" || snap.Recent[0].CachedTokens != 0 {
		t.Fatalf("corrupt usage counted or misreported: %+v", snap.Recent)
	}
}
