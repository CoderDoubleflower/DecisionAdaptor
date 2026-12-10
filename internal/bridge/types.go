// Package bridge converts the text-only System One audit protocol into
// Decisions requests and validates complete Decisions responses.
package bridge

import "encoding/json"

const MaxQuestions = 400

// ValidationError contains only fixed messages, never request or response data.
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func invalid(code, message string) error {
	return &ValidationError{Code: code, Message: message}
}

type DecisionRequest struct {
	Model     string             `json:"model"`
	Input     string             `json:"input"`
	Questions []DecisionQuestion `json:"questions"`
}

type DecisionQuestion struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
}

type SystemOneResponse struct {
	Model   string                     `json:"model"`
	Answers map[string]SystemOneAnswer `json:"answers"`
	Usage   Usage                      `json:"usage"`
}

type SystemOneAnswer struct {
	Type string `json:"type"`
	// Number retains the upstream decimal without rounding or normalization.
	Noul json.Number `json:"noul"`
}

type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

type UsageDetails struct {
	CachedTokens     int64 `json:"cached_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
}

// ResponseMetadata describes a complete or unsuccessful upstream attempt.
// These fields are internal and never change the System One wire format.
type ResponseMetadata struct {
	Usage
	UsageDetails
	UsageStatus   string             `json:"usage_status"`
	AnsweredCount int                `json:"answered_count"`
	RefusalCount  int                `json:"refusal_count"`
	Diagnostics   []AnswerDiagnostic `json:"diagnostics,omitempty"`
}

const MaxDiagnostics = 16

// AnswerDiagnostic deliberately has no free-form reason or upstream name.
type AnswerDiagnostic struct {
	Category       string `json:"category"`
	Source         string `json:"source"`
	FieldType      string `json:"field_type"`
	FieldEmpty     bool   `json:"field_empty"`
	HasProbability bool   `json:"has_probability"`
	Refused        bool   `json:"refused"`
}
