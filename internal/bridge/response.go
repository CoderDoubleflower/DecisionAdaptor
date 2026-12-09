package bridge

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// DecodeResponse returns success only if every requested name has exactly one
// valid predicate answer. Partial results and refusals never become safe scores.
func DecodeResponse(data []byte, questions []DecisionQuestion) (*SystemOneResponse, UsageDetails, error) {
	fail := func(code, message string) (*SystemOneResponse, UsageDetails, error) {
		return nil, UsageDetails{}, invalid(code, message)
	}
	if err := validateJSON(data); err != nil {
		return fail("upstream_invalid_json", "Upstream returned invalid or ambiguous JSON")
	}
	fields, err := object(data)
	if err != nil {
		return fail("upstream_invalid_response", "Upstream response must be an object")
	}
	for _, key := range []string{"error", "refusal"} {
		if raw, ok := fields[key]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fail("upstream_invalid_response", "Upstream did not return a complete decision")
		}
	}
	model, err := stringValue(fields["model"])
	if err != nil || strings.TrimSpace(model) == "" {
		return fail("upstream_invalid_response", "Upstream response is missing its model")
	}
	var answers []json.RawMessage
	if err := json.Unmarshal(fields["answers"], &answers); err != nil || len(answers) != len(questions) || len(questions) == 0 {
		return fail("upstream_invalid_answers", "Upstream must answer every requested question")
	}
	expected := make(map[string]struct{}, len(questions))
	for _, question := range questions {
		if strings.TrimSpace(question.Name) == "" {
			return fail("upstream_invalid_answers", "Expected question names are invalid")
		}
		if _, duplicate := expected[question.Name]; duplicate {
			return fail("upstream_invalid_answers", "Expected question names are duplicated")
		}
		expected[question.Name] = struct{}{}
	}
	result := &SystemOneResponse{Model: model, Answers: make(map[string]SystemOneAnswer, len(questions))}
	for _, raw := range answers {
		answer, err := object(raw)
		if err != nil {
			return fail("upstream_invalid_answers", "Upstream returned an invalid answer")
		}
		name, err := stringValue(answer["name"])
		if err != nil || strings.TrimSpace(name) == "" {
			return fail("upstream_invalid_answers", "Upstream answer is missing its name")
		}
		if _, ok := expected[name]; !ok {
			return fail("upstream_invalid_answers", "Upstream returned an unknown question name")
		}
		if _, duplicate := result.Answers[name]; duplicate {
			return fail("upstream_invalid_answers", "Upstream returned a duplicate question name")
		}
		kind, err := stringValue(answer["type"])
		if kind == "refusal" {
			return fail("upstream_refusal", "Upstream refused to answer a question")
		}
		if rawRefusal, present := answer["refusal"]; present && !bytes.Equal(bytes.TrimSpace(rawRefusal), []byte("null")) {
			return fail("upstream_refusal", "Upstream refused to answer a question")
		}
		if err != nil || kind != "predicate" {
			return fail("upstream_invalid_answers", "Upstream returned an unsupported answer type")
		}
		probability := bytes.TrimSpace(answer["probability"])
		if !validProbability(probability) {
			return fail("upstream_invalid_probability", "Upstream probability must be a number between 0 and 1")
		}
		result.Answers[name] = SystemOneAnswer{Type: "noul", Noul: json.Number(probability)}
	}
	usage, details, err := decodeUsage(fields["usage"])
	if err != nil {
		return fail("upstream_invalid_usage", "Upstream returned invalid token usage")
	}
	result.Usage = usage
	return result, details, nil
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

func decodeUsage(raw json.RawMessage) (Usage, UsageDetails, error) {
	var usage Usage
	var details UsageDetails
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return usage, details, nil // Usage is not used for risk decisions.
	}
	fields, err := object(raw)
	if err != nil {
		return usage, details, err
	}
	if usage.InputTokens, err = tokenCount(fields["input_tokens"]); err != nil {
		return usage, details, err
	}
	if usage.OutputTokens, err = tokenCount(fields["output_tokens"]); err != nil {
		return usage, details, err
	}
	if rawDetails, ok := fields["input_tokens_details"]; ok && !bytes.Equal(bytes.TrimSpace(rawDetails), []byte("null")) {
		fields, err := object(rawDetails)
		if err != nil {
			return usage, details, err
		}
		if details.CachedTokens, err = tokenCount(fields["cached_tokens"]); err != nil {
			return usage, details, err
		}
		if details.CacheWriteTokens, err = tokenCount(fields["cache_write_tokens"]); err != nil {
			return usage, details, err
		}
	}
	return usage, details, nil
}

func tokenCount(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 {
		return 0, nil
	}
	var count *int64
	if err := json.Unmarshal(raw, &count); err != nil || count == nil || *count < 0 {
		return 0, errJSON
	}
	return *count, nil
}
