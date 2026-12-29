package format

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"star-fire/pkg/public"
)

// 本测试文件依据 docs/multi-format-api-design.md 3.5 节黄金样本编写。

const goldenRequestAnthropic = `{
  "model": "claude-3-5-sonnet",
  "max_tokens": 1024,
  "system": "你是天气预报助手",
  "messages": [
    { "role": "user", "content": [ { "type": "text", "text": "北京今天天气怎么样？" } ] },
    {
      "role": "assistant",
      "content": [ { "type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": { "city": "北京" } } ]
    },
    {
      "role": "user",
      "content": [ { "type": "tool_result", "tool_use_id": "toolu_1", "content": "北京今天晴，气温 25°C" } ]
    }
  ],
  "tools": [
    {
      "name": "get_weather",
      "description": "获取指定城市的天气",
      "input_schema": { "type": "object", "properties": { "city": { "type": "string" } }, "required": ["city"] }
    }
  ]
}`

const goldenResponseAnthropic = `{
  "id": "msg_123",
  "model": "claude-3-5-sonnet",
  "type": "message",
  "role": "assistant",
  "content": [ { "type": "text", "text": "北京今天晴，气温 25°C。" } ],
  "stop_reason": "end_turn",
  "usage": { "input_tokens": 120, "output_tokens": 15, "cache_read_input_tokens": 40 }
}`

func TestAnthropicConverter_ParseRequest(t *testing.T) {
	c := &AnthropicConverter{}
	got, err := c.ParseRequest([]byte(goldenRequestAnthropic))
	if err != nil {
		t.Fatalf("ParseRequest error: %v", err)
	}

	if got.Model != "claude-3-5-sonnet" {
		t.Errorf("Model = %q, want claude-3-5-sonnet", got.Model)
	}
	if got.MaxTokens == nil || *got.MaxTokens != 1024 {
		t.Errorf("MaxTokens = %v, want 1024", got.MaxTokens)
	}

	// system 提取（顶层 string → 单 text block）
	if len(got.System) != 1 || got.System[0].Type != "text" || got.System[0].Text != "你是天气预报助手" {
		t.Errorf("System = %+v, want single text block", got.System)
	}

	if len(got.Messages) != 3 {
		t.Fatalf("len(Messages) = %d, want 3", len(got.Messages))
	}

	// user 文本
	user := got.Messages[0]
	if user.Role != "user" || len(user.Content) != 1 || user.Content[0].Type != "text" || user.Content[0].Text != "北京今天天气怎么样？" {
		t.Errorf("user message = %+v", user)
	}

	// assistant tool_use
	assistant := got.Messages[1]
	if assistant.Role != "assistant" {
		t.Fatalf("assistant.Role = %q", assistant.Role)
	}
	if len(assistant.ToolCalls) != 1 {
		t.Fatalf("len(assistant.ToolCalls) = %d, want 1", len(assistant.ToolCalls))
	}
	if assistant.ToolCalls[0].ID != "toolu_1" || assistant.ToolCalls[0].Name != "get_weather" {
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

	// tool_result → role=tool
	tool := got.Messages[2]
	if tool.Role != "tool" || tool.ToolCallID != "toolu_1" {
		t.Fatalf("tool message = %+v", tool)
	}
	if len(tool.Content) != 1 || tool.Content[0].Type != "tool_result" || tool.Content[0].ID != "toolu_1" {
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

func TestAnthropicConverter_ParseRequest_MissingModel(t *testing.T) {
	c := &AnthropicConverter{}
	_, err := c.ParseRequest([]byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err == nil {
		t.Fatal("expected error for missing model")
	}
}

func TestAnthropicConverter_ParseRequest_MissingMessages(t *testing.T) {
	c := &AnthropicConverter{}
	_, err := c.ParseRequest([]byte(`{"model":"claude-3-5-sonnet"}`))
	if err == nil {
		t.Fatal("expected error for missing messages")
	}
}

func TestAnthropicConverter_MaxTokensDefault(t *testing.T) {
	c := &AnthropicConverter{}
	// Canonical 无 MaxTokens → Build 时自动补 4096。
	cr := &public.CanonicalRequest{
		Model:    "claude-3-5-sonnet",
		Messages: []public.CanonicalMessage{{Role: "user", Content: []public.CanonicalContent{{Type: "text", Text: "hi"}}}},
	}
	out, err := c.BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatalf("BuildUpstreamRequest error: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if v, ok := m["max_tokens"].(float64); !ok || int(v) != 4096 {
		t.Errorf("max_tokens = %v, want 4096", m["max_tokens"])
	}
}

func TestAnthropicConverter_ToolCallsWithoutContent(t *testing.T) {
	cr := &public.CanonicalRequest{Model: "M", Messages: []public.CanonicalMessage{{
		Role: "assistant",
		ToolCalls: []public.CanonicalToolCall{
			{ID: "f", Name: "lookup", Arguments: marshalString(`{"id":42}`)},
			{ID: "c", Name: "edit", ToolType: "custom", Arguments: marshalString(`{"input":"literal"}`)},
		},
	}}}
	body, err := (&AnthropicConverter{}).BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Messages []struct{ Content []anthropicContentBlock }
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) != 1 || len(req.Messages[0].Content) != 2 {
		t.Fatalf("missing tool calls: %s, %v", body, err)
	}
	blocks := req.Messages[0].Content
	if blocks[0].ID != "f" || string(blocks[0].Input) != `{"id":42}` || blocks[1].ID != "c" || string(blocks[1].Input) != `{"input":"{\"input\":\"literal\"}"}` {
		t.Errorf("incorrect tool inputs: %s", body)
	}
}

func TestAnthropicConverter_RequestRoundTrip(t *testing.T) {
	c := &AnthropicConverter{}
	got1, err := c.ParseRequest([]byte(goldenRequestAnthropic))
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
		t.Errorf("System round-trip mismatch: %+v vs %+v", got2.System, got1.System)
	}
	if len(got2.Messages) != len(got1.Messages) {
		t.Fatalf("Messages length round-trip: %d vs %d", len(got2.Messages), len(got1.Messages))
	}
	// 工具调用参数在 Arguments（字符串）与 Input（对象）之间互转后应保持一致。
	assistant1 := got1.Messages[1]
	assistant2 := got2.Messages[1]
	if rawToString(assistant2.ToolCalls[0].Arguments) != rawToString(assistant1.ToolCalls[0].Arguments) {
		t.Errorf("arguments round-trip: %q vs %q", rawToString(assistant2.ToolCalls[0].Arguments), rawToString(assistant1.ToolCalls[0].Arguments))
	}
}

func TestAnthropicConverter_ParseUpstreamResponse(t *testing.T) {
	c := &AnthropicConverter{}
	got, err := c.ParseUpstreamResponse([]byte(goldenResponseAnthropic))
	if err != nil {
		t.Fatalf("ParseUpstreamResponse error: %v", err)
	}

	if got.ID != "msg_123" {
		t.Errorf("ID = %q, want msg_123", got.ID)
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

func TestUpstreamFunctionArguments(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{`{"n":1}`, `{"n":1}`}, {`{}`, `{}`}, {``, `{}`},
		{`{"n":`, ``}, {`null`, ``}, {`[]`, ``}, {`"{}"`, ``}, {`42`, ``},
	} {
		arg := string(marshalString(tc.args))
		for conv, data := range map[Converter]string{
			&OpenAIConverter{}:    `{"choices":[{"message":{"tool_calls":[{"id":"c","function":{"name":"f","arguments":` + arg + `}}]}}]}`,
			&ResponsesConverter{}: `{"status":"completed","output":[{"type":"function_call","call_id":"c","name":"f","arguments":` + arg + `}]}`,
			&AnthropicConverter{}: `{"content":[{"type":"tool_use","id":"c","name":"f","input":` + firstNonEmpty(tc.args, "{}") + `}]}`,
		} {
			if !json.Valid([]byte(data)) {
				continue // Anthropic input is a native JSON value, not a string containing JSON.
			}
			resp, err := conv.ParseUpstreamResponse([]byte(data))
			if err != nil || len(resp.Content) != 1 || string(resp.Content[0].Input) != tc.want {
				t.Errorf("%T: arguments %q: response=%+v err=%v, want input %q", conv, tc.args, resp, err, tc.want)
			}
		}
	}
}

func TestAnthropicConverter_ResponseRoundTrip(t *testing.T) {
	c := &AnthropicConverter{}
	got1, err := c.ParseUpstreamResponse([]byte(goldenResponseAnthropic))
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
	if got2.Model != "claude-3-5-sonnet" {
		t.Errorf("lost model on round trip: %s", out)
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

func TestAnthropicTranslatedUsage(t *testing.T) {
	conv := &AnthropicConverter{}
	for _, tc := range []struct {
		name                      string
		reads, created, wantInput int
		missing                   bool
	}{
		{"cached", 60, 0, 40, false},
		{"all cached", 100, 0, 0, false},
		{"created", 0, 30, 70, true},
		{"mixed", 60, 30, 10, false},
		{"unmeasured", 0, 0, 100, true},
		{"measured zero", 0, 0, 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := public.CanonicalUsage{InputTokens: 100, OutputTokens: 1, TotalTokens: 101, CachedTokens: tc.reads, CacheCreationTokens: tc.created, CacheReadMissing: tc.missing}
			body, err := conv.BuildResponse(&public.CanonicalResponse{Usage: u})
			if err != nil {
				t.Fatal(err)
			}
			var resp anthropicResponse
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatal(err)
			}
			got := resp.Usage
			if got.InputTokens != tc.wantInput || got.OutputTokens != 1 || got.CacheCreationInputTokens != tc.created ||
				(got.CacheReadInputTokens == nil) != tc.missing || got.CacheReadInputTokens != nil && *got.CacheReadInputTokens != tc.reads {
				t.Fatalf("wrong Messages usage: %s", body)
			}
			parsed, err := conv.ParseUpstreamResponse(body)
			if err != nil {
				t.Fatal(err)
			}
			rebuilt, err := conv.BuildResponse(parsed)
			if err != nil || !bytes.Equal(rebuilt, body) {
				t.Fatalf("unstable Messages usage: %s -> %s, err=%v", body, rebuilt, err)
			}
		})
	}
}

func TestAnthropicTranslatedStreamUsage(t *testing.T) {
	conv := &AnthropicConverter{}
	u := &public.CanonicalUsage{InputTokens: 100, OutputTokens: 1, TotalTokens: 101, CachedTokens: 60}
	done := &public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: "stop", Usage: u}
	check := func(data []byte, wantType string, known bool) {
		t.Helper()
		var frame struct {
			Type    string
			Message struct{ Usage anthropicUsage }
			Usage   anthropicUsage
		}
		if err := json.Unmarshal(data, &frame); err != nil || frame.Type != wantType {
			t.Fatalf("expected %s, got %s (%v)", wantType, data, err)
		}
		got := frame.Usage
		if wantType == "message_start" {
			got = frame.Message.Usage
		}
		if known {
			if got.InputTokens != 40 || got.OutputTokens != 1 || got.CacheCreationInputTokens != 0 || got.CacheReadInputTokens == nil || *got.CacheReadInputTokens != 60 {
				t.Errorf("wrong cumulative usage: %s", data)
			}
		} else if got.CacheReadInputTokens != nil {
			t.Errorf("invented cache measurement: %s", data)
		}
	}
	for _, early := range []bool{false, true} {
		writer := conv.NewUserStreamWriter()
		text := &public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "hello"}
		if early {
			text.Usage = u
		}
		start, err := writer.Write(text)
		if err != nil || len(start) != 3 || !bytes.Contains(start[2], []byte(`"hello"`)) {
			t.Fatalf("text not streamed immediately: %s, %v", start, err)
		}
		check(start[0], "message_start", early)
		end, err := writer.Write(done)
		if err != nil || len(end) != 3 {
			t.Fatalf("unexpected terminal frames: %s, %v", end, err)
		}
		check(end[0], "content_block_stop", false)
		check(end[1], "message_delta", true)
		check(end[2], "message_stop", false)
		if more, err := writer.Flush(); err != nil || len(more) != 0 {
			t.Fatalf("duplicate terminal frames: %s, %v", more, err)
		}
	}
	data, err := conv.BuildUserStreamEvent(done)
	if err != nil {
		t.Fatal(err)
	}
	check(data, "message_delta", true)
}

func TestAnthropicCumulativeUsage(t *testing.T) {
	const full = `{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":1}`
	conv := &AnthropicConverter{}
	for _, tc := range []struct{ name, start, delta, want string }{
		{"output only", full, `{"output_tokens":2}`, `{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":2}`},
		{"late usage", `{"input_tokens":0,"output_tokens":0}`, full, full},
		{"absent start", `null`, full, full},
		{"explicit zero", full, `{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}`, `{"cache_read_input_tokens":0,"output_tokens":1}`},
		{"missing reads", `{"input_tokens":10}`, `{"cache_creation_input_tokens":5,"output_tokens":2}`, `{"input_tokens":10,"cache_creation_input_tokens":5,"output_tokens":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := feedAll(t, conv.NewStreamAccumulator(), []string{
				`{"type":"message_start","message":{"usage":` + tc.start + `}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + tc.delta + `}`,
				`{"type":"message_stop"}`,
			})
			want, err := conv.ParseUpstreamResponse([]byte(`{"usage":` + tc.want + `}`))
			if err != nil || len(events) != 1 || events[0].Usage == nil {
				t.Fatalf("missing final usage: %+v, %v", events, err)
			}
			if *events[0].Usage != want.Usage {
				t.Fatalf("stream usage %+v, want %+v", *events[0].Usage, want.Usage)
			}
		})
	}
}

// ---- 流式：文本（黄金样本 (3) ②）----

func TestAnthropicConverter_StreamText(t *testing.T) {
	acc := (&AnthropicConverter{}).NewStreamAccumulator()
	frames := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":120,"cache_read_input_tokens":40}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"北京"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"今天"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
		`{"type":"message_stop"}`,
	}
	events := feedAll(t, acc, frames)

	if len(events) != 3 {
		t.Fatalf("len(events) = %d, want 3", len(events))
	}
	assertTextDelta(t, events[0], "北京")
	assertTextDelta(t, events[1], "今天")
	if events[2].Type != public.StreamEventDone {
		t.Fatalf("events[2].Type = %q, want done", events[2].Type)
	}
	if events[2].FinishReason != "stop" {
		t.Errorf("FinishReason = %q, want stop", events[2].FinishReason)
	}
	u := events[2].Usage
	if u == nil || u.InputTokens != 120 || u.OutputTokens != 15 || u.TotalTokens != 135 || u.CachedTokens != 40 {
		t.Errorf("done usage = %+v, want 120/15/135/40", u)
	}
}

// ---- 流式：工具调用分片（黄金样本 (4) ②）----

func TestAnthropicConverter_StreamToolCall(t *testing.T) {
	acc := (&AnthropicConverter{}).NewStreamAccumulator()
	frames := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":80}}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"北京\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":12}}`,
		`{"type":"message_stop"}`,
	}
	events := feedAll(t, acc, frames)

	if len(events) != 4 {
		t.Fatalf("len(events) = %d, want 4", len(events))
	}

	// 首帧带 id/name，arguments 为空。
	if events[0].Type != public.StreamEventToolCallDelta || events[0].ToolCall == nil {
		t.Fatalf("events[0] = %+v, want tool_call_delta with id/name", events[0])
	}
	if events[0].ToolCall.ID != "toolu_1" || events[0].ToolCall.Name != "get_weather" {
		t.Errorf("first frame tool_call = %+v", events[0].ToolCall)
	}
	if rawToString(events[0].ToolCall.Arguments) != "" {
		t.Errorf("first frame arguments = %q, want empty", rawToString(events[0].ToolCall.Arguments))
	}

	// 后续帧保留完整身份（ID/名称/工具序号），便于按调用路由；Continuation 标记续帧。
	if events[1].ToolCall == nil || events[1].ToolCall.ID != "toolu_1" || events[1].ToolCall.Name != "get_weather" {
		t.Errorf("events[1].ToolCall = %+v, want full identity", events[1].ToolCall)
	}
	if !events[1].ToolCall.Continuation {
		t.Errorf("events[1].ToolCall.Continuation = false, want true")
	}
	if events[1].ToolCall.Index == nil || *events[1].ToolCall.Index != 0 {
		t.Errorf("events[1].ToolCall.Index = %v, want 0", events[1].ToolCall.Index)
	}
	if rawToString(events[1].ToolCall.Arguments) != `{"city":` {
		t.Errorf("events[1] arguments = %q", rawToString(events[1].ToolCall.Arguments))
	}
	if rawToString(events[2].ToolCall.Arguments) != `"北京"}` {
		t.Errorf("events[2] arguments = %q", rawToString(events[2].ToolCall.Arguments))
	}

	// 拼接分片后 arguments 完整。
	var sb []byte
	sb = append(sb, rawToString(events[1].ToolCall.Arguments)...)
	sb = append(sb, rawToString(events[2].ToolCall.Arguments)...)
	if string(sb) != `{"city":"北京"}` {
		t.Errorf("concatenated arguments = %q", string(sb))
	}

	if events[3].Type != public.StreamEventDone || events[3].FinishReason != "tool_calls" {
		t.Fatalf("events[3] = %+v, want done/tool_calls", events[3])
	}
}

func TestAnthropicStreamLifecycle(t *testing.T) {
	const (
		start = `{"type":"message_start","message":{}}`
		block = `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`
		text  = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`
		end   = `{"type":"content_block_stop","index":0}`
		stop  = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`
		done  = `{"type":"message_stop"}`
	)
	for name, frames := range map[string][]string{
		"no start":           {stop, done},
		"missing message":    {`{"type":"message_start"}`, stop, done},
		"duplicate start":    {start, start},
		"no block":           {start, text},
		"missing index":      {start, block, `{"type":"content_block_stop"}`},
		"negative index":     {start, `{"type":"content_block_start","index":-1,"content_block":{"type":"text"}}`},
		"duplicate block":    {start, block, block},
		"reused block":       {start, block, end, block},
		"wrong delta type":   {start, block, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`},
		"wrong index":        {start, block, `{"type":"content_block_stop","index":1}`},
		"delta after close":  {start, block, end, text},
		"already closed":     {start, block, end, end},
		"unclosed block":     {start, block, stop, done},
		"no reason":          {start, done},
		"blank reason":       {start, `{"type":"message_delta","delta":{"stop_reason":" "}}`, done},
		"block after reason": {start, stop, block},
		"repeated stop":      {start, stop, done, done},
	} {
		t.Run(name, func(t *testing.T) {
			acc := (&AnthropicConverter{}).NewStreamAccumulator()
			for _, frame := range frames {
				events, err := acc.Feed([]byte(frame))
				if err != nil && len(events) == 0 {
					return
				}
			}
			t.Fatal("accepted invalid lifecycle")
		})
	}
}

func TestAnthropicStreamToolInput(t *testing.T) {
	for _, tc := range []struct {
		name, tool, input, delta, stop, want, finish string
	}{
		{"empty object", "f", `{ }`, "", "tool_use", `{}`, "tool_calls"},
		{"initial object", "f", `{"a": 1}`, "", "tool_use", `{"a":1}`, "tool_calls"},
		{"placeholder", "f", `{}`, `{"a":1}`, "tool_use", `{"a":1}`, "tool_calls"},
		{"truncated", "f", `{}`, `{"a":`, "max_tokens", `{"a":`, "length"},
		{"filtered", "f", `{}`, `{`, "refusal", `{`, "content_filter"},
		{"freeform", "apply_patch", `{}`, "patch text", "tool_use", "patch text", "tool_calls"},
		{"invalid json", "f", `{}`, `{`, "tool_use", "", ""},
		{"non-object", "f", `{}`, `[]`, "tool_use", "", ""},
		{"invalid initial", "f", `"{}"`, "", "tool_use", "", ""},
		{"conflicting input", "f", `{"a":1}`, `{"a":2}`, "tool_use", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := (&AnthropicConverter{}).NewStreamAccumulator()
			frames := []string{
				`{"type":"message_start","message":{}}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call","name":"` + tc.tool + `","input":` + tc.input + `}}`,
			}
			if tc.delta != "" {
				frames = append(frames, `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":`+string(marshalString(tc.delta))+`}}`)
			}
			frames = append(frames, `{"type":"content_block_stop","index":2}`, `{"type":"message_delta","delta":{"stop_reason":"`+tc.stop+`"}}`, `{"type":"message_stop"}`)
			var args, finish string
			for _, frame := range frames {
				events, err := acc.Feed([]byte(frame))
				if err != nil {
					if tc.finish == "" && len(events) == 0 {
						return
					}
					t.Fatalf("Feed(%s): %v", frame, err)
				}
				for _, ev := range events {
					if call := ev.ToolCall; call != nil {
						if call.ID != "call" || call.Name != tc.tool || call.Index == nil || *call.Index != 0 || tc.tool == "apply_patch" && call.ToolType != "custom" {
							t.Fatalf("wrong tool identity: %+v", call)
						}
						args += rawToString(call.Arguments)
					}
					if ev.Type == public.StreamEventDone {
						finish = ev.FinishReason
					}
				}
			}
			if tc.finish == "" || args != tc.want || finish != tc.finish {
				t.Fatalf("args=%q finish=%q, want %q / %q", args, finish, tc.want, tc.finish)
			}
		})
	}
}

func TestAnthropicConverter_StreamError(t *testing.T) {
	acc := (&AnthropicConverter{}).NewStreamAccumulator()
	events := feedAll(t, acc, []string{`{"type":"error","error":{"type":"overloaded_error","message":"模型负载过高，请重试"}}`})
	if len(events) != 1 || events[0].Type != public.StreamEventError {
		t.Fatalf("events = %+v, want single error event", events)
	}
	if events[0].Text != "模型负载过高，请重试" {
		t.Errorf("error text = %q", events[0].Text)
	}
}

// ---- 状态机隔离 ----

func TestAnthropicConverter_StreamIsolation(t *testing.T) {
	acc1 := (&AnthropicConverter{}).NewStreamAccumulator()
	acc2 := (&AnthropicConverter{}).NewStreamAccumulator()

	// 两路流交错喂入，互不串扰。
	feedNoErr(t, acc1, `{"type":"message_start","message":{"usage":{"input_tokens":100}}}`)
	feedNoErr(t, acc2, `{"type":"message_start","message":{"usage":{"input_tokens":200}}}`)
	for _, acc := range []StreamAccumulator{acc1, acc2} {
		feedNoErr(t, acc, `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`)
	}
	feedNoErr(t, acc1, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"A"}}`)
	feedNoErr(t, acc2, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"B"}}`)

	for i, acc := range []StreamAccumulator{acc1, acc2} {
		events := feedAll(t, acc, []string{
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`,
		})
		if len(events) != 1 || events[0].Usage == nil || events[0].Usage.InputTokens != 100*(i+1) {
			t.Errorf("acc%d: wrong terminal usage: %+v", i+1, events)
		}
	}
}

// ---- 多模态（黄金样本 (6) ②）----

func TestAnthropicConverter_Multimodal(t *testing.T) {
	c := &AnthropicConverter{}
	const img = `{
  "model": "claude-3-5-sonnet",
  "max_tokens": 1024,
  "messages": [
    {
      "role": "user",
      "content": [
        { "type": "text", "text": "这张图里有什么？" },
        {
          "type": "image",
          "source": { "type": "base64", "media_type": "image/png", "data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==" }
        }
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

// ---- thinking（黄金样本 (7) ②）----

func TestAnthropicConverter_Thinking(t *testing.T) {
	c := &AnthropicConverter{}
	const resp = `{
  "id": "msg_456",
  "content": [
    { "type": "thinking", "thinking": "先计算 1+1，得到 2", "signature": "EjY9..." },
    { "type": "text", "text": "答案是 2" }
  ],
  "stop_reason": "end_turn",
  "usage": { "input_tokens": 10, "output_tokens": 30 }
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
	if rawToString(got.Content[0].Extra["signature"]) != "EjY9..." {
		t.Errorf("signature = %q", rawToString(got.Content[0].Extra["signature"]))
	}
	if got.Content[1].Type != "text" || got.Content[1].Text != "答案是 2" {
		t.Errorf("text block = %+v", got.Content[1])
	}
}

func TestAnthropicMixedToolResultOrder(t *testing.T) {
	const request = `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[
		{"type":"text","text":"before"},
		{"type":"tool_result","tool_use_id":"call_a","is_error":true,"content":"A"},
		{"type":"text","text":"between"},
		{"type":"tool_result","tool_use_id":"call_b","content":[{"type":"text","text":"B"}]},
		{"type":"text","text":"continue"}]}]}`
	cr, err := (&AnthropicConverter{}).ParseRequest([]byte(request))
	if err != nil {
		t.Fatal(err)
	}
	if len(cr.Messages) != 5 {
		t.Fatalf("got %d messages, want 5 ordered segments: %+v", len(cr.Messages), cr.Messages)
	}
	if !cr.Messages[1].Content[0].IsError {
		t.Fatal("lost tool_result.is_error")
	}
	// Exercise the actual payload that a Chat upstream receives.
	raw, err := (&OpenAIConverter{}).BuildUpstreamRequest(cr)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (&OpenAIConverter{}).ParseRequest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 5 {
		t.Fatalf("wrong Chat message count: %s", raw)
	}
	for i, want := range []struct{ role, id, text string }{
		{"user", "", "before"}, {"tool", "call_a", "A"}, {"user", "", "between"}, {"tool", "call_b", "B"}, {"user", "", "continue"},
	} {
		m := got.Messages[i]
		blocks := m.Content
		if m.Role == "tool" && len(blocks) == 1 {
			blocks = blocks[0].Content
		}
		if m.Role != want.role || m.ToolCallID != want.id || blocksToText(blocks) != want.text {
			t.Fatalf("message %d: %+v in %s", i, m, raw)
		}
	}
}

// ---- 辅助 ----

func feedAll(t *testing.T, acc StreamAccumulator, frames []string) []*public.CanonicalStreamEvent {
	t.Helper()
	var out []*public.CanonicalStreamEvent
	for _, f := range frames {
		evs := feedNoErr(t, acc, f)
		out = append(out, evs...)
	}
	if ev, err := acc.Flush(); err != nil {
		t.Fatalf("Flush error: %v", err)
	} else if ev != nil {
		out = append(out, ev)
	}
	return out
}

func feedNoErr(t *testing.T, acc StreamAccumulator, frame string) []*public.CanonicalStreamEvent {
	t.Helper()
	evs, err := acc.Feed([]byte(frame))
	if err != nil {
		t.Fatalf("Feed(%s) error: %v", frame, err)
	}
	return evs
}

func assertTextDelta(t *testing.T, ev *public.CanonicalStreamEvent, want string) {
	t.Helper()
	if ev.Type != public.StreamEventTextDelta {
		t.Fatalf("event type = %q, want text_delta", ev.Type)
	}
	if ev.Text != want {
		t.Errorf("text = %q, want %q", ev.Text, want)
	}
}

// ---- 停止序列启发式（finish_reason=stop + 空 content → stop_sequence）----

func TestAnthropicConverter_StopSequenceHeuristic_NonStream(t *testing.T) {
	c := &AnthropicConverter{}

	// 场景：请求带 stop_sequences，上游（推理模型）在思考阶段被截断，
	// 返回 finish_reason=stop 且无正文内容。
	emptyResp := &public.CanonicalResponse{
		ID:            "msg_empty",
		Content:       nil,
		FinishReason:  "stop",
		StopSequences: []string{"BBB"},
	}
	out, err := c.BuildResponse(emptyResp)
	if err != nil {
		t.Fatalf("BuildResponse error: %v", err)
	}
	var got struct {
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if got.StopReason != "stop_sequence" {
		t.Errorf("stop_reason = %q, want stop_sequence (stops requested + stop + empty content)", got.StopReason)
	}

	// 有文本内容时保持 end_turn（自然结束）。
	textResp := &public.CanonicalResponse{
		ID:            "msg_text",
		Content:       []public.CanonicalContent{{Type: "text", Text: "AAA BBB CCC"}},
		FinishReason:  "stop",
		StopSequences: []string{"BBB"},
	}
	out, err = c.BuildResponse(textResp)
	if err != nil {
		t.Fatalf("BuildResponse error: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if got.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn (has text content)", got.StopReason)
	}

	// 无 stop_sequences 时空内容仍为 end_turn（不误判）。
	noStopsResp := &public.CanonicalResponse{
		ID:           "msg_nostops",
		Content:      nil,
		FinishReason: "stop",
	}
	out, err = c.BuildResponse(noStopsResp)
	if err != nil {
		t.Fatalf("BuildResponse error: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if got.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn (no stop_sequences requested)", got.StopReason)
	}
}

func TestAnthropicConverter_StopSequenceHeuristic_Stream(t *testing.T) {
	// 流式：请求带 stop_sequences，全程无文本 delta，done 时 finish_reason=stop
	// → message_delta 的 stop_reason 应为 stop_sequence。
	w := (&AnthropicConverter{}).NewUserStreamWriter()
	w.(interface{ SetStopSequences([]string) }).SetStopSequences([]string{"BBB"})

	doneEvs, err := w.Write(&public.CanonicalStreamEvent{
		Type:         public.StreamEventDone,
		FinishReason: "stop",
		Usage:        &public.CanonicalUsage{InputTokens: 10, OutputTokens: 13, TotalTokens: 23},
	})
	if err != nil {
		t.Fatalf("writer Write error: %v", err)
	}
	joined := string(bytes.Join(doneEvs, []byte("\n")))
	if !strings.Contains(joined, `"stop_reason":"stop_sequence"`) {
		t.Errorf("stream done events missing stop_sequence stop_reason, got: %s", joined)
	}

	// 对照：有文本 delta 时保持 end_turn。
	w2 := (&AnthropicConverter{}).NewUserStreamWriter()
	w2.(interface{ SetStopSequences([]string) }).SetStopSequences([]string{"BBB"})
	if _, err := w2.Write(&public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "AAA BBB CCC"}); err != nil {
		t.Fatalf("writer Write error: %v", err)
	}
	doneEvs2, err := w2.Write(&public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: "stop"})
	if err != nil {
		t.Fatalf("writer Write error: %v", err)
	}
	joined2 := string(bytes.Join(doneEvs2, []byte("\n")))
	if strings.Contains(joined2, `"stop_reason":"stop_sequence"`) {
		t.Errorf("stream with text should keep end_turn, got: %s", joined2)
	}
	if !strings.Contains(joined2, `"stop_reason":"end_turn"`) {
		t.Errorf("stream with text should emit end_turn, got: %s", joined2)
	}
}

// ---- 空流收尾（修复 "stream ended without a stop reason"）----

// TestAnthropicConverter_FlushEmptyStream 覆盖：上游（OpenAI Chat）只发 [DONE]
// 而无任何 delta（空回复 / 仅思考无正文）时，Flush 必须合成完整的
// message_start → message_delta → message_stop 序列，否则 Anthropic SDK 会报
// "stream ended without a stop reason"。
func TestAnthropicConverter_FlushEmptyStream(t *testing.T) {
	w := (&AnthropicConverter{}).NewUserStreamWriter()
	w.(interface{ SetModel(string) }).SetModel("claude-3-5-sonnet")

	evs, err := w.Flush()
	if err != nil {
		t.Fatalf("Flush error: %v", err)
	}
	if len(evs) != 3 {
		t.Fatalf("len(evs) = %d, want 3 (message_start + message_delta + message_stop), got: %s", len(evs), bytes.Join(evs, []byte("\n")))
	}
	joined := string(bytes.Join(evs, []byte("\n")))
	if !strings.Contains(joined, `"type":"message_start"`) {
		t.Errorf("missing message_start, got: %s", joined)
	}
	if !strings.Contains(joined, `"type":"message_delta"`) {
		t.Errorf("missing message_delta, got: %s", joined)
	}
	if !strings.Contains(joined, `"stop_reason":"end_turn"`) {
		t.Errorf("missing stop_reason end_turn, got: %s", joined)
	}
	if !strings.Contains(joined, `"type":"message_stop"`) {
		t.Errorf("missing message_stop, got: %s", joined)
	}
}

// TestAnthropicConverter_DoneEmptyStream 覆盖：writer 直接收到 StreamEventDone
// 但从未收到任何 delta（空回复）时，Write 必须合成 message_start 再收尾。
func TestAnthropicConverter_DoneEmptyStream(t *testing.T) {
	w := (&AnthropicConverter{}).NewUserStreamWriter()

	evs, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: "stop"})
	if err != nil {
		t.Fatalf("Write error: %v", err)
	}
	joined := string(bytes.Join(evs, []byte("\n")))
	if !strings.Contains(joined, `"type":"message_start"`) {
		t.Errorf("missing message_start, got: %s", joined)
	}
	if !strings.Contains(joined, `"type":"message_delta"`) {
		t.Errorf("missing message_delta, got: %s", joined)
	}
	if !strings.Contains(joined, `"type":"message_stop"`) {
		t.Errorf("missing message_stop, got: %s", joined)
	}

	// 再次 Flush 不应重复收尾（finished 守卫）。
	evs2, err := w.Flush()
	if err != nil {
		t.Fatalf("second Flush error: %v", err)
	}
	if len(evs2) != 0 {
		t.Errorf("second Flush should emit nothing, got: %s", bytes.Join(evs2, []byte("\n")))
	}
}

// TestAnthropicConverter_FlushAfterText 覆盖：已有文本 delta 后 Flush 正常收尾，
// 且不重复 message_start。
func TestAnthropicConverter_FlushAfterText(t *testing.T) {
	w := (&AnthropicConverter{}).NewUserStreamWriter()
	if _, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: "你好"}); err != nil {
		t.Fatalf("Write error: %v", err)
	}
	evs, err := w.Flush()
	if err != nil {
		t.Fatalf("Flush error: %v", err)
	}
	joined := string(bytes.Join(evs, []byte("\n")))
	if strings.Count(joined, `"type":"message_start"`) != 0 {
		t.Errorf("Flush after text should not re-emit message_start, got: %s", joined)
	}
	if !strings.Contains(joined, `"type":"message_delta"`) || !strings.Contains(joined, `"type":"message_stop"`) {
		t.Errorf("missing termination events, got: %s", joined)
	}
}

// TestAnthropicConverter_ThinkingDelta 覆盖：思考增量被累积（供 ReasoningProvider
// 回传），且不输出 thinking block；随后 Flush 正常收尾。
func TestAnthropicConverter_ThinkingDelta(t *testing.T) {
	w := (&AnthropicConverter{}).NewUserStreamWriter()
	if _, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventThinkingDelta, Text: "先思考"}); err != nil {
		t.Fatalf("Write error: %v", err)
	}
	if _, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventThinkingDelta, Text: "再回答"}); err != nil {
		t.Fatalf("Write error: %v", err)
	}
	// 思考增量不应产生任何输出事件。
	rp, ok := w.(ReasoningProvider)
	if !ok {
		t.Fatalf("writer does not implement ReasoningProvider")
	}
	// 无工具调用时 reasoning 不落 map（与 responsesUserWriter 一致，仅按
	// tool_call_id 关联回传）。
	rm := rp.ReasoningMap()
	if len(rm) != 0 {
		t.Errorf("ReasoningMap() = %v, want empty (no tool calls)", rm)
	}

	// Flush 收尾（无正文 → 空流序列）。
	evs, err := w.Flush()
	if err != nil {
		t.Fatalf("Flush error: %v", err)
	}
	joined := string(bytes.Join(evs, []byte("\n")))
	if !strings.Contains(joined, `"type":"message_start"`) || !strings.Contains(joined, `"type":"message_stop"`) {
		t.Errorf("missing termination events, got: %s", joined)
	}
}

func TestAnthropicWriter_ToolFragmentIdentity(t *testing.T) {
	type toolBlock struct{ id, name, args string }
	zero := 0
	for _, tc := range []struct {
		name  string
		calls []public.CanonicalToolCall
		want  []toolBlock
	}{
		{
			name: "unindexed call before explicit zero",
			calls: []public.CanonicalToolCall{
				{ID: "call_a", Name: "first", Arguments: marshalString(`{"x":`)},
				{ID: "call_b", Name: "second", Index: &zero, Arguments: marshalString(`{"y":`)},
				{ID: "call_a", Arguments: marshalString(`1}`)},
				{Index: &zero, Arguments: marshalString(`2}`)},
			},
			want: []toolBlock{{"call_a", "first", `{"x":1}`}, {"call_b", "second", `{"y":2}`}},
		},
		{
			name: "same call gets an index later",
			calls: []public.CanonicalToolCall{
				{ID: "call_a", Name: "first", Arguments: marshalString(`{"x":`)},
				{ID: "call_a", Index: &zero, Arguments: marshalString(`1}`)},
			},
			want: []toolBlock{{"call_a", "first", `{"x":1}`}},
		},
		{
			name: "sole candidate",
			calls: []public.CanonicalToolCall{
				{ID: "call_a", Name: "first", Arguments: marshalString(`{"x":`)},
				{Arguments: marshalString(`1}`)},
			},
			want: []toolBlock{{"call_a", "first", `{"x":1}`}},
		},
		{
			name: "ambiguous anonymous fragment",
			calls: []public.CanonicalToolCall{
				{ID: "call_a", Name: "first", Index: &zero, Arguments: marshalString(`{"x":`)},
				{ID: "call_b", Name: "second", Arguments: marshalString(`{"y":`)},
				{Arguments: marshalString(`2}`)},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := (&AnthropicConverter{}).NewUserStreamWriter()
			for i, call := range tc.calls {
				out, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventToolCallDelta, ToolCall: &call})
				if tc.want == nil && i == len(tc.calls)-1 {
					if err == nil || len(out) != 0 {
						t.Fatalf("ambiguous fragment emitted %q, err %v", out, err)
					}
					return
				}
				if err != nil || len(out) != 0 {
					t.Fatalf("buffering tool %d emitted %q, err %v", i, out, err)
				}
			}
			frames, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: "tool_calls"})
			if err != nil {
				t.Fatal(err)
			}
			var got []toolBlock
			for _, frame := range frames {
				var event struct {
					Type  string
					Index int
					Block anthropicContentBlock `json:"content_block"`
					Delta struct {
						Partial string `json:"partial_json"`
					}
				}
				if err := json.Unmarshal(frame, &event); err != nil {
					t.Fatal(err)
				}
				switch event.Type {
				case "content_block_start":
					if event.Block.Type != "tool_use" || event.Index != len(got) {
						t.Fatalf("unexpected block start: %s", frame)
					}
					got = append(got, toolBlock{id: event.Block.ID, name: event.Block.Name})
				case "content_block_delta":
					if len(got) == 0 || event.Index != len(got)-1 {
						t.Fatalf("misrouted argument delta: %s", frame)
					}
					got[event.Index].args += event.Delta.Partial
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("tool blocks = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestAnthropicConverter_ThinkingDeltaWithTool 覆盖：思考 + 工具调用时，
// ReasoningMap 按 tool_call_id 关联同一段 reasoning。
func TestAnthropicConverter_ThinkingDeltaWithTool(t *testing.T) {
	w := (&AnthropicConverter{}).NewUserStreamWriter()
	if _, err := w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventThinkingDelta, Text: "推理过程"}); err != nil {
		t.Fatalf("Write error: %v", err)
	}
	if _, err := w.Write(&public.CanonicalStreamEvent{
		Type: public.StreamEventToolCallDelta,
		ToolCall: &public.CanonicalToolCall{
			ID:   "call_1",
			Name: "get_weather",
		},
	}); err != nil {
		t.Fatalf("Write error: %v", err)
	}
	rp, ok := w.(ReasoningProvider)
	if !ok {
		t.Fatalf("writer does not implement ReasoningProvider")
	}
	rm := rp.ReasoningMap()
	if rm["call_1"] != "推理过程" {
		t.Errorf("ReasoningMap()[\"call_1\"] = %q, want 推理过程", rm["call_1"])
	}
}
