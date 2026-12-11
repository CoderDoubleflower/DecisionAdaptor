package bridge

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Only these public Sub2API category names may appear in diagnostic records.
// This does not restrict the question names accepted by the audit protocol.
func diagnosticCategory(name string) string {
	switch name {
	case "harassment", "harassment/threatening", "hate", "hate/threatening",
		"illicit", "illicit/violent", "self-harm", "self-harm/intent",
		"self-harm/instructions", "sexual", "sexual/minors", "violence", "violence/graphic":
		return name
	default:
		return "custom"
	}
}

// SanitizeDiagnostic also applies to untrusted records loaded from disk.
// An unknown category is safe to aggregate, but unknown enums are discarded.
func SanitizeDiagnostic(d AnswerDiagnostic) (AnswerDiagnostic, bool) {
	if d.Source != "type" && d.Source != "field" {
		return AnswerDiagnostic{}, false
	}
	switch d.FieldType {
	case "absent", "null", "string", "boolean", "object", "array", "number":
	default:
		return AnswerDiagnostic{}, false
	}
	if d.Category != "response" {
		d.Category = diagnosticCategory(d.Category)
	}
	return d, true
}

// inspectRefusal is called after validating JSON. The caller supplies an
// already sanitized category. Never copy the refusal text into the result.
func inspectRefusal(category string, byType bool, raw json.RawMessage, hasProbability bool) (AnswerDiagnostic, bool) {
	d := AnswerDiagnostic{Category: category, Source: "field", HasProbability: hasProbability, Refused: byType}
	if byType {
		d.Source = "type"
	}
	field := bytes.TrimSpace(raw)
	if len(field) == 0 {
		d.FieldType, d.FieldEmpty = "absent", true
		return d, true
	}
	switch field[0] {
	case 'n':
		d.FieldType, d.FieldEmpty = "null", true
	case '"':
		value, err := stringValue(field)
		d.FieldType, d.FieldEmpty = "string", strings.TrimSpace(value) == ""
		if err != nil {
			return d, false
		}
		d.Refused = byType || !d.FieldEmpty
	case 't', 'f':
		d.FieldType, d.FieldEmpty = "boolean", field[0] == 'f'
		d.Refused = byType || !d.FieldEmpty
	case '{':
		// Structured details are unambiguous only with an explicit refusal type.
		d.FieldType = "object"
		return d, byType
	case '[':
		d.FieldType = "array"
		return d, false
	default:
		d.FieldType = "number"
		return d, false
	}
	return d, true
}

// Keep a bounded sample with real refusals first. An early run of harmless
// empty placeholders must never crowd out a later refusal.
func (m *ResponseMetadata) recordDiagnostic(d AnswerDiagnostic) {
	if d.Refused && d.Category != "response" {
		m.RefusalCount++
	}
	if !d.Refused && (d.FieldType == "absent" || d.FieldType == "null") {
		return
	}
	n := len(m.Diagnostics)
	pos := n
	if d.Refused {
		for pos > 0 && !m.Diagnostics[pos-1].Refused {
			pos--
		}
	}
	if pos == MaxDiagnostics {
		return
	}
	if n < MaxDiagnostics {
		m.Diagnostics = append(m.Diagnostics, AnswerDiagnostic{})
	}
	copy(m.Diagnostics[pos+1:], m.Diagnostics[pos:])
	m.Diagnostics[pos] = d
}
