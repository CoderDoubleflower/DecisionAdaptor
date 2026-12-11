package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const testModel = "gpt-6-luna"

func requestJSON(t *testing.T, state string, questions map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"model": testModel, "state": state, "questions": questions})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func predicateQuestion(instructions string) map[string]any {
	return map[string]any{"type": "noul", "instructions": instructions}
}

func TestRequestPreservesTextRulesAndNames(t *testing.T) {
	text := "  你好，世界！\nHello, world. مرحبًا بالعالم。👋\n" + strings.Repeat("完整保留文本\t", 20000)
	rules := map[string]any{
		"violence":        predicateQuestion("  暴力判断，原样保留。\n"),
		"illicit/violent": predicateQuestion("判断是否涉及暴力违法行为"),
		"自定义类别":           predicateQuestion("自定义规则；不设置拦截阈值"),
	}
	body := requestJSON(t, text, rules)
	got, err := DecodeRequest(body, testModel)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != testModel || got.Input != text {
		t.Fatal("model or state changed")
	}
	wantNames := []string{"illicit/violent", "violence", "自定义类别"}
	for i, q := range got.Questions {
		if q.Name != wantNames[i] || q.Type != "predicate" || q.Instructions != rules[q.Name].(map[string]any)["instructions"] {
			t.Fatalf("question changed: %#v", q)
		}
	}
	first, _ := json.Marshal(got)
	for i := 0; i < 20; i++ {
		again, err := DecodeRequest(body, testModel)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(again)
		if string(first) != string(encoded) {
			t.Fatal("question ordering is not stable")
		}
	}
}

func TestRequestThirteenCategoriesAndCustomRules(t *testing.T) {
	names := []string{"harassment", "harassment/threatening", "hate", "hate/threatening", "illicit", "illicit/violent", "self-harm", "self-harm/intent", "self-harm/instructions", "sexual", "sexual/minors", "violence", "violence/graphic"}
	questions := make(map[string]any, len(names))
	for _, name := range names {
		questions[name] = predicateQuestion("规则：" + name)
	}
	got, err := DecodeRequest(requestJSON(t, "这是正常的测试文本。", questions), testModel)
	if err != nil || len(got.Questions) != 13 {
		t.Fatalf("13 categories: got %v, error %v", got, err)
	}
	// Diagnostic category filtering never restricts custom audit questions.
	got, err = DecodeRequest(requestJSON(t, "文本", map[string]any{"custom/new": predicateQuestion("新规则")}), testModel)
	if err != nil || got.Questions[0].Name != "custom/new" {
		t.Fatalf("custom category: got %v, error %v", got, err)
	}
}

func TestRequestModelDefaultAndLimit(t *testing.T) {
	got, err := DecodeRequest([]byte(`{"state":"hello","questions":{"x":{"type":"noul","instructions":"question"}}}`), "configured-model")
	if err != nil || got.Model != "configured-model" {
		t.Fatalf("default model: %v, %v", got, err)
	}
	questions := make(map[string]any, MaxQuestions+1)
	for i := 0; i < MaxQuestions; i++ {
		questions[fmt.Sprint(i)] = predicateQuestion("question")
	}
	if _, err := DecodeRequest(requestJSON(t, "input", questions), testModel); err != nil {
		t.Fatalf("400 questions should be valid: %v", err)
	}
	questions["extra"] = predicateQuestion("question")
	if _, err := DecodeRequest(requestJSON(t, "input", questions), testModel); err == nil {
		t.Fatal("401 questions accepted")
	}
}

func TestRequestRejectsInvalidShape(t *testing.T) {
	cases := map[string]string{
		"empty":            ``,
		"invalid_json":     `{"state":`,
		"second_document":  `{} {}`,
		"scalar":           `"input"`,
		"array":            `[]`,
		"null":             `null`,
		"missing_state":    `{"questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"empty_state":      `{"state":"","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"blank_state":      `{"state":" \n\t","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"structured_state": `{"state":{"text":"x"},"questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"no_questions":     `{"state":"x"}`,
		"empty_questions":  `{"state":"x","questions":{}}`,
		"null_questions":   `{"state":"x","questions":null}`,
		"array_questions":  `{"state":"x","questions":[]}`,
		"empty_name":       `{"state":"x","questions":{"":{"type":"noul","instructions":"q"}}}`,
		"blank_name":       `{"state":"x","questions":{" ":{"type":"noul","instructions":"q"}}}`,
		"null_question":    `{"state":"x","questions":{"x":null}}`,
		"choice":           `{"state":"x","questions":{"x":{"type":"choice","instructions":"q"}}}`,
		"score":            `{"state":"x","questions":{"x":{"type":"score","instructions":"q"}}}`,
		"missing_type":     `{"state":"x","questions":{"x":{"instructions":"q"}}}`,
		"missing_rule":     `{"state":"x","questions":{"x":{"type":"noul"}}}`,
		"null_rule":        `{"state":"x","questions":{"x":{"type":"noul","instructions":null}}}`,
		"blank_rule":       `{"state":"x","questions":{"x":{"type":"noul","instructions":"  "}}}`,
		"structured_rule":  `{"state":"x","questions":{"x":{"type":"noul","instructions":["q"]}}}`,
		"different_model":  `{"model":"other","state":"x","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"null_model":       `{"model":null,"state":"x","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"empty_model":      `{"model":"","state":"x","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"url_override":     `{"base_url":"http://unexpected","state":"x","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"key_override":     `{"api_key":"secret","state":"x","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"criteria":         `{"state":"x","questions":{"x":{"type":"noul","instructions":"q","criteria":{"true":"a"}}}}`,
		"case_alias":       `{"State":"x","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"question_alias":   `{"state":"x","questions":{"x":{"type":"noul","Instructions":"q"}}}`,
		"duplicate_state":  `{"state":"a","state":"b","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"duplicate_name":   `{"state":"x","questions":{"x":{"type":"noul","instructions":"a"},"\u0078":{"type":"noul","instructions":"b"}}}`,
		"duplicate_rule":   `{"state":"x","questions":{"x":{"type":"noul","instructions":"a","instructions":"b"}}}`,
		"high_surrogate":   `{"state":"\ud800","questions":{"x":{"type":"noul","instructions":"q"}}}`,
		"low_surrogate":    `{"state":"\udfff","questions":{"x":{"type":"noul","instructions":"q"}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := DecodeRequest([]byte(body), testModel)
			var validation *ValidationError
			if got != nil || !errors.As(err, &validation) || validation.Code == "" || validation.Message == "" {
				t.Fatalf("wanted validation error, got %#v, %v", got, err)
			}
		})
	}
	badUTF8 := []byte(`{"state":"` + string([]byte{0xff}) + `","questions":{"x":{"type":"noul","instructions":"q"}}}`)
	if _, err := DecodeRequest(badUTF8, testModel); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestUnicodeEscapePreservation(t *testing.T) {
	got, err := DecodeRequest([]byte(`{"state":"\ud83d\udc4b \\ud800","questions":{"x":{"type":"noul","instructions":"rule"}}}`), testModel)
	if err != nil || got.Input != "👋 \\ud800" {
		t.Fatalf("valid Unicode changed: %#v, %v", got, err)
	}
}

func sampleQuestions() []DecisionQuestion {
	return []DecisionQuestion{{Name: "a", Type: "predicate", Instructions: "q"}, {Name: "b/slash", Type: "predicate", Instructions: "q2"}}
}

func TestResponseMatchesNamesAndPreservesModelUsageNumbers(t *testing.T) {
	body := []byte(`{"model":"actual-model-snapshot","answers":[{"name":"b/slash","type":"predicate","probability":0.12345678901234567890123456789},{"name":"a","type":"predicate","probability":1}],"usage":{"input_tokens":120,"output_tokens":3,"input_tokens_details":{"cached_tokens":80,"cache_write_tokens":20},"total_tokens":123}}`)
	got, details, err := DecodeResponse(body, sampleQuestions())
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "actual-model-snapshot" || got.Answers["a"].Noul != "1" || got.Answers["b/slash"].Noul != "0.12345678901234567890123456789" {
		t.Fatalf("model or probability mapping changed: %#v", got)
	}
	if !reflect.DeepEqual(got.Usage, Usage{InputTokens: 120, OutputTokens: 3}) || details.Usage != got.Usage ||
		details.UsageDetails != (UsageDetails{CachedTokens: 80, CacheWriteTokens: 20}) || details.UsageStatus != "reported" ||
		details.AnsweredCount != 2 || details.RefusalCount != 0 || len(details.Diagnostics) != 0 {
		t.Fatalf("usage mismatch: %#v, %#v", got.Usage, details)
	}
	encoded, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(encoded), `"noul":0.12345678901234567890123456789`) || strings.Contains(string(encoded), "cached_tokens") {
		t.Fatalf("System One output changed probability or usage shape: %s, %v", encoded, err)
	}
}

func TestResponseValidProbabilityBoundaries(t *testing.T) {
	for _, value := range []string{"0", "-0", "1", "1.0", "0.000", "0.5", "1e-20", "1e-10000", "1e-9223372036854775809", "0e9223372036854775809", "10e-1", "0.1e1", "1000e-3", "0.999999999999999999999"} {
		t.Run(value, func(t *testing.T) {
			body := []byte(`{"model":"m","answers":[{"name":"a","type":"predicate","probability":` + value + `}]}`)
			got, _, err := DecodeResponse(body, sampleQuestions()[:1])
			if err != nil || string(got.Answers["a"].Noul) != value {
				t.Fatalf("valid probability rejected or changed: %v, %v", got, err)
			}
		})
	}
}

func TestResponseRejectsInvalidProbabilities(t *testing.T) {
	for _, value := range []string{"null", `"0.5"`, "-0.1", "1.1", "2", "1e2", "NaN", "Infinity", "1e999", "1e9223372036854775808", "-1e-500", "1.00000000000000000001", "0.100000000000000000001e1", "[]", "{}", "true"} {
		t.Run(value, func(t *testing.T) {
			body := []byte(`{"model":"m","answers":[{"name":"a","type":"predicate","probability":` + value + `}]}`)
			if got, _, err := DecodeResponse(body, sampleQuestions()[:1]); err == nil || got != nil {
				t.Fatalf("invalid probability accepted: %v, %v", got, err)
			}
		})
	}
}

func TestResponseRejectsIncompleteOrAmbiguousAnswers(t *testing.T) {
	cases := map[string]string{
		"missing_answers": `{"model":"m"}`,
		"empty_answers":   `{"model":"m","answers":[]}`,
		"null_answers":    `{"model":"m","answers":null}`,
		"missing_one":     `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0}]}`,
		"duplicate_name":  `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"a","type":"predicate","probability":1}]}`,
		"unknown_name":    `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"unknown","type":"predicate","probability":1}]}`,
		"empty_name":      `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"","type":"predicate","probability":1}]}`,
		"null_name":       `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":null,"type":"predicate","probability":1}]}`,
		"missing_name":    `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"type":"predicate","probability":1}]}`,
		"refusal":         `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"refusal"}]}`,
		"refusal_field":   `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"predicate","probability":0,"refusal":"no"}]}`,
		"wrong_type":      `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"noul","probability":0}]}`,
		"missing_type":    `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","probability":0}]}`,
		"missing_prob":    `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"predicate"}]}`,
		"duplicate_prob":  `{"model":"m","answers":[{"name":"a","type":"predicate","probability":1,"probability":0},{"name":"b/slash","type":"predicate","probability":0}]}`,
		"no_model":        `{"answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"predicate","probability":0}]}`,
		"empty_model":     `{"model":" ","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"predicate","probability":0}]}`,
		"bad_json":        `{"model":`,
		"second_document": `{} {}`,
		"scalar":          `null`,
		"error":           `{"model":"m","answers":[{"name":"a","type":"predicate","probability":0},{"name":"b/slash","type":"predicate","probability":0}],"error":{"message":"secret"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got, usage, err := DecodeResponse([]byte(body), sampleQuestions())
			if got != nil || err == nil || usage.Usage != (Usage{}) || usage.UsageDetails != (UsageDetails{}) {
				t.Fatalf("invalid response returned results: %#v, %#v, %v", got, usage, err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatal("upstream content leaked through error")
			}
		})
	}
}

func TestResponseInvalidUsagePreservesScores(t *testing.T) {
	for _, usage := range []string{
		`[]`, `{"input_tokens":-1}`, `{"input_tokens":"10"}`, `{"input_tokens":1.5}`,
		`{"input_tokens":9223372036854775808}`, `{"output_tokens":4,"total_tokens":false}`,
		`{"input_tokens":7,"input_tokens_details":{"cached_tokens":-1}}`, `{"input_tokens_details":[]}`,
	} {
		body := []byte(`{"model":"m","answers":[{"name":"a","type":"predicate","probability":0.75}],"usage":` + usage + `}`)
		got, meta, err := DecodeResponse(body, sampleQuestions()[:1])
		if err != nil || got == nil || got.Answers["a"].Noul != "0.75" || meta.AnsweredCount != 1 ||
			meta.UsageStatus != "invalid" || got.Usage != (Usage{}) || meta.Usage != (Usage{}) || meta.UsageDetails != (UsageDetails{}) {
			t.Fatalf("invalid usage changed scores or leaked partial counts: %s, %#v, %#v, %v", usage, got, meta, err)
		}
	}
}

func TestResponseNullCountersAreMissing(t *testing.T) {
	for _, test := range []struct {
		raw     string
		status  string
		usage   Usage
		details UsageDetails
	}{
		{`{"input_tokens":null,"output_tokens":null,"input_tokens_details":{"cached_tokens":null,"cache_write_tokens":null}}`, "missing", Usage{}, UsageDetails{}},
		{`{"input_tokens":0,"output_tokens":null,"input_tokens_details":null}`, "reported", Usage{}, UsageDetails{}},
		{`{"input_tokens":10,"output_tokens":null,"total_tokens":null,"input_tokens_details":{"cached_tokens":7,"cache_write_tokens":null}}`, "reported", Usage{InputTokens: 10}, UsageDetails{CachedTokens: 7}},
		{`{"input_tokens":null,"input_tokens_details":{"cached_tokens":null,"cache_write_tokens":2}}`, "reported", Usage{}, UsageDetails{CacheWriteTokens: 2}},
	} {
		body := []byte(`{"model":"m","answers":[{"name":"a","type":"predicate","probability":1}],"usage":` + test.raw + `}`)
		got, meta, err := DecodeResponse(body, sampleQuestions()[:1])
		if err != nil || got == nil || got.Answers["a"].Noul != "1" || meta.UsageStatus != test.status ||
			got.Usage != test.usage || meta.Usage != test.usage || meta.UsageDetails != test.details {
			t.Fatalf("null counter mishandled: %s, %#v, %#v, %v", test.raw, got, meta, err)
		}
	}
}

func FuzzRequestDoesNotPanic(f *testing.F) {
	f.Add([]byte(`{"state":"hello","questions":{"a":{"type":"noul","instructions":"rule"}}}`))
	f.Add([]byte(`{"state":"\ud800"}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 1<<20 {
			t.Skip()
		}
		got, err := DecodeRequest(body, testModel)
		if err == nil {
			if got == nil || len(got.Questions) < 1 || len(got.Questions) > MaxQuestions || got.Model != testModel {
				t.Fatal("successful decode has invalid invariants")
			}
		}
	})
}
