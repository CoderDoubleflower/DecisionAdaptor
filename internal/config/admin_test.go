package config

import (
	"strings"
	"testing"
)

const testAdminKey = "test-management-secret-at-least-32-bytes"

func TestManagementConfigurationAndEmptyBootstrap(t *testing.T) {
	cfg, err := loadTestConfig(map[string]string{"ADMIN_API_KEY": testAdminKey, "OPENAI_API_KEY": ""})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdminAPIKey != testAdminKey || cfg.DataDir != "/data" || len(cfg.OpenAIAPIKeys) != 0 {
		t.Fatal("management mode did not permit empty initial pool with persistent data directory")
	}
	cfg, err = loadTestConfig(map[string]string{"ADMIN_API_KEY": testAdminKey, "DATA_DIR": "/srv/adapter/data/"})
	if err != nil || cfg.DataDir != "/srv/adapter/data" || len(cfg.OpenAIAPIKeys) != 1 {
		t.Fatal("management mode did not retain environment bootstrap or clean data directory")
	}
	cfg, err = loadTestConfig(nil)
	if err != nil || cfg.AdminAPIKey != "" || cfg.DataDir != "" {
		t.Fatal("legacy mode unexpectedly enabled management or disk writes")
	}
	if _, err = loadTestConfig(map[string]string{"OPENAI_API_KEY": ""}); err == nil {
		t.Fatal("legacy mode accepted missing upstream credentials")
	}
	cfg, err = loadTestConfig(map[string]string{"DATA_DIR": "/data", "OPENAI_API_KEY": ""})
	if err != nil || cfg.DataDir != "/data" || cfg.AdminAPIKey != "" {
		t.Fatal("persisted key pool should remain usable when the management UI is disabled")
	}
}

func TestManagementRejectsWeakSharedOrInvalidSettings(t *testing.T) {
	for _, settings := range []map[string]string{
		{"ADMIN_API_KEY": "short"},
		{"ADMIN_API_KEY": strings.Repeat("a", 31)},
		{"ADMIN_API_KEY": strings.Repeat("a", 4097)},
		{"ADMIN_API_KEY": testAdminKey + "\n"},
		{"ADMIN_API_KEY": testAdminKey, "ADAPTER_API_KEY": testAdminKey},
		{"ADMIN_API_KEY": testAdminKey, "OPENAI_API_KEY": testAdminKey},
		{"ADMIN_API_KEY": testAdminKey, "OPENAI_API_KEY": "", "OPENAI_API_KEYS": `["` + testAdminKey + `"]`},
		{"ADMIN_API_KEY": testAdminKey, "DATA_DIR": "relative/data"},
		{"ADMIN_API_KEY": testAdminKey, "DATA_DIR": "/"},
		{"ADMIN_API_KEY": testAdminKey, "DATA_DIR": "/data/../"},
		{"ADMIN_API_KEY": testAdminKey, "DATA_DIR": "/data\nprivate"},
		{"ADMIN_API_KEY": testAdminKey, "OPENAI_API_KEYS": `["another"]`},
		{"ADMIN_API_KEY": testAdminKey, "OPENAI_API_KEY": "", "OPENAI_API_KEYS": `[]`},
	} {
		cfg, err := loadTestConfig(settings)
		if err == nil {
			t.Fatal("invalid management settings accepted")
		}
		if strings.Contains(err.Error(), testAdminKey) || cfg.AdminAPIKey != "" || len(cfg.OpenAIAPIKeys) != 0 {
			t.Fatal("invalid configuration exposed credentials")
		}
	}
}
