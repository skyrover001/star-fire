package format

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"star-fire/pkg/public"
)

// ResponsesConverter 实现 OpenAI Responses API ↔ Canonical 的双向转换。
//
// 详见 docs/multi-format-api-design.md 3.3 节。
type ResponsesConverter struct{}

func init() {
	Register(public.FormatResponses, &ResponsesConverter{})
}

// ---- Responses 请求/响应局部结构 ----

type responsesRequest struct {
	Model             string          `json:"model"`
	Stream            bool            `json:"stream,omitempty"`
	Input             json.RawMessage `json:"input,omitempty"` // string 或 item 数组
	Instructions      json.RawMessage `json:"instructions,omitempty"`
	Tools             []responsesTool `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	Store             json.RawMessage `json:"store,omitempty"`
	MaxOutputTokens   *int            `json:"max_output_tokens,omitempty"`
	Temperature       *float64        `json:"temperature,omitempty"`
	TopP              *float64        `json:"top_p,omitempty"`
	Reasoning         json.RawMessage `json:"reasoning,omitempty"`
	Metadata          json.RawMessage `json:"metadata,omitempty"`
	Truncation        json.RawMessage `json:"truncation,omitempty"`
	// prompt_cache_key 与 client_metadata 是 Codex CLI 每次请求都携带的会话字段，
	// 用于跨请求回传 reasoning_content（思考模型工具循环续接）。
	PromptCacheKey string          `json:"prompt_cache_key,omitempty"`
	ClientMetadata json.RawMessage `json:"client_metadata,omitempty"`
}

type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	// Raw 保留原始工具 JSON（用于非 function 工具透传）。
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON 保留原始工具 JSON，供非 function 工具（web_search/tool_search）透传。
func (t *responsesTool) UnmarshalJSON(data []byte) error {
	type alias responsesTool
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*t = responsesTool(a)
	t.Raw = append(json.RawMessage(nil), data...)
	return nil
}

// MarshalJSON 在 Raw 非空时原样输出原始工具 JSON（用于非 function 工具透传），
// 否则按字段序列化。这样 web_search/tool_search 等工具定义不会被强制改写。
func (t responsesTool) MarshalJSON() ([]byte, error) {
	if len(t.Raw) > 0 {
		return t.Raw, nil
	}
	type alias responsesTool
	return json.Marshal(alias(t))
}

// responsesItem 表示 input/output 数组中的一个 item。
type responsesItem struct {
	Type string `json:"type"`
	Role string `json:"role,omitempty"`
	// id 标识输出项，call_id 关联后续的工具结果。
	ID     string `json:"id,omitempty"`
	Status string `json:"status,omitempty"`
	// message content（string 或 content part 数组）
	Content json.RawMessage `json:"content,omitempty"`
	// function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	// custom_tool_call（Codex 要求 custom_tool_call 用 input 字段，不是 arguments）
	Input *string `json:"input,omitempty"`
	// function_call_output
	Output json.RawMessage `json:"output,omitempty"`
	// reasoning
	Summary          json.RawMessage `json:"summary,omitempty"`
	EncryptedContent json.RawMessage `json:"encrypted_content,omitempty"`
	// web_search_call / custom_tool_call 的 action（如 {"type":"search","query":"..."}）
	Action json.RawMessage `json:"action,omitempty"`
	// Chat 风格工具消息（兼容直接在 Responses input 内嵌 Chat 的 tool_calls / tool_call_id）
	ToolCalls  []responsesToolCall `json:"tool_calls,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
}

// responsesToolCall 表示 Chat 风格 message item 里内嵌的工具调用。
type responsesToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// responsesContentPart 表示 message item 的 content part。
type responsesContentPart struct {
	Type        string          `json:"type"`
	Text        string          `json:"text,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
	// input_image / output_image
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
	// input_video / output_video
	VideoURL string `json:"video_url,omitempty"`
	// reasoning 的 summary（summary_text 数组）
	Summary          json.RawMessage `json:"summary,omitempty"`
	EncryptedContent json.RawMessage `json:"encrypted_content,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"`
	// web_search_result 的附加字段
	Title string `json:"title,omitempty"`
	URL   string `json:"url,omitempty"`
}

type responsesResponse struct {
	ID        string          `json:"id"`
	Object    string          `json:"object"`
	Model     string          `json:"model"`
	CreatedAt float64         `json:"created_at"`
	Output    []responsesItem `json:"output"`
	responsesOutcome
}

type responsesOutcome struct {
	Status            string                      `json:"status"`
	Usage             *responsesUsage             `json:"usage"`
	IncompleteDetails *responsesIncompleteDetails `json:"incomplete_details"`
}

type responsesIncompleteDetails struct {
	Reason string `json:"reason"`
}

type responsesUsage struct {
	InputTokens  int  `json:"input_tokens"`
	OutputTokens int  `json:"output_tokens"`
	TotalTokens  *int `json:"total_tokens"`
	// Codex requires an integer cached_tokens whenever the details object is present.
	InputTokensDetails struct {
		CachedTokens *int `json:"cached_tokens,omitempty"`
	} `json:"input_tokens_details,omitzero"`
}

const defaultResponsesMaxOutputTokens = 4096

// ---- 请求解析 ----

func (c *ResponsesConverter) ParseRequest(body []byte) (*public.CanonicalRequest, error) {
	var req responsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Model == "" {
		return nil, errors.New("responses: missing required field 'model'")
	}

	cr := &public.CanonicalRequest{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
	}
	if req.MaxOutputTokens != nil {
		v := *req.MaxOutputTokens
		cr.MaxTokens = &v
	}
	if len(req.Instructions) > 0 {
		cr.System = parseResponsesTextContent(req.Instructions)
	}
	if len(req.Reasoning) > 0 {
		cr.Thinking = req.Reasoning
	}
	readToolChoice(cr, req.ToolChoice)
	cr.ParallelToolCalls = req.ParallelToolCalls
	if len(req.Truncation) > 0 || len(req.Metadata) > 0 || len(req.PromptCacheKey) > 0 || len(req.ClientMetadata) > 0 || len(req.Store) != 0 {
		cr.Extra = map[string]json.RawMessage{}
		if len(req.Store) != 0 {
			cr.Extra["store"] = req.Store
		}
		if len(req.Metadata) > 0 {
			cr.Extra["metadata"] = req.Metadata
		}
		if len(req.Truncation) > 0 {
			cr.Extra["truncation"] = req.Truncation
		}
		if len(req.PromptCacheKey) > 0 {
			cr.Extra["prompt_cache_key"] = marshalString(req.PromptCacheKey)
		}
		if len(req.ClientMetadata) > 0 {
			cr.Extra["client_metadata"] = req.ClientMetadata
		}
	}

	for _, t := range req.Tools {
		ct := public.CanonicalTool{Type: t.Type, Name: t.Name, Description: t.Description, Strict: t.Strict}
		if ct.Type == "" {
			ct.Type = "function"
		}
		if len(t.Parameters) > 0 {
			ct.Parameters = t.Parameters
		}
		// 非 function 工具（web_search/tool_search 等）保留原始 JSON，供下游透传。
		if ct.Type != "function" && len(t.Raw) > 0 {
			ct.Raw = t.Raw
		}
		cr.Tools = append(cr.Tools, ct)
	}

	// pendingThinking 暂存上一条 reasoning item 的思考内容（reasoning 模型要求
	// reasoning_content 随工具调用回传）。在遇到 function_call / assistant 消息时，
	// 把它作为 thinking 块合并进同一条 assistant 消息。
	var pendingThinking string
	var inlineResults []int
	items := parseResponsesInput(req.Input)
	history := responsesToolHistory{
		items: items, results: make(map[int]int), searchIDs: make(map[string]bool), noteTurns: make(map[int]bool),
	}
	searchNotes := completedSearchNotes(items)
	appendResult := func(i int) {
		history.results[len(cr.Messages)] = i
		cr.Messages = append(cr.Messages, responsesToolResult(i, items[i]))
	}
	flushInline := func() {
		for _, i := range inlineResults {
			appendResult(i)
		}
		inlineResults = inlineResults[:0]
	}

	if items == nil && len(req.Input) != 0 {
		cr.StatefulInput = true
	}
	for i, item := range items {
		// Reasoning can separate parallel calls. Only start a new turn if all
		// calls in the previous one already have inline results.
		if len(inlineResults) != 0 && !isResponsesToolCall(item.Type) &&
			(item.Type != "reasoning" || len(inlineResults) == len(cr.Messages[len(cr.Messages)-1].ToolCalls)) {
			flushInline()
		}

		if pendingThinking != "" && item.Type != "reasoning" && !isResponsesToolCall(item.Type) && item.Role != "assistant" {
			unmapped(cr, fmt.Sprintf("input[%d]", i-1), "reasoning must precede its assistant reply or tool call")
			pendingThinking = ""
		}
		switch item.Type {
		case "item_reference":
			cr.StatefulInput = true
		case "reasoning":
			text := responsesReasoningInput(cr, fmt.Sprintf("input[%d]", i), "", item.Summary, item.Content, item.EncryptedContent)
			pendingThinking += text
		case "function_call_output", "custom_tool_call_output":
			appendResult(i)
		case "function_call", "web_search_call", "custom_tool_call":
			if n := len(cr.Messages); n == 0 || cr.Messages[n-1].Role != "assistant" {
				cr.Messages = append(cr.Messages, public.CanonicalMessage{Role: "assistant"})
			}

			turn := len(cr.Messages) - 1
			last := &cr.Messages[turn]
			if pendingThinking != "" {
				last.Content = append(last.Content, public.CanonicalContent{Type: "thinking", Text: pendingThinking})
				pendingThinking = ""
			}
			callID := firstNonEmpty(item.CallID, item.ID)
			if item.Type == "web_search_call" {
				note := searchNotes[i]
				if strings.TrimSpace(callID) == "" && note == "" {
					history.block(cr, i, "", "web_search_call requires an ID or a completed visible action")
				}
				if callID != "" {
					if history.searchIDs[callID] {
						history.block(cr, i, "", "duplicate web_search_call ID")
					}
					history.searchIDs[callID] = true
				}
				if note != "" {
					// Keep notes on the assistant turn, never between a call and its result.
					last.Content = append(last.Content, public.CanonicalContent{Type: "text", Text: note})
					history.noteTurns[turn] = true
					cr.HostedSearchNotes++
					break
				}
			}
			args := item.Arguments
			if item.Type == "function_call" {
				if callID == "" {
					callID = "call_" + randSuffix()
				}
			} else {
				args = extractToolCallArgs(item)
			}

			toolName := item.Name
			if toolName == "" {
				toolName = lookupToolName(cr.Tools, callID, item.Type)
			}
			tc := public.CanonicalToolCall{
				ID:        callID,
				Name:      toolName,
				Arguments: marshalString(args),
			}
			toolUse := public.CanonicalContent{Type: "tool_use", ID: callID, Name: toolName}
			if item.Type == "web_search_call" {
				tc.ToolType, toolUse.ToolType = "web_search", "web_search"
			}
			if item.Type == "custom_tool_call" && item.Input != nil {
				// Native custom input is literal text even if it looks like JSON.
				tc.ToolType, toolUse.ToolType = "custom", "custom"
				toolUse.Input = tc.Arguments
			} else {
				toolUse.Input = parseArgsToInput(args)
			}
			history.calls = append(history.calls, i)
			last.ToolCalls = append(last.ToolCalls, tc)
			last.Content = append(last.Content, toolUse)
			if item.Type != "function_call" && hasResponsesValue(item.Output) {
				inlineResults = append(inlineResults, i)
			}
		case "message", "":
			// Only leading instructions belong in System. Follow-up instructions
			// must not retroactively change the preceding conversation.
			if item.Role == "developer" || item.Role == "system" {
				parts := parseResponsesContentParts(item.Content)
				if len(parts) == 0 || len(item.ToolCalls) != 0 {
					cr.UnmappedInput = true
				}
				dest := &cr.System
				if len(cr.Messages) != 0 {
					if cr.OrderedRoleParam == "" {
						cr.OrderedRoleParam = fmt.Sprintf("input[%d].role", i)
					}
					cr.Messages = append(cr.Messages, public.CanonicalMessage{Role: "system"})
					dest = &cr.Messages[len(cr.Messages)-1].Content
				}
				for _, p := range parts {
					switch p.Type {
					case "input_text", "output_text", "text", "":
						*dest = append(*dest, public.CanonicalContent{Type: "text", Text: p.Text})
					default:
						cr.UnmappedInput = true
					}
				}
				break
			}
			// type 缺省（如 {"role":"user","content":[...]}）视作 message。
			if item.Role == "tool" {
				appendResult(i)
				break
			}
			msg, skippedReasoning := responsesMessageToCanonical(item, cr, i)
			for range msg.ToolCalls {
				history.calls = append(history.calls, i)
			}
			if pendingThinking != "" && msg.Role == "assistant" {
				msg.Content = append([]public.CanonicalContent{{Type: "thinking", Text: pendingThinking}}, msg.Content...)
				pendingThinking = ""
			}
			// 防护：跳过既无 content 又无 tool_calls 的消息（避免下游收到
			// {"role":"user","content":null} 之类的畸形消息触发 400）。
			if len(msg.Content) == 0 && len(msg.ToolCalls) == 0 {
				if !skippedReasoning {
					cr.UnmappedInput = true
				}
				break
			}
			cr.Messages = append(cr.Messages, msg)
		default:
			// Unknown items may reference provider-managed state.
			cr.StatefulInput = true
		}
		if cr.ConversionParam == "" && (cr.StatefulInput || cr.UnmappedInput) {
			cr.ConversionParam = fmt.Sprintf("input[%d]", i)
			switch item.Type {
			case "item_reference":
				cr.ConversionParam += ".id"
				cr.ConversionReason = "item reference requires native Responses or complete inline history"
			case "reasoning":
				cr.ConversionReason = "reasoning requires a readable summary without opaque state"
				if hasEncryptedReasoning(item.EncryptedContent) {
					cr.ConversionParam += ".encrypted_content"
					cr.ConversionReason = "encrypted reasoning requires native Responses"
				}
			case "message", "":
				cr.ConversionParam += ".content"
				cr.ConversionReason = "empty or unsupported message content"
			default:
				cr.ConversionReason = "unsupported or incomplete history item"
			}
		}
	}
	flushInline()
	history.normalize(cr)
	if pendingThinking != "" {
		unmapped(cr, fmt.Sprintf("input[%d]", len(items)-1), "reasoning has no following assistant reply or tool call")
	}

	return cr, nil
}

// A completed server-side action is history, not a request for the client to
// run a tool. Reserve any actual result in the same turn before making a note.
func completedSearchNotes(items []responsesItem) map[int]string {
	var notes map[int]string
	var candidates map[string]int
	for i := range items {
		item := &items[i]
		switch item.Type {
		case "web_search_call":
			if item.Status != "completed" || item.Output != nil {
				continue
			}
			text := hostedSearchNote(item.Action)
			if text == "" {
				continue
			}
			if notes == nil {
				notes = make(map[int]string)
				candidates = make(map[string]int)
			}
			notes[i] = text
			if id := firstNonEmpty(item.CallID, item.ID); id != "" {
				candidates[id] = i
			}
		case "reasoning", "function_call", "custom_tool_call":
			continue
		default:
			if len(candidates) == 0 {
				continue
			}
			var id string
			switch {
			case item.Type == "function_call_output" || item.Type == "custom_tool_call_output":
				id = firstNonEmpty(item.CallID, item.ID)
			case (item.Type == "message" || item.Type == "") && item.Role == "tool":
				id = item.ToolCallID
			default:
				clear(candidates)
				continue
			}
			if index, ok := candidates[id]; ok {
				delete(notes, index)
			}
		}
	}
	return notes
}

func hostedSearchNote(raw json.RawMessage) string {
	// Never serialize the original item: it can carry ciphertext and provider state.
	var action struct {
		Type    string   `json:"type"`
		Query   string   `json:"query,omitempty"`
		Queries []string `json:"queries,omitempty"`
		URL     string   `json:"url,omitempty"`
		Pattern string   `json:"pattern,omitempty"`
	}
	if json.Unmarshal(raw, &action) != nil {
		return ""
	}
	switch action.Type {
	case "search":
		action.URL, action.Pattern = "", ""
		if strings.TrimSpace(action.Query) == "" && !slices.ContainsFunc(action.Queries, func(q string) bool { return strings.TrimSpace(q) != "" }) {
			return ""
		}
	case "open_page", "find_in_page":
		action.Query, action.Queries = "", nil
		if action.Type == "open_page" {
			action.Pattern = ""
		}
		if strings.TrimSpace(action.URL) == "" || action.Type == "find_in_page" && strings.TrimSpace(action.Pattern) == "" {
			return ""
		}
	default:
		return ""
	}
	visible, _ := json.Marshal(action)
	return "[Hosted web search completed; no visible result: " + string(visible) + "]"
}

// Calls are recorded in emission order; results are keyed by their position
// before turn repair. Neither index is necessarily the original input index.
type responsesToolHistory struct {
	items     []responsesItem
	calls     []int
	results   map[int]int
	searchIDs map[string]bool
	noteTurns map[int]bool
}

func (h *responsesToolHistory) block(cr *public.CanonicalRequest, index int, suffix, reason string) {
	cr.StatefulInput = true
	unmapped(cr, fmt.Sprintf("input[%d]", index)+suffix, reason)
}

func (h *responsesToolHistory) normalize(cr *public.CanonicalRequest) {
	strict := cr.EncryptedReasoningParam != "" || cr.HostedSearchNotes != 0
	for i := 0; i < len(cr.Messages); i++ {
		msg := &cr.Messages[i]
		if msg.Role == "tool" && (strict || h.searchIDs[msg.ToolCallID]) {
			h.block(cr, h.results[i], "", "unmatched tool result outside the current turn")
			return
		}
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			continue
		}
		hosted := h.noteTurns[i] || slices.ContainsFunc(msg.ToolCalls, func(call public.CanonicalToolCall) bool { return h.searchIDs[call.ID] })
		index, field, reason := h.matchTurn(cr.Messages, i, hosted, strict)
		h.calls = h.calls[len(msg.ToolCalls):]
		if reason != "" {
			// Ordinary histories still use the planner's existing media and replay rules.
			if strict || hosted {
				h.block(cr, index, field, reason)
				return
			}
			continue
		}
		i += len(msg.ToolCalls)
	}
}

// Reserve explicit results across the whole turn before inferring a missing ID.
func (h *responsesToolHistory) matchTurn(messages []public.CanonicalMessage, i int, hosted, strict bool) (int, string, string) {
	calls := messages[i].ToolCalls
	matches := make(map[string]int, len(calls))
	for k, call := range calls {
		if strings.TrimSpace(call.ID) == "" {
			return h.calls[k], "", "missing tool call ID"
		}
		if _, duplicate := matches[call.ID]; duplicate {
			return h.calls[k], "", "duplicate tool call ID"
		}
		if h.searchIDs[call.ID] && call.ToolType != "web_search" {
			return h.calls[k], "", "tool call ID conflicts with web_search_call"
		}
		matches[call.ID] = -1
	}

	missing, results, last := -1, 0, i
	for j := i + 1; j < len(messages); j++ {
		result := &messages[j]
		if result.Role == "user" && !hosted {
			continue
		}
		if result.Role != "tool" {
			break
		}
		results++
		last = j
		index := h.results[j]
		item := &h.items[index]
		id := result.ToolCallID
		// An output item's own ID is only a fallback within the current turn.
		if id == "" && (item.Type == "function_call_output" || item.Type == "custom_tool_call_output") {
			if _, inTurn := matches[item.ID]; inTurn {
				id = item.ID
			}
		}
		if id == "" {
			if missing >= 0 {
				return h.results[missing], "", "ambiguous tool result: multiple results without matching IDs"
			}
			missing = j
			continue
		}
		pos, known := matches[id]
		if !known {
			return index, "", "unmatched tool result in the current turn"
		}
		if pos != -1 {
			return index, "", "duplicate tool result"
		}
		if h.searchIDs[id] && item.Type == "custom_tool_call_output" {
			return index, "", "invalid result type for web_search_call"
		}
		matches[id] = j
	}
	if missing >= 0 {
		if results != len(matches) || h.noteTurns[i] {
			return h.results[missing], "", "ambiguous tool result: cannot determine a unique call"
		}
		for id, pos := range matches {
			if pos == -1 {
				if h.searchIDs[id] {
					return h.results[missing], "", "web_search_call requires an explicitly linked result"
				}
				matches[id] = missing
				break
			}
		}
	}
	for k, call := range calls {
		pos := matches[call.ID]
		if pos == -1 {
			if h.searchIDs[call.ID] {
				return h.calls[k], "", "web_search_call requires a linked result or a completed visible action"
			}
			return h.calls[k], "", "missing tool result before the next turn or end of input"
		}
		if strict || h.searchIDs[call.ID] {
			item := &h.items[h.results[pos]]
			output := item.Output
			if item.Type == "message" || item.Type == "" {
				output = item.Content
			}
			if !hasResponsesValue(output) {
				field := ".output"
				if item.Type == "message" || item.Type == "" {
					field = ".content"
				}
				return h.results[pos], field, "missing tool output"
			}
		}
	}
	for id, pos := range matches {
		messages[pos].ToolCallID, messages[pos].Content[0].ID = id, id
	}
	if last > i+results {
		// Keep both relative orders; only buffer users interleaved with results.
		group := messages[i+1 : last+1]
		users := make([]public.CanonicalMessage, 0, len(group)-results)
		tools := group[:0]
		for _, m := range group {
			if m.Role == "user" {
				users = append(users, m)
			} else {
				tools = append(tools, m)
			}
		}
		copy(group[len(tools):], users)
	}
	return 0, "", ""
}

// BuildUpstreamRequest 将 Canonical 请求 → Responses API 请求。
func (c *ResponsesConverter) BuildUpstreamRequest(cr *public.CanonicalRequest) ([]byte, error) {
	req := responsesRequest{
		Model:       cr.Model,
		Stream:      cr.Stream,
		Temperature: cr.Temperature,
		TopP:        cr.TopP,
	}
	if cr.MaxTokens != nil {
		v := *cr.MaxTokens
		req.MaxOutputTokens = &v
	} else {
		v := defaultResponsesMaxOutputTokens
		req.MaxOutputTokens = &v
	}
	if len(cr.System) > 0 {
		req.Instructions = marshalString(blocksToText(cr.System))
	}
	req.Reasoning = responsesReasoning(cr.Thinking)
	req.ToolChoice = cr.ToolChoice
	req.ParallelToolCalls = cr.ParallelToolCalls
	req.Store = cr.Extra["store"]
	if cr.Extra != nil {
		if m, ok := cr.Extra["metadata"]; ok {
			req.Metadata = m
		}
		if t, ok := cr.Extra["truncation"]; ok {
			req.Truncation = t
		}
		if key, ok := cr.Extra["prompt_cache_key"]; ok {
			_ = json.Unmarshal(key, &req.PromptCacheKey)
		}
		if metadata, ok := cr.Extra["client_metadata"]; ok {
			req.ClientMetadata = metadata
		}
	}

	for _, t := range cr.Tools {
		// 非 function 工具（web_search/tool_search 等）保留原始 JSON 透传，
		// 避免强制转成 function 导致上游模型工具定义被破坏。
		if t.Type != "function" && len(t.Raw) > 0 {
			req.Tools = append(req.Tools, responsesTool{
				Type: t.Type,
				Raw:  t.Raw,
			})
			continue
		}
		req.Tools = append(req.Tools, responsesTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.Parameters,
			Strict:      t.Strict,
		})
	}

	items := make([]responsesItem, 0, len(cr.Messages))
	for _, cm := range cr.Messages {
		items = append(items, canonicalMessageToResponsesItem(cm)...)
	}
	req.Input = marshalResponsesItems(items)

	return json.Marshal(req)
}

// ParseUpstreamResponse 解析 Responses 响应 → Canonical。
func (c *ResponsesConverter) ParseUpstreamResponse(data []byte) (*public.CanonicalResponse, error) {
	var resp responsesResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	cr := &public.CanonicalResponse{
		ID:    resp.ID,
		Model: resp.Model,
		FinishReason: resp.finishReason(slices.ContainsFunc(resp.Output, func(item responsesItem) bool {
			return isResponsesToolCall(item.Type)
		})),
	}
	for _, item := range resp.Output {
		switch item.Type {
		case "message":
			for _, part := range parseResponsesContentParts(item.Content) {
				switch part.Type {
				case "output_text":
					cr.Content = append(cr.Content, public.CanonicalContent{Type: "text", Text: part.Text})
				case "output_image":
					cr.Content = append(cr.Content, public.CanonicalContent{Type: "image", ImageURL: part.ImageURL})
				case "output_video":
					cr.Content = append(cr.Content, public.CanonicalContent{Type: "video", VideoURL: part.VideoURL})
				}
			}
		case "function_call":
			cr.Content = append(cr.Content, public.CanonicalContent{
				Type:     "tool_use",
				ID:       item.CallID,
				Name:     item.Name,
				Input:    parseFunctionArgs(item.Arguments),
				ToolType: "function",
			})
		case "web_search_call":
			cr.Content = append(cr.Content, public.CanonicalContent{
				Type:     "tool_use",
				ID:       firstNonEmpty(item.CallID, item.ID),
				Name:     "web_search",
				Input:    parseArgsToInput(extractToolCallArgs(item)),
				ToolType: "web_search",
			})
		case "custom_tool_call":
			// custom_tool_call 用 input 字段（Codex 规范），但兼容旧版 arguments。
			args := item.Arguments
			if item.Input != nil {
				args = *item.Input
			}
			cr.Content = append(cr.Content, public.CanonicalContent{
				Type:     "tool_use",
				ID:       item.CallID,
				Name:     item.Name,
				Input:    marshalString(args),
				ToolType: "custom",
			})
		case "reasoning":
			cc := public.CanonicalContent{Type: "thinking"}
			if item.Summary != nil {
				if text := extractResponsesReasoningText(item.Summary); text != "" {
					cc.Text = text
				}
			}
			cr.Content = append(cr.Content, cc)
		}
	}
	cr.Usage = responsesUsageToCanonical(resp.Usage)
	return cr, nil
}

// BuildResponse 将 Canonical 响应 → Responses 响应。
func (c *ResponsesConverter) BuildResponse(cr *public.CanonicalResponse) ([]byte, error) {
	resp := responsesResponse{
		ID:               cr.ID,
		Object:           "response",
		Model:            cr.Model,
		CreatedAt:        float64(timeNowUnix()),
		responsesOutcome: responsesOutcome{Status: canonicalFinishToResponsesStatus(cr.FinishReason)},
		Output:           make([]responsesItem, 0, len(cr.Content)),
	}
	if resp.ID == "" {
		resp.ID = "resp_" + randSuffix()
	}
	for _, b := range cr.Content {
		item := responsesItem{Status: resp.Status}
		switch b.Type {
		case "text", "image", "video":
			item.Type, item.ID, item.Role = "message", "msg_"+randSuffix(), "assistant"
			part := responsesContentPart{Type: "output_" + b.Type}
			switch b.Type {
			case "text":
				part.Text, part.Annotations = b.Text, json.RawMessage(`[]`)
			case "image":
				part.ImageURL = b.ImageURL
			case "video":
				part.VideoURL = b.VideoURL
			}
			item.Content = marshalResponsesParts([]responsesContentPart{part})
		case "tool_use":
			item.Type, item.ID = mappedToolItemType(b.ToolType), "fc_"+randSuffix()
			item.CallID, item.Name = b.ID, b.Name
			argsStr := rawToArgsString(b.Input)
			// custom_tool_call 用 input 字段（Codex 要求），且对 FREEFORM 工具
			// 提取原始内容（{"input":"<patch>"} → <patch>）；
			// web_search_call 用 action 字段（标准 Responses）；
			// 其他类型（function_call）用 arguments。
			switch item.Type {
			case "custom_tool_call":
				if len(b.Input) > 0 && b.Input[0] == '{' {
					argsStr = freeformInput(argsStr)
				}
				item.Input = &argsStr
			case "web_search_call":
				item.Action, _ = json.Marshal(webSearchActionMap(argsStr))
			default:
				item.Arguments = argsStr
			}
		case "thinking":
			item.Type, item.ID = "reasoning", "rs_"+randSuffix()
			item.Summary = marshalResponsesParts([]responsesContentPart{{Type: "summary_text", Text: b.Text}})
		default:
			continue
		}
		resp.Output = append(resp.Output, item)
	}
	if cr.Usage.TotalTokens > 0 {
		resp.Usage = canonicalToResponsesUsage(cr.Usage)
	}
	// 被 max_output_tokens / 内容过滤截断时，按官方规范给出 incomplete_details.reason，
	// 否则客户端只能看到 output 为空，无法区分“模型真的没输出”与“被截断”。
	if resp.Status == "incomplete" {
		resp.IncompleteDetails = &responsesIncompleteDetails{Reason: responsesIncompleteReason(cr.FinishReason)}
	}
	return json.Marshal(resp)
}

// ---- 流式 ----

func (c *ResponsesConverter) NewStreamAccumulator() StreamAccumulator {
	return &responsesAccumulator{}
}

func (c *ResponsesConverter) ParseUpstreamStreamEvent(line []byte) (*public.CanonicalStreamEvent, error) {
	acc := c.NewStreamAccumulator()
	evs, err := acc.Feed(line)
	if err != nil {
		return nil, err
	}
	if len(evs) > 0 {
		return evs[0], nil
	}
	return nil, nil
}

// BuildUserStreamEvent 将 Canonical 流式事件 → Responses 流式事件 JSON。
func (c *ResponsesConverter) BuildUserStreamEvent(ev *public.CanonicalStreamEvent) ([]byte, error) {
	switch ev.Type {
	case public.StreamEventTextDelta:
		return json.Marshal(map[string]any{
			"type":  "response.output_text.delta",
			"delta": ev.Text,
		})
	case public.StreamEventToolCallDelta:
		return json.Marshal(map[string]any{
			"type":  "response.function_call_arguments.delta",
			"delta": rawToString(ev.ToolCall.Arguments),
		})
	case public.StreamEventDone:
		status := canonicalFinishToResponsesStatus(ev.FinishReason)
		evType := "response.completed"
		response := map[string]any{"status": status}
		if ev.Usage != nil {
			response["usage"] = canonicalToResponsesUsage(*ev.Usage)
		}
		if status == "incomplete" {
			evType = "response.incomplete"
			response["incomplete_details"] = map[string]any{
				"reason": responsesIncompleteReason(ev.FinishReason),
			}
		}
		return json.Marshal(map[string]any{
			"type":     evType,
			"response": response,
		})
	default:
		return json.Marshal(map[string]any{"type": "response.failed"})
	}
}

// NewUserStreamWriter 返回一个状态化的用户流式 writer。
// OpenAI Responses 流式要求输出一整套结构性事件（response.created、
// output_item.added、content_part.added、output_text.delta×N、output_text.done、
// content_part.done、output_item.done、response.completed），Codex CLI 依赖这些
// 事件建立上下文。本 writer 在首个 delta 前合成结构性事件，在 done 时合成收尾事件。
func (c *ResponsesConverter) NewUserStreamWriter() UserStreamWriter {
	return &responsesUserWriter{}
}

// SetModel 设置 writer 的模型名（用于 response.created / completed 的 model 字段）。
func (w *responsesUserWriter) SetModel(model string) {
	w.model = model
}

// responsesUserWriter 累积 Responses 用户流式输出的状态。
// 一个响应可包含多个 output item（例如“文本 + 工具调用”，或一次多个工具调用），
// 每个 item 单独累积、按 output_index 递增，最终在 response.completed 中按序输出。
type responsesUserWriter struct {
	started      bool
	createdSent  bool
	usage        *responsesUsage
	finishReason string
	model        string
	responseID   string
	createdAt    int64
	reasoning    string   // 累积的 reasoning_content（思考模型工具循环回传）
	functionID   string   // 最近一次 tool_call_id（reasoning 回传用）
	functionIDs  []string // 本流出现过的全部 tool_call_id（按每个调用回传同一段 reasoning）
	// slots 按首次出现顺序保存全部 output item（含尚未关闭的），下标即稳定的
	// output_index。并行工具调用交错时每个调用有自己的槽，参数只写入自己的槽，
	// 不会因为切换而提前关闭或重建。
	slots []*responsesStreamItem
	// currentMessage 是当前打开的 message item（同一时刻最多一个）。
	currentMessage *responsesStreamItem
	// toolSlots 按首次出现顺序保存工具 item；toolsByIndex 按 Chat 工具序号索引。
	toolSlots     []*responsesStreamItem
	toolsByIndex  map[int]*responsesStreamItem
	completedSent bool
}

// responsesStreamItem 表示 Responses 流式输出中的一个 output item。
type responsesStreamItem struct {
	itemType     string // message | function_call | web_search_call | custom_tool_call
	id           string
	contentIndex int // message 的 content part 序号（目前恒为 0）
	text         string
	functionName string
	functionArgs string
	functionID   string
	outputIndex  int    // 在 response.output 中的稳定下标（= 槽位序号）
	finalStatus  string // 关闭时固定，后续截断不改变已发出的 output_item.done
}

func (w *responsesUserWriter) Write(ev *public.CanonicalStreamEvent) ([][]byte, error) {
	// 记录 usage / finish_reason
	if ev.Usage != nil {
		w.usage = canonicalToResponsesUsage(*ev.Usage)
	}
	if ev.FinishReason != "" {
		w.finishReason = ev.FinishReason
	}

	switch ev.Type {
	case public.StreamEventThinkingDelta:
		// 思考内容增量：透传累积 reasoning_content，供工具循环续接时回传。
		w.reasoning += ev.Text
		return nil, nil

	case public.StreamEventTextDelta:
		if !w.started {
			w.startResponse()
		}
		var out [][]byte
		// 当前没有打开的 message → 开一个新的 message item。
		if w.currentMessage == nil {
			out = append(out, w.openMessageItem()...)
		}
		w.currentMessage.text += ev.Text
		out = append(out, w.buildTextDeltaEvent(w.currentMessage, ev.Text))
		return out, nil

	case public.StreamEventToolCallDelta:
		tc := ev.ToolCall
		if !w.started {
			w.startResponse()
		}
		args := ""
		if tc != nil {
			args = rawToString(tc.Arguments)
		}
		var out [][]byte
		slot := w.resolveToolSlot(tc)
		if slot == nil {
			// 无法归属到已有工具槽 → 必须开启新 item，此时 call_id 不可缺失。
			if tc == nil || strings.TrimSpace(tc.ID) == "" || strings.TrimSpace(tc.Name) == "" {
				return nil, errors.New("responses: cannot start a tool call without call_id/name")
			}
			out = append(out, w.closeMessage()...)
			var opened [][]byte
			slot, opened = w.openFunctionItem(tc)
			out = append(out, opened...)
		}
		if tc != nil {
			if tc.Name != "" {
				slot.functionName = tc.Name
			}
			if tc.ID != "" {
				slot.functionID = tc.ID
				w.functionID = tc.ID
				w.recordFunctionID(tc.ID)
			}
			slot.functionArgs += args
		}
		// Only functions stream argument fragments. Custom input and search actions need the complete value.
		if slot.itemType == "function_call" {
			out = append(out, w.buildFunctionDeltaEventFor(slot, slot.outputIndex, args))
		}
		return out, nil

	case public.StreamEventDone:
		var out [][]byte
		if !w.started {
			w.startResponse()
			// 空回复时也必须先发 response.created，再发 response.completed。
			out = append(out, w.ensureResponseCreated()...)
		}
		out = append(out, w.closeAllItems()...)
		out = append(out, w.buildCompletedEvent()...)
		w.completedSent = true
		return out, nil

	case public.StreamEventError:
		return [][]byte{
			[]byte(`{"type":"response.failed","response":{"status":"failed"}}`),
		}, nil

	default:
		return nil, nil
	}
}

// ReasoningMap 返回本流累积到的 reasoning_content，keyed by 最近一次 tool_call_id。
// 若没有工具调用，则 key 为 ""。供适配层保存到会话状态，以便后续续接请求回传 reasoning。
func (w *responsesUserWriter) ReasoningMap() map[string]string {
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
func (w *responsesUserWriter) recordFunctionID(id string) {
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

func (w *responsesUserWriter) Flush() ([][]byte, error) {
	if w.completedSent {
		return nil, nil
	}
	if !w.started {
		w.startResponse()
	}
	out := w.ensureResponseCreated()
	out = append(out, w.closeAllItems()...)
	out = append(out, w.buildCompletedEvent()...)
	w.completedSent = true
	return out, nil
}

// startResponse 初始化响应级状态（responseID / createdAt）。
func (w *responsesUserWriter) startResponse() {
	w.started = true
	w.responseID = "resp_" + randSuffix()
	w.createdAt = timeNowUnix()
}

// addSlot 把新 item 追加到槽位表，返回其稳定 output_index。
func (w *responsesUserWriter) addSlot(it *responsesStreamItem) int {
	it.outputIndex = len(w.slots)
	w.slots = append(w.slots, it)
	return it.outputIndex
}

// ensureResponseCreated 确保 response.created 仅发出一次。
func (w *responsesUserWriter) ensureResponseCreated() [][]byte {
	if w.createdSent {
		return nil
	}
	w.createdSent = true
	created := map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":                  w.responseID,
			"object":              "response",
			"created_at":          w.createdAt,
			"status":              "in_progress",
			"model":               w.model,
			"output":              []any{},
			"usage":               nil,
			"instructions":        nil,
			"max_output_tokens":   nil,
			"temperature":         nil,
			"tool_choice":         nil,
			"tools":               []any{},
			"parallel_tool_calls": true,
			"top_p":               nil,
			"metadata":            map[string]any{},
			"reasoning":           nil,
		},
	}
	b, _ := json.Marshal(created)
	return [][]byte{b}
}

// openMessageItem 开启一个新的 message item（含 content_part）。
func (w *responsesUserWriter) openMessageItem() [][]byte {
	out := w.ensureResponseCreated()
	it := &responsesStreamItem{
		itemType: "message",
		id:       "msg_" + randSuffix(),
	}
	w.addSlot(it)
	w.currentMessage = it
	out = append(out, w.buildOutputItemAdded(it), w.buildContentPartAdded(it))
	return out
}

// openFunctionItem 开启一个新的工具调用 item，返回该槽位与事件。
func (w *responsesUserWriter) openFunctionItem(tc *public.CanonicalToolCall) (*responsesStreamItem, [][]byte) {
	out := w.ensureResponseCreated()
	name, id, toolType := "", "", "function"
	if tc != nil {
		name, id = tc.Name, tc.ID
		toolType = tc.ToolType
		if toolType == "" {
			toolType = inferToolType(name)
		}
	}
	it := &responsesStreamItem{
		itemType:     mappedToolItemType(toolType),
		id:           "fc_" + randSuffix(),
		functionName: name,
		functionID:   id,
	}
	w.addSlot(it)
	w.toolSlots = append(w.toolSlots, it)
	if tc != nil && tc.Index != nil {
		if w.toolsByIndex == nil {
			w.toolsByIndex = make(map[int]*responsesStreamItem)
		}
		w.toolsByIndex[*tc.Index] = it
	}
	if id != "" {
		w.functionID = id
		w.recordFunctionID(id)
	}
	out = append(out, w.buildOutputItemAdded(it))
	return it, out
}

// resolveToolSlot 把工具增量归属到已有槽位。
// 优先按 Chat 工具序号（Index）匹配；其次按 call_id 匹配；两者都缺失时在只有
// 一个未关闭工具槽的情况下兜底（兼容上游续帧不带身份）。
func (w *responsesUserWriter) resolveToolSlot(tc *public.CanonicalToolCall) *responsesStreamItem {
	if tc == nil {
		return w.soleOpenToolSlot()
	}
	if tc.Index != nil {
		if it := w.toolsByIndex[*tc.Index]; it != nil && it.finalStatus == "" {
			return it
		}
		// 序号已知但无对应槽位 → 这是一个新调用，必须开启新 item。
		return nil
	}
	if tc.ID != "" {
		for _, it := range w.toolSlots {
			if it.finalStatus == "" && it.functionID == tc.ID {
				return it
			}
		}
		return nil
	}
	return w.soleOpenToolSlot()
}

// soleOpenToolSlot 返回唯一未关闭的工具槽；存在多个候选时返回 nil（无法安全归属）。
func (w *responsesUserWriter) soleOpenToolSlot() *responsesStreamItem {
	var found *responsesStreamItem
	for _, it := range w.toolSlots {
		if it.finalStatus != "" {
			continue
		}
		if found != nil {
			return nil
		}
		found = it
	}
	return found
}

// closeMessage 收尾当前打开的 message item（若有）。
func (w *responsesUserWriter) closeMessage() [][]byte {
	if w.currentMessage == nil {
		return nil
	}
	cur := w.currentMessage
	w.currentMessage = nil
	return w.closeItem(cur)
}

// closeAllItems 按槽位顺序收尾全部未关闭 item，每项只关闭一次。
func (w *responsesUserWriter) closeAllItems() [][]byte {
	var out [][]byte
	for _, it := range w.slots {
		out = append(out, w.closeItem(it)...)
	}
	w.currentMessage = nil
	return out
}

// closeItem 收尾单个 item（message 额外发 output_text.done / content_part.done）。
func (w *responsesUserWriter) closeItem(cur *responsesStreamItem) [][]byte {
	if cur == nil || cur.finalStatus != "" {
		return nil
	}
	cur.finalStatus = canonicalFinishToResponsesStatus(w.finishReason)
	idx := cur.outputIndex
	var out [][]byte
	switch cur.itemType {
	case "message":
		out = append(out, w.buildTextDone(cur, idx), w.buildContentPartDone(cur, idx))
	case "function_call", "custom_tool_call":
		done := map[string]any{"item_id": cur.id, "output_index": idx}
		if cur.itemType == "custom_tool_call" {
			// Extract the original freeform text once for delta, done and the final output.
			cur.functionArgs = freeformInput(cur.functionArgs)
			out = append(out, w.buildFunctionDeltaEventFor(cur, idx, cur.functionArgs))
			done["type"], done["input"] = "response.custom_tool_call_input.done", cur.functionArgs
		} else {
			if cur.finalStatus == "completed" && strings.TrimSpace(cur.functionArgs) == "" {
				cur.functionArgs += "{}"
				out = append(out, w.buildFunctionDeltaEventFor(cur, idx, "{}"))
			}
			done["type"], done["arguments"] = "response.function_call_arguments.done", cur.functionArgs
			done["name"] = cur.functionName
		}
		frame, _ := json.Marshal(done)
		out = append(out, frame)
	}
	return append(out, w.buildOutputItemDone(cur, idx))
}

// mappedToolItemType 把工具类型映射为标准 Responses item 类型。
func mappedToolItemType(toolType string) string {
	switch toolType {
	case "web_search":
		return "web_search_call"
	case "custom":
		return "custom_tool_call"
	default:
		return "function_call"
	}
}

// streamItemToMap 把 stream item 序列化为 output item（用于 output_item.done / response.completed）。
func streamItemToMap(it *responsesStreamItem) map[string]any {
	item := map[string]any{
		"id":     it.id,
		"type":   it.itemType,
		"status": it.finalStatus,
	}
	if it.itemType == "message" {
		item["role"] = "assistant"
		item["content"] = []any{map[string]any{
			"type":        "output_text",
			"text":        it.text,
			"annotations": []any{},
		}}
	} else {
		item["name"] = it.functionName
		item["call_id"] = it.functionID
		// 不同工具类型使用各自的字段约定：
		//   custom_tool_call → input（Codex 要求）
		//   web_search_call  → action（标准 Responses：{"type":"search","query":"..."}）
		//   其他（function_call）→ arguments
		switch it.itemType {
		case "custom_tool_call":
			item["input"] = it.functionArgs
		case "web_search_call":
			item["action"] = webSearchActionMap(it.functionArgs)
		default:
			item["arguments"] = it.functionArgs
		}
	}
	return item
}

func (w *responsesUserWriter) buildOutputItemAdded(it *responsesStreamItem) []byte {
	item := map[string]any{
		"id":     it.id,
		"type":   it.itemType,
		"status": "in_progress",
	}
	if it.itemType == "message" {
		item["role"] = "assistant"
		item["content"] = []any{}
	} else {
		item["name"] = it.functionName
		item["call_id"] = it.functionID
		// 不同工具类型使用各自的字段约定（in_progress 阶段先给空值占位）。
		switch it.itemType {
		case "custom_tool_call":
			item["input"] = ""
		case "web_search_call":
			item["action"] = webSearchActionMap("")
		default:
			item["arguments"] = ""
		}
	}
	ev := map[string]any{
		"type":         "response.output_item.added",
		"output_index": it.outputIndex,
		"item":         item,
	}
	b, _ := json.Marshal(ev)
	return b
}

func (w *responsesUserWriter) buildContentPartAdded(it *responsesStreamItem) []byte {
	ev := map[string]any{
		"type":          "response.content_part.added",
		"item_id":       it.id,
		"output_index":  it.outputIndex,
		"content_index": it.contentIndex,
		"part": map[string]any{
			"type":        "output_text",
			"text":        "",
			"annotations": []any{},
		},
	}
	b, _ := json.Marshal(ev)
	return b
}

func (w *responsesUserWriter) buildTextDeltaEvent(it *responsesStreamItem, delta string) []byte {
	ev := map[string]any{
		"type":          "response.output_text.delta",
		"item_id":       it.id,
		"output_index":  it.outputIndex,
		"content_index": it.contentIndex,
		"delta":         delta,
	}
	b, _ := json.Marshal(ev)
	return b
}

// buildFunctionDeltaEventFor 构建工具调用参数增量事件。
// custom_tool_call 用 response.custom_tool_call_input.delta（Codex 要求），
// 其他用 response.function_call_arguments.delta。
func (w *responsesUserWriter) buildFunctionDeltaEventFor(cur *responsesStreamItem, idx int, delta string) []byte {
	evType := "response.function_call_arguments.delta"
	if cur.itemType == "custom_tool_call" {
		evType = "response.custom_tool_call_input.delta"
	}
	ev := map[string]any{
		"type":         evType,
		"item_id":      cur.id,
		"output_index": idx,
		"delta":        delta,
	}
	b, _ := json.Marshal(ev)
	return b
}

func (w *responsesUserWriter) buildTextDone(cur *responsesStreamItem, idx int) []byte {
	ev := map[string]any{
		"type":          "response.output_text.done",
		"item_id":       cur.id,
		"output_index":  idx,
		"content_index": cur.contentIndex,
		"text":          cur.text,
	}
	b, _ := json.Marshal(ev)
	return b
}

func (w *responsesUserWriter) buildContentPartDone(cur *responsesStreamItem, idx int) []byte {
	ev := map[string]any{
		"type":          "response.content_part.done",
		"item_id":       cur.id,
		"output_index":  idx,
		"content_index": cur.contentIndex,
		"part": map[string]any{
			"type":        "output_text",
			"text":        cur.text,
			"annotations": []any{},
		},
	}
	b, _ := json.Marshal(ev)
	return b
}

func (w *responsesUserWriter) buildOutputItemDone(cur *responsesStreamItem, idx int) []byte {
	ev := map[string]any{
		"type":         "response.output_item.done",
		"output_index": idx,
		"item":         streamItemToMap(cur),
	}
	b, _ := json.Marshal(ev)
	return b
}

// buildCompletedEvent 合成终止事件，output 按槽位顺序包含所有 item。
// 正常结束发 response.completed；被 max_output_tokens / 内容过滤截断时发
// response.incomplete，否则客户端看到的是“完成但输出为空”，既无法判断被截断
// 也无法据此重试。
func (w *responsesUserWriter) buildCompletedEvent() [][]byte {
	output := make([]any, 0, len(w.slots))
	for _, it := range w.slots {
		output = append(output, streamItemToMap(it))
	}
	status := canonicalFinishToResponsesStatus(w.finishReason)
	response := map[string]any{
		"id":         w.responseID,
		"object":     "response",
		"created_at": w.createdAt,
		"status":     status,
		"model":      w.model,
		"output":     output,
		"usage":      w.usage,
	}
	evType := "response.completed"
	if status == "incomplete" {
		evType = "response.incomplete"
		response["incomplete_details"] = map[string]any{
			"reason": responsesIncompleteReason(w.finishReason),
		}
	}
	completed := map[string]any{
		"type":     evType,
		"response": response,
	}
	b, _ := json.Marshal(completed)
	return [][]byte{b}
}

type responsesAccumulator struct {
	done          bool
	toolsByOutput map[int]*responseStreamTool
	toolsByItemID map[string]*responseStreamTool
	pendingArgs   []responseToolArgs
	tools         []*responseStreamTool
	frameNumber   uint64
}

type responseStreamTool struct {
	streamTool
	responseToolRef
	args responseArgsState
}

type responseToolRef struct {
	ItemID      string `json:"item_id"`
	OutputIndex *int   `json:"output_index"`
}

func (ref responseToolRef) matches(other responseToolRef) bool {
	return (ref.ItemID != "" && ref.ItemID == other.ItemID) ||
		(ref.OutputIndex != nil && other.OutputIndex != nil && *ref.OutputIndex == *other.OutputIndex)
}

func (ref *responseToolRef) merge(other responseToolRef) error {
	if (ref.ItemID != "" && other.ItemID != "" && ref.ItemID != other.ItemID) ||
		(ref.OutputIndex != nil && other.OutputIndex != nil && *ref.OutputIndex != *other.OutputIndex) {
		return errors.New("responses: conflicting tool item_id and output_index")
	}
	if ref.ItemID == "" {
		ref.ItemID = other.ItemID
	}
	if ref.OutputIndex == nil {
		ref.OutputIndex = other.OutputIndex
	}
	return nil
}

type responseStreamToolItem struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments *string         `json:"arguments"`
	Input     *string         `json:"input"`
	Action    json.RawMessage `json:"action"`
}

func (item responseStreamToolItem) argumentSnapshot() *string {
	if item.Type == "custom_tool_call" && item.Input != nil {
		return item.Input
	}
	if item.Arguments != nil && (item.Type != "web_search_call" || *item.Arguments != "") {
		return item.Arguments
	}
	if hasResponsesValue(item.Action) {
		args := string(compactJSON(item.Action))
		return &args
	}
	return nil
}

type responseArgsKind uint8

const (
	responseArgsDelta responseArgsKind = iota
	responseArgsSnapshot
	responseArgsLegacyCustomDone
)

type responseToolArgs struct {
	responseToolRef
	value *string
	kind  responseArgsKind
	frame uint64
}

func (part responseToolArgs) hasArguments() bool {
	return part.value != nil && (part.kind == responseArgsSnapshot || *part.value != "")
}

type responseArgsState struct {
	value     string
	lastFrame uint64
}

func (s *responseArgsState) apply(part responseToolArgs, initial bool) error {
	if !part.hasArguments() {
		return nil
	}
	next := *part.value
	switch part.kind {
	case responseArgsSnapshot:
		// 迟到的 output_item.added 可能只携带已处理参数的初始前缀。
		if initial && strings.HasPrefix(s.value, next) {
			return nil
		}
		if !strings.HasPrefix(next, s.value) {
			return errors.New("responses: conflicting tool arguments snapshot")
		}
	case responseArgsLegacyCustomDone:
		// 兼容旧供应商在 arguments 中发送完整输入或尾段。
		if strings.HasSuffix(s.value, next) {
			return nil
		}
		if !strings.HasPrefix(next, s.value) {
			next = s.value + next
		}
	default:
		next = s.value + next
	}
	if next != s.value {
		if part.frame < s.lastFrame {
			return errors.New("responses: cannot insert tool arguments before already emitted arguments")
		}
		s.value, s.lastFrame = next, part.frame
	}
	return nil
}

func (a *responsesAccumulator) Feed(data []byte) ([]*public.CanonicalStreamEvent, error) {
	if a.done {
		return nil, errors.New("responses: event after termination")
	}
	var ev struct {
		responseToolRef
		Type      string          `json:"type"`
		Delta     string          `json:"delta"`
		Arguments *string         `json:"arguments"`
		Input     *string         `json:"input"`
		Response  json.RawMessage `json:"response"`
		Item      json.RawMessage `json:"item"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	a.frameNumber++

	switch ev.Type {
	case "response.output_text.delta":
		return []*public.CanonicalStreamEvent{{Type: public.StreamEventTextDelta, Text: ev.Delta}}, nil

	case "response.output_item.added", "response.output_item.done":
		var item responseStreamToolItem
		if err := json.Unmarshal(ev.Item, &item); err != nil {
			return nil, err
		}
		if isResponsesToolCall(item.Type) {
			return a.addTool(item, ev.responseToolRef, ev.Type == "response.output_item.added")
		}
		return nil, nil

	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		return a.addToolArgs(ev.responseToolRef, &ev.Delta, responseArgsDelta)

	case "response.function_call_arguments.done":
		// 标准字段是 arguments；部分供应商用 input 承载完整快照。
		if ev.Arguments != nil {
			return a.addToolArgs(ev.responseToolRef, ev.Arguments, responseArgsSnapshot)
		}
		return a.addToolArgs(ev.responseToolRef, ev.Input, responseArgsSnapshot)

	case "response.custom_tool_call_input.done":
		if ev.Input != nil {
			return a.addToolArgs(ev.responseToolRef, ev.Input, responseArgsSnapshot)
		}
		return a.addToolArgs(ev.responseToolRef, ev.Arguments, responseArgsLegacyCustomDone)

	case "response.completed", "response.incomplete", "response.done":
		var resp struct {
			responsesOutcome
			Output []responseStreamToolItem `json:"output"`
			Error  json.RawMessage          `json:"error"`
		}
		if json.Unmarshal(ev.Response, &resp) != nil || !public.ValidResponsesTerminal(ev.Type, resp.Status, resp.Error) {
			return nil, errors.New("responses: invalid terminal response")
		}
		var events []*public.CanonicalStreamEvent
		// Some providers only include the final tool arguments in response.output.
		for i, item := range resp.Output {
			if !isResponsesToolCall(item.Type) {
				continue
			}
			deltas, err := a.addTool(item, responseToolRef{OutputIndex: &i}, false)
			if err != nil {
				return nil, err
			}
			events = append(events, deltas...)
		}
		if len(a.pendingArgs) != 0 {
			return nil, errors.New("responses: unresolved tool arguments")
		}
		for _, tool := range a.tools {
			if strings.TrimSpace(tool.name) == "" {
				return nil, errors.New("responses: missing tool name")
			}
			// Only fall back to the item ID when no later snapshot can supply a call_id.
			if !tool.started {
				tool.id = firstNonEmpty(tool.id, tool.ItemID)
				if strings.TrimSpace(tool.id) == "" {
					return nil, errors.New("responses: missing tool call ID")
				}
				events = append(events, tool.delta(tool.args.value))
			}
			if tool.toolType == "web_search" && tool.args.value == "" {
				events = append(events, tool.delta("{}"))
			}
			if tool.toolType != "function" || resp.Status == "incomplete" {
				continue
			}
			if parseFunctionArgs(tool.args.value) == nil {
				return nil, errors.New("responses: invalid function arguments")
			}
			if strings.TrimSpace(tool.args.value) == "" {
				events = append(events, tool.delta("{}"))
			}
		}
		a.done = true
		done := &public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: resp.finishReason(len(a.tools) > 0)}
		if resp.Usage != nil {
			u := responsesUsageToCanonical(resp.Usage)
			// Some streams omit the total. An explicit zero must still pass validation.
			if resp.Usage.TotalTokens == nil {
				u.TotalTokens = u.InputTokens + u.OutputTokens
			}
			done.Usage = &u
		}
		return append(events, done), nil

	case "response.failed", "response.error":
		a.done = true
		return []*public.CanonicalStreamEvent{{Type: public.StreamEventError, Text: ev.Delta}}, nil

	default:
		return nil, nil
	}
}

func (a *responsesAccumulator) addTool(item responseStreamToolItem, ref responseToolRef, initial bool) ([]*public.CanonicalStreamEvent, error) {
	if err := ref.merge(responseToolRef{ItemID: item.ID}); err != nil {
		return nil, err
	}
	if ref.ItemID == "" && ref.OutputIndex == nil {
		return nil, errors.New("responses: tool item is missing item_id and output_index")
	}
	tool, err := a.findTool(&ref)
	if err != nil {
		return nil, err
	}
	part := responseToolArgs{responseToolRef: ref, value: item.argumentSnapshot(), kind: responseArgsSnapshot, frame: a.frameNumber}
	if initial && item.Type == "web_search_call" && part.value != nil && *part.value == "{}" {
		part.value = nil // A placeholder must not lock in an empty action before output_item.done.
	}
	ref, args, err := a.reconcileToolArgs(tool, part, initial)
	if err != nil {
		return nil, err
	}
	kind := "function"
	switch item.Type {
	case "custom_tool_call":
		kind = "custom"
	case "web_search_call":
		kind, item.Name = "web_search", "web_search"
	}
	if tool == nil {
		tool = &responseStreamTool{streamTool: streamTool{toolType: kind, index: len(a.tools)}}
		a.tools = append(a.tools, tool)
	} else if tool.toolType != kind ||
		(item.CallID != "" && tool.id != "" && tool.id != item.CallID) ||
		(item.Name != "" && tool.name != "" && tool.name != item.Name) {
		return nil, errors.New("responses: conflicting tool call identity")
	}
	tool.id = firstNonEmpty(tool.id, item.CallID)
	tool.name = firstNonEmpty(tool.name, item.Name)
	return a.publishToolArgs(tool, ref, args), nil
}

func (a *responsesAccumulator) findTool(ref *responseToolRef) (*responseStreamTool, error) {
	tool := a.toolsByItemID[ref.ItemID]
	if ref.OutputIndex != nil {
		if indexed := a.toolsByOutput[*ref.OutputIndex]; indexed != nil {
			if tool != nil && tool != indexed {
				return nil, errors.New("responses: tool item_id and output_index refer to different calls")
			}
			tool = indexed
		}
	}
	if tool != nil {
		if err := ref.merge(tool.responseToolRef); err != nil {
			return nil, err
		}
	}
	return tool, nil
}

func (a *responsesAccumulator) addToolArgs(ref responseToolRef, value *string, kind responseArgsKind) ([]*public.CanonicalStreamEvent, error) {
	part := responseToolArgs{responseToolRef: ref, value: value, kind: kind, frame: a.frameNumber}
	if ref.ItemID == "" && ref.OutputIndex == nil {
		if part.hasArguments() {
			return nil, errors.New("responses: tool arguments are missing item_id and output_index")
		}
		return nil, nil
	}
	tool, err := a.findTool(&part.responseToolRef)
	if err != nil {
		return nil, err
	}
	if tool == nil {
		// 即使没有参数，同时携带两种标识的帧也可能用于关联早到分片。
		if part.hasArguments() || (ref.ItemID != "" && ref.OutputIndex != nil) {
			a.pendingArgs = append(a.pendingArgs, part)
		}
		return nil, nil
	}
	ref, args, err := a.reconcileToolArgs(tool, part, false)
	if err != nil {
		return nil, err
	}
	return a.publishToolArgs(tool, ref, args), nil
}

func (a *responsesAccumulator) reconcileToolArgs(tool *responseStreamTool, part responseToolArgs, initial bool) (responseToolRef, responseArgsState, error) {
	ref := part.responseToolRef
	var args responseArgsState
	if tool != nil {
		args = tool.args
	}
	// 先补齐标识，再从头按到达顺序对账。最早的分片可能只携带刚补齐的标识。
	if ref.ItemID == "" || ref.OutputIndex == nil {
		for _, pending := range a.pendingArgs {
			if ref.matches(pending.responseToolRef) {
				if err := ref.merge(pending.responseToolRef); err != nil {
					return ref, args, err
				}
				if ref.ItemID != "" && ref.OutputIndex != nil {
					break
				}
			}
		}
	}
	replay := func(state responseArgsState) (responseArgsState, error) {
		for _, pending := range a.pendingArgs {
			if !ref.matches(pending.responseToolRef) {
				continue
			}
			if err := ref.merge(pending.responseToolRef); err != nil {
				return state, err
			}
			if err := state.apply(pending, false); err != nil {
				return state, err
			}
		}
		return state, nil
	}
	reconciled, err := replay(args)
	if err == nil {
		err = reconciled.apply(part, initial)
	}
	if err != nil && tool == nil && initial && part.value != nil && *part.value != "" {
		// 登记帧可能提供缓冲增量之前的初始参数。尚未写出时才允许补前缀。
		reconciled, err = replay(responseArgsState{value: *part.value})
	}
	return ref, reconciled, err
}

func (a *responsesAccumulator) publishToolArgs(tool *responseStreamTool, ref responseToolRef, args responseArgsState) []*public.CanonicalStreamEvent {
	if a.toolsByOutput == nil {
		a.toolsByOutput = make(map[int]*responseStreamTool)
		a.toolsByItemID = make(map[string]*responseStreamTool)
	}
	if ref.OutputIndex != nil {
		a.toolsByOutput[*ref.OutputIndex] = tool
	}
	if ref.ItemID != "" {
		a.toolsByItemID[ref.ItemID] = tool
	}
	tool.responseToolRef = ref
	a.pendingArgs = slices.DeleteFunc(a.pendingArgs, func(part responseToolArgs) bool {
		return ref.matches(part.responseToolRef)
	})
	previousLen := len(tool.args.value)
	tool.args = args
	if !tool.started {
		if strings.TrimSpace(tool.id) == "" || strings.TrimSpace(tool.name) == "" {
			return nil
		}
		return []*public.CanonicalStreamEvent{tool.delta(args.value)}
	}
	if len(args.value) == previousLen {
		return nil
	}
	return []*public.CanonicalStreamEvent{tool.delta(args.value[previousLen:])}
}

func (a *responsesAccumulator) Flush() (*public.CanonicalStreamEvent, error) {
	if a.done {
		return nil, nil
	}
	return nil, errors.New("responses: stream ended without terminal event")
}

// ---- 辅助 ----

func parseResponsesInput(raw json.RawMessage) []responsesItem {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []responsesItem{{Type: "message", Role: "user", Content: marshalResponsesParts([]responsesContentPart{{Type: "input_text", Text: s}})}}
	}
	var items []responsesItem
	if json.Unmarshal(raw, &items) == nil {
		return items
	}
	return nil
}

func parseResponsesContentParts(raw json.RawMessage) []responsesContentPart {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []responsesContentPart{{Type: "output_text", Text: s}}
	}
	var parts []responsesContentPart
	if json.Unmarshal(raw, &parts) == nil {
		return parts
	}
	// 单个 content part 对象（如 {"type":"output_text","text":"..."}）。
	var single responsesContentPart
	if json.Unmarshal(raw, &single) == nil {
		return []responsesContentPart{single}
	}
	return nil
}

func responsesImageBlock(part responsesContentPart) public.CanonicalContent {
	block := public.CanonicalContent{Type: "image", ImageURL: part.ImageURL}
	if part.Detail != "" {
		block.Extra = map[string]json.RawMessage{"detail": marshalString(part.Detail)}
	}
	return block
}

// parseResponsesTextContent 把 string 或 content part 数组统一成 Canonical 文本块。
// 额外处理 web_search_call 的 output（web_search_result 数组），把标题/链接/正文透传给
// 下游模型，避免搜索结果内容被吞。
func parseResponsesTextContent(raw json.RawMessage) []public.CanonicalContent {
	parts := parseResponsesContentParts(raw)
	out := make([]public.CanonicalContent, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "":
			if p.Text != "" {
				out = append(out, public.CanonicalContent{Type: "text", Text: p.Text})
			}
		case "input_image", "output_image", "image":
			out = append(out, responsesImageBlock(p))
		case "input_video", "output_video", "video":
			out = append(out, public.CanonicalContent{Type: "video", VideoURL: p.VideoURL})
		case "web_search_result":
			// 搜索结果：合并 title / url / text，确保下游模型能看到搜索内容。
			var sb strings.Builder
			if p.Title != "" {
				sb.WriteString(p.Title)
				sb.WriteString("\n")
			}
			if p.URL != "" {
				sb.WriteString(p.URL)
				sb.WriteString("\n")
			}
			sb.WriteString(p.Text)
			if sb.Len() > 0 {
				out = append(out, public.CanonicalContent{Type: "text", Text: sb.String()})
			}
		}
	}
	return out
}

func responsesToolResult(index int, item responsesItem) public.CanonicalMessage {
	field, raw := "output", item.Output
	if item.Type == "message" || item.Type == "" {
		field, raw = "content", item.Content
	}
	parts := parseResponsesToolOutput(raw)
	msg := public.CanonicalMessage{Role: "tool"}
	if slices.ContainsFunc(parts, func(b public.CanonicalContent) bool { return b.Type == "image" || b.Type == "video" }) {
		msg.MediaToolParam = fmt.Sprintf("input[%d].%s", index, field)
	}
	switch item.Type {
	case "function_call_output", "custom_tool_call_output":
		msg.ToolCallID = item.CallID
	case "message", "":
		msg.ToolCallID = item.ToolCallID
	default: // Inline result belongs to the call itself.
		msg.ToolCallID = firstNonEmpty(item.CallID, item.ID)
	}
	msg.Content = []public.CanonicalContent{{Type: "tool_result", ID: msg.ToolCallID, Content: parts}}
	return msg
}

// 工具结果至少保留一个块；不认识的 JSON 按原文保留为文本。
func parseResponsesToolOutput(raw json.RawMessage) []public.CanonicalContent {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []public.CanonicalContent{{Type: "text", Text: ""}}
	}
	if out := parseResponsesTextContent(raw); len(out) > 0 {
		return out
	}
	// 兜底：无法识别的内容原样透传为文本，避免产出空 tool 消息。
	text := trimmed
	if text[0] == '"' {
		// JSON 字符串字面量：去掉引号与转义。
		var s string
		if json.Unmarshal(raw, &s) == nil {
			text = s
		}
	}
	if strings.TrimSpace(text) == "" {
		return []public.CanonicalContent{{Type: "text", Text: ""}}
	}
	return []public.CanonicalContent{{Type: "text", Text: text}}
}

func responsesMessageToCanonical(item responsesItem, cr *public.CanonicalRequest, index int) (public.CanonicalMessage, bool) {
	cm := public.CanonicalMessage{Role: item.Role}
	skippedReasoning := false
	if cm.Role == "" {
		cm.Role = "user"
	}

	for j, p := range parseResponsesContentParts(item.Content) {
		switch p.Type {
		case "input_text", "output_text", "text", "":
			if p.Text != "" {
				cm.Content = append(cm.Content, public.CanonicalContent{Type: "text", Text: p.Text})
			} else if len(item.ToolCalls) == 0 {
				cr.UnmappedInput = true
			}
		case "input_image", "output_image", "image":
			cm.Content = append(cm.Content, responsesImageBlock(p))
		case "input_video", "output_video", "video":
			cm.Content = append(cm.Content, public.CanonicalContent{Type: "video", VideoURL: p.VideoURL})
		case "reasoning", "summary_text":
			// 思考内容 → thinking 块（reasoning 模型要求回传 reasoning_content）。
			text := responsesReasoningInput(cr, fmt.Sprintf("input[%d].content[%d]", index, j), p.Text, p.Summary, p.Content, p.EncryptedContent)
			if text != "" {
				cm.Content = append(cm.Content, public.CanonicalContent{Type: "thinking", Text: text})
			} else if cm.Role == "assistant" {
				skippedReasoning = true
			}
		default:
			cr.UnmappedInput = true
		}
	}

	// Chat 风格 assistant 消息内嵌 tool_calls：{"role":"assistant","tool_calls":[...]}。
	if item.Role == "assistant" {
		for _, tc := range item.ToolCalls {
			// name 兜底：与 function_call 分支一致，避免空 name 被下游 omitempty
			// 丢弃导致上游 400、Codex 中断。
			name := tc.Function.Name
			if name == "" {
				name = lookupToolName(cr.Tools, tc.ID, "function_call")
			}
			cm.ToolCalls = append(cm.ToolCalls, public.CanonicalToolCall{
				ID:        tc.ID,
				Name:      name,
				Arguments: marshalString(tc.Function.Arguments),
			})
			cm.Content = append(cm.Content, public.CanonicalContent{
				Type:  "tool_use",
				ID:    tc.ID,
				Name:  name,
				Input: parseArgsToInput(tc.Function.Arguments),
			})
		}
	}

	return cm, skippedReasoning
}

func canonicalMessageToResponsesItem(cm public.CanonicalMessage) []responsesItem {
	if cm.Role == "tool" {
		items := make([]responsesItem, 0, len(cm.Content))
		for _, b := range cm.Content {
			if b.Type != "tool_result" {
				continue
			}
			output := marshalString(blocksToText(b.Content))
			for _, part := range b.Content {
				if part.Type == "image" || part.Type == "video" {
					output = marshalResponsesParts(responsesInputParts(b.Content))
					break
				}
			}
			items = append(items, responsesItem{
				Type:   "function_call_output",
				CallID: firstNonEmpty(b.ID, cm.ToolCallID),
				Output: output,
			})
		}
		if len(items) == 0 {
			items = append(items, responsesItem{
				Type:   "function_call_output",
				CallID: cm.ToolCallID,
				Output: marshalString(blocksToText(cm.Content)),
			})
		}
		return items
	}

	var items []responsesItem
	for _, b := range cm.Content {
		if b.Type == "thinking" {
			items = append(items, responsesItem{Type: "reasoning", Summary: marshalResponsesParts([]responsesContentPart{{Type: "summary_text", Text: b.Text}})})
		}
	}
	parts := responsesInputParts(cm.Content)
	if len(parts) > 0 || len(cm.ToolCalls) == 0 && len(items) == 0 {
		items = append(items, responsesItem{
			Type:    "message",
			Role:    cm.Role,
			Content: marshalResponsesParts(parts),
		})
	}
	for _, tc := range cm.ToolCalls {
		items = append(items, responsesItem{
			Type:      "function_call",
			CallID:    tc.ID,
			Name:      tc.Name,
			Arguments: rawToString(tc.Arguments),
		})
	}
	return items
}

func responsesInputParts(blocks []public.CanonicalContent) []responsesContentPart {
	parts := make([]responsesContentPart, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, responsesContentPart{Type: "input_text", Text: b.Text})
		case "image":
			parts = append(parts, responsesContentPart{Type: "input_image", ImageURL: b.ImageURL, Detail: rawToString(b.Extra["detail"])})
		case "video":
			parts = append(parts, responsesContentPart{Type: "input_video", VideoURL: b.VideoURL})
		}
	}
	return parts
}

func marshalResponsesItems(items []responsesItem) json.RawMessage {
	b, _ := json.Marshal(items)
	return b
}

func marshalResponsesParts(parts []responsesContentPart) json.RawMessage {
	b, _ := json.Marshal(parts)
	return b
}

func isResponsesToolCall(kind string) bool {
	return kind == "function_call" || kind == "custom_tool_call" || kind == "web_search_call"
}

// A streaming upstream may omit previously emitted tool calls from its terminal output.
func (resp *responsesOutcome) finishReason(hasTools bool) string {
	switch resp.Status {
	case "completed", "":
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	case "incomplete":
		if resp.IncompleteDetails != nil && resp.IncompleteDetails.Reason == "content_filter" {
			return "content_filter"
		}
		return "length"
	default:
		return resp.Status
	}
}

// canonicalFinishToResponsesStatus 把 canonical finish_reason 映射为 Responses
// 的 status 字段。注意：Responses 的 status 只允许
// completed / failed / in_progress / cancelled / queued / incomplete，
// 绝不能把 tool_calls / stop 等 finish_reason 原样写进 status
// （否则客户端会看到 status="tool_calls" 这种非法值，无法判断是否被截断）。
func canonicalFinishToResponsesStatus(fr string) string {
	switch fr {
	case "length", "content_filter":
		// 命中 max_output_tokens 或内容过滤 → 未完成，配合 incomplete_details 说明原因
		return "incomplete"
	case "failed", "cancelled", "incomplete":
		return fr
	default:
		// stop / tool_calls / "" 等正常结束一律为 completed
		return "completed"
	}
}

// responsesIncompleteReason 由 canonical finish_reason 推导 incomplete_details.reason。
func responsesIncompleteReason(fr string) string {
	if fr == "content_filter" {
		return "content_filter"
	}
	return "max_output_tokens"
}

func responsesUsageToCanonical(u *responsesUsage) public.CanonicalUsage {
	if u == nil {
		return public.CanonicalUsage{CacheReadMissing: true}
	}
	cu := public.CanonicalUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	if u.TotalTokens != nil {
		cu.TotalTokens = *u.TotalTokens
	}
	if cached := u.InputTokensDetails.CachedTokens; cached != nil {
		cu.CachedTokens = *cached
	} else {
		cu.CacheReadMissing = true
	}
	return cu
}

func canonicalToResponsesUsage(cu public.CanonicalUsage) *responsesUsage {
	u := &responsesUsage{
		InputTokens:  cu.InputTokens,
		OutputTokens: cu.OutputTokens,
		TotalTokens:  &cu.TotalTokens,
	}
	if !cu.CacheReadMissing {
		u.InputTokensDetails.CachedTokens = &cu.CachedTokens
	}
	return u
}

func hasResponsesValue(raw json.RawMessage) bool {
	return len(raw) != 0 && string(raw) != "null"
}

func hasEncryptedReasoning(raw json.RawMessage) bool {
	return hasResponsesValue(raw) && string(raw) != `""`
}

func responsesReasoningInput(cr *public.CanonicalRequest, field, text string, summary, content, encrypted json.RawMessage) string {
	// Only this item's ciphertext may be omitted. A different opaque item or
	// provider-managed operation still requires the original Responses request.
	encryptedParam := ""
	if hasEncryptedReasoning(encrypted) {
		encryptedParam = field + ".encrypted_content"
		if encrypted[0] != '"' {
			cr.StatefulInput = true
		}
	}
	if hasResponsesValue(content) && string(compactJSON(content)) != "[]" {
		cr.StatefulInput = true
	}
	if hasResponsesValue(summary) {
		parts := parseResponsesContentParts(summary)
		if parts == nil {
			cr.StatefulInput = true
		}
		for i, p := range parts {
			switch p.Type {
			case "summary_text", "text", "output_text", "":
				text += p.Text
			default:
				cr.StatefulInput = true
			}
			if hasEncryptedReasoning(p.EncryptedContent) {
				if encryptedParam == "" {
					encryptedParam = fmt.Sprintf("%s.summary[%d].encrypted_content", field, i)
				}
				if p.EncryptedContent[0] != '"' {
					cr.StatefulInput = true
				}
			}
			if hasResponsesValue(p.Content) || hasResponsesValue(p.Summary) {
				cr.StatefulInput = true
			}
		}
	}
	if cr.EncryptedReasoningParam == "" {
		cr.EncryptedReasoningParam = encryptedParam
	}
	if strings.TrimSpace(text) == "" {
		if encryptedParam == "" {
			cr.StatefulInput = true
		}
		return ""
	}
	return text
}

func extractResponsesReasoningText(summary json.RawMessage) string {
	parts := parseResponsesContentParts(summary)
	var text string
	for _, p := range parts {
		if p.Text != "" {
			text += p.Text
		}
	}
	return text
}

// hasThinkingBlock 判断 content 中是否已含 thinking 块。
func hasThinkingBlock(content []public.CanonicalContent) bool {
	for _, b := range content {
		if b.Type == "thinking" {
			return true
		}
	}
	return false
}

// lookupToolName 在工具定义里按名称查找工具名（用于 function_call 缺 name 时的兜底）。
// Responses 的 function_call item 理论上应自带 name，但某些客户端可能漏传；
// 此时从请求携带的 tools 定义里找第一个非空工具名作为兜底，避免下游
// Chat 请求因 function.name 为空被 go-openai omitempty 掉导致后端 400。
// 注意：不能只扫 function 类型工具——function_call 完全可能引用 custom 工具
// （如 Codex 的 exec_command），若只认 function 类型会返回空串，导致 name 丢失、
// 上游 400、Codex 中断。因此回退到任意非空工具名。
// 注意：这是兜底逻辑，正常路径应优先用 item.Name。
func lookupToolName(tools []public.CanonicalTool, callID, itemType string) string {
	// 优先按工具类型推断默认名（与 web_search_call / custom_tool_call 分支保持一致）。
	switch itemType {
	case "web_search_call":
		return "web_search"
	case "custom_tool_call":
		return "custom"
	}
	// 从工具定义里取第一个非空工具名作为兜底（function_call 可能引用 custom 工具）。
	for _, t := range tools {
		if t.Name != "" {
			return t.Name
		}
	}
	return ""
}

// extractToolCallArgs 从 web_search_call / custom_tool_call 还原工具调用参数字符串。
// 优先用 item.Input（custom_tool_call 的 Codex 规范字段）或 item.Arguments；
// 否则用 item.Action 的紧凑 JSON（如 {"type":"search","query":"..."}）；
// 都没有则回退为空对象 {}。
func extractToolCallArgs(item responsesItem) string {
	// custom_tool_call 用 input 字段（Codex 规范）。
	if item.Type == "custom_tool_call" && item.Input != nil {
		return *item.Input
	}
	if item.Arguments != "" {
		return item.Arguments
	}
	if hasResponsesValue(item.Action) {
		if b := compactJSON(item.Action); len(b) > 0 {
			return string(b)
		}
	}
	return "{}"
}
