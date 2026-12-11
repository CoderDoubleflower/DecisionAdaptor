package keyring

import (
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultCooldown    = time.Minute
	forbiddenCooldown  = 10 * time.Minute
	flushInterval      = 5 * time.Second
	retiredSecretLimit = 256
)

type entry struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Secret    string    `json:"secret"`
	Enabled   bool      `json:"enabled"`
	Revision  uint64    `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Stats     Stats     `json:"stats"`
	// Authentication failures and cooldowns are intentionally process-local.
	authFailed    bool
	cooldownUntil time.Time
}

// Manager is the sole authority for credential selection, administrative
// changes, and audit metadata. Its mutex never covers upstream network I/O.
type Manager struct {
	mu          sync.Mutex
	path        string
	lockFile    *os.File
	entries     []entry
	nextID      uint64
	activeID    string
	forbidden   []string
	knownSecret map[string]struct{}
	retired     []string
	writeFile   func(string, []byte) (bool, error)
	cooldown    time.Duration
	now         func() time.Time
	totals      Stats
	recent      []Call
	buckets     []Bucket
	updatedAt   time.Time
	startedAt   time.Time
	persistence Persistence
	dirty       bool
	closed      bool
	stop        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
	closeErr    error
}

// Open imports InitialKeys only when no state file exists. An existing empty
// key list is authoritative and never causes deleted environment keys to return.
func Open(options Options) (*Manager, error) {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Cooldown <= 0 {
		options.Cooldown = defaultCooldown
	}
	now := options.Now().UTC()
	m := &Manager{
		path: options.Path, nextID: 1, cooldown: options.Cooldown, now: options.Now,
		forbidden:   append([]string(nil), options.ForbiddenKeys...),
		knownSecret: make(map[string]struct{}), startedAt: now, updatedAt: now,
		writeFile:   atomicWrite,
		persistence: Persistence{Enabled: options.Path != "", Healthy: true},
		stop:        make(chan struct{}), done: make(chan struct{}),
	}
	for _, secret := range m.forbidden {
		if secret != "" {
			m.knownSecret[secret] = struct{}{}
		}
	}
	loaded, err := m.openStorage()
	if err != nil {
		m.releaseStorage()
		return nil, err
	}
	if !loaded {
		if len(options.InitialKeys) > MaxKeys {
			m.releaseStorage()
			return nil, ErrLimit
		}
		seen := make(map[string]struct{})
		for _, secret := range options.InitialKeys {
			if !validKey(secret) || m.isForbidden(secret) {
				m.releaseStorage()
				return nil, ErrInvalidKey
			}
			if _, exists := seen[secret]; exists {
				m.releaseStorage()
				return nil, ErrDuplicate
			}
			seen[secret] = struct{}{}
			id := "key_" + strconv.FormatUint(m.nextID, 10)
			m.nextID++
			m.entries = append(m.entries, entry{ID: id, Name: defaultName(id), Secret: secret, Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now})
			m.knownSecret[secret] = struct{}{}
		}
		if len(m.entries) > 0 {
			m.activeID = m.entries[0].ID
		}
		if err := m.persistLocked(m.diskStateLocked()); err != nil {
			m.releaseStorage()
			return nil, err
		}
	}
	m.pruneLocked(now)
	if m.path != "" {
		go m.flushLoop()
	} else {
		close(m.done)
	}
	return m, nil
}

func (m *Manager) Select() (Lease, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selectLocked("", true)
}

// SelectAlternative never replays a request with the same credential, even
// if it was re-enabled or deleted and re-added while the request was in flight.
func (m *Manager) SelectAlternative(previous Lease) (Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, _, ok := m.selectLocked(previous.Secret, true)
	return key, ok
}

// Availability reports the pool's current recovery hint without moving the
// active key or implying that another HTTP attempt was made.
func (m *Manager) Availability() (retryAfter string, ready bool, keyCount int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, retryAfter, ready = m.selectLocked("", false)
	return retryAfter, ready, len(m.entries)
}

func (m *Manager) selectLocked(exclude string, activate bool) (Lease, string, bool) {
	if m.closed {
		return Lease{}, "", false
	}
	now := m.now()
	start := m.indexLocked(m.activeID)
	if start < 0 {
		start = 0
	}
	var earliest time.Time
	for offset := 0; offset < len(m.entries); offset++ {
		index := (start + offset) % len(m.entries)
		key := &m.entries[index]
		if !key.Enabled || key.authFailed || key.Secret == exclude {
			continue
		}
		if key.cooldownUntil.After(now) {
			if earliest.IsZero() || key.cooldownUntil.Before(earliest) {
				earliest = key.cooldownUntil
			}
			continue
		}
		if activate && m.activeID != key.ID {
			m.activeID = key.ID
			m.changedLocked(now)
		}
		return Lease{ID: key.ID, Secret: key.Secret, Revision: key.Revision}, "", true
	}
	if !earliest.IsZero() {
		return Lease{}, secondsUntil(now, earliest), false
	}
	return Lease{}, "", false
}

// IsKeyFailure identifies the only responses that affect key availability.
func IsKeyFailure(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests
}

// Observe ignores responses from a deleted key or an earlier administrative
// revision. A late success never clears a different request's failure state.
func (m *Manager) Observe(lease Lease, status int, retryAfter string) {
	if !IsKeyFailure(status) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	index := m.indexLocked(lease.ID)
	if m.closed || index < 0 {
		return
	}
	key := &m.entries[index]
	if key.Revision != lease.Revision || key.Secret != lease.Secret || !key.Enabled || key.authFailed {
		return
	}
	now := m.now()
	if status == http.StatusUnauthorized {
		key.authFailed = true
		m.changedLocked(now)
		return
	}
	until := now.Add(forbiddenCooldown)
	if status == http.StatusTooManyRequests {
		until = rateLimitDeadline(now, retryAfter, m.cooldown)
	}
	if until.After(key.cooldownUntil) {
		key.cooldownUntil = until
		m.changedLocked(now)
	}
}

func (m *Manager) State(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if index := m.indexLocked(id); index >= 0 {
		return keyState(m.entries[index], m.now())
	}
	return "removed"
}

func (m *Manager) Add(name, secret string) (KeyView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return KeyView{}, ErrPersistence
	}
	if !validKey(secret) || m.isForbidden(secret) {
		return KeyView{}, ErrInvalidKey
	}
	for _, key := range m.entries {
		if key.Secret == secret {
			return KeyView{}, ErrDuplicate
		}
	}
	if len(m.entries) >= MaxKeys || m.nextID == math.MaxUint64 {
		return KeyView{}, ErrLimit
	}
	id := "key_" + strconv.FormatUint(m.nextID, 10)
	if name == "" {
		name = defaultName(id)
	}
	if !validName(name) || strings.Contains(name, secret) || m.containsSecretLocked(name) {
		return KeyView{}, ErrInvalidName
	}
	now := m.now().UTC()
	key := entry{ID: id, Name: name, Secret: secret, Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now}
	state := m.diskStateLocked()
	state.Keys = append(state.Keys, key)
	state.NextID++
	state.UpdatedAt = now
	if state.ActiveKeyID == "" {
		state.ActiveKeyID = id
	}
	if err := m.persistLocked(state); err != nil {
		return KeyView{}, err
	}
	m.entries = state.Keys
	m.nextID, m.activeID, m.updatedAt = state.NextID, state.ActiveKeyID, now
	m.knownSecret[secret] = struct{}{}
	return m.viewLocked(key, now), nil
}

func (m *Manager) Update(id string, name *string, enabled *bool) (KeyView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return KeyView{}, ErrPersistence
	}
	index := m.indexLocked(id)
	if index < 0 {
		return KeyView{}, ErrNotFound
	}
	state := m.diskStateLocked()
	key := &state.Keys[index]
	if name != nil {
		if !validName(*name) || m.containsSecretLocked(*name) {
			return KeyView{}, ErrInvalidName
		}
		key.Name = *name
	}
	if enabled != nil {
		if key.Revision == math.MaxUint64 {
			return KeyView{}, ErrLimit
		}
		key.Revision++
		key.Enabled = *enabled
		key.authFailed = false
		key.cooldownUntil = time.Time{}
	}
	now := m.now().UTC()
	key.UpdatedAt, state.UpdatedAt = now, now
	if err := m.persistLocked(state); err != nil {
		return KeyView{}, err
	}
	m.entries, m.updatedAt = state.Keys, now
	return m.viewLocked(*key, now), nil
}

func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrPersistence
	}
	index := m.indexLocked(id)
	if index < 0 {
		return ErrNotFound
	}
	state := m.diskStateLocked()
	if state.ActiveKeyID == id {
		state.ActiveKeyID = ""
		if len(state.Keys) > 1 {
			state.ActiveKeyID = state.Keys[(index+1)%len(state.Keys)].ID
		}
	}
	state.Keys = append(state.Keys[:index], state.Keys[index+1:]...)
	state.UpdatedAt = m.now().UTC()
	if err := m.persistLocked(state); err != nil {
		return err
	}
	retiredSecret := m.entries[index].Secret
	m.entries, m.activeID, m.updatedAt = state.Keys, state.ActiveKeyID, state.UpdatedAt
	m.rememberRetiredLocked(retiredSecret)
	return nil
}

func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	m.pruneLocked(now)
	snapshot := Snapshot{
		Keys: make([]KeyView, 0, len(m.entries)), Totals: cloneStats(m.totals),
		Recent: append([]Call{}, m.recent...), Buckets: make([]Bucket, len(m.buckets)),
		ActiveKeyID: m.activeID, UpdatedAt: m.updatedAt, StartedAt: m.startedAt,
		RetentionDays: RetentionDays, RecentLimit: RecentLimit, Persistence: m.persistence,
	}
	snapshot.Persistence.LastSavedAt = cloneTime(m.persistence.LastSavedAt)
	for _, key := range m.entries {
		snapshot.Keys = append(snapshot.Keys, m.viewLocked(key, now))
	}
	// Re-sanitize metadata against keys added after the original call.
	for i := range snapshot.Recent {
		snapshot.Recent[i] = m.sanitizeCallLocked(snapshot.Recent[i], now)
	}
	for i, bucket := range m.buckets {
		snapshot.Buckets[i] = Bucket{Hour: bucket.Hour, Stats: cloneStats(bucket.Stats)}
	}
	return snapshot
}

func (m *Manager) SanitizeRequestID(value string, extraSecrets ...string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !validIdentifier(value, 128) || m.containsSecretLocked(value) {
		return ""
	}
	for _, secret := range extraSecrets {
		if secret != "" && strings.Contains(value, secret) {
			return ""
		}
	}
	return value
}

// Close stops periodic flushing and performs a final synchronous save. It is
// idempotent, including when that final save fails.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		close(m.stop)
		<-m.done
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.path != "" && (m.dirty || !m.persistence.Healthy) {
			m.closeErr = m.persistLocked(m.diskStateLocked())
			if m.closeErr == nil && !m.persistence.Healthy {
				m.closeErr = ErrPersistence
			}
		}
		if err := m.releaseStorage(); err != nil && m.closeErr == nil {
			m.closeErr = ErrPersistence
			m.persistence.Healthy = false
			m.persistence.ErrorCode = "state_lock_failed"
		}
	})
	return m.closeErr
}

func (m *Manager) flushLoop() {
	defer close(m.done)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.mu.Lock()
			if !m.closed {
				m.pruneLocked(m.now().UTC())
				if m.dirty || !m.persistence.Healthy {
					_ = m.persistLocked(m.diskStateLocked())
				}
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) changedLocked(now time.Time) {
	m.updatedAt = now.UTC()
	m.dirty = m.path != ""
}

func (m *Manager) indexLocked(id string) int {
	for i := range m.entries {
		if m.entries[i].ID == id {
			return i
		}
	}
	return -1
}

func (m *Manager) isForbidden(secret string) bool {
	for _, forbidden := range m.forbidden {
		if secret == forbidden {
			return true
		}
	}
	return false
}

func (m *Manager) containsSecretLocked(value string) bool {
	for secret := range m.knownSecret {
		if strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

// A small bounded history protects late metadata from recently deleted keys.
// Arbitrarily old in-flight leases are covered by SanitizeRequestID's explicit
// extraSecrets argument, which the upstream caller supplies from its lease.
func (m *Manager) rememberRetiredLocked(secret string) {
	for i := range m.retired {
		if m.retired[i] == secret {
			m.retired = append(m.retired[:i], m.retired[i+1:]...)
			break
		}
	}
	m.retired = append(m.retired, secret)
	if len(m.retired) > retiredSecretLimit {
		discarded := len(m.retired) - retiredSecretLimit
		clear(m.retired[:discarded])
		m.retired = m.retired[discarded:]
	}
	m.knownSecret = make(map[string]struct{}, len(m.entries)+len(m.retired)+len(m.forbidden))
	for _, value := range m.forbidden {
		if value != "" {
			m.knownSecret[value] = struct{}{}
		}
	}
	for _, key := range m.entries {
		m.knownSecret[key.Secret] = struct{}{}
	}
	for _, value := range m.retired {
		m.knownSecret[value] = struct{}{}
	}
}

func (m *Manager) viewLocked(key entry, now time.Time) KeyView {
	name := key.Name
	if m.containsSecretLocked(name) {
		name = "[redacted]"
	}
	view := KeyView{ID: key.ID, Name: name, Enabled: key.Enabled, Status: keyState(key, now),
		Current: key.ID == m.activeID, CreatedAt: key.CreatedAt, UpdatedAt: key.UpdatedAt, Stats: cloneStats(key.Stats)}
	if key.cooldownUntil.After(now) && key.Enabled && !key.authFailed {
		until := key.cooldownUntil.UTC()
		view.CooldownUntil = &until
	}
	return view
}

func keyState(key entry, now time.Time) string {
	if !key.Enabled {
		return "disabled"
	}
	if key.authFailed {
		return "auth_failed"
	}
	if key.cooldownUntil.After(now) {
		return "cooling_down"
	}
	return "ready"
}

func defaultName(id string) string { return "Key " + strings.TrimPrefix(id, "key_") }

func validKey(key string) bool {
	if len(key) == 0 || len(key) > 4096 {
		return false
	}
	for i := range key {
		if key[i] < 33 || key[i] > 126 {
			return false
		}
	}
	return true
}

func validName(name string) bool {
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 80 {
		return false
	}
	return !strings.ContainsFunc(name, unicode.IsControl)
}

func validIdentifier(value string, max int) bool {
	if len(value) == 0 || len(value) > max {
		return false
	}
	for _, c := range value {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func keyNumber(id string) (uint64, bool) {
	if !strings.HasPrefix(id, "key_") {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "key_"), 10, 64)
	return n, err == nil && n > 0 && id == "key_"+strconv.FormatUint(n, 10)
}

func rateLimitDeadline(now time.Time, raw string, fallback time.Duration) time.Time {
	raw = strings.TrimSpace(raw)
	if len(raw) <= 128 {
		if seconds, err := strconv.ParseUint(raw, 10, 32); err == nil && seconds > 0 {
			return now.Add(time.Duration(seconds) * time.Second)
		}
		if until, err := http.ParseTime(raw); err == nil && until.After(now) {
			return until
		}
	}
	return now.Add(fallback)
}

func secondsUntil(now, until time.Time) string {
	delay := until.Sub(now)
	seconds := delay / time.Second
	if delay%time.Second > 0 {
		seconds++
	}
	return strconv.FormatInt(int64(seconds), 10)
}
