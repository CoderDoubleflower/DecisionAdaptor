// Package config loads and validates process configuration without logging
// secrets or silently changing the selected upstream model.
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultListenAddr            = ":8080"
	DefaultOpenAIBaseURL         = "https://api.openai.com/v1"
	DefaultOpenAIModel           = "gpt-6-luna"
	DefaultOpenAIKeyCooldown     = time.Minute
	DefaultTimeout               = 8 * time.Second
	DefaultMaxRequestBytes       = 4 << 20
	DefaultMaxResponseBytes      = 1 << 20
	DefaultMaxConcurrentRequests = 64
	// Bounds reject accidental units, integer overflow, and impractical limits.
	MaxTimeoutMS          = 300000
	MaxBodyBytes          = 64 << 20
	MaxConcurrentRequests = 4096
	MaxOpenAIAPIKeys      = 128
	// Covers 128 maximum-length keys, even with every byte encoded as \uXXXX.
	// Decoding also stops before processing a 129th array item.
	MaxOpenAIKeysJSONBytes = 4 << 20
)

// Config holds settings used by the server and its shared upstream client.
// It contains secrets and must never be logged or formatted as a whole.
type Config struct {
	ListenAddr    string
	OpenAIBaseURL string
	// OpenAIAPIKey preserves the legacy single-key setting. OpenAIAPIKeys is
	// the canonical initial pool after Load; persistent mode may start empty.
	OpenAIAPIKey          string
	OpenAIAPIKeys         []string
	OpenAIKeyCooldown     time.Duration
	OpenAIModel           string
	AdapterAPIKey         string
	AdminAPIKey           string
	DataDir               string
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
	cfg.AdminAPIKey = getenv("ADMIN_API_KEY")
	cfg.DataDir = getenv("DATA_DIR")
	if cfg.AdminAPIKey != "" {
		if len(cfg.AdminAPIKey) < 32 || !printableToken(cfg.AdminAPIKey, 4096) {
			return Config{}, fmt.Errorf("ADMIN_API_KEY must be a printable ASCII token of 32 to 4096 bytes without whitespace")
		}
		cfg.DataDir = value("DATA_DIR", "/data")
	}
	if cfg.DataDir != "" {
		if !filepath.IsAbs(cfg.DataDir) || hasSpaceOrControl(cfg.DataDir) || filepath.Clean(cfg.DataDir) == string(filepath.Separator) {
			return Config{}, fmt.Errorf("DATA_DIR must be an absolute directory path other than the filesystem root, without whitespace or control characters")
		}
		cfg.DataDir = filepath.Clean(cfg.DataDir)
	}
	// Management mode can start with an empty pool so the first key can be
	// added in the UI. Environment keys are only seeds for a new state file.
	if (cfg.AdminAPIKey == "" && cfg.DataDir == "") || cfg.OpenAIAPIKey != "" || getenv("OPENAI_API_KEYS") != "" {
		cfg.OpenAIAPIKeys, err = loadOpenAIKeys(cfg.OpenAIAPIKey, getenv("OPENAI_API_KEYS"))
		if err != nil {
			return Config{}, err
		}
	}
	cfg.AdapterAPIKey = getenv("ADAPTER_API_KEY")
	if err := validateKey("ADAPTER_API_KEY", cfg.AdapterAPIKey); err != nil {
		return Config{}, err
	}
	if cfg.AdminAPIKey != "" && cfg.AdminAPIKey == cfg.AdapterAPIKey {
		return Config{}, fmt.Errorf("ADMIN_API_KEY and ADAPTER_API_KEY must be different")
	}
	for _, key := range cfg.OpenAIAPIKeys {
		if key == cfg.AdapterAPIKey {
			return Config{}, fmt.Errorf("OPENAI_API_KEY or any OPENAI_API_KEYS entry must be different from ADAPTER_API_KEY")
		}
		if key == cfg.AdminAPIKey {
			return Config{}, fmt.Errorf("ADMIN_API_KEY must be different from all upstream keys")
		}
	}
	cooldownMS, err := boundedInt("OPENAI_KEY_COOLDOWN_MS", value("OPENAI_KEY_COOLDOWN_MS", "60000"), 1000, 3600000)
	if err != nil {
		return Config{}, err
	}
	cfg.OpenAIKeyCooldown = time.Duration(cooldownMS) * time.Millisecond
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

func loadOpenAIKeys(single, rawPool string) ([]string, error) {
	if single != "" && rawPool != "" {
		return nil, fmt.Errorf("configure only one of OPENAI_API_KEY or OPENAI_API_KEYS")
	}
	if rawPool == "" {
		if single == "" {
			return nil, fmt.Errorf("OPENAI_API_KEY or OPENAI_API_KEYS is required")
		}
		if err := validateKey("OPENAI_API_KEY", single); err != nil {
			return nil, err
		}
		return []string{single}, nil
	}
	badJSON := func() ([]string, error) {
		return nil, fmt.Errorf("OPENAI_API_KEYS must be a JSON array of 1 to 128 distinct nonempty API key strings")
	}
	if len(rawPool) > MaxOpenAIKeysJSONBytes {
		return nil, fmt.Errorf("OPENAI_API_KEYS JSON must not exceed 4194304 bytes")
	}
	// encoding/json replaces invalid UTF-8; reject it before decoding rather
	// than permitting an environment value to be silently repaired.
	if !utf8.ValidString(rawPool) {
		return badJSON()
	}
	decoder := json.NewDecoder(strings.NewReader(rawPool))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return badJSON()
	}
	keys := make([]string, 0, 1)
	seen := make(map[string]struct{})
	for decoder.More() {
		if len(keys) >= MaxOpenAIAPIKeys {
			return badJSON()
		}
		var key string
		if err := decoder.Decode(&key); err != nil {
			return badJSON()
		}
		if err := validateKey("OPENAI_API_KEYS", key); err != nil {
			return nil, err
		}
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("OPENAI_API_KEYS must not contain duplicate keys")
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim(']') || len(keys) == 0 {
		return badJSON()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return badJSON()
	}
	return keys, nil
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
