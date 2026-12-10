package config

import (
	"encoding/json"
	"fmt"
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
	if len(cfg.OpenAIAPIKeys) != 1 || cfg.OpenAIAPIKeys[0] != cfg.OpenAIAPIKey || cfg.OpenAIKeyCooldown != time.Minute {
		t.Fatal("single-key pool or cooldown default is incorrect")
	}
}

func TestOverrides(t *testing.T) {
	cfg, err := loadTestConfig(map[string]string{
		"LISTEN_ADDR":             "[::1]:9090",
		"OPENAI_BASE_URL":         "http://internal-upstream:9000/api/v1///",
		"OPENAI_MODEL":            "custom-model-snapshot",
		"OPENAI_KEY_COOLDOWN_MS":  "1250",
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
	if cfg.OpenAIKeyCooldown != 1250*time.Millisecond {
		t.Fatal("upstream key cooldown override was not loaded")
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
		{"OPENAI_KEY_COOLDOWN_MS", "0"},
		{"OPENAI_KEY_COOLDOWN_MS", "999"},
		{"OPENAI_KEY_COOLDOWN_MS", "3600001"},
		{"OPENAI_KEY_COOLDOWN_MS", "-1000"},
		{"OPENAI_KEY_COOLDOWN_MS", "1000.5"},
		{"OPENAI_KEY_COOLDOWN_MS", "60s"},
		{"OPENAI_KEY_COOLDOWN_MS", "+1000"},
		{"OPENAI_KEY_COOLDOWN_MS", "9999999999999999999999"},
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
			if cfg.OpenAIAPIKey != "" || cfg.AdapterAPIKey != "" || len(cfg.OpenAIAPIKeys) != 0 {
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
		"LISTEN_ADDR", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_API_KEYS", "OPENAI_KEY_COOLDOWN_MS", "SUB2API_BASE_URL", "SUB2API_AUTH_TIMEOUT_MS", "SUB2API_TRUSTED_PROXIES", "ADMIN_API_KEY", "DATA_DIR", "TIMEOUT_MS", "MAX_REQUEST_BYTES", "MAX_RESPONSE_BYTES", "MAX_CONCURRENT_REQUESTS", "LOG_LEVEL", "LOG_FORMAT", "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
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
	if len(cfg.OpenAIAPIKeys) != 1 || cfg.OpenAIAPIKeys[0] != "process-upstream-key" || cfg.OpenAIKeyCooldown != time.Minute {
		t.Fatal("Load did not normalize the single-key environment")
	}
}

func TestNilEnvironmentAccessor(t *testing.T) {
	if _, err := LoadFrom(nil); err == nil {
		t.Fatal("expected an error")
	}
}

func TestOpenAIKeyPoolPreservesConfiguredOrderAndBytes(t *testing.T) {
	cfg, err := loadTestConfig(map[string]string{
		"OPENAI_API_KEY":  "",
		"OPENAI_API_KEYS": " \n [\"third-key\", \"first-key\", \"second-\\u006bey\"] \t ",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"third-key", "first-key", "second-key"}
	if cfg.OpenAIAPIKey != "" || len(cfg.OpenAIAPIKeys) != len(want) {
		t.Fatal("pool configuration unexpectedly changed the legacy single-key setting")
	}
	for i := range want {
		if cfg.OpenAIAPIKeys[i] != want[i] {
			t.Fatal("configured key order or decoded bytes changed")
		}
	}
}

func TestInvalidOpenAIKeyPoolJSON(t *testing.T) {
	tests := []struct{ name, raw string }{
		{"empty whitespace", " \n "},
		{"null", `null`},
		{"object", `{"key":"some-key"}`},
		{"scalar string", `"some-key"`},
		{"scalar number", `123`},
		{"empty array", `[]`},
		{"empty key", `[""]`},
		{"null key", `[null]`},
		{"numeric key", `[123]`},
		{"boolean key", `[true]`},
		{"object key", `[{"key":"some-key"}]`},
		{"nested array", `[["some-key"]]`},
		{"missing bracket", `["some-key"`},
		{"trailing comma", `["some-key",]`},
		{"two JSON documents", `["some-key"] ["second-key"]`},
		{"trailing junk", `["some-key"] private-junk`},
		{"comment", `["some-key"] //comment`},
		{"duplicate", `["same-key","same-key"]`},
		{"escaped duplicate", `["same-key","same-\u006bey"]`},
		{"whitespace in key", `["key with spaces"]`},
		{"newline in key", `["key\nnewline"]`},
		{"control in key", `["key\u0000null"]`},
		{"DEL in key", `["key\u007f"]`},
		{"non-ASCII key", `["密钥"]`},
		{"escaped non-ASCII key", `["key\u00e9"]`},
		{"invalid surrogate", `["key\ud800"]`},
		{"surrogate pair", `["key\ud83d\ude00"]`},
		{"invalid UTF8", "[\"key\xff\"]"},
		{"oversized key", `["` + strings.Repeat("x", 4097) + `"]`},
		{"oversized JSON", `["key"]` + strings.Repeat(" ", MaxOpenAIKeysJSONBytes)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadTestConfig(map[string]string{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": tt.raw})
			if err == nil {
				t.Fatal("invalid key pool was accepted")
			}
			if !strings.Contains(err.Error(), "OPENAI_API_KEYS") {
				t.Fatal("invalid pool error did not identify its environment setting")
			}
			if cfg.OpenAIAPIKey != "" || len(cfg.OpenAIAPIKeys) != 0 || cfg.AdapterAPIKey != "" {
				t.Fatal("invalid pool returned partial configuration with credentials")
			}
		})
	}
}

func TestOpenAIKeySourceConflictAndAdapterKeyIndependence(t *testing.T) {
	for _, tt := range []struct {
		name      string
		singleKey string
		pool      string
	}{
		{"both configured", "single-key", `["pool-key"]`},
		{"both configured with invalid pool", "single-key", "invalid-pool"},
		{"neither configured", "", ""},
		{"first pool key equals adapter", "", `["test-adapter-secret","pool-key"]`},
		{"last pool key equals adapter", "", `["pool-key","test-adapter-secret"]`},
		{"single pool key equals adapter", "", `["test-adapter-secret"]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadTestConfig(map[string]string{"OPENAI_API_KEY": tt.singleKey, "OPENAI_API_KEYS": tt.pool})
			if err == nil {
				t.Fatal("conflicting, missing, or shared credentials were accepted")
			}
			if cfg.OpenAIAPIKey != "" || len(cfg.OpenAIAPIKeys) != 0 || cfg.AdapterAPIKey != "" {
				t.Fatal("failed load disclosed partial credentials")
			}
		})
	}
}

func TestOpenAIKeyPoolCountAndKeySizeBoundaries(t *testing.T) {
	for _, count := range []int{1, 128, 129} {
		t.Run(fmt.Sprintf("count-%d", count), func(t *testing.T) {
			keys := make([]string, count)
			for i := range keys {
				keys[i] = strings.Repeat("a", 4092) + fmt.Sprintf("%04d", i)
			}
			data, err := json.Marshal(keys)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := loadTestConfig(map[string]string{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": string(data)})
			if count > 128 {
				if err == nil {
					t.Fatal("key pool exceeded its configured count limit")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.OpenAIAPIKeys) != count {
				t.Fatal("maximum-length keys were not preserved")
			}
			for i := range keys {
				if cfg.OpenAIAPIKeys[i] != keys[i] {
					t.Fatal("boundary key was modified")
				}
			}
		})
	}
}

func TestFullyEscapedMaximumKeyPoolFitsJSONLimit(t *testing.T) {
	var raw strings.Builder
	raw.Grow(128 * (4096*6 + 3))
	raw.WriteByte('[')
	for i := 0; i < 128; i++ {
		if i > 0 {
			raw.WriteByte(',')
		}
		raw.WriteByte('"')
		raw.WriteString(strings.Repeat(`\u0061`, 4092))
		for _, c := range fmt.Sprintf("%04d", i) {
			fmt.Fprintf(&raw, `\u%04x`, c)
		}
		raw.WriteByte('"')
	}
	raw.WriteByte(']')
	cfg, err := loadTestConfig(map[string]string{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": raw.String()})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.OpenAIAPIKeys) != 128 || len(cfg.OpenAIAPIKeys[0]) != 4096 || cfg.OpenAIAPIKeys[127] != strings.Repeat("a", 4092)+"0127" {
		t.Fatal("fully escaped boundary keys were not preserved")
	}
}

func TestOpenAIKeyPoolJSONExactSizeLimit(t *testing.T) {
	raw := `["boundary-key"]`
	raw += strings.Repeat(" ", MaxOpenAIKeysJSONBytes-len(raw))
	cfg, err := loadTestConfig(map[string]string{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": raw})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.OpenAIAPIKeys) != 1 || cfg.OpenAIAPIKeys[0] != "boundary-key" {
		t.Fatal("valid pool at the exact raw byte limit was not preserved")
	}
}

func TestOpenAIKeyCooldownBoundaries(t *testing.T) {
	for _, value := range []string{"1000", "3600000"} {
		cfg, err := loadTestConfig(map[string]string{"OPENAI_KEY_COOLDOWN_MS": value})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.OpenAIKeyCooldown < time.Second || cfg.OpenAIKeyCooldown > time.Hour {
			t.Fatal("key cooldown boundary was not loaded as a duration")
		}
	}
}

func TestOpenAIKeyPoolErrorsNeverExposeSecrets(t *testing.T) {
	secret := "never-disclose-this-pool-secret"
	for _, env := range []map[string]string{
		{"OPENAI_API_KEY": secret, "OPENAI_API_KEYS": `["` + secret + `"]`},
		{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": `["` + secret + `","` + secret + `"]`},
		{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": `["` + secret + `\n"]`},
		{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": `["` + secret + `",invalid]`},
		{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": `["` + secret + `"]`, "ADAPTER_API_KEY": secret},
		{"OPENAI_API_KEY": "", "OPENAI_API_KEYS": `["` + secret + `"]`, "OPENAI_KEY_COOLDOWN_MS": "invalid"},
	} {
		cfg, err := loadTestConfig(env)
		if err == nil {
			t.Fatal("expected a configuration error")
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), env["OPENAI_API_KEYS"]) || strings.Contains(err.Error(), "test-adapter-secret") {
			t.Fatal("configuration error disclosed a credential or raw pool JSON")
		}
		if cfg.OpenAIAPIKey != "" || len(cfg.OpenAIAPIKeys) != 0 || cfg.AdapterAPIKey != "" {
			t.Fatal("configuration failure returned credentials")
		}
	}
}
