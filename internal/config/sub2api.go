package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	DefaultSub2APIAuthTimeout    = 3 * time.Second
	DefaultSub2APITrustedProxies = "127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7"
)

func loadSub2APIConfig(getenv func(string) string, cfg *Config) error {
	var err error
	cfg.Sub2APIBaseURL, err = validateSub2APIBaseURL(getenv("SUB2API_BASE_URL"))
	if err != nil {
		return err
	}
	rawTimeout := getenv("SUB2API_AUTH_TIMEOUT_MS")
	if rawTimeout == "" {
		rawTimeout = "3000"
	}
	timeoutMS, err := boundedInt("SUB2API_AUTH_TIMEOUT_MS", rawTimeout, 100, 10000)
	if err != nil {
		return err
	}
	cfg.Sub2APIAuthTimeout = time.Duration(timeoutMS) * time.Millisecond
	cfg.Sub2APITrustedProxies, err = parseTrustedProxies(getenv("SUB2API_TRUSTED_PROXIES"))
	return err
}

// The configured root is the sole destination for browser access tokens. Never
// derive it from a request's Host, Origin, src_url or other caller input.
func validateSub2APIBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	bad := func() (string, error) {
		return "", fmt.Errorf("SUB2API_BASE_URL must be an absolute http(s) site root URL without credentials, query, fragment, or an /api/v1 suffix")
	}
	if len(raw) > 2048 || hasSpaceOrControl(raw) {
		return bad()
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return bad()
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || !validHost(u.Hostname()) || !validURLPort(u) || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#") || u.RawPath != "" {
		return bad()
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path != "" && (path.Clean(u.Path) != u.Path || strings.HasSuffix(u.Path, "/api/v1") || strings.HasSuffix(u.Path, "/api/v1/auth/me")) {
		return bad()
	}
	return u.String(), nil
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	if raw == "" {
		raw = DefaultSub2APITrustedProxies
	}
	bad := func() ([]netip.Prefix, error) {
		return nil, fmt.Errorf("SUB2API_TRUSTED_PROXIES must be none or a comma-separated list of at most 64 IP addresses or CIDR ranges")
	}
	if len(raw) > 4096 || strings.ContainsAny(raw, "\r\n\t") {
		return bad()
	}
	if strings.EqualFold(strings.TrimSpace(raw), "none") {
		return nil, nil
	}
	items := strings.Split(raw, ",")
	if len(items) > 64 {
		return bad()
	}
	prefixes := make([]netip.Prefix, 0, len(items))
	seen := make(map[netip.Prefix]bool)
	for _, item := range items {
		item = strings.TrimSpace(item)
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			address, addrErr := netip.ParseAddr(item)
			if addrErr != nil || address.Zone() != "" {
				return bad()
			}
			address = address.Unmap()
			prefix = netip.PrefixFrom(address, address.BitLen())
		}
		if prefix.Addr().Is4In6() {
			if prefix.Bits() < 96 {
				return bad()
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		prefix = prefix.Masked()
		if !seen[prefix] {
			prefixes = append(prefixes, prefix)
			seen[prefix] = true
		}
	}
	return prefixes, nil
}
