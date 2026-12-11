package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func assertDecisionFailure(t *testing.T, body string, questions []DecisionQuestion, code string) ResponseMetadata {
	t.Helper()
	result, meta, err := DecodeResponse([]byte(body), questions)
	var invalid *ValidationError
	if result != nil || !errors.As(err, &invalid) || invalid.Code != code {
		t.Fatalf("expected %s without scores, got %#v and %#v", code, result, err)
	}
	encoded, marshalErr := json.Marshal(meta)
	if marshalErr != nil || strings.Contains(string(encoded), "secret") || strings.Contains(invalid.Message, "secret") {
		t.Fatal("response details escaped into diagnostic metadata or a public error")
	}
	return meta
}

func TestRefusalRetainsUsageAndEveryAnswerWithoutScores(t *testing.T) {
	questions := []DecisionQuestion{{Name: "hate/threatening"}, {Name: "secret-question"}, {Name: "response"}, {Name: "violence"}}
	body := `{"model":"m","answers":[
		{"name":"secret-question","type":"refusal","refusal":"secret-reason"},
		{"name":"violence","type":"predicate","probability":0},
		{"name":"response","type":"predicate","refusal":true,"probability":null},
		{"name":"hate/threatening","type":"predicate","refusal":"secret-another","probability":0.1}
	],"usage":{"input_tokens":23,"output_tokens":0,"input_tokens_details":{"cached_tokens":10,"cache_write_tokens":2}}}`
	meta := assertDecisionFailure(t, body, questions, "upstream_refusal")
	if meta.AnsweredCount != 1 || meta.RefusalCount != 3 || meta.UsageStatus != "reported" ||
		meta.InputTokens != 23 || meta.OutputTokens != 0 || meta.CachedTokens != 10 || meta.CacheWriteTokens != 2 {
		t.Fatalf("unexpected refusal counts or usage: %#v", meta)
	}
	want := []AnswerDiagnostic{
		{Category: "custom", Source: "type", FieldType: "string", Refused: true},
		{Category: "custom", Source: "field", FieldType: "boolean", HasProbability: true, Refused: true},
		{Category: "hate/threatening", Source: "field", FieldType: "string", HasProbability: true, Refused: true},
	}
	if len(meta.Diagnostics) != len(want) {
		t.Fatalf("diagnostics: %#v", meta.Diagnostics)
	}
	for i, expected := range want {
		if meta.Diagnostics[i] != expected {
			t.Errorf("diagnostic %d: got %#v, want %#v", i, meta.Diagnostics[i], expected)
		}
	}
}

func TestEmptyRefusalPlaceholdersRequireAValidPredicate(t *testing.T) {
	for _, test := range []struct{ field, shape string }{
		{"", ""}, {`,"refusal":null`, ""}, {`,"refusal":""`, "string"}, {`,"refusal":" \t\n\u3000"`, "string"}, {`,"refusal":false`, "boolean"},
	} {
		body := `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0.125` + test.field + `}]}`
		result, meta, err := DecodeResponse([]byte(body), sampleQuestions()[:1])
		if err != nil || result.Answers["a"].Noul != "0.125" || meta.AnsweredCount != 1 || meta.RefusalCount != 0 || meta.UsageStatus != "missing" {
			t.Fatalf("placeholder %s changed a valid score: %#v, %v", test.field, meta, err)
		}
		if test.shape == "" {
			if len(meta.Diagnostics) != 0 {
				t.Fatalf("normal answer produced a diagnostic: %#v", meta)
			}
		} else {
			expected := AnswerDiagnostic{Category: "custom", Source: "field", FieldType: test.shape, FieldEmpty: true, HasProbability: true}
			if len(meta.Diagnostics) != 1 || meta.Diagnostics[0] != expected {
				t.Fatalf("unexpected placeholder diagnostic: %#v", meta)
			}
		}
		assertDecisionFailure(t, strings.Replace(body, `,"probability":0.125`, "", 1), sampleQuestions()[:1], "upstream_invalid_probability")
		assertDecisionFailure(t, strings.Replace(body, `"predicate"`, `"choice"`, 1), sampleQuestions()[:1], "upstream_invalid_answers")
	}
}

func TestExplicitRefusalTypeOverridesEmptyMarkers(t *testing.T) {
	for _, test := range []struct{ field, shape string }{
		{"", "absent"}, {`,"refusal":null`, "null"}, {`,"refusal":false`, "boolean"}, {`,"refusal":""`, "string"},
	} {
		body := `{"model":"m","answers":[{"type":"refusal","name":"a"` + test.field + `}]}`
		meta := assertDecisionFailure(t, body, sampleQuestions()[:1], "upstream_refusal")
		expected := AnswerDiagnostic{Category: "custom", Source: "type", FieldType: test.shape, Refused: true, FieldEmpty: true}
		if meta.RefusalCount != 1 || meta.AnsweredCount != 0 || len(meta.Diagnostics) != 1 || meta.Diagnostics[0] != expected {
			t.Fatalf("wrong type refusal metadata: %#v", meta)
		}
	}
}

func TestExplicitRefusalWithStructuredDetails(t *testing.T) {
	body := `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0.5},{"name":"b/slash","type":"refusal","refusal":{"reason":"secret"}}]}`
	meta := assertDecisionFailure(t, body, sampleQuestions(), "upstream_refusal")
	want := AnswerDiagnostic{Category: "custom", Source: "type", FieldType: "object", Refused: true}
	if meta.AnsweredCount != 1 || meta.RefusalCount != 1 || len(meta.Diagnostics) != 1 || meta.Diagnostics[0] != want {
		t.Fatalf("unexpected structured refusal diagnostics: %#v", meta)
	}
}

func TestMalformedAnswersTakePrecedenceOverRefusals(t *testing.T) {
	prefix := `{"model":"m","answers":[{"name":"a","type":"refusal"},`
	for _, test := range []struct{ answer, code string }{
		{`{"name":"a","type":"predicate","probability":1}`, "upstream_invalid_answers"},
		{`{"name":"unknown","type":"refusal"}`, "upstream_invalid_answers"},
		{`{"name":"b/slash","type":"choice","refusal":true}`, "upstream_invalid_answers"},
		{`{"name":"b/slash","type":"predicate"}`, "upstream_invalid_probability"},
		{`{"name":"b/slash","type":"predicate","probability":null,"refusal":false}`, "upstream_invalid_probability"},
		{`{"name":"b/slash","type":"predicate","probability":1.1,"refusal":true}`, "upstream_invalid_probability"},
		{`{"name":"b/slash","type":"refusal","probability":"0.5"}`, "upstream_invalid_probability"},
		{`{"name":"b/slash","type":"refusal","refusal":{"reason":"secret"},"probability":2}`, "upstream_invalid_probability"},
		{`{"name":"b/slash","type":"refusal","refusal":["secret"]}`, "upstream_invalid_answers"},
	} {
		meta := assertDecisionFailure(t, prefix+test.answer+`],"usage":{"input_tokens":80}}`, sampleQuestions(), test.code)
		if meta.InputTokens != 80 || meta.UsageStatus != "reported" || meta.RefusalCount < 1 {
			t.Fatalf("missing partial metadata: %#v", meta)
		}
	}
	for shape, field := range map[string]string{"array": `["secret"]`, "object": `{"reason":"secret"}`, "number": `0`} {
		body := prefix + `{"name":"b/slash","type":"predicate","probability":0,"refusal":` + field + `}]}`
		meta := assertDecisionFailure(t, body, sampleQuestions(), "upstream_invalid_answers")
		if len(meta.Diagnostics) != 2 || meta.Diagnostics[1].FieldType != shape || meta.Diagnostics[1].Refused {
			t.Fatalf("unexpected malformed field diagnostics: %#v", meta)
		}
	}
}

func TestResponseLevelRefusalAndErrors(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","refusal":"secret-reason"}`,
		`{"model":"m","refusal":"secret-reason","answers":null}`,
		`{"model":"m","refusal":true,"answers":null}`,
		`{"model":"m","refusal":true,"answers":[]}`,
		`{"model":"m","refusal":"secret-reason","answers":[{"name":"a","type":"predicate","probability":1}]}`,
	} {
		meta := assertDecisionFailure(t, body, sampleQuestions()[:1], "upstream_refusal")
		if meta.RefusalCount != 0 || len(meta.Diagnostics) != 1 || meta.Diagnostics[0].Category != "response" || meta.Diagnostics[0].Source != "field" || !meta.Diagnostics[0].Refused {
			t.Fatalf("response marker counted as an answer: %#v", meta)
		}
	}
	for _, body := range []string{
		`{"refusal":true}`,
		`{"model":"m","refusal":{"reason":"secret"}}`,
		`{"model":"m","error":{"message":"secret"},"refusal":true}`,
	} {
		assertDecisionFailure(t, body, sampleQuestions(), "upstream_invalid_response")
	}
	for _, body := range []string{
		`{"model":"m","refusal":false,"answers":null}`,
		`{"model":"m","refusal":true,"answers":{}}`,
		`{"model":"m","refusal":true,"answers":[{"name":"a","type":"refusal"}]}`,
		`{"model":"m","refusal":false}`,
	} {
		assertDecisionFailure(t, body, sampleQuestions(), "upstream_invalid_answers")
	}
}

func TestInvalidUsageIsDiscardedWithoutHidingRefusal(t *testing.T) {
	body := `{"model":"m","answers":[{"name":"a","type":"refusal","probability":null}],"usage":`
	for _, raw := range []string{
		`{"input_tokens":123,"output_tokens":-1}`,
		`{"input_tokens":123,"output_tokens":2,"input_tokens_details":{"cached_tokens":55,"cache_write_tokens":-1}}`,
		`{"input_tokens":123,"total_tokens":"secret"}`,
	} {
		meta := assertDecisionFailure(t, body+raw+"}", sampleQuestions()[:1], "upstream_refusal")
		if meta.UsageStatus != "invalid" || meta.Usage != (Usage{}) || meta.UsageDetails != (UsageDetails{}) {
			t.Fatalf("bad usage partially retained: %#v", meta)
		}
	}
	for raw, status := range map[string]string{"null": "missing", "{}": "missing", `{"input_tokens":0,"output_tokens":0}`: "reported"} {
		meta := assertDecisionFailure(t, body+raw+"}", sampleQuestions()[:1], "upstream_refusal")
		if meta.UsageStatus != status {
			t.Fatalf("usage %s: got %q", raw, meta.UsageStatus)
		}
	}
}

func TestDiagnosticSamplePrioritizesLateRefusals(t *testing.T) {
	var questions []DecisionQuestion
	var answers []map[string]any
	for i := 0; i < MaxQuestions; i++ {
		name := fmt.Sprintf("secret-question-%d", i)
		questions = append(questions, DecisionQuestion{Name: name})
		answer := map[string]any{"name": name, "type": "predicate", "probability": 0.5, "refusal": false}
		answers = append(answers, answer)
	}
	for _, refused := range []int{2, MaxDiagnostics + 3} {
		for _, answer := range answers[MaxQuestions-refused:] {
			answer["refusal"] = "secret-reason"
		}
		raw, err := json.Marshal(map[string]any{"model": "m", "answers": answers})
		if err != nil {
			t.Fatal(err)
		}
		meta := assertDecisionFailure(t, string(raw), questions, "upstream_refusal")
		if meta.RefusalCount != refused || meta.AnsweredCount != MaxQuestions-refused || len(meta.Diagnostics) != MaxDiagnostics {
			t.Fatalf("sample limit changed full counts: %#v", meta)
		}
		for i, d := range meta.Diagnostics {
			if d.Refused != (i < refused) || d.Category != "custom" {
				t.Fatalf("incorrect diagnostic priority: %#v", meta.Diagnostics)
			}
		}
	}
}

func TestSanitizeDiagnosticAllowlist(t *testing.T) {
	for _, name := range []string{"harassment", "harassment/threatening", "hate", "hate/threatening", "illicit", "illicit/violent", "self-harm", "self-harm/intent", "self-harm/instructions", "sexual", "sexual/minors", "violence", "violence/graphic", "response", "custom"} {
		d := AnswerDiagnostic{Category: name, Source: "field", FieldType: "string", Refused: true}
		if got, ok := SanitizeDiagnostic(d); !ok || got != d {
			t.Errorf("lost known category: %q", name)
		}
	}
	d := AnswerDiagnostic{Category: "secret-question", Source: "type", FieldType: "absent", Refused: true}
	if got, ok := SanitizeDiagnostic(d); !ok || got.Category != "custom" {
		t.Fatal("custom category was exposed")
	}
	for _, d := range []AnswerDiagnostic{{Category: "hate", Source: "secret", FieldType: "null"}, {Category: "custom", Source: "type", FieldType: "secret"}} {
		if got, ok := SanitizeDiagnostic(d); ok || got != (AnswerDiagnostic{}) {
			t.Fatal("untrusted diagnostic enum was exposed")
		}
	}
}
