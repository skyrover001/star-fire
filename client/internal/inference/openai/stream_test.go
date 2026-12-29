package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sashabaranov/go-openai"

	"star-fire/client/internal/inference"
	"star-fire/pkg/public"
)

func TestSupportsEmbeddingSearchModels(t *testing.T) {
	for name, want := range map[string]bool{
		"gpt-4o-search-preview": false, "deep-research": false,
		"text-search-ada-query-001": true, "code-search-babbage-code-001": true,
	} {
		e := Engine{modelList: []openai.Model{{ID: name}}}
		if got := e.SupportsEmbedding(name); got != want {
			t.Errorf("SupportsEmbedding(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestModelRefreshDuringDispatch(t *testing.T) {
	var revision atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":"chat"},{"id":"custom-similarity"},{"id":"rev-%d"}]}`, revision.Add(1))
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	engine, err := NewEngine(ctx, "test-key", upstream.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for ctx.Err() == nil {
			if !engine.SupportsModel("chat", nil) || !engine.SupportsEmbedding("custom-similarity") {
				t.Error("an unchanged model disappeared during refresh")
				return
			}
		}
	}()
	defer func() { cancel(); <-stopped }()
	for i := 2; i <= 12; i++ {
		list, err := engine.ListModels(ctx, nil)
		current := fmt.Sprintf("rev-%d", i)
		if err != nil || len(list) != 3 || list[2].Name != current || !engine.SupportsModel(current, nil) || engine.SupportsModel(fmt.Sprintf("rev-%d", i-1), nil) {
			t.Fatalf("expected only the new revision %s, got %v, err %v", current, list, err)
		}
	}
}

// Drive the node through its usual entry point, with a local HTTP upstream and a real WS peer.
func runNodeStream(t *testing.T, req public.ExtendedChatRequest, chat http.HandlerFunc) ([]public.WSMessage, error) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[]}`) })
	mux.HandleFunc("POST /v1/chat/completions", chat)
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	engine, err := NewEngine(ctx, "test-key", upstream.URL+"/v1", nil)
	if err != nil {
		t.Fatal(err)
	}
	return collectInferenceFrames(t, ctx, "node-test", engine, req)
}

func collectInferenceFrames(t *testing.T, ctx context.Context, fp string, engine inference.Engine, req public.ExtendedChatRequest) ([]public.WSMessage, error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var frames []public.WSMessage
	received := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(received)
		var upgrader websocket.Upgrader
		peer, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer peer.Close()
		_ = peer.SetReadDeadline(deadline)
		for {
			var frame public.WSMessage
			if err := peer.ReadJSON(&frame); err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
					t.Error(err)
				}
				return
			}
			if frame.FingerPrint != fp {
				t.Errorf("unexpected fingerprint %q", frame.FingerPrint)
			}
			frames = append(frames, frame)
		}
	}))
	defer gateway.Close()
	node, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(gateway.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	_ = node.SetWriteDeadline(deadline)
	err = engine.HandleChat(ctx, fp, &req, node)
	closeFrame := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
	if closeErr := node.WriteControl(websocket.CloseMessage, closeFrame, deadline); closeErr != nil {
		t.Error(closeErr)
	}
	<-received
	return frames, err
}

func streamRequest(model string) public.ExtendedChatRequest {
	return public.ExtendedChatRequest{ChatCompletionRequest: openai.ChatCompletionRequest{Model: model, Stream: true}}
}

func nodeSSE(chunks ...string) string {
	return "data:" + strings.Join(chunks, "\n\ndata: ") + "\n\n"
}

func checkJSON(t *testing.T, got any, raw string) {
	t.Helper()
	var want any
	if err := json.Unmarshal([]byte(raw), &want); err != nil {
		t.Error(err)
	} else if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %s", got, raw)
	}
}

func checkNodeFrames(t *testing.T, frames []public.WSMessage, chunks []string, endType string, endContent any) {
	t.Helper()
	if len(frames) != len(chunks)+1 {
		t.Fatalf("want %d data frames and one %s, got %#v", len(chunks), endType, frames)
	}
	for i, chunk := range chunks {
		if frames[i].Type != public.MESSAGE_STREAM {
			t.Fatalf("frame %d: got %#v, want a stream chunk", i, frames[i])
		}
		checkJSON(t, frames[i].Content, chunk)
	}
	last := frames[len(chunks)]
	if last.Type != endType || !reflect.DeepEqual(last.Content, endContent) {
		t.Fatalf("last frame %#v, want %s with content %#v", last, endType, endContent)
	}
}

func TestNodeStreamMixedToolAndUsage(t *testing.T) {
	chunks := []string{
		`{"choices":[{"delta":{"reasoning":"r1","reasoning_content":"r2","content":"查一下天气","tool_calls":[{"index":0,"id":"call_7","function":{"name":"get_weather"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"北京\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`,
	}
	const videoMessages = `[{"role":"user","content":[{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AA=="}}]}]`
	for _, route := range []string{"sdk", "extended", "video", "kimi"} {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/done=%v", route, done), func(t *testing.T) {
				req := streamRequest("gpt-4o")
				want := map[string]string{"stream": "true", "stream_options": `{"include_usage":true}`}
				switch route {
				case "extended":
					req.Thinking = json.RawMessage(`{"type":"enabled"}`)
					want["thinking"] = string(req.Thinking)
				case "video":
					req.RawBody = json.RawMessage(`{"model":"gpt-4o","stream":true,"messages":` + videoMessages + `,"stream_options":{"vendor_option":7,"include_usage":false}}`)
					want["messages"] = videoMessages
					want["stream_options"] = `{"vendor_option":7,"include_usage":true}`
				case "kimi":
					req.Model, req.ReasoningEffort = "moonshot-kimi", "none"
				}
				body := nodeSSE(chunks...)
				var endContent any
				if done {
					body += "data:[DONE]"
					endContent = public.ChatStreamDone
				} else {
					body = strings.TrimRight(body, "\n") // Last usage line has no trailing newline.
				}
				frames, err := runNodeStream(t, req, func(w http.ResponseWriter, r *http.Request) {
					var fields map[string]any
					if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
						t.Error(err)
					}
					for name, value := range want {
						checkJSON(t, fields[name], value)
					}
					if fields["model"] != req.Model || fields["reasoning_effort"] != nil || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Accept") != "text/event-stream" {
						t.Errorf("unexpected chat request: %v, headers %v", fields, r.Header)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, body)
				})
				if err != nil {
					t.Fatal(err)
				}
				checkNodeFrames(t, frames, chunks, public.CLOSE, endContent)
			})
		}
	}
}

func TestNodeStreamKimiUsage(t *testing.T) {
	const usage = `{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13,"vendor_cached":5}`
	const mixed = `{"id":"k","choices":[{"delta":{"content":"part"},"usage":` + usage + `}]}`
	both := `{"usage":{"total_tokens":2},` + mixed[1:]
	const finish = `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
	const trailer = `{"id":"k","choices":[],"usage":` + usage + `}`
	const independent = `{"choices":[],"usage":{"total_tokens":17}}`
	for _, tt := range []struct {
		name       string
		data, want []string
		end        any
	}{
		{"choice-only", []string{mixed, finish}, []string{mixed, finish, trailer}, nil},
		{"choice-preferred", []string{both, "[DONE]"}, []string{mixed, trailer}, public.ChatStreamDone},
		{"later-usage", []string{both, finish, independent, "[DONE]"}, []string{mixed, finish, independent}, public.ChatStreamDone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frames, err := runNodeStream(t, streamRequest("Kimi-K2"), func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, nodeSSE(tt.data...)) })
			if err != nil {
				t.Fatal(err)
			}
			checkNodeFrames(t, frames, tt.want, public.CLOSE, tt.end)
		})
	}
}

func TestNodeStreamFailure(t *testing.T) {
	const part = `{"choices":[{"delta":{"content":"part"}}]}`
	const finish = `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
	const kimiFinish = `{"choices":[{"delta":{},"finish_reason":"stop","usage":{"total_tokens":4}}]}`
	for _, tt := range []struct {
		name, model, chunk, tail, wantError string
		cut                                 bool
	}{
		{"early-eof", "gpt-4o", part, "", "unexpected EOF", false},
		{"cut-after-finish", "kimi", kimiFinish, "", "unexpected EOF", true},
		{"bad-json-after-finish", "gpt-4o", finish, "data: {bad}\n\n", "decode chat stream", false},
		{"upstream-error", "kimi", kimiFinish, `data: {"error":{"message":"upstream failed"}}`, "upstream failed", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := streamRequest(tt.model)
			if tt.name == "bad-json-after-finish" {
				req.Thinking = json.RawMessage(`{"type":"enabled"}`)
			}
			body := nodeSSE(tt.chunk) + tt.tail
			frames, err := runNodeStream(t, req, func(w http.ResponseWriter, _ *http.Request) {
				if tt.cut {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)+16))
				}
				fmt.Fprint(w, body)
			})
			if err == nil || !strings.Contains(err.Error(), tt.wantError) || (tt.cut && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Fatalf("want %s, got %v", tt.wantError, err)
			}
			checkNodeFrames(t, frames, []string{tt.chunk}, public.MODEL_ERROR, err.Error())
		})
	}
}

func TestNodeSDKCacheMeasurement(t *testing.T) {
	for _, details := range []string{`{"audio_tokens":2}`, `{"cached_tokens":null}`, `{"cached_tokens":0}`} {
		body := `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11,"prompt_tokens_details":` + details + `}}`
		req := public.ExtendedChatRequest{ChatCompletionRequest: openai.ChatCompletionRequest{Model: "gpt-4o"}}
		frames, err := runNodeStream(t, req, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
		if err != nil || len(frames) != 2 || frames[0].Type != public.MESSAGE || frames[1].Type != public.CLOSE {
			t.Fatalf("unexpected SDK frames: %+v, %v", frames, err)
		}
		usage := frames[0].Content.(map[string]any)["usage"].(map[string]any)
		checkJSON(t, usage["prompt_tokens_details"], details)
	}
}

func TestNodeSDKHTTPError(t *testing.T) {
	frames, err := runNodeStream(t, streamRequest("gpt-4o"), func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"type":"rate_limit","message":"try later"}}`)
	})
	var apiErr *openai.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatusCode != http.StatusTooManyRequests || apiErr.Type != "rate_limit" || apiErr.Message != "try later" {
		t.Fatalf("expected the SDK rate limit error, got %v", err)
	}
	checkNodeFrames(t, frames, nil, public.MODEL_ERROR, err.Error())
}

func TestNodeSDKPreflight(t *testing.T) {
	for _, tt := range []struct {
		model string
		want  error
	}{
		{"davinci", openai.ErrChatCompletionInvalidModel},
		{openai.O3, openai.ErrReasoningModelMaxTokensDeprecated},
	} {
		t.Run(tt.model, func(t *testing.T) {
			req := streamRequest(tt.model)
			req.MaxTokens = 10
			frames, err := runNodeStream(t, req, func(http.ResponseWriter, *http.Request) { t.Error("invalid SDK request reached upstream") })
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			checkNodeFrames(t, frames, nil, public.MODEL_ERROR, err.Error())
		})
	}
}
