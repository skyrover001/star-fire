package service

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

// Prepare the request once. Same-format routes retain vendor extensions. Only
// translate the subset whose semantics our converters can preserve on replay.
type chatPlan struct {
	canonical         *public.CanonicalRequest
	userFormat        string
	userConv          format.Converter
	raw               json.RawMessage
	temperature, topP json.RawMessage
	native            *public.ExtendedChatRequest
	affinityKey       string
	selection         models.ChatSelection
	replay, translate bool
}

func (p *chatPlan) prepare() error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(p.raw, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("empty request")
	}
	p.replay = true
	if hasHostedChatTool(fields["tools"]) {
		p.replay = false
	}
	for _, k := range []string{"previous_response_id", "conversation", "thread_id", "session", "container", "background", "store", "mcp_servers", "computer"} {
		if v := string(fields[k]); v != "" && v != "null" && v != "false" {
			p.replay = false
		}
	}
	for _, t := range p.canonical.Tools {
		if t.Type != "function" {
			p.replay = false
		}
	}
	// Unknown fields and rich content can still be sent byte-for-byte to a
	// matching protocol. Avoid silently discarding them in another protocol.
	p.translate = p.replay
	var allowed string
	switch p.userFormat {
	case public.FormatOpenAI:
		allowed = "model stream messages max_tokens max_completion_tokens tools tool_choice temperature top_p stop routing max_latency_ms min_stability"
	case public.FormatAnthropic:
		allowed = "model stream messages system tools max_tokens temperature top_p stop_sequences"
	case public.FormatResponses:
		allowed = "model stream input instructions tools max_output_tokens temperature top_p"
	}
	allowedKeys := strings.Fields(allowed)
	for k := range fields {
		if !slices.Contains(allowedKeys, k) {
			p.translate = false
		}
	}
	// The OpenAI SDK uses float32 with omitempty in both directions.
	// Keep the original numbers, including explicit zeros, for translated bodies.
	p.temperature, p.topP = fields["temperature"], fields["top_p"]
	if fields["max_tokens"] != nil && fields["max_completion_tokens"] != nil {
		p.translate = false
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if fields[key] != nil && (p.canonical.MaxTokens == nil || *p.canonical.MaxTokens <= 0) {
			p.translate = false
		}
	}
	if (fields["stop"] != nil || fields["stop_sequences"] != nil) && len(p.canonical.StopSequences) == 0 {
		p.translate = false
	}
	// Only plain text input is portable by default. Preserve extended tool,
	// image/video, thinking and provider-specific metadata on a native route.
	if len(p.canonical.Tools) > 0 || containsVideoInput(p.raw) || fields["tool_choice"] != nil || !portableTextRequest(fields, p.userFormat) {
		p.translate = false
	}
	for _, k := range []string{"routing", "max_latency_ms", "min_stability", "raw_body"} {
		delete(fields, k)
	}
	if p.native != nil && p.native.ReasoningEffort != "" {
		p.translate = false
		fields["reasoning_effort"], _ = json.Marshal(p.native.ReasoningEffort)
	}
	var err error
	p.raw, err = json.Marshal(fields)
	return err
}

func hasHostedChatTool(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return true
	}
	for _, tool := range tools {
		var kind string
		if json.Unmarshal(tool["type"], &kind) != nil || kind == "" || kind == "function" || kind == "custom" {
			continue
		}
		return true
	}
	return false
}

func portableTextRequest(fields map[string]json.RawMessage, protocol string) bool {
	if protocol == public.FormatResponses {
		var text string
		if v := fields["instructions"]; len(v) > 0 && json.Unmarshal(v, &text) != nil {
			return false
		}
		if json.Unmarshal(fields["input"], &text) == nil {
			return true
		}
	}
	var msgs []map[string]json.RawMessage
	key := "messages"
	if protocol == public.FormatResponses {
		key = "input"
	}
	if err := json.Unmarshal(fields[key], &msgs); err != nil {
		return false
	}
	if sys := fields["system"]; len(sys) > 0 && sys[0] != '"' {
		return false
	}
	for i, m := range msgs {
		switch string(m["role"]) {
		case `"user"`, `"assistant"`:
		case `"system"`:
			// Converters lift system messages to the beginning of the request.
			if i != 0 || protocol == public.FormatAnthropic || fields["instructions"] != nil {
				return false
			}
		default:
			return false
		}
		for k := range m {
			if k != "role" && k != "content" && !(k == "type" && string(m[k]) == `"message"`) {
				return false
			}
		}
		var text string
		if json.Unmarshal(m["content"], &text) != nil {
			var parts []map[string]json.RawMessage
			if json.Unmarshal(m["content"], &parts) != nil {
				return false
			}
			for _, part := range parts {
				kind := string(part["type"])
				responsesText := protocol == public.FormatResponses && (kind == `"input_text"` || kind == `"output_text"`)
				if len(part) != 2 || (kind != `"text"` && !responsesText) || json.Unmarshal(part["text"], &text) != nil {
					return false
				}
			}
		}
	}
	return true
}

func (p *chatPlan) supports(c models.ChatCandidate) bool {
	if c.Format != p.userFormat {
		if !p.translate || (c.Format == public.FormatResponses && len(p.canonical.StopSequences) > 0) {
			return false
		}
		if c.Format == public.FormatOpenAI && len(p.canonical.StopSequences) > 4 {
			return false
		}
	}
	_, err := format.GetConverter(c.Format)
	return err == nil
}

func (p *chatPlan) requestBody(c models.ChatCandidate, up format.Converter) (json.RawMessage, error) {
	body := p.raw
	if c.Format != p.userFormat {
		var err error
		body, err = up.BuildUpstreamRequest(p.canonical)
		if err != nil {
			return nil, err
		}
	}
	restoreSampling := c.Format != p.userFormat && (p.temperature != nil || p.topP != nil)
	if c.Format != public.FormatOpenAI && !restoreSampling {
		return body, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if restoreSampling {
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
