package keyring

import (
	"math"
	"sort"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
)

// Record only updates memory. The periodic writer and Close persist batched
// statistics; a disk failure does not change the audit request's outcome.
func (m *Manager) Record(call Call) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	now := m.now().UTC()
	call = m.sanitizeCallLocked(call, now)
	addCall(&m.totals, call)
	// One logical audit in totals, buckets and recent calls. Count each
	// attempted credential once, including a failure hidden by failover.
	final := call
	if first := call.FailoverFrom; first != nil {
		elapsed := min(max(first.DurationMS, 0), call.DurationMS)
		if index := m.indexLocked(first.KeyID); index >= 0 {
			addCall(&m.entries[index].Stats, Call{At: call.At, StatusCode: first.StatusCode, DurationMS: elapsed})
		}
		final.DurationMS -= elapsed
		call.FailoverFrom = nil
	}
	if index := m.indexLocked(final.KeyID); index >= 0 {
		addCall(&m.entries[index].Stats, final)
	}
	if !call.At.Before(now.Add(-RetentionDays * 24 * time.Hour)) {
		m.recent = append(m.recent, call)
	}
	hour := call.At.Truncate(time.Hour)
	oldestHour := now.Truncate(time.Hour).Add(-(BucketLimit - 1) * time.Hour)
	if !hour.Before(oldestHour) && !hour.After(now) {
		found := false
		for i := range m.buckets {
			if m.buckets[i].Hour.Equal(hour) {
				addCall(&m.buckets[i].Stats, call)
				found = true
				break
			}
		}
		if !found {
			bucket := Bucket{Hour: hour}
			addCall(&bucket.Stats, call)
			m.buckets = append(m.buckets, bucket)
		}
	}
	m.pruneLocked(now)
	m.changedLocked(now)
}

func (m *Manager) sanitizeCallLocked(call Call, now time.Time) Call {
	if call.At.IsZero() || call.At.After(now) {
		call.At = now
	}
	call.At = call.At.UTC()
	if !validIdentifier(call.RequestID, 128) || m.containsSecretLocked(call.RequestID) {
		call.RequestID = ""
	}
	if !validIdentifier(call.UpstreamRequestID, 128) || m.containsSecretLocked(call.UpstreamRequestID) {
		call.UpstreamRequestID = ""
	}
	switch call.UsageStatus {
	case "reported", "missing", "invalid":
	default:
		call.UsageStatus = ""
	}
	// Snapshot and Record both pass through here. Own the slice, recheck
	// persisted values and never accept arbitrary question names or text.
	raw := call.Diagnostics
	call.Diagnostics = nil
	if len(raw) > 0 {
		n := min(len(raw), bridge.MaxDiagnostics)
		call.Diagnostics = make([]bridge.AnswerDiagnostic, 0, n)
		for _, item := range raw[:n] {
			if safe, ok := bridge.SanitizeDiagnostic(item); ok {
				call.Diagnostics = append(call.Diagnostics, safe)
			}
		}
	}
	if _, ok := keyNumber(call.KeyID); !ok {
		call.KeyID = ""
	}
	if len(call.Model) > 256 || !validKey(call.Model) || m.containsSecretLocked(call.Model) {
		call.Model = ""
	}
	if !validIdentifier(call.ErrorCode, 128) || m.containsSecretLocked(call.ErrorCode) {
		call.ErrorCode = ""
	}
	if call.StatusCode < 100 || call.StatusCode > 599 {
		call.StatusCode = 0
	}
	if call.UpstreamStatusCode < 100 || call.UpstreamStatusCode > 599 {
		call.UpstreamStatusCode = 0
	}
	call.DurationMS = max(0, call.DurationMS)
	call.UpstreamDurationMS = max(0, call.UpstreamDurationMS)
	call.InputTokens, call.OutputTokens = max(0, call.InputTokens), max(0, call.OutputTokens)
	call.CachedTokens, call.CacheWriteTokens = max(0, call.CachedTokens), max(0, call.CacheWriteTokens)
	call.QuestionCount, call.RequestBytes = max(0, call.QuestionCount), max(0, call.RequestBytes)
	call.AnsweredCount = min(call.QuestionCount, max(0, call.AnsweredCount))
	call.RefusalCount = min(call.QuestionCount-call.AnsweredCount, max(0, call.RefusalCount))
	return call
}

func (m *Manager) pruneLocked(now time.Time) {
	oldRecent, oldBuckets := len(m.recent), len(m.buckets)
	cutoff := now.Add(-RetentionDays * 24 * time.Hour)
	recent := m.recent[:0]
	for _, call := range m.recent {
		if !call.At.Before(cutoff) && !call.At.After(now) {
			recent = append(recent, call)
		}
	}
	clear(m.recent[len(recent):])
	m.recent = recent
	sort.SliceStable(m.recent, func(i, j int) bool { return m.recent[i].At.After(m.recent[j].At) })
	if len(m.recent) > RecentLimit {
		clear(m.recent[RecentLimit:])
		m.recent = m.recent[:RecentLimit]
	}
	if cap(m.recent) > 2*RecentLimit {
		m.recent = append([]Call(nil), m.recent...)
	}
	oldestHour := now.Truncate(time.Hour).Add(-(BucketLimit - 1) * time.Hour)
	buckets := m.buckets[:0]
	for _, bucket := range m.buckets {
		if !bucket.Hour.Before(oldestHour) && !bucket.Hour.After(now) {
			buckets = append(buckets, bucket)
		}
	}
	clear(m.buckets[len(buckets):])
	m.buckets = buckets
	sort.Slice(m.buckets, func(i, j int) bool { return m.buckets[i].Hour.Before(m.buckets[j].Hour) })
	if len(m.buckets) > BucketLimit {
		discarded := len(m.buckets) - BucketLimit
		clear(m.buckets[:discarded])
		m.buckets = m.buckets[discarded:]
	}
	if cap(m.buckets) > 2*BucketLimit {
		m.buckets = append([]Bucket(nil), m.buckets...)
	}
	if len(m.recent) != oldRecent || len(m.buckets) != oldBuckets {
		m.changedLocked(now)
	}
}

func addCall(stats *Stats, call Call) {
	stats.Requests = saturatingAdd(stats.Requests, 1)
	if call.StatusCode >= 200 && call.StatusCode < 300 {
		stats.Successes = saturatingAdd(stats.Successes, 1)
	} else {
		stats.Failures = saturatingAdd(stats.Failures, 1)
	}
	stats.InputTokens = saturatingAdd(stats.InputTokens, call.InputTokens)
	stats.OutputTokens = saturatingAdd(stats.OutputTokens, call.OutputTokens)
	stats.TotalDurationMS = saturatingAdd(stats.TotalDurationMS, call.DurationMS)
	if stats.LastUsedAt == nil || call.At.After(*stats.LastUsedAt) {
		at := call.At
		stats.LastUsedAt = &at
	}
}

func saturatingAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func validStats(stats Stats) bool {
	return stats.Requests >= 0 && stats.Successes >= 0 && stats.Failures >= 0 && stats.InputTokens >= 0 && stats.OutputTokens >= 0 && stats.TotalDurationMS >= 0
}

func cloneStats(stats Stats) Stats {
	stats.LastUsedAt = cloneTime(stats.LastUsedAt)
	return stats
}

func cloneTime(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	copy := *at
	return &copy
}
