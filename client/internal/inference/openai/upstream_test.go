package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/sashabaranov/go-openai"
	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
	"star-fire/client/internal/inference/anthropic"
	"star-fire/client/internal/inference/ollama"
	"star-fire/client/internal/inference/responses"
	"star-fire/pkg/public"
)

func upstreamTestEngine(t *testing.T, path, endpoint string, stream bool) (inference.Engine, public.ExtendedChatRequest) {
	t.Helper()
	cfg := &config.Config{DesktopInventory: true}
	req := streamRequest("gpt-4o")
	req.Stream = stream
	var engine inference.Engine
	var err error
	switch path {
	case "anthropic", "responses":
		req.Thinking = json.RawMessage(fmt.Sprintf(`{"model":"gpt-4o","stream":%t}`, stream))
		if path == "anthropic" {
			engine, err = anthropic.NewEngine(t.Context(), "fixture", endpoint, cfg)
		} else {
			engine, err = responses.NewEngine(t.Context(), "fixture", endpoint, cfg)
		}
	default:
		if path == "kimi" {
			req.Model = "kimi-k2"
		}
		if path == "raw" {
			req.EnableThinking = new(bool)
		}
		engine, err = NewEngine(t.Context(), "fixture", endpoint, cfg)
	}
	if err != nil {
		t.Fatal(err)
	}
	return engine, req
}

func TestTypedChatToolSchemaPrecision(t *testing.T) {
	const body = `{"model":"M","enable_thinking":true,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"integer","enum":[9007199254740993]}}}]}`
	var req public.ExtendedChatRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	got, err := rawChatBody(&req, false)
	if err != nil || !strings.Contains(string(got), `"enum":[9007199254740993]`) {
		t.Fatalf("typed chat request changed numeric enum: %s, %v", got, err)
	}
}

func TestOllamaRejectsUnsupportedChatToolsBeforeDispatch(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Ollama request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	defer upstream.Close()
	engine, err := ollama.NewEngine(t.Context(), upstream.URL, &config.Config{DesktopInventory: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{
		`{"type":"function","function":{"name":"lookup","parameters":[]}}`,
		`{"type":"function","function":{"name":"lookup","parameters":{"properties":[]}}}`,
		`{"type":"function","function":{"name":"lookup","parameters":{"required":[42]}}}`,
		`{"type":"function","function":{"name":" "}}`,
		`{"type":"custom","custom":{"name":"lookup"}}`,
		`{"type":"function"}`,
	} {
		body := `{"model":"M","messages":[{"role":"user","content":"hello"}],"tools":[` + tool + `]}`
		var req public.ExtendedChatRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		frames, err := collectInferenceFrames(t, t.Context(), "ollama", engine, req)
		if err == nil || len(frames) != 1 || frames[0].Type != public.MODEL_ERROR || frames[0].ErrorInfo == nil ||
			frames[0].ErrorInfo.Origin != public.OriginNode || frames[0].ErrorInfo.Code != "invalid_request" {
			t.Errorf("tool %s: want one invalid_request frame, got %+v, err=%v", tool, frames, err)
		}
	}
}

func TestEngineRequiresExplicitEndpoint(t *testing.T) {
	if _, err := NewEngine(t.Context(), "fixture", "", &config.Config{DesktopInventory: true}); err == nil {
		t.Fatal("empty endpoint defaulted to an implicit upstream")
	}
}

func TestEngineReportOnce(t *testing.T) {
	const envelope = `{"error":{"code":"rate_limit_exceeded","message":"private prompt and credentials","type":"rate_limit_error"}}`
	for _, path := range []string{"sdk", "raw", "kimi", "anthropic", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, status := range []int{200, 307, 429} {
				t.Run(fmt.Sprintf("%s/stream=%t/%d", path, stream, status), func(t *testing.T) {
					var calls atomic.Int32
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						if r.Method != http.MethodPost || r.URL.Path == "/unexpected-redirect" {
							t.Errorf("unexpected dispatch %s %s", r.Method, r.URL.Path)
						}
						w.Header().Set("Retry-After", "2")
						if status == 307 {
							w.Header().Set("Location", "/unexpected-redirect")
						}
						w.WriteHeader(status)
						fmt.Fprint(w, envelope)
					}))
					defer upstream.Close()
					engine, req := upstreamTestEngine(t, path, upstream.URL, stream)
					route := public.ChatRoute{ID: "route-a", Generation: "generation-1", Format: engine.Format()}
					frames, err := collectInferenceFrames(t, inference.WithRoute(t.Context(), route), "attempt-1", engine, req)
					if err == nil || calls.Load() != 1 {
						t.Fatalf("upstream calls=%d, err=%v", calls.Load(), err)
					}
					checkNodeFrames(t, frames, nil, public.MODEL_ERROR, err.Error())
					origin := public.OriginUpstreamHTTP
					if status == 200 {
						origin = public.OriginUpstreamEvent
					}
					want := public.UpstreamErrorInfo{Version: 1, Origin: origin, HTTPStatus: status, RetryAfter: "2", Code: "rate_limit_exceeded", ErrorType: "rate_limit_error", RouteID: route.ID, RouteGeneration: route.Generation}
					if info := frames[0].ErrorInfo; info == nil || *info != want {
						t.Fatalf("evidence = %+v, want %+v", info, want)
					}
					b, _ := json.Marshal(frames[0])
					if strings.Contains(string(b), "private prompt") {
						t.Fatal("raw upstream message in frame")
					}
					if status == 429 && path == "sdk" {
						var cause *api.APIError
						if !errors.As(err, &cause) || cause.HTTPStatusCode != 429 || cause.Message != "private prompt and credentials" {
							t.Fatal("original SDK error lost")
						}
					}
				})
			}
		}
	}
}

func TestEngineProtocolEvents(t *testing.T) {
	const chatPart = `{"choices":[{"delta":{"content":"{\"error\":{}}"}}]}`
	const msgPart = `{"type":"content_block_delta","delta":{"type":"text_delta","text":"sample error"}}`
	const resPart = `{"type":"response.output_text.delta","delta":"{\"status\":\"failed\"}"}`
	const msgEnd = `{"type":"message_stop"}`
	const resEnd = `{"type":"response.incomplete","response":{"status":"incomplete","error":null}}`
	for _, tc := range []struct {
		name, path, part, tail, code, kind, bucket string
		success                                    bool
	}{
		{"chat", "sdk", chatPart, `data:{"error":{"message":"private prompt","code":"invalid_api_key"}}`, "invalid_api_key", "", "", false},
		{"raw", "raw", chatPart, `data:{"error":{"type":"billing_error"}}`, "", "billing_error", "", false},
		{"kimi", "kimi", chatPart, `data:{"error":{"message":"week allocated quota exceeded"}}`, "", "", "week", false},
		{"messages event", "anthropic", msgPart, "event:error\ndata:{\"type\":\"rate_limit_error\",\"message\":\"private prompt\"}", "", "rate_limit_error", "", false},
		{"responses failed event", "responses", resPart, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\"}}}", "server_error", "", "", false},
		{"responses failed nested payload", "responses", resPart, "event: response.failed\ndata: {\"response\":{\"error\":{\"code\":\"server_error\"}}}", "server_error", "", "", false},
		{"messages success", "anthropic", msgPart, "data:" + msgEnd, "", "", "", true},
		{"responses incomplete", "responses", resPart, "data:" + resEnd, "", "", "", true},
		{"responses done", "responses", resPart, `data:{"type":"response.done","response":{"status":"completed","error":null}}`, "", "", "", true},
		{"responses done incomplete", "responses", resPart, `data:{"type":"response.done","response":{"status":"incomplete"}}`, "", "", "", true},
		{"responses done failed", "responses", resPart, `data:{"type":"response.done","response":{"status":"failed","error":{"code":"server_error"}}}`, "server_error", "", "", false},
		{"responses done error", "responses", resPart, `data:{"type":"response.done","response":{"status":"completed","error":{}}}`, "invalid_stream", "", "", false},
		{"responses done pending", "responses", resPart, `data:{"type":"response.done","response":{"status":"in_progress"}}`, "invalid_stream", "", "", false},
		{"responses truncated", "responses", resPart, "", "incomplete_stream", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Retry-After", "7")
				fmt.Fprint(w, "data: "+tc.part+"\n\n"+tc.tail+"\n\n")
			}))
			defer upstream.Close()
			engine, req := upstreamTestEngine(t, tc.path, upstream.URL, true)
			frames, err := collectInferenceFrames(t, t.Context(), "event-test", engine, req)
			if tc.success {
				if err != nil {
					t.Fatal(err)
				}
				checkNodeFrames(t, frames, []string{tc.part, strings.TrimPrefix(tc.tail, "data:")}, public.CLOSE, nil)
				return
			}
			if err == nil {
				t.Fatal("missing terminal error")
			}
			checkNodeFrames(t, frames, []string{tc.part}, public.MODEL_ERROR, err.Error())
			info := frames[1].ErrorInfo
			if info == nil || info.Code != tc.code || info.ErrorType != tc.kind || info.QuotaBucket != tc.bucket {
				t.Fatalf("event evidence = %+v", info)
			}
			if tc.tail == "" || tc.code == "invalid_stream" {
				if errors.Is(err, io.ErrUnexpectedEOF) != (tc.tail == "") || info.Origin != public.OriginTransport || info.HTTPStatus != 0 {
					t.Fatalf("invalid stream: %v, %+v", err, info)
				}
			} else if info.Origin != public.OriginUpstreamEvent || info.HTTPStatus != 200 || info.RetryAfter != "7" {
				t.Fatalf("HTTP evidence = %+v", info)
			}
		})
	}
}

func TestEngineCancelledRequest(t *testing.T) {
	for _, path := range []string{"sdk", "raw", "anthropic", "responses"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			cancelled := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				cancel()
				<-r.Context().Done()
				close(cancelled)
			}))
			defer upstream.Close()
			engine, req := upstreamTestEngine(t, path, upstream.URL, true)
			frames, err := collectInferenceFrames(t, ctx, "cancelled", engine, req)
			if !errors.Is(err, context.Canceled) || len(frames) != 0 {
				t.Fatalf("cancelled attempt: frames=%v, err=%v", frames, err)
			}
			select {
			case <-cancelled:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream context still active")
			}
		})
	}
}
