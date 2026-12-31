package public

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestUpstreamErrorEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body              string
		status                  int
		origin, code, errorType string
	}{
		{"empty HTTP failure", "", 502, OriginUpstreamHTTP, "", ""},
		{"non-JSON redirect", "<html>secret</html>", 307, OriginUpstreamHTTP, "", ""},
		{"truncated", `{"error":{"code":"rate_limit`, 429, OriginUpstreamHTTP, "", ""},
		{"chat", `{"error":{"code":"invalid_api_key","type":"invalid_request_error","message":"private prompt"}}`, 401, OriginUpstreamHTTP, "invalid_api_key", "invalid_request_error"},
		{"HTTP 200 chat error", `{"error":{"code":123,"type":false}}`, 200, OriginUpstreamEvent, "123", ""},
		{"anthropic", `{"type":"error","error":{"type":"overloaded_error","message":"secret"}}`, 200, OriginUpstreamEvent, "", "overloaded_error"},
		{"responses error", `{"type":"error","code":"server_error","message":"secret"}`, 200, OriginUpstreamEvent, "server_error", "error"},
		{"responses failed event", `{"type":"response.failed","response":{"error":{"code":"insufficient_quota"}}}`, 200, OriginUpstreamEvent, "insufficient_quota", ""},
		{"responses failed object", `{"status":"failed","error":{"code":"server_error"}}`, 200, OriginUpstreamEvent, "server_error", ""},
		{"nested failed", `{"response":{"status":"failed","error":{"code":"rate_limit_exceeded"}}}`, 200, OriginUpstreamEvent, "rate_limit_exceeded", ""},
		{"other fields do not hide errors", `{"response":false,"type":{},"error":{"code":"rate_limit_exceeded"}}`, 200, OriginUpstreamEvent, "rate_limit_exceeded", ""},
		{"unsafe fields", `{"error":{"code":"sk-test-secret","type":"private prompt\nhttps://example.test"},"route_id":"fake","origin":"node","http_status":402,"retry_after":"800"}`, 200, OriginUpstreamEvent, "", ""},
		{"large identifier", `{"error":{"code":"` + strings.Repeat("a", 65) + `","message":"private prompt"}}`, 503, OriginUpstreamHTTP, "", ""},
		{"plain resource 404", "File not found\n", 404, OriginUpstreamHTTP, "resource_not_found", ""},
		{"plain endpoint 404", "404 page not found\n", 404, OriginUpstreamHTTP, "", ""},
		{"resource message file 404", `{"error":{"message":"File not found"}}`, 404, OriginUpstreamHTTP, "resource_not_found", ""},
		{"resource message previous response 404", `{"error":{"message":"Previous response not found"}}`, 404, OriginUpstreamHTTP, "resource_not_found", ""},
		{"unknown 404 remains generic", `{"error":{"message":"No deployment is configured"}}`, 404, OriginUpstreamHTTP, "", ""},
		{"explicit model 404 preserved", `{"error":{"code":"model_not_found","message":"Model not found"}}`, 404, OriginUpstreamHTTP, "model_not_found", ""},
		{"invalid request type prevents resource inference", `{"error":{"type":"invalid_request_error","message":"File not found"}}`, 404, OriginUpstreamHTTP, "", "invalid_request_error"},
		{"explicit resource not found code", `{"error":{"code":"file_not_found"}}`, 404, OriginUpstreamHTTP, "file_not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			want := UpstreamErrorInfo{Version: 1, Origin: tc.origin, HTTPStatus: tc.status, Code: tc.code, ErrorType: tc.errorType}
			if got := HTTPErrorInfo(tc.status, nil, body); got == nil || *got != want {
				t.Fatalf("HTTP evidence = %+v, want %+v", got, want)
			}
			if tc.origin == OriginUpstreamEvent {
				want.HTTPStatus = 0
				if got := EventErrorInfo(body); got == nil || *got != want {
					t.Fatalf("event evidence = %+v, want %+v", got, want)
				}
			}
		})
	}
	for _, body := range []string{
		`{"choices":[{"message":{"content":"{\"error\":{\"code\":\"insufficient_quota\"}}"},"finish_reason":"length"}]}`,
		`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"status\":\"failed\"}"}}`,
		`{"type":"message_start","message":{"error":{"code":"example"}}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete","error":null,"incomplete_details":{"reason":"content_filter"}}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call_output","status":"failed","error":"tool failed"}}`,
		`{"error":null}`, `null`, `[]`, `invalid JSON`,
	} {
		if got := HTTPErrorInfo(200, nil, []byte(body)); got != nil {
			t.Errorf("unexpected upstream evidence %+v for %s", got, body)
		}
	}
}

func TestCodingPlanExactMessages(t *testing.T) {
	for message, want := range map[string]string{
		"hour allocated quota exceeded":        "hour",
		"week allocated quota exceeded":        "week",
		"month allocated quota exceeded":       "month",
		"concurrency allocated quota exceeded": "concurrency",
		"usage allocated quota exceeded":       "", "week allocated quota exceeded.": "",
	} {
		body := []byte(`{"error":{"type":"rate_limit","code":"generic","message":"` + message + `"}}`)
		if got := HTTPErrorInfo(429, nil, body); got.QuotaBucket != want || got.Code != "generic" || got.ErrorType != "rate_limit" || got.ResetAt != "" {
			t.Errorf("%q: %+v", message, got)
		}
	}
}

func TestUpstreamRecoveryHeaders(t *testing.T) {
	const date = "Wed, 21 Oct 2015 07:28:00 GMT"
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{nil, ""}, {[]string{"0"}, "0"}, {[]string{" 02 ", "2"}, "2"}, {[]string{date}, date},
		{[]string{"-1"}, ""}, {[]string{"+2"}, ""}, {[]string{"1.5"}, ""}, {[]string{"2, 4"}, ""},
		{[]string{"2", "3"}, ""}, {[]string{"18446744073709551616"}, ""}, {[]string{strings.Repeat("a", 65)}, ""},
	} {
		if got := HTTPErrorInfo(429, http.Header{"Retry-After": tc.values}, nil); got.RetryAfter != tc.want {
			t.Errorf("Retry-After %q: got %q, want %q", tc.values, got.RetryAfter, tc.want)
		}
	}
	h := http.Header{}
	h.Set("x-ratelimit-reset", "1729012345000")
	h.Set("anthropic-ratelimit-requests-reset", "2026-10-01T00:00:00Z")
	h.Set("anthropic-ratelimit-requests-remaining", "9")
	h.Set("anthropic-ratelimit-tokens-reset", "12345")
	h.Set("anthropic-ratelimit-tokens-remaining", "0")
	if info := HTTPErrorInfo(429, h, nil); info.ResetAt != "" {
		t.Fatalf("inferred unsupported reset: %+v", info)
	}
	h.Set("anthropic-ratelimit-requests-remaining", "0")
	h.Set("anthropic-ratelimit-tokens-reset", "2026-10-01T03:02:00+03:00")
	if info := HTTPErrorInfo(429, h, nil); info.ResetAt != "2026-10-01T00:02:00Z" {
		t.Fatalf("reset: %+v", info)
	}
}

func TestUpstreamErrorWireCompatibility(t *testing.T) {
	const legacy = `{"type":"model_error","content":"upstream failed","fingerprint":"fp"}`
	var frame WSMessage
	if err := json.Unmarshal([]byte(legacy), &frame); err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(frame); err != nil || string(raw) != legacy {
		t.Fatalf("legacy round trip: %s, %v", raw, err)
	}
	frame.ErrorInfo = &UpstreamErrorInfo{Version: 1, Origin: OriginUpstreamEvent, RouteID: "public-a", RouteGeneration: "g"}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	var old struct{ Type, Content, Fingerprint string }
	if err := json.Unmarshal(raw, &old); err != nil || old.Type != MODEL_ERROR || old.Content != "upstream failed" || old.Fingerprint != "fp" {
		t.Fatalf("legacy reader: %+v, %v", old, err)
	}
	var dispatch WSMessage
	if err := json.Unmarshal([]byte(`{"target_route_id":"public-a","target_generation":"g"}`), &dispatch); err != nil || dispatch.TargetRouteID != "public-a" || dispatch.TargetGeneration != "g" {
		t.Fatalf("pin: %+v, %v", dispatch, err)
	}
}
