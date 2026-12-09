package bridge

import (
	"sort"
	"strings"
)

// DecodeRequest accepts the System One shape sent by Sub2API. Unknown fields
// are rejected so unsupported rule fields cannot disappear during conversion.
func DecodeRequest(data []byte, configuredModel string) (*DecisionRequest, error) {
	if err := validateJSON(data); err != nil {
		return nil, invalid("invalid_json", "Request must be unambiguous UTF-8 JSON")
	}
	fields, err := object(data)
	if err != nil {
		return nil, invalid("invalid_request", "Request must be a JSON object")
	}
	if !onlyKeys(fields, "model", "state", "questions") {
		return nil, invalid("unsupported_field", "Request contains an unsupported field")
	}
	if strings.TrimSpace(configuredModel) == "" {
		return nil, invalid("invalid_model", "A configured model is required")
	}
	model := configuredModel
	if raw, present := fields["model"]; present {
		model, err = stringValue(raw)
		if err != nil || model != configuredModel {
			return nil, invalid("unsupported_model", "Requested model must match the configured model")
		}
	}
	state, err := stringValue(fields["state"])
	if err != nil || strings.TrimSpace(state) == "" {
		return nil, invalid("invalid_state", "State must be a non-empty text string")
	}
	questions, err := object(fields["questions"])
	if err != nil || len(questions) < 1 || len(questions) > MaxQuestions {
		return nil, invalid("invalid_questions", "Questions must contain between 1 and 400 entries")
	}
	names := make([]string, 0, len(questions))
	for name := range questions {
		if strings.TrimSpace(name) == "" {
			return nil, invalid("invalid_question_name", "Question names must not be empty")
		}
		names = append(names, name)
	}
	sort.Strings(names)
	result := &DecisionRequest{Model: model, Input: state, Questions: make([]DecisionQuestion, 0, len(names))}
	for _, name := range names {
		question, err := object(questions[name])
		if err != nil {
			return nil, invalid("invalid_question", "Each question must be an object")
		}
		if !onlyKeys(question, "type", "instructions") {
			return nil, invalid("unsupported_field", "Question contains an unsupported field")
		}
		kind, err := stringValue(question["type"])
		if err != nil || kind != "noul" {
			return nil, invalid("unsupported_question_type", "Only noul questions are supported")
		}
		instructions, err := stringValue(question["instructions"])
		if err != nil || strings.TrimSpace(instructions) == "" {
			return nil, invalid("invalid_instructions", "Question instructions must be a non-empty string")
		}
		result.Questions = append(result.Questions, DecisionQuestion{Name: name, Type: "predicate", Instructions: instructions})
	}
	return result, nil
}
