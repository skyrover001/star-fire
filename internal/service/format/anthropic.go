package format

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"star-fire/pkg/public"
)

// AnthropicConverter 实现 Anthropic Messages API ↔ Canonical 的双向转换。
//
// 详见 docs/multi-format-api-design.md 3.2 节。
type AnthropicConverter struct{ tools []public.CanonicalTool }

func init() {
	Register(public.FormatAnthropic, &AnthropicConverter{})
}

// IsAnthropic 判断 converter 是否为 Anthropic Messages 格式。
// 适配层据此决定错误体格式与流式结尾标志（Anthropic 用 message_stop，而非 [DONE]）。
func IsAnthropic(c Converter) bool {
	_, ok := c.(*AnthropicConverter)
	return ok
}

// ---- Anthropic 请求/响应局部结构（用 json.RawMessage 保底无损）----

type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	System        json.RawMessage    `json:"system,omitempty"` // string 或 block 数组
	Messages      []anthropicMessage `json:"messages"`
	Tools         []anthropicTool    `json:"tools,omitempty"`
	ToolChoice    json.RawMessage    `json:"tool_choice,omitempty"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	Thinking      json.RawMessage    `json:"thinking,omitempty"`
	OutputConfig  json.RawMessage    `json:"output_config,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Metadata      json.RawMessage    `json:"metadata,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
}

// anthropicExtraKeys 是需要透传到上游的非标准顶层字段。
// 典型场景：vLLM 后端通过 chat_template_kwargs 控制推理模板行为
// （如 {"thinking":false} 关闭思考模式）。Anthropic 标准没有该字段，
// 但用户在 /v1/messages 请求中携带时必须无损转发给 OpenAI 上游，
// 否则推理模型会把全部输出 token 消耗在隐藏思考阶段，提前截断时
// 返回空 content（无法恢复从未生成的文本）。
var anthropicExtraKeys = []string{"chat_template_kwargs"}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"` // string 或 block 数组
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	Type        string          `json:"type,omitempty"`
}

type anthropicContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// image
	Source json.RawMessage `json:"source,omitempty"`
	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	// thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
}

type anthropicResponse struct {
	ID         string                  `json:"id"`
	Model      string                  `json:"model"`
	Type       string                  `json:"type"`
	Role       string                  `json:"role"`
	Content    []anthropicContentBlock `json:"content"`
	StopReason string                  `json:"stop_reason"`
	Usage      anthropicUsage          `json:"usage"`
}

type anthropicUsage struct {
	InputTokens              int  `json:"input_tokens"`
	OutputTokens             int  `json:"output_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int  `json:"cache_creation_input_tokens"`
}

// ---- 默认 max_tokens ----

const defaultAnthropicMaxTokens = 4096

// ---- 请求解析 ----

func readAnthropicOutputConfig(cr *public.CanonicalRequest, raw json.RawMessage) {
	var config map[string]json.RawMessage
	if json.Unmarshal(raw, &config) != nil {
		unmapped(cr, "output_config", "expected an output configuration object")
		return
	}
	if v := config["effort"]; v != nil && string(v) != "null" {
		effort := rawToString(v)
		switch effort {
		case "max":
			effort = "xhigh"
		case "low", "medium", "high", "xhigh":
		default:
			unmapped(cr, "output_config.effort", "unsupported reasoning effort")
			return
		}
		if reasoningEffort(cr.Thinking) != "none" {
			cr.Thinking = marshalString(effort)
		}
	}
	if v := config["format"]; v != nil && string(v) != "null" {
		var spec map[string]json.RawMessage
		var schema struct{ Type string }
		if json.Unmarshal(v, &spec) != nil || len(spec) != 2 || string(spec["type"]) != `"json_schema"` || json.Unmarshal(spec["schema"], &schema) != nil || schema.Type != "object" {
			unmapped(cr, "output_config.format", "expected a JSON schema with an object root")
			return
		}
		cr.OutputSchema = spec["schema"]
	}
	delete(config, "effort")
	delete(config, "format")
	if len(config) != 0 {
		unmapped(cr, "output_config", "unsupported output configuration options")
	}
}

func (c *AnthropicConverter) ParseRequest(body []byte) (*public.CanonicalRequest, error) {
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Model == "" {
		return nil, errors.New("anthropic: missing required field 'model'")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("anthropic: missing required field 'messages'")
	}
	if req.MaxTokens <= 0 {
		return nil, errors.New("anthropic: missing required field 'max_tokens'")
	}

	cr := &public.CanonicalRequest{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
	}
	{
		v := req.MaxTokens
		cr.MaxTokens = &v
	}
	if len(req.StopSequences) > 0 {
		cr.StopSequences = req.StopSequences
	}
	if len(req.System) > 0 && string(req.System) != "null" && string(req.System) != `""` {
		cr.System = parseAnthropicSystem(req.System)
		if cr.System == nil && string(compactJSON(req.System)) != "[]" {
			unmapped(cr, "system", "expected text or system blocks")
		}
	}
	cr.Thinking = req.Thinking
	if len(req.OutputConfig) != 0 {
		readAnthropicOutputConfig(cr, req.OutputConfig)
	}
	// 非标准顶层字段（chat_template_kwargs 等）→ Extra，供下游透传。
	cr.Extra = extractRawTopLevelFields(body, "chat_template_kwargs", "metadata", "prompt_cache_key", "client_metadata")
	readToolChoice(cr, req.ToolChoice)

	for i, t := range req.Tools {
		if t.Type != "" && t.Type != "function" && t.Type != "custom" {
			cr.StatefulInput = true
			unmapped(cr, fmt.Sprintf("tools[%d].type", i), "hosted or unsupported tool requires native Messages")
		}
		ct := public.CanonicalTool{Type: "function", Name: t.Name, Description: t.Description, Strict: t.Strict}
		if len(t.InputSchema) > 0 {
			ct.Parameters = t.InputSchema
		}
		cr.Tools = append(cr.Tools, ct)
	}

	for i, m := range req.Messages {
		blocks := parseAnthropicContent(m.Content)
		start := len(cr.Messages)
		cm := public.CanonicalMessage{Role: m.Role}
		for j, b := range blocks {
			switch b.Type {
			case "text", "thinking":
				// Ignore only empty placeholders alongside real content, never signed state.
				if b.Type == "text" && b.Text == "" || b.Type == "thinking" && b.Thinking == "" && b.Signature == "" {
					continue
				}
				if b.Type == "thinking" && b.Thinking == "" {
					unmapped(cr, fmt.Sprintf("messages[%d].content[%d].signature", i, j), "signed thinking without readable text requires native Messages")
				}
				cm.Content = append(cm.Content, anthropicBlockToCanonical(b))
			case "server_tool_use", "mcp_tool_use", "mcp_tool_result", "web_search_tool_result", "redacted_thinking":
				reason := "hosted tool history requires native Messages"
				if b.Type == "redacted_thinking" {
					reason = "redacted_thinking cannot be reconstructed as text"
				} else {
					cr.StatefulInput = true
				}
				unmapped(cr, fmt.Sprintf("messages[%d].content[%d].type", i, j), reason)
				cm.Content = append(cm.Content, anthropicBlockToCanonical(b))
			case "tool_result":
				// Canonical 给每个结果一个 tool 消息，前后的普通块各自保留在原位。
				if len(cm.Content) > 0 {
					cr.Messages = append(cr.Messages, cm)
					cm = public.CanonicalMessage{Role: m.Role}
				}
				parts := anthropicToolResultToCanonical(b.Content)
				if b.ToolUseID == "" {
					unmapped(cr, fmt.Sprintf("messages[%d].content[%d].tool_use_id", i, j), "tool result requires a call ID")
				}
				if parts == nil && len(b.Content) != 0 && string(compactJSON(b.Content)) != "[]" {
					unmapped(cr, fmt.Sprintf("messages[%d].content[%d].content", i, j), "unsupported tool result")
				}
				var mediaParam string
				for _, part := range parts {
					if part.Type == "image" || part.Type == "video" {
						mediaParam = fmt.Sprintf("messages[%d].content[%d].content", i, j)
					} else if part.Type != "text" {
						unmapped(cr, fmt.Sprintf("messages[%d].content[%d].content", i, j), "unsupported tool result block")
					}
				}
				cr.Messages = append(cr.Messages, public.CanonicalMessage{
					Role:           "tool",
					ToolCallID:     b.ToolUseID,
					MediaToolParam: mediaParam,
					Content: []public.CanonicalContent{{
						Type:    "tool_result",
						ID:      b.ToolUseID,
						Content: parts,
						IsError: b.IsError,
					}},
				})
			case "tool_use":
				cm.Content = append(cm.Content, public.CanonicalContent{
					Type:  "tool_use",
					ID:    b.ID,
					Name:  b.Name,
					Input: compactJSON(b.Input),
				})
				cm.ToolCalls = append(cm.ToolCalls, public.CanonicalToolCall{
					ID:        b.ID,
					Name:      b.Name,
					Arguments: marshalString(rawToArgsString(b.Input)),
				})
			default:
				if b.Type != "image" && b.Type != "video" {
					unmapped(cr, fmt.Sprintf("messages[%d].content[%d].type", i, j), "unsupported Messages content block")
				}
				cm.Content = append(cm.Content, anthropicBlockToCanonical(b))
			}
		}
		if len(cm.Content) > 0 {
			cr.Messages = append(cr.Messages, cm)
		} else if len(cr.Messages) == start {
			unmapped(cr, fmt.Sprintf("messages[%d].content", i), "message has no usable content")
			cr.Messages = append(cr.Messages, cm)
		}
	}

	return cr, nil
}

// BuildUpstreamRequest 将 Canonical 请求 → Anthropic MessageCreateParams。
func (c *AnthropicConverter) BuildUpstreamRequest(cr *public.CanonicalRequest) ([]byte, error) {
	req := anthropicRequest{
		Model:       cr.Model,
		MaxTokens:   defaultAnthropicMaxTokens,
		Stream:      cr.Stream,
		Temperature: cr.Temperature,
		TopP:        cr.TopP,
	}
	if cr.MaxTokens != nil {
		req.MaxTokens = *cr.MaxTokens
	}
	if len(cr.StopSequences) > 0 {
		req.StopSequences = cr.StopSequences
	}
	req.Thinking = anthropicThinking(cr.Thinking, req.MaxTokens)
	req.ToolChoice = anthropicToolChoice(cr)

	// system：单文本块用 string 形式，否则用 block 数组。
	if len(cr.System) > 0 {
		if len(cr.System) == 1 && cr.System[0].Type == "text" && len(cr.System[0].Extra) == 0 {
			req.System = marshalString(cr.System[0].Text)
		} else {
			req.System = marshalAnthropicBlocks(canonicalToAnthropicBlocks(cr.System))
		}
	}

	// Extra 透传：canonical.Extra 中的非标准字段（chat_template_kwargs 等）
	// 序列化后追加到请求 JSON 顶层，保证 Anthropic→Anthropic 往返不丢字段。
	// （Anthropic→OpenAI 方向由 OpenAIConverter.BuildUpstreamRequest 处理。）
	for _, t := range cr.Tools {
		schema := t.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if t.Type == "custom" {
			schema = json.RawMessage(freeformInputSchema)
		}
		req.Tools = append(req.Tools, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
			Strict:      t.Strict,
		})
	}

	var results []anthropicContentBlock
	for i, cm := range cr.Messages {
		if cm.Role == "tool" {
			start := len(results)
			for _, b := range cm.Content {
				if b.Type != "tool_result" {
					continue
				}
				results = append(results, anthropicContentBlock{
					Type:      "tool_result",
					ToolUseID: firstNonEmpty(b.ID, cm.ToolCallID),
					Content:   canonicalToolResultToAnthropic(b.Content),
					IsError:   b.IsError,
				})
			}
			if len(results) == start {
				results = append(results, anthropicContentBlock{
					Type:      "tool_result",
					ToolUseID: cm.ToolCallID,
					Content:   marshalString(blocksToText(cm.Content)),
				})
			}
			// Anthropic expects all parallel tool results in the next user message.
			if i+1 == len(cr.Messages) || cr.Messages[i+1].Role != "tool" {
				req.Messages = append(req.Messages, anthropicMessage{
					Role:    "user",
					Content: marshalAnthropicBlocks(results),
				})
				results = results[:0]
			}
			continue
		}

		blocks := canonicalToAnthropicBlocks(cm.Content)
		if len(blocks) == 0 {
			// Content 为空但有 ToolCalls 时，从 ToolCalls 重建 tool_use 块。
			for _, tc := range cm.ToolCalls {
				input := tc.Arguments
				if tc.ToolType != "custom" {
					input = parseArgsToInput(rawToString(input))
				}
				blocks = append(blocks, anthropicContentBlock{
					Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: input,
				})
			}
		}
		for i := range blocks {
			b := &blocks[i]
			if b.Type == "tool_use" {
				if len(b.Input) == 0 {
					b.Input = json.RawMessage(`{}`)
				} else if b.Input[0] != '{' {
					b.Input = wrapFreeformInput(rawToString(b.Input))
				}
			}
		}
		// Anthropic 只接受 user/assistant 角色；developer/system 归一为 user
		// （system 已提取到顶层 System 字段，这里兜底处理残留的 developer）。
		role := cm.Role
		if role == "developer" || role == "system" {
			role = "user"
		}
		req.Messages = append(req.Messages, anthropicMessage{
			Role:    role,
			Content: marshalAnthropicBlocks(blocks),
		})
	}

	// Extra 透传：注入到序列化后的请求 JSON 顶层。
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return injectExtraFields(raw, cr.Extra, anthropicExtraKeys), nil
}

// ParseUpstreamResponse 解析 Anthropic Message → Canonical。
func (c *AnthropicConverter) ParseUpstreamResponse(data []byte) (*public.CanonicalResponse, error) {
	var resp anthropicResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	cr := &public.CanonicalResponse{
		ID:           resp.ID,
		Model:        resp.Model,
		FinishReason: anthropicStopReasonToCanonical(resp.StopReason),
	}
	for _, b := range resp.Content {
		if b.Type == "tool_use" {
			input := compactJSON(b.Input)
			kind := declaredToolType(c.tools, b.Name)
			if kind == "function" && (len(input) == 0 || input[0] != '{') {
				input = nil
			}
			cr.Content = append(cr.Content, public.CanonicalContent{
				Type: "tool_use", ID: b.ID, Name: b.Name, Input: input, ToolType: kind,
			})
			continue
		}
		cr.Content = append(cr.Content, anthropicBlockToCanonical(b))
	}
	cr.Usage = anthropicUsageToCanonical(resp.Usage)
	return cr, nil
}

// BuildResponse 将 Canonical 响应 → Anthropic Message。
func (c *AnthropicConverter) BuildResponse(cr *public.CanonicalResponse) ([]byte, error) {
	resp := anthropicResponse{
		ID:         anthropicMessageID(cr.ID),
		Model:      cr.Model,
		Type:       "message",
		Role:       "assistant",
		Content:    canonicalToAnthropicBlocks(cr.Content),
		StopReason: canonicalFinishToAnthropicStopReasonWithStops(cr.FinishReason, cr.StopSequences, hasTextContent(cr.Content)),
		Usage:      canonicalToAnthropicUsage(cr.Usage),
	}
	return json.Marshal(resp)
}

// hasTextContent 判断响应中是否有非空文本块（用于停止序列启发式）。
func hasTextContent(content []public.CanonicalContent) bool {
	for _, b := range content {
		if b.Type == "text" && b.Text != "" {
			return true
		}
	}
	return false
}

// anthropicMessageID 保证返回的 message id 以 msg_ 前缀开头（符合 Anthropic 标准）。
// 上游可能是 OpenAI 的 chatcmpl-... 或 Anthropic 的 msg_...；前者需重写为 msg_，
// 后者直接透传。
func anthropicMessageID(id string) string {
	if strings.HasPrefix(id, "msg_") {
		return id
	}
	return "msg_" + randSuffix()
}

// Preserve the caller's ID: tool_result and cached reasoning both refer to it.
func anthropicToolUseID(id string) string {
	if id == "" {
		return "toolu_" + randSuffix()
	}
	return id
}

// ---- 流式 ----

func (c *AnthropicConverter) NewStreamAccumulator() StreamAccumulator {
	return &anthropicAccumulator{tools: c.tools}
}

// ParseUpstreamStreamEvent 是单帧便捷方法（无状态），完整流式解析请使用
// NewStreamAccumulator。
func (c *AnthropicConverter) ParseUpstreamStreamEvent(line []byte) (*public.CanonicalStreamEvent, error) {
	var frame struct {
		Type  string                      `json:"type"`
		Delta struct{ Type, Text string } `json:"delta"`
	}
	if err := json.Unmarshal(line, &frame); err != nil {
		return nil, err
	}
	if frame.Type == "content_block_delta" && frame.Delta.Type == "text_delta" {
		return &public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: frame.Delta.Text}, nil
	}
	if frame.Type == "error" {
		evs, err := c.NewStreamAccumulator().Feed(line)
		if err != nil {
			return nil, err
		}
		return evs[0], nil
	}
	return nil, nil
}

// BuildUserStreamEvent 将 Canonical 流式事件 → Anthropic 流式事件 JSON。
func (c *AnthropicConverter) BuildUserStreamEvent(ev *public.CanonicalStreamEvent) ([]byte, error) {
	switch ev.Type {
	case public.StreamEventTextDelta:
		return json.Marshal(map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": ev.Text},
		})
	case public.StreamEventToolCallDelta:
		if ev.ToolCall == nil {
			return json.Marshal(map[string]any{"type": "content_block_stop", "index": 0})
		}
		return json.Marshal(map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": rawToString(ev.ToolCall.Arguments)},
		})
	case public.StreamEventDone:
		frame := map[string]any{
			"type": "message_delta",
			"delta": map[string]any{
				"stop_reason": canonicalFinishToAnthropicStopReason(ev.FinishReason),
			},
		}
		if ev.Usage != nil {
			frame["usage"] = canonicalToAnthropicUsage(*ev.Usage)
		}
		return json.Marshal(frame)
	default:
		return json.Marshal(map[string]any{"type": "error"})
	}
}

// NewUserStreamWriter 返回状态化的 Anthropic 用户流式 writer。
//
// Anthropic Messages 流式要求输出一整套结构性事件，且严格有序：
//
//	message_start → content_block_start → content_block_delta×N →
//	content_block_stop → [更多 block] → message_delta → message_stop
//
// 而 Canonical 流式事件（text_delta / tool_call_delta / done）是扁平化的增量。
// 本 writer 在首个 delta 前合成 message_start，在 block 切换时合成
// content_block_start/stop，在 done 时合成 message_delta + message_stop。
// Anthropic 流式以 message_stop 结尾，不使用 OpenAI 的 `data: [DONE]`。
func (c *AnthropicConverter) NewUserStreamWriter() UserStreamWriter {
	return &anthropicUserWriter{}
}

// SetModel 设置 writer 的模型名（用于 message_start 的 message.model 字段）。
func (w *anthropicUserWriter) SetModel(model string) {
	w.model = model
}

// SetStopSequences 设置请求中的停止序列（用于 done 事件的 stop_reason 启发式判断）。
func (w *anthropicUserWriter) SetStopSequences(stops []string) {
	w.stopSequences = stops
}

// anthropicUserWriter 累积 Anthropic 用户流式输出的状态。
type anthropicUserWriter struct {
	started      bool
	finished     bool // message_stop 是否已发（防止异常路径重复收尾）
	model        string
	messageID    string
	usage        anthropicUsage
	finishReason string

	// stopSequences/hasText 用于停止序列启发式（见
	// canonicalFinishToAnthropicStopReasonWithStops）：请求带 stop_sequences、
	// 上游 finish_reason=stop 且全程无文本 delta 时，映射为 stop_sequence。
	stopSequences []string
	hasText       bool

	// reasoning/functionIDs 用于思考模型工具循环：累积 reasoning_content，
	// 供适配层在流结束时保存到会话状态（实现 ReasoningProvider）。
	reasoning   string
	functionIDs []string

	// Anthropic 的内容块不能交错。正文即时下发，工具按首次出现顺序缓冲，
	// 流结束时逐个下发完整的块。
	blockIndex   int    // 当前打开的块序号
	blockCount   int    // 已分配的块数
	blockStarted bool   // 是否有块处于打开状态
	blockType    string // "text" | "tool_use"
	tools        []*anthropicStreamTool
}

type anthropicStreamTool struct {
	index *int
	id    string
	name  string
	args  strings.Builder
}

func (w *anthropicUserWriter) Write(ev *public.CanonicalStreamEvent) ([][]byte, error) {
	if ev.Usage != nil {
		w.usage = canonicalToAnthropicUsage(*ev.Usage)
	}
	if ev.FinishReason != "" {
		w.finishReason = ev.FinishReason
	}

	switch ev.Type {
	case public.StreamEventThinkingDelta:
		// 思考内容增量：透传累积 reasoning_content，供工具循环续接时回传。
		// 不输出 thinking block（与 responsesUserWriter 一致），由 done/flush
		// 统一收尾。
		w.reasoning += ev.Text
		return nil, nil

	case public.StreamEventTextDelta:
		if ev.Text != "" {
			w.hasText = true
		}
		var out [][]byte
		if !w.started {
			out = append(out, w.startMessage()...)
		}
		out = append(out, w.ensureTextBlock()...)
		out = append(out, marshalStream(map[string]any{
			"type":  "content_block_delta",
			"index": w.blockIndex,
			"delta": map[string]any{"type": "text_delta", "text": ev.Text},
		}))
		return out, nil

	case public.StreamEventToolCallDelta:
		if ev.ToolCall == nil {
			return nil, nil
		}
		return nil, w.bufferTool(ev.ToolCall)

	case public.StreamEventDone:
		if w.finished {
			return nil, nil
		}
		for _, tool := range w.tools {
			if strings.TrimSpace(tool.id) == "" || strings.TrimSpace(tool.name) == "" {
				return nil, errors.New("anthropic: missing tool call ID or name")
			}
		}
		w.finished = true
		var out [][]byte
		// 空回复（无任何 text/tool delta）也必须先合成 message_start，
		// 否则 SDK 会因缺少 message_start 而无法建立消息上下文。
		if !w.started {
			out = append(out, w.startMessage()...)
		}
		// 先关闭仍打开的块，再整块下发缓冲的工具调用，保证块之间不交错。
		if w.blockStarted {
			out = append(out, marshalStream(map[string]any{
				"type":  "content_block_stop",
				"index": w.blockIndex,
			}))
			w.blockStarted = false
		}
		out = append(out, w.flushTools()...)
		stopReason := canonicalFinishToAnthropicStopReasonWithStops(w.finishReason, w.stopSequences, w.hasText)
		out = append(out,
			marshalStream(map[string]any{
				"type": "message_delta",
				"delta": map[string]any{
					"stop_reason":   stopReason,
					"stop_sequence": nil,
				},
				"usage": w.usage,
			}),
			marshalStream(map[string]any{"type": "message_stop"}),
		)
		return out, nil

	case public.StreamEventError:
		return [][]byte{marshalStream(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": ev.Text,
			},
		})}, nil

	default:
		return nil, nil
	}
}

func (w *anthropicUserWriter) Flush() ([][]byte, error) {
	// 无论是否收到过任何 delta，都必须合成收尾事件（message_delta + message_stop）。
	// 上游（OpenAI Chat）可能只发 [DONE] 而不带 finish_reason chunk，或空回复/仅
	// 思考无正文——此时 Write 从未收到 StreamEventDone，若 Flush 返回 nil，SDK 会
	// 报 "stream ended without a stop reason"。Write 内部会在未 started 时先合成
	// message_start，保证事件序列完整。
	return w.Write(&public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: w.finishReason})
}

// ReasoningMap 返回本流累积到的 reasoning_content，keyed by 最近一次 tool_call_id。
// 若没有工具调用，则 key 为 ""。供适配层保存到会话状态，以便后续续接请求回传 reasoning。
func (w *anthropicUserWriter) ReasoningMap() map[string]string {
	out := map[string]string{}
	if w.reasoning == "" {
		return out
	}
	// 为每个出现过的 tool_call_id 都关联同一段 reasoning_content：
	// 同一 assistant 回合的并行工具调用共享一段 reasoning，续接请求可能只回传
	// 其中任意一个（或第一个）call_id，必须全部命中才能正确回传。
	for _, id := range w.functionIDs {
		if id != "" {
			out[id] = w.reasoning
		}
	}
	return out
}

// recordFunctionID 记录本流出现过的 tool_call_id（去重）。
func (w *anthropicUserWriter) recordFunctionID(id string) {
	if id == "" {
		return
	}
	for _, existing := range w.functionIDs {
		if existing == id {
			return
		}
	}
	w.functionIDs = append(w.functionIDs, id)
}

// startMessage 合成 message_start 事件，返回单元素切片。
func (w *anthropicUserWriter) startMessage() [][]byte {
	w.started = true
	if w.messageID == "" {
		w.messageID = "msg_" + randSuffix()
	}
	return [][]byte{marshalStream(map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            w.messageID,
			"type":          "message",
			"role":          "assistant",
			"content":       []any{},
			"model":         w.model,
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         w.usage,
		},
	})}
}

// ensureTextBlock 确保当前打开的是 text block；需要时先关闭旧块再开新块。
func (w *anthropicUserWriter) ensureTextBlock() [][]byte {
	if w.blockStarted && w.blockType == "text" {
		return nil
	}
	var out [][]byte
	if w.blockStarted {
		out = append(out, marshalStream(map[string]any{
			"type":  "content_block_stop",
			"index": w.blockIndex,
		}))
	}
	w.blockIndex = w.blockCount
	w.blockCount++
	w.blockStarted = true
	w.blockType = "text"
	out = append(out, marshalStream(map[string]any{
		"type":          "content_block_start",
		"index":         w.blockIndex,
		"content_block": map[string]any{"type": "text", "text": ""},
	}))
	return out
}

func (w *anthropicUserWriter) bufferTool(tc *public.CanonicalToolCall) error {
	var tool *anthropicStreamTool
	for _, candidate := range w.tools {
		matchesID := tc.ID != "" && candidate.id == tc.ID
		matchesIndex := tc.Index != nil && candidate.index != nil && *tc.Index == *candidate.index
		if matchesID || matchesIndex {
			if tool != nil {
				return errors.New("anthropic: tool call ID and index refer to different calls")
			}
			tool = candidate
		}
	}
	if tc.ID == "" && tc.Index == nil {
		if len(w.tools) != 1 {
			return errors.New("anthropic: cannot attribute tool fragment without ID or index")
		}
		tool = w.tools[0]
	}
	if tool == nil {
		tool = &anthropicStreamTool{}
		w.tools = append(w.tools, tool)
	}
	if tc.ID != "" && tool.id != "" && tc.ID != tool.id ||
		tc.Index != nil && tool.index != nil && *tc.Index != *tool.index ||
		tc.Name != "" && tool.name != "" && tc.Name != tool.name {
		return errors.New("anthropic: conflicting tool call identity")
	}
	if tc.Index != nil && tool.index == nil {
		index := *tc.Index
		tool.index = &index
	}
	if tc.ID != "" {
		tool.id = tc.ID
		w.recordFunctionID(tc.ID)
	}
	if tc.Name != "" {
		tool.name = tc.Name
	}
	tool.args.WriteString(rawToString(tc.Arguments))
	return nil
}

// flushTools 按首次出现顺序把缓冲的工具调用整块下发（start + delta×N + stop）。
func (w *anthropicUserWriter) flushTools() [][]byte {
	var out [][]byte
	for _, tool := range w.tools {
		index := w.blockCount
		w.blockCount++
		out = append(out, marshalStream(map[string]any{
			"type":  "content_block_start",
			"index": index,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    tool.id,
				"name":  tool.name,
				"input": map[string]any{},
			},
		}))
		if args := tool.args.String(); args != "" {
			out = append(out, marshalStream(map[string]any{
				"type":  "content_block_delta",
				"index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
			}))
		}
		out = append(out, marshalStream(map[string]any{
			"type":  "content_block_stop",
			"index": index,
		}))
	}
	w.tools = nil
	return out
}

// marshalStream 将事件 map 序列化为 JSON，忽略序列化错误（map 内容恒可序列化）。
func marshalStream(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	return b
}

// anthropicAccumulator 是有状态的上游 SSE 解析器。
type anthropicAccumulator struct {
	tools         []public.CanonicalTool
	usage         *anthropicUsage
	stopReason    string
	started, done bool
	blocks        map[int]*anthropicBlockState
	toolCount     int
}

type anthropicBlockState struct {
	kind    string
	closed  bool
	tool    *streamTool
	initial string
	args    strings.Builder
}

func (a *anthropicAccumulator) Feed(data []byte) ([]*public.CanonicalStreamEvent, error) {
	var ev struct {
		Type         string                 `json:"type"`
		Index        *int                   `json:"index"`
		Delta        json.RawMessage        `json:"delta"`
		Usage        json.RawMessage        `json:"usage"`
		ContentBlock *anthropicContentBlock `json:"content_block"`
		Message      *struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}

	if a.done {
		return nil, errors.New("anthropic: event after termination")
	}
	var block *anthropicBlockState
	if strings.HasPrefix(ev.Type, "content_block_") {
		if !a.started || a.stopReason != "" || ev.Index == nil || *ev.Index < 0 {
			return nil, errors.New("anthropic: unexpected block event")
		}
		block = a.blocks[*ev.Index]
		if ev.Type != "content_block_start" && (block == nil || block.closed) {
			return nil, errors.New("anthropic: block is not open")
		}
	}
	switch ev.Type {
	case "message_start":
		if a.started || ev.Message == nil {
			return nil, errors.New("anthropic: invalid message_start")
		}
		a.started = true
		a.blocks = make(map[int]*anthropicBlockState)
		a.usage = ev.Message.Usage
		return nil, nil

	case "content_block_start":
		b := ev.ContentBlock
		if block != nil || b == nil || b.Type == "" {
			return nil, errors.New("anthropic: invalid block start")
		}
		block = &anthropicBlockState{kind: b.Type}
		a.blocks[*ev.Index] = block
		if b.Type == "tool_use" {
			if strings.TrimSpace(b.ID) == "" || strings.TrimSpace(b.Name) == "" {
				return nil, errors.New("anthropic: missing tool identity")
			}
			block.tool = &streamTool{id: b.ID, name: b.Name, toolType: declaredToolType(a.tools, b.Name), index: a.toolCount}
			a.toolCount++
			block.initial = string(compactJSON(b.Input))
			if block.initial != "" && block.initial[0] != '{' {
				return nil, errors.New("anthropic: invalid initial tool input")
			}
			return []*public.CanonicalStreamEvent{block.tool.delta("")}, nil
		}
		if b.Type == "text" && b.Text != "" {
			return []*public.CanonicalStreamEvent{{Type: public.StreamEventTextDelta, Text: b.Text}}, nil
		}
		return nil, nil

	case "content_block_delta":
		var delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
		}
		if err := json.Unmarshal(ev.Delta, &delta); err != nil {
			return nil, err
		}
		switch delta.Type {
		case "text_delta":
			if block.kind != "text" {
				return nil, errors.New("anthropic: unexpected text delta")
			}
			return []*public.CanonicalStreamEvent{{Type: public.StreamEventTextDelta, Text: delta.Text}}, nil
		case "input_json_delta":
			if block.kind == "server_tool_use" {
				return nil, nil
			}
			if block.tool == nil || block.initial != "" && block.initial != "{}" {
				return nil, errors.New("anthropic: unexpected tool delta")
			}
			block.args.WriteString(delta.PartialJSON)
			return []*public.CanonicalStreamEvent{block.tool.delta(delta.PartialJSON)}, nil
		}
		return nil, nil

	case "content_block_stop":
		block.closed = true
		// The initial {} is a placeholder only if argument fragments followed.
		if block.tool != nil && block.args.Len() == 0 {
			if block.initial == "" {
				return nil, errors.New("anthropic: missing tool input")
			}
			block.args.WriteString(block.initial)
			return []*public.CanonicalStreamEvent{block.tool.delta(block.initial)}, nil
		}
		return nil, nil

	case "message_delta":
		if !a.started || a.stopReason != "" {
			return nil, errors.New("anthropic: unexpected message_delta")
		}
		for _, block := range a.blocks {
			if !block.closed {
				return nil, errors.New("anthropic: unclosed content block")
			}
		}
		var delta struct {
			StopReason string `json:"stop_reason"`
		}
		if err := json.Unmarshal(ev.Delta, &delta); err != nil {
			return nil, err
		}
		a.stopReason = delta.StopReason
		// Counts are cumulative. Decode into the start snapshot so explicit zeros
		// replace previous values while omitted fields keep their last measurement.
		if len(ev.Usage) != 0 && string(ev.Usage) != "null" {
			if err := json.Unmarshal(ev.Usage, &a.usage); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case "message_stop":
		if !a.started || strings.TrimSpace(a.stopReason) == "" {
			return nil, errors.New("anthropic: missing stop reason")
		}
		reason := anthropicStopReasonToCanonical(a.stopReason)
		if reason != "length" && reason != "content_filter" {
			for _, block := range a.blocks {
				if block.tool != nil && block.tool.toolType == "function" && parseFunctionArgs(block.args.String()) == nil {
					return nil, errors.New("anthropic: invalid function arguments")
				}
			}
		}
		a.done = true
		done := &public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: reason}
		if a.usage != nil {
			u := anthropicUsageToCanonical(*a.usage)
			done.Usage = &u
		}
		return []*public.CanonicalStreamEvent{done}, nil

	case "error":
		a.done = true
		msg := ""
		if ev.Error != nil {
			msg = ev.Error.Message
		}
		return []*public.CanonicalStreamEvent{{Type: public.StreamEventError, Text: msg}}, nil
	}
	return nil, nil
}

func (a *anthropicAccumulator) Flush() (*public.CanonicalStreamEvent, error) {
	if a.done {
		return nil, nil
	}
	return nil, errors.New("anthropic: stream ended without message_stop")
}

// ---- 块映射辅助 ----

// parseAnthropicSystem 解析 system 字段（string 或 block 数组）。
func parseAnthropicSystem(raw json.RawMessage) []public.CanonicalContent {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []public.CanonicalContent{{Type: "text", Text: s}}
	}
	var blocks []anthropicContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		return anthropicBlocksToCanonical(blocks)
	}
	return nil
}

// parseAnthropicContent 解析 message.content（string 或 block 数组）。
func parseAnthropicContent(raw json.RawMessage) []anthropicContentBlock {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []anthropicContentBlock{{Type: "text", Text: s}}
	}
	var blocks []anthropicContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		return blocks
	}
	return nil
}

func anthropicBlockToCanonical(b anthropicContentBlock) public.CanonicalContent {
	switch b.Type {
	case "text":
		return public.CanonicalContent{Type: "text", Text: b.Text}
	case "image":
		return public.CanonicalContent{Type: "image", ImageURL: sourceToImageURL(b.Source)}
	case "video":
		return public.CanonicalContent{Type: "video", VideoURL: sourceToImageURL(b.Source)}
	case "thinking":
		cc := public.CanonicalContent{Type: "thinking", Text: b.Thinking}
		if b.Signature != "" {
			cc.Extra = map[string]json.RawMessage{"signature": marshalString(b.Signature)}
		}
		return cc
	default:
		// 未知块类型保底：类型名保留 + 原文进 Extra 兜底。
		cc := public.CanonicalContent{Type: b.Type, Text: b.Text}
		return cc
	}
}

func canonicalToAnthropicBlocks(blocks []public.CanonicalContent) []anthropicContentBlock {
	out := make([]anthropicContentBlock, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, canonicalToAnthropicBlock(b))
	}
	return out
}

func anthropicBlocksToCanonical(blocks []anthropicContentBlock) []public.CanonicalContent {
	out := make([]public.CanonicalContent, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, anthropicBlockToCanonical(b))
	}
	return out
}

func canonicalToAnthropicBlock(b public.CanonicalContent) anthropicContentBlock {
	switch b.Type {
	case "text":
		return anthropicContentBlock{Type: "text", Text: b.Text}
	case "image":
		return anthropicContentBlock{Type: "image", Source: imageURLToSource(b.ImageURL)}
	case "video":
		return anthropicContentBlock{Type: "video", Source: imageURLToSource(b.VideoURL)}
	case "tool_use":
		return anthropicContentBlock{Type: "tool_use", ID: anthropicToolUseID(b.ID), Name: b.Name, Input: b.Input}
	case "thinking":
		ab := anthropicContentBlock{Type: "thinking", Thinking: b.Text}
		if b.Extra != nil {
			if sig, ok := b.Extra["signature"]; ok {
				ab.Signature = rawToString(sig)
			}
		}
		return ab
	default:
		return anthropicContentBlock{Type: b.Type, Text: b.Text}
	}
}

func anthropicToolResultToCanonical(raw json.RawMessage) []public.CanonicalContent {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []public.CanonicalContent{{Type: "text", Text: s}}
	}
	var blocks []anthropicContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		return anthropicBlocksToCanonical(blocks)
	}
	return nil
}

func canonicalToolResultToAnthropic(blocks []public.CanonicalContent) json.RawMessage {
	if len(blocks) == 1 && blocks[0].Type == "text" && len(blocks[0].Extra) == 0 {
		return marshalString(blocks[0].Text)
	}
	return marshalAnthropicBlocks(canonicalToAnthropicBlocks(blocks))
}

func marshalAnthropicBlocks(blocks []anthropicContentBlock) json.RawMessage {
	b, _ := json.Marshal(blocks)
	return b
}

// ---- 语义映射 ----

func anthropicStopReasonToCanonical(sr string) string {
	switch sr {
	case "end_turn", "stop_sequence", "":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return sr
	}
}

func canonicalFinishToAnthropicStopReason(fr string) string {
	switch fr {
	case "stop", "":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		return fr
	}
}

// canonicalFinishToAnthropicStopReasonWithStops 在 canonicalFinishToAnthropicStopReason
// 基础上加入停止序列启发式：请求带 stop_sequences、上游 finish_reason=stop 且无文本
// 内容时，判定为命中停止序列。背景：推理模型（如 DeepSeek-V4-Flash）在思考阶段被
// stop/max_tokens 截断时不产出正文，上游只返回 finish_reason=stop，与自然结束无法
// 区分；此时按 Anthropic 语义映射为 stop_sequence 更符合请求意图。
func canonicalFinishToAnthropicStopReasonWithStops(fr string, stops []string, hasText bool) string {
	if len(stops) > 0 && fr == "stop" && !hasText {
		return "stop_sequence"
	}
	return canonicalFinishToAnthropicStopReason(fr)
}

func anthropicUsageToCanonical(u anthropicUsage) public.CanonicalUsage {
	cu := public.CanonicalUsage{
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		TotalTokens:         u.InputTokens + u.OutputTokens,
		CachedTokens:        u.CacheCreationInputTokens,
		CacheCreationTokens: u.CacheCreationInputTokens,
		CacheReadMissing:    u.CacheReadInputTokens == nil,
		AnthropicRaw:        true,
	}
	if u.CacheReadInputTokens != nil {
		cu.CachedTokens += *u.CacheReadInputTokens
	}
	return cu
}

func canonicalToAnthropicUsage(cu public.CanonicalUsage) anthropicUsage {
	input, reads, created := cu.InputTokens, cu.CachedTokens, cu.CacheCreationTokens
	if input < 0 || cu.OutputTokens < 0 || created < 0 || reads < 0 {
		return anthropicUsage{}
	}
	if cu.AnthropicRaw {
		reads -= created
	} else {
		// Chat and Responses include both cache categories in the input total.
		if reads > input || created > input-reads {
			return anthropicUsage{}
		}
		input -= reads + created
	}
	if reads < 0 {
		return anthropicUsage{}
	}
	u := anthropicUsage{InputTokens: input, OutputTokens: cu.OutputTokens, CacheCreationInputTokens: created}
	if !cu.CacheReadMissing {
		u.CacheReadInputTokens = &reads
	}
	return u
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
