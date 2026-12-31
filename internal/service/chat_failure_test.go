package service

import (
	"encoding/json"
	"testing"
	"time"

	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/pkg/public"
)

func TestFailoverEvidenceScope(t *testing.T) {
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name, provider           string
		status                   int
		code, typ, reason, scope string
		independent, durable     bool
		publicStatus             int
	}{
		{"explicit balance without provider", "", 402, "insufficient_balance", "", "balance_exhausted", "billing", true, false, 0},
		{"DeepSeek empty 402", "deepseek", 402, "", "", "balance_exhausted", "billing", true, true, 0},
		{"unbound empty 402", "", 402, "", "", "upstream_account", "billing", false, false, 0},
		{"OpenAI exhausted credit", "openai", 429, "credit_balance_exhausted", "", "balance_exhausted", "billing", true, true, 0},
		{"OpenAI invalid key", "openai", 401, "invalid_api_key", "invalid_request_error", "credential_invalid", "credential", true, true, 0},
		{"unexplained 401", "openai", 401, "", "", "upstream_account", "credential", false, false, 0},
		{"unexplained lock", "openai", 423, "", "", "upstream_account", "billing", false, false, 0},
		{"confirmed lock", "openai", 423, "account_locked", "", "account_locked", "billing", true, true, 0},
		{"plain 429", "openai", 429, "", "", "rate_limited", "rate", false, false, 0},
		{"concurrency", "coding_plan", 429, "concurrency_allocated_quota_exceeded", "", "rate_limited", "rate", false, false, 0},
		{"monthly quota", "coding_plan", 429, "month_allocated_quota_exceeded", "", "quota_exhausted", "quota", true, true, 0},
		{"weekly quota with generic rate type", "coding_plan", 429, "week_allocated_quota_exceeded", "rate_limit_error", "quota_exhausted", "quota", true, true, 0},
		{"weekly quota with explicit rate code", "coding_plan", 429, "rate_limit_exceeded", "week_allocated_quota_exceeded", "conflicting_evidence", "route", false, false, 0},
		{"unknown provider weekly quota", "", 429, "week_allocated_quota_exceeded", "", "quota_exhausted", "quota", true, false, 0},
		{"policy before credential", "openai", 403, "content_policy_violation", "authentication_error", "policy_rejection", "", false, false, 403},
		{"deployment access", "openai", 403, "model_access_denied", "", "deployment_unavailable", "route", false, false, 0},
		{"missing endpoint", "", 404, "", "", "deployment_unavailable", "route", false, false, 0},
		{"missing deployment", "", 404, "DeploymentNotFound", "", "deployment_unavailable", "route", false, false, 0},
		{"missing model", "openai", 404, "model_not_found", "invalid_request_error", "deployment_unavailable", "route", false, false, 0},
		{"missing file", "", 404, "file_not_found", "not_found_error", "invalid_request", "", false, false, 404},
		{"normalized resource error", "", 404, "resource_not_found", "not_found_error", "invalid_request", "", false, false, 404},
		{"missing previous response", "", 404, "previous_response_not_found", "", "invalid_request", "", false, false, 404},
		{"request error", "", 404, "", "invalid_request_error", "invalid_request", "", false, false, 404},
		{"503 with key code", "deepseek", 503, "invalid_api_key", "", "upstream_unavailable", "route", false, false, 0},
		{"402 with rate code", "deepseek", 402, "rate_limit_exceeded", "", "conflicting_evidence", "route", false, false, 0},
		{"429 with contradictory fields", "openai", 429, "rate_limit_exceeded", "credit_balance_exhausted", "conflicting_evidence", "route", false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := &public.UpstreamErrorInfo{Version: 1, Origin: public.OriginUpstreamHTTP, HTTPStatus: tc.status, Code: tc.code, ErrorType: tc.typ}
			got := classifyChatError(i, tc.provider, now)
			if got.reason != tc.reason || got.scope != tc.scope || got.independent != tc.independent || got.durable != tc.durable || got.status != tc.publicStatus {
				t.Fatalf("unexpected decision: %+v", got)
			}
		})
	}
}

func TestFailoverWeakAccountExclusions(t *testing.T) {
	a := models.ChatCandidate{Key: "A", Binding: configs.ChatSupplyBinding{
		Provider: "openai", Domain: "provider", Credential: "key", CredentialVersion: "1", Billing: "account",
	}}
	for _, status := range []int{401, 402, 423} {
		f := classifyChatError(&public.UpstreamErrorInfo{Version: 1, Origin: public.OriginUpstreamHTTP, HTTPStatus: status}, "openai", time.Now())
		e := chatExclusion{a, f}
		b := a
		b.Key = "B"
		if !f.requestOnly || f.durable || !e.excludes(b, "M") {
			t.Errorf("%d: expected request-only shared exclusion: %+v", status, f)
		}
		if status == 401 {
			b.Binding.CredentialVersion = "2"
		} else {
			b.Binding.Billing = "other"
		}
		if e.excludes(b, "M") {
			t.Errorf("%d: excluded distinct scope", status)
		}
		b.Binding = configs.ChatSupplyBinding{}
		unknown := chatExclusion{b, f}
		if e.excludes(b, "M") || unknown.excludes(a, "M") || !unknown.excludes(b, "M") {
			t.Errorf("%d: unknown scope should fall back to route equality", status)
		}
	}
}

func TestFailoverLegacyTransientRequestOnly(t *testing.T) {
	for _, msg := range []string{"API error: status=429, body={}", "API error: status=503, body={}", "unknown error"} {
		content, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		f := nodeFailure(nodeResponseFrame{Content: content}, "fp", models.ChatCandidate{Key: "A"}, time.Now())
		if !f.requestOnly || f.durable {
			t.Errorf("%q: unexpected legacy decision: %+v", msg, f)
		}
	}
}

func TestFailoverLegacyNotFound(t *testing.T) {
	for _, tc := range []struct {
		msg    string
		status int
	}{
		{"API error: status=404, body=404 page not found", 0},
		{"model not found: M", 0},
		{`responses upstream error 404: {"error":{"code":"file_not_found"}}`, 404},
		{"invalid request: validation error: status code: 404", 400},
	} {
		content, _ := json.Marshal(tc.msg)
		f := nodeFailure(nodeResponseFrame{Content: content}, "fp", models.ChatCandidate{Key: "A"}, time.Now())
		if f.status != tc.status || f.durable || tc.status == 0 && (f.reason != "deployment_unavailable" || !f.requestOnly) {
			t.Errorf("%q: unexpected legacy decision: %+v", tc.msg, f)
		}
	}
}

func TestFailoverLegacyBalanceConstrainsOnlyCurrentRetry(t *testing.T) {
	const fp = "attempt-a"
	a := models.ChatCandidate{Key: "personal:A", Binding: configs.ChatSupplyBinding{Provider: "deepseek", Domain: "provider", Billing: "acct-A"}}
	content, err := json.Marshal(`API error: status=402, body={"error":{"code":"insufficient_balance"}}`)
	if err != nil {
		t.Fatal(err)
	}
	f := nodeFailure(nodeResponseFrame{Fingerprint: fp, Content: content}, fp, a, time.Now())
	if !f.requestOnly || f.durable || !f.independent {
		t.Fatalf("legacy balance evidence: %+v", f)
	}
	for _, tc := range []struct {
		a, b    string
		exclude bool
	}{{"acct-A", "acct-B", false}, {"acct-A", "acct-A", true}, {"", "acct-B", true}, {"acct-A", "", true}} {
		b := a
		b.Key, a.Binding.Billing, b.Binding.Billing = "direct:B", tc.a, tc.b
		if (chatExclusion{a, f}).excludes(b, "M") != tc.exclude {
			t.Errorf("legacy migration %q -> %q: want excluded=%t", tc.a, tc.b, tc.exclude)
		}
	}
}
