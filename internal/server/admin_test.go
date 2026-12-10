package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/upstream"
)

const adminSecret = "test-sub2api-administrator-session-token"

func managementRequest(method, path, body, secret string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func newManagementServer(t *testing.T, path string) (*Server, *keyring.Manager, *bytes.Buffer, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, validResponse)
	}))
	t.Cleanup(remote.Close)
	authRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/auth/me" || r.Header.Get("Authorization") != "Bearer "+adminSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":1,"role":"admin","status":"active"}}`)
	}))
	t.Cleanup(authRemote.Close)
	cfg, err := config.LoadFrom(func(key string) string {
		return map[string]string{"OPENAI_API_KEY": openAISecret, "ADAPTER_API_KEY": adapterSecret,
			"SUB2API_BASE_URL": authRemote.URL, "OPENAI_BASE_URL": remote.URL + "/v1"}[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := keyring.Open(keyring.Options{Path: path, InitialKeys: cfg.OpenAIAPIKeys,
		ForbiddenKeys: []string{adapterSecret}, Cooldown: cfg.OpenAIKeyCooldown})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	client := upstream.NewWithManager(cfg, manager)
	t.Cleanup(client.CloseIdleConnections)
	logs := new(bytes.Buffer)
	s := New(cfg, client, slog.New(slog.NewJSONHandler(logs, nil)), BuildInfo{Version: "test-admin"})
	t.Cleanup(s.adminAuth.client.CloseIdleConnections)
	return s, manager, logs, &calls
}

func TestManagementAuthenticationIsSeparateAndNeverAcceptsQueryTokens(t *testing.T) {
	s, manager, logs, calls := newManagementServer(t, "")
	for _, path := range []string{"/admin/api/state", "/admin/api/keys", "/admin/api/keys/key_1"} {
		for _, secret := range []string{"", "wrong", adapterSecret, openAISecret} {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, managementRequest("GET", path+"?token="+adminSecret+"&user_id=1", "", secret))
			if w.Code != 401 || errorCode(t, w) != "invalid_sub2api_token" {
				t.Fatal("management accepted another credential or a query token")
			}
		}
	}
	r := managementRequest("GET", "/admin/api/state", "", adminSecret)
	r.Header.Add("Authorization", "Bearer "+adminSecret)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("management accepted duplicate authorization headers")
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(requestBody(t), adminSecret))
	if w.Code != 401 || calls.Load() != 0 || manager.Snapshot().Totals.Requests != 0 {
		t.Fatal("management credential authenticated an audit or unauthorized requests changed statistics")
	}
	for _, private := range []string{adminSecret, adapterSecret, openAISecret} {
		if strings.Contains(logs.String(), private) {
			t.Fatal("authentication failure logged a credential")
		}
	}
}

func TestManagementAssetsAndSubpathRedirects(t *testing.T) {
	s, _, _, calls := newManagementServer(t, "")
	for _, path := range []string{"/admin/", "/admin/app.js", "/admin/styles.css"} {
		for _, method := range []string{"GET", "HEAD"} {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, managementRequest(method, path, "", ""))
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("asset route %s %s: status=%d", method, path, w.Code)
			}
			if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'self'") || w.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
				t.Fatal("asset did not constrain embedding to the same origin")
			}
			if method == "HEAD" && w.Body.Len() != 0 {
				t.Fatal("HEAD sent asset contents")
			}
		}
	}
	for _, tc := range []struct{ path, location string }{
		{"/admin", "admin/"},
		{"/admin?token=private-sub2-token&theme=dark", "admin/?theme=dark&token=private-sub2-token"},
		{"/admin?token=private-sub2-token&theme=unsupported&user_id=1&src_url=private", "admin/?token=private-sub2-token"},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, managementRequest("GET", tc.path, "", ""))
		if w.Code != 303 || w.Header().Get("Location") != tc.location || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("unsafe or prefix-breaking redirect: status=%d location=%q", w.Code, w.Header().Get("Location"))
		}
	}
	for _, path := range []string{
		"/admin/?token=private-sub2-token&user_id=1&theme=dark&src_url=private",
		"/admin/?token=first&token=second",
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, managementRequest("GET", path, "", ""))
		if w.Code != 200 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "private-sub2-token") {
			t.Fatal("bootstrap token was removed before JavaScript or rendered into HTML")
		}
	}
	for _, query := range []string{"token=first&token=second", "theme=dark&theme=light", "token=", "token=has+space", "token=%0A", "token=" + strings.Repeat("a", maxSub2TokenBytes+1)} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, managementRequest("GET", "/admin?"+query, "", ""))
		if w.Code != 400 || errorCode(t, w) != "invalid_sso_parameters" || w.Header().Get("Location") != "" {
			t.Fatal("redirect accepted ambiguous or invalid bootstrap parameters")
		}
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, managementRequest("GET", "/admin/../.env", "", ""))
	if w.Code != 404 || calls.Load() != 0 {
		t.Fatal("management served a non-asset or contacted upstream")
	}
	s.cfg.Sub2APIBaseURL = ""
	for _, path := range []string{"/admin/", "/admin/app.js", "/admin/api/state"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, managementRequest("GET", path, "", adminSecret))
		if w.Code != 404 {
			t.Fatal("disabled management remained accessible")
		}
	}
}

func TestManagementCRUDPersistenceAndMetadataOnlyStatistics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "state.json")
	s, manager, logs, calls := newManagementServer(t, path)
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, managementRequest(method, path, body, adminSecret))
		if w.Code != want {
			t.Fatalf("%s %s: got %d wanted %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	w := request("POST", "/admin/api/keys", `{"name":"备用项目","key":"test-new-managed-upstream-secret"}`, 201)
	var added keyring.KeyView
	if err := json.Unmarshal(w.Body.Bytes(), &added); err != nil || added.ID != "key_2" || !added.Enabled {
		t.Fatal("invalid added key metadata")
	}
	request("PATCH", "/admin/api/keys/key_1", `{"enabled":false}`, 200)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(requestBody(t), adapterSecret))
	if w.Code != 200 || calls.Load() != 1 {
		t.Fatal("managed key was not used for an audit")
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(`{"state":`, adapterSecret))
	if w.Code != 400 || calls.Load() != 1 {
		t.Fatal("invalid audit reached upstream")
	}
	state := request("GET", "/admin/api/state", "", 200)
	var snapshot struct {
		keyring.Snapshot
		Version, Model string
	}
	if err := json.Unmarshal(state.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != "test-admin" || snapshot.Model != "gpt-6-luna" || snapshot.Totals.Requests != 2 || snapshot.Totals.Successes != 1 || snapshot.Totals.Failures != 1 || snapshot.Totals.InputTokens != 42 || len(snapshot.Recent) != 2 || snapshot.ActiveKeyID != "key_2" {
		t.Fatal("management snapshot lost actual audit statistics")
	}
	for _, private := range []string{adminSecret, adapterSecret, openAISecret, "test-new-managed-upstream-secret", auditText, auditRule} {
		if strings.Contains(state.Body.String(), private) || strings.Contains(logs.String(), private) {
			t.Fatal("management snapshot or logs exposed credentials or audit text")
		}
	}
	request("PATCH", "/admin/api/keys/key_2", `{"name":"第二项目","enabled":false}`, 200)
	request("DELETE", "/admin/api/keys/key_1", "", 204)
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := keyring.Open(keyring.Options{Path: path, InitialKeys: []string{openAISecret}, ForbiddenKeys: []string{adapterSecret}})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after := reopened.Snapshot()
	if len(after.Keys) != 1 || after.Keys[0].ID != "key_2" || after.Keys[0].Name != "第二项目" || after.Keys[0].Enabled || after.Totals.Requests != 2 {
		t.Fatal("restart lost management changes or restored a deleted environment key")
	}
}

func TestManagementRejectsMalformedOrAmbiguousMutations(t *testing.T) {
	s, manager, _, _ := newManagementServer(t, "")
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/admin/api/keys", `{"key":"fresh-key","extra":true}`, 400},
		{"POST", "/admin/api/keys", `{"key":"first","key":"second"}`, 400},
		{"POST", "/admin/api/keys", `{"key":"first","Key":"second"}`, 400},
		{"POST", "/admin/api/keys", `null`, 400},
		{"POST", "/admin/api/keys", `{"key":"fresh-key"} {}`, 400},
		{"POST", "/admin/api/keys", `{"key":"` + adminSecret + `"}`, 400},
		{"POST", "/admin/api/keys", `{"key":"fresh-key","name":"` + adminSecret + `"}`, 400},
		{"POST", "/admin/api/keys", `{"key":"` + openAISecret + `"}`, 409},
		{"POST", "/admin/api/keys", `{"key":"bad whitespace"}`, 400},
		{"POST", "/admin/api/keys", `{"key":"fresh-key","name":"\ud800"}`, 400},
		{"POST", "/admin/api/keys", strings.Repeat(" ", adminBodyLimit+1), 413},
		{"PATCH", "/admin/api/keys/key_1", `{}`, 400},
		{"PATCH", "/admin/api/keys/key_1", `{"enabled":false,"enabled":true}`, 400},
		{"PATCH", "/admin/api/keys/key_1", `{"enabled":false,"Enabled":true}`, 400},
		{"PATCH", "/admin/api/keys/key_1", `{"name":"New name","enabled":null}`, 400},
		{"PATCH", "/admin/api/keys/key_1", `{"enabled":"false"}`, 400},
		{"PATCH", "/admin/api/keys/key_1", `{"name":"` + adminSecret + `"}`, 400},
		{"PATCH", "/admin/api/keys/key_999", `{"enabled":false}`, 404},
		{"GET", "/admin/api/keys/key_1", "", 405},
		{"POST", "/admin/api/state", `{}`, 405},
		{"DELETE", "/admin/api/keys/key_1/", "", 404},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, managementRequest(tc.method, tc.path, tc.body, adminSecret))
		if w.Code != tc.status {
			t.Fatalf("%s %s: got %d wanted %d", tc.method, tc.path, w.Code, tc.status)
		}
		_ = errorCode(t, w)
	}
	r := managementRequest("POST", "/admin/api/keys", `{"key":"fresh-key"}`, adminSecret)
	r.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 415 || len(manager.Snapshot().Keys) != 1 || !manager.Snapshot().Keys[0].Enabled {
		t.Fatal("rejected mutations changed the key pool")
	}
}

func TestManagementReportsStorageFailureWithoutApplyingChange(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "data")
	s, manager, _, _ := newManagementServer(t, filepath.Join(directory, "state.json"))
	if err := os.Rename(directory, directory+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directory, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, managementRequest("POST", "/admin/api/keys", `{"name":"备用","key":"never-saved-secret"}`, adminSecret))
	if w.Code != 503 || errorCode(t, w) != "persistence_failed" || len(manager.Snapshot().Keys) != 1 || manager.Snapshot().Persistence.Healthy {
		t.Fatal("failed storage mutation was reported as successful or changed the pool")
	}
}
