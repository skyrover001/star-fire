package public

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	OriginUpstreamHTTP  = "upstream_http"
	OriginUpstreamEvent = "upstream_event"
	OriginNode          = "node"
	OriginTransport     = "transport"
)

// UpstreamErrorInfo contains observations, not retry instructions. Route identity is
// filled by the dispatching node, never by the HTTP peer.
type UpstreamErrorInfo struct {
	Version         int    `json:"v"`
	Origin          string `json:"origin"`
	HTTPStatus      int    `json:"http_status,omitempty"`
	Code            string `json:"code,omitempty"`
	ErrorType       string `json:"error_type,omitempty"`
	QuotaBucket     string `json:"quota_bucket,omitempty"` // from an exact Coding Plan message
	RetryAfter      string `json:"retry_after,omitempty"`
	ResetAt         string `json:"reset_at,omitempty"`
	RouteID         string `json:"route_id,omitempty"`
	RouteGeneration string `json:"route_generation,omitempty"`
}

// HTTPErrorInfo always reports a non-2xx response, even with an empty, truncated,
// or non-JSON body. A 2xx response is only evidence when it is an error envelope.
func HTTPErrorInfo(status int, header http.Header, body []byte) *UpstreamErrorInfo {
	var info *UpstreamErrorInfo
	if status >= 200 && status < 300 {
		info = EventErrorInfo(body)
		if info == nil {
			return nil
		}
		info.HTTPStatus = status
	} else {
		info = &UpstreamErrorInfo{Version: 1, Origin: OriginUpstreamHTTP, HTTPStatus: status}
		if envelope := decodeErrorEnvelope(body); envelope != nil {
			envelope.details(info)
		} else if status == http.StatusNotFound && len(body) <= 64 {
			info.noteNotFoundMessage(string(body))
		}
	}
	info.RetryAfter = retryAfter(header.Values("Retry-After"))
	// Anthropic documents these headers as RFC3339 instants. A reset for a
	// bucket with remaining capacity is not evidence of a recovery deadline.
	var latest time.Time
	for _, bucket := range []string{"requests", "tokens"} {
		prefix := "Anthropic-Ratelimit-" + bucket
		remaining, reset := header.Values(prefix+"-Remaining"), header.Values(prefix+"-Reset")
		if len(remaining) == 1 && remaining[0] == "0" && len(reset) == 1 && len(reset[0]) <= 40 {
			if at, err := time.Parse(time.RFC3339Nano, reset[0]); err == nil && at.After(latest) {
				latest = at
			}
		}
	}
	if !latest.IsZero() {
		info.ResetAt = latest.UTC().Format(time.RFC3339Nano)
	}
	return info
}

func retryAfter(values []string) string {
	var result string
	for _, raw := range values {
		if len(raw) > 64 {
			return ""
		}
		v := strings.TrimSpace(raw)
		if seconds, err := strconv.ParseUint(v, 10, 63); err == nil {
			v = strconv.FormatUint(seconds, 10)
		} else if at, err := http.ParseTime(v); err == nil {
			v = at.UTC().Format(http.TimeFormat)
		} else {
			return ""
		}
		if result != "" && result != v {
			return ""
		}
		result = v
	}
	return result
}

// Parse tentative protocol fields without retaining large messages, including
// the entire native message object carried by a normal Anthropic message_start.
type shortField []byte

func (f *shortField) UnmarshalJSON(raw []byte) error {
	*f = nil
	if len(raw) <= 2+6*64 && (raw[0] == '"' || raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		*f = append((*f)[:0], raw...)
	}
	return nil
}

func (f shortField) text() string {
	var value string
	if len(f) == 0 || f[0] != '"' || json.Unmarshal(f, &value) != nil || len(value) > 64 {
		return ""
	}
	return value
}

type errorFields struct {
	Code    shortField `json:"code"`
	Type    shortField `json:"type"`
	Message shortField `json:"message"`
}

type nestedError struct {
	present bool
	object  bool
	fields  errorFields
}

func (e *nestedError) UnmarshalJSON(raw []byte) error {
	*e = nestedError{present: !bytes.Equal(raw, []byte("null")), object: raw[0] == '{'}
	if e.object {
		return json.Unmarshal(raw, &e.fields)
	}
	return e.fields.Message.UnmarshalJSON(raw)
}

type errorEnvelope struct {
	errorFields
	Error    nestedError `json:"error"`
	Status   shortField  `json:"status"`
	Response *struct {
		Status shortField  `json:"status"`
		Error  nestedError `json:"error"`
	} `json:"response"`
}

func decodeErrorEnvelope(body []byte) *errorEnvelope {
	var e errorEnvelope
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		return nil
	}
	// A vendor extension named "response" can have a different shape. An
	// unrelated field must not hide an otherwise valid top-level error.
	var mismatch *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &e); err != nil && !errors.As(err, &mismatch) {
		return nil
	}
	return &e
}

func (e *errorEnvelope) responseFailed() bool {
	return e.Type.text() == "response.failed" || e.Response != nil && e.Response.Status.text() == "failed"
}

// EventErrorInfo examines protocol envelopes only. It does not search assistant
// text, tool arguments, output items or message content for error-like strings.
// Without an HTTP response it cannot assert an HTTP status.
func EventErrorInfo(body []byte) *UpstreamErrorInfo {
	e := decodeErrorEnvelope(body)
	if e == nil || !(e.Error.present || e.Type.text() == "error" || e.Status.text() == "failed" || e.responseFailed()) {
		return nil
	}
	info := &UpstreamErrorInfo{Version: 1, Origin: OriginUpstreamEvent}
	e.details(info)
	return info
}

func (e *errorEnvelope) details(info *UpstreamErrorInfo) {
	payload := e.Error
	if !payload.present && e.Response != nil && e.responseFailed() {
		payload = e.Response.Error
	}
	f := e.errorFields
	if payload.object {
		f = payload.fields
	} else if payload.present {
		f.Message = payload.fields.Message
	}
	info.ErrorType = evidenceIdentifier(f.Type.text())
	info.Code = evidenceIdentifier(f.Code.text())
	if _, err := strconv.ParseInt(string(f.Code), 10, 64); err == nil {
		info.Code = string(f.Code)
	}
	if info.IsGenericNotFound() {
		info.noteNotFoundMessage(f.Message.text())
	}
	// Some Coding Plan endpoints return the same generic code for each quota.
	// Keep the exact message evidence separate so a conflicting vendor code survives.
	switch message := f.Message.text(); message {
	case "hour allocated quota exceeded", "week allocated quota exceeded", "month allocated quota exceeded", "concurrency allocated quota exceeded":
		info.QuotaBucket = strings.TrimSuffix(message, " allocated quota exceeded")
	}
}

// IsGenericNotFound reports whether an HTTP 404 lacks a more specific code or type.
func (info *UpstreamErrorInfo) IsGenericNotFound() bool {
	return info.HTTPStatus == http.StatusNotFound && genericNotFoundCode(info.Code) && genericNotFoundCode(info.ErrorType)
}

func (info *UpstreamErrorInfo) noteNotFoundMessage(message string) {
	switch strings.ToLower(strings.TrimSpace(message)) {
	case "file not found", "previous response not found", "response not found":
		info.Code = "resource_not_found"
	}
}

func genericNotFoundCode(value string) bool {
	switch strings.ToLower(value) {
	case "", "404", "error", "not_found", "not_found_error", "notfound":
		return true
	default:
		return false
	}
}

func evidenceIdentifier(s string) string {
	if len(s) > 64 || strings.HasPrefix(strings.ToLower(s), "sk-") {
		return ""
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return ""
		}
	}
	return s
}
