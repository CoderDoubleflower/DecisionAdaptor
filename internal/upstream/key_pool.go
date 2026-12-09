package upstream

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	defaultKeyCooldown   = time.Minute
	forbiddenKeyCooldown = 10 * time.Minute
)

type keyEntry struct {
	secret        string
	id            string
	disabled      bool
	cooldownUntil time.Time
}

type selectedKey struct {
	index  int
	id     string
	secret string
}

// keyPool keeps using its active key while it is available. It advances through
// configuration order only when that key becomes disabled or is cooling down.
// All state is process-local; restarting reconstructs the pool from config.
type keyPool struct {
	mu              sync.Mutex
	entries         []keyEntry
	active          int
	defaultCooldown time.Duration
	now             func() time.Time
}

func newKeyPool(keys []string, cooldown time.Duration, now func() time.Time) *keyPool {
	if cooldown <= 0 {
		cooldown = defaultKeyCooldown
	}
	if now == nil {
		now = time.Now
	}
	p := &keyPool{defaultCooldown: cooldown, now: now, entries: make([]keyEntry, len(keys))}
	for i, key := range keys {
		p.entries[i] = keyEntry{secret: key, id: "key_" + strconv.Itoa(i+1)}
	}
	return p
}

// selectKey does not reserve an exclusive lease: concurrent requests can use
// the active key. The mutex protects only selection and state, never HTTP I/O.
func (p *keyPool) selectKey() (selectedKey, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var earliest time.Time
	for offset := 0; offset < len(p.entries); offset++ {
		index := (p.active + offset) % len(p.entries)
		entry := &p.entries[index]
		if entry.disabled {
			continue
		}
		if entry.cooldownUntil.After(now) {
			if earliest.IsZero() || entry.cooldownUntil.Before(earliest) {
				earliest = entry.cooldownUntil
			}
			continue
		}
		p.active = index
		return selectedKey{index: index, id: entry.id, secret: entry.secret}, "", true
	}
	if !earliest.IsZero() {
		return selectedKey{}, retryAfterSeconds(now, earliest), false
	}
	return selectedKey{}, "", false
}

// observeStatus only changes availability for explicit authentication,
// permission, or rate-limit responses. Network/5xx/invalid-answer failures do
// not identify an unusable key. Success deliberately does not clear state.
func (p *keyPool) observeStatus(index, status int, retryAfter string) {
	if status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := &p.entries[index]
	if entry.disabled {
		return
	}
	if status == http.StatusUnauthorized {
		entry.disabled = true
		return
	}
	now := p.now()
	until := now.Add(forbiddenKeyCooldown)
	if status == http.StatusTooManyRequests {
		until = rateLimitDeadline(now, retryAfter, p.defaultCooldown)
	}
	// A late response with a shorter cooldown must not erase a longer one
	// already set by a different request using this same key.
	if until.After(entry.cooldownUntil) {
		entry.cooldownUntil = until
	}
}

func (p *keyPool) state(index int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := &p.entries[index]
	if entry.disabled {
		return "disabled"
	}
	if entry.cooldownUntil.After(p.now()) {
		return "cooling_down"
	}
	return "ready"
}

func rateLimitDeadline(now time.Time, raw string, fallback time.Duration) time.Time {
	value := safeRetryAfter(raw)
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil && seconds > 0 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if until, err := http.ParseTime(value); err == nil && until.After(now) {
		return until
	}
	return now.Add(fallback)
}

func retryAfterSeconds(now, until time.Time) string {
	delay := until.Sub(now)
	seconds := delay / time.Second
	if delay%time.Second > 0 {
		seconds++
	}
	return strconv.FormatInt(int64(seconds), 10)
}
