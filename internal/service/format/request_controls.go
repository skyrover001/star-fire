package format

import (
	"encoding/json"
	"star-fire/pkg/public"
)

// Keep the first blocker. Only static descriptions and field paths may reach clients.
func unmapped(cr *public.CanonicalRequest, field, reason string) {
	cr.UnmappedInput = true
	if cr.ConversionParam == "" {
		cr.ConversionParam, cr.ConversionReason = field, reason
	}
}

// Store choices as auto/none/required or a flat, named function. Native requests
// bypass this representation, including provider-specific choice variants.
func readToolChoice(cr *public.CanonicalRequest, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var choice struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Function  struct {
			Name string `json:"name"`
		} `json:"function"`
		DisableParallel *bool `json:"disable_parallel_tool_use"`
	}
	if raw[0] == '"' {
		choice.Type = rawToString(raw)
	} else if json.Unmarshal(raw, &choice) != nil {
		unmapped(cr, "tool_choice", "invalid tool choice")
		return
	}
	if choice.Namespace != "" {
		unmapped(cr, "tool_choice", "namespaced tool choice requires the native protocol")
		return
	}
	if choice.DisableParallel != nil {
		parallel := !*choice.DisableParallel
		cr.ParallelToolCalls = &parallel
	}
	switch choice.Type {
	case "auto", "none", "required":
		cr.ToolChoice = marshalString(choice.Type)
	case "any":
		cr.ToolChoice = marshalString("required")
	case "function", "tool", "custom":
		name := firstNonEmpty(choice.Function.Name, choice.Name)
		if name == "" {
			unmapped(cr, "tool_choice", "named tool choice requires a name")
			return
		}
		cr.ToolChoice, _ = json.Marshal(map[string]string{"type": "function", "name": name})
	default:
		unmapped(cr, "tool_choice", "unsupported tool choice")
	}
}

func chatToolChoice(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		return raw
	}
	var named struct{ Name string }
	_ = json.Unmarshal(raw, &named)
	return map[string]any{"type": "function", "function": map[string]string{"name": named.Name}}
}

func anthropicToolChoice(cr *public.CanonicalRequest) json.RawMessage {
	if len(cr.ToolChoice) == 0 && (cr.ParallelToolCalls == nil || len(cr.Tools) == 0) {
		return nil
	}
	choice := map[string]any{"type": "auto"}
	if len(cr.ToolChoice) > 0 && cr.ToolChoice[0] == '{' {
		_ = json.Unmarshal(cr.ToolChoice, &choice)
		choice["type"] = "tool"
	} else if len(cr.ToolChoice) > 0 {
		kind := rawToString(cr.ToolChoice)
		if kind == "required" {
			kind = "any"
		}
		choice["type"] = kind
	}
	if cr.ParallelToolCalls != nil && choice["type"] != "none" {
		choice["disable_parallel_tool_use"] = !*cr.ParallelToolCalls
	}
	raw, _ := json.Marshal(choice)
	return raw
}

// Thinking retains its original JSON shape for round trips. An effort level is
// an approximation when crossing the budget-based Messages interface.
func reasoningEffort(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] == '"' {
		return rawToString(raw)
	}
	var v struct {
		Type, Effort string
		Budget       int `json:"budget_tokens"`
	}
	_ = json.Unmarshal(raw, &v)
	switch v.Type {
	case "disabled":
		return "none"
	case "enabled", "adaptive":
		switch {
		case v.Budget > 0 && v.Budget <= 1024:
			return "low"
		case v.Budget >= 4096:
			return "high"
		default:
			return "medium"
		}
	}
	return v.Effort
}

// AnthropicThinkingEnabled covers both fixed-budget and adaptive conversions.
func AnthropicThinkingEnabled(raw json.RawMessage) bool {
	effort := reasoningEffort(raw)
	return effort != "" && effort != "none"
}

func responsesReasoning(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var obj struct{ Type string }
	if raw[0] == '{' && json.Unmarshal(raw, &obj) == nil && obj.Type == "" {
		return raw
	}
	if effort := reasoningEffort(raw); effort != "" {
		out, _ := json.Marshal(map[string]string{"effort": effort})
		return out
	}
	return nil
}

func anthropicThinking(raw json.RawMessage, limit int) json.RawMessage {
	var obj struct{ Type string }
	if len(raw) != 0 && raw[0] == '{' && json.Unmarshal(raw, &obj) == nil && obj.Type != "" {
		return raw
	}
	budget := 2048
	switch reasoningEffort(raw) {
	case "":
		return nil
	case "none":
		return json.RawMessage(`{"type":"disabled"}`)
	case "minimal", "low":
		budget = 1024
	case "high", "xhigh", "max":
		budget = 4096
	}
	if limit <= 1024 {
		// A fixed thinking budget must be >=1024 and strictly below max_tokens.
		return json.RawMessage(`{"type":"adaptive"}`)
	}
	out, _ := json.Marshal(map[string]any{"type": "enabled", "budget_tokens": min(budget, limit-1)})
	return out
}

// Registered converters are shared by all requests. Bind declarations to a
// private copy so a caller-defined web_search is still a function on return.
func WithRequestTools(conv Converter, tools []public.CanonicalTool) Converter {
	if tools == nil {
		return conv
	}
	switch conv.(type) {
	case *OpenAIConverter:
		return &OpenAIConverter{tools: tools}
	case *AnthropicConverter:
		return &AnthropicConverter{tools: tools}
	}
	return conv
}

func declaredToolType(tools []public.CanonicalTool, name string) string {
	for _, t := range tools {
		if t.Name == name && t.Type != "" {
			return t.Type
		}
	}
	// A filtered declaration list can be empty. A name alone is not evidence
	// that the backend performed a hosted search.
	if tools != nil && name == "web_search" {
		return "function"
	}
	return inferToolType(name)
}
