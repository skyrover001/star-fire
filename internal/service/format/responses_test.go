package format

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"star-fire/pkg/public"
)

// 本测试文件依据 docs/multi-format-api-design.md 3.5 节黄金样本编写。

const goldenRequestResponses = `{
  "model": "gpt-4o",
  "instructions": "你是天气预报助手",
  "input": [
    { "role": "user", "content": [ { "type": "input_text", "text": "北京今天天气怎么样？" } ] },
    { "type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": "{\"city\":\"北京\"}" },
    { "type": "function_call_output", "call_id": "call_1", "output": "北京今天晴，气温 25°C" }
  ],
  "tools": [
    {
      "type": "function",
      "name": "get_weather",
      "description": "获取指定城市的天气",
      "parameters": { "type": "object", "properties": { "city": { "type": "string" } }, "required": ["city"] }
    }
  ]
}`

func TestResponsesUsageCacheDetails(t *testing.T) {
	conv := &ResponsesConverter{}
	for _, tc := range []struct{ details, want string }{
		{"", ""},
		{`{}`, ""},
		{`{"cached_tokens":null}`, ""},
		{`{"cached_tokens":0}`, `{"cached_tokens":0}`},
		{`{"cached_tokens":5}`, `{"cached_tokens":5}`},
	} {
		extra := ""
		if tc.details != "" {
			extra = `,"input_tokens_details":` + tc.details
		}
		resp, err := conv.ParseUpstreamResponse([]byte(`{"status":"completed","usage":{"input_tokens":8,"output_tokens":1,"total_tokens":9` + extra + `}}`))
		if err != nil || resp.Usage.CacheReadMissing != (tc.want == "") {
			t.Fatalf("unexpected cache measurement for %q: %+v (%v)", tc.details, resp, err)
		}
		for _, finish := range []string{"stop", "length"} {
			resp.FinishReason = finish
			body, err := conv.BuildResponse(resp)
			if err != nil {
				t.Fatal(err)
			}
			done := &public.CanonicalStreamEvent{Type: public.StreamEventDone, Usage: &resp.Usage, FinishReason: finish}
			single, err := conv.BuildUserStreamEvent(done)
			if err != nil {
				t.Fatal(err)
			}
			frames, err := conv.NewUserStreamWriter().Write(done)
			if err != nil || len(frames) == 0 {
				t.Fatalf("missing terminal frame: %v", err)
			}
			for _, raw := range [][]byte{body, single, frames[len(frames)-1]} {
				type response struct{ Usage map[string]json.RawMessage }
				var wire struct {
					response
					Response *response
				}
				if err := json.Unmarshal(raw, &wire); err != nil {
					t.Fatal(err)
				}
				if wire.Response != nil {
					wire.response = *wire.Response
				}
				if string(wire.Usage["total_tokens"]) != "9" || string(wire.Usage["input_tokens_details"]) != tc.want {
					t.Errorf("details %q: want %q, got %s", tc.details, tc.want, raw)
				}
			}
		}
	}
}

const goldenResponseResponses = `{
  "id": "resp_123",
  "object": "response",
  "status": "completed",
  "output": [
    { "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "北京今天晴，气温 25°C。" } ] }
  ],
  "usage": { "input_tokens": 120, "output_tokens": 15, "total_tokens": 135, "input_tokens_details": { "cached_tokens": 40 } }
}`

func TestResponsesConverter_ParseRequest(t *testing.T) {
	c := &ResponsesConverter{}
	got, err := c.ParseRequest([]byte(goldenRequestResponses))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	if got.Model != "gpt-4o" {
		t.Errorf("Model = %q, want gpt-4o", got.Model)
	}

	// instructions → System
	if len(got.System) != 1 || got.System[0].Type != "text" || got.System[0].Text != "你是天气预报助手" {
		t.Errorf("System = %+v, want single text block", got.System)
	}

	if len(got.Messages) != 3 {
		t.Fatalf("len(Messages) = %d, want 3", len(got.Messages))
	}

	// user 文本（input 中 type 缺省视作 message）
	user := got.Messages[0]
	if user.Role != "user" || len(user.Content) != 1 || user.Content[0].Type != "text" || user.Content[0].Text != "北京今天天气怎么样？" {
		t.Errorf("user message = %+v", user)
	}

	// function_call → assistant tool_use + tool_calls
	assistant := got.Messages[1]
	if assistant.Role != "assistant" {
		t.Fatalf("assistant.Role = %q", assistant.Role)
	}
	if len(assistant.ToolCalls) != 1 {
		t.Fatalf("len(assistant.ToolCalls) = %d, want 1", len(assistant.ToolCalls))
	}
	if assistant.ToolCalls[0].ID != "call_1" || assistant.ToolCalls[0].Name != "get_weather" {
		t.Errorf("ToolCalls[0] = %+v", assistant.ToolCalls[0])
	}
	if rawToString(assistant.ToolCalls[0].Arguments) != `{"city":"北京"}` {
		t.Errorf("ToolCalls[0].Arguments = %q", rawToString(assistant.ToolCalls[0].Arguments))
	}
	if len(assistant.Content) != 1 || assistant.Content[0].Type != "tool_use" {
		t.Fatalf("assistant.Content = %+v, want single tool_use block", assistant.Content)
	}
	if string(assistant.Content[0].Input) != `{"city":"北京"}` {
		t.Errorf("tool_use Input = %s", assistant.Content[0].Input)
	}

	// function_call_output → role=tool
	tool := got.Messages[2]
	if tool.Role != "tool" || tool.ToolCallID != "call_1" {
		t.Fatalf("tool message = %+v", tool)
	}
	if len(tool.Content) != 1 || tool.Content[0].Type != "tool_result" || tool.Content[0].ID != "call_1" {
		t.Fatalf("tool.Content = %+v, want single tool_result block", tool.Content)
	}
	if len(tool.Content[0].Content) != 1 || tool.Content[0].Content[0].Text != "北京今天晴，气温 25°C" {
		t.Errorf("tool_result nested content = %+v", tool.Content[0].Content)
	}

	// tools
	if len(got.Tools) != 1 {
		t.Fatalf("len(Tools) = %d, want 1", len(got.Tools))
	}
	if got.Tools[0].Name != "get_weather" || got.Tools[0].Description != "获取指定城市的天气" {
		t.Errorf("Tools[0] = %+v", got.Tools[0])
	}
}

func TestResponsesConverter_ParseRequest_MissingModel(t *testing.T) {
	c := &ResponsesConverter{}
	_, err := c.ParseRequest([]byte(`{"input":[{"role":"user","content":"hi"}]}`))
	if err == nil {
		t.Fatal("expected error for missing model")
	}
}

// TestResponsesConverter_FunctionCallEmptyNameCustomTool 回归：function_call item
// 缺 name 且工具全是 custom 类型（如 Codex 的 exec_command）时，必须从工具定义
// 找回非空 name，避免下游 Chat 请求因 function.name 为空被 omitempty 丢弃导致
// 上游 400、Codex 中断。
func TestResponsesConverter_FunctionCallEmptyNameCustomTool(t *testing.T) {
	c := &ResponsesConverter{}
	req := `{
	  "model": "gpt-4o",
	  "input": [
	    { "type": "function_call", "call_id": "fc_a1a1555b3112c039", "arguments": "{\"cmd\":\"ls\",\"yield_time_ms\":10000,\"max_output_tokens\":5000}" }
	  ],
	  "tools": [
	    { "type": "custom", "name": "exec_command", "description": "Run a command." }
	  ]
	}`
	got, err := c.ParseRequest([]byte(req))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	if len(got.Messages) != 1 {
		t.Fatalf("len(Messages) = %d, want 1", len(got.Messages))
	}
	assistant := got.Messages[0]
	if len(assistant.ToolCalls) != 1 {
		t.Fatalf("len(ToolCalls) = %d, want 1", len(assistant.ToolCalls))
	}
	if assistant.ToolCalls[0].Name != "exec_command" {
		t.Errorf("ToolCalls[0].Name = %q, want exec_command (recovered from custom tool)", assistant.ToolCalls[0].Name)
	}
	if assistant.ToolCalls[0].ID != "fc_a1a1555b3112c039" {
		t.Errorf("ToolCalls[0].ID = %q", assistant.ToolCalls[0].ID)
	}
}

// TestResponsesConverter_EmbeddedToolCallsEmptyName 回归：Chat 风格 assistant 消息
// 内嵌 tool_calls 缺 name 时，同样要从工具定义找回非空 name。
func TestResponsesConverter_EmbeddedToolCallsEmptyName(t *testing.T) {
	c := &ResponsesConverter{}
	req := `{
	  "model": "gpt-4o",
	  "input": [
	    { "role": "assistant", "tool_calls": [
	      { "id": "call_9", "type": "function", "function": { "arguments": "{\"cmd\":\"ls\"}" } }
	    ] }
	  ],
	  "tools": [
	    { "type": "custom", "name": "exec_command", "description": "Run a command." }
	  ]
	}`
	got, err := c.ParseRequest([]byte(req))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	if len(got.Messages) != 1 {
		t.Fatalf("len(Messages) = %d, want 1", len(got.Messages))
	}
	assistant := got.Messages[0]
	if len(assistant.ToolCalls) != 1 {
		t.Fatalf("len(ToolCalls) = %d, want 1", len(assistant.ToolCalls))
	}
	if assistant.ToolCalls[0].Name != "exec_command" {
		t.Errorf("ToolCalls[0].Name = %q, want exec_command (recovered from custom tool)", assistant.ToolCalls[0].Name)
	}
}

func TestResponsesConverter_RequestRoundTrip(t *testing.T) {
	c := &ResponsesConverter{}
	got1, err := c.ParseRequest([]byte(goldenRequestResponses))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	out, err := c.BuildUpstreamRequest(got1)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	got2, err := c.ParseRequest(out)
	if err != nil {
		t.Fatalf("re-ParseRequest error: %v", err)
	}

	if got2.Model != got1.Model {
		t.Errorf("Model round-trip: %q vs %q", got2.Model, got1.Model)
	}
	if len(got2.System) != len(got1.System) || got2.System[0].Text != got1.System[0].Text {
		t.Errorf("System round-trip mismatch")
	}
	if len(got2.Messages) != len(got1.Messages) {
		t.Fatalf("Messages length round-trip: %d vs %d", len(got2.Messages), len(got1.Messages))
	}
	assistant2 := got2.Messages[1]
	if rawToString(assistant2.ToolCalls[0].Arguments) != `{"city":"北京"}` {
		t.Errorf("arguments round-trip: %q", rawToString(assistant2.ToolCalls[0].Arguments))
	}
}

func TestResponsesConverter_ParseUpstreamResponse(t *testing.T) {
	c := &ResponsesConverter{}
	got, err := c.ParseUpstreamResponse([]byte(goldenResponseResponses))
	if err != nil {
		t.Fatalf("ParseUpstreamResponse error: %v", err)
	}

	if got.ID != "resp_123" {
		t.Errorf("ID = %q, want resp_123", got.ID)
	}
	if got.FinishReason != "stop" {
		t.Errorf("FinishReason = %q, want stop", got.FinishReason)
	}
	if len(got.Content) != 1 || got.Content[0].Type != "text" || got.Content[0].Text != "北京今天晴，气温 25°C。" {
		t.Errorf("Content = %+v", got.Content)
	}
	u := got.Usage
	if u.InputTokens != 120 || u.OutputTokens != 15 || u.TotalTokens != 135 || u.CachedTokens != 40 {
		t.Errorf("Usage = %+v, want 120/15/135/40", u)
	}
}

func TestResponsesConverter_ResponseRoundTrip(t *testing.T) {
	c := &ResponsesConverter{}
	got1, err := c.ParseUpstreamResponse([]byte(goldenResponseResponses))
	if err != nil {
		t.Fatalf("ParseUpstreamResponse error: %v", err)
	}
	out, err := c.BuildResponse(got1)
	if err != nil {
		t.Fatalf("BuildResponse error: %v", err)
	}
	got2, err := c.ParseUpstreamResponse(out)
	if err != nil {
		t.Fatalf("re-ParseUpstreamResponse error: %v", err)
	}
	if got2.FinishReason != got1.FinishReason {
		t.Errorf("FinishReason round-trip: %q vs %q", got2.FinishReason, got1.FinishReason)
	}
	if len(got2.Content) != len(got1.Content) || got2.Content[0].Text != got1.Content[0].Text {
		t.Errorf("Content round-trip mismatch")
	}
	if got2.Usage != got1.Usage {
		t.Errorf("Usage round-trip: %+v vs %+v", got2.Usage, got1.Usage)
	}
}

// ---- 流式：文本（黄金样本 (3) ③）----

func TestResponsesConverter_StreamText(t *testing.T) {
	acc := (&ResponsesConverter{}).NewStreamAccumulator()
	frames := []string{
		`{"type":"response.output_text.delta","item_id":"msg_123","output_index":0,"content_index":0,"delta":"北京"}`,
		`{"type":"response.output_text.delta","item_id":"msg_123","output_index":0,"content_index":0,"delta":"今天"}`,
		`{"type":"response.completed","response":{"id":"resp_123","status":"completed","usage":{"input_tokens":120,"output_tokens":15,"total_tokens":135}}}`,
	}
	events := feedAll(t, acc, frames)

	if len(events) != 3 {
		t.Fatalf("len(events) = %d, want 3", len(events))
	}
	assertTextDelta(t, events[0], "北京")
	assertTextDelta(t, events[1], "今天")
	if events[2].Type != public.StreamEventDone || events[2].FinishReason != "stop" {
		t.Fatalf("events[2] = %+v, want done/stop", events[2])
	}
	u := events[2].Usage
	if u == nil || u.InputTokens != 120 || u.OutputTokens != 15 || u.TotalTokens != 135 || u.CachedTokens != 0 {
		t.Errorf("done usage = %+v, want 120/15/135/0", u)
	}
}

// ---- 流式：工具调用分片（黄金样本 (4) ③）----

func TestResponsesConverter_StreamToolCall(t *testing.T) {
	acc := (&ResponsesConverter{}).NewStreamAccumulator()
	frames := []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"city\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"北京\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"city\":\"北京\"}"}`,
		`{"type":"response.completed","response":{"id":"resp_123","status":"completed","usage":{"input_tokens":80,"output_tokens":12,"total_tokens":92}}}`,
	}
	events := feedAll(t, acc, frames)

	if len(events) != 4 {
		t.Fatalf("len(events) = %d, want 4", len(events))
	}

	// 首帧带 id/name，arguments 为空。
	if events[0].Type != public.StreamEventToolCallDelta || events[0].ToolCall == nil {
		t.Fatalf("events[0] = %+v, want tool_call_delta with id/name", events[0])
	}
	if events[0].ToolCall.ID != "call_1" || events[0].ToolCall.Name != "get_weather" {
		t.Errorf("first frame tool_call = %+v", events[0].ToolCall)
	}
	if rawToString(events[0].ToolCall.Arguments) != "" {
		t.Errorf("first frame arguments = %q, want empty", rawToString(events[0].ToolCall.Arguments))
	}

	// 后续帧保留完整身份（便于按调用路由），但标记为续帧。
	if events[1].ToolCall == nil || events[1].ToolCall.ID != "call_1" || events[1].ToolCall.Name != "get_weather" {
		t.Errorf("events[1].ToolCall = %+v, want full identity", events[1].ToolCall)
	}
	if !events[1].ToolCall.Continuation {
		t.Errorf("events[1].ToolCall.Continuation = false, want true")
	}
	if rawToString(events[1].ToolCall.Arguments) != `{"city":` {
		t.Errorf("events[1] arguments = %q", rawToString(events[1].ToolCall.Arguments))
	}
	if rawToString(events[2].ToolCall.Arguments) != `"北京"}` {
		t.Errorf("events[2] arguments = %q", rawToString(events[2].ToolCall.Arguments))
	}

	// 拼接分片后 arguments 完整。
	sb := rawToString(events[1].ToolCall.Arguments) + rawToString(events[2].ToolCall.Arguments)
	if sb != `{"city":"北京"}` {
		t.Errorf("concatenated arguments = %q", sb)
	}

	// finish_reason 归一为 tool_calls（流中出现过 function_call）。
	if events[3].Type != public.StreamEventDone || events[3].FinishReason != "tool_calls" {
		t.Fatalf("events[3] = %+v, want done/tool_calls", events[3])
	}
	u := events[3].Usage
	if u == nil || u.InputTokens != 80 || u.OutputTokens != 12 || u.TotalTokens != 92 {
		t.Errorf("done usage = %+v, want 80/12/92", u)
	}
}

// TestResponsesUserWriter_TruncatedStatus 覆盖“max_output_tokens 过小导致上游只吐
// 思考、无文本无工具调用”的场景：流式 response.incomplete 必须回报
// status=incomplete + incomplete_details.reason=max_output_tokens，
// 而不是硬编码的 completed（否则客户端只见空 output，无法判断被截断）。
func TestResponsesUserWriter_TruncatedStatus(t *testing.T) {
	w := (&ResponsesConverter{}).NewUserStreamWriter()
	if setter, ok := w.(interface{ SetModel(string) }); ok {
		setter.SetModel("Qwen3.8-27B")
	}

	// 只有思考、无任何可见输出，且上游 finish_reason=length。
	evs, err := w.Write(&public.CanonicalStreamEvent{
		Type:         public.StreamEventDone,
		FinishReason: "length",
		Usage:        &public.CanonicalUsage{InputTokens: 277, OutputTokens: 16, TotalTokens: 293},
	})
	if err != nil {
		t.Fatalf("Write done error: %v", err)
	}
	if len(evs) == 0 {
		t.Fatal("expected at least response.created + response.completed")
	}
	var created map[string]any
	_ = json.Unmarshal(evs[0], &created)
	if created["type"] != "response.created" {
		t.Fatalf("event[0] type = %v, want response.created", created["type"])
	}
	var completed map[string]any
	_ = json.Unmarshal(evs[len(evs)-1], &completed)
	if completed["type"] != "response.incomplete" {
		t.Fatalf("last event type = %v, want response.incomplete", completed["type"])
	}
	resp, _ := completed["response"].(map[string]any)
	if resp["status"] != "incomplete" {
		t.Errorf("status = %v, want incomplete", resp["status"])
	}
	details, _ := resp["incomplete_details"].(map[string]any)
	if details == nil || details["reason"] != "max_output_tokens" {
		t.Errorf("incomplete_details = %v, want reason=max_output_tokens", resp["incomplete_details"])
	}
	if out, _ := resp["output"].([]any); len(out) != 0 {
		t.Errorf("output = %v, want empty", out)
	}
}

// TestResponsesConverter_BuildResponseStatus 验证非流式 status 字段：
//   - 含工具调用 → completed（不能把 canonical 的 tool_calls 泄漏进 status）
//   - finish_reason=length → incomplete + incomplete_details.reason
func TestResponsesConverter_BuildResponseStatus(t *testing.T) {
	c := &ResponsesConverter{}

	cases := []struct {
		name         string
		finishReason string
		wantStatus   string
		wantReason   string
		content      []public.CanonicalContent
	}{
		{
			name:         "tool_calls 归一为 completed",
			finishReason: "tool_calls",
			wantStatus:   "completed",
			content: []public.CanonicalContent{
				{Type: "tool_use", ID: "call_1", Name: "get_weather", Input: json.RawMessage(`{"city":"Paris"}`)},
			},
		},
		{
			name:         "length 截断为 incomplete",
			finishReason: "length",
			wantStatus:   "incomplete",
			wantReason:   "max_output_tokens",
			content:      []public.CanonicalContent{{Type: "thinking", Text: "思考中…"}},
		},
		{
			name:         "empty response",
			finishReason: "stop",
			wantStatus:   "completed",
		},
		{
			name:         "stop 正常完成",
			finishReason: "stop",
			wantStatus:   "completed",
			content:      []public.CanonicalContent{{Type: "text", Text: "hi"}},
		},
		{
			name:         "content_filter 截断为 incomplete",
			finishReason: "content_filter",
			wantStatus:   "incomplete",
			wantReason:   "content_filter",
			content:      []public.CanonicalContent{{Type: "text", Text: "hi"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := c.BuildResponse(&public.CanonicalResponse{
				Model:        "M",
				FinishReason: tc.finishReason,
				Content:      tc.content,
			})
			if err != nil {
				t.Fatalf("BuildResponse error: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got["status"] != tc.wantStatus {
				t.Errorf("status = %v, want %v", got["status"], tc.wantStatus)
			}
			if tc.wantStatus == "completed" && got["incomplete_details"] != nil {
				t.Errorf("completed response has incomplete details: %s", b)
			}
			parsed, err := c.ParseUpstreamResponse(b)
			if err != nil || parsed.Model != "M" || parsed.ID == "" || parsed.FinishReason != tc.finishReason {
				t.Fatalf("lost metadata or finish reason %s on round trip: %+v (%v)", tc.finishReason, parsed, err)
			}
			output, ok := got["output"].([]any)
			if !ok || len(output) != len(tc.content) {
				t.Fatalf("invalid output array: %s", b)
			}
			for _, value := range output {
				item := value.(map[string]any)
				if id, _ := item["id"].(string); id == "" || id == item["call_id"] || item["status"] != tc.wantStatus {
					t.Fatalf("invalid output item: %s", b)
				}
			}
			details, _ := got["incomplete_details"].(map[string]any)
			gotReason := ""
			if details != nil {
				gotReason, _ = details["reason"].(string)
			}
			if gotReason != tc.wantReason {
				t.Errorf("incomplete_details.reason = %q, want %q", gotReason, tc.wantReason)
			}
		})
	}
}

func TestUpstreamStreamRequiresExplicitEnd(t *testing.T) {
	for _, tc := range []struct {
		conv        AccumulatingConverter
		metadata    string
		text        string
		interrupted []string
	}{
		{
			&AnthropicConverter{},
			`{"type":"message_start","message":{}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`,
			[]string{`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`},
		},
		{
			&ResponsesConverter{},
			`{"type":"response.created","response":{"status":"in_progress"}}`,
			`{"type":"response.output_text.delta","delta":"x"}`,
			[]string{`{"type":"response.output_text.delta","delta":"x"}`},
		},
	} {
		acc := tc.conv.NewStreamAccumulator()
		feedNoErr(t, acc, tc.metadata)
		for _, frame := range tc.interrupted {
			feedNoErr(t, acc, frame)
		}
		if ev, err := acc.Flush(); ev != nil || err == nil {
			t.Errorf("%T: interrupted stream: event=%v err=%v", tc.conv, ev, err)
		}
		if ev, err := tc.conv.ParseUpstreamStreamEvent([]byte(tc.metadata)); ev != nil || err != nil {
			t.Errorf("%T: metadata: event=%v err=%v", tc.conv, ev, err)
		}
		if ev, err := tc.conv.ParseUpstreamStreamEvent([]byte(tc.text)); err != nil || ev == nil || ev.Type != public.StreamEventTextDelta || ev.Text != "x" {
			t.Errorf("%T: standalone text: event=%v err=%v", tc.conv, ev, err)
		}
	}
}

func TestResponsesStreamRequiresTerminalResponse(t *testing.T) {
	for _, frame := range []string{
		`{"type":"response.completed"}`,
		`{"type":"response.incomplete","response":null}`,
		`{"type":"response.done","response":{}}`,
		`{"type":"response.completed","response":[]}`,
		`{"type":"response.completed","response":{"status":"completed","usage":"bad"}}`,
		`{"type":"response.completed","response":{"status":"completed","error":{"message":"failed"}}}`,
		`{"type":"response.completed","response":{"status":"incomplete"}}`,
		`{"type":"response.incomplete","response":{"status":"completed"}}`,
		`{"type":"response.done","response":{"status":"failed"}}`,
		`{"type":"response.done","response":{"status":"in_progress"}}`,
	} {
		acc := (&ResponsesConverter{}).NewStreamAccumulator()
		if events, err := acc.Feed([]byte(frame)); err == nil || len(events) != 0 {
			t.Errorf("accepted %s: events=%v err=%v", frame, events, err)
		}
		if ev, err := acc.Flush(); ev != nil || err == nil {
			t.Errorf("Flush after %s: event=%v err=%v", frame, ev, err)
		}
	}
}

func TestResponsesHostedSearchResponse(t *testing.T) {
	const action = `{"type":"search","query":"go"}`
	for _, tc := range []struct{ fields, id, args string }{
		{`"id":"ws_1","action":` + action, "ws_1", action},
		{`"id":"ws_1","call_id":"c","arguments":"{}","action":` + action, "c", `{}`},
		{`"id":"ws_1","action":null`, "ws_1", `{}`},
	} {
		item := `{"type":"web_search_call",` + tc.fields + `}`
		response := `{"status":"completed","output":[` + item + `]}`
		conv := &ResponsesConverter{}
		resp, err := conv.ParseUpstreamResponse([]byte(response))
		if err != nil || len(resp.Content) != 1 || resp.FinishReason != "tool_calls" {
			t.Fatalf("hosted search %s: %+v, %v", item, resp, err)
		}
		if call := resp.Content[0]; call.ID != tc.id || call.Name != "web_search" || string(call.Input) != tc.args {
			t.Errorf("hosted search %s: %+v", item, call)
		}
		for _, early := range []bool{false, true} {
			acc := conv.NewStreamAccumulator()
			var events []*public.CanonicalStreamEvent
			if early {
				events = feedNoErr(t, acc, `{"type":"response.output_item.added","output_index":0,"item":{"type":"web_search_call","id":"ws_1","call_id":"`+tc.id+`","action":{}}}`)
				events = append(events, feedNoErr(t, acc, `{"type":"response.output_item.done","output_index":0,"item":`+item+`}`)...)
			}
			events = append(events, feedNoErr(t, acc, `{"type":"response.completed","response":`+response+`}`)...)
			var args string
			var calls int
			for _, ev := range events {
				if call := ev.ToolCall; call != nil {
					if !call.Continuation {
						calls++
					}
					if call.ID != tc.id || call.Name != "web_search" {
						t.Fatalf("streamed search: %+v", call)
					}
					args += rawToString(call.Arguments)
				}
			}
			if calls != 1 || args != tc.args || events[len(events)-1].FinishReason != "tool_calls" {
				t.Errorf("early=%t, item %s: got %d calls, args %s", early, item, calls, args)
			}
		}
	}
}

func TestResponsesStreamLateToolIdentity(t *testing.T) {
	for _, first := range []string{`"call_id":"call"`, `"name":"f"`} {
		acc := (&ResponsesConverter{}).NewStreamAccumulator()
		for _, frame := range []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc",` + first + `}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc","delta":"{\"x\":"}`,
		} {
			if events := feedNoErr(t, acc, frame); len(events) != 0 {
				t.Fatalf("published an incomplete call: %+v", events[0].ToolCall)
			}
		}
		events := feedAll(t, acc, []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"f","arguments":"{\"x\":1}"}}`,
			`{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","id":"fc","call_id":"call","name":"f"}]}}`,
		})
		if len(events) != 2 || events[0].ToolCall == nil || events[1].FinishReason != "tool_calls" {
			t.Fatalf("expected one tool and terminal event, got %+v", events)
		}
		if call := events[0].ToolCall; call.Continuation || call.ID != "call" || call.Name != "f" || rawToString(call.Arguments) != `{"x":1}` {
			t.Fatalf("lost buffered identity or arguments: %+v", call)
		}
	}
}

func TestResponsesStreamTerminalToolArguments(t *testing.T) {
	const (
		completed  = `{"type":"response.completed","response":{"status":"completed"}}`
		incomplete = `{"type":"response.incomplete","response":{"status":"incomplete"}}`
		orphan     = `{"type":"response.function_call_arguments.delta","item_id":"unknown","delta":"{}"}`
		broken     = `{"type":"response.output_item.added","item":{"id":"fc","type":"function_call","name":"f","arguments":"{"}}`
	)
	for _, tc := range []struct{ frame, terminal, args, finish string }{
		{orphan, completed, "", ""},
		{orphan, incomplete, "", ""},
		{`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"f"}}`, completed, "", ""},
		{`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc","call_id":"call"}}`, completed, "", ""},
		{broken, completed, "", ""},
		{broken, incomplete, "{", "length"},
		{`{"type":"response.output_item.added","item":{"id":"fc","type":"function_call","name":"f","arguments":"{}"}}`, `{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","id":"fc","name":"f"}]}}`, "{}", "tool_calls"},
		{`{"type":"response.output_item.added","item":{"id":"fc","type":"function_call","name":"f","arguments":" "}}`, completed, " {}", "tool_calls"},
		{`{"type":"response.output_item.added","item":{"id":"fc","type":"function_call","name":"f","arguments":"[]"}}`, completed, "", ""},
		{`{"type":"response.output_item.added","item":{"id":"fc","type":"function_call","name":"f","arguments":""}}`, completed, "{}", "tool_calls"},
		{`{"type":"response.output_item.added","item":{"id":"ct","type":"custom_tool_call","name":"edit","input":"raw text"}}`, completed, "raw text", "tool_calls"},
	} {
		acc := (&ResponsesConverter{}).NewStreamAccumulator()
		events := feedNoErr(t, acc, tc.frame)
		last, err := acc.Feed([]byte(tc.terminal))
		if tc.finish == "" {
			if err == nil || len(last) != 0 {
				t.Errorf("accepted %s before %s", tc.frame, tc.terminal)
			}
			continue
		}
		if err != nil || len(last) == 0 || last[len(last)-1].FinishReason != tc.finish {
			t.Fatalf("terminal for %s: events=%v err=%v", tc.frame, last, err)
		}
		var args string
		for _, ev := range append(events, last...) {
			if call := ev.ToolCall; call != nil {
				if call.Name == "edit" && call.ToolType != "custom" {
					t.Errorf("lost custom tool type: %+v", call)
				}
				args += rawToString(call.Arguments)
			}
		}
		if args != tc.args {
			t.Errorf("arguments for %s: %q, want %q", tc.frame, args, tc.args)
		}
	}
}

func TestResponsesConverter_StreamError(t *testing.T) {
	acc := (&ResponsesConverter{}).NewStreamAccumulator()
	events := feedAll(t, acc, []string{`{"type":"response.failed","delta":"模型负载过高，请重试"}`})
	if len(events) != 1 || events[0].Type != public.StreamEventError {
		t.Fatalf("events = %+v, want single error event", events)
	}
	if events[0].Text != "模型负载过高，请重试" {
		t.Errorf("error text = %q", events[0].Text)
	}
}

func TestResponsesConverter_StreamCustomToolAndOutOfOrderArguments(t *testing.T) {
	acc := (&ResponsesConverter{}).NewStreamAccumulator()
	frames := []string{
		`{"type":"response.custom_tool_call_input.delta","output_index":1,"item_id":"ct_1","delta":"patch"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"custom_tool_call","id":"ct_1","call_id":"call_patch","name":"apply_patch","input":""}}`,
		`{"type":"response.custom_tool_call_input.done","output_index":1,"item_id":"ct_1","arguments":" body"}`,
		`{"type":"response.completed","response":{"status":"completed"}}`,
	}
	events := feedAll(t, acc, frames)
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3", len(events))
	}
	if events[0].ToolCall.ID != "call_patch" || events[0].ToolCall.Name != "apply_patch" || rawToString(events[0].ToolCall.Arguments) != "patch" {
		t.Errorf("tool metadata/pending args = %+v", events[0].ToolCall)
	}
	if rawToString(events[1].ToolCall.Arguments) != " body" {
		t.Errorf("done arguments = %q", rawToString(events[1].ToolCall.Arguments))
	}
	if events[2].FinishReason != "tool_calls" {
		t.Errorf("finish reason = %q, want tool_calls", events[2].FinishReason)
	}
}

func TestResponsesConverter_StreamIncompleteContentFilter(t *testing.T) {
	acc := (&ResponsesConverter{}).NewStreamAccumulator()
	events := feedAll(t, acc, []string{`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`})
	if len(events) != 1 || events[0].Type != public.StreamEventDone || events[0].FinishReason != "content_filter" {
		t.Fatalf("events = %+v, want done/content_filter", events)
	}
}

// ---- 状态机隔离 ----

func TestResponsesConverter_StreamIsolation(t *testing.T) {
	acc1 := (&ResponsesConverter{}).NewStreamAccumulator()
	acc2 := (&ResponsesConverter{}).NewStreamAccumulator()

	feedNoErr(t, acc1, `{"type":"response.output_text.delta","delta":"A"}`)
	feedNoErr(t, acc2, `{"type":"response.output_text.delta","delta":"B"}`)
	feedNoErr(t, acc1, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":5,"total_tokens":105}}}`)
	feedNoErr(t, acc2, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":200,"output_tokens":5,"total_tokens":205}}}`)

	// 已经 completed，Flush 返回 nil。
	e1, _ := acc1.Flush()
	e2, _ := acc2.Flush()
	if e1 != nil || e2 != nil {
		t.Errorf("Flush after completed should be nil, got %+v / %+v", e1, e2)
	}
}

// ---- 多模态（黄金样本 (6) ③）----

func TestResponsesConverter_Multimodal(t *testing.T) {
	c := &ResponsesConverter{}
	const img = `{
  "model": "gpt-4o",
  "input": [
    {
      "role": "user",
      "content": [
        { "type": "input_text", "text": "这张图里有什么？" },
        { "type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==" }
      ]
    }
  ]
}`
	got, err := c.ParseRequest([]byte(img))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	m := got.Messages[0]
	if len(m.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(m.Content))
	}
	if m.Content[0].Type != "text" || m.Content[0].Text != "这张图里有什么？" {
		t.Errorf("text block = %+v", m.Content[0])
	}
	if m.Content[1].Type != "image" {
		t.Fatalf("image block = %+v", m.Content[1])
	}
	want := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	if m.Content[1].ImageURL != want {
		t.Errorf("ImageURL = %q, want reassembled data URL", m.Content[1].ImageURL)
	}
}

// ---- thinking（黄金样本 (7) ③）----

func TestResponsesConverter_Thinking(t *testing.T) {
	c := &ResponsesConverter{}
	const resp = `{
  "id": "resp_456",
  "status": "completed",
  "output": [
    { "type": "reasoning", "summary": [ { "type": "summary_text", "text": "先计算 1+1，得到 2" } ] },
    { "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "答案是 2" } ] }
  ],
  "usage": { "input_tokens": 10, "output_tokens": 30, "total_tokens": 40 }
}`
	got, err := c.ParseUpstreamResponse([]byte(resp))
	if err != nil {
		t.Fatalf("ParseUpstreamResponse error: %v", err)
	}
	if len(got.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(got.Content))
	}
	if got.Content[0].Type != "thinking" || got.Content[0].Text != "先计算 1+1，得到 2" {
		t.Errorf("thinking block = %+v", got.Content[0])
	}
	if got.Content[1].Type != "text" || got.Content[1].Text != "答案是 2" {
		t.Errorf("text block = %+v", got.Content[1])
	}
}

// ---- max_output_tokens 映射 ----

func TestResponsesConverter_MaxOutputTokens(t *testing.T) {
	c := &ResponsesConverter{}
	// 请求带 max_output_tokens → MaxTokens。
	got, err := c.ParseRequest([]byte(`{"model":"gpt-4o","max_output_tokens":2048,"input":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	if got.MaxTokens == nil || *got.MaxTokens != 2048 {
		t.Errorf("MaxTokens = %v, want 2048", got.MaxTokens)
	}

	// 请求不带 max_output_tokens → MaxTokens 为 nil（Build 时补默认值）。
	got2, err := c.ParseRequest([]byte(`{"model":"gpt-4o","input":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	if got2.MaxTokens != nil {
		t.Errorf("MaxTokens = %v, want nil", got2.MaxTokens)
	}

	// Build 时无 MaxTokens → 默认 4096。
	out, err := c.BuildUpstreamRequest(got2)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if v, ok := m["max_output_tokens"].(float64); !ok || int(v) != 4096 {
		t.Errorf("max_output_tokens = %v, want 4096", m["max_output_tokens"])
	}
}

// ---- 用户流式 writer（Codex CLI 兼容）----

func TestResponsesUserWriter_ChatToolFinish(t *testing.T) {
	for _, tc := range []struct{ finish, fragment, args, status string }{
		{"tool_calls", "", "{}", "completed"},
		{"length", "{", "{", "incomplete"},
		{"content_filter", "", "", "incomplete"},
	} {
		t.Run(tc.finish, func(t *testing.T) {
			events := feedAll(t, (&OpenAIConverter{}).NewStreamAccumulator(), []string{
				`{"choices":[{"delta":{"content":"checking"}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"id":"call","function":{"name":"f","arguments":"` + tc.fragment + `"}}]},"finish_reason":"` + tc.finish + `"}]}`,
				`[DONE]`,
			})
			w := (&ResponsesConverter{}).NewUserStreamWriter()
			var args string
			var argsDone bool
			var closed []responsesItem
			var terminal responsesResponse
			for _, ev := range events {
				frames, err := w.Write(ev)
				if err != nil {
					t.Fatal(err)
				}
				for _, frame := range frames {
					var e struct {
						Type, Delta, Arguments string
						Item                   responsesItem
						Response               responsesResponse
					}
					if err := json.Unmarshal(frame, &e); err != nil {
						t.Fatal(err)
					}
					switch e.Type {
					case "response.function_call_arguments.delta":
						args += e.Delta
					case "response.function_call_arguments.done":
						if argsDone || e.Arguments != args || args != tc.args {
							t.Fatalf("wrong arguments: delta=%q done=%q, want %q", args, e.Arguments, tc.args)
						}
						argsDone = true
					case "response.output_item.done":
						closed = append(closed, e.Item)
					case "response.completed", "response.incomplete":
						terminal = e.Response
					}
				}
			}
			if !argsDone || len(closed) != 2 || closed[0].Status != "completed" || closed[1].Status != tc.status || closed[1].Arguments != tc.args || terminal.Status != tc.status || !reflect.DeepEqual(terminal.Output, closed) {
				t.Fatalf("inconsistent item or response completion: closed=%+v, response=%+v", closed, terminal)
			}
		})
	}
}

// TestResponsesUserWriter_TextThenToolCall 验证“文本 + 工具调用”混合输出：
// 模型先输出文本、再调用工具时，writer 必须输出两个独立 item（message + function_call），
// 而不是把工具调用 delta 挂到 message 上、最终丢弃工具调用（曾导致 Codex 一轮后退出）。
func TestResponsesUserWriter_TextThenToolCall(t *testing.T) {
	w := (&ResponsesConverter{}).NewUserStreamWriter()
	if setter, ok := w.(interface{ SetModel(string) }); ok {
		setter.SetModel("deepseek-v4-pro")
	}

	var all []map[string]any
	write := func(ev *public.CanonicalStreamEvent) {
		t.Helper()
		evs, err := w.Write(ev)
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}
		for _, e := range evs {
			var m map[string]any
			if err := json.Unmarshal(e, &m); err != nil {
				t.Fatalf("unmarshal event %s: %v", string(e), err)
			}
			all = append(all, m)
		}
	}

	write(&public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "I'll search the web. "})
	write(&public.CanonicalStreamEvent{Type: public.StreamEventToolCallDelta, ToolCall: &public.CanonicalToolCall{
		ID: "call_1", Name: "tool_search", Arguments: marshalString(`{"query":"today"}`),
	}})
	write(&public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: "tool_calls"})

	// 统计 output_item.added 数量（应为 2：message + function_call）。
	var itemAddedTypes []string
	for _, m := range all {
		if m["type"] != "response.output_item.added" {
			continue
		}
		item := m["item"].(map[string]any)
		itemAddedTypes = append(itemAddedTypes, item["type"].(string))
	}
	if len(itemAddedTypes) != 2 {
		t.Fatalf("output_item.added count = %d (%v), want 2 (message + function_call)", len(itemAddedTypes), itemAddedTypes)
	}
	if itemAddedTypes[0] != "message" || itemAddedTypes[1] != "function_call" {
		t.Errorf("item types = %v, want [message function_call]", itemAddedTypes)
	}

	// 校验 function_call delta 的 item_id 是 fc_ 前缀（不是 msg_）。
	sawFuncDelta := false
	for _, m := range all {
		if m["type"] == "response.function_call_arguments.delta" {
			sawFuncDelta = true
			id, _ := m["item_id"].(string)
			if !strings.HasPrefix(id, "fc_") {
				t.Errorf("function_call delta item_id = %q, want fc_ prefix", id)
			}
			if idx, _ := m["output_index"].(float64); idx != 1 {
				t.Errorf("function_call delta output_index = %v, want 1", m["output_index"])
			}
		}
	}
	if !sawFuncDelta {
		t.Errorf("no function_call_arguments.delta emitted")
	}

	// 校验 response.completed 的 output 包含 2 个 item，且第二个是 function_call 带 call_id。
	var completed map[string]any
	for _, m := range all {
		if m["type"] == "response.completed" {
			completed = m
			break
		}
	}
	if completed == nil {
		t.Fatalf("no response.completed emitted")
	}
	resp := completed["response"].(map[string]any)
	out, _ := resp["output"].([]any)
	if len(out) != 2 {
		t.Fatalf("completed output length = %d, want 2", len(out))
	}
	fc := out[1].(map[string]any)
	if fc["type"] != "function_call" {
		t.Errorf("output[1].type = %v, want function_call", fc["type"])
	}
	if fc["call_id"] != "call_1" {
		t.Errorf("output[1].call_id = %v, want call_1", fc["call_id"])
	}
	if fc["name"] != "tool_search" {
		t.Errorf("output[1].name = %v, want tool_search", fc["name"])
	}
}

func TestResponsesWriterRequiresCallIDOnlyAtStart(t *testing.T) {
	w := (&ResponsesConverter{}).NewUserStreamWriter()
	writeTool := func(tc *public.CanonicalToolCall) ([][]byte, error) {
		return w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventToolCallDelta, ToolCall: tc})
	}
	fragment := &public.CanonicalToolCall{Arguments: marshalString(`42`)}
	if frames, err := writeTool(fragment); err == nil || len(frames) != 0 {
		t.Fatalf("opened anonymous tool: %s, %v", frames, err)
	}
	if _, err := writeTool(&public.CanonicalToolCall{ID: "real", Name: "f"}); err != nil {
		t.Fatal(err)
	}
	frames, err := writeTool(fragment)
	if err != nil || len(frames) != 1 {
		t.Fatalf("continuation: %s, %v", frames, err)
	}
	var delta struct{ Type, Delta string }
	if err := json.Unmarshal(frames[0], &delta); err != nil || delta.Type != "response.function_call_arguments.delta" || delta.Delta != "42" {
		t.Fatalf("unexpected continuation: %s, %v", frames[0], err)
	}
}

// TestResponsesUserWriter_ErrorsOnEmptyToolName 验证：Canonical 工具调用 name 为空时
// （上游解析层被绕过/改坏），writer 必须直接报错，而不是兜底成 "function" 产出脏记录。
func TestResponsesUserWriter_ErrorsOnEmptyToolName(t *testing.T) {
	w := (&ResponsesConverter{}).NewUserStreamWriter()
	if setter, ok := w.(interface{ SetModel(string) }); ok {
		setter.SetModel("deepseek-v4-pro")
	}

	evs, err := w.Write(&public.CanonicalStreamEvent{
		Type: public.StreamEventToolCallDelta,
		ToolCall: &public.CanonicalToolCall{
			ID: "call_1", Name: "", Arguments: marshalString(`{"cmd":"ls"}`),
		},
	})
	if err == nil {
		t.Fatalf("expected error for empty tool name, got %d events", len(evs))
	}
	if !strings.Contains(err.Error(), "without call_id/name") {
		t.Fatalf("error = %v, want mention of missing call_id/name", err)
	}
	// 不应产出任何 function_call item。
	for _, e := range evs {
		var m map[string]any
		if json.Unmarshal(e, &m) == nil && m["type"] == "response.output_item.added" {
			t.Fatalf("unexpected output_item.added emitted: %s", string(e))
		}
	}
}

func TestResponsesUserWriter_EmitsStructuralEvents(t *testing.T) {
	w := (&ResponsesConverter{}).NewUserStreamWriter()
	if setter, ok := w.(interface{ SetModel(string) }); ok {
		setter.SetModel("DeepSeek-V4")
	}

	// 首个文本增量 → 应合成 created + item.added + part.added + delta
	evs, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "Hello "})
	if err != nil {
		t.Fatalf("Write delta error: %v", err)
	}
	if len(evs) != 4 {
		t.Fatalf("first delta events = %d, want 4 (created+item+part+delta)", len(evs))
	}
	var first map[string]any
	_ = json.Unmarshal(evs[0], &first)
	if first["type"] != "response.created" {
		t.Errorf("event[0] type = %v, want response.created", first["type"])
	}
	var second map[string]any
	_ = json.Unmarshal(evs[1], &second)
	if second["type"] != "response.output_item.added" {
		t.Errorf("event[1] type = %v, want response.output_item.added", second["type"])
	}
	var third map[string]any
	_ = json.Unmarshal(evs[2], &third)
	if third["type"] != "response.content_part.added" {
		t.Errorf("event[2] type = %v, want response.content_part.added", third["type"])
	}
	var fourth map[string]any
	_ = json.Unmarshal(evs[3], &fourth)
	if fourth["type"] != "response.output_text.delta" || fourth["delta"] != "Hello " {
		t.Errorf("event[3] = %v, want output_text.delta Hello ", fourth)
	}

	// 第二个增量 → 只有 delta
	evs2, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "world"})
	if err != nil {
		t.Fatalf("Write delta2 error: %v", err)
	}
	if len(evs2) != 1 {
		t.Fatalf("second delta events = %d, want 1", len(evs2))
	}

	// done → 应合成 output_text.done + content_part.done + output_item.done + response.completed
	evs3, err := w.Write(&public.CanonicalStreamEvent{
		Type:         public.StreamEventDone,
		FinishReason: "stop",
		Usage:        &public.CanonicalUsage{InputTokens: 7, OutputTokens: 5, TotalTokens: 12},
	})
	if err != nil {
		t.Fatalf("Write done error: %v", err)
	}
	if len(evs3) != 4 {
		t.Fatalf("done events = %d, want 4", len(evs3))
	}
	var done map[string]any
	_ = json.Unmarshal(evs3[0], &done)
	if done["type"] != "response.output_text.done" {
		t.Errorf("done[0] type = %v, want response.output_text.done", done["type"])
	}
	var completed map[string]any
	_ = json.Unmarshal(evs3[3], &completed)
	if completed["type"] != "response.completed" {
		t.Errorf("done[3] type = %v, want response.completed", completed["type"])
	}
	resp := completed["response"].(map[string]any)
	if resp["status"] != "completed" {
		t.Errorf("completed status = %v, want completed", resp["status"])
	}
	if resp["model"] != "DeepSeek-V4" {
		t.Errorf("completed model = %v, want DeepSeek-V4", resp["model"])
	}
	usage := resp["usage"].(map[string]any)
	if usage["total_tokens"].(float64) != 12 {
		t.Errorf("completed usage total = %v, want 12", usage["total_tokens"])
	}
}

// TestResponsesConverter_NonFunctionTools 验证非 function 工具（web_search/tool_search）
// 在下游 Chat 转换时的处理：web_search 被剥离（后端不支持联网搜索），
// tool_search 归一化为 function 类型且 name 非空（后端只接受 function）。
func TestResponsesConverter_NonFunctionTools(t *testing.T) {
	c := &ResponsesConverter{}
	body := `{
		"model": "gpt-4o",
		"input": [{"role":"user","content":"hi"}],
		"tools": [
			{"type":"function","name":"exec_command","description":"run","parameters":{"type":"object"}},
			{"type":"web_search"},
			{"type":"tool_search","max_results":5}
		]
	}`
	got, err := c.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	if len(got.Tools) != 3 {
		t.Fatalf("len(Tools) = %d, want 3", len(got.Tools))
	}
	// function 工具：Type=function，Name 保留
	if got.Tools[0].Type != "function" || got.Tools[0].Name != "exec_command" {
		t.Errorf("Tools[0] = %+v", got.Tools[0])
	}
	// web_search：Type=web_search，保留 Raw
	if got.Tools[1].Type != "web_search" || len(got.Tools[1].Raw) == 0 {
		t.Errorf("Tools[1] = %+v, want web_search with Raw", got.Tools[1])
	}
	// tool_search：Type=tool_search，保留 Raw
	if got.Tools[2].Type != "tool_search" || len(got.Tools[2].Raw) == 0 {
		t.Errorf("Tools[2] = %+v, want tool_search with Raw", got.Tools[2])
	}

	// 下游 Chat 转换：web_search 被剥离（后端不支持联网搜索），
	// tool_search 归一化为 function，name 非空
	oc := &OpenAIConverter{}
	built, err := oc.BuildUpstreamRequest(got)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj struct {
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(built, &obj); err != nil {
		t.Fatal(err)
	}
	// web_search 被剥离 → 只剩 exec_command + tool_search 两个工具
	if len(obj.Tools) != 2 {
		t.Fatalf("built tools = %d, want 2 (web_search stripped)", len(obj.Tools))
	}
	// 剩余工具都应是 function 类型且 name 非空
	for i, tool := range obj.Tools {
		if tool.Type != "function" {
			t.Errorf("tools[%d] type = %v, want function", i, tool.Type)
		}
		if tool.Function.Name == "" {
			t.Errorf("tools[%d] function.name is empty", i)
		}
	}
	// 第一个工具是 exec_command（function 保留）
	if obj.Tools[0].Function.Name != "exec_command" {
		t.Errorf("tools[0] function.name = %q, want exec_command", obj.Tools[0].Function.Name)
	}
	// tool_search → function name = tool_search
	if obj.Tools[1].Function.Name != "tool_search" {
		t.Errorf("tools[1] function.name = %q, want tool_search", obj.Tools[1].Function.Name)
	}
}

// TestResponsesConverter_ToolCallTypeMapping 验证响应方向工具类型映射：
// 模型调用 web_search → 返回 web_search_call；custom → custom_tool_call；function → function_call。
func TestResponsesConverter_ToolCallTypeMapping(t *testing.T) {
	c := &ResponsesConverter{}

	// 构造 Canonical 响应，含不同工具类型
	cr := &public.CanonicalResponse{
		ID: "resp_1",
		Content: []public.CanonicalContent{
			{Type: "tool_use", ID: "fc_1", Name: "exec_command", Input: json.RawMessage(`{"cmd":"ls"}`), ToolType: "function"},
			{Type: "tool_use", ID: "fc_2", Name: "web_search", Input: json.RawMessage(`{"query":"news"}`), ToolType: "web_search"},
			{Type: "tool_use", ID: "fc_3", Name: "apply_patch", Input: json.RawMessage(`{"patch":"x"}`), ToolType: "custom"},
		},
	}

	built, err := c.BuildResponse(cr)
	if err != nil {
		t.Fatalf("BuildResponse error: %v", err)
	}
	var obj struct {
		Output []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"output"`
	}
	if err := json.Unmarshal(built, &obj); err != nil {
		t.Fatal(err)
	}
	if len(obj.Output) != 3 {
		t.Fatalf("output = %d, want 3", len(obj.Output))
	}
	if obj.Output[0].Type != "function_call" || obj.Output[0].Name != "exec_command" {
		t.Errorf("output[0] = %+v, want function_call exec_command", obj.Output[0])
	}
	if obj.Output[1].Type != "web_search_call" || obj.Output[1].Name != "web_search" {
		t.Errorf("output[1] = %+v, want web_search_call web_search", obj.Output[1])
	}
	if obj.Output[2].Type != "custom_tool_call" || obj.Output[2].Name != "apply_patch" {
		t.Errorf("output[2] = %+v, want custom_tool_call apply_patch", obj.Output[2])
	}

	// round-trip：ParseUpstreamResponse 应还原 ToolType
	parsed, err := c.ParseUpstreamResponse(built)
	if err != nil {
		t.Fatalf("ParseUpstreamResponse error: %v", err)
	}
	if len(parsed.Content) != 3 {
		t.Fatalf("parsed content = %d, want 3", len(parsed.Content))
	}
	if parsed.Content[1].ToolType != "web_search" {
		t.Errorf("parsed[1].ToolType = %q, want web_search", parsed.Content[1].ToolType)
	}
	if parsed.Content[2].ToolType != "custom" {
		t.Errorf("parsed[2].ToolType = %q, want custom", parsed.Content[2].ToolType)
	}
}

// TestResponsesToChat_ThinkingAndToolCalls 验证 Responses 请求（含 assistant 思考 + 工具调用）
// 转成下游 Chat 请求后 JSON 合法，且 reasoning_content 与 tool_calls 都保留。
func TestResponsesToChat_ThinkingAndToolCalls(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "deepseek-v4-pro",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"帮我搜索AI新闻"}]},
			{"type":"message","role":"assistant","content":[
				{"type":"output_text","text":"我来搜索"},
				{"type":"reasoning","summary":[{"type":"summary_text","text":"先搜索再回答"}]}
			]},
			{"type":"function_call","call_id":"fc_1","name":"web_search","arguments":"{\"query\":\"AI news\"}"},
			{"type":"function_call_output","call_id":"fc_1","output":"结果"}
		],
		"tools":[
			{"type":"function","name":"exec_command","description":"run","parameters":{"type":"object"}},
			{"type":"web_search"}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	// 转成下游 Chat 请求
	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}

	// 验证 JSON 合法（无 Extra data）
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	// 验证 assistant 消息保留 reasoning_content 和 tool_calls
	msgs := obj["messages"].([]any)
	var assistantMsg map[string]any
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "assistant" {
			assistantMsg = mm
			break
		}
	}
	if assistantMsg == nil {
		t.Fatal("no assistant message found")
	}
	if rc2, ok := assistantMsg["reasoning_content"].(string); !ok || rc2 == "" {
		t.Errorf("assistant reasoning_content missing: %+v", assistantMsg)
	}
	if tcs, ok := assistantMsg["tool_calls"].([]any); !ok || len(tcs) == 0 {
		t.Errorf("assistant tool_calls missing: %+v", assistantMsg)
	}
}

// TestResponsesToChat_EmptyFunctionArguments verifies that an interrupted
// Codex function call still produces a valid Chat Completions tool call.
func TestResponsesToChat_EmptyFunctionArguments(t *testing.T) {
	rc := &ResponsesConverter{}
	cr, err := rc.ParseRequest([]byte(`{
		"model":"gpt-4o",
		"input":[
			{"role":"user","content":"continue"},
			{"type":"function_call","call_id":"chatcmpl-tool-interrupted","name":"exec_command","arguments":""}
		]
	}`))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	chatBody, err := (&OpenAIConverter{}).BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var payload struct {
		Messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(chatBody, &payload); err != nil {
		t.Fatalf("invalid Chat request JSON: %v", err)
	}
	for _, message := range payload.Messages {
		if message.Role == "assistant" && len(message.ToolCalls) == 1 {
			if got := message.ToolCalls[0].Function.Arguments; got != "{}" {
				t.Fatalf("function.arguments = %q, want {}", got)
			}
			return
		}
	}
	t.Fatal("assistant tool call missing from Chat request")
}

// TestResponsesToChat_WebSearchCallPassback 验证 web_search_call 输入 item（含搜索结果
// output）被转成下游 tool 消息（带 content），而非 content:null 的畸形消息。
func TestResponsesToChat_WebSearchCallPassback(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "gpt-4o",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"搜索AI新闻"}]},
			{"type":"function_call","call_id":"fc_1","name":"web_search","arguments":"{\"query\":\"AI news\"}"},
			{"type":"web_search_call","id":"ws_1","action":{"type":"search","query":"AI news"},"status":"completed","output":"AI 新闻结果..."}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	// 找到 tool 消息，验证 content 非空且携带搜索结果。
	var toolMsg map[string]any
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "tool" {
			toolMsg = mm
			break
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message found for web_search_call result")
	}
	content, ok := toolMsg["content"].(string)
	if !ok || content == "" {
		t.Errorf("tool content missing/empty: %+v", toolMsg)
	}
	if content != "AI 新闻结果..." {
		t.Errorf("tool content = %q, want search result text", content)
	}
}

// TestResponsesToChat_ReasoningItemPassback 验证独立的 reasoning item（type=reasoning）
// 被合并到携带 function_call 的 assistant 消息，作为 reasoning_content 回传。
func TestResponsesToChat_ReasoningItemPassback(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "deepseek-v4-pro",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"计算 2+2"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"先算 2+2 得到 4"}]},
			{"type":"function_call","call_id":"fc_1","name":"add","arguments":"{\"a\":2,\"b\":2}"},
			{"type":"function_call_output","call_id":"fc_1","output":"4"}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	// 应只有一条 assistant 消息，且同时含 reasoning_content 与 tool_calls。
	var assistantMsgs []map[string]any
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "assistant" {
			assistantMsgs = append(assistantMsgs, mm)
		}
	}
	if len(assistantMsgs) != 1 {
		t.Fatalf("assistant messages = %d, want 1", len(assistantMsgs))
	}
	am := assistantMsgs[0]
	if rc2, ok := am["reasoning_content"].(string); !ok || rc2 != "先算 2+2 得到 4" {
		t.Errorf("reasoning_content = %v, want 先算 2+2 得到 4", am["reasoning_content"])
	}
	if tcs, ok := am["tool_calls"].([]any); !ok || len(tcs) == 0 {
		t.Errorf("tool_calls missing: %+v", am)
	}
}

// TestResponsesToChat_DeveloperMerge 验证多条 developer/system 消息被合并为单条 system，
// 避免非首位的 system 被 Qwen 等后端拒绝。
func TestResponsesToChat_DeveloperMerge(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "qwen",
		"instructions": "你是主系统提示",
		"input": [
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"技能指令"}]},
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"权限指令"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"你好"}]}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2 (system + user)", len(msgs))
	}
	first := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Errorf("first message role = %v, want system", first["role"])
	}
	second := msgs[1].(map[string]any)
	if second["role"] != "user" {
		t.Errorf("second message role = %v, want user", second["role"])
	}
}

// TestResponsesToChat_WebSearchResultOutput 验证 web_search_call 的 output 为
// web_search_result 数组时，标题/链接/正文被透传到下游 tool 消息（而非被吞掉）。
func TestResponsesToChat_WebSearchResultOutput(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "gpt-4o",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"搜索AI新闻"}]},
			{"type":"web_search_call","call_id":"ws_1","action":{"type":"search","query":"AI news"},"status":"completed","output":[{"type":"web_search_result","title":"AI新闻","url":"https://example.com/a","text":"AI领域最新进展"}]}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	var toolMsg map[string]any
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "tool" {
			toolMsg = mm
			break
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message found for web_search_result")
	}
	content, ok := toolMsg["content"].(string)
	if !ok || content == "" {
		t.Fatalf("tool content missing/empty: %+v", toolMsg)
	}
	if !strings.Contains(content, "AI新闻") || !strings.Contains(content, "https://example.com/a") || !strings.Contains(content, "AI领域最新进展") {
		t.Errorf("tool content = %q, want title/url/text all present", content)
	}
}

// TestResponsesToChat_WebSearchCallAlone 验证单独的 web_search_call（无前置 function_call）
// 被拆成 assistant(tool_calls) + tool(result) 两条消息，满足下游 Chat 的配对约束。
func TestResponsesToChat_WebSearchCallAlone(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "gpt-4o",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"搜索AI新闻"}]},
			{"type":"web_search_call","call_id":"ws_1","action":{"type":"search","query":"AI news"},"status":"completed","output":"AI 新闻结果"}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	// 期望：user, assistant(tool_calls), tool
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3 (user, assistant, tool)", len(msgs))
	}
	assistantMsg := msgs[1].(map[string]any)
	if assistantMsg["role"] != "assistant" {
		t.Errorf("msgs[1].role = %v, want assistant", assistantMsg["role"])
	}
	tcs, ok := assistantMsg["tool_calls"].([]any)
	if !ok || len(tcs) != 1 {
		t.Fatalf("assistant tool_calls missing: %+v", assistantMsg)
	}
	tc0 := tcs[0].(map[string]any)
	if tc0["id"] != "ws_1" {
		t.Errorf("tool_call id = %v, want ws_1", tc0["id"])
	}

	toolMsg := msgs[2].(map[string]any)
	if toolMsg["role"] != "tool" {
		t.Errorf("msgs[2].role = %v, want tool", toolMsg["role"])
	}
	if toolMsg["tool_call_id"] != "ws_1" {
		t.Errorf("tool_call_id = %v, want ws_1", toolMsg["tool_call_id"])
	}
}

// TestInjectReasoningContent 验证 reasoning_content 被注入到携带 tool_calls 的 assistant
// 消息开头（作为 thinking 块）。
func TestInjectReasoningContent(t *testing.T) {
	cr := &public.CanonicalRequest{
		Messages: []public.CanonicalMessage{
			{
				Role: "assistant",
				Content: []public.CanonicalContent{
					{Type: "tool_use", ID: "fc_1", Name: "web_search"},
				},
				ToolCalls: []public.CanonicalToolCall{{ID: "fc_1", Name: "web_search", Arguments: json.RawMessage(`{}`)}},
			},
		},
	}
	InjectReasoningContent(cr, map[string]string{"fc_1": "我先搜索一下"})

	if len(cr.Messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(cr.Messages))
	}
	content := cr.Messages[0].Content
	if len(content) == 0 || content[0].Type != "thinking" {
		t.Fatalf("first content block = %+v, want thinking", content)
	}
	if content[0].Text != "我先搜索一下" {
		t.Errorf("thinking text = %q, want 我先搜索一下", content[0].Text)
	}
}

// TestResponsesToChat_ChatStyleToolCalls 验证 Chat 风格的 assistant tool_calls 与
// role=tool + tool_call_id 消息在 Responses input 内被正确转换（修复
// "missing field 'tool_call_id'" 与 "role 'tool' must be a response..." 报错）。
func TestResponsesToChat_ChatStyleToolCalls(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "deepseek-v4-pro",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"查天气"}]},
			{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"晴，25°C"}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3 (user, assistant, tool)", len(msgs))
	}
	assistantMsg := msgs[1].(map[string]any)
	if assistantMsg["role"] != "assistant" {
		t.Errorf("msgs[1].role = %v, want assistant", assistantMsg["role"])
	}
	tcs, ok := assistantMsg["tool_calls"].([]any)
	if !ok || len(tcs) != 1 {
		t.Fatalf("assistant tool_calls missing: %+v", assistantMsg)
	}

	toolMsg := msgs[2].(map[string]any)
	if toolMsg["role"] != "tool" {
		t.Errorf("msgs[2].role = %v, want tool", toolMsg["role"])
	}
	if toolMsg["tool_call_id"] != "call_1" {
		t.Errorf("tool_call_id = %v, want call_1", toolMsg["tool_call_id"])
	}
	if toolMsg["content"] != "晴，25°C" {
		t.Errorf("tool content = %v, want 晴，25°C", toolMsg["content"])
	}
}

func TestResponsesToolDeclarationsAreRequestScoped(t *testing.T) {
	base, err := GetConverter(public.FormatOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	responses := &ResponsesConverter{}
	bind := func(kind, name string) Converter {
		return WithRequestTools(base, []public.CanonicalTool{{Type: kind, Name: name}})
	}
	const literal = `{"input":"literal"}`
	const wrapped = `{"input":"{\"input\":\"literal\"}"}`
	for _, tc := range []struct {
		conv              Converter
		name, kind, value string
	}{
		{bind("function", "apply_patch"), "apply_patch", "function_call", wrapped},
		{bind("custom", "apply_patch"), "apply_patch", "custom_tool_call", literal},
		{bind("function", "web_search"), "web_search", "function_call", wrapped},
		{WithRequestTools(base, []public.CanonicalTool{}), "web_search", "function_call", wrapped},
		{base, "apply_patch", "custom_tool_call", literal},
	} {
		t.Run(tc.name+"-"+tc.kind, func(t *testing.T) {
			call := `{"tool_calls":[{"id":"c","index":0,"type":"function","function":{"name":"` + tc.name + `","arguments":` + string(marshalString(wrapped)) + `}}]}`
			check := func(raw []byte) {
				t.Helper()
				var resp struct {
					Output []struct{ Type, Arguments, Input string }
				}
				if json.Unmarshal(raw, &resp) != nil || len(resp.Output) != 1 {
					t.Fatalf("bad response: %s", raw)
				}
				item := resp.Output[0]
				if item.Type != tc.kind || firstNonEmpty(item.Arguments, item.Input) != tc.value {
					t.Errorf("wrong tool or arguments: %s", raw)
				}
			}
			parsed, err := tc.conv.ParseUpstreamResponse([]byte(`{"choices":[{"message":` + call + `,"finish_reason":"tool_calls"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := responses.BuildResponse(parsed)
			if err != nil {
				t.Fatal(err)
			}
			check(raw)
			acc := tc.conv.(AccumulatingConverter).NewStreamAccumulator()
			w := responses.NewUserStreamWriter()
			var completed json.RawMessage
			for _, ev := range feedAll(t, acc, []string{`{"choices":[{"delta":` + call + `,"finish_reason":"tool_calls"}]}`, `[DONE]`}) {
				frames, err := w.Write(ev)
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range frames {
					var e struct {
						Type     string
						Response json.RawMessage
					}
					if err := json.Unmarshal(f, &e); err != nil {
						t.Fatal(err)
					}
					if e.Type == "response.completed" {
						completed = e.Response
					}
				}
			}
			check(completed)
		})
	}
}

func TestResponsesLiteralCustomInput(t *testing.T) {
	responses := &ResponsesConverter{}
	for _, literal := range []string{"", `{"input":"literal"}`, "line 1\nline 2"} {
		body := `{"model":"M","tools":[{"name":"edit","type":"custom"}],"tool_choice":{"type":"custom","name":"edit"},"input":[{"type":"custom_tool_call","call_id":"c","name":"edit","input":` + string(marshalString(literal)) + `},{"type":"custom_tool_call_output","call_id":"c","output":"ok"}]}`
		cr, err := responses.ParseRequest([]byte(body))
		if err != nil || cr.UnmappedInput {
			t.Fatalf("parse: %v (%+v)", err, cr)
		}
		for _, target := range []string{public.FormatOpenAI, public.FormatAnthropic} {
			conv, err := GetConverter(target)
			if err != nil {
				t.Fatal(err)
			}
			up, err := conv.BuildUpstreamRequest(cr)
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				Messages []struct {
					ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
					Content   json.RawMessage
				}
			}
			if json.Unmarshal(up, &req) != nil || len(req.Messages) != 2 {
				t.Fatalf("bad %s history: %s", target, up)
			}
			var wrapped string
			var reply string
			if target == public.FormatOpenAI {
				if len(req.Messages[0].ToolCalls) != 1 {
					t.Fatalf("missing Chat call: %s", up)
				}
				wrapped = req.Messages[0].ToolCalls[0].Function.Arguments
				reply = `{"choices":[{"message":{"tool_calls":[{"id":"c","type":"function","function":{"name":"edit","arguments":` + string(marshalString(wrapped)) + `}}]},"finish_reason":"tool_calls"}]}`
			} else {
				var blocks []struct{ Input json.RawMessage }
				if json.Unmarshal(req.Messages[0].Content, &blocks) != nil || len(blocks) != 1 {
					t.Fatalf("missing Messages call: %s", up)
				}
				wrapped = string(blocks[0].Input)
				reply = `{"content":[{"type":"tool_use","id":"c","name":"edit","input":` + wrapped + `}],"stop_reason":"tool_use"}`
			}
			var arg struct{ Input *string }
			if json.Unmarshal([]byte(wrapped), &arg) != nil || arg.Input == nil || *arg.Input != literal {
				t.Fatalf("%s changed literal %q: %s", target, literal, up)
			}
			parsed, err := WithRequestTools(conv, cr.Tools).ParseUpstreamResponse([]byte(reply))
			if err != nil {
				t.Fatal(err)
			}
			result, err := responses.BuildResponse(parsed)
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Output []struct {
					Type  string
					Input *string
				}
			}
			if json.Unmarshal(result, &out) != nil || len(out.Output) != 1 || out.Output[0].Type != "custom_tool_call" || out.Output[0].Input == nil || *out.Output[0].Input != literal {
				t.Fatalf("%s round trip for %q: %s", target, literal, result)
			}
		}
	}
}

func TestResponsesMediaToolHistory(t *testing.T) {
	const body = `{"model":"M","input":[
		{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]},
		{"type":"function_call","name":"lookup","call_id":"c","arguments":"{}"},
		{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"img","detail":"high"},{"type":"input_video","video_url":"video"}]}]}`
	c := &ResponsesConverter{}
	parsed, err := c.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.BuildUpstreamRequest(parsed)
	if err != nil {
		t.Fatal(err)
	}
	var want, got struct{ Input []any }
	if json.Unmarshal([]byte(body), &want) != nil || json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(got.Input, want.Input) {
		t.Errorf("lost history: %s", raw)
	}
}

// TestResponsesConverter_CustomToolCallInputField 验证非流式响应中，
// custom_tool_call item 使用 input 字段（而非 arguments）传递工具参数。
// Codex 期望 custom_tool_call 的参数在 input 字段中，使用 arguments 会导致
// Codex 无法解析工具调用结果，从而在一轮后退出。
func TestResponsesConverter_CustomToolCallInputField(t *testing.T) {
	c := &ResponsesConverter{}

	patchContent := "*** Begin Patch\n*** End Patch"
	// 模拟 FREEFORM 工具调用：input 是 {"input":"<patch>"} 形式的 JSON
	// 使用 json.Marshal 确保生成合法 JSON（换行符等特殊字符正确转义）
	argsObj := map[string]string{"input": patchContent}
	argsBytes, _ := json.Marshal(argsObj)
	cr := &public.CanonicalResponse{
		ID: "resp_1",
		Content: []public.CanonicalContent{
			{
				Type:     "tool_use",
				ID:       "fc_1",
				Name:     "apply_patch",
				Input:    json.RawMessage(argsBytes),
				ToolType: "custom",
			},
		},
	}

	built, err := c.BuildResponse(cr)
	if err != nil {
		t.Fatalf("BuildResponse error: %v", err)
	}

	var obj struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Input     string `json:"input"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	if err := json.Unmarshal(built, &obj); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if len(obj.Output) != 1 {
		t.Fatalf("output length = %d, want 1", len(obj.Output))
	}
	out := obj.Output[0]
	if out.Type != "custom_tool_call" {
		t.Errorf("output[0].type = %q, want custom_tool_call", out.Type)
	}
	if out.Name != "apply_patch" {
		t.Errorf("output[0].name = %q, want apply_patch", out.Name)
	}
	// custom_tool_call 必须用 input 字段，且内容是提取后的原始 patch
	if out.Input != patchContent {
		t.Errorf("output[0].input = %q, want %q", out.Input, patchContent)
	}
	// custom_tool_call 不应有 arguments 字段
	if out.Arguments != "" {
		t.Errorf("output[0].arguments = %q, want empty (custom_tool_call uses input)", out.Arguments)
	}
}

// TestResponsesConverter_CustomToolCallStreamInputField 验证流式响应中，
// custom_tool_call item 使用 input 字段和 response.custom_tool_call_input.delta 事件类型。
// Codex 期望 custom_tool_call 的流式增量使用 response.custom_tool_call_input.delta，
// 使用 response.function_call_arguments.delta 会导致 Codex 无法接收工具调用增量。
func TestResponsesConverter_CustomToolCallStreamInputField(t *testing.T) {
	w := (&ResponsesConverter{}).NewUserStreamWriter()
	if setter, ok := w.(interface{ SetModel(string) }); ok {
		setter.SetModel("gpt-4o")
	}

	patchContent := "*** Begin Patch\n*** End Patch"
	// 构造 FREEFORM 工具调用的 arguments：{"input":"<patch>"}
	argsObj := map[string]string{"input": patchContent}
	argsBytes, _ := json.Marshal(argsObj)
	fullArgs := string(argsBytes)

	var all []map[string]any
	write := func(ev *public.CanonicalStreamEvent) {
		t.Helper()
		evs, err := w.Write(ev)
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}
		for _, e := range evs {
			var m map[string]any
			if err := json.Unmarshal(e, &m); err != nil {
				t.Fatalf("unmarshal event %s: %v", string(e), err)
			}
			all = append(all, m)
		}
	}

	// 工具调用开始（首帧带 id/name）
	write(&public.CanonicalStreamEvent{
		Type: public.StreamEventToolCallDelta,
		ToolCall: &public.CanonicalToolCall{
			ID:        "call_1",
			Name:      "apply_patch",
			Arguments: json.RawMessage(`""`),
		},
	})
	// 工具调用参数（完整 arguments）
	write(&public.CanonicalStreamEvent{
		Type: public.StreamEventToolCallDelta,
		ToolCall: &public.CanonicalToolCall{
			ID:        "call_1",
			Name:      "apply_patch",
			Arguments: json.RawMessage(marshalString(fullArgs)),
		},
	})
	// 结束
	write(&public.CanonicalStreamEvent{
		Type:         public.StreamEventDone,
		FinishReason: "tool_calls",
	})

	// 1. 验证 output_item.added 使用 custom_tool_call 类型
	var addedItem map[string]any
	for _, m := range all {
		if m["type"] == "response.output_item.added" {
			addedItem = m["item"].(map[string]any)
			break
		}
	}
	if addedItem == nil {
		t.Fatal("no output_item.added emitted")
	}
	if addedItem["type"] != "custom_tool_call" {
		t.Errorf("added item type = %v, want custom_tool_call", addedItem["type"])
	}
	// added 时 input 应为空字符串
	if addedItem["input"] != "" {
		t.Errorf("added item input = %v, want empty string", addedItem["input"])
	}
	// added 时不应有 arguments 字段
	if _, hasArgs := addedItem["arguments"]; hasArgs {
		t.Errorf("added item has arguments field, want only input for custom_tool_call")
	}

	// 2. 验证 delta 事件使用 response.custom_tool_call_input.delta（不是 function_call_arguments.delta）
	var customDeltaFound, customDoneFound bool
	var funcDeltaFound bool
	for _, m := range all {
		switch m["type"] {
		case "response.custom_tool_call_input.done":
			if !customDeltaFound || customDoneFound || m["input"] != patchContent || m["item_id"] != addedItem["id"] || m["arguments"] != nil {
				t.Fatalf("invalid custom input completion: %v", m)
			}
			customDoneFound = true
		case "response.output_item.done":
			if !customDoneFound {
				t.Fatal("item closed without response.custom_tool_call_input.done")
			}
		case "response.custom_tool_call_input.delta":
			customDeltaFound = true
			if m["delta"] != patchContent {
				t.Errorf("custom_tool_call_input.delta = %v, want %q", m["delta"], patchContent)
			}
		case "response.function_call_arguments.delta":
			funcDeltaFound = true
		}
	}
	if !customDeltaFound {
		t.Error("no response.custom_tool_call_input.delta emitted")
	}
	if funcDeltaFound {
		t.Error("response.function_call_arguments.delta emitted for custom_tool_call, should use custom_tool_call_input.delta")
	}

	// 3. 验证 output_item.done 的 item 使用 input 字段（不是 arguments）
	var doneItem map[string]any
	for _, m := range all {
		if m["type"] == "response.output_item.done" {
			doneItem = m["item"].(map[string]any)
			break
		}
	}
	if doneItem == nil {
		t.Fatal("no output_item.done emitted")
	}
	if doneItem["type"] != "custom_tool_call" {
		t.Errorf("done item type = %v, want custom_tool_call", doneItem["type"])
	}
	if doneItem["input"] != patchContent {
		t.Errorf("done item input = %v, want %q", doneItem["input"], patchContent)
	}
	if _, hasArgs := doneItem["arguments"]; hasArgs {
		t.Errorf("done item has arguments field, want only input for custom_tool_call")
	}

	// 4. 验证 response.completed 的 output 中 custom_tool_call 使用 input 字段
	var completed map[string]any
	for _, m := range all {
		if m["type"] == "response.completed" {
			completed = m
			break
		}
	}
	if completed == nil {
		t.Fatal("no response.completed emitted")
	}
	resp := completed["response"].(map[string]any)
	out, _ := resp["output"].([]any)
	if len(out) != 1 {
		t.Fatalf("completed output length = %d, want 1", len(out))
	}
	finalItem := out[0].(map[string]any)
	if finalItem["type"] != "custom_tool_call" {
		t.Errorf("completed output[0].type = %v, want custom_tool_call", finalItem["type"])
	}
	if finalItem["input"] != patchContent {
		t.Errorf("completed output[0].input = %v, want %q", finalItem["input"], patchContent)
	}
	if _, hasArgs := finalItem["arguments"]; hasArgs {
		t.Errorf("completed output[0] has arguments field, want only input for custom_tool_call")
	}
}

// TestResponsesToChat_CustomToolCallOutput 验证 custom_tool_call_output item 被正确
// 转换为 tool 结果消息，而不是落入 default 分支产生 {"role":"user","content":null}。
// 复现 server.log 中观察到的 400 错误场景：Codex 发送 custom_tool_call +
// custom_tool_call_output，后者若无专门 case 会因无 role/content 被误转成空 user 消息。
func TestResponsesToChat_CustomToolCallOutput(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "GLM-5.2",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"应用补丁"}]},
			{"type":"custom_tool_call","id":"fc_1","call_id":"chatcmpl-tool-1","name":"apply_patch","input":"*** Begin Patch\n*** End Patch\n","status":"completed"},
			{"type":"custom_tool_call_output","id":"ctco_1","call_id":"chatcmpl-tool-1","output":"apply_patch verification failed: invalid hunk"}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	// canonical 层：不应有空 content 的 user 消息。
	for i, m := range cr.Messages {
		if m.Role == "user" && len(m.Content) == 0 {
			t.Errorf("messages[%d] is empty-content user message (content:null bug)", i)
		}
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	// 不应出现 content:null 的消息。
	for i, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "user" {
			if c, ok := mm["content"]; !ok || c == nil {
				t.Errorf("messages[%d] user content is null/missing: %+v", i, mm)
			}
		}
	}
	// 应有一条 tool 消息携带 custom_tool_call_output 的结果。
	var toolMsg map[string]any
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "tool" {
			toolMsg = mm
			break
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message found for custom_tool_call_output")
	}
	content, _ := toolMsg["content"].(string)
	if !strings.Contains(content, "apply_patch verification failed") {
		t.Errorf("tool content = %q, want custom_tool_call_output text", content)
	}
	if toolMsg["tool_call_id"] != "chatcmpl-tool-1" {
		t.Errorf("tool_call_id = %v, want chatcmpl-tool-1", toolMsg["tool_call_id"])
	}
}

// TestResponsesToChat_EmptyContentUserFiltered 验证 default 分支的防护：
// 空 content 的 user 消息 item 应被过滤，不进入 messages。
func TestResponsesToChat_EmptyContentUserFiltered(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "GLM-5.2",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"你好"}]},
			{"role":"user","content":null}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	for i, m := range cr.Messages {
		if m.Role == "user" && len(m.Content) == 0 {
			t.Errorf("messages[%d] is empty-content user message, should be filtered", i)
		}
	}
}

func TestResponsesToChat_ToolMessageMissingToolCallID(t *testing.T) {
	rc := &ResponsesConverter{}
	// 模拟 Codex 发送的内嵌 Chat 风格 tool 消息，缺少 tool_call_id。
	body := `{
		"model": "GLM-5.2",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"查看图片"}]},
			{"role":"assistant","tool_calls":[{"id":"fc_abc","type":"function","function":{"name":"view_image","arguments":"{\"path\":\"test.png\"}"}}]},
			{"role":"tool","content":"unsupported call: "}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	var toolMsg *public.CanonicalMessage
	for i := range cr.Messages {
		if cr.Messages[i].Role == "tool" {
			toolMsg = &cr.Messages[i]
			break
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message found in canonical")
	}
	if toolMsg.ToolCallID != "fc_abc" || len(toolMsg.Content) != 1 || toolMsg.Content[0].ID != "fc_abc" {
		t.Errorf("missing unique call association before route selection: %+v", toolMsg)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, string(chatBody))
	}

	msgs := obj["messages"].([]any)
	// Chat 请求应沿用解析阶段补齐的调用 ID。
	var chatToolMsg map[string]any
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "tool" {
			chatToolMsg = mm
			break
		}
	}
	if chatToolMsg == nil {
		t.Fatal("no tool message in chat request")
	}
	tcid, ok := chatToolMsg["tool_call_id"]
	if !ok || tcid == "" {
		t.Errorf("tool_call_id missing or empty in chat request: %+v", chatToolMsg)
	}
	if tcid != "fc_abc" {
		t.Errorf("tool_call_id = %v, want fc_abc (from preceding assistant)", tcid)
	}
}

func TestResponsesToChat_AmbiguousToolResults(t *testing.T) {
	const body = `{"model":"M","input":[
		{"type":"function_call","name":"lookup","call_id":"a"},
		{"type":"function_call","name":"lookup","call_id":"b"},
		{"type":"function_call_output","output":"one"},
		{"type":"function_call_output","output":"two"}]}`
	cr, err := (&ResponsesConverter{}).ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(cr.Messages) != 3 || cr.Messages[1].ToolCallID != "" || cr.Messages[2].ToolCallID != "" {
		t.Fatalf("guessed ambiguous result IDs: %+v", cr.Messages)
	}
	if raw, err := (&OpenAIConverter{}).BuildUpstreamRequest(cr); err == nil {
		t.Fatalf("Chat serialization guessed associations: %s", raw)
	}
}

// assertAssistantToolContent 检查 Chat 请求 JSON 中所有 assistant / tool 消息都带
// string 类型的 content 字段。这是下游严格 Pydantic 校验（vLLM union 类型）的硬
// 要求：content 缺失或为 null 会被直接 400。
func assertAssistantToolContent(t *testing.T, chatBody []byte) {
	t.Helper()
	var obj struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("chat body is invalid JSON: %v\nbody=%s", err, chatBody)
	}
	for i, m := range obj.Messages {
		var role string
		_ = json.Unmarshal(m["role"], &role)
		if role != "assistant" && role != "tool" {
			continue
		}
		c, ok := m["content"]
		if !ok {
			t.Fatalf("messages[%d] role=%s missing content (downstream 400 risk); body=%s", i, role, chatBody)
		}
		if strings.TrimSpace(string(c)) == "null" {
			t.Fatalf("messages[%d] role=%s content is null (downstream 400 risk); body=%s", i, role, chatBody)
		}
		var s string
		if err := json.Unmarshal(c, &s); err != nil {
			t.Fatalf("messages[%d] role=%s content is not a string: %v", i, role, err)
		}
	}
}

// TestResponsesToChat_ToolOutputVariants 覆盖 function_call_output 的 output 为
// null / 缺失 / 空字符串 / 无法识别的对象或数组等情形，验证：
//  1. 最终 Chat 请求里 tool 消息始终带 string content（下游 Pydantic 校验的硬要求）；
//  2. 无法识别的 output 被转成文本透传，而不是被丢弃。
//
// 回归背景：Codex CLI 经 /v1/responses 请求 direct backend 时，下游返回
//
//	400 body.messages.485.ChatCompletionToolMessageParam.content: Field required
//
// 并被展开成"144 validation errors"（同一条畸形消息在 developer/system/user/
// assistant/tool 各 union 分支上逐个报错）。根因就是这类 output 转换出的空 content
// tool 消息被 go-openai 的 omitempty 把 content 字段整个丢弃。
func TestResponsesToChat_ToolOutputVariants(t *testing.T) {
	cases := []struct {
		name     string
		output   string // JSON 片段（含前导逗号）；空串表示不带 output 字段
		wantText string // 期望 tool content 包含的文本；"" 表示期望空字符串
	}{
		{name: "null", output: `,"output":null`},
		{name: "missing", output: ``},
		{name: "empty_string", output: `,"output":""`},
		{name: "blank_string", output: `,"output":"   "`, wantText: "   "},
		{name: "unknown_object", output: `,"output":{"status":"ok","count":2}`, wantText: `{"status":"ok","count":2}`},
		{name: "unknown_part", output: `,"output":[{"type":"unknown_part","foo":"bar"}]`, wantText: `[{"type":"unknown_part","foo":"bar"}]`},
		{name: "plain_string", output: `,"output":"all good"`, wantText: "all good"},
		{name: "content_parts", output: `,"output":[{"type":"output_text","text":"hello"}]`, wantText: "hello"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{
				"model": "GLM-5.3-Flash",
				"input": [
					{"role":"user","content":[{"type":"input_text","text":"run"}]},
					{"type":"function_call","call_id":"call_1","name":"exec_command","arguments":"{}"},
					{"type":"function_call_output","call_id":"call_1"` + tc.output + `}
				]
			}`
			rc := &ResponsesConverter{}
			cr, err := rc.ParseRequest([]byte(body))
			if err != nil {
				t.Fatalf("ParseRequest error: %v", err)
			}
			// canonical 层：tool 消息的 content 不能是空切片（否则下游必然缺 content）。
			for i, m := range cr.Messages {
				if m.Role == "tool" && len(m.Content) == 0 {
					t.Fatalf("canonical messages[%d] tool has empty content slice", i)
				}
			}

			oc := &OpenAIConverter{}
			chatBody, err := oc.BuildUpstreamRequest(cr)
			if err != nil {
				t.Fatalf("BuildUpstreamRequest error: %v", err)
			}
			assertAssistantToolContent(t, chatBody)

			var obj struct {
				Messages []map[string]any `json:"messages"`
			}
			if err := json.Unmarshal(chatBody, &obj); err != nil {
				t.Fatalf("unmarshal chat body: %v", err)
			}
			var toolMsgs []map[string]any
			for _, m := range obj.Messages {
				if m["role"] == "tool" {
					toolMsgs = append(toolMsgs, m)
				}
			}
			if len(toolMsgs) != 1 {
				t.Fatalf("want exactly 1 tool message, got %d; body=%s", len(toolMsgs), chatBody)
			}
			got, _ := toolMsgs[0]["content"].(string)
			if tc.wantText == "" {
				if got != "" {
					t.Errorf("tool content = %q, want empty", got)
				}
			} else if !strings.Contains(got, tc.wantText) {
				t.Errorf("tool content = %q, want to contain %q", got, tc.wantText)
			}
			if toolMsgs[0]["tool_call_id"] != "call_1" {
				t.Errorf("tool_call_id = %v, want call_1", toolMsgs[0]["tool_call_id"])
			}
		})
	}
}

// TestResponsesToChat_FunctionCallOutputMissingCallID 验证 function_call_output
// 缺少 call_id 时，能关联到前面 assistant 工具调用（而不是用 item 自身的 id
// 冒充 call_id，造成工具调用与结果的错配）。
func TestResponsesToChat_FunctionCallOutputMissingCallID(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "GLM-5.3-Flash",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"run"}]},
			{"type":"function_call","call_id":"call_xyz","name":"exec_command","arguments":"{}"},
			{"type":"function_call_output","id":"fco_1","output":"done"}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	var toolMsg *public.CanonicalMessage
	for i := range cr.Messages {
		if cr.Messages[i].Role == "tool" {
			toolMsg = &cr.Messages[i]
			break
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message found in canonical")
	}
	if toolMsg.ToolCallID != "call_xyz" {
		t.Errorf("canonical ToolCallID = %q, want call_xyz (from preceding assistant tool call)", toolMsg.ToolCallID)
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	assertAssistantToolContent(t, chatBody)

	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("unmarshal chat body: %v", err)
	}
	for _, m := range obj.Messages {
		if m["role"] != "tool" {
			continue
		}
		if m["tool_call_id"] != "call_xyz" {
			t.Errorf("chat tool_call_id = %v, want call_xyz", m["tool_call_id"])
		}
		if c, _ := m["content"].(string); c != "done" {
			t.Errorf("chat tool content = %q, want done", c)
		}
	}
}

// TestResponsesToChat_ChatStyleToolNullContent 验证内嵌 Chat 风格的 tool 消息
// content 为 null 时，不会产出没有 content 的 tool 消息。
func TestResponsesToChat_ChatStyleToolNullContent(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "GLM-5.3-Flash",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"run"}]},
			{"role":"assistant","tool_calls":[{"id":"fc_1","type":"function","function":{"name":"exec_command","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"fc_1","content":null}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	for i, m := range cr.Messages {
		if m.Role == "tool" && len(m.Content) == 0 {
			t.Fatalf("canonical messages[%d] tool has empty content slice", i)
		}
	}

	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	assertAssistantToolContent(t, chatBody)

	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(chatBody, &obj); err != nil {
		t.Fatalf("unmarshal chat body: %v", err)
	}
	found := false
	for _, m := range obj.Messages {
		if m["role"] != "tool" {
			continue
		}
		found = true
		if c, ok := m["content"].(string); !ok || c != "" {
			t.Errorf("chat tool content = %v, want empty string", m["content"])
		}
		if m["tool_call_id"] != "fc_1" {
			t.Errorf("chat tool_call_id = %v, want fc_1", m["tool_call_id"])
		}
	}
	if !found {
		t.Fatal("no tool message in chat request")
	}
}

// TestResponsesToChat_WebSearchCallEmptyOutput 验证 web_search_call /
// custom_tool_call 自带空 output 时同样不会产出无 content 的 tool 消息。
func TestResponsesToChat_WebSearchCallEmptyOutput(t *testing.T) {
	rc := &ResponsesConverter{}
	body := `{
		"model": "GLM-5.3-Flash",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"搜索"}]},
			{"type":"web_search_call","id":"ws_1","call_id":"ws_call_1","status":"completed","action":{"type":"search","query":"golang"},"output":[{"type":"unknown_result"}]}
		]
	}`
	cr, err := rc.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}
	oc := &OpenAIConverter{}
	chatBody, err := oc.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	assertAssistantToolContent(t, chatBody)
}

// TestResponsesConverter_NonFunctionToolsUpstream 验证非 function 工具
// （web_search/tool_search）在 Responses 上游请求中保留原始 JSON 透传，
// 而不是被强制转成 function 类型（这是 Codex WebSearch 续接失败的关键修复）。
func TestResponsesConverter_NonFunctionToolsUpstream(t *testing.T) {
	c := &ResponsesConverter{}
	body := `{
		"model": "GLM-5.3-Flash",
		"input": [{"role":"user","content":"hi"}],
		"tools": [
			{"type":"function","name":"exec_command","description":"run","parameters":{"type":"object"}},
			{"type":"web_search","search_context_size":"high"},
			{"type":"tool_search","max_results":5}
		]
	}`
	cr, err := c.ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	out, err := c.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}

	var obj struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("invalid JSON: %v\nbody=%s", err, string(out))
	}
	if len(obj.Tools) != 3 {
		t.Fatalf("len(tools) = %d, want 3", len(obj.Tools))
	}

	// function 工具：正常 function 结构
	var fn struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(obj.Tools[0], &fn); err != nil {
		t.Fatal(err)
	}
	if fn.Type != "function" || fn.Name != "exec_command" {
		t.Errorf("tools[0] = %s, want function exec_command", string(obj.Tools[0]))
	}

	// web_search：保留原始 JSON（type=web_search + search_context_size）
	var ws struct {
		Type              string `json:"type"`
		SearchContextSize string `json:"search_context_size"`
	}
	if err := json.Unmarshal(obj.Tools[1], &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Type != "web_search" {
		t.Errorf("tools[1] type = %q, want web_search (was forced to function)", ws.Type)
	}
	if ws.SearchContextSize != "high" {
		t.Errorf("tools[1] search_context_size = %q, want high (raw JSON lost)", ws.SearchContextSize)
	}

	// tool_search：保留原始 JSON（type=tool_search + max_results）
	var ts struct {
		Type       string `json:"type"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal(obj.Tools[2], &ts); err != nil {
		t.Fatal(err)
	}
	if ts.Type != "tool_search" {
		t.Errorf("tools[2] type = %q, want tool_search (was forced to function)", ts.Type)
	}
	if ts.MaxResults != 5 {
		t.Errorf("tools[2] max_results = %d, want 5 (raw JSON lost)", ts.MaxResults)
	}
}
