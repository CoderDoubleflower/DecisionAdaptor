package server

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
)

const activeAdminIdentity = `{"code":0,"message":"success","data":{"id":7,"role":"admin","status":"active","email":"private@example.invalid"}}`

type authRoundTripper func(*http.Request) (*http.Response, error)

func (f authRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testSub2Authenticator(t *testing.T, handler http.HandlerFunc, edit func(*config.Config)) *sub2Authenticator {
	t.Helper()
	remote := httptest.NewServer(handler)
	t.Cleanup(remote.Close)
	cfg := config.Config{AdapterAPIKey: adapterSecret, Sub2APIBaseURL: remote.URL,
		Sub2APIAuthTimeout:    2 * time.Second,
		Sub2APITrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.0/8")}}
	if edit != nil {
		edit(&cfg)
	}
	auth := newSub2Authenticator(cfg)
	t.Cleanup(auth.client.CloseIdleConnections)
	return auth
}

func sub2AuthRequest() *http.Request {
	r := managementRequest("POST", "/admin/api/keys?user_id=999&role=admin", `{"key":"test-key"}`, adminSecret)
	r.RemoteAddr = "10.1.2.3:12345"
	r.Header.Set("CF-Connecting-IP", "10.8.7.6")
	r.Header.Set("X-Real-IP", "203.0.113.42:443")
	r.Header.Set("X-Forwarded-For", "8.8.8.8, 10.1.2.3")
	r.Header.Set("User-Agent", "Fixture Browser")
	return r
}

func TestSub2AuthenticationForwardsOnlyIdentityContextAndNeverCaches(t *testing.T) {
	var calls atomic.Int32
	auth := testSub2Authenticator(t, func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/sub2/api/v1/auth/me" || r.URL.RawQuery != "" {
			t.Error("SSO verification changed its fixed method or endpoint")
		}
		if r.Header.Get("Authorization") != "Bearer "+adminSecret || r.UserAgent() != "Fixture Browser" {
			t.Error("SSO verification lost the current token or browser User-Agent")
		}
		for _, name := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"} {
			if r.Header.Get(name) != "203.0.113.42" {
				t.Errorf("%s did not contain the canonical browser IP", name)
			}
		}
		for _, name := range []string{"Cookie", "X-API-Key", "Forwarded", "X-Caller-Secret", "Origin", "Referer"} {
			if r.Header.Get(name) != "" {
				t.Errorf("forwarded unrelated caller header %s", name)
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) != 0 {
			t.Error("management mutation body reached identity verification")
		}
		switch call {
		case 2:
			_, _ = io.WriteString(w, `{"code":0,"data":{"id":7,"role":"user","status":"active"}}`)
		case 3:
			w.WriteHeader(401)
			_, _ = io.WriteString(w, "private revoked session information")
		default:
			_, _ = io.WriteString(w, activeAdminIdentity)
		}
	}, func(cfg *config.Config) { cfg.Sub2APIBaseURL += "/sub2/" })
	for _, want := range []int{200, 403, 401, 200} {
		r := sub2AuthRequest()
		for _, name := range []string{"Cookie", "X-API-Key", "Forwarded", "X-Caller-Secret", "Origin", "Referer"} {
			r.Header.Set(name, "private-caller-value")
		}
		token, failure := auth.authorize(r)
		if want == 200 {
			if failure != nil || token != adminSecret {
				t.Fatalf("valid admin rejected: %+v", failure)
			}
		} else if failure == nil || failure.status != want || token != "" {
			t.Fatalf("role change or revocation was not immediate: %+v", failure)
		}
	}
	if calls.Load() != 4 {
		t.Fatal("a management request bypassed fresh Sub2API validation")
	}
}

func TestSub2AuthenticationStrictSuccessEnvelopeAndFixedFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       int
		code       string
	}{
		{"active admin", activeAdminIdentity, 200, 200, ""},
		{"ordinary user", `{"code":0,"data":{"id":1,"role":"user","status":"active"}}`, 200, 403, "sub2api_admin_required"},
		{"disabled admin", `{"code":0,"data":{"id":1,"role":"admin","status":"disabled"}}`, 200, 403, "sub2api_admin_required"},
		{"invalid ID", `{"code":0,"data":{"id":0,"role":"admin","status":"active"}}`, 200, 403, "sub2api_admin_required"},
		{"wrong role case", `{"code":0,"data":{"id":1,"role":"Admin","status":"active"}}`, 200, 403, "sub2api_admin_required"},
		{"missing code", `{"data":{"id":1,"role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"wrong code", `{"code":1,"data":{"id":1,"role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"string code", `{"code":"0","data":{"id":1,"role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"null code", `{"code":null,"data":{"id":1,"role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"case folded member", `{"Code":0,"data":{"id":1,"role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"no identity", `{"code":0,"data":null}`, 200, 503, "sub2api_auth_unavailable"},
		{"partial identity", `{"code":0,"data":{"id":1,"role":"admin"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"null role", `{"code":0,"data":{"id":1,"role":null,"status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"string ID", `{"code":0,"data":{"id":"1","role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"ambiguous role", `{"code":0,"data":{"id":1,"role":"user","role":"admin","status":"active"}}`, 200, 503, "sub2api_auth_unavailable"},
		{"trailing document", activeAdminIdentity + `{}`, 200, 503, "sub2api_auth_unavailable"},
		{"invalid UTF8", activeAdminIdentity + string([]byte{0xff}), 200, 503, "sub2api_auth_unavailable"},
		{"at size limit", activeAdminIdentity + strings.Repeat(" ", (256<<10)-len(activeAdminIdentity)), 200, 200, ""},
		{"too large", activeAdminIdentity + strings.Repeat(" ", (256<<10)+1-len(activeAdminIdentity)), 200, 503, "sub2api_auth_unavailable"},
		{"unauthorized", adminSecret, 401, 401, "invalid_sub2api_token"},
		{"forbidden", adminSecret, 403, 403, "sub2api_admin_required"},
		{"rate limited", adminSecret, 429, 503, "sub2api_auth_unavailable"},
		{"unavailable", adminSecret, 503, 503, "sub2api_auth_unavailable"},
		{"unexpected success status", activeAdminIdentity, 201, 503, "sub2api_auth_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := testSub2Authenticator(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, nil)
			token, failure := auth.authorize(sub2AuthRequest())
			if tc.want == 200 {
				if failure != nil || token != adminSecret {
					t.Fatalf("valid envelope rejected: %+v", failure)
				}
				return
			}
			if failure == nil || failure.status != tc.want || failure.code != tc.code || token != "" || strings.Contains(failure.message, adminSecret) {
				t.Fatalf("unexpected authentication result: %+v", failure)
			}
		})
	}
}

func TestSub2AuthenticationNeverFollowsRedirectOrEnvironmentProxy(t *testing.T) {
	var targetCalls, proxyCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetCalls.Add(1) }))
	t.Cleanup(target.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxyCalls.Add(1) }))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	auth := testSub2Authenticator(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL+"/collect-token")
		w.WriteHeader(302)
	}, nil)
	_, failure := auth.authorize(sub2AuthRequest())
	transport := auth.client.Transport.(*http.Transport)
	if failure == nil || failure.status != 503 || targetCalls.Load() != 0 || proxyCalls.Load() != 0 || transport.Proxy != nil {
		t.Fatal("identity validation followed a redirect or reused an environment proxy")
	}
}

type unreadAuthBody struct{ reads, closes int }

func (b *unreadAuthBody) Read([]byte) (int, error) { b.reads++; return 0, errors.New(adminSecret) }
func (b *unreadAuthBody) Close() error             { b.closes++; return nil }

func TestSub2AuthenticationDoesNotReadErrorBodies(t *testing.T) {
	auth := newSub2Authenticator(config.Config{})
	body := new(unreadAuthBody)
	auth.client.Transport = authRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Header: make(http.Header), Body: body}, nil
	})
	_, failure := auth.authorize(sub2AuthRequest())
	if failure == nil || failure.code != "invalid_sub2api_token" || body.reads != 0 || body.closes != 1 || strings.Contains(failure.message, adminSecret) {
		t.Fatal("authentication failure read or exposed its upstream body")
	}
}

func TestSub2AuthenticationTimeoutAndRequestCancellation(t *testing.T) {
	for _, parentDeadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "client timeout", true: "caller context"}[parentDeadline], func(t *testing.T) {
			auth := testSub2Authenticator(t, func(_ http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}, func(cfg *config.Config) {
				if !parentDeadline {
					cfg.Sub2APIAuthTimeout = 20 * time.Millisecond
				}
			})
			r := sub2AuthRequest()
			if parentDeadline {
				ctx, cancel := context.WithTimeout(r.Context(), 20*time.Millisecond)
				defer cancel()
				r = r.WithContext(ctx)
			}
			if _, failure := auth.authorize(r); failure == nil || failure.code != "sub2api_auth_unavailable" {
				t.Fatal("identity timeout or caller cancellation did not fail closed")
			}
		})
	}
}

func TestSub2AuthenticationRejectsInvalidHeadersWithoutVerification(t *testing.T) {
	var calls atomic.Int32
	auth := newSub2Authenticator(config.Config{AdapterAPIKey: adapterSecret})
	auth.client.Transport = authRoundTripper(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(activeAdminIdentity))}, nil
	})
	for _, values := range [][]string{
		nil, {""}, {"Basic " + adminSecret}, {"Bearer"}, {"Bearer "},
		{"Bearer  " + adminSecret}, {"Bearer " + adminSecret + " "},
		{"Bearer invalid\tvalue"}, {"Bearer 中文"}, {"Bearer " + strings.Repeat("a", 8193)},
		{"Bearer " + adminSecret, "Bearer " + adminSecret}, {"Bearer " + adapterSecret},
	} {
		r := sub2AuthRequest()
		r.Header["Authorization"] = values
		if _, failure := auth.authorize(r); failure == nil || failure.code != "invalid_sub2api_token" {
			t.Fatal("malformed authorization or the adapter key was not rejected locally")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid headers or the audit credential reached Sub2API")
	}
}

func TestSub2ClientIPTrustAndSelection(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("127.0.0.0/8")}
	for _, tc := range []struct {
		name, remote, cf, real, forwarded, want string
		noTrust                                 bool
	}{
		{"untrusted source", "203.0.113.1:99", "8.8.8.8", "1.1.1.1", "9.9.9.9", "203.0.113.1", false},
		{"none", "10.0.0.1:99", "8.8.8.8", "1.1.1.1", "9.9.9.9", "10.0.0.1", true},
		{"CF precedence", "10.0.0.1:99", "8.8.8.8", "1.1.1.1", "9.9.9.9", "8.8.8.8", false},
		{"public real over private CF", "10.0.0.1:99", "10.9.9.9", "1.1.1.1", "9.9.9.9", "1.1.1.1", false},
		{"public XFF over private single headers", "10.0.0.1:99", "10.9.9.9", "192.168.1.2", "invalid, 172.16.0.2, 9.9.9.9, 8.8.8.8", "9.9.9.9", false},
		{"all private keeps CF", "10.0.0.1:99", "10.9.9.9", "192.168.1.2", "172.16.0.2", "10.9.9.9", false},
		{"all private keeps real", "10.0.0.1:99", "invalid", "192.168.1.2", "172.16.0.2", "192.168.1.2", false},
		{"all private first XFF", "10.0.0.1:99", "", "", "invalid, 172.16.0.2, 10.2.3.4", "172.16.0.2", false},
		{"single header lists invalid", "10.0.0.1:99", "8.8.8.8, 1.1.1.1", "9.9.9.9", "", "9.9.9.9", false},
		{"IPv4 host port", "10.0.0.1:99", " 8.8.8.8:443 ", "", "", "8.8.8.8", false},
		{"IPv6 host port", "[fc00::1]:99", "[2001:db8::2]:443", "", "", "2001:db8::2", false},
		{"mapped IPv6", "[::ffff:10.0.0.1]:99", "::ffff:8.8.8.8", "", "", "8.8.8.8", false},
		{"IPv4 link local matches Sub2", "10.0.0.1:99", "169.254.1.2", "1.1.1.1", "", "169.254.1.2", false},
		{"IPv6 link local matches Sub2", "10.0.0.1:99", "fe80::2", "1.1.1.1", "", "fe80::2", false},
		{"invalid forwarded fallback", "127.0.0.1:99", "bad", "bad", "bad, bad", "127.0.0.1", false},
		{"invalid source", "not-an-address", "8.8.8.8", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &sub2Authenticator{trustedProxies: trusted}
			if tc.noTrust {
				auth.trustedProxies = nil
			}
			r := sub2AuthRequest()
			r.RemoteAddr = tc.remote
			r.Header.Set("CF-Connecting-IP", tc.cf)
			r.Header.Set("X-Real-IP", tc.real)
			r.Header.Set("X-Forwarded-For", tc.forwarded)
			if got := auth.clientIP(r); got != tc.want {
				t.Fatalf("got %q, wanted %q", got, tc.want)
			}
		})
	}
}

func fakeClaimsToken(payload string) string {
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".invalid-test-signature"
}

func TestSub2BindingPrecheckOnlyDeniesAndNeverAuthorizesClaims(t *testing.T) {
	var calls atomic.Int32
	auth := testSub2Authenticator(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(401) // Correct-looking claims cannot establish authenticity.
	}, nil)
	for _, tc := range []struct {
		name, payload, ua string
		localReject       bool
	}{
		{"matching forged admin", `{"role":"admin","sid":"session","bnd":"944a98c2ceb41c6a4ace5dbe7255a334"}`, "Fixture Browser", false},
		{"trimmed UA", `{"bnd":"944a98c2ceb41c6a4ace5dbe7255a334"}`, "  Fixture Browser  ", false},
		{"invalid UTF-8 removed", `{"bnd":"944a98c2ceb41c6a4ace5dbe7255a334"}`, "Fixture \xffBrowser", false},
		{"trim before byte limit", `{"bnd":"18eb795318dde001c47f8b44f936ffb4"}`, "  " + strings.Repeat("a", 509) + "花tail", false},
		{"split rune dropped", `{"bnd":"a305c36ec8796c638e8cfd96becdc9d4"}`, strings.Repeat("a", 510) + "花tail", false},
		{"trim after byte limit", `{"bnd":"a305c36ec8796c638e8cfd96becdc9d4"}`, strings.Repeat("a", 510) + "  tail", false},
		{"last bound byte differs", `{"bnd":"654d24386fcfe21c4cc7e5d42c1a2496"}`, strings.Repeat("a", 511) + "btail", true},
		{"other UA", `{"bnd":"944a98c2ceb41c6a4ace5dbe7255a334"}`, "Different Browser", true},
		{"other IP without SID", `{"bnd":"40d9adaae4947b0c97dc4a5a3bbb2826"}`, "Fixture Browser", true},
		{"unbound", `{"role":"admin","bnd":""}`, "Fixture Browser", false},
		{"no binding", `{"role":"admin"}`, "Fixture Browser", false},
		{"invalid payload", `{`, "Fixture Browser", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			r := sub2AuthRequest()
			r.Header.Set("User-Agent", tc.ua)
			r.Header.Set("Authorization", "Bearer "+fakeClaimsToken(tc.payload))
			token, failure := auth.authorize(r)
			if failure == nil || failure.status != 401 || token != "" {
				t.Fatal("unverified claims authorized a management request")
			}
			if tc.localReject {
				if failure.code != "sub2api_context_mismatch" || calls.Load() != before {
					t.Fatal("an obvious binding mismatch reached Sub2API and could revoke its session")
				}
			} else if failure.code != "invalid_sub2api_token" || calls.Load() != before+1 {
				t.Fatal("matching or absent binding skipped online authentication")
			}
		})
	}
}

func TestSub2AuthenticationLongUserAgentAndInlineAvatar(t *testing.T) {
	ua := strings.Repeat("a", 512) + " browser extension"
	bearer := fakeClaimsToken(`{"bnd":"654d24386fcfe21c4cc7e5d42c1a2496"}`)
	auth := testSub2Authenticator(t, func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != ua {
			t.Error("local binding normalization changed the forwarded User-Agent")
		}
		avatar := base64.StdEncoding.EncodeToString(make([]byte, 100<<10))
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":7,"role":"admin","status":"active","avatar_url":"data:image/png;base64,`+avatar+`"}}`)
	}, nil)
	r := sub2AuthRequest()
	r.Header.Set("User-Agent", ua)
	r.Header.Set("Authorization", "Bearer "+bearer)
	if token, failure := auth.authorize(r); failure != nil || token != bearer {
		t.Fatalf("valid bound admin rejected: %+v", failure)
	}
}

func TestSub2AuthenticationPreservesEmptyUserAgent(t *testing.T) {
	auth := testSub2Authenticator(t, func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "" {
			t.Error("an absent browser User-Agent became Go's default User-Agent")
		}
		_, _ = io.WriteString(w, activeAdminIdentity)
	}, nil)
	r := sub2AuthRequest()
	r.Header.Del("User-Agent")
	if _, failure := auth.authorize(r); failure != nil {
		t.Fatalf("empty User-Agent verification failed: %+v", failure)
	}
}

func TestSub2AuthenticationConcurrentRequestsStillVerifyIndividually(t *testing.T) {
	var calls atomic.Int32
	auth := testSub2Authenticator(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, activeAdminIdentity)
	}, nil)
	const count = 40
	var workers sync.WaitGroup
	for range count {
		workers.Go(func() {
			if _, failure := auth.authorize(sub2AuthRequest()); failure != nil {
				t.Errorf("concurrent identity request failed: %+v", failure)
			}
		})
	}
	workers.Wait()
	if calls.Load() != count {
		t.Fatal("concurrent requests reused authentication results")
	}
}

func TestManagementAuthenticationFailuresNeverCallOpenAIOrRecordAudit(t *testing.T) {
	s, manager, logs, decisions := newManagementServer(t, "")
	for _, status := range []int{401, 403, 503} {
		s.adminAuth.client.Transport = authRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(adminSecret))}, nil
		})
		for _, method := range []string{"GET", "POST", "PATCH", "DELETE"} {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, managementRequest(method, "/admin/api/keys/key_1", `{"enabled":false}`, adminSecret))
			if w.Code != status || strings.Contains(w.Body.String(), adminSecret) {
				t.Fatal("failed authentication executed management or leaked a token")
			}
		}
	}
	if decisions.Load() != 0 || manager.Snapshot().Totals.Requests != 0 || !manager.Snapshot().Keys[0].Enabled || strings.Contains(logs.String(), adminSecret) {
		t.Fatal("management authentication failure affected audit state or logs")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, auditRequest(requestBody(t), adapterSecret))
	if w.Code != 200 || decisions.Load() != 1 {
		t.Fatal("Sub2API authentication availability affected the separately authenticated audit API")
	}
}
