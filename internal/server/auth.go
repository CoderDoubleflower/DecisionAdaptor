package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
)

const (
	maxSub2TokenBytes        = 8192
	maxSub2AuthResponseBytes = 256 << 10 // /auth/me can include a base64-encoded inline avatar.
	maxSub2UserAgentBytes    = 512
)

// managementAuthError contains fixed public messages. A token, an upstream
// response body, or a transport error must never be used to construct one.
type managementAuthError struct {
	status  int
	code    string
	message string
}

func invalidSub2Token() *managementAuthError {
	return &managementAuthError{http.StatusUnauthorized, "invalid_sub2api_token", "A valid Sub2API administrator session is required"}
}

func sub2AuthUnavailable() *managementAuthError {
	return &managementAuthError{http.StatusServiceUnavailable, "sub2api_auth_unavailable", "Could not verify the Sub2API session"}
}

type sub2Authenticator struct {
	client         *http.Client
	endpoint       string
	trustedProxies []netip.Prefix
	adapterHash    [sha256.Size]byte
}

func newSub2Authenticator(cfg config.Config) *sub2Authenticator {
	timeout := cfg.Sub2APIAuthTimeout
	if timeout <= 0 {
		timeout = config.DefaultSub2APIAuthTimeout
	}
	transport := &http.Transport{
		// Browser identity verification must not use the OpenAI proxy settings.
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           32,
		MaxIdleConnsPerHost:    16,
		MaxConnsPerHost:        32,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: 32 << 10,
	}
	return &sub2Authenticator{
		client: &http.Client{Transport: transport, Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		endpoint:       strings.TrimRight(cfg.Sub2APIBaseURL, "/") + "/api/v1/auth/me",
		trustedProxies: append([]netip.Prefix(nil), cfg.Sub2APITrustedProxies...),
		adapterHash:    sha256.Sum256([]byte(cfg.AdapterAPIKey)),
	}
}

func validSub2Token(token string) bool {
	if len(token) == 0 || len(token) > maxSub2TokenBytes {
		return false
	}
	for _, char := range []byte(token) {
		if char < '!' || char > '~' {
			return false
		}
	}
	return true
}

func managementBearer(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !validSub2Token(token) {
		return "", false
	}
	return token, true
}

// authorize validates every management API request online. There is deliberately
// no success cache: token revocation and role changes apply to the next request.
func (a *sub2Authenticator) authorize(r *http.Request) (string, *managementAuthError) {
	token, ok := managementBearer(r)
	if !ok {
		return "", invalidSub2Token()
	}
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(got[:], a.adapterHash[:]) == 1 {
		return "", invalidSub2Token()
	}
	clientIP := a.clientIP(r)
	if clientIP == "" {
		return "", sub2AuthUnavailable()
	}
	if sub2BindingMismatch(token, clientIP, r.UserAgent()) {
		return "", &managementAuthError{http.StatusUnauthorized, "sub2api_context_mismatch", "The Sub2API session does not match this browser context; reopen the page from Sub2API"}
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, a.endpoint, nil)
	if err != nil {
		return "", sub2AuthUnavailable()
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	// An explicitly empty value also prevents Go's default User-Agent from
	// changing the binding context of a browser that sent no User-Agent.
	request.Header.Set("User-Agent", r.UserAgent())
	for _, name := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"} {
		request.Header.Set(name, clientIP)
	}
	response, err := a.client.Do(request)
	if err != nil {
		return "", sub2AuthUnavailable()
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return "", invalidSub2Token()
	case http.StatusForbidden:
		return "", &managementAuthError{http.StatusForbidden, "sub2api_admin_required", "An active Sub2API administrator account is required"}
	case http.StatusOK:
		// Only the success envelope is parsed, and it is never returned or logged.
	default:
		return "", sub2AuthUnavailable()
	}
	if response.ContentLength > maxSub2AuthResponseBytes {
		return "", sub2AuthUnavailable()
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSub2AuthResponseBytes+1))
	if err != nil || len(data) > maxSub2AuthResponseBytes {
		return "", sub2AuthUnavailable()
	}
	if failure := validateSub2Identity(data); failure != nil {
		return "", failure
	}
	return token, nil
}

func validateSub2Identity(data []byte) *managementAuthError {
	if bridge.ValidateJSONDocument(data) != nil {
		return sub2AuthUnavailable()
	}
	// Exact map keys avoid encoding/json's case-insensitive struct field matching.
	var envelope, identity map[string]json.RawMessage
	var code *int
	var id *int64
	var role, status *string
	if json.Unmarshal(data, &envelope) != nil || envelope == nil ||
		json.Unmarshal(envelope["code"], &code) != nil || code == nil || *code != 0 ||
		json.Unmarshal(envelope["data"], &identity) != nil || identity == nil ||
		json.Unmarshal(identity["id"], &id) != nil || id == nil ||
		json.Unmarshal(identity["role"], &role) != nil || role == nil ||
		json.Unmarshal(identity["status"], &status) != nil || status == nil {
		return sub2AuthUnavailable()
	}
	if *id <= 0 || *role != "admin" || *status != "active" {
		return &managementAuthError{http.StatusForbidden, "sub2api_admin_required", "An active Sub2API administrator account is required"}
	}
	return nil
}

// sub2BindingMismatch only denies an obvious mismatch before contacting Sub2API,
// whose binding check can revoke a session family. Unverified JWT claims never
// authorize a request: even a matching bnd still requires successful /auth/me.
func sub2BindingMismatch(token, clientIP, userAgent string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || bridge.ValidateJSONDocument(payload) != nil {
		return false
	}
	var claims map[string]json.RawMessage
	var binding string
	if json.Unmarshal(payload, &claims) != nil || claims == nil || json.Unmarshal(claims["bnd"], &binding) != nil || binding == "" {
		return false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(clientIP) + "\n" + sub2BindingUserAgent(userAgent)))
	expected := hex.EncodeToString(sum[:16])
	return subtle.ConstantTimeCompare([]byte(binding), []byte(expected)) != 1
}

// Mirror Sub2API's SessionBindingContext normalization and SessionBinding.Hash
// for the local comparison only. Truncation can expose trailing whitespace.
func sub2BindingUserAgent(value string) string {
	value = strings.TrimSpace(strings.ToValidUTF8(value, ""))
	if len(value) <= maxSub2UserAgentBytes {
		return value
	}
	end := maxSub2UserAgentBytes
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return strings.TrimSpace(value[:end])
}

// These are Sub2API's selection ranges, not a general Internet-routability test.
// In particular, its forwarded-IP selection does not exclude link-local IPs.
var sub2PrivateIPRanges = [...]netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
}

func normalizeClientIP(value string) netip.Addr {
	value = strings.TrimSpace(value)
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	ip := net.ParseIP(value)
	if ip == nil {
		return netip.Addr{}
	}
	address, _ := netip.AddrFromSlice(ip)
	return address.Unmap()
}

func sub2PrivateIP(ip netip.Addr) bool {
	for _, prefix := range sub2PrivateIPRanges {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (a *sub2Authenticator) clientIP(r *http.Request) string {
	remote := normalizeClientIP(r.RemoteAddr)
	if !remote.IsValid() {
		return ""
	}
	trusted := false
	for _, prefix := range a.trustedProxies {
		if prefix.Contains(remote) {
			trusted = true
			break
		}
	}
	if !trusted {
		return remote.String()
	}
	var fallback netip.Addr
	consider := func(raw string) netip.Addr {
		ip := normalizeClientIP(raw)
		if !ip.IsValid() {
			return netip.Addr{}
		}
		if !sub2PrivateIP(ip) {
			return ip
		}
		if !fallback.IsValid() {
			fallback = ip
		}
		return netip.Addr{}
	}
	for _, header := range []string{"CF-Connecting-IP", "X-Real-IP"} {
		if ip := consider(r.Header.Get(header)); ip.IsValid() {
			return ip.String()
		}
	}
	for _, candidate := range strings.Split(r.Header.Get("X-Forwarded-For"), ",") {
		if ip := consider(candidate); ip.IsValid() {
			return ip.String()
		}
	}
	if fallback.IsValid() {
		return fallback.String()
	}
	return remote.String()
}
