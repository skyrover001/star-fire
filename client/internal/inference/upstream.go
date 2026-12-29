package inference

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/gorilla/websocket"

	"star-fire/pkg/public"
)

const MaxErrorBody = 8 << 10

// Inference POSTs must not escape the gateway's attempt budget through a redirect.
func StopRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var HTTPClient = &http.Client{CheckRedirect: StopRedirect}

type routeKey struct{}

func WithRoute(ctx context.Context, route public.ChatRoute) context.Context {
	return context.WithValue(ctx, routeKey{}, route)
}

type reportedError struct {
	summary string
	cause   error
}

func (e *reportedError) Error() string { return e.summary }
func (e *reportedError) Unwrap() error { return e.cause }

// ReportError writes the terminal frame. summary is node-authored text, never
// cause.Error(): an SDK error's unwrap chain may contain a key, URL or prompt.
func ReportError(ctx context.Context, conn *websocket.Conn, fp string, info *public.UpstreamErrorInfo, summary string, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if summary == "" {
		summary = "upstream failed"
		if info.Origin == public.OriginUpstreamHTTP {
			summary = fmt.Sprintf("API error: status=%d (%s)", info.HTTPStatus, http.StatusText(info.HTTPStatus))
		}
		if info.Code != "" {
			summary += ", code=" + info.Code
		}
		if info.ErrorType != "" {
			summary += ", type=" + info.ErrorType
		}
	}
	reported := &reportedError{summary: summary, cause: cause}
	bound := *info
	route, _ := ctx.Value(routeKey{}).(public.ChatRoute)
	bound.RouteID, bound.RouteGeneration = route.ID, route.Generation
	if err := conn.WriteJSON(public.WSMessage{Type: public.MODEL_ERROR, Content: summary, FingerPrint: fp, ErrorInfo: &bound}); err != nil {
		return errors.Join(reported, err)
	}
	return reported
}

func Failure(ctx context.Context, conn *websocket.Conn, fp, origin, code, summary string, cause error) error {
	return ReportError(ctx, conn, fp, &public.UpstreamErrorInfo{Version: 1, Origin: origin, Code: code}, summary, cause)
}

func ReportHTTPError(ctx context.Context, conn *websocket.Conn, fp string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBody))
	return ReportError(ctx, conn, fp, public.HTTPErrorInfo(resp.StatusCode, resp.Header, body), "", nil)
}

// ForwardJSON handles successful-status, non-streaming raw protocol responses.
func ForwardJSON(ctx context.Context, conn *websocket.Conn, fp string, resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Failure(ctx, conn, fp, public.OriginTransport, "read_error", "read upstream response failed", err)
	}
	if info := public.HTTPErrorInfo(resp.StatusCode, resp.Header, body); info != nil {
		return ReportError(ctx, conn, fp, info, "", nil)
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' || !json.Valid(body) {
		return Failure(ctx, conn, fp, public.OriginTransport, "invalid_response", "invalid upstream JSON response", nil)
	}
	if err := conn.WriteJSON(public.WSMessage{Type: public.MESSAGE, Content: json.RawMessage(body), FingerPrint: fp}); err != nil {
		return err
	}
	return conn.WriteJSON(public.WSMessage{Type: public.CLOSE, FingerPrint: fp})
}

// StreamReader detects plain JSON errors in response to a streaming request,
// including endpoints that mislabel JSON as text/event-stream. SSE stays incremental.
func StreamReader(ctx context.Context, conn *websocket.Conn, fp string, resp *http.Response) (*bufio.Reader, error) {
	r := bufio.NewReader(resp.Body)
	for {
		b, err := r.Peek(1)
		if err != nil || !bytes.ContainsAny(b, " \t\r\n") {
			if len(b) != 0 && b[0] == '{' {
				var raw json.RawMessage
				if json.NewDecoder(r).Decode(&raw) == nil {
					if info := public.HTTPErrorInfo(resp.StatusCode, resp.Header, raw); info != nil {
						return nil, ReportError(ctx, conn, fp, info, "", nil)
					}
				}
				return nil, Failure(ctx, conn, fp, public.OriginTransport, "invalid_stream", "expected an upstream event stream", nil)
			}
			return r, nil
		}
		_, _ = r.Discard(1)
	}
}

// ReadEvent accepts SSE with or without the optional space after the colon,
// multiline data, and compatible servers emitting one complete JSON per line.
func ReadEvent(r *bufio.Reader) (string, []byte, error) {
	var event string
	var data []byte
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return "", nil, err
		}
		line = bytes.TrimSpace(line)
		switch {
		case len(line) == 0:
			if len(data) != 0 || event == "error" || event == "response.failed" {
				return event, data, nil
			}
			event = ""
		case bytes.HasPrefix(line, []byte("event:")):
			event = string(bytes.TrimSpace(line[len("event:"):]))
		case bytes.HasPrefix(line, []byte("data:")):
			part := bytes.TrimSpace(line[len("data:"):])
			if len(data) == 0 {
				data = part
			} else {
				data = append(append(data, '\n'), part...)
			}
			if json.Valid(data) || bytes.Equal(data, []byte(public.ChatStreamDone)) {
				return event, data, nil
			}
		}
		if err != nil {
			if len(data) != 0 || event == "error" || event == "response.failed" {
				return event, data, nil
			}
			return "", nil, err
		}
	}
}

func EventEvidence(resp *http.Response, event string, data []byte) *public.UpstreamErrorInfo {
	info := public.HTTPErrorInfo(resp.StatusCode, resp.Header, data)
	if info == nil && (event == "error" || event == "response.failed") {
		// SSE event names are evidence even when the data omits type or is malformed.
		if !json.Valid(data) {
			data = []byte("null")
		}
		var body []byte
		if event == "response.failed" {
			var fields map[string]json.RawMessage
			if json.Unmarshal(data, &fields) == nil && fields != nil {
				fields["type"] = json.RawMessage(`"response.failed"`)
				body, _ = json.Marshal(fields)
			} else {
				body = append([]byte(`{"type":"response.failed","response":`), data...)
				body = append(body, '}')
			}
		} else {
			body = append([]byte(`{"type":"error","error":`), data...)
			body = append(body, '}')
		}
		info = public.HTTPErrorInfo(resp.StatusCode, resp.Header, body)
	}
	return info
}

// ForwardNative is shared by the Messages and Responses engines. Their request
// headers are protocol-specific, but both forward JSON or typed SSE events.
func ForwardNative(ctx context.Context, conn *websocket.Conn, fp string, req *http.Request, stream bool, format string) error {
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return Failure(ctx, conn, fp, public.OriginTransport, "connection_error", "upstream request failed", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ReportHTTPError(ctx, conn, fp, resp)
	}
	if !stream {
		return ForwardJSON(ctx, conn, fp, resp)
	}
	r, err := StreamReader(ctx, conn, fp, resp)
	if err != nil {
		return err
	}
	finished := false
	for {
		event, data, err := ReadEvent(r)
		if err == io.EOF || bytes.Equal(data, []byte(public.ChatStreamDone)) {
			if finished {
				return conn.WriteJSON(public.WSMessage{Type: public.CLOSE, FingerPrint: fp})
			}
			return Failure(ctx, conn, fp, public.OriginTransport, "incomplete_stream", "upstream stream: unexpected EOF", io.ErrUnexpectedEOF)
		}
		if err != nil {
			return Failure(ctx, conn, fp, public.OriginTransport, "read_error", "read upstream stream failed", err)
		}
		if info := EventEvidence(resp, event, data); info != nil {
			return ReportError(ctx, conn, fp, info, "", nil)
		}
		var chunk *struct {
			Type     string `json:"type"`
			Response struct {
				Status string          `json:"status"`
				Error  json.RawMessage `json:"error"`
			} `json:"response"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil || chunk == nil {
			return Failure(ctx, conn, fp, public.OriginTransport, "invalid_stream", "invalid upstream event", err)
		}
		if format == public.FormatAnthropic && chunk.Type == "message_stop" {
			finished = true
		}
		if format == public.FormatResponses {
			switch chunk.Type {
			case "response.completed", "response.incomplete", "response.done":
				if !public.ValidResponsesTerminal(chunk.Type, chunk.Response.Status, chunk.Response.Error) {
					return Failure(ctx, conn, fp, public.OriginTransport, "invalid_stream", "invalid terminal response", nil)
				}
				finished = true
			}
		}
		if err := conn.WriteJSON(public.WSMessage{Type: public.MESSAGE_STREAM, Content: json.RawMessage(data), FingerPrint: fp}); err != nil {
			return err
		}
	}
}
