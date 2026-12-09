package upstream

import (
	"sync"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/config"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClientWithClock(t *testing.T, cfg config.Config, now func() time.Time) *Client {
	t.Helper()
	keys := cfg.OpenAIAPIKeys
	if len(keys) == 0 && cfg.OpenAIAPIKey != "" {
		keys = []string{cfg.OpenAIAPIKey}
	}
	manager, err := keyring.Open(keyring.Options{
		InitialKeys: keys, ForbiddenKeys: []string{cfg.AdapterAPIKey}, Cooldown: cfg.OpenAIKeyCooldown, Now: now,
	})
	if err != nil {
		t.Fatal("could not create the test key manager")
	}
	client := NewWithManager(cfg, manager)
	t.Cleanup(client.CloseIdleConnections)
	return client
}
