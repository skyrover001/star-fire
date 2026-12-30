package service

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"star-fire/internal/models"
	"star-fire/pkg/public"
)

type chatFailure struct {
	reason, scope string
	independent   bool // a retry needs two known, distinct scopes
	durable       bool // evidence may isolate a verified scope across requests
	requestOnly   bool // exclude within this request without even a route cooldown
	status        int  // immediate public error, zero for a supply failure
	until         time.Time
}

func transient(reason string) chatFailure { return chatFailure{reason: reason, scope: "route"} }

func scopedFailure(reason, scope string, verified bool) chatFailure {
	return chatFailure{reason: reason, scope: scope, independent: true, durable: verified}
}

func retryInstant(raw string, now time.Time) time.Time {
	if len(raw) == 0 || len(raw) > 64 {
		return time.Time{}
	}
	if t, err := http.ParseTime(raw); err == nil {
		if t.Before(now) {
			return now
		}
		return t
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return time.Time{}
		}
	}
	seconds, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || seconds > uint64((1<<63-1)/int64(time.Second)) {
		return time.Time{}
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

func supplySignal(value string) string {
	switch strings.ToLower(value) {
	case "invalid_api_key", "authentication_failed", "authentication_error", "invalid_access_token", "token_expired":
		return "credential"
	case "credit_balance_exhausted", "organization_spend_limit_exceeded", "insufficient_balance", "billing_error":
		return "billing"
	case "account_locked", "account_suspended":
		return "lock"
	case "hour_allocated_quota_exceeded", "week_allocated_quota_exceeded", "month_allocated_quota_exceeded", "insufficient_quota":
		return "quota"
	case "rate_limit", "rate_limit_error", "rate_limit_exceeded", "concurrency_allocated_quota_exceeded":
		return "rate"
	}
	return ""
}

func classifyChatError(info *public.UpstreamErrorInfo, provider string, now time.Time) chatFailure {
	if info == nil || info.Version != 1 {
		return transient("protocol")
	}
	if info.Origin == public.OriginTransport {
		return transient("transport")
	}
	if info.Origin == public.OriginNode {
		if info.Code == "invalid_request" {
			return chatFailure{reason: "invalid_request", status: http.StatusBadRequest}
		}
		if info.Code == "route_unavailable" {
			// The pin is stale for this request. A fresh generation may already be live.
			return chatFailure{reason: "route_unavailable", scope: "route", requestOnly: true}
		}
		return chatFailure{reason: "node_unavailable", scope: "node"}
	}
	if info.Origin != public.OriginUpstreamHTTP && info.Origin != public.OriginUpstreamEvent {
		return transient("protocol")
	}
	status := info.HTTPStatus
	event := info.Origin == public.OriginUpstreamEvent && (status == 0 || status >= 200 && status < 300)
	if !event && (status < 300 || status > 599) {
		return transient("protocol")
	}
	provider = strings.ToLower(provider)
	known := provider == "openai" || provider == "anthropic" || provider == "deepseek" || provider == "coding_plan" || provider == "aliyun"
	has := func(names ...string) bool {
		for _, n := range names {
			if strings.EqualFold(n, info.Code) || strings.EqualFold(n, info.ErrorType) {
				return true
			}
		}
		return false
	}
	until := retryInstant(info.RetryAfter, now)
	if provider == "anthropic" && (status == 429 || event && has("rate_limit_error")) {
		if t, e := time.Parse(time.RFC3339Nano, info.ResetAt); e == nil && t.After(until) {
			until = t
		}
	}
	if status >= 500 {
		return chatFailure{reason: "upstream_unavailable", scope: "route", until: until}
	}
	if (status == 400 || status == 403 || status == 451 || event) && has("content_policy_violation", "content_filter", "safety_violation", "unsupported_country_region_territory", "permission_error", "policy_violation") {
		if event {
			status = http.StatusForbidden
		}
		return chatFailure{reason: "policy_rejection", status: status}
	}
	period := has("hour_allocated_quota_exceeded", "week_allocated_quota_exceeded", "month_allocated_quota_exceeded")
	var signal string
	switch info.QuotaBucket {
	case "hour", "week", "month":
		period, signal = true, "quota"
	case "concurrency":
		signal = "rate"
	}
	for _, field := range []string{info.Code, info.ErrorType} {
		// A generic 429 category can contain a periodic quota. An explicit
		// rate_limit_exceeded or concurrency limit remains independent evidence.
		next := supplySignal(field)
		if next == "" || period && (strings.EqualFold(field, "rate_limit") || strings.EqualFold(field, "rate_limit_error")) {
			continue
		}
		if signal != "" && signal != next {
			return transient("conflicting_evidence")
		}
		signal = next
	}
	if status == 402 && signal != "" && signal != "billing" {
		return transient("conflicting_evidence")
	}
	if (status == 401 || status == 403 || event) && signal == "credential" {
		return scopedFailure("credential_invalid", "credential", known)
	}
	explicitBalance := signal == "billing" && (has("credit_balance_exhausted", "organization_spend_limit_exceeded", "insufficient_balance") || provider == "anthropic" && (event || status == 402))
	if (status == 402 || status == 429 || event) && explicitBalance || provider == "deepseek" && status == 402 {
		return scopedFailure("balance_exhausted", "billing", known)
	}
	if (status == 423 || status == 403 || event) && signal == "lock" {
		return scopedFailure("account_locked", "billing", known)
	}
	if (status == 429 || event) && signal == "quota" {
		if period && (!known || provider == "coding_plan" || provider == "aliyun") || provider == "openai" && has("insufficient_quota") {
			f := scopedFailure("quota_exhausted", "quota", known)
			f.until = until
			return f
		}
	}
	if status == 429 || event && signal == "rate" {
		return chatFailure{reason: "rate_limited", scope: "rate", until: until}
	}
	// Weak evidence skips known matches but allows other unbound routes.
	switch status {
	case 401:
		return chatFailure{reason: "upstream_account", scope: "credential", requestOnly: true}
	case 402, 423:
		return chatFailure{reason: "upstream_account", scope: "billing", requestOnly: true}
	}
	if event && has("authentication_failed", "authentication_error", "billing_error") {
		return transient("upstream_account")
	}
	if (status == 403 || status == 404 || event) && has("model_not_found", "model_access_denied", "deployment_not_found", "DeploymentNotFound", "endpoint_not_found", "route_not_found") {
		return transient("deployment_unavailable")
	}
	// The gateway already matched a registered model. A bare inference 404
	// usually comes from a missing endpoint, unlike a named request resource.
	if info.IsGenericNotFound() {
		return transient("deployment_unavailable")
	}
	if status >= 400 && status < 500 || event && has("invalid_request_error", "invalid_request", "context_length_exceeded") {
		if event {
			status = http.StatusBadRequest
		}
		return chatFailure{reason: "invalid_request", status: status}
	}
	return transient("upstream_unavailable")
}

var legacyStatus = regexp.MustCompile(`^(?:API error: status=([0-9]{3}), body=|(?:anthropic|responses) upstream error ([0-9]{3}): |create chat(?: completion)? error: error, status code: ([0-9]{3}),)`)

func nodeFailure(frame nodeResponseFrame, fp string, c models.ChatCandidate, now time.Time) chatFailure {
	if frame.ErrorInfo != nil {
		i := frame.ErrorInfo
		if frame.Fingerprint != fp || i.Version != 1 || i.RouteID != c.RouteID || i.RouteGeneration != c.Generation || len(i.Code) > 64 || len(i.ErrorType) > 64 || len(i.QuotaBucket) > 64 || len(i.ResetAt) > 64 || len(i.RetryAfter) > 64 {
			return transient("unverified_frame")
		}
		return classifyChatError(i, c.Binding.Provider, now)
	}
	if frame.Fingerprint != "" && frame.Fingerprint != fp {
		return transient("unverified_frame")
	}
	if c.RouteID != "" {
		return transient("unverified_frame")
	}
	msg := frame.errorMessage()
	if len(msg) > 8192 {
		msg = msg[:8192]
	}
	if m := legacyStatus.FindStringSubmatch(msg); m != nil {
		status, _ := strconv.Atoi(m[1] + m[2] + m[3])
		i := public.HTTPErrorInfo(status, nil, []byte(msg[len(m[0]):]))
		f := classifyChatError(i, c.Binding.Provider, now)
		f.durable = false
		f.requestOnly = true
		return f
	}
	// Only recognize a standalone legacy diagnosis, not a 404 quoted in a validation error.
	diagnosis, _, _ := strings.Cut(msg, ":")
	switch strings.ToLower(strings.TrimSpace(diagnosis)) {
	case "model not found", "model_not_found", "invalid model", "deployment_not_found":
		return chatFailure{reason: "deployment_unavailable", scope: "route", requestOnly: true}
	}
	if isClientRequestError(msg) {
		return chatFailure{reason: "invalid_request", status: http.StatusBadRequest}
	}
	return chatFailure{reason: "legacy_error", scope: "route", requestOnly: true}
}

type chatExclusion struct {
	candidate models.ChatCandidate
	failure   chatFailure
}

func (e chatExclusion) excludes(c models.ChatCandidate, model string) bool {
	a, ak := e.candidate.Scope(e.failure.scope, model)
	b, bk := c.Scope(e.failure.scope, model)
	return a == b || e.failure.independent && (!ak || !bk)
}
