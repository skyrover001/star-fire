package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func newStreamRouteServer(t *testing.T) *models.Server {
	t.Helper()
	// NewServer initializes the private routing and response-connection registries.
	// Keep its database in one SQLite connection and start no optional background jobs.
	old := configs.Config
	configs.Config = configs.Configuration{
		DBDriver: "sqlite", DBPath: ":memory:", DBMaxOpenConns: 1, DBMaxIdleConns: 1,
		LBA: "round-robin", RoutingDefault: RoutingStability,
	}
	t.Cleanup(func() { configs.Config = old })
	// The SQLite constructor creates ./data even for :memory:.
	if err := os.Mkdir("data", 0755); err == nil {
		t.Cleanup(func() { _ = os.Remove("data") })
	} else if !os.IsExist(err) {
		t.Fatal(err)
	}
	server := models.NewServer()
	db, err := server.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	configs.Config.DirectBackendsEnabled = true
	return server
}

func serveStreamRequest(ctx context.Context, server *models.Server, model, userID string, w http.ResponseWriter) {
	router := gin.New()
	router.POST("/v1/responses", func(c *gin.Context) {
		c.Set("user_id", userID)
		HandleMultiFormatChatRequest(c, server, public.FormatResponses)
	})
	body := fmt.Sprintf(`{"model":%q,"input":"weather?","stream":true}`, model)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
}

type streamReplay struct {
	via, end            string
	frames              []string
	engine, failWriteOn string
	success             bool
}

func TestResponsesMixedToolTransports(t *testing.T) {
	server := newStreamRouteServer(t)
	frames := mixedToolChatFrames()
	noFinish := slices.Clone(frames)
	noFinish[2] = strings.Replace(noFinish[2], `,"finish_reason":"tool_calls"`, "", 1)
	noToolID := slices.Clone(frames)
	noToolID[0] = strings.Replace(noToolID[0], `"id":"call_7",`, "", 1)
	// Old Ollama nodes combine the last delta, finish and usage, then leave the socket open.
	combined := append(slices.Clone(frames[:2]), `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"北京\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`)
	for i, tc := range []streamReplay{
		{via: "http", end: "done", frames: frames, success: true},
		{via: "http", end: "eof", frames: frames, success: true},
		{via: "ws", end: "done", frames: frames, success: true},
		{via: "ws", end: "close", frames: frames, success: true},
		{via: "ws", end: "done-without-finish", frames: noFinish, success: true},
		{via: "ws", end: "done-missing-tool-id", frames: noToolID},
		{via: "ws", end: "close-without-finish", frames: noFinish},
		{via: "http", end: "truncated-after-finish", frames: frames},
		{via: "ws", end: "disconnect-after-finish", frames: frames},
		{via: "ws", end: "model-error", frames: combined, engine: "vllm"},
		{via: "ws", end: "legacy-ollama", frames: combined, engine: "ollama", success: true},
		{via: "http", end: "done", frames: frames, failWriteOn: "response.output_text.delta"},
		{via: "ws", end: "done", frames: frames, failWriteOn: "response.completed"},
		{via: "ws", end: "close-without-finish", frames: noFinish, failWriteOn: "response.failed"},
	} {
		name := tc.via + "/" + tc.end
		if tc.failWriteOn != "" {
			name += "/write-fails-on-" + tc.failWriteOn
		}
		t.Run(name, func(t *testing.T) {
			userID := fmt.Sprintf("u%d", i+1)
			seedStreamTestUser(t, server.DB, userID)
			model := &public.Model{Name: fmt.Sprintf("stream-%d", i), UpstreamFormat: public.FormatOpenAI, Engine: tc.engine, IPPM: 2, OPPM: 6}
			w := &streamTestWriter{ResponseRecorder: httptest.NewRecorder(), failOn: tc.failWriteOn}
			var clientID string
			if tc.via == "http" {
				clientID = replayDirectStream(t, server, model, userID, tc, w)
			} else {
				clientID = replayNodeStream(t, server, model, userID, tc, w)
			}
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" {
				t.Fatalf("expected SSE, got HTTP %d, headers %v, body %s", w.Code, w.Header(), w.Body)
			}
			switch {
			case tc.success:
				assertMixedToolResponses(t, w.Body.String())
			case tc.failWriteOn != "":
				if !w.failed || w.writesAfterFailure != 0 {
					t.Errorf("failed on %s = %t; writes after failure = %d", tc.failWriteOn, w.failed, w.writesAfterFailure)
				}
			default:
				body := w.Body.String()
				if strings.Contains(body, `"call_id":""`) || (tc.end == "done-missing-tool-id" && strings.Contains(body, `"type":"function_call"`)) {
					t.Errorf("published a tool call without an upstream ID: %s", body)
				}
				if strings.Count(body, `"type":"response.failed"`) != 1 || strings.Contains(body, `"type":"response.completed"`) {
					t.Errorf("expected only failed termination: %s", body)
				}
				const terminator = "data: [DONE]\n\n"
				if strings.Count(body, terminator) != 1 || !strings.HasSuffix(body, terminator) {
					t.Errorf("expected one [DONE] after failure: %s", body)
				}
			}
			assertStreamBilling(t, server, userID, clientID, model.Name, tc.success)
		})
	}
}

func TestTranslatedChatStreamUsage(t *testing.T) {
	const chat = `{"model":"M","stream":true,"messages":[{"role":"user","content":"hi"}]`
	const usage = `,"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}`
	for _, tc := range []struct {
		name, options, counts string
		wantTrailer, invalid  bool
	}{
		{"default", "", usage, true, false},
		{"empty-options", `,"stream_options":{}`, usage, true, false},
		{"null-options", `,"stream_options":null`, usage, true, false},
		{"requested", `,"stream_options":{"include_usage":true}`, usage, true, false},
		{"disabled", `,"stream_options":{"include_usage":false}`, usage, false, false},
		{"missing", `,"stream_options":{"include_usage":true}`, "", false, false},
		{"zero", `,"stream_options":{"include_usage":true}`, `,"usage":{}`, false, false},
		{"omitted-total", "", `,"usage":{"input_tokens":2,"output_tokens":1}`, true, false},
		{"explicit-zero-total", "", `,"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":0}`, false, true},
		{"inconsistent", `,"stream_options":{"include_usage":true}`, `,"usage":{"input_tokens":2,"total_tokens":1}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := preparedTextPlan(t, public.FormatOpenAI, chat+tc.options+`}`)
			p.userConv = &format.OpenAIConverter{}
			x := chatExchange{plan: &p, target: models.ChatCandidate{Format: public.FormatResponses}, upstream: &format.ResponsesConverter{}}
			c, w := newDirectGin()
			x.initStream(c)
			terminal := `{"type":"response.completed","response":{"status":"completed"` + tc.counts + `}}`
			res := x.chunk(c, []byte(terminal), false, false)
			if !res.completed || res.usage.invalid != tc.invalid || (res.usage.TotalTokens == 3) != (tc.wantTrailer || tc.name == "disabled") {
				t.Fatalf("incorrect settlement data: %+v", res)
			}
			body := w.Body.String()
			if strings.Count(body, `"finish_reason":"stop"`) != 1 || strings.Count(body, "data: [DONE]") != 1 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
				t.Fatalf("incomplete empty answer: %s", body)
			}
			if strings.Contains(body, `"choices":[]`) != tc.wantTrailer || strings.Contains(body, `"usage":{`) != tc.wantTrailer || tc.name == "disabled" && strings.Contains(body, `"usage":`) {
				t.Fatalf("wrong usage visibility: %s", body)
			}
		})
	}
}

func TestTranslatedResponsesStreamUsage(t *testing.T) {
	for _, tc := range []struct {
		from, usage string
		billable    int
	}{
		{"openai", `{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":null}}`, 0},
		{"anthropic", `{"input_tokens":6,"cache_creation_input_tokens":2,"output_tokens":1}`, 2},
	} {
		t.Run(tc.from, func(t *testing.T) {
			up, err := format.GetConverter(tc.from)
			if err != nil {
				t.Fatal(err)
			}
			p := chatPlan{canonical: &public.CanonicalRequest{Model: "M", Stream: true}, userFormat: public.FormatResponses, userConv: &format.ResponsesConverter{}}
			x := chatExchange{plan: &p, upstream: up, target: models.ChatCandidate{Format: tc.from}}
			c, w := newDirectGin()
			x.initStream(c)
			var res chatResult
			if tc.from == "openai" {
				x.chunk(c, []byte(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`), false, false)
				x.chunk(c, []byte(`{"choices":[],"usage":`+tc.usage+`}`), false, false)
				res = x.chunk(c, nil, true, true)
			} else {
				x.chunk(c, []byte(`{"type":"message_start","message":{"usage":`+tc.usage+`}}`), false, false)
				x.chunk(c, []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`), false, false)
				res = x.chunk(c, []byte(`{"type":"message_stop"}`), false, false)
			}
			body := w.Body.String()
			if !res.completed || !res.usage.CacheReadMissing || res.usage.billableCache != tc.billable || !strings.Contains(body, `"total_tokens":9`) || strings.Contains(body, `"input_tokens_details"`) {
				t.Errorf("unexpected cache details or billing: %+v, %s", res.usage, body)
			}
		})
	}
}

func TestTranslatedInvalidUsage(t *testing.T) {
	const chat = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":10}}}`
	const responses = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":8,"output_tokens":1,"total_tokens":7}}`
	for _, tc := range []struct{ from, to, body string }{
		{"responses", "openai", responses},
		{"openai", "responses", chat},
		{"responses", "anthropic", responses},
		{"openai", "openai", chat},
	} {
		up, err := format.GetConverter(tc.from)
		if err != nil {
			t.Fatal(err)
		}
		down, err := format.GetConverter(tc.to)
		if err != nil {
			t.Fatal(err)
		}
		p := chatPlan{canonical: &public.CanonicalRequest{Model: "M"}, userFormat: tc.to, userConv: down}
		x := chatExchange{plan: &p, upstream: up, target: models.ChatCandidate{Format: tc.from}}
		c, w := newDirectGin()
		res := x.completeBody(c, []byte(tc.body))
		if !res.completed || !res.usage.invalid || !strings.Contains(w.Body.String(), `"ok"`) {
			t.Fatalf("%s to %s: invalid usage changed answer or allowed billing: %+v", tc.from, tc.to, res)
		}
		if tc.from == tc.to {
			if w.Body.String() != tc.body {
				t.Errorf("rewrote native reply: %s", w.Body)
			}
			continue
		}
		parsed, err := down.ParseUpstreamResponse(w.Body.Bytes())
		if err != nil || parsed.Usage.InputTokens != 0 || parsed.Usage.OutputTokens != 0 || parsed.Usage.TotalTokens != 0 || !parsed.Usage.CacheReadMissing {
			t.Errorf("%s to %s: exposed invalid usage: %s (%v)", tc.from, tc.to, w.Body, err)
		}
	}
}

func TestTranslatedStreamUnavailableUsage(t *testing.T) {
	for _, to := range []string{public.FormatResponses, public.FormatAnthropic} {
		for _, tc := range []struct {
			name, usage string
			invalid     bool
		}{
			{"missing", "", false},
			{"invalid", `,"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":10}}`, true},
		} {
			t.Run(to+"/"+tc.name, func(t *testing.T) {
				down, err := format.GetConverter(to)
				if err != nil {
					t.Fatal(err)
				}
				p := chatPlan{canonical: &public.CanonicalRequest{Model: "M", Stream: true}, userFormat: to, userConv: down}
				x := chatExchange{plan: &p, upstream: &format.OpenAIConverter{}, target: models.ChatCandidate{Format: public.FormatOpenAI}}
				c, w := newDirectGin()
				x.initStream(c)
				frame := `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]` + tc.usage + `}`
				x.chunk(c, []byte(frame), false, false)
				res := x.chunk(c, nil, true, true)
				body := w.Body.String()
				if !res.completed || res.usage.invalid != tc.invalid || res.usage.TotalTokens != 0 || !strings.Contains(body, `"ok"`) {
					t.Fatalf("unexpected answer or settlement: %+v, %s", res, body)
				}
				if to == public.FormatResponses {
					if !strings.Contains(body, `"type":"response.completed"`) || strings.Contains(body, `"usage":{`) {
						t.Errorf("expected completed Responses stream without usage: %s", body)
					}
				} else if !strings.Contains(body, `"type":"message_stop"`) || strings.Contains(body, `"cache_read_input_tokens"`) || strings.Contains(body, `"input_tokens":8`) {
					t.Errorf("expected completed Messages stream without a cache sample: %s", body)
				}
			})
		}
	}
}

func TestTranslatedChatFailedStream(t *testing.T) {
	for _, end := range []string{"", `{"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`} {
		p := preparedTextPlan(t, public.FormatOpenAI, `{"model":"M","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`)
		p.userConv = &format.OpenAIConverter{}
		x := chatExchange{plan: &p, target: models.ChatCandidate{Format: public.FormatResponses}, upstream: &format.ResponsesConverter{}}
		c, w := newDirectGin()
		x.initStream(c)
		x.chunk(c, []byte(`{"type":"response.output_text.delta","delta":"partial"}`), false, false)
		res := x.chunk(c, []byte(end), end == "", false)
		if res.completed || res.failure.reason == "" || res.usage.TotalTokens != 0 {
			t.Fatalf("expected failed response: %+v", res)
		}
		p.finishFailedStream(c)
		body := w.Body.String()
		if !strings.Contains(body, `"content":"partial"`) || strings.Contains(body, `"choices":[]`) || strings.Contains(body, `"usage":{`) || strings.Contains(body, `"finish_reason":"`) || strings.Count(body, "data: [DONE]") != 1 {
			t.Fatalf("wrong failed termination: %s", body)
		}
	}
}

func TestNativeNodeStreamOutlivesFirstWindow(t *testing.T) {
	gateway, node := streamSocketPair(t)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
	// Four minutes of output every ten seconds, with two milliseconds per simulated second.
	const second = 2 * time.Millisecond
	start := time.Now()
	reader := &nodeResponseReader{conn: gateway, fingerprint: "long-chat", window: 180 * second, totalDeadline: start.Add(600 * second)}
	reader.setWindow(start, "first frame timeout")
	sent := make(chan error, 1)
	go func() {
		defer node.Close()
		tick := time.NewTicker(10 * second)
		defer tick.Stop()
		chunk := public.WSMessage{Type: public.MESSAGE_STREAM, Content: json.RawMessage(`{"choices":[{"delta":{"content":"token"}}]}`)}
		for range 24 {
			<-tick.C
			if err := node.WriteJSON(chunk); err != nil {
				sent <- err
				return
			}
		}
		sent <- node.WriteJSON(public.WSMessage{Type: public.CLOSE, Content: public.ChatStreamDone})
	}()
	plan := chatPlan{canonical: &public.CanonicalRequest{Stream: true}, userFormat: public.FormatOpenAI, userConv: &format.OpenAIConverter{}}
	x := chatExchange{plan: &plan, fp: reader.fingerprint, upstream: &format.OpenAIConverter{}, target: models.ChatCandidate{Format: public.FormatOpenAI}}
	x.initStream(c)
	finished := x.readNode(c, &nodeAttempt{}, reader).completed
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	body := w.Body.String()
	if !finished || strings.Count(body, `"content":"token"`) != 24 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("incomplete native stream: %s", body)
	}
}

func TestResponsesNodeReadTimeoutAfterPartialOutput(t *testing.T) {
	server := newStreamRouteServer(t)
	const userID, model, clientID = "timeout-user", "timeout-model", "timeout-node"
	seedStreamTestUser(t, server.DB, userID)
	gateway, node := streamSocketPair(t)

	// Include finish and usage to verify that neither is enough to bill a timed-out stream.
	deadline := time.Now().Add(5 * time.Second)
	if err := node.SetWriteDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := node.WriteJSON(public.WSMessage{
		Type:    public.MESSAGE_STREAM,
		Content: json.RawMessage(`{"choices":[{"delta":{"content":"partial answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`),
	}); err != nil {
		t.Fatal(err)
	}
	reader := &nodeResponseReader{conn: gateway, fingerprint: "timeout-request", window: 100 * time.Millisecond, totalDeadline: deadline}
	reader.setWindow(time.Now(), "first frame timeout")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", nil)
	c.Set("user_id", userID)
	plan := chatPlan{canonical: &public.CanonicalRequest{Model: model, Stream: true}, userFormat: public.FormatResponses, userConv: &format.ResponsesConverter{}, selection: models.ChatSelection{UserID: userID}}
	x := chatExchange{plan: &plan, fp: reader.fingerprint, upstream: &format.OpenAIConverter{}, legacy: true,
		target: models.ChatCandidate{Format: public.FormatOpenAI, BackendID: clientID, Node: &models.Client{ID: clientID}, Quote: models.ChatPrice{IPPM: 2, OPPM: 6}}}
	x.initStream(c)
	x.finishLegacy(c, server, false, x.readNode(c, &nodeAttempt{}, reader))

	body := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || !w.Flushed {
		t.Fatalf("expected flushed SSE, got HTTP %d, headers %v, body %s", w.Code, w.Header(), body)
	}
	const failure = `"type":"response.failed"`
	const done = "data: [DONE]\n\n"
	beforeFailure, failedFrame, failed := strings.Cut(body, failure)
	_, afterFailure, separated := strings.Cut(failedFrame, "\n\n")
	if !failed || !strings.Contains(beforeFailure, `"type":"response.output_text.delta"`) || !strings.Contains(beforeFailure, `"delta":"partial answer"`) {
		t.Errorf("expected partial text before the failure: %s", body)
	}
	if !separated || afterFailure != done || strings.Count(body, failure) != 1 || strings.Count(body, done) != 1 ||
		strings.Contains(body, `"type":"response.completed"`) || strings.Contains(body, `"type":"response.incomplete"`) {
		t.Errorf("expected only one failure followed by one [DONE]: %s", body)
	}
	assertReplayBilling(t, server, userID, clientID, model, nil)
}

type replayUsage struct {
	Input  int `json:"input_tokens"`
	Output int `json:"output_tokens"`
	Total  int `json:"total_tokens"`
}

type wantReplayItem struct {
	kind, callID, name, value string
}

type responsesReplaySample struct {
	name, status, incompleteReason string
	frames                         []string
	items                          []wantReplayItem
	usage                          replayUsage
}

func TestResponsesParallelAndLengthTransports(t *testing.T) {
	server := newStreamRouteServer(t)
	textSample := func(finish, status, reason string) responsesReplaySample {
		return responsesReplaySample{
			name: finish, status: status, incompleteReason: reason,
			frames: []string{
				`{"choices":[{"delta":{"content":"partial "}}]}`,
				fmt.Sprintf(`{"choices":[{"delta":{"content":"answer"},"finish_reason":%q}]}`, finish),
				`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`,
			},
			items: []wantReplayItem{{kind: "message", value: "partial answer"}},
			usage: replayUsage{Input: 12, Output: 4, Total: 16},
		}
	}
	for _, sample := range []responsesReplaySample{
		{
			name: "parallel-tools", status: "completed",
			frames: []string{
				`{"choices":[{"delta":{"content":"Checking "}}]}`,
				`{"choices":[{"delta":{"content":"both.","tool_calls":[{"index":0,"id":"call_weather","function":{"name":"get_weather","arguments":"{\"city\":"}},{"index":1,"id":"call_clock","function":{"name":"get_time","arguments":"{\"zone\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"Etc/"}},{"index":0,"function":{"arguments":"\"Oslo\"}"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"UTC\"}"}}]},"finish_reason":"tool_calls"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":9,"total_tokens":26}}`,
			},
			items: []wantReplayItem{
				{kind: "message", value: "Checking both."},
				{kind: "function_call", callID: "call_weather", name: "get_weather", value: `{"city":"Oslo"}`},
				{kind: "function_call", callID: "call_clock", name: "get_time", value: `{"zone":"Etc/UTC"}`},
			},
			usage: replayUsage{Input: 17, Output: 9, Total: 26},
		},
		textSample("length", "incomplete", "max_output_tokens"),
		textSample("stop", "completed", ""),
	} {
		for _, via := range []string{"http", "ws"} {
			t.Run(sample.name+"/"+via, func(t *testing.T) {
				name := sample.name + "-" + via
				userID := "user-" + name
				seedStreamTestUser(t, server.DB, userID)
				model := &public.Model{Name: name, UpstreamFormat: public.FormatOpenAI, IPPM: 2, OPPM: 6}
				w := httptest.NewRecorder()
				replay := replayDirectStream
				if via == "ws" {
					replay = replayNodeStream
				}
				clientID := replay(t, server, model, userID, streamReplay{frames: sample.frames, end: "done", success: true}, w)
				t.Run("billing", func(t *testing.T) { assertReplayBilling(t, server, userID, clientID, name, &sample.usage) })
				assertResponsesReplay(t, w, sample)
			})
		}
	}
}

type replayItem struct {
	ID, Type, Name, Arguments string
	CallID                    string `json:"call_id"`
	Content                   []struct{ Type, Text string }
}

func (want wantReplayItem) check(t *testing.T, event string, i int, item replayItem) {
	t.Helper()
	if item.Type != want.kind || item.CallID != want.callID || item.Name != want.name {
		t.Errorf("%s output[%d] identity = (%q, %q, %q), want (%q, %q, %q)", event, i, item.Type, item.CallID, item.Name, want.kind, want.callID, want.name)
	}
	if event == "response.output_item.added" {
		return
	}
	if want.kind == "message" {
		if len(item.Content) != 1 || item.Content[0].Type != "output_text" || item.Content[0].Text != want.value {
			t.Errorf("%s output[%d] content = %+v, want output_text %q", event, i, item.Content, want.value)
		}
	} else if item.Arguments != want.value {
		t.Errorf("%s output[%d] %s arguments = %q, want %q", event, i, want.callID, item.Arguments, want.value)
	}
}

func assertResponsesReplay(t *testing.T, w *httptest.ResponseRecorder, want responsesReplaySample) {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("expected SSE, got HTTP %d, headers %v, body %s", w.Code, w.Header(), w.Body)
	}
	var terminal, done bool
	seenIDs := make(map[string]bool)
	slots := make([]struct {
		id, deltas string
		closed     bool
	}, len(want.items))
	for _, line := range strings.Split(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if done || (terminal && data != "[DONE]") {
			t.Fatalf("unexpected data after stream termination: %s", data)
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var e struct {
			Type, Delta string
			ItemID      string `json:"item_id"`
			OutputIndex *int   `json:"output_index"`
			Item        replayItem
			Response    struct {
				Status            string
				IncompleteDetails struct{ Reason string } `json:"incomplete_details"`
				Usage             replayUsage
				Output            []replayItem
			}
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatalf("invalid SSE data %q: %v", data, err)
		}
		switch e.Type {
		case "response.completed", "response.incomplete", "response.failed":
			terminal = true
			r := e.Response
			if e.Type != "response."+want.status || r.Status != want.status || r.IncompleteDetails.Reason != want.incompleteReason {
				t.Errorf("terminal event/status/reason = %s/%s/%q, want response.%s/%s/%q", e.Type, r.Status, r.IncompleteDetails.Reason, want.status, want.status, want.incompleteReason)
			}
			if r.Usage != want.usage {
				t.Errorf("terminal usage = %+v, want %+v", r.Usage, want.usage)
			}
			if len(r.Output) != len(slots) {
				t.Errorf("terminal output has %d items, want %d", len(r.Output), len(slots))
			}
			for i, slot := range slots {
				if !slot.closed || slot.deltas != want.items[i].value {
					t.Errorf("output[%d] closed=%t, deltas=%q, want closed with %q", i, slot.closed, slot.deltas, want.items[i].value)
				}
				if i < len(r.Output) {
					if r.Output[i].ID != slot.id {
						t.Errorf("terminal output[%d].id = %q, want %q", i, r.Output[i].ID, slot.id)
					}
					want.items[i].check(t, e.Type, i, r.Output[i])
				}
			}
			continue
		case "response.output_item.added", "response.output_item.done", "response.output_text.delta", "response.function_call_arguments.delta":
		default:
			continue
		}
		if e.OutputIndex == nil || *e.OutputIndex < 0 || *e.OutputIndex >= len(slots) {
			t.Errorf("unexpected output_index: %s", data)
			continue
		}
		i := *e.OutputIndex
		slot := &slots[i]
		switch e.Type {
		case "response.output_item.added":
			if want.items[i].kind == "function_call" && slots[0].deltas != want.items[0].value {
				t.Errorf("%s started after text %q, want %q", e.Item.CallID, slots[0].deltas, want.items[0].value)
			}
			if e.Item.ID == "" || seenIDs[e.Item.ID] || slot.id != "" {
				t.Errorf("empty or duplicate output item: %s", data)
			}
			slot.id = e.Item.ID
			seenIDs[slot.id] = true
			want.items[i].check(t, e.Type, i, e.Item)
		case "response.output_item.done":
			if slot.id == "" || e.Item.ID != slot.id || slot.closed {
				t.Errorf("unexpected item completion: %s", data)
			}
			slot.closed = true
			want.items[i].check(t, e.Type, i, e.Item)
		default:
			text := e.Type == "response.output_text.delta"
			if slot.id == "" || e.ItemID != slot.id || slot.closed || text != (want.items[i].kind == "message") {
				t.Errorf("misrouted delta: %s", data)
			}
			slot.deltas += e.Delta
		}
	}
	if !terminal || !done {
		t.Errorf("expected a terminal event followed by [DONE], got terminal=%t done=%t", terminal, done)
	}
}

func replayDirectStream(t *testing.T, server *models.Server, model *public.Model, userID string, tc streamReplay, w http.ResponseWriter) string {
	t.Helper()
	body := chatSSE(tc.frames, tc.end == "done")
	upstream := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if tc.end == "truncated-after-finish" {
			// net/http reports unexpected EOF even though all four data frames arrived intact.
			w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
		}
		_, _ = io.WriteString(w, body)
	})
	backend := &models.DirectBackend{ID: model.Name, BaseURL: upstream.URL, Enabled: true, Format: public.FormatOpenAI, Models: []*public.Model{model}}
	registerDirectBackend(t, server, backend)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serveStreamRequest(ctx, server, model.Name, userID, w)
	return "direct:" + backend.ID
}

func streamSocketPair(t *testing.T) (gateway, node *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("websocket upgrade: %v", err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(h.Close)
	node, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	gateway = <-accepted
	t.Cleanup(func() { _ = node.Close(); _ = gateway.Close() })
	return gateway, node
}

func TestNodePoolSharedAcrossHTTPHandlers(t *testing.T) {
	server := newStreamRouteServer(t)
	user := seedStreamTestUser(t, server.DB, "requester")
	owner := seedStreamTestUser(t, server.DB, "contributor")
	if err := server.UserDB.SetContributorMembership(owner.ID, models.MembershipVIP, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	control, peer := streamSocketPair(t)
	client := models.NewClient("shared-pool", "127.0.0.1", control)
	client.SetUser(owner)
	server.TrackClient(client)
	t.Cleanup(func() { client.CloseControl(); client.StopControlWriter(); server.UntrackClient(client) })
	limit := 4
	if !server.PublishClient(client, []*public.Model{
		{Name: "chat-model", Engine: "ollama", Type: "LLM"}, {Name: "vector-model", Engine: "ollama", Type: "embedding"},
	}, 0, &limit) {
		t.Fatal("could not publish node")
	}
	const chat, responses, embed = "/v1/chat/completions", "/v1/responses", "/v1/embeddings"
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("user_id", user.ID) })
	router.POST(chat, func(c *gin.Context) { HandleChatRequest(c, server) })
	router.POST(responses, func(c *gin.Context) { HandleMultiFormatChatRequest(c, server, public.FormatResponses) })
	router.POST(embed, func(c *gin.Context) { HandleEmbeddingRequest(c, server) })
	bodies := map[string]string{
		chat:      `{"model":"chat-model","messages":[{"role":"user","content":"hi"}]}`,
		responses: `{"model":"chat-model","input":"hi"}`, embed: `{"model":"vector-model","input":"hi"}`,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var handlers sync.WaitGroup
	defer func() { cancel(); handlers.Wait() }()
	deadline, _ := ctx.Deadline()
	if err := peer.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	post := func(path string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(bodies[path]))
		req.Header.Set("Content-Type", "application/json")
		handlers.Add(1)
		go func() {
			defer handlers.Done()
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			done <- w
		}()
		return done
	}
	read := func(want string) public.WSMessage {
		t.Helper()
		var m public.WSMessage
		if err := peer.ReadJSON(&m); err != nil || m.Type != want {
			t.Fatalf("control frame: got %q, want %q, err %v", m.Type, want, err)
		}
		return m
	}
	pending := map[string]bool{}
	hold := func(path, typ string) (string, <-chan *httptest.ResponseRecorder) {
		t.Helper()
		done := post(path)
		fp := read(typ).FingerPrint
		if fp == "" || pending[fp] {
			t.Fatalf("invalid dispatch fingerprint %q", fp)
		}
		pending[fp] = true
		return fp, done
	}
	hold(chat, public.MESSAGE)
	hold(responses, public.MESSAGE)
	fp, embeddingDone := hold(embed, public.EMBEDDING_REQUEST)
	hold(chat, public.MESSAGE)
	for _, path := range []string{chat, responses, embed} {
		if w := <-post(path); w.Code < 400 || ctx.Err() != nil {
			t.Fatalf("full pool on %s: HTTP %d, body %s, context %v", path, w.Code, w.Body, ctx.Err())
		}
	}
	// A marker on the same ordered socket proves rejected requests produced no dispatch.
	if err := client.SendControl(public.WSMessage{Type: "barrier"}); err != nil {
		t.Fatal(err)
	}
	read("barrier")
	if n := client.GetActiveConnections(); n != 4 {
		t.Fatalf("full pool has %d reservations", n)
	}
	response, nodeResponse := streamSocketPair(t)
	if !server.AttachResponse(fp, response) || server.AttachResponse(fp, response) {
		t.Fatal("expected exactly one response socket for the embedding request")
	}
	if err := nodeResponse.WriteJSON(public.WSMessage{Type: public.EMBEDDING_RESPONSE, FingerPrint: fp,
		Content: json.RawMessage(`{"model":"vector-model","data":[{"embedding":[0.5]}],"usage":{"total_tokens":1}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if w := <-embeddingDone; w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "0.5") {
		t.Fatalf("embedding completion: HTTP %d, body %s", w.Code, w.Body)
	}
	if n := client.GetActiveConnections(); n != 3 || server.AttachResponse(fp, response) {
		t.Fatalf("completed attempt still accepts responses or reservations = %d, want 3", n)
	}
	delete(pending, fp)
	hold(embed, public.EMBEDDING_REQUEST)
	cancel()
	handlers.Wait()
	for range 4 {
		m := read(public.CLOSE)
		if !pending[m.FingerPrint] || m.Content != public.ABORT {
			t.Fatalf("unexpected abort %+v", m)
		}
		delete(pending, m.FingerPrint)
	}
	if n := client.GetActiveConnections(); n != 0 {
		t.Fatalf("after cancel: %d reservations", n)
	}
}

func replayNodeStream(t *testing.T, server *models.Server, model *public.Model, userID string, tc streamReplay, w http.ResponseWriter) string {
	t.Helper()
	control, nodeControl := streamSocketPair(t)
	response, nodeResponse := streamSocketPair(t)
	owner := seedStreamTestUser(t, server.DB, "owner-"+model.Name)
	client := &models.Client{ID: "node-" + model.Name, User: owner, UserID: owner.ID, Models: []*public.Model{model}, Status: "online", ControlConn: control}
	if err := server.ClientDB.SaveClient(client); err != nil {
		t.Fatal(err)
	}
	server.TrackClient(client)
	if !server.PublishClient(client, client.Models, 0, nil) {
		t.Fatal("could not publish test node")
	}
	t.Cleanup(func() { server.UntrackClient(client) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	deadline, _ := ctx.Deadline()
	_ = nodeControl.SetReadDeadline(deadline)
	_ = nodeResponse.SetWriteDeadline(deadline)
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveStreamRequest(ctx, server, model.Name, userID, w)
	}()
	defer func() {
		cancel()
		_ = response.Close()
		<-done
	}()

	var req public.WSMessage
	if err := nodeControl.ReadJSON(&req); err != nil || req.Type != public.MESSAGE || req.Format != public.FormatOpenAI || req.FingerPrint == "" {
		t.Fatalf("invalid node request: %+v, err %v", req, err)
	}
	if !server.AttachResponse(req.FingerPrint, response) {
		t.Fatal("response waiter not installed before dispatch")
	}
	send := func(typ string, content any) {
		t.Helper()
		if err := nodeResponse.WriteJSON(public.WSMessage{Type: typ, Content: content, FingerPrint: req.FingerPrint}); err != nil {
			t.Fatalf("send %s: %v", typ, err)
		}
	}
	for _, frame := range tc.frames {
		send(public.MESSAGE_STREAM, json.RawMessage(frame))
	}
	switch tc.end {
	case "done", "done-without-finish", "done-missing-tool-id":
		send(public.CLOSE, public.ChatStreamDone)
	case "close", "close-without-finish":
		send(public.CLOSE, nil)
	case "disconnect-after-finish":
		_ = nodeResponse.Close()
	case "model-error":
		send(public.MODEL_ERROR, "local upstream error")
	case "legacy-ollama": // no CLOSE; old nodes wait for the gateway to close the socket
	default:
		t.Fatalf("unknown node termination %q", tc.end)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("handler did not terminate on %s", tc.end)
	}
	if server.ExpectResponse(req.FingerPrint) == nil {
		t.Error("response waiter still registered after the request")
	}
	server.DiscardResponse(req.FingerPrint)
	if client.GetActiveConnections() != 0 {
		t.Error("node pool slot still held after the request")
	}
	if tc.success {
		// Billing also notifies the node asynchronously. Wait before closing the control socket and DB.
		var income public.WSMessage
		if err := nodeControl.ReadJSON(&income); err != nil || income.Type != public.INCOME {
			t.Errorf("expected node income update, got %+v, err %v", income, err)
		}
	}
	return client.ID
}

type streamTestWriter struct {
	*httptest.ResponseRecorder
	failOn             string
	failed             bool
	writesAfterFailure int
}

func (w *streamTestWriter) Write(p []byte) (int, error) {
	if w.failed {
		w.writesAfterFailure++
		return 0, io.ErrClosedPipe
	}
	if w.failOn != "" && strings.Contains(string(p), `"type":"`+w.failOn+`"`) {
		w.failed = true
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func (w *streamTestWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func assertMixedToolResponses(t *testing.T, body string) {
	t.Helper()
	type item struct {
		ID, Type, Name, Arguments string
		CallID                    string `json:"call_id"`
		Content                   []struct{ Text string }
	}
	var text, toolID string
	var args []string
	var added, completed, done int
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done++
			continue
		}
		if completed > 0 || done > 0 {
			t.Fatalf("event after stream termination: %s", data)
		}
		var e struct {
			Type, Delta string
			Item        item
			ItemID      string `json:"item_id"`
			Index       int    `json:"output_index"`
			Response    struct {
				Status string
				Output []item
				Usage  struct {
					Input  int `json:"input_tokens"`
					Output int `json:"output_tokens"`
					Total  int `json:"total_tokens"`
				}
			}
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		switch e.Type {
		case "response.failed":
			t.Fatalf("unexpected failure: %s", data)
		case "response.output_item.added":
			added++
			if e.Item.Type == "function_call" {
				if toolID != "" || e.Item.ID == "" || e.Item.CallID != "call_7" || e.Item.Name != "get_weather" || e.Index != 1 {
					t.Fatalf("wrong tool item: %s", data)
				}
				toolID = e.Item.ID
			}
		case "response.output_text.delta":
			text += e.Delta
		case "response.function_call_arguments.delta":
			if toolID == "" || e.ItemID != toolID || e.Index != 1 {
				t.Fatalf("wrong tool for argument delta: %s", data)
			}
			if e.Delta != "" {
				args = append(args, e.Delta)
			}
		case "response.completed":
			completed++
			out, usage := e.Response.Output, e.Response.Usage
			if len(out) != 2 || out[0].Type != "message" || len(out[0].Content) != 1 || out[0].Content[0].Text != "查一下天气" || out[1].Type != "function_call" || out[1].ID != toolID || out[1].CallID != "call_7" || out[1].Name != "get_weather" || out[1].Arguments != `{"city":"北京"}` {
				t.Fatalf("wrong completed output: %s", data)
			}
			if e.Response.Status != "completed" || usage.Input != 10 || usage.Output != 3 || usage.Total != 13 {
				t.Fatalf("wrong completed status or usage: %s", data)
			}
		}
	}
	if text != "查一下天气" || added != 2 || completed != 1 || done != 1 || !slices.Equal(args, []string{`{"city":`, `"北京"}`}) {
		t.Fatalf("text=%q added=%d completed=%d done=%d argument deltas=%q", text, added, completed, done, args)
	}
}

func assertStreamBilling(t *testing.T, server *models.Server, userID, clientID, model string, success bool) {
	t.Helper()
	var want *replayUsage
	if success {
		want = &replayUsage{Input: 10, Output: 3, Total: 13}
	}
	assertReplayBilling(t, server, userID, clientID, model, want)
}

func assertReplayBilling(t *testing.T, server *models.Server, userID, clientID, model string, want *replayUsage) {
	t.Helper()
	usages, count, err := server.TokenUsageDB.GetUserTokenUsagePaged(userID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	var cost float64
	if want != nil {
		cost = float64(want.Input*2+want.Output*6) / 1e6
		if count != 1 || len(usages) != 1 {
			t.Fatalf("usage rows = %d, want exactly one", count)
		}
		u := usages[0]
		if u.ClientID != clientID || u.Model != model || u.InputTokens != want.Input || u.OutputTokens != want.Output || u.TotalTokens != want.Total || math.Abs(u.Cost-cost) > 1e-12 {
			t.Errorf("wrong usage record for %s/%s: %+v, want %+v costing %g", clientID, model, u, *want, cost)
		}
	} else if count != 0 {
		t.Errorf("failed request recorded %d usage rows", count)
	}
	balance, spent, err := server.UserDB.GetBalance(userID)
	if err != nil || math.Abs(balance-(1000-cost)) > 1e-10 || math.Abs(spent-cost) > 1e-12 {
		t.Errorf("balance=%v spent=%v err=%v, want balance=%v spent=%v", balance, spent, err, 1000-cost, cost)
	}
}
