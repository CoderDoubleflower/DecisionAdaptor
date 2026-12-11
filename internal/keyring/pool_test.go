package keyring_test

import (
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
)

// These compatibility helpers exercise only Manager's public API. They retain
// the original scheduler regression cases without a second implementation.
type keyPool struct {
	manager *keyring.Manager
	leases  []keyring.Lease
}

type selectedKey struct {
	index      int
	id, secret string
}

func newKeyPool(keys []string, cooldown time.Duration, now func() time.Time) *keyPool {
	m, err := keyring.Open(keyring.Options{InitialKeys: keys, Cooldown: cooldown, Now: now})
	if err != nil {
		panic("invalid test keyring configuration")
	}
	p := &keyPool{manager: m, leases: make([]keyring.Lease, len(keys))}
	for i, key := range keys {
		p.leases[i] = keyring.Lease{ID: "key_" + strconv.Itoa(i+1), Secret: key, Revision: 1}
	}
	return p
}

func (p *keyPool) selectKey() (selectedKey, string, bool) {
	lease, retryAfter, ok := p.manager.Select()
	if !ok {
		return selectedKey{}, retryAfter, false
	}
	index, err := strconv.Atoi(lease.ID[len("key_"):])
	if err != nil {
		panic("unexpected test key ID")
	}
	return selectedKey{index: index - 1, id: lease.ID, secret: lease.Secret}, retryAfter, true
}

func (p *keyPool) observeStatus(index, status int, retryAfter string) {
	p.manager.Observe(p.leases[index], status, retryAfter)
}

func (p *keyPool) state(index int) string { return p.manager.State(p.leases[index].ID) }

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

func assertSelection(t *testing.T, p *keyPool, index int) {
	t.Helper()
	key, retryAfter, ok := p.selectKey()
	if !ok || key.index != index || key.id != "key_"+strconv.Itoa(index+1) || retryAfter != "" {
		t.Fatalf("selection: available=%v index=%d id=%q retry_after=%q", ok, key.index, key.id, retryAfter)
	}
}

func assertUnavailable(t *testing.T, p *keyPool, wantRetry string) {
	t.Helper()
	key, retryAfter, ok := p.selectKey()
	if ok || key.id != "" || key.secret != "" || retryAfter != wantRetry {
		t.Fatalf("pool availability: available=%v id=%q retry_after=%q, want %q", ok, key.id, retryAfter, wantRetry)
	}
}

func TestPoolKeepsHealthyActiveKeyAndFailsOverInOrder(t *testing.T) {
	clock := newFakeClock()
	p := newKeyPool([]string{"secret-a", "secret-b", "secret-c"}, time.Minute, clock.Now)
	for i := 0; i < 12; i++ {
		assertSelection(t, p, 0)
		p.observeStatus(0, http.StatusOK, "")
	}
	p.observeStatus(0, http.StatusUnauthorized, "")
	assertSelection(t, p, 1)
	assertSelection(t, p, 1)
	p.observeStatus(1, http.StatusTooManyRequests, "5")
	assertSelection(t, p, 2)
	clock.Advance(6 * time.Second)
	// A recovered earlier key must not preempt a healthy active key.
	assertSelection(t, p, 2)
	p.observeStatus(2, http.StatusUnauthorized, "")
	// Wrap around, skip the disabled first key, and reuse the recovered second.
	assertSelection(t, p, 1)
	p.observeStatus(1, http.StatusForbidden, "1")
	assertUnavailable(t, p, "600")
	clock.Advance(599*time.Second + 500*time.Millisecond)
	assertUnavailable(t, p, "1")
	clock.Advance(500 * time.Millisecond)
	assertSelection(t, p, 1)
	if p.state(0) != "auth_failed" || p.state(1) != "ready" || p.state(2) != "auth_failed" {
		t.Fatal("disabled keys recovered or cooled key did not recover")
	}
}

func TestPoolAllUnavailableReportsEarliestRecovery(t *testing.T) {
	clock := newFakeClock()
	p := newKeyPool([]string{"a", "b", "c"}, time.Minute, clock.Now)
	p.observeStatus(0, 429, "20")
	p.observeStatus(1, 401, "")
	p.observeStatus(2, 429, "10")
	assertUnavailable(t, p, "10")
	clock.Advance(500 * time.Millisecond)
	assertUnavailable(t, p, "10")
	clock.Advance(9 * time.Second)
	assertUnavailable(t, p, "1")
	clock.Advance(500 * time.Millisecond)
	assertSelection(t, p, 2)
	p.observeStatus(2, 401, "")
	assertUnavailable(t, p, "10")
	clock.Advance(10 * time.Second)
	assertSelection(t, p, 0)
	p.observeStatus(0, 401, "")
	assertUnavailable(t, p, "")
	clock.Advance(365 * 24 * time.Hour)
	assertUnavailable(t, p, "")
	assertUnavailable(t, newKeyPool(nil, 0, clock.Now), "")
}

func TestRateLimitUsesFutureRetryAfterOrConfiguredFallback(t *testing.T) {
	now := newFakeClock().Now()
	fallback := 2500 * time.Millisecond
	for _, tt := range []struct {
		name, header string
		wait         time.Duration
	}{
		{"seconds", "12", 12 * time.Second},
		{"leading_zero_seconds", "00012", 12 * time.Second},
		{"http_date", now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second},
		{"zero", "0", fallback},
		{"missing", "", fallback},
		{"invalid", "not-a-date", fallback},
		{"negative", "-1", fallback},
		{"fractional", "1.5", fallback},
		{"past_date", now.Add(-time.Second).Format(http.TimeFormat), fallback},
		{"current_date", now.Format(http.TimeFormat), fallback},
		{"too_large", "4294967296", fallback},
		{"max_seconds", "4294967295", 4294967295 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newKeyPool([]string{"a"}, fallback, func() time.Time { return now })
			p.observeStatus(0, 429, tt.header)
			seconds := tt.wait / time.Second
			if tt.wait%time.Second != 0 {
				seconds++
			}
			assertUnavailable(t, p, strconv.FormatInt(int64(seconds), 10))
		})
	}
	clock := newFakeClock()
	p := newKeyPool([]string{"a"}, 0, clock.Now)
	p.observeStatus(0, 429, "")
	assertUnavailable(t, p, "60")
	p = newKeyPool([]string{"a"}, fallback, clock.Now)
	p.observeStatus(0, 429, "")
	assertUnavailable(t, p, "3")
	clock.Advance(2500 * time.Millisecond)
	assertSelection(t, p, 0)
}

func TestPoolNeverShortensCooldownOrClearsFailureOnSuccess(t *testing.T) {
	clock := newFakeClock()
	p := newKeyPool([]string{"a"}, time.Minute, clock.Now)
	p.observeStatus(0, 429, "60")
	clock.Advance(5 * time.Second)
	p.observeStatus(0, 429, "1")
	p.observeStatus(0, 200, "")
	assertUnavailable(t, p, "55")
	p.observeStatus(0, 403, "")
	assertUnavailable(t, p, "600")
	p.observeStatus(0, 429, "2")
	assertUnavailable(t, p, "600")
	p.observeStatus(0, 401, "")
	p.observeStatus(0, 429, "1200")
	p.observeStatus(0, 200, "")
	assertUnavailable(t, p, "")
	if p.state(0) != "auth_failed" {
		t.Fatal("a later response cleared a permanent authentication failure")
	}
}

func TestPoolDoesNotCoolOtherFailures(t *testing.T) {
	p := newKeyPool([]string{"a", "b"}, time.Minute, newFakeClock().Now)
	for _, status := range []int{0, 200, 301, 400, 404, 408, 500, 502, 503, 504, 529} {
		p.observeStatus(0, status, "600")
		assertSelection(t, p, 0)
		if p.state(0) != "ready" {
			t.Fatalf("HTTP %d changed key availability", status)
		}
	}
}

func TestPoolConcurrentSelectionKeepsActiveKey(t *testing.T) {
	p := newKeyPool([]string{"a", "b", "c"}, time.Minute, newFakeClock().Now)
	var counts [3]atomic.Int64
	var wg sync.WaitGroup
	for worker := 0; worker < 64; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				key, _, ok := p.selectKey()
				if !ok || key.index != 0 {
					t.Error("concurrent success unexpectedly changed the active key")
					return
				}
				counts[key.index].Add(1)
				p.observeStatus(key.index, 200, "")
			}
		}()
	}
	wg.Wait()
	if counts[0].Load() != 6400 || counts[1].Load() != 0 || counts[2].Load() != 0 {
		t.Fatal("requests were spread across keys instead of retaining the active key")
	}
}

func TestPoolConcurrentUpdatesKeepLongestCooldownAndDisabledState(t *testing.T) {
	p := newKeyPool([]string{"a"}, time.Minute, newFakeClock().Now)
	var wg sync.WaitGroup
	for seconds := 1; seconds <= 64; seconds++ {
		wg.Add(1)
		go func(seconds int) {
			defer wg.Done()
			p.observeStatus(0, 429, strconv.Itoa(seconds))
			p.observeStatus(0, 200, "")
		}(seconds)
	}
	wg.Wait()
	assertUnavailable(t, p, "64")
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i == 0 {
				p.observeStatus(0, 401, "")
			} else {
				p.observeStatus(0, 403, "")
				p.observeStatus(0, 200, "")
			}
		}(i)
	}
	wg.Wait()
	assertUnavailable(t, p, "")
	if p.state(0) != "auth_failed" {
		t.Fatal("concurrent status updates lost disabled state")
	}
}

func TestAlternativeExcludesReaddedCredential(t *testing.T) {
	p := newKeyPool([]string{"secret-a"}, time.Minute, newFakeClock().Now)
	original := p.leases[0]
	if err := p.manager.Delete(original.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.manager.Add("Replacement", original.Secret); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.manager.SelectAlternative(original); ok {
		t.Fatal("selected the same credential under a new ID")
	}
	other, err := p.manager.Add("Backup", "secret-b")
	if err != nil {
		t.Fatal(err)
	}
	if key, ok := p.manager.SelectAlternative(original); !ok || key.ID != other.ID {
		t.Fatal("did not select the distinct backup")
	}
}
