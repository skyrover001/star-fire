package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/sashabaranov/go-openai"
	"gorm.io/gorm"
)

// newDirectTestServer 构造一个带 :memory: sqlite 的 Server，含计费所需 DB。
func newDirectTestServer(t *testing.T) *models.Server {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	server := &models.Server{
		DirectBackendDB: models.NewDirectBackendDB(db),
		TokenUsageDB:    models.NewTokenUsageDB(db),
		UserDB:          models.NewUserDB(db),
		UserPriceCapDB:  models.NewUserPriceCapDB(db),
	}
	seedStreamTestUser(t, db, "u1")
	return server
}

func seedStreamTestUser(t *testing.T, db *gorm.DB, id string) *models.User {
	t.Helper()
	user := &models.User{ID: id, Username: id, Password: "x", Balance: 1000}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	return user
}

// newDirectGin 构造 gin 测试上下文，并注入 user_id。
func newDirectGin() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("user_id", "u1")
	return c, w
}

// mockDirectBackend 起一个 httptest 后端，按 handler 处理 /chat/completions。
func mockDirectBackend(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// registerDirectBackend 保存后端到 DB 并载入注册表。
func registerDirectBackend(t *testing.T, server *models.Server, b *models.DirectBackend) {
	t.Helper()
	if err := server.DirectBackendDB.Save(b); err != nil {
		t.Fatalf("save backend: %v", err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load backends: %v", err)
	}
}

// Exercise a single already-selected OpenAI supply with an optional downstream converter.
func handleDirectChat(c *gin.Context, s *models.Server, b *models.DirectBackend, req public.ExtendedChatRequest, user string, converters ...format.Converter) bool {
	if req.Model == "" {
		req.Model = "test-model"
	}
	if b.Models == nil {
		b.Models = []*public.Model{{Name: req.Model}}
	}
	target, ok := b.ChatCandidate(req.Model)
	if !ok {
		panic("missing Direct test model: " + req.Model)
	}
	body := req.RawBody
	if len(body) == 0 {
		var err error
		body, err = req.BuildRequestBody()
		if err != nil {
			return false
		}
	}
	plan := chatPlan{raw: body, native: &req.ChatCompletionRequest, userFormat: public.FormatOpenAI, userConv: &format.OpenAIConverter{},
		canonical: &public.CanonicalRequest{Model: req.Model, Stream: req.Stream}, selection: models.ChatSelection{UserID: user, Model: req.Model}}
	if err := plan.prepare(); err != nil {
		return false
	}
	if len(converters) != 0 && converters[0] != nil {
		plan.userConv, plan.userFormat = converters[0], public.FormatResponses
		if format.IsAnthropic(plan.userConv) {
			plan.userFormat = public.FormatAnthropic
		}
	}
	b.IncrActive()
	x := chatExchange{plan: &plan, target: target, legacy: true, fp: "test-attempt"}
	end := time.Now().Add(chatMaxDuration())
	return x.finishLegacy(c, s, false, x.run(c, s, end, end))
}

func TestAnthropicSSEEventNames(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		event  *public.CanonicalStreamEvent
		failed bool
	}{
		{name: "empty"},
		{name: "text", event: &public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "hello"}},
		{name: "tool", event: &public.CanonicalStreamEvent{Type: public.StreamEventToolCallDelta, ToolCall: &public.CanonicalToolCall{ID: "call_1", Name: "weather"}}},
		{name: "error", failed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, recorder := newDirectGin()
			ctx.Writer.Header().Set("Content-Type", "text/event-stream")
			converter := &format.AnthropicConverter{}
			plan := chatPlan{userConv: converter, canonical: &public.CanonicalRequest{Model: "test-model"}}
			writer := plan.newUserStreamWriter(ctx)
			if scenario.event != nil {
				if err := writeUserStreamEvent(ctx, nil, scenario.event, converter, writer); err != nil {
					t.Fatal(err)
				}
			}
			if err := finishUserStream(ctx, converter, writer, scenario.failed); err != nil {
				t.Fatal(err)
			}
			body := recorder.Body.String()
			if strings.Contains(body, "[DONE]") {
				t.Fatal("Anthropic stream must not contain [DONE]")
			}
			for _, frame := range strings.Split(strings.TrimSpace(body), "\n\n") {
				lines := strings.Split(frame, "\n")
				if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
					t.Fatalf("expected named SSE event, got %q", frame)
				}
				var payload struct {
					Type string `json:"type"`
				}
				if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &payload); err != nil {
					t.Fatal(err)
				}
				if lines[0] != "event: "+payload.Type {
					t.Fatalf("SSE event name does not match payload: %q", frame)
				}
			}
			if scenario.failed {
				if !strings.HasPrefix(body, "event: error\n") {
					t.Fatal(body)
				}
			} else if !strings.Contains(body, "event: message_delta\n") || !strings.Contains(body, `"stop_reason":"end_turn"`) || !strings.HasSuffix(body, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
				t.Fatalf("missing named termination events: %s", body)
			}
		})
	}
}

func TestDirectChatNonStream(t *testing.T) {
	srv := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		// 校验鉴权头
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Choices: []openai.ChatCompletionChoice{{Message: openai.ChatCompletionMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
			Usage: openai.Usage{
				PromptTokens:     10,
				CompletionTokens: 20,
				TotalTokens:      30,
				PromptTokensDetails: &openai.PromptTokensDetails{
					CachedTokens: 4,
				},
			},
		})
	})

	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: srv.URL, Format: "openai",
		Enabled: true, MaxConns: 4, Priority: 1, APIKey: "sk-test",
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5}},
	}
	registerDirectBackend(t, server, b)

	c, w := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}

	if done := handleDirectChat(c, server, b, req, "u1"); !done {
		t.Fatalf("handleDirectChat done=false, want true")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	// 计费应写入 TokenUsage
	var resp openai.ChatCompletionResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Usage.PromptTokens != 10 {
		t.Fatalf("usage prompt = %d, want 10", resp.Usage.PromptTokens)
	}
	// 验证 TokenUsage 落库
	usages, _, err := server.TokenUsageDB.GetUserTokenUsagePaged("u1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 1, 10)
	if err != nil || len(usages) == 0 {
		t.Fatalf("no token usage recorded: %v, len=%d", err, len(usages))
	}
	if usages[0].ClientID != "direct:b1" {
		t.Fatalf("clientID = %s, want direct:b1", usages[0].ClientID)
	}
	if usages[0].CachedTokens != 4 {
		t.Fatalf("cached = %d, want 4", usages[0].CachedTokens)
	}
	// 成功应采样可靠性 1，EMA 从 0.5 上升
	if ema := b.GetReliabilityEMA(); ema <= 0.5 {
		t.Fatalf("reliability EMA = %v, want > 0.5 after success", ema)
	}
}

func TestDirectChatAnthropicStream(t *testing.T) {
	for _, scenario := range []struct {
		finishReason string
		stopReason   string
	}{
		{finishReason: "stop", stopReason: "end_turn"},
		{finishReason: "length", stopReason: "max_tokens"},
		{finishReason: "tool_calls", stopReason: "tool_use"},
	} {
		t.Run(scenario.finishReason, func(t *testing.T) {
			upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "text/event-stream")
				if scenario.finishReason == "tool_calls" {
					fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"weather\",\"arguments\":\"{}\"}}]}}]}\n\n")
				} else {
					fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
				}
				fmt.Fprintf(writer, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":%q}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"total_tokens\":3}}\n\ndata: [DONE]\n\n", scenario.finishReason)
			})
			server := newDirectTestServer(t)
			backend := &models.DirectBackend{ID: "anthropic-test", BaseURL: upstream.URL, Format: "openai", Enabled: true, MaxConns: 4}
			ctx, recorder := newDirectGin()
			request := public.ExtendedChatRequest{}
			request.Model = "test-model"
			request.Stream = true
			request.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}
			if !handleDirectChat(ctx, server, backend, request, "u1", &format.AnthropicConverter{}) {
				t.Fatal("handleDirectChat returned false")
			}
			body := recorder.Body.String()
			if !strings.HasPrefix(body, "event: message_start\n") || !strings.Contains(body, "event: message_delta\n") || !strings.HasSuffix(body, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
				t.Fatalf("missing named lifecycle events: %s", body)
			}
			if !strings.Contains(body, `"stop_reason":"`+scenario.stopReason+`"`) || strings.Contains(body, "[DONE]") {
				t.Fatalf("invalid Anthropic termination: %s", body)
			}
		})
	}
}

func TestDirectStreamBilling(t *testing.T) {
	for _, userFormat := range []string{public.FormatOpenAI, public.FormatAnthropic, public.FormatResponses} {
		t.Run(userFormat, func(t *testing.T) {
			upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
				var body struct {
					StreamOptions struct {
						IncludeUsage bool `json:"include_usage"`
					} `json:"stream_options"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				writer.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				if body.StreamOptions.IncludeUsage {
					fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n")
				}
				fmt.Fprint(writer, "data: [DONE]\n\n")
			})
			server := newDirectTestServer(t)
			backend := &models.DirectBackend{ID: "billing", BaseURL: upstream.URL, Models: []*public.Model{{Name: "test-model", IPPM: 2, OPPM: 6, CIPPM: 0.5}}}
			ctx, _ := newDirectGin()
			request := public.ExtendedChatRequest{}
			request.Model = "test-model"
			request.Stream = true
			request.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}
			var converter format.Converter
			if userFormat != public.FormatOpenAI {
				var err error
				converter, err = format.GetConverter(userFormat)
				if err != nil {
					t.Fatal(err)
				}
			}
			if !handleDirectChat(ctx, server, backend, request, "u1", converter) {
				t.Fatal("request failed")
			}
			usages, _, err := server.TokenUsageDB.GetUserTokenUsagePaged("u1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 1, 10)
			if err != nil || len(usages) != 1 {
				t.Fatalf("want exactly one usage row, got %d: %v", len(usages), err)
			}
			if usages[0].ClientID != "direct:billing" || usages[0].CachedTokens != 4 || usages[0].TotalTokens != 12 {
				t.Fatalf("incorrect usage: %+v", usages[0])
			}
			const expectedCost = 26.0 / 1000000
			if math.Abs(usages[0].Cost-expectedCost) > 1e-12 {
				t.Fatalf("cost = %v, want %v", usages[0].Cost, expectedCost)
			}
			balance, spent, err := server.UserDB.GetBalance("u1")
			if err != nil || math.Abs(spent-expectedCost) > 1e-9 || math.Abs(balance-(1000-expectedCost)) > 1e-9 {
				t.Fatalf("incorrect deduction: balance=%v spent=%v err=%v", balance, spent, err)
			}
			if backend.GetCacheHitEMA() != 0.4 {
				t.Fatalf("cache feedback = %v, want 0.4", backend.GetCacheHitEMA())
			}
		})
	}
}

func TestDirectChatStream(t *testing.T) {
	srv := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fl.Flush()
		fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\" there\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}\n\n")
		fl.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	})

	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: srv.URL, Format: "openai",
		Enabled: true, MaxConns: 4, Priority: 1,
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5}},
	}
	registerDirectBackend(t, server, b)

	c, w := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Stream = true
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}

	if done := handleDirectChat(c, server, b, req, "u1"); !done {
		t.Fatalf("handleDirectChat done=false, want true")
	}
	body := w.Body.String()
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream missing [DONE]: %s", body)
	}
	usages, _, err := server.TokenUsageDB.GetUserTokenUsagePaged("u1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 1, 10)
	if err != nil || len(usages) == 0 {
		t.Fatalf("no token usage recorded: %v, len=%d", err, len(usages))
	}
	if usages[0].TotalTokens != 8 {
		t.Fatalf("total = %d, want 8", usages[0].TotalTokens)
	}
	// 流式成功应采样可靠性 1，EMA 从 0.5 上升
	if ema := b.GetReliabilityEMA(); ema <= 0.5 {
		t.Fatalf("reliability EMA = %v, want > 0.5 after stream success", ema)
	}
}

func TestDirectChatConvertsResponseToResponsesFormat(t *testing.T) {
	srv := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			ID: "chatcmpl-1", Model: "qwen3-32b",
			Choices: []openai.ChatCompletionChoice{{
				Message:      openai.ChatCompletionMessage{Role: "assistant", Content: "hello"},
				FinishReason: "stop",
			}},
			Usage: openai.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3},
		})
	})
	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: srv.URL, Format: "openai", Enabled: true, MaxConns: 4,
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2, OPPM: 6}},
	}
	registerDirectBackend(t, server, b)
	responsesConv, err := format.GetConverter(public.FormatResponses)
	if err != nil {
		t.Fatalf("get Responses converter: %v", err)
	}
	c, w := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}
	if done := handleDirectChat(c, server, b, req, "u1", responsesConv); !done {
		t.Fatal("handleDirectChat done=false, want true")
	}
	var response struct {
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode Responses body: %v", err)
	}
	if len(response.Output) != 1 || len(response.Output[0].Content) != 1 || response.Output[0].Content[0].Text != "hello" {
		t.Fatalf("unexpected converted response: %s", w.Body.String())
	}
}

func TestDirectNonStreamReasoning(t *testing.T) {
	upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		fmt.Fprint(writer, `{"choices":[{"message":{"role":"assistant","reasoning_content":"plan","tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	})
	server := newDirectTestServer(t)
	backend := &models.DirectBackend{ID: "reasoning", BaseURL: upstream.URL}
	ctx, _ := newDirectGin()
	ctx.Set("reasoning_conv_key", "conversation")
	request := public.ExtendedChatRequest{}
	request.Model = "test-model"
	if !handleDirectChat(ctx, server, backend, request, "u1", &format.AnthropicConverter{}) {
		t.Fatal("request failed")
	}
	if got := server.GetReasoning("conversation")["call_1"]; got != "plan" {
		t.Fatalf("saved reasoning = %q, want plan", got)
	}
}

type failingDirectConverter struct {
	format.AnthropicConverter
}

func (converter *failingDirectConverter) BuildResponse(response *public.CanonicalResponse) ([]byte, error) {
	return nil, errors.New("local conversion failed")
}

func TestDirectAdapterErrorDoesNotCooldown(t *testing.T) {
	upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		fmt.Fprint(writer, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	})
	server := newDirectTestServer(t)
	backend := &models.DirectBackend{ID: "adapter", BaseURL: upstream.URL}
	ctx, _ := newDirectGin()
	if handleDirectChat(ctx, server, backend, public.ExtendedChatRequest{}, "u1", &failingDirectConverter{}) {
		t.Fatal("conversion failure should not report success")
	}
	if backend.GetFailures() != 0 || backend.InCooldown() || backend.GetReliabilityEMA() != 0.5 {
		t.Fatal("local conversion error must not penalize backend")
	}
}

func TestDirectInvalidNonStreamResponse(t *testing.T) {
	upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		fmt.Fprint(writer, "<html>not JSON</html>")
	})
	server := newDirectTestServer(t)
	backend := &models.DirectBackend{ID: "invalid", BaseURL: upstream.URL}
	ctx, recorder := newDirectGin()
	if handleDirectChat(ctx, server, backend, public.ExtendedChatRequest{}, "u1") {
		t.Fatal("invalid upstream JSON must not be returned as success")
	}
	if recorder.Body.Len() != 0 || backend.GetFailures() != 1 {
		t.Fatal("invalid upstream response should be retryable and count as backend failure")
	}
}

func mixedToolChatFrames() []string {
	return []string{
		`{"choices":[{"delta":{"content":"查一下天气","tool_calls":[{"index":0,"id":"call_7","function":{"name":"get_weather"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"北京\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`,
	}
}

func chatSSE(frames []string, done bool) string {
	var body strings.Builder
	for _, frame := range frames {
		fmt.Fprintf(&body, "data: %s\n\n", frame)
	}
	if done {
		body.WriteString("data: [DONE]\n\n")
	}
	return body.String()
}

func TestDirectChatMixedToolStream(t *testing.T) {
	body := chatSSE(mixedToolChatFrames(), true)
	upstream := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write body: %v", err)
		}
	})
	ctx, recorder := newDirectGin()
	backend := &models.DirectBackend{ID: "mixed", BaseURL: upstream.URL}
	req := public.ExtendedChatRequest{}
	req.Model, req.Stream = "test-model", true
	if !handleDirectChat(ctx, newDirectTestServer(t), backend, req, "u1") || backend.GetFailures() != 0 {
		t.Fatal("unexpected stream failure")
	}
	if got := recorder.Body.String(); got != body {
		t.Fatalf("Chat passthrough rewrote frames: %s", got)
	}
}

func TestDirectStreamMissingToolIdentityBeforeOutput(t *testing.T) {
	upstream := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, chatSSE([]string{`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`}, true))
	})
	ctx, recorder := newDirectGin()
	backend := &models.DirectBackend{ID: "missing-tool", BaseURL: upstream.URL}
	req := public.ExtendedChatRequest{}
	req.Stream = true
	if handleDirectChat(ctx, newDirectTestServer(t), backend, req, "u1", &format.ResponsesConverter{}) || ctx.Writer.Written() || backend.GetFailures() != 1 {
		t.Fatal("missing identity before any output must leave the request retryable")
	}
	writeAPIError(ctx, http.StatusServiceUnavailable, false, "overloaded_error", "All clients failed")
	if recorder.Code != http.StatusServiceUnavailable || !strings.HasPrefix(recorder.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("retry exhaustion returned HTTP %d, content type %q", recorder.Code, recorder.Header().Get("Content-Type"))
	}
}

func TestDirectStreamFailureTermination(t *testing.T) {
	for _, userFormat := range []string{public.FormatAnthropic, public.FormatResponses} {
		for _, failure := range []string{"invalid", "eof", "cut", "missing-tool-id"} {
			t.Run(userFormat+"/"+failure, func(t *testing.T) {
				upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
					writer.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
					writer.(http.Flusher).Flush()
					switch failure {
					case "invalid":
						fmt.Fprint(writer, "data: not-json\n\n")
					case "cut":
						panic("cut")
					case "missing-tool-id":
						fmt.Fprint(writer, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
					}
				})
				server := newDirectTestServer(t)
				backend := &models.DirectBackend{ID: "failure", BaseURL: upstream.URL}
				ctx, recorder := newDirectGin()
				request := public.ExtendedChatRequest{}
				request.Model = "test-model"
				request.Stream = true
				converter, err := format.GetConverter(userFormat)
				if err != nil {
					t.Fatal(err)
				}
				if !handleDirectChat(ctx, server, backend, request, "u1", converter) {
					t.Fatal("must not retry after response started")
				}
				body := recorder.Body.String()
				marker := `"type":"response.failed"`
				if userFormat == public.FormatAnthropic {
					marker = "event: error\n"
				}
				if strings.Count(body, marker) != 1 || strings.Contains(body, `"type":"response.completed"`) || strings.Contains(body, `"call_id":""`) || (userFormat == public.FormatAnthropic && (strings.Contains(body, "[DONE]") || strings.Contains(body, "event: message_stop\n"))) {
					t.Fatalf("invalid error termination: %s", body)
				}
				if backend.GetFailures() != 1 || backend.GetReliabilityEMA() >= 0.5 {
					t.Fatal("invalid/truncated upstream must count as backend failure")
				}
			})
		}
	}
}

func TestDirectChatPreservesUnknownFields(t *testing.T) {
	previous := configs.Config.DirectBackendsEnabled
	configs.Config.DirectBackendsEnabled = true
	t.Cleanup(func() { configs.Config.DirectBackendsEnabled = previous })
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
				var fields map[string]json.RawMessage
				if err := json.NewDecoder(request.Body).Decode(&fields); err != nil {
					t.Error(err)
				}
				if string(fields["vendor_option"]) != `{"value":1234567890123456789}` {
					t.Errorf("unknown field lost or changed: %s", fields["vendor_option"])
				}
				if _, exists := fields["routing"]; exists {
					t.Error("gateway-only routing must not reach upstream")
				}
				if stream {
					writer.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				} else {
					fmt.Fprint(writer, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
				}
			})
			server := newDirectTestServer(t)
			backend := &models.DirectBackend{ID: "raw", BaseURL: upstream.URL, Format: public.FormatOpenAI, Enabled: true, MaxConns: 4, Models: []*public.Model{{Name: "test-model", IPPM: 2, OPPM: 6}}}
			registerDirectBackend(t, server, backend)
			ctx, _ := newDirectGin()
			body := fmt.Sprintf(`{"model":"test-model","stream":%v,"routing":"stability","messages":[{"role":"user","content":"hi"}],"stream_options": null ,"vendor_option":{"value":1234567890123456789}}`, stream)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			HandleChatRequest(ctx, server)
		})
	}
}

type failingDirectWriter struct {
	format.UserStreamWriter
	failOn string
}

func (writer *failingDirectWriter) Write(event *public.CanonicalStreamEvent) ([][]byte, error) {
	if event.Type == writer.failOn {
		return nil, errors.New("local stream conversion failed")
	}
	return writer.UserStreamWriter.Write(event)
}

type failingDirectStreamConverter struct {
	format.ResponsesConverter
	failOn string
}

func (converter *failingDirectStreamConverter) NewUserStreamWriter() format.UserStreamWriter {
	return &failingDirectWriter{UserStreamWriter: converter.ResponsesConverter.NewUserStreamWriter(), failOn: converter.failOn}
}

func TestDirectStreamAdapterError(t *testing.T) {
	for _, eventType := range []string{public.StreamEventTextDelta, public.StreamEventDone} {
		t.Run(eventType, func(t *testing.T) {
			upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
				fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			})
			server := newDirectTestServer(t)
			backend := &models.DirectBackend{ID: "adapter", BaseURL: upstream.URL}
			ctx, recorder := newDirectGin()
			request := public.ExtendedChatRequest{}
			request.Stream = true
			if !handleDirectChat(ctx, server, backend, request, "u1", &failingDirectStreamConverter{failOn: eventType}) {
				t.Fatal("must not retry after writing error response")
			}
			if !strings.Contains(recorder.Body.String(), `"type":"response.failed"`) {
				t.Fatalf("missing error termination: %s", recorder.Body.String())
			}
			if backend.GetFailures() != 0 || backend.InCooldown() || backend.GetReliabilityEMA() != 0.5 {
				t.Fatal("local stream conversion error must not change backend reliability or cooldown")
			}
		})
	}
}

func TestDirectRawStreamOptions(t *testing.T) {
	for _, options := range []string{`null`, `{}`, `{"include_usage":false,"vendor_option":1234567890123456789}`} {
		t.Run(options, func(t *testing.T) {
			upstream := mockDirectBackend(t, func(writer http.ResponseWriter, request *http.Request) {
				var body struct {
					StreamOptions map[string]json.RawMessage `json:"stream_options"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if string(body.StreamOptions["include_usage"]) != "true" {
					t.Error("include_usage must be true")
				}
				if strings.Contains(options, "vendor_option") && string(body.StreamOptions["vendor_option"]) != "1234567890123456789" {
					t.Error("existing stream options must be preserved exactly")
				}
				fmt.Fprint(writer, chatSSE([]string{`{"choices":[{"delta":{},"finish_reason":"stop"}]}`}, true))
			})
			server := newDirectTestServer(t)
			ctx, _ := newDirectGin()
			request := public.ExtendedChatRequest{}
			request.Stream = true
			request.RawBody = json.RawMessage(`{"model":"test-model","stream":true,"stream_options":` + options + `}`)
			if !handleDirectChat(ctx, server, &models.DirectBackend{ID: "raw-options", BaseURL: upstream.URL}, request, "u1") {
				t.Fatal("request failed")
			}
		})
	}
}

func TestDirectChat4xx(t *testing.T) {
	srv := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad request"}`))
	})
	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: srv.URL, Format: "openai",
		Enabled: true, MaxConns: 4, Priority: 1,
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5}},
	}
	registerDirectBackend(t, server, b)

	c, w := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}

	if done := handleDirectChat(c, server, b, req, "u1"); !done {
		t.Fatalf("4xx should be done=true (passthrough)")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	// 4xx 不记失败
	if got := b.GetFailures(); got != 0 {
		t.Fatalf("failures = %d, want 0", got)
	}
	// 4xx 属于请求问题，不采样可靠性，EMA 保持中性 0.5
	if ema := b.GetReliabilityEMA(); ema != 0.5 {
		t.Fatalf("reliability EMA = %v, want 0.5 (no sampling on 4xx)", ema)
	}
}

func TestDirectChat5xx(t *testing.T) {
	srv := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	})
	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: srv.URL, Format: "openai",
		Enabled: true, MaxConns: 4, Priority: 1,
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5}},
	}
	registerDirectBackend(t, server, b)

	c, w := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}

	if done := handleDirectChat(c, server, b, req, "u1"); done {
		t.Fatalf("5xx should be done=false (retryable)")
	}
	if got := b.GetFailures(); got != 1 {
		t.Fatalf("failures = %d, want 1", got)
	}
	if !b.InCooldown() {
		t.Fatalf("5xx should trip cooldown")
	}
	// 5xx 属于后端过错，应采样可靠性 0，EMA 从 0.5 下降
	if ema := b.GetReliabilityEMA(); ema >= 0.5 {
		t.Fatalf("reliability EMA = %v, want < 0.5 after 5xx", ema)
	}
	_ = w
}

type directTraceTransport func(*http.Request) (*http.Response, error)

func (f directTraceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDirectHTTPWriteFailure(t *testing.T) {
	c, _ := newDirectGin()
	var trace *httptrace.ClientTrace
	client := &http.Client{Transport: directTraceTransport(func(req *http.Request) (*http.Response, error) {
		trace = httptrace.ContextClientTrace(req.Context())
		trace.GetConn("example.test:443")
		trace.GotConn(httptrace.GotConnInfo{Reused: true, WasIdle: true, IdleTime: 12 * time.Second})
		err := &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}
		trace.WroteRequest(httptrace.WroteRequestInfo{Err: err})
		return nil, err
	})}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, "https://example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err, r := doDirectHTTP(c, client, req)
	trace.GotFirstResponseByte()
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	if !errors.Is(err, net.ErrClosed) || r.transportErr != "closed" || r.netOp != "write" || r.write != "closed" || r.writeMS < 0 || r.firstByteMS != -1 {
		t.Fatalf("lost write failure or included late callbacks: err=%v report=%+v", err, r)
	}
	if r.reused != "true" || r.idleMS != 12000 || r.contextErr != "none" || r.callerErr != "none" {
		t.Fatalf("unexpected connection or context: %+v", r)
	}
}

func TestDirectHTTPMultipleConnections(t *testing.T) {
	c, _ := newDirectGin()
	client := &http.Client{Transport: directTraceTransport(func(req *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(req.Context())
		trace.GetConn("first.test:443")
		trace.GotConn(httptrace.GotConnInfo{Reused: true})
		trace.GotFirstResponseByte()
		trace.GetConn("second.test:443")
		// A delayed write callback has no connection ID and might refer to the first connection.
		trace.WroteRequest(httptrace.WroteRequestInfo{})
		return nil, io.EOF
	})}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, "https://first.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err, r := doDirectHTTP(c, client, req)
	if !errors.Is(err, io.EOF) || r.connGets != 2 || r.write != "unknown" || r.writeMS != -1 || r.firstByteMS != -1 || r.reused != "unknown" {
		t.Fatalf("mixed connection events: err=%v report=%+v", err, r)
	}
}

func TestDirectHTTPUpstreamDeadline(t *testing.T) {
	c, _ := newDirectGin()
	ctx, cancel := context.WithDeadline(c.Request.Context(), time.Now().Add(-time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err, r := doDirectHTTP(c, &http.Client{}, req)
	if !errors.Is(err, context.DeadlineExceeded) || r.budgetMS != 0 || r.contextErr != "deadline_exceeded" || r.callerErr != "none" || r.transportErr != "deadline_exceeded" {
		t.Fatalf("upstream deadline mistaken for caller cancellation: err=%v report=%+v", err, r)
	}
}

func TestDirectHTTPDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		mode, outcome, route string
		stream               bool
	}{
		{"off", "headers", "/v1/responses", true},
		{"off", "eof", "/v1/responses", false},
		{"off", "eof", "/v1/messages", true},
		{"off", "upstream-503", "/v1/chat/completions", true},
		{"enforce", "headers", "/v1/responses", false},
		{"enforce", "eof", "/v1/responses", true},
		{"off", "cancel", "/v1/responses", true},
	} {
		t.Run(tc.mode+"/"+tc.outcome+tc.route, func(t *testing.T) {
			server := newStreamRouteServer(t)
			configs.Config.ChatFailoverMode = tc.mode
			configs.Config.ChatFailoverPercent = 100
			configs.Config.ChatFailoverBindings = map[string]configs.ChatSupplyBinding{}
			seedStreamTestUser(t, server.DB, "u1")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var received atomic.Int64
			upstream := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				received.Store(int64(len(body)))
				switch tc.outcome {
				case "cancel":
					cancel()
					<-r.Context().Done()
				case "eof":
					panic(http.ErrAbortHandler)
				case "upstream-503":
					http.Error(w, "private-error", http.StatusServiceUnavailable)
				default:
					if tc.stream {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, chatSSE([]string{`{"choices":[{"delta":{"content":"private-answer"},"finish_reason":"stop"}]}`}, true))
					} else {
						fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"private-answer"},"finish_reason":"stop"}]}`)
					}
				}
			})
			registerDirectBackend(t, server, &models.DirectBackend{ID: "diag", BaseURL: upstream.URL, APIKey: "private-key", Enabled: true, Format: public.FormatOpenAI, Models: []*public.Model{{Name: "trace-model"}}})
			router := gin.New()
			router.POST(tc.route, func(c *gin.Context) {
				c.Set("user_id", "u1")
				switch tc.route {
				case "/v1/chat/completions":
					HandleChatRequest(c, server)
				case "/v1/messages":
					HandleMultiFormatChatRequest(c, server, public.FormatAnthropic)
				default:
					HandleMultiFormatChatRequest(c, server, public.FormatResponses)
				}
			})
			input := `"input":"private-question"`
			if tc.route != "/v1/responses" {
				input = `"max_tokens":10,"messages":[{"role":"user","content":"private-question"}]`
			}
			body := fmt.Sprintf(`{"model":"trace-model","stream":%t,%s}`, tc.stream, input)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.route+"?private-query", strings.NewReader(body))
			w := httptest.NewRecorder()
			var logs strings.Builder
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			router.ServeHTTP(w, req)
			log.SetOutput(previous)

			text := logs.String()
			if received.Load() == 0 || strings.Count(text, "[direct-http]") != 1 {
				t.Fatalf("expected one diagnostic for one upstream request, HTTP %d: %s", w.Code, text)
			}
			_, line, _ := strings.Cut(text, "[direct-http]")
			line, _, _ = strings.Cut(line, "\n")
			if strings.Contains(line, "private-") || strings.Contains(line, upstream.URL) {
				t.Fatal("diagnostic exposed private data")
			}
			fields := map[string]string{}
			for _, token := range strings.Fields(line) {
				k, v, _ := strings.Cut(token, "=")
				fields[k] = strings.Trim(v, `"`)
			}
			if fields["backend"] != "diag" || fields["model"] != "trace-model" || fields["route"] != tc.route || fields["stream"] != strconv.FormatBool(tc.stream) || fields["request_bytes"] != strconv.FormatInt(received.Load(), 10) {
				t.Fatalf("wrong request metadata: %s", line)
			}
			if tc.outcome == "cancel" {
				if fields["context_error"] != "canceled" || fields["caller_context_error"] != "canceled" {
					t.Fatalf("missing downstream cancellation: %s", line)
				}
				return
			}
			if fields["conn_reused"] != "false" || fields["write_request"] != "ok" || fields["context_error"] != "none" || fields["caller_context_error"] != "none" {
				t.Fatalf("unexpected connection or context: %s", line)
			}
			for _, key := range []string{"got_conn_ms", "write_request_ms", "first_response_byte_ms", "elapsed_ms"} {
				ms, err := strconv.Atoi(fields[key])
				if err != nil || (ms < 0 && !(tc.outcome == "eof" && key == "first_response_byte_ms")) {
					t.Fatalf("invalid %s: %s", key, line)
				}
			}
			if tc.outcome == "eof" || tc.outcome == "upstream-503" {
				if w.Code != 503 {
					t.Fatalf("expected gateway 503: HTTP %d, %s", w.Code, text)
				}
				if tc.outcome == "eof" && (fields["status"] != "0" || fields["first_response_byte_ms"] != "-1" || fields["transport_error"] != "eof") {
					t.Fatalf("disconnect before headers: %s", line)
				}
				if tc.outcome == "upstream-503" && (fields["status"] != "503" || fields["transport_error"] != "none") {
					t.Fatalf("upstream 503 mistaken for transport failure: %s", line)
				}
				if tc.mode == "off" {
					_, summary, _ := strings.Cut(text, "[chat-503]")
					summary, _, _ = strings.Cut(summary, "\n")
					if !strings.Contains(summary, "stream="+fields["stream"]+" last_direct_attempt="+fields["attempt"]) {
						t.Fatalf("cannot correlate gateway 503: %s", text)
					}
				}
			} else if w.Code != 200 || !strings.Contains(w.Body.String(), "private-answer") || fields["status"] != "200" || fields["transport_error"] != "none" {
				t.Fatalf("successful response: HTTP %d, %s", w.Code, text)
			}
			if fields["attempt"] == "" || tc.mode == "enforce" && !strings.Contains(text, "attempt="+fields["attempt"]+" backend=\"direct:diag\"") {
				t.Fatalf("missing attempt correlation: %s", text)
			}
		})
	}
}

func TestDirectChatNetworkError(t *testing.T) {
	// 关闭的 server → 连接错误
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: url, Format: "openai",
		Enabled: true, MaxConns: 4, Priority: 1,
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5}},
	}
	registerDirectBackend(t, server, b)

	c, _ := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}

	if done := handleDirectChat(c, server, b, req, "u1"); done {
		t.Fatalf("network error should be done=false")
	}
	if got := b.GetFailures(); got != 1 {
		t.Fatalf("failures = %d, want 1", got)
	}
	// 网络错误属于后端过错，应采样可靠性 0，EMA 从 0.5 下降
	if ema := b.GetReliabilityEMA(); ema >= 0.5 {
		t.Fatalf("reliability EMA = %v, want < 0.5 after network error", ema)
	}
}

func TestDirectChatMidStreamCut(t *testing.T) {
	srv := mockDirectBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fl.Flush()
		// 直接关闭连接，模拟断流
		panic("cut")
	})

	server := newDirectTestServer(t)
	b := &models.DirectBackend{
		ID: "b1", Name: "b1", BaseURL: srv.URL, Format: "openai",
		Enabled: true, MaxConns: 4, Priority: 1,
		Models: []*public.Model{{Name: "qwen3-32b", IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5}},
	}
	registerDirectBackend(t, server, b)

	c, w := newDirectGin()
	req := public.ExtendedChatRequest{}
	req.Model = "qwen3-32b"
	req.Stream = true
	req.Messages = []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}

	if done := handleDirectChat(c, server, b, req, "u1"); !done {
		t.Fatalf("mid-stream cut after chunk should be done=true (not retryable)")
	}
	if !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Fatalf("mid-stream cut should write [DONE]: %s", w.Body.String())
	}
	// 断流记失败
	if got := b.GetFailures(); got != 1 {
		t.Fatalf("failures = %d, want 1", got)
	}
	// 断流属于后端过错，应采样可靠性 0，EMA 从 0.5 下降
	if ema := b.GetReliabilityEMA(); ema >= 0.5 {
		t.Fatalf("reliability EMA = %v, want < 0.5 after mid-stream cut", ema)
	}
}
