package bridge

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// DecodeResponse returns scores only when every requested question has one
// valid, non-refused predicate. Usage is independent of the audit outcome.
func DecodeResponse(data []byte, questions []DecisionQuestion) (*SystemOneResponse, ResponseMetadata, error) {
	var meta ResponseMetadata
	if err := validateJSON(data); err != nil {
		return nil, meta, invalid("upstream_invalid_json", "Upstream returned invalid or ambiguous JSON")
	}
	fields, err := object(data)
	if err != nil {
		return nil, meta, invalid("upstream_invalid_response", "Upstream response must be an object")
	}
	meta = decodeUsage(fields["usage"])
	if raw, present := fields["error"]; present && !isNull(raw) {
		return nil, meta, invalid("upstream_invalid_response", "Upstream did not return a complete decision")
	}
	model, err := stringValue(fields["model"])
	if err != nil || strings.TrimSpace(model) == "" {
		return nil, meta, invalid("upstream_invalid_response", "Upstream response is missing its model")
	}
	top, valid := inspectRefusal("response", false, fields["refusal"], false)
	meta.recordDiagnostic(top)
	if !valid {
		return nil, meta, invalid("upstream_invalid_response", "Upstream returned an invalid refusal field")
	}
	if len(questions) == 0 || len(questions) > MaxQuestions {
		return nil, meta, invalid("upstream_invalid_answers", "Expected question count is invalid")
	}
	seen := make(map[string]bool, len(questions))
	for _, question := range questions {
		if strings.TrimSpace(question.Name) == "" {
			return nil, meta, invalid("upstream_invalid_answers", "Expected question names are invalid")
		}
		if _, duplicate := seen[question.Name]; duplicate {
			return nil, meta, invalid("upstream_invalid_answers", "Expected question names are duplicated")
		}
		seen[question.Name] = false
	}
	var answers []json.RawMessage
	if raw, present := fields["answers"]; present {
		if err := json.Unmarshal(raw, &answers); err != nil {
			return nil, meta, invalid("upstream_invalid_answers", "Upstream answers must be an array")
		}
	}
	// A whole-request refusal may omit answers or use null or an empty array.
	// If any answers are returned, all of them must satisfy the contract.
	if top.Refused && len(answers) == 0 {
		return nil, meta, invalid("upstream_refusal", "Upstream refused the decision request")
	}
	if len(answers) != len(questions) {
		return nil, meta, invalid("upstream_invalid_answers", "Upstream must answer every requested question")
	}
	result := &SystemOneResponse{Model: model, Usage: meta.Usage, Answers: make(map[string]SystemOneAnswer, len(questions))}
	var firstErr error
	for _, raw := range answers {
		// A later malformed answer must not be hidden by an earlier refusal.
		if err := decodeAnswer(raw, seen, result.Answers, &meta); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, meta, firstErr
	}
	if top.Refused || meta.RefusalCount != 0 {
		return nil, meta, invalid("upstream_refusal", "Upstream refused to answer a question")
	}
	return result, meta, nil
}

func decodeAnswer(raw json.RawMessage, seen map[string]bool, scores map[string]SystemOneAnswer, meta *ResponseMetadata) error {
	answer, err := object(raw)
	if err != nil {
		return invalid("upstream_invalid_answers", "Upstream returned an invalid answer")
	}
	name, err := stringValue(answer["name"])
	if err != nil || strings.TrimSpace(name) == "" {
		return invalid("upstream_invalid_answers", "Upstream answer is missing its name")
	}
	if duplicate, ok := seen[name]; !ok {
		return invalid("upstream_invalid_answers", "Upstream returned an unknown question name")
	} else if duplicate {
		return invalid("upstream_invalid_answers", "Upstream returned a duplicate question name")
	}
	seen[name] = true
	kind, err := stringValue(answer["type"])
	if err != nil || (kind != "predicate" && kind != "refusal") {
		return invalid("upstream_invalid_answers", "Upstream returned an unsupported answer type")
	}
	probability, present := answer["probability"]
	diagnostic, valid := inspectRefusal(diagnosticCategory(name), kind == "refusal", answer["refusal"], present)
	meta.recordDiagnostic(diagnostic)
	if !valid {
		return invalid("upstream_invalid_answers", "Upstream returned an invalid refusal field")
	}
	probability = bytes.TrimSpace(probability)
	if diagnostic.Refused && (!present || isNull(probability)) {
		return nil
	}
	if !validProbability(probability) {
		return invalid("upstream_invalid_probability", "Upstream probability must be a number between 0 and 1")
	}
	if !diagnostic.Refused {
		scores[name] = SystemOneAnswer{Type: "noul", Noul: json.Number(probability)}
		meta.AnsweredCount++
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// validProbability checks decimal bounds exactly, without converting to binary
// float (which could round 1.00000000000000001 down to 1 or a tiny value to 0).
// The enclosing document has already passed JSON syntax validation.
func validProbability(raw []byte) bool {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return false
	}
	s := string(raw)
	negative := strings.HasPrefix(s, "-")
	if negative {
		s = s[1:]
	}
	mantissa, exponentText := s, "0"
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, exponentText = s[:i], s[i+1:]
	}
	integerDigits := len(mantissa)
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		integerDigits = dot
	}
	digits := strings.ReplaceAll(mantissa, ".", "")
	significant := strings.TrimLeft(digits, "0")
	if significant == "" {
		return true // Includes numeric -0 and zero with any valid exponent.
	}
	if negative {
		return false
	}
	exponent, err := strconv.ParseInt(exponentText, 10, 64)
	if err != nil {
		// A valid JSON exponent can exceed int64. Its sign determines whether
		// this nonzero number is smaller than 1 or larger than 1.
		return strings.HasPrefix(exponentText, "-")
	}
	bound := int64(len(mantissa)) + 1
	if exponent < -bound {
		return true
	}
	if exponent > bound {
		return false
	}
	position := int64(integerDigits) + exponent - int64(len(digits)-len(significant))
	if position < 1 {
		return true
	}
	return position == 1 && significant[0] == '1' && strings.Trim(significant[1:], "0") == ""
}

func absentOrNull(raw json.RawMessage) bool {
	return len(raw) == 0 || isNull(raw)
}

// A malformed counter invalidates the whole usage sample, never the scores.
func decodeUsage(raw json.RawMessage) ResponseMetadata {
	missing := ResponseMetadata{UsageStatus: "missing"}
	bad := ResponseMetadata{UsageStatus: "invalid"}
	if absentOrNull(raw) {
		return missing
	}
	fields, err := object(raw)
	if err != nil {
		return bad
	}
	meta := ResponseMetadata{UsageStatus: "reported"}
	if meta.InputTokens, err = tokenCount(fields["input_tokens"]); err != nil {
		return bad
	}
	if meta.OutputTokens, err = tokenCount(fields["output_tokens"]); err != nil {
		return bad
	}
	if _, err = tokenCount(fields["total_tokens"]); err != nil {
		return bad
	}
	var details map[string]json.RawMessage
	if rawDetails := fields["input_tokens_details"]; !absentOrNull(rawDetails) {
		details, err = object(rawDetails)
		if err != nil {
			return bad
		}
		if meta.CachedTokens, err = tokenCount(details["cached_tokens"]); err != nil {
			return bad
		}
		if meta.CacheWriteTokens, err = tokenCount(details["cache_write_tokens"]); err != nil {
			return bad
		}
	}
	if absentOrNull(fields["input_tokens"]) && absentOrNull(fields["output_tokens"]) &&
		absentOrNull(details["cached_tokens"]) && absentOrNull(details["cache_write_tokens"]) {
		return missing
	}
	return meta
}

func tokenCount(raw json.RawMessage) (int64, error) {
	if absentOrNull(raw) {
		return 0, nil
	}
	var count int64
	if err := json.Unmarshal(raw, &count); err != nil || count < 0 {
		return 0, errJSON
	}
	return count, nil
}
