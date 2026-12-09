package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func loadTestConfig(overrides map[string]string) (Config, error) {
	env := map[string]string{
		"OPENAI_API_KEY":  "test-upstream-secret",
		"ADAPTER_API_KEY": "test-adapter-secret",
	}
	for name, value := range overrides {
		env[name] = value
	}
	return LoadFrom(func(name string) string { return env[name] })
}

func TestDefaults(t *testing.T) {
	cfg, err := loadTestConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8080" || cfg.OpenAIBaseURL != "https://api.openai.com/v1" || cfg.OpenAIModel != "gpt-6-luna" {
		t.Fatal("unexpected endpoint or model defaults")
	}
	if cfg.Timeout != 8*time.Second || cfg.MaxRequestBytes != 4<<20 || cfg.MaxResponseBytes != 1<<20 || cfg.MaxConcurrentRequests != 64 {
		t.Fatal("unexpected request limit defaults")
	}
	if cfg.LogLevel != slog.LevelInfo || cfg.LogFormat != "json" {
		t.Fatal("unexpected logging defaults")
	}
	if cfg.OpenAIAPIKey == "" || cfg.AdapterAPIKey == "" || cfg.OpenAIAPIKey == cfg.AdapterAPIKey {
		t.Fatal("independent credentials were not loaded")
	}
}

func TestOverrides(t *testing.T) {
	cfg, err := loadTestConfig(map[string]string{
		"LISTEN_ADDR":             "[::1]:9090",
		"OPENAI_BASE_URL":         "http://internal-upstream:9000/api/v1///",
		"OPENAI_MODEL":            "custom-model-snapshot",
		"TIMEOUT_MS":              "1234",
		"MAX_REQUEST_BYTES":       "8192",
		"MAX_RESPONSE_BYTES":      "2048",
		"MAX_CONCURRENT_REQUESTS": "7",
		"LOG_LEVEL":               "DEBUG",
		"LOG_FORMAT":              "TEXT",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "[::1]:9090" || cfg.OpenAIBaseURL != "http://internal-upstream:9000/api/v1" || cfg.OpenAIModel != "custom-model-snapshot" {
		t.Fatal("endpoint or model overrides were not preserved")
	}
	if cfg.Timeout != 1234*time.Millisecond || cfg.MaxRequestBytes != 8192 || cfg.MaxResponseBytes != 2048 || cfg.MaxConcurrentRequests != 7 {
		t.Fatal("request limits were not loaded")
	}
	if cfg.LogLevel != slog.LevelDebug || cfg.LogFormat != "text" {
		t.Fatal("logging overrides were not loaded")
	}
}

func TestInvalidSettings(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"OPENAI_API_KEY", ""},
		{"ADAPTER_API_KEY", ""},
		{"OPENAI_API_KEY", "contains space"},
		{"ADAPTER_API_KEY", "contains\r\nheader"},
		{"OPENAI_API_KEY", "nonascii-密钥"},
		{"ADAPTER_API_KEY", strings.Repeat("x", 4097)},
		{"ADAPTER_API_KEY", "test-upstream-secret"},
		{"OPENAI_MODEL", " "},
		{"OPENAI_MODEL", "model\nheader"},
		{"OPENAI_MODEL", strings.Repeat("m", 257)},
		{"LISTEN_ADDR", "8080"},
		{"LISTEN_ADDR", ":0"},
		{"LISTEN_ADDR", ":65536"},
		{"LISTEN_ADDR", "host:bad"},
		{"LISTEN_ADDR", "host :8080"},
		{"LISTEN_ADDR", "http://localhost:8080"},
		{"LISTEN_ADDR", ":::8080"},
		{"OPENAI_BASE_URL", "api.openai.com/v1"},
		{"OPENAI_BASE_URL", "ftp://api.openai.com/v1"},
		{"OPENAI_BASE_URL", "https://api.openai.com"},
		{"OPENAI_BASE_URL", "https://api.openai.com/v1/decisions"},
		{"OPENAI_BASE_URL", "https://secret:password@api.openai.com/v1"},
		{"OPENAI_BASE_URL", "https://api.openai.com/v1?secret=value"},
		{"OPENAI_BASE_URL", "https://api.openai.com/v1?"},
		{"OPENAI_BASE_URL", "https://api.openai.com/v1#fragment"},
		{"OPENAI_BASE_URL", "https://api.openai.com/v1#"},
		{"OPENAI_BASE_URL", "https://api.openai.com/v1 "},
		{"OPENAI_BASE_URL", "https://api.openai.com:65536/v1"},
		{"OPENAI_BASE_URL", "https://api.openai.com:/v1"},
		{"OPENAI_BASE_URL", "https:///v1"},
		{"OPENAI_BASE_URL", "https://[invalid]/v1"},
		{"OPENAI_BASE_URL", "https://example.com/foo/../v1"},
		{"OPENAI_BASE_URL", "https://example.com/%76%31"},
		{"TIMEOUT_MS", "0"},
		{"TIMEOUT_MS", "-1"},
		{"TIMEOUT_MS", "8s"},
		{"TIMEOUT_MS", "1.5"},
		{"TIMEOUT_MS", "9999999999999999999999999999"},
		{"TIMEOUT_MS", "300001"},
		{"MAX_REQUEST_BYTES", "0"},
		{"MAX_REQUEST_BYTES", "67108865"},
		{"MAX_RESPONSE_BYTES", "-1"},
		{"MAX_RESPONSE_BYTES", "67108865"},
		{"MAX_CONCURRENT_REQUESTS", "0"},
		{"MAX_CONCURRENT_REQUESTS", "4097"},
		{"MAX_CONCURRENT_REQUESTS", "+4"},
		{"MAX_CONCURRENT_REQUESTS", " 4"},
		{"LOG_LEVEL", "trace"},
		{"LOG_LEVEL", "INFO+1"},
		{"LOG_FORMAT", "yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/"+tt.value, func(t *testing.T) {
			cfg, err := loadTestConfig(map[string]string{tt.name: tt.value})
			if err == nil {
				t.Fatal("expected configuration rejection")
			}
			if !strings.Contains(err.Error(), tt.name) {
				t.Fatalf("error did not identify setting: %v", err)
			}
			if cfg.OpenAIAPIKey != "" || cfg.AdapterAPIKey != "" {
				t.Fatal("failed load returned partial configuration containing credentials")
			}
		})
	}
}

func TestValidProxyEnvironment(t *testing.T) {
	tests := []map[string]string{
		{"HTTP_PROXY": "http://proxy.example:3128"},
		{"HTTPS_PROXY": "https://user:password@proxy.example:443"},
		{"HTTPS_PROXY": "http://user:p%40ssword@[::1]:8080/"},
		{"HTTP_PROXY": "proxy.example:8080"},
		{"HTTPS_PROXY": "socks5://127.0.0.1:1080"},
		{"HTTPS_PROXY": "socks5h://proxy.example:1080"},
		{"https_proxy": "http://proxy.example:3128"},
		{"http_proxy": "proxy.example"},
		{"NO_PROXY": "localhost,127.0.0.1,::1,[::1],.example.com,*.example.net,example.org:443,[::1]:8080,10.0.0.0/8,2001:db8::/32"},
		{"NO_PROXY": "*"},
		{"no_proxy": " localhost, api.example.com, "},
		{"HTTPS_PROXY": "http://proxy.example:3128", "https_proxy": "invalid ignored lower priority"},
		{"NO_PROXY": "localhost", "no_proxy": "https://ignored.invalid"},
	}
	for i, env := range tests {
		if _, err := loadTestConfig(env); err != nil {
			t.Errorf("case %d: %v", i, err)
		}
	}
}

func TestInvalidProxyEnvironment(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"HTTP_PROXY", "ftp://proxy.example"},
		{"HTTPS_PROXY", "http://proxy.example:bad"},
		{"https_proxy", "http://proxy.example:70000"},
		{"HTTP_PROXY", "http://proxy.example:/"},
		{"HTTPS_PROXY", "http://proxy.example/path"},
		{"HTTPS_PROXY", "http://proxy.example?secret=value"},
		{"HTTPS_PROXY", "http://proxy.example#secret"},
		{"HTTPS_PROXY", "http://user:secret@/"},
		{"HTTPS_PROXY", "http://proxy.example\n"},
		{"NO_PROXY", "https://api.example.com"},
		{"NO_PROXY", "10.0.0.0/33"},
		{"NO_PROXY", "host:bad"},
		{"NO_PROXY", "host:0"},
		{"NO_PROXY", "host:65536"},
		{"NO_PROXY", "a*b.example"},
		{"NO_PROXY", "example.com/path"},
		{"NO_PROXY", "localhost\n"},
		{"no_proxy", "invalid host"},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/"+tt.value, func(t *testing.T) {
			_, err := loadTestConfig(map[string]string{tt.name: tt.value})
			if err == nil {
				t.Fatal("expected invalid proxy rejection")
			}
			if !strings.Contains(err.Error(), strings.ToUpper(tt.name)) {
				t.Fatalf("error did not identify proxy setting: %v", err)
			}
		})
	}
}

func TestErrorsDoNotDiscloseConfiguredValues(t *testing.T) {
	secret := "never-disclose-this-test-secret"
	for name, value := range map[string]string{
		"OPENAI_API_KEY":  secret + "\n",
		"ADAPTER_API_KEY": secret + " ",
		"OPENAI_BASE_URL": "https://user:" + secret + "@example.com/v1",
		"HTTPS_PROXY":     "https://user:" + secret + "@example.com:invalid",
		"NO_PROXY":        "https://user:" + secret + "@example.com",
	} {
		_, err := loadTestConfig(map[string]string{name: value})
		if err == nil {
			t.Fatalf("%s: wanted error", name)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "test-upstream-secret") || strings.Contains(err.Error(), "test-adapter-secret") {
			t.Fatalf("%s: error contains a secret", name)
		}
	}
}

func TestLoadUsesProcessEnvironment(t *testing.T) {
	for _, name := range []string{
		"LISTEN_ADDR", "OPENAI_BASE_URL", "OPENAI_MODEL", "TIMEOUT_MS", "MAX_REQUEST_BYTES", "MAX_RESPONSE_BYTES", "MAX_CONCURRENT_REQUESTS", "LOG_LEVEL", "LOG_FORMAT", "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("OPENAI_API_KEY", "process-upstream-key")
	t.Setenv("ADAPTER_API_KEY", "process-adapter-key")
	t.Setenv("TIMEOUT_MS", "123")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Timeout != 123*time.Millisecond || cfg.OpenAIAPIKey != "process-upstream-key" || cfg.AdapterAPIKey != "process-adapter-key" {
		t.Fatal("Load did not read process environment")
	}
}

func TestNilEnvironmentAccessor(t *testing.T) {
	if _, err := LoadFrom(nil); err == nil {
		t.Fatal("expected an error")
	}
}
