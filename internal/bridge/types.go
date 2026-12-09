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
	CachedTokens     int64
	CacheWriteTokens int64
}
