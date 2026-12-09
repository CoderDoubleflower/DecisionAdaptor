// Package config loads and validates process configuration without logging
// secrets or silently changing the selected upstream model.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	DefaultListenAddr            = ":8080"
	DefaultOpenAIBaseURL         = "https://api.openai.com/v1"
	DefaultOpenAIModel           = "gpt-6-luna"
	DefaultTimeout               = 8 * time.Second
	DefaultMaxRequestBytes       = 4 << 20
	DefaultMaxResponseBytes      = 1 << 20
	DefaultMaxConcurrentRequests = 64
	// Bounds reject accidental units, integer overflow, and impractical limits.
	MaxTimeoutMS          = 300000
	MaxBodyBytes          = 64 << 20
	MaxConcurrentRequests = 4096
)

// Config holds settings used by the server and its shared upstream client.
// It contains secrets and must never be logged or formatted as a whole.
type Config struct {
	ListenAddr            string
	OpenAIBaseURL         string
	OpenAIAPIKey          string
	OpenAIModel           string
	AdapterAPIKey         string
	Timeout               time.Duration
	MaxRequestBytes       int64
	MaxResponseBytes      int64
	MaxConcurrentRequests int
	LogLevel              slog.Level
	LogFormat             string
}

// Load reads environment variables once during startup. The HTTP transport
// should use http.ProxyFromEnvironment for Go's standard proxy behavior.
func Load() (Config, error) {
	return LoadFrom(os.Getenv)
}

// LoadFrom is Load with an injected environment accessor. Errors identify the
// invalid setting, but never include its value or a URL containing credentials.
func LoadFrom(getenv func(string) string) (Config, error) {
	var cfg Config
	if getenv == nil {
		return cfg, fmt.Errorf("environment accessor is required")
	}
	value := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	cfg.ListenAddr = value("LISTEN_ADDR", DefaultListenAddr)
	if err := validateListenAddr(cfg.ListenAddr); err != nil {
		return Config{}, err
	}
	var err error
	cfg.OpenAIBaseURL, err = validateBaseURL(value("OPENAI_BASE_URL", DefaultOpenAIBaseURL))
	if err != nil {
		return Config{}, err
	}
	cfg.OpenAIAPIKey = getenv("OPENAI_API_KEY")
	if err := validateKey("OPENAI_API_KEY", cfg.OpenAIAPIKey); err != nil {
		return Config{}, err
	}
	cfg.AdapterAPIKey = getenv("ADAPTER_API_KEY")
	if err := validateKey("ADAPTER_API_KEY", cfg.AdapterAPIKey); err != nil {
		return Config{}, err
	}
	if cfg.OpenAIAPIKey == cfg.AdapterAPIKey {
		return Config{}, fmt.Errorf("OPENAI_API_KEY and ADAPTER_API_KEY must be different")
	}
	cfg.OpenAIModel = value("OPENAI_MODEL", DefaultOpenAIModel)
	if !printableToken(cfg.OpenAIModel, 256) {
		return Config{}, fmt.Errorf("OPENAI_MODEL must be a nonempty printable ASCII token of at most 256 bytes")
	}
	timeoutMS, err := boundedInt("TIMEOUT_MS", value("TIMEOUT_MS", "8000"), 1, MaxTimeoutMS)
	if err != nil {
		return Config{}, err
	}
	cfg.Timeout = time.Duration(timeoutMS) * time.Millisecond
	cfg.MaxRequestBytes, err = boundedInt("MAX_REQUEST_BYTES", value("MAX_REQUEST_BYTES", "4194304"), 1, MaxBodyBytes)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxResponseBytes, err = boundedInt("MAX_RESPONSE_BYTES", value("MAX_RESPONSE_BYTES", "1048576"), 1, MaxBodyBytes)
	if err != nil {
		return Config{}, err
	}
	concurrency, err := boundedInt("MAX_CONCURRENT_REQUESTS", value("MAX_CONCURRENT_REQUESTS", "64"), 1, MaxConcurrentRequests)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxConcurrentRequests = int(concurrency)
	switch strings.ToLower(value("LOG_LEVEL", "info")) {
	case "debug":
		cfg.LogLevel = slog.LevelDebug
	case "info":
		cfg.LogLevel = slog.LevelInfo
	case "warn":
		cfg.LogLevel = slog.LevelWarn
	case "error":
		cfg.LogLevel = slog.LevelError
	default:
		return Config{}, fmt.Errorf("LOG_LEVEL must be debug, info, warn, or error")
	}
	cfg.LogFormat = strings.ToLower(value("LOG_FORMAT", "json"))
	if cfg.LogFormat != "json" && cfg.LogFormat != "text" {
		return Config{}, fmt.Errorf("LOG_FORMAT must be json or text")
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		if proxy := proxyEnv(getenv, name); proxy != "" {
			if err := validateProxy(name, proxy); err != nil {
				return Config{}, err
			}
		}
	}
	if err := validateNoProxy(proxyEnv(getenv, "NO_PROXY")); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func boundedInt(name, raw string, min, max int64) (int64, error) {
	// Do not accept signs, spaces, or nondecimal formats for environment limits.
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
	}
	return n, nil
}

func printableToken(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for i := range value {
		if value[i] < 33 || value[i] > 126 {
			return false
		}
	}
	return true
}

func validateKey(name, value string) error {
	if !printableToken(value, 4096) {
		return fmt.Errorf("%s is required and must be a printable ASCII token of at most 4096 bytes without whitespace", name)
	}
	return nil
}

func validateListenAddr(value string) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil || (host != "" && !validHost(host)) || !validPort(port) {
		return fmt.Errorf("LISTEN_ADDR must contain a valid host and numeric port from 1 to 65535 (for example :8080)")
	}
	return nil
}

func validateBaseURL(raw string) (string, error) {
	bad := func() (string, error) {
		return "", fmt.Errorf("OPENAI_BASE_URL must be an absolute http(s) URL with a path ending in /v1, without credentials, query, or fragment")
	}
	if hasSpaceOrControl(raw) {
		return bad()
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return bad()
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Opaque != "" || u.Host == "" || !validHost(u.Hostname()) || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#") {
		return bad()
	}
	if !validURLPort(u) {
		return bad()
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/v1") || path.Clean(u.Path) != u.Path || u.RawPath != "" {
		return bad()
	}
	return u.String(), nil
}

func proxyEnv(getenv func(string) string, name string) string {
	if value := getenv(name); value != "" {
		return value
	}
	return getenv(strings.ToLower(name))
}

func validateProxy(name, raw string) error {
	bad := func() error {
		return fmt.Errorf("%s must be a valid http, https, socks5, or socks5h proxy URL or host:port", name)
	}
	if hasSpaceOrControl(raw) {
		return bad()
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return bad()
	}
	if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h" {
		return bad()
	}
	if u.Opaque != "" || !validHost(u.Hostname()) || !validURLPort(u) || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#") {
		return bad()
	}
	return nil
}

func validateNoProxy(raw string) error {
	bad := func() error {
		return fmt.Errorf("NO_PROXY must be a comma-separated list of hosts, IP addresses, CIDR ranges, or * (optional numeric ports are allowed)")
	}
	for _, c := range raw {
		if unicode.IsControl(c) {
			return bad()
		}
	}
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		if token == "" || token == "*" {
			continue
		}
		if _, err := netip.ParsePrefix(token); err == nil {
			continue
		}
		if _, err := netip.ParseAddr(token); err == nil {
			continue
		}
		if strings.HasPrefix(token, "[") && strings.HasSuffix(token, "]") {
			if _, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(token, "["), "]")); err == nil {
				continue
			}
		}
		host := token
		if strings.Contains(token, ":") {
			var port string
			var err error
			host, port, err = net.SplitHostPort(token)
			if err != nil || !validPort(port) {
				return bad()
			}
		}
		host = strings.TrimPrefix(strings.TrimPrefix(host, "*."), ".")
		if !validHost(host) {
			return bad()
		}
	}
	return nil
}

func validURLPort(u *url.URL) bool {
	if port := u.Port(); port != "" {
		return validPort(port)
	}
	// net/url accepts a trailing colon, but that is almost always a typo.
	return !strings.HasSuffix(u.Host, ":")
}

func validPort(raw string) bool {
	if raw == "" {
		return false
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(raw)
	return err == nil && n >= 1 && n <= 65535
}

func validHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	host = strings.TrimSuffix(host, ".")
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

func hasSpaceOrControl(value string) bool {
	return strings.ContainsFunc(value, func(c rune) bool {
		return unicode.IsSpace(c) || unicode.IsControl(c)
	})
}
