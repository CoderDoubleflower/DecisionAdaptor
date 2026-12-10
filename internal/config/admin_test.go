package config

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestManagementConfigurationAndEmptyBootstrap(t *testing.T) {
	cfg, err := loadTestConfig(map[string]string{"SUB2API_BASE_URL": "http://sub2api:8080/", "OPENAI_API_KEY": ""})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sub2APIBaseURL != "http://sub2api:8080" || cfg.DataDir != "/data" || len(cfg.OpenAIAPIKeys) != 0 || cfg.Sub2APIAuthTimeout != DefaultSub2APIAuthTimeout || len(cfg.Sub2APITrustedProxies) != 6 {
		t.Fatal("SSO mode did not permit an empty persistent initial pool with default verification settings")
	}
	cfg, err = loadTestConfig(map[string]string{"SUB2API_BASE_URL": "https://sub2.example/panel/", "DATA_DIR": "/srv/adapter/data/", "SUB2API_AUTH_TIMEOUT_MS": "5000"})
	if err != nil || cfg.Sub2APIBaseURL != "https://sub2.example/panel" || cfg.DataDir != "/srv/adapter/data" || len(cfg.OpenAIAPIKeys) != 1 || cfg.Sub2APIAuthTimeout != 5*time.Second {
		t.Fatal("SSO mode did not retain bootstrap settings or normalize path prefixes")
	}
	cfg, err = loadTestConfig(nil)
	if err != nil || cfg.Sub2APIBaseURL != "" || cfg.DataDir != "" {
		t.Fatal("legacy mode unexpectedly enabled management or disk writes")
	}
	if _, err = loadTestConfig(map[string]string{"OPENAI_API_KEY": ""}); err == nil {
		t.Fatal("legacy mode accepted missing upstream credentials")
	}
	cfg, err = loadTestConfig(map[string]string{"DATA_DIR": "/data", "OPENAI_API_KEY": ""})
	if err != nil || cfg.DataDir != "/data" || cfg.Sub2APIBaseURL != "" {
		t.Fatal("persisted key pool should remain usable with the management UI disabled")
	}
	// An old deployment must never silently retain its former password mode.
	cfg, err = loadTestConfig(map[string]string{"ADMIN_API_KEY": "obsolete-password-value", "DATA_DIR": "/data"})
	if err != nil || cfg.Sub2APIBaseURL != "" {
		t.Fatal("the removed management password re-enabled management")
	}
}

func TestManagementRejectsInvalidDestinationsAndSettings(t *testing.T) {
	for _, raw := range []string{
		"sub2api:8080", "//sub2api", "ftp://sub2api", "http://", "http://sub2api:", "http://sub2api:65536", "http://bad host",
		"https://username:private-secret@sub2.example", "https://sub2.example?token=private-secret", "https://sub2.example?", "https://sub2.example#private-secret", "https://sub2.example#",
		"https://sub2.example/api/v1", "https://sub2.example/api/v1/auth/me", "https://sub2.example/../panel", "https://sub2.example/pa%6eel", "https://sub2.example/\n", strings.Repeat("a", 2049),
	} {
		cfg, err := loadTestConfig(map[string]string{"SUB2API_BASE_URL": raw})
		if err == nil || cfg.Sub2APIBaseURL != "" {
			t.Fatal("invalid SSO destination accepted")
		}
		if strings.Contains(err.Error(), "private-secret") {
			t.Fatal("SSO URL validation leaked a credential")
		}
	}
	for _, settings := range []map[string]string{
		{"SUB2API_AUTH_TIMEOUT_MS": "99"}, {"SUB2API_AUTH_TIMEOUT_MS": "10001"}, {"SUB2API_AUTH_TIMEOUT_MS": "3s"},
		{"DATA_DIR": "relative/data"}, {"DATA_DIR": "/"}, {"DATA_DIR": "/data/../"}, {"DATA_DIR": "/data\nprivate"},
		{"OPENAI_API_KEYS": `["another"]`}, {"OPENAI_API_KEY": "", "OPENAI_API_KEYS": `[]`},
	} {
		settings["SUB2API_BASE_URL"] = "http://sub2api:8080"
		if _, err := loadTestConfig(settings); err == nil {
			t.Fatal("invalid SSO settings accepted")
		}
	}
}

func TestTrustedProxyConfiguration(t *testing.T) {
	proxies, err := parseTrustedProxies("127.0.0.1, 172.18.0.9/16,::1,::ffff:127.0.0.1/128,172.18.0.0/16")
	if err != nil || len(proxies) != 3 || proxies[0] != netip.MustParsePrefix("127.0.0.1/32") || proxies[1] != netip.MustParsePrefix("172.18.0.0/16") || proxies[2] != netip.MustParsePrefix("::1/128") {
		t.Fatalf("proxy ranges were not normalized and deduplicated: %v", err)
	}
	proxies, err = parseTrustedProxies("none")
	if err != nil || len(proxies) != 0 {
		t.Fatal("none did not disable forwarded-header trust")
	}
	for _, raw := range []string{" ", ",", "127.0.0.1,", "private_ranges", "proxy.example", "http://proxy:8080", "10.0.0.0/33", "10.0.0.1\n", "fe80::1%eth0", "::ffff:127.0.0.1/80", strings.Repeat("127.0.0.1,", 64) + "::1", strings.Repeat("x", 4097)} {
		if _, err := parseTrustedProxies(raw); err == nil {
			t.Fatal("invalid trusted proxy range accepted")
		}
	}
}
