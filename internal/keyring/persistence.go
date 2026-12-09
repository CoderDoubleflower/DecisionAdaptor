package keyring

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"
)

const maxStateBytes = 16 << 20

type diskState struct {
	Version     int       `json:"version"`
	NextID      uint64    `json:"next_id"`
	ActiveKeyID string    `json:"active_key_id"`
	Keys        []entry   `json:"keys"`
	Totals      Stats     `json:"totals"`
	Recent      []Call    `json:"recent"`
	Buckets     []Bucket  `json:"buckets"`
	UpdatedAt   time.Time `json:"updated_at"`
	SavedAt     time.Time `json:"saved_at"`
}

func (m *Manager) diskStateLocked() diskState {
	return diskState{
		Version: 1, NextID: m.nextID, ActiveKeyID: m.activeID,
		Keys: append([]entry{}, m.entries...), Totals: m.totals,
		Recent: append([]Call{}, m.recent...), Buckets: append([]Bucket{}, m.buckets...),
		UpdatedAt: m.updatedAt,
	}
}

func (m *Manager) openStorage() (bool, error) {
	if m.path == "" {
		return false, nil
	}
	var err error
	m.path, err = filepath.Abs(m.path)
	if err != nil {
		return false, ErrPersistence
	}
	directory := filepath.Dir(m.path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return false, ErrPersistence
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, ErrPersistence
	}
	// The configured directory must be dedicated and private. Never chmod an
	// existing shared parent such as /tmp or a user's home directory.
	if info.Mode().Perm() != 0700 {
		return false, ErrPersistence
	}
	m.lockFile, err = acquireLock(m.path + ".lock")
	if err != nil {
		return false, ErrPersistence
	}
	info, err = os.Lstat(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxStateBytes {
		return false, ErrPersistence
	}
	if err := os.Chmod(m.path, 0600); err != nil {
		return false, ErrPersistence
	}
	file, err := os.Open(m.path)
	if err != nil {
		return false, ErrPersistence
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxStateBytes+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(data) > maxStateBytes || !utf8.Valid(data) {
		return false, ErrPersistence
	}
	var state diskState
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return false, ErrPersistence
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false, ErrPersistence
	}
	if err := m.validateState(state); err != nil {
		return false, err
	}
	m.entries, m.nextID, m.activeID = state.Keys, state.NextID, state.ActiveKeyID
	m.totals, m.recent, m.buckets, m.updatedAt = state.Totals, state.Recent, state.Buckets, state.UpdatedAt
	m.persistence.LastSavedAt = cloneTime(&state.SavedAt)
	for _, key := range m.entries {
		m.knownSecret[key.Secret] = struct{}{}
	}
	for i := range m.recent {
		m.recent[i] = m.sanitizeCallLocked(m.recent[i], m.now().UTC())
	}
	return true, nil
}

func (m *Manager) validateState(state diskState) error {
	if state.Version != 1 || state.NextID == 0 || len(state.Keys) > MaxKeys || state.UpdatedAt.IsZero() || state.SavedAt.IsZero() || !validStats(state.Totals) {
		return ErrPersistence
	}
	ids, secrets := make(map[string]bool), make(map[string]bool)
	for _, key := range state.Keys {
		number, valid := keyNumber(key.ID)
		if !valid || number >= state.NextID || ids[key.ID] || !validName(key.Name) || !validKey(key.Secret) || secrets[key.Secret] || key.Revision == 0 || key.CreatedAt.IsZero() || key.UpdatedAt.IsZero() || !validStats(key.Stats) {
			return ErrPersistence
		}
		if m.isForbidden(key.Secret) {
			return ErrInvalidKey
		}
		ids[key.ID], secrets[key.Secret] = true, true
	}
	if state.ActiveKeyID != "" && !ids[state.ActiveKeyID] {
		return ErrPersistence
	}
	hours := make(map[time.Time]bool)
	for _, bucket := range state.Buckets {
		hour := bucket.Hour.UTC()
		if hour.IsZero() || !hour.Equal(hour.Truncate(time.Hour)) || hours[hour] || !validStats(bucket.Stats) {
			return ErrPersistence
		}
		hours[hour] = true
	}
	return nil
}

// persistLocked does not commit candidate keys or counters to memory. CRUD
// callers publish their candidate only after this durable replacement succeeds.
func (m *Manager) persistLocked(state diskState) error {
	if m.path == "" {
		m.dirty = false
		return nil
	}
	state.SavedAt = m.now().UTC()
	data, err := json.Marshal(state)
	if err != nil || len(data) > maxStateBytes {
		m.persistence.Healthy = false
		m.persistence.ErrorCode = "state_save_failed"
		m.dirty = true
		return ErrPersistence
	}
	committed, err := m.writeFile(m.path, data)
	if err != nil {
		m.persistence.Healthy = false
		m.dirty = true
		if committed {
			// Rename is the visible commit point. Keep memory in agreement with
			// that file, but do not claim confirmed crash durability. Retry the
			// full flush later and retain the previous confirmed save timestamp.
			m.persistence.ErrorCode = "state_durability_uncertain"
			return nil
		}
		m.persistence.ErrorCode = "state_save_failed"
		return ErrPersistence
	}
	m.persistence.Healthy = true
	m.persistence.ErrorCode = ""
	m.persistence.LastSavedAt = cloneTime(&state.SavedAt)
	m.dirty = false
	return nil
}

func atomicWrite(path string, data []byte) (bool, error) {
	directory := filepath.Dir(path)
	dir, err := os.Open(directory)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	// Detect unsupported directory synchronization before replacing anything.
	if err := dir.Sync(); err != nil {
		return false, err
	}
	temp, err := os.CreateTemp(directory, ".keyring-*.tmp")
	if err != nil {
		return false, err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return false, err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return false, err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return false, err
	}
	if err := temp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(name, path); err != nil {
		return false, err
	}
	return true, dir.Sync()
}

func (m *Manager) releaseStorage() error {
	if m.lockFile == nil {
		return nil
	}
	err := releaseLock(m.lockFile)
	m.lockFile = nil
	return err
}
