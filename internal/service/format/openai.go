package format

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sashabaranov/go-openai"

	"star-fire/pkg/public"
)

// OpenAIConverter 实现 OpenAI Chat Completions ↔ Canonical 的双向转换。
//
// 详见 docs/multi-format-api-design.md 3.1 节。
type OpenAIConverter struct{ tools []public.CanonicalTool }

func init() {
	Register(public.FormatOpenAI, &OpenAIConverter{})
}

// ParseRequest 解析 OpenAI Chat 请求 → Canonical。
func (c *OpenAIConverter) ParseRequest(body []byte) (*public.CanonicalRequest, error) {
	req, enableThinking, err := public.DecodeChatInference(body)
	if err != nil {
		return nil, err
	}
	if req.Model == "" {
		return nil, errors.New("openai: missing required field 'model'")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("openai: missing required field 'messages'")
	}

	cr := &public.CanonicalRequest{
		Model:  req.Model,
		Stream: req.Stream,
	}

	// max_tokens：优先 max_tokens，兼容 max_completion_tokens（o1 系列）。
	if req.MaxTokens > 0 {
		v := req.MaxTokens
		cr.MaxTokens = &v
	} else if req.MaxCompletionTokens > 0 {
		v := req.MaxCompletionTokens
		cr.MaxTokens = &v
	}
	if req.Temperature != 0 {
		v := float64(req.Temperature)
		cr.Temperature = &v
	}
	if req.TopP != 0 {
		v := float64(req.TopP)
		cr.TopP = &v
	}
	if len(req.Stop) > 0 {
		cr.StopSequences = req.Stop
	}
	cr.Extra = extractRawTopLevelFields(body, "chat_template_kwargs", "prompt_cache_key", "client_metadata", "metadata", "store", "thinking", "tools", "tool_choice")
	cr.Thinking = cr.Extra["thinking"]
	delete(cr.Extra, "thinking")
	if req.ReasoningEffort != "" {
		cr.Thinking = marshalString(req.ReasoningEffort)
	} else if enableThinking != nil {
		cr.Thinking = marshalString("none")
		if *enableThinking {
			cr.Thinking = marshalString("medium")
		}
	}
	readToolChoice(cr, cr.Extra["tool_choice"])
	delete(cr.Extra, "tool_choice")
	if parallel, ok := req.ParallelToolCalls.(bool); ok {
		cr.ParallelToolCalls = &parallel
	} else if req.ParallelToolCalls != nil {
		unmapped(cr, "parallel_tool_calls", "expected a boolean")
	}
	// Keep JSON schema numbers and explicit strict=false intact across protocols.
	if raw := cr.Extra["tools"]; raw != nil {
		var tools []struct {
			Type     string
			Function public.CanonicalTool
		}
		if json.Unmarshal(raw, &tools) != nil {
			unmapped(cr, "tools", "invalid tool definitions")
		}
		for _, t := range tools {
			t.Function.Type = t.Type
			t.Function.Raw = nil
			t.Function.Parameters = compactJSON(t.Function.Parameters)
			cr.Tools = append(cr.Tools, t.Function)
		}
		delete(cr.Extra, "tools")
	}

	var pendingToolIDs []string
	pendingUsed := 0

	var rawMessages []struct{ Content json.RawMessage }
	for i, m := range req.Messages {
		blocks := messageToBlocks(m)
		if len(blocks) != len(m.MultiContent) && len(m.MultiContent) != 0 {
			// The SDK keeps video_url's type, but drops the URL itself.
			if rawMessages == nil {
				_ = json.Unmarshal(extractRawTopLevelFields(body, "messages")["messages"], &rawMessages)
			}
			var parts []struct {
				VideoURL struct{ URL string } `json:"video_url"`
			}
			if i < len(rawMessages) {
				_ = json.Unmarshal(rawMessages[i].Content, &parts)
			}
			for j, part := range m.MultiContent {
				if part.Type == "video_url" && j < len(parts) && j <= len(blocks) {
					blocks = slices.Insert(blocks, j, public.CanonicalContent{Type: "video", VideoURL: parts[j].VideoURL.URL})
				}
			}
			if len(blocks) != len(m.MultiContent) {
				unmapped(cr, fmt.Sprintf("messages[%d].content", i), "unsupported Chat content block")
			}
		}
		if m.FunctionCall != nil {
			unmapped(cr, fmt.Sprintf("messages[%d].function_call", i), "legacy function calls require native Chat")
		}
		if m.Refusal != "" {
			unmapped(cr, fmt.Sprintf("messages[%d].refusal", i), "refusal history requires native Chat")
		}
		if m.Role == openai.ChatMessageRoleSystem || m.Role == "developer" {
			if len(blocks) == 0 || len(m.ToolCalls) != 0 || m.ReasoningContent != "" {
				unmapped(cr, fmt.Sprintf("messages[%d].content", i), "expected text instructions")
			}
			if len(cr.Messages) == 0 {
				cr.System = append(cr.System, blocks...)
			} else {
				if cr.OrderedRoleParam == "" {
					cr.OrderedRoleParam = fmt.Sprintf("messages[%d].role", i)
				}
				cr.Messages = append(cr.Messages, public.CanonicalMessage{Role: m.Role, Content: blocks})
			}
			continue
		}

		cm := public.CanonicalMessage{Role: m.Role, Name: m.Name}

		if m.Role != openai.ChatMessageRoleTool {
			pendingToolIDs = pendingToolIDs[:0]
			pendingUsed = 0
		}

		if m.Role == openai.ChatMessageRoleTool {
			// tool 消息：content 包成 tool_result 块，关联 tool_use id。
			// cm.ToolCallID = m.ToolCallID
			// cm.Content = []public.CanonicalContent{{
			// 	Type:    "tool_result",
			// 	ID:      m.ToolCallID,
			// 	Content: messageToBlocks(m),
			// }}
			id := strings.TrimSpace(m.ToolCallID)
			if id == "" && pendingUsed < len(pendingToolIDs) {
				// 兜底：tool 消息缺少 tool_call_id 时（如 Codex CLI 对不支持的
				// 工具调用生成的 "unsupported call" 结果），从前面的 assistant
				// 消息中找一个尚未被 tool 消息匹配的 tool_call.id 来关联。
				id = pendingToolIDs[pendingUsed]
				pendingUsed++
			}
			cm.ToolCallID = id
			cm.Content = []public.CanonicalContent{{
				Type:    "tool_result",
				ID:      id,
				Content: blocks,
			}}
		} else {
			if m.ReasoningContent != "" {
				cm.Content = append(cm.Content, public.CanonicalContent{Type: "thinking", Text: m.ReasoningContent})
			}
			cm.Content = append(cm.Content, blocks...)
			// assistant 的工具调用：同时填充 Content 的 tool_use 块与 ToolCalls。
			for _, tc := range m.ToolCalls {
				id := strings.TrimSpace(tc.ID)
				if id == "" {
					// 兜底：确保 tool_call.id 非空。
					id = "call_" + randSuffix()
				}
				pendingToolIDs = append(pendingToolIDs, id)
				cm.ToolCalls = append(cm.ToolCalls, public.CanonicalToolCall{
					ID:        id,
					Name:      tc.Function.Name,
					Arguments: marshalString(tc.Function.Arguments),
				})
				cm.Content = append(cm.Content, public.CanonicalContent{
					Type:  "tool_use",
					ID:    id,
					Name:  tc.Function.Name,
					Input: parseArgsToInput(tc.Function.Arguments),
				})
			}
		}

		cr.Messages = append(cr.Messages, cm)
	}

	return cr, nil
}

// The SDK's bool with omitempty cannot distinguish omitted strict from false.
type chatRequestTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
		Strict      *bool           `json:"strict,omitempty"`
	} `json:"function"`
}

// BuildUpstreamRequest 将 Canonical 请求 → OpenAI Chat 请求。
func (c *OpenAIConverter) BuildUpstreamRequest(cr *public.CanonicalRequest) ([]byte, error) {
	var req struct {
		openai.ChatCompletionRequest
		Tools []chatRequestTool `json:"tools,omitempty"`
	}
	req.Model, req.Stream = cr.Model, cr.Stream
	req.ReasoningEffort = reasoningEffort(cr.Thinking)
	req.ToolChoice = chatToolChoice(cr.ToolChoice)
	if cr.ParallelToolCalls != nil {
		req.ParallelToolCalls = *cr.ParallelToolCalls
	}
	if cr.MaxTokens != nil {
		req.MaxTokens = *cr.MaxTokens
	}
	if cr.Temperature != nil {
		req.Temperature = float32(*cr.Temperature)
	}
	if cr.TopP != nil {
		req.TopP = float32(*cr.TopP)
	}
	if len(cr.StopSequences) > 0 {
		req.Stop = cr.StopSequences
	}

	// 系统提示还原为 system 消息。
	if len(cr.System) > 0 {
		req.Messages = append(req.Messages, openai.ChatCompletionMessage{
			Role:         openai.ChatMessageRoleSystem,
			MultiContent: blocksToParts(cr.System),
		})
	}

	for _, t := range cr.Tools {
		// 剥离 web_search 托管工具
		// 完全不支持联网搜索——tools 里带 web_search 类型会 400，顶层
		// web_search_options 被静默忽略且不执行搜索。若把 web_search 保留给模型，
		// 模型会选它并返回空结果，导致 Codex 拿到空 web_search_call 无法继续
		// （last_agent_message: null 提前终止）。剥离后模型只看到 function 工具exec_command 等。
		if t.Type == "web_search" {
			continue
		}
		tool := chatRequestTool{Type: "function"}
		fd := &tool.Function
		fd.Name, fd.Description = t.Name, t.Description
		fd.Parameters, fd.Strict = t.Parameters, t.Strict
		if t.Type == "custom" || strings.Contains(t.Description, "FREEFORM") && isFreeformTool(t.Name, t.Parameters) {
			fd.Parameters = json.RawMessage(freeformInputSchema)
		} else if t.Type != "" && t.Type != "function" {
			fd.Name = firstNonEmpty(t.Name, t.Type)
			if len(fd.Parameters) == 0 {
				fd.Parameters = extractRawTopLevelFields(t.Raw, "parameters")["parameters"]
				if len(fd.Parameters) == 0 {
					fd.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
				}
			}
		}
		req.Tools = append(req.Tools, tool)
	}

	// videoParts 记录需要注入到序列化 JSON 中的视频块。
	// go-openai 的 ChatMessagePart 只支持 text/image，无法承载 video_url，
	// 因此这里先收集，序列化后再通过 ensureVideoParts 注入原始 JSON。
	var videoInjects []videoInject

	for _, cm := range cr.Messages {
		// 归一化角色：developer 视同 system（OpenAI Responses 的 developer 角色
		// 承载系统/技能/权限指令，但部分后端 Chat API 不接受 developer，只认
		// system/user/assistant/tool）。统一映射为 system，避免 400 unknown variant。
		role := cm.Role
		if role == "developer" {
			role = openai.ChatMessageRoleSystem
		}
		m := openai.ChatCompletionMessage{Role: role, Name: cm.Name}

		if cm.Role == openai.ChatMessageRoleTool {
			m.ToolCallID = cm.ToolCallID
			// 兜底：tool 消息缺少 tool_call_id 时（如 Codex CLI 对不支持的
			// 工具调用生成的 "unsupported call" 结果），从前面的 assistant
			// 消息中找一个尚未被 tool 消息匹配的 tool_call.id 来关联。
			// vLLM 等后端要求 tool 消息必须带 tool_call_id，否则返回 400。
			if m.ToolCallID == "" {
				m.ToolCallID = findUnmatchedToolCallID(req.Messages, cm.ToolCallID)
			}
			parts := cm.Content
			if len(parts) > 0 && parts[0].Type == "tool_result" {
				parts = parts[0].Content
			}
			m.Content = chatToolResultText(parts)
		} else {
			// text/image 块 → MultiContent；tool_use 块由 ToolCalls 承载；
			// thinking 块 → ReasoningContent（reasoning 模型要求回传 reasoning_content）；
			// video 块 → 记录到 videoInjects，序列化后注入原始 JSON。
			m.MultiContent = blocksToParts(cm.Content)
			partIndex := 0
			for _, b := range cm.Content {
				switch b.Type {
				case "text", "image":
					partIndex++
				case "video":
					videoInjects = append(videoInjects, videoInject{msgIdx: len(req.Messages), partIdx: partIndex, url: b.VideoURL})
					partIndex++
				case "thinking":
					m.ReasoningContent += b.Text
				}
			}
			for _, tc := range cm.ToolCalls {
				// 兜底：确保 tool_call.id 非空。
				// go-openai 的 ToolCall.ID 带 omitempty，空值会被序列化时丢弃，
				// 导致后端（如 vLLM Pydantic 校验）报 400 "field required: id"。
				// 这里作为最后一道防线合成稳定 ID，避免请求被后端拒绝。
				// 正常路径下 responses.go 已保证非空。
				callID := tc.ID
				if callID == "" {
					callID = "call_" + randSuffix()
				}
				arguments := rawToString(tc.Arguments)
				if tc.ToolType == "custom" {
					arguments = string(wrapFreeformInput(arguments))
				} else {
					arguments = normalizeToolArguments(arguments)
				}
				// OpenAI Chat Completions 的 function.arguments 是必填字符串。
				// Codex 在工具调用中断时可能保留 name 和 call_id，但 arguments
				// 为空；空字符串会因 omitempty 被省略，导致严格下游返回 400。
				if strings.TrimSpace(arguments) == "" {
					arguments = "{}"
				}
				// 任何工具调用的 arguments 都必须是 JSON。上游模型可能生成畸形调用，
				// 把自由文本（patch 内容等）塞进 arguments（甚至塞错工具名）。这里
				// 对非 JSON 的 arguments 归一化为 {"input":"<原文>"}，避免上游 400。
				// function.name 兜底：go-openai 的 FunctionCall.Name 带 omitempty，
				// 空值会被序列化时丢弃，导致后端（如 vLLM Pydantic 校验）报 400
				// "field required: function.name"。这里作为最后一道防线保证非空，
				// 避免 Codex 因工具调用非法而中断。正常路径下 responses.go 已保证非空。
				name := tc.Name
				if strings.TrimSpace(name) == "" {
					name = "function"
				}
				m.ToolCalls = append(m.ToolCalls, openai.ToolCall{
					ID:       callID,
					Type:     openai.ToolTypeFunction,
					Function: openai.FunctionCall{Name: name, Arguments: arguments},
				})
			}
		}

		req.Messages = append(req.Messages, m)
	}

	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// 后处理：go-openai 的 ChatCompletionMessage.MarshalJSON 对空 Content
	// 使用 omitempty，会省略 "content" 字段。但 vLLM 等后端的 Pydantic
	// 校验要求 assistant / tool 消息必须带 content 字段（即使是空字符串），
	// 否则返回 400 "Expecting value: line 1 column 1 (char 0)" 或
	// "body.messages.N.ChatCompletionToolMessageParam.content: Field required"。
	// 这里在序列化后的 JSON 中为缺失 / 为 null 的 assistant、tool 消息补上
	// "content":""，确保后端能接受。
	raw = ensureRequiredMessageContent(raw)
	// 按原始顺序恢复 SDK 不支持的视频块。
	if len(videoInjects) > 0 {
		raw = ensureVideoParts(raw, videoInjects)
	}
	// Extra 透传：canonical.Extra 中的非标准字段（chat_template_kwargs 等）
	// 注入到请求 JSON 顶层。典型场景：用户在 /v1/messages（Anthropic 格式）
	// 请求中携带 chat_template_kwargs:{"thinking":false}，用于关闭 vLLM
	// 推理模型的思考模式。不透传时推理模型会把全部输出 token 消耗在隐藏
	// 思考阶段，提前截断（stop_sequences/max_tokens）时返回空 content。
	raw = injectExtraFields(raw, cr.Extra, []string{"chat_template_kwargs", "prompt_cache_key", "metadata", "store"})
	return raw, nil
}

// findUnmatchedToolCallID 在已构建的消息列表中查找一个 assistant 消息的
// tool_call.id，该 id 尚未被后续的 tool 消息（tool_call_id）匹配过。
// 用于兜底处理 Codex CLI 产生的缺少 tool_call_id 的 tool 消息
// （如 "unsupported call" 结果）。
func findUnmatchedToolCallID(messages []openai.ChatCompletionMessage, _ string) string {
	// 收集所有已被 tool 消息匹配的 tool_call_id。
	matched := make(map[string]bool)
	for _, m := range messages {
		if m.Role == openai.ChatMessageRoleTool && m.ToolCallID != "" {
			matched[m.ToolCallID] = true
		}
	}
	// 从后往前找最近的 assistant 消息中未匹配的 tool_call.id。
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != openai.ChatMessageRoleAssistant {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.ID != "" && !matched[tc.ID] {
				return tc.ID
			}
		}
	}
	return ""
}

// ensureRequiredMessageContent 在序列化后的 Chat 请求 JSON 中，为缺失或为 null
// 的 "content" 字段补上 `""`。
//
// go-openai 的 ChatCompletionMessage.MarshalJSON 对空 Content 使用 omitempty，
// 会完全省略 "content" 字段。但下游后端（vLLM / Pydantic union 校验，如
// tianhe-tech）要求 assistant 与 tool 消息必须带 content 字段，且类型为 string
// 或 content 数组，否则返回 400，例如：
//
//	body.messages.485.ChatCompletionToolMessageParam.content: Field required
//
// tool 消息是最容易踩雷的一类：Codex CLI 的 function_call_output /
// custom_tool_call_output 若 output 为空、为 null 或为无法识别的内容块，
// 转换出的 tool 消息 content 就是空字符串，被 omitempty 直接丢弃，最终序列化出
// {"role":"tool","tool_call_id":"..."} 这种没有 content 的消息。严格校验的下游会
// 把这一条消息在 developer/system/user/assistant/tool 各 union 分支上逐个报错，
// 看起来像"上百条校验错误"，实际只是一条畸形消息——这正是 /v1/responses 经
// direct backend 转发时下游返回 400 的根因。
//
// 这里解析 JSON 数组，逐条检查 role=assistant / role=tool 的消息，
// 若 content 缺失或为 null，则补上 "content":""。
func ensureRequiredMessageContent(raw []byte) []byte {
	var req map[string]json.RawMessage
	if json.Unmarshal(raw, &req) != nil {
		return raw // 解析失败，原样返回
	}
	msgsRaw, ok := req["messages"]
	if !ok {
		return raw
	}
	var msgs []json.RawMessage
	if json.Unmarshal(msgsRaw, &msgs) != nil {
		return raw
	}
	modified := false
	for i, mRaw := range msgs {
		var m map[string]json.RawMessage
		if json.Unmarshal(mRaw, &m) != nil {
			continue
		}
		role := ""
		if r, ok := m["role"]; ok {
			_ = json.Unmarshal(r, &role)
		}
		// 只有 assistant / tool 的 content 是必填 string（或 content 数组）。
		// user 消息可以为 null（多模态数组形式），不必强行补。
		if role != openai.ChatMessageRoleAssistant && role != openai.ChatMessageRoleTool {
			continue
		}
		// content 已存在且不是 null → 无需处理。
		if c, hasContent := m["content"]; hasContent && strings.TrimSpace(string(c)) != "null" {
			continue
		}
		// 补上（或把 null 修正为）"content":""。
		m["content"] = json.RawMessage(`""`)
		newRaw, err := json.Marshal(m)
		if err != nil {
			continue
		}
		msgs[i] = newRaw
		modified = true
	}
	if !modified {
		return raw
	}
	newMsgs, err := json.Marshal(msgs)
	if err != nil {
		return raw
	}
	req["messages"] = newMsgs
	result, err := json.Marshal(req)
	if err != nil {
		return raw
	}
	return result
}

// videoInject 描述一个需要注入到序列化 Chat 请求 JSON 中的视频块。
type videoInject struct {
	msgIdx  int
	partIdx int // 只计算 content 中的文本、图片和视频。
	url     string
}

// ensureVideoParts 把视频块注入到序列化后的 Chat 请求 JSON 中。
//
// go-openai 的 ChatMessagePart 只支持 text/image，无法承载 video_url，
// 因此视频块在 BuildUpstreamRequest 中先被收集，序列化后再以
// {"type":"video_url","video_url":{"url":...}} 形式插回对应消息的
// content 数组中。这样 vLLM 等支持视频输入的后端能正确接收视频。
func ensureVideoParts(raw []byte, injects []videoInject) []byte {
	var req map[string]json.RawMessage
	if json.Unmarshal(raw, &req) != nil {
		return raw
	}
	msgsRaw, ok := req["messages"]
	if !ok {
		return raw
	}
	var msgs []json.RawMessage
	if json.Unmarshal(msgsRaw, &msgs) != nil {
		return raw
	}
	modified := false
	for _, inj := range injects {
		if inj.msgIdx < 0 || inj.msgIdx >= len(msgs) {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(msgs[inj.msgIdx], &m) != nil {
			continue
		}
		// 构造视频 part。
		videoPart := map[string]interface{}{
			"type": "video_url",
			"video_url": map[string]interface{}{
				"url": inj.url,
			},
		}
		vpRaw, err := json.Marshal(videoPart)
		if err != nil {
			continue
		}
		var content []json.RawMessage
		if cRaw, has := m["content"]; has {
			_ = json.Unmarshal(cRaw, &content)
		}
		content = slices.Insert(content, min(inj.partIdx, len(content)), json.RawMessage(vpRaw))
		cArr, err := json.Marshal(content)
		if err != nil {
			continue
		}
		m["content"] = cArr
		newRaw, err := json.Marshal(m)
		if err != nil {
			continue
		}
		msgs[inj.msgIdx] = newRaw
		modified = true
	}
	if !modified {
		return raw
	}
	newMsgs, err := json.Marshal(msgs)
	if err != nil {
		return raw
	}
	req["messages"] = newMsgs
	result, err := json.Marshal(req)
	if err != nil {
		return raw
	}
	return result
}

// extractOpenAIReasoningField 从原始 Chat 响应 JSON 中提取新版 vLLM 后端的
// reasoning 字段（choices[0].message.reasoning）。go-openai 只解析
// reasoning_content（deepseek 旧格式），新版后端改用 reasoning 字段名，
// SDK 不解析会导致思考文本被静默丢弃。这里从原始 JSON 兜底提取。
func extractOpenAIReasoningField(data []byte) string {
	var resp struct {
		Choices []struct {
			Message struct {
				Reasoning string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return ""
	}
	if len(resp.Choices) == 0 {
		return ""
	}
	return resp.Choices[0].Message.Reasoning
}

// ParseUpstreamResponse 解析 OpenAI Chat 响应 → Canonical。
func (c *OpenAIConverter) ParseUpstreamResponse(data []byte) (*public.CanonicalResponse, error) {
	var resp struct {
		openai.ChatCompletionResponse
		Usage public.ChatUsage `json:"usage"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	cr := &public.CanonicalResponse{ID: resp.ID, Model: resp.Model}
	if len(resp.Choices) > 0 {
		msg := resp.Choices[0].Message
		cr.FinishReason = string(resp.Choices[0].FinishReason)
		// reasoning_content（deepseek 等）→ thinking 块，置于正文之前。
		if msg.ReasoningContent != "" {
			cr.Content = append(cr.Content, public.CanonicalContent{Type: "thinking", Text: msg.ReasoningContent})
		}
		// 新版 vLLM 后端返回 reasoning 字段（而非 reasoning_content），go-openai
		// 不解析该字段，思考文本会被静默丢弃。这里从原始 JSON 兜底提取，
		// 映射为 thinking 块，让被截断的思考文本也能透出给用户。
		if msg.ReasoningContent == "" {
			if reasoning := extractOpenAIReasoningField(data); reasoning != "" {
				cr.Content = append(cr.Content, public.CanonicalContent{Type: "thinking", Text: reasoning})
			}
		}
		cr.Content = append(cr.Content, messageToBlocks(msg)...)
		for _, tc := range msg.ToolCalls {
			// FREEFORM 工具（如 apply_patch）：模型按注入的 schema 生成
			// {"input":"<patch content>"}，这里提取 input 字段并还原为原始
			// 内容字符串，让 Codex 收到的是自由格式文本而非 JSON 包裹。
			args := tc.Function.Arguments
			toolType := declaredToolType(c.tools, tc.Function.Name)
			var input json.RawMessage
			switch toolType {
			case "function":
				input = parseFunctionArgs(args)
			case "custom":
				input = marshalString(freeformInput(args))
			default:
				input = parseArgsToInput(args)
			}
			cr.Content = append(cr.Content, public.CanonicalContent{
				Type:     "tool_use",
				ID:       tc.ID,
				Name:     tc.Function.Name,
				Input:    input,
				ToolType: toolType,
			})
		}
	}
	cr.Usage = usageToCanonical(resp.Usage)
	return cr, nil
}

type chatCompletion struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chatChoice  `json:"choices"`
	Usage   *openai.Usage `json:"usage,omitempty"`
}

type chatChoice struct {
	Index        int                                     `json:"index"`
	Message      *chatAssistantMessage                   `json:"message,omitempty"`
	Delta        *openai.ChatCompletionStreamChoiceDelta `json:"delta,omitempty"`
	FinishReason openai.FinishReason                     `json:"finish_reason"`
}

// The SDK omits empty content, but Chat distinguishes an empty answer from a tool-only turn.
type chatAssistantMessage struct {
	Role             string            `json:"role"`
	Content          any               `json:"content"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ToolCalls        []openai.ToolCall `json:"tool_calls,omitempty"`
}

// BuildResponse 将 Canonical 响应 → OpenAI Chat 响应。
func (c *OpenAIConverter) BuildResponse(cr *public.CanonicalResponse) ([]byte, error) {
	msg := chatAssistantMessage{Role: openai.ChatMessageRoleAssistant}
	for _, b := range cr.Content {
		switch b.Type {
		case "tool_use":
			msg.ToolCalls = append(msg.ToolCalls, openai.ToolCall{
				ID:       b.ID,
				Type:     openai.ToolTypeFunction,
				Function: openai.FunctionCall{Name: b.Name, Arguments: rawToArgsString(b.Input)},
			})
		case "thinking":
			msg.ReasoningContent += b.Text
		}
	}
	if slices.ContainsFunc(cr.Content, func(b public.CanonicalContent) bool { return b.Type == "image" }) {
		msg.Content = blocksToParts(cr.Content)
	} else if text := blocksToText(cr.Content); text != "" || len(msg.ToolCalls) == 0 {
		msg.Content = text
	}
	resp := chatCompletion{
		ID: cr.ID, Object: "chat.completion", Created: timeNowUnix(), Model: cr.Model,
		Choices: []chatChoice{{Message: &msg, FinishReason: openai.FinishReason(cr.FinishReason)}},
	}
	if cr.Usage.TotalTokens > 0 {
		usage := canonicalToUsage(cr.Usage)
		resp.Usage = &usage
	}
	if resp.ID == "" {
		resp.ID = "chatcmpl-" + randSuffix()
	}
	return json.Marshal(resp)
}

func chatStreamChoices(ev *public.CanonicalStreamEvent) []chatChoice {
	delta := &openai.ChatCompletionStreamChoiceDelta{}
	choice := chatChoice{Delta: delta}
	switch ev.Type {
	case public.StreamEventTextDelta:
		delta.Content = ev.Text
	case public.StreamEventThinkingDelta:
		delta.ReasoningContent = ev.Text
	case public.StreamEventToolCallDelta:
		tc := ev.ToolCall
		if tc == nil {
			return nil
		}
		call := openai.ToolCall{Index: tc.Index, Type: openai.ToolTypeFunction,
			Function: openai.FunctionCall{Arguments: rawToString(tc.Arguments)}}
		if !tc.Continuation {
			call.ID, call.Function.Name = tc.ID, tc.Name
		}
		delta.ToolCalls = []openai.ToolCall{call}
	case public.StreamEventDone:
		choice.FinishReason = openai.FinishReason(ev.FinishReason)
	default:
		return nil
	}
	return []chatChoice{choice}
}

// BuildUserStreamEvent retains usage on a single standalone event. Full streams use the writer.
func (c *OpenAIConverter) BuildUserStreamEvent(ev *public.CanonicalStreamEvent) ([]byte, error) {
	chunk := chatCompletion{ID: "chatcmpl-stream", Object: "chat.completion.chunk", Choices: chatStreamChoices(ev)}
	if ev.Type == public.StreamEventDone && ev.Usage != nil {
		u := canonicalToUsage(*ev.Usage)
		chunk.Usage = &u
	}
	return json.Marshal(chunk)
}

// ---- 以下为包内共享的映射辅助函数 ----

// messageToBlocks 把 OpenAI 消息的 content（string 或 MultiContent 数组）转为 block 数组。
func messageToBlocks(m openai.ChatCompletionMessage) []public.CanonicalContent {
	if len(m.MultiContent) > 0 {
		blocks := make([]public.CanonicalContent, 0, len(m.MultiContent))
		for _, part := range m.MultiContent {
			switch part.Type {
			case openai.ChatMessagePartTypeText:
				blocks = append(blocks, public.CanonicalContent{Type: "text", Text: part.Text})
			case openai.ChatMessagePartTypeImageURL:
				b := public.CanonicalContent{Type: "image"}
				if part.ImageURL != nil {
					b.ImageURL = part.ImageURL.URL
					if part.ImageURL.Detail != "" {
						b.Extra = map[string]json.RawMessage{"detail": marshalString(string(part.ImageURL.Detail))}
					}
				}
				blocks = append(blocks, b)
			}
		}
		return blocks
	}
	if m.Content != "" {
		return []public.CanonicalContent{{Type: "text", Text: m.Content}}
	}
	return nil
}

// blocksToParts 把 text/image block 数组转为 OpenAI 的 ChatMessagePart 数组。
func blocksToParts(blocks []public.CanonicalContent) []openai.ChatMessagePart {
	var parts []openai.ChatMessagePart
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, openai.ChatMessagePart{Type: openai.ChatMessagePartTypeText, Text: b.Text})
		case "image":
			part := openai.ChatMessagePart{Type: openai.ChatMessagePartTypeImageURL, ImageURL: &openai.ChatMessageImageURL{URL: b.ImageURL}}
			if b.Extra != nil {
				if d, ok := b.Extra["detail"]; ok {
					part.ImageURL.Detail = openai.ImageURLDetail(rawToString(d))
				}
			}
			parts = append(parts, part)
		}
	}
	return parts
}

// Chat tool results are text-only. Keep each omission in place without exposing the media source.
func chatToolResultText(parts []public.CanonicalContent) string {
	var text strings.Builder
	for _, part := range parts {
		switch part.Type {
		case "text":
			text.WriteString(part.Text)
		case "image":
			text.WriteString("[image omitted: Chat tool results are text-only]")
		case "video":
			text.WriteString("[video omitted: Chat tool results are text-only]")
		}
	}
	return text.String()
}

// blocksToText 把 block 数组中的所有 text 块拼接为纯文本。
func blocksToText(blocks []public.CanonicalContent) string {
	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// usageToCanonical 把 OpenAI Usage → CanonicalUsage。
func usageToCanonical(u public.ChatUsage) public.CanonicalUsage {
	cu := public.CanonicalUsage{
		InputTokens:      u.PromptTokens,
		OutputTokens:     u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
		CacheReadMissing: u.CacheReadMissing || u.PromptTokensDetails == nil,
	}
	if u.PromptTokensDetails != nil {
		cu.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	return cu
}

// canonicalToUsage 把 CanonicalUsage → OpenAI Usage。
func canonicalToUsage(cu public.CanonicalUsage) openai.Usage {
	u := openai.Usage{
		PromptTokens:     cu.InputTokens,
		CompletionTokens: cu.OutputTokens,
		TotalTokens:      cu.TotalTokens,
	}
	if !cu.CacheReadMissing {
		u.PromptTokensDetails = &openai.PromptTokensDetails{CachedTokens: cu.CachedTokens}
	}
	return u
}
