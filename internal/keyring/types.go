// Package keyring manages upstream credentials and private audit metadata.
// Public snapshots never include credential values or credential suffixes.
package keyring

import (
	"errors"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
)

var (
	ErrNotFound    = errors.New("key not found")
	ErrDuplicate   = errors.New("key already exists")
	ErrLimit       = errors.New("key limit reached")
	ErrInvalidKey  = errors.New("invalid upstream key")
	ErrInvalidName = errors.New("invalid key name")
	ErrPersistence = errors.New("key state could not be persisted")
)

const (
	MaxKeys       = 128
	RetentionDays = 7
	RecentLimit   = 500
	BucketLimit   = 168
)

type Options struct {
	Path          string
	InitialKeys   []string
	ForbiddenKeys []string
	Cooldown      time.Duration
	Now           func() time.Time
}

// Lease identifies a specific administrative revision of an upstream key.
// Its Secret is for the outbound Authorization header only; never serialize it.
type Lease struct {
	ID       string `json:"-"`
	Secret   string `json:"-"`
	Revision uint64 `json:"-"`
}

type Stats struct {
	Requests        int64      `json:"requests"`
	Successes       int64      `json:"successes"`
	Failures        int64      `json:"failures"`
	InputTokens     int64      `json:"input_tokens"`
	OutputTokens    int64      `json:"output_tokens"`
	TotalDurationMS int64      `json:"total_duration_ms"`
	LastUsedAt      *time.Time `json:"last_used_at"`
}

type Bucket struct {
	Hour time.Time `json:"hour"`
	Stats
}

type KeyView struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Enabled       bool       `json:"enabled"`
	Status        string     `json:"status"`
	Current       bool       `json:"current"`
	CooldownUntil *time.Time `json:"cooldown_until"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	Stats         Stats      `json:"stats"`
}

// FailedAttempt describes the first leg of a two-key audit. It has no
// score or usage because the upstream returned an HTTP error.
type FailedAttempt struct {
	KeyID      string `json:"key_id"`
	StatusCode int    `json:"status_code"`
	DurationMS int64  `json:"duration_ms"`
}

// Call holds audit metadata only. It intentionally has no text, rule, header,
// address, or credential fields. Record additionally sanitizes string fields.
type Call struct {
	FailoverFrom       *FailedAttempt            `json:"-"` // Per-key accounting only, not persisted.
	RequestID          string                    `json:"request_id"`
	UpstreamRequestID  string                    `json:"upstream_request_id,omitempty"`
	At                 time.Time                 `json:"at"`
	KeyID              string                    `json:"key_id"`
	Model              string                    `json:"model"`
	StatusCode         int                       `json:"status_code"`
	UpstreamStatusCode int                       `json:"upstream_status_code"`
	DurationMS         int64                     `json:"duration_ms"`
	UpstreamDurationMS int64                     `json:"upstream_duration_ms"`
	InputTokens        int64                     `json:"input_tokens"`
	OutputTokens       int64                     `json:"output_tokens"`
	CachedTokens       int64                     `json:"cached_tokens"`
	CacheWriteTokens   int64                     `json:"cache_write_tokens"`
	UsageStatus        string                    `json:"usage_status,omitempty"`
	QuestionCount      int                       `json:"question_count"`
	AnsweredCount      int                       `json:"answered_count"`
	RefusalCount       int                       `json:"refusal_count"`
	Diagnostics        []bridge.AnswerDiagnostic `json:"diagnostics,omitempty"`
	RequestBytes       int                       `json:"request_bytes"`
	ErrorCode          string                    `json:"error_code"`
}

type Persistence struct {
	Enabled     bool       `json:"enabled"`
	Healthy     bool       `json:"healthy"`
	LastSavedAt *time.Time `json:"last_saved_at"`
	ErrorCode   string     `json:"error_code"`
}

type Snapshot struct {
	Keys          []KeyView   `json:"keys"`
	Totals        Stats       `json:"totals"`
	Recent        []Call      `json:"recent"`
	Buckets       []Bucket    `json:"buckets"`
	ActiveKeyID   string      `json:"active_key_id"`
	UpdatedAt     time.Time   `json:"updated_at"`
	StartedAt     time.Time   `json:"started_at"`
	RetentionDays int         `json:"retention_days"`
	RecentLimit   int         `json:"recent_limit"`
	Persistence   Persistence `json:"persistence"`
}
