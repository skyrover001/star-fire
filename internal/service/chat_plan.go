package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/sashabaranov/go-openai"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

var errChatConversion = errors.New("request cannot be represented in the selected backend's formats")

func (p *chatPlan) writeConversionError(c *gin.Context) {
	field, reason := p.conversionParam, p.conversionReason
	if field == "" {
		field = "messages"
		if p.userFormat == public.FormatResponses {
			field = "input"
		}
	}
	if reason == "" {
		reason = "unsupported option or invalid content for cross-protocol conversion"
	}
	p.writeFormatError(c, field, errChatConversion.Error()+": "+field+": "+reason)
}

func (p *chatPlan) writeTierError(c *gin.Context) {
	field := p.canonical.EncryptedReasoningParam
	reason := "no eligible backend in the selected price tier supports native Responses or Chat"
	if !p.supportsFormat(public.FormatOpenAI) {
		param, blocker := p.conversionParam, p.conversionReason
		if p.translate {
			param, blocker = p.formatRestriction(public.FormatOpenAI)
		}
		if param != "" {
			field = param
		}
		reason = "no eligible native Responses backend in the selected price tier; cannot convert this history to Chat"
		if blocker != "" {
			reason += ": " + blocker
		}
	}
	p.writeFormatError(c, field, field+": "+reason)
}

func (p *chatPlan) writeFormatError(c *gin.Context, field, message string) {
	if c.Request.Context().Err() != nil || c.Writer.Written() {
		return
	}
	log.Printf("[chat-conversion] source=%s param=%s reason=%s", p.userFormat, field, message)
	writeAPIErrorParam(c, http.StatusBadRequest, p.userFormat == public.FormatAnthropic, "invalid_request_error", message, &field)
}

// A plan is shared by all attempts. Only a selected supply negotiates a wire format.
type chatPlan struct {
	canonical         *public.CanonicalRequest
	converted         *public.CanonicalRequest
	userFormat        string
	userConv          format.Converter
	raw               json.RawMessage
	temperature, topP json.RawMessage
	native            *openai.ChatCompletionRequest
	affinityKey       string
	observed          models.AffinityEntry
	selection         models.ChatSelection
	replay, translate bool
	replayChat        bool
	retryChatOnly     bool
	mediaToolResult   bool
	orderedSystem     bool
	conversionParam   string
	conversionReason  string
	outputFormat      json.RawMessage
	omitStreamUsage   bool
}

func (p *chatPlan) prepare() error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(p.raw, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("empty request")
	}
	p.selection.Routing, p.selection.MaxLatency, p.selection.MinStability = bodyRoutingFields(fields)
	if p.selection.UnifiedAffinity {
		// The native Chat SDK drops session extensions. Read them before translation.
		explicit := extractConversationKey(&public.CanonicalRequest{Extra: fields})
		p.affinityKey = supplySessionKey(p.selection.UserID, p.canonical, explicit)
		p.selection.SessionKey = p.affinityKey
	}
	// Execution safety and wire compatibility are independent: e.g. a custom
	// tool can be adapted, while a stop sequence can be replayed but not sent to Responses.
	stateful := p.canonical.StatefulInput
	for _, k := range []string{"previous_response_id", "conversation", "thread_id", "session", "container", "background", "store", "mcp_servers", "computer", "web_search_options", "prompt"} {
		if p.userFormat == public.FormatResponses && k == "previous_response_id" && string(fields[k]) == `""` {
			continue
		}
		if k == "mcp_servers" && emptyJSONArray(fields[k]) {
			continue
		}
		if v := string(fields[k]); v != "" && v != "null" && v != "false" {
			stateful = true
			p.conversionParam = k
			p.conversionReason = "provider-managed state or operation requires the native protocol"
			if p.userFormat == public.FormatResponses && (k == "previous_response_id" || k == "conversation") {
				p.conversionReason = "requires native Responses support; alternatively, resend the full history in input without the state reference"
			}
			break
		}
	}
	// Neither omitting ciphertext for Chat nor an empty MCP list makes a
	// request safe to replay after dispatch.
	p.replay = !stateful && !p.encryptedHistory() && p.canonical.HostedSearchNotes == 0 && !emptyJSONArray(fields["mcp_servers"])
	if p.conversionParam == "" {
		p.conversionParam, p.conversionReason = p.canonical.ConversionParam, p.canonical.ConversionReason
	}
	p.translate = !stateful && !p.canonical.UnmappedInput && p.portableMessages()
	block := func(field, reason string) {
		if p.translate {
			p.conversionParam, p.conversionReason = field, reason
		}
		p.translate = false
	}
	if p.native != nil && p.native.ReasoningEffort != "" {
		fields["reasoning_effort"], _ = json.Marshal(p.native.ReasoningEffort)
		p.canonical.Thinking = fields["reasoning_effort"]
	}
	if reason := p.normalizeToolControls(fields); reason != "" {
		p.conversionParam, p.conversionReason = "tool_choice", reason
		return errChatConversion
	}
	if field, reason := p.prepareTools(); reason != "" {
		block(field, reason)
	}
	// Optional provider extensions stay on the native wire. Do not silently drop
	// output constraints or request modes that change the inference contract.
	if raw := fields["output_config"]; p.userFormat != public.FormatAnthropic && raw != nil && string(raw) != "null" {
		block("output_config", "unsupported output configuration")
	}
	for _, k := range []string{"audio", "prediction", "functions", "function_call", "output_format", "logit_bias", "top_logprobs", "grammar", "guided_json"} {
		if raw := fields[k]; raw != nil && string(raw) != "null" {
			block(k, "option requires the native protocol")
		}
	}
	if n := string(fields["n"]); n != "" && n != "null" && n != "1" {
		block("n", "only a single completion can be converted")
	}
	if string(fields["logprobs"]) == "true" {
		block("logprobs", "token probabilities cannot be converted")
	}
	if !textOnly(fields["modalities"]) {
		block("modalities", "only text output can be converted")
	}
	if p.userFormat == public.FormatOpenAI {
		if raw := fields["stream_options"]; raw != nil {
			var opts map[string]json.RawMessage
			if json.Unmarshal(raw, &opts) != nil {
				block("stream_options", "expected an options object")
			} else if len(opts) != 0 {
				v := string(opts["include_usage"])
				if !p.canonical.Stream || len(opts) != 1 || (v != "true" && v != "false") {
					block("stream_options", "only boolean include_usage on a streaming request can be converted")
				}
				p.omitStreamUsage = v == "false"
			}
		}
	}
	if p.translate {
		var ok bool
		p.outputFormat, ok = convertedOutputFormat(p.userFormat, fields)
		if !ok || p.outputFormat != nil && p.canonical.OutputSchema != nil {
			block(p.outputParam(), "invalid or conflicting structured output constraints")
		}
	}
	// The OpenAI SDK uses float32 with omitempty in both directions.
	// Keep the original numbers, including explicit zeros, for translated bodies.
	option := func(key string) json.RawMessage {
		if string(fields[key]) == "null" {
			return nil
		}
		return fields[key]
	}
	p.temperature, p.topP = option("temperature"), option("top_p")
	var limitSet bool
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if option(key) == nil {
			continue
		}
		if limitSet || p.canonical.MaxTokens == nil || *p.canonical.MaxTokens <= 0 {
			block(key, "expected a single positive token limit")
		}
		limitSet = true
	}
	for _, key := range []string{"stop", "stop_sequences"} {
		if raw := option(key); raw != nil && !emptyJSONArray(raw) && (key != p.stopParam() || len(p.canonical.StopSequences) == 0 || slices.Contains(p.canonical.StopSequences, "")) {
			block(key, "expected nonempty stop sequences")
		}
	}
	if slices.ContainsFunc(p.canonical.Tools, func(t public.CanonicalTool) bool { return t.Type != "function" }) {
		// On the Chat wire, optional hosted tools are absent and custom
		// declarations become caller-executed functions. Native is still unsafe.
		p.replayChat = p.replay && p.translate && p.userFormat == public.FormatResponses &&
			p.converted != nil && len(p.converted.Tools) < len(p.canonical.Tools)
		p.replay = false
	}
	for _, k := range []string{"routing", "max_latency_ms", "min_stability", "raw_body"} {
		delete(fields, k)
	}
	var err error
	p.raw, err = json.Marshal(fields)
	return err
}

// Validate known choices against the complete declaration list before any
// conversion-only filtering. Native prompts and MCP servers can supply tools.
func (p *chatPlan) normalizeToolControls(fields map[string]json.RawMessage) string {
	for _, key := range []string{"prompt", "mcp_servers", "previous_response_id", "conversation", "thread_id", "session"} {
		if v := fields[key]; v != nil && string(v) != "null" && string(v) != `""` && string(v) != "false" && !emptyJSONArray(v) {
			return ""
		}
	}
	cr, raw := p.canonical, fields["tool_choice"]
	if optionalToolChoice(raw) || len(cr.ToolChoice) > 0 && optionalToolChoice(cr.ToolChoice) {
		if tools := fields["tools"]; tools == nil || string(tools) == "null" || emptyJSONArray(tools) {
			delete(fields, "tool_choice")
			delete(fields, "parallel_tool_calls")
			cr.ToolChoice, cr.ParallelToolCalls = nil, nil
		}
		return ""
	}
	if string(cr.ToolChoice) == `"required"` {
		if len(cr.Tools) == 0 {
			return "forced tool choice requires at least one declared tool"
		}
		return ""
	}
	var choice struct {
		Type, Name, Namespace string
		Function              struct{ Name string }
	}
	if json.Unmarshal(raw, &choice) != nil || choice.Namespace != "" {
		return ""
	}
	switch {
	case p.userFormat == public.FormatOpenAI && choice.Type == "function":
		choice.Name = choice.Function.Name
	case p.userFormat == public.FormatAnthropic && choice.Type == "tool":
		choice.Type = "function"
	case p.userFormat == public.FormatResponses && (choice.Type == "function" || choice.Type == "custom"):
	default:
		return "" // Unknown native selectors are not ordinary function choices.
	}
	if strings.TrimSpace(choice.Name) == "" {
		return "named tool choice requires a name"
	}
	if !slices.ContainsFunc(cr.Tools, func(t public.CanonicalTool) bool {
		return t.Type == choice.Type && t.Name == choice.Name
	}) {
		return "selected tool must match a declared tool by name and type"
	}
	return ""
}

func (p *chatPlan) prepareTools() (string, string) {
	tools := p.canonical.Tools
	if !p.translate {
		return "", ""
	}
	for i, t := range tools {
		if p.userFormat == public.FormatResponses && optionalResponsesTool(t.Type) {
			// Keep native declarations intact. Neither Chat nor Messages can
			// execute a Responses hosted operation or call a tool container.
			if p.converted == nil {
				cr := *p.canonical
				cr.Tools = make([]public.CanonicalTool, i, len(tools)-1)
				copy(cr.Tools, tools[:i])
				p.converted = &cr
			}
			continue
		}
		if t.Type != "function" && (t.Type != "custom" || p.userFormat != public.FormatResponses) {
			return fmt.Sprintf("tools[%d].type", i), "hosted or unsupported tool requires the native protocol"
		}
		if t.Name == "" {
			return fmt.Sprintf("tools[%d].name", i), "tool requires a name"
		}
		if p.converted != nil {
			p.converted.Tools = append(p.converted.Tools, t)
		}
	}
	cr := p.converted
	if cr == nil {
		cr = p.canonical
	}
	// Clients may send defaults even when tools was absent before filtering.
	if len(cr.Tools) == 0 {
		if !optionalToolChoice(cr.ToolChoice) {
			return "tool_choice", "forced tool choice requires at least one convertible tool"
		}
		if cr.ToolChoice != nil || cr.ParallelToolCalls != nil {
			clean := *cr
			clean.ToolChoice, clean.ParallelToolCalls = nil, nil
			p.converted = &clean
		}
	}
	return "", ""
}

func optionalToolChoice(choice json.RawMessage) bool {
	switch string(choice) {
	case "", "null", `"auto"`, `"none"`:
		return true
	}
	return false
}

func optionalResponsesTool(kind string) bool {
	switch kind {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11", "web_search_2025_08_26",
		"tool_search", "namespace", "file_search", "code_interpreter", "image_generation", "mcp",
		"computer", "computer_use_preview", "local_shell", "shell", "apply_patch":
		return true
	}
	return false
}

func emptyJSONArray(raw json.RawMessage) bool {
	return len(raw) >= 2 && raw[0] == '[' && strings.TrimSpace(string(raw[1:len(raw)-1])) == ""
}

func (p *chatPlan) stopParam() string {
	if p.userFormat == public.FormatAnthropic {
		return "stop_sequences"
	}
	return "stop"
}

func (p *chatPlan) outputParam() string {
	if p.userFormat == public.FormatResponses {
		return "text.format"
	}
	return "response_format"
}

func (p *chatPlan) portableMessages() bool {
	for _, block := range p.canonical.System {
		if block.Type != "text" || block.Text == "" {
			p.conversionParam, p.conversionReason = "messages", "expected nonempty text instructions"
			if p.userFormat == public.FormatAnthropic {
				p.conversionParam = "system"
			} else if p.userFormat == public.FormatResponses {
				p.conversionParam = "instructions"
			}
			return false
		}
	}
	if p.encryptedHistory() && !slices.ContainsFunc(p.canonical.Messages, visibleConversation) {
		p.conversionParam = p.canonical.EncryptedReasoningParam
		p.conversionReason = "encrypted reasoning without visible conversation history requires native Responses"
		return false
	}
	if len(p.canonical.Messages) == 0 {
		p.conversionReason = "expected at least one conversation message"
		return false
	}
	// Only the current assistant turn can supply IDs for the following tool results.
	pending := make(map[string]int)
	messages := p.canonical.Messages
	for i, m := range messages {
		if m.Role != "tool" {
			clear(pending)
		}
		if p.userFormat != public.FormatAnthropic && (m.Role == "system" || m.Role == "developer") {
			p.orderedSystem = true
			if len(m.Content) == 0 || slices.ContainsFunc(m.Content, func(b public.CanonicalContent) bool { return b.Type != "text" || b.Text == "" }) {
				p.conversionParam, p.conversionReason = p.canonical.OrderedRoleParam, "ordered instructions require nonempty text"
				return false
			}
			continue
		}
		if len(m.Content) == 0 || (m.Role != "user" && m.Role != "assistant" && m.Role != "tool") {
			p.conversionReason = "message has no content or an unsupported role"
			return false
		}
		for _, b := range m.Content {
			switch b.Type {
			case "text", "thinking":
				if b.Text == "" {
					p.conversionReason = "empty text or thinking block"
					return false
				}
			case "image", "video":
				if b.Type == "image" && b.ImageURL == "" || b.Type == "video" && b.VideoURL == "" {
					p.conversionReason = "missing or unsupported media source"
					return false
				}
			case "tool_use":
				if m.Role != "assistant" || b.ID == "" || b.Name == "" {
					p.conversionReason = "tool call requires an assistant role, ID and name"
					return false
				}
				pending[b.ID]++
			case "tool_result":
				if m.Role != "tool" || m.ToolCallID == "" {
					p.conversionParam, p.conversionReason = m.MediaToolParam, "tool result requires a matching call ID"
					return false
				}
				for _, part := range b.Content {
					if part.Type == "text" {
						continue
					}
					if !(part.Type == "image" && part.ImageURL != "" || part.Type == "video" && part.VideoURL != "") {
						p.conversionParam, p.conversionReason = m.MediaToolParam, "unsupported tool result content"
						return false
					}
					if pending[m.ToolCallID] != 1 {
						p.conversionParam, p.conversionReason = m.MediaToolParam, "media tool result requires a unique pending call"
						return false
					}
					p.mediaToolResult = true
				}
				if p.userFormat == public.FormatResponses && (pending[m.ToolCallID] != 1 || strings.TrimSpace(m.ToolCallID) == "") {
					p.conversionParam, p.conversionReason = "input", "tool result requires a unique pending call"
					return false
				}
				delete(pending, m.ToolCallID)
				if p.userFormat == public.FormatResponses && len(pending) > 0 && (i+1 == len(messages) || messages[i+1].Role != "tool") {
					p.conversionParam, p.conversionReason = "input", "missing result for a parallel tool call"
					return false
				}
			default:
				p.conversionReason = "unsupported message content block"
				return false
			}
		}
	}
	return true
}

func textOnly(raw json.RawMessage) bool {
	if raw == nil || string(raw) == "null" {
		return true
	}
	var modes []string
	return json.Unmarshal(raw, &modes) == nil && len(modes) == 1 && modes[0] == "text"
}

// Chat nests the schema under json_schema; Responses puts it beside type.
func convertedOutputFormat(source string, fields map[string]json.RawMessage) (json.RawMessage, bool) {
	raw := fields["response_format"]
	if source == public.FormatResponses {
		var text struct{ Format json.RawMessage }
		if fields["text"] != nil && json.Unmarshal(fields["text"], &text) != nil {
			return nil, false
		}
		raw = text.Format
	}
	if raw == nil || string(raw) == "null" {
		return nil, true
	}
	var spec map[string]json.RawMessage
	if json.Unmarshal(raw, &spec) != nil {
		return nil, false
	}
	switch string(spec["type"]) {
	case `"text"`:
		return nil, true
	case `"json_schema"`:
		if source == public.FormatOpenAI {
			var flat map[string]json.RawMessage
			if json.Unmarshal(spec["json_schema"], &flat) != nil || flat == nil {
				return nil, false
			}
			flat["type"] = spec["type"]
			spec = flat
		}
		var name string
		if json.Unmarshal(spec["name"], &name) != nil || strings.TrimSpace(name) == "" || len(spec["schema"]) == 0 || spec["schema"][0] != '{' {
			return nil, false
		}
		if source == public.FormatResponses {
			delete(spec, "type")
			schema, _ := json.Marshal(spec)
			spec = map[string]json.RawMessage{"type": json.RawMessage(`"json_schema"`), "json_schema": schema}
		}
	case `"json_object"`:
	default:
		return nil, false
	}
	out, err := json.Marshal(spec)
	return out, err == nil
}

func visibleConversation(m public.CanonicalMessage) bool {
	if m.Role != "user" && m.Role != "assistant" {
		return false
	}
	return slices.ContainsFunc(m.Content, func(b public.CanonicalContent) bool {
		return b.Type == "text" && strings.TrimSpace(b.Text) != "" || b.Type == "image" || b.Type == "video" || b.Type == "tool_use"
	})
}

func (p *chatPlan) encryptedHistory() bool {
	return p.userFormat == public.FormatResponses && p.canonical.EncryptedReasoningParam != ""
}

func (p *chatPlan) encryptedHistoryFormats() public.ChatFormats {
	formats := public.ChatFormats{public.FormatResponses}
	if p.supportsFormat(public.FormatOpenAI) {
		formats[1] = public.FormatOpenAI
	}
	return formats
}

// Never reintroduce hosted operations that were stripped from a dispatched request.
func (p *chatPlan) prepareRetry(sent string) bool {
	if p.replay {
		return true
	}
	if p.replayChat && sent == public.FormatOpenAI {
		p.retryChatOnly = true
		return true
	}
	return false
}

func (p *chatPlan) selectFormat(c models.ChatCandidate) (models.ChatCandidate, bool) {
	formats := c.Formats
	if formats[0] == "" {
		if !public.IsValidFormat(c.Format) {
			return c, false
		}
		formats = public.NewChatFormats([]string{c.Format})
	}
	bestScore := int(^uint(0) >> 1)
	selected := ""
	for _, target := range formats.List() {
		score := p.formatDistance(target)
		if score >= bestScore || !p.supportsFormat(target) {
			continue
		}
		selected, bestScore = target, score
	}
	if selected == "" {
		if p.translate {
			// Report the closest wire format's blocker only after negotiation fails.
			for _, target := range formats.List() {
				if score := p.formatDistance(target); score < bestScore {
					p.conversionParam, p.conversionReason = p.formatRestriction(target)
					bestScore = score
				}
			}
		}
		return c, false
	}
	c.Format = selected
	return c, true
}

func (p *chatPlan) formatDistance(target string) int {
	if p.userFormat == target {
		return 0
	}
	if target == public.FormatOpenAI {
		if p.mediaToolResult {
			return 3 // Only use text placeholders if no compatible format preserves the media.
		}
		return 1
	}
	if p.userFormat == public.FormatOpenAI && target == public.FormatResponses {
		return 1
	}
	return 2
}

func (p *chatPlan) supports(c models.ChatCandidate) bool {
	_, ok := p.selectFormat(c)
	return ok
}

func (p *chatPlan) formatRestriction(target string) (string, string) {
	switch target {
	case public.FormatResponses:
		if len(p.canonical.StopSequences) > 0 {
			return p.stopParam(), "Responses does not support stop sequences"
		}
	case public.FormatOpenAI:
		if len(p.canonical.StopSequences) > 4 {
			return p.stopParam(), "Chat accepts at most four stop sequences"
		}
	case public.FormatAnthropic:
		if p.encryptedHistory() {
			return p.canonical.EncryptedReasoningParam, "encrypted reasoning history can only fall back to Chat"
		}
		if p.canonical.HostedSearchNotes != 0 {
			return "input", "completed web search history without results can only fall back to Chat"
		}
		if p.orderedSystem {
			return p.canonical.OrderedRoleParam, "Messages cannot preserve mid-conversation instructions"
		}
		if p.outputFormat != nil {
			return p.outputParam(), "structured output constraints cannot be preserved in Messages"
		}
		cr := p.upstreamRequest(target)
		if format.AnthropicThinkingEnabled(cr.Thinking) {
			if !optionalToolChoice(cr.ToolChoice) {
				return "tool_choice", "Messages thinking does not support forced tool use"
			}
			var value float64
			if p.temperature != nil && (json.Unmarshal(p.temperature, &value) != nil || value != 1) {
				return "temperature", "Messages thinking requires temperature 1 or omission"
			}
			if p.topP != nil && (json.Unmarshal(p.topP, &value) != nil || value < 0.95 || value > 1) {
				return "top_p", "Messages thinking requires top_p between 0.95 and 1 or omission"
			}
		}
	}
	return "", ""
}

func (p *chatPlan) supportsFormat(target string) bool {
	if p.retryChatOnly && target != public.FormatOpenAI {
		return false
	}
	if target != p.userFormat {
		if !p.translate {
			return false
		}
		if _, reason := p.formatRestriction(target); reason != "" {
			return false
		}
	}
	_, err := format.GetConverter(target)
	return err == nil
}

func (p *chatPlan) upstreamRequest(target string) *public.CanonicalRequest {
	if target != p.userFormat && p.converted != nil {
		return p.converted
	}
	return p.canonical
}

func (p *chatPlan) requestBody(c models.ChatCandidate, up format.Converter) (json.RawMessage, error) {
	body := p.raw
	if c.Format != p.userFormat {
		cr := p.upstreamRequest(c.Format)
		if skipped := len(p.canonical.Tools) - len(cr.Tools); skipped > 0 {
			log.Printf("[chat-conversion] source=%s target=%s skipped_optional_tools=%d", p.userFormat, c.Format, skipped)
		}
		var err error
		body, err = up.BuildUpstreamRequest(cr)
		if err != nil {
			return nil, err
		}
		if cr.HostedSearchNotes > 0 {
			log.Printf("[chat-conversion] source=%s target=%s hosted_search_notes=%d", p.userFormat, c.Format, cr.HostedSearchNotes)
		}
	}
	restoreControls := c.Format != p.userFormat && (p.temperature != nil || p.topP != nil || p.outputFormat != nil || p.canonical.OutputSchema != nil)
	if c.Format != public.FormatOpenAI && !restoreControls {
		return body, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if restoreControls {
		if schema := p.canonical.OutputSchema; schema != nil {
			// Messages schemas are enforced and unnamed. Both OpenAI APIs require a name.
			spec := map[string]any{"name": "response", "strict": true, "schema": schema}
			if c.Format == public.FormatResponses {
				spec["type"] = "json_schema"
				fields["text"], _ = json.Marshal(map[string]any{"format": spec})
			} else {
				fields["response_format"], _ = json.Marshal(map[string]any{"type": "json_schema", "json_schema": spec})
			}
		} else if p.outputFormat != nil {
			if c.Format == public.FormatResponses {
				fields["text"], _ = json.Marshal(map[string]json.RawMessage{"format": p.outputFormat})
			} else {
				fields["response_format"] = p.outputFormat
			}
		}
		if p.temperature != nil {
			fields["temperature"] = p.temperature
		}
		if p.topP != nil {
			fields["top_p"] = p.topP
		}
		if c.Format != public.FormatOpenAI {
			return json.Marshal(fields)
		}
	}
	if p.canonical.Stream {
		opts := map[string]json.RawMessage{}
		if v := fields["stream_options"]; len(v) > 0 && string(v) != "null" {
			if err := json.Unmarshal(v, &opts); err != nil {
				return nil, err
			}
		}
		opts["include_usage"] = json.RawMessage("true")
		fields["stream_options"], _ = json.Marshal(opts)
	}
	if c.Node != nil && !strings.EqualFold(c.Model.Engine, "ollama") {
		// The node reads typed fields for dispatch and raw_body for passthrough.
		raw, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		fields["raw_body"] = raw
	}
	return json.Marshal(fields)
}
