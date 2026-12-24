package public

import (
	"bytes"
	"encoding/json"

	"github.com/sashabaranov/go-openai"
)

// ExtendedChatRequest 在 go-openai 标准请求之上，额外承载 SDK 尚未覆盖的
// 思考相关参数。标准字段（含 reasoning_effort、chat_template_kwargs）仍由
// go-openai 的 ChatCompletionRequest 负责，因此升级 SDK 不受影响；这里只
// 补充 SDK 缺失的字段，做到“外包一层”。
type ExtendedChatRequest struct {
	openai.ChatCompletionRequest
	// Thinking 原样透传给后端（例如 Anthropic 风格 {"type":"enabled"} 等），
	// 使用 json.RawMessage 不做结构解析，后端要什么形状就带什么形状。
	Thinking json.RawMessage `json:"thinking,omitempty"`
	// EnableThinking 使用指针以区分“未传”与“显式传 false”。
	EnableThinking *bool `json:"enable_thinking,omitempty"`
	// RawBody 是网关发给 OpenAI 代理的上游请求 JSON，保留 SDK 未覆盖的字段和数值精度。
	// 仅供节点内部转发，不能将 raw_body 包装字段发送给上游。
	RawBody json.RawMessage `json:"raw_body,omitempty"`

	// P1-M2: 路由偏好 + 容忍度（仅 server 消费，不透传给后端）
	// Routing 路由偏好：stability|cost|balanced，空则回退 header/APIKey/config。
	Routing string `json:"routing,omitempty"`
	// MaxLatencyMs 容忍度：最大可接受延迟（ms），0 表示不限制。
	MaxLatencyMs int `json:"max_latency_ms,omitempty"`
	// MinStability 容忍度：最低稳定性分 [0,1]，0 表示不限制。
	MinStability float64 `json:"min_stability,omitempty"`
}

// Chat permits a single string as well as an array, but the SDK only accepts arrays.
type chatStops []string

func (s *chatStops) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var stop string
		if err := json.Unmarshal(data, &stop); err != nil {
			return err
		}
		*s = chatStops{stop}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(s))
}

// The SDK decodes schema enums as []string. Keep arbitrary JSON Schema values
// (including numeric enums) intact at both the gateway and the proxy.
type chatResponseFormat struct {
	Type       openai.ChatCompletionResponseFormatType `json:"type"`
	JSONSchema *struct {
		Name, Description string
		Schema            json.RawMessage
		Strict            bool
	} `json:"json_schema"`
}

func (f *chatResponseFormat) sdk() *openai.ChatCompletionResponseFormat {
	if f == nil {
		return nil
	}
	out := &openai.ChatCompletionResponseFormat{Type: f.Type}
	if s := f.JSONSchema; s != nil {
		out.JSONSchema = &openai.ChatCompletionResponseFormatJSONSchema{
			Name: s.Name, Description: s.Description, Schema: s.Schema, Strict: s.Strict,
		}
	}
	return out
}

// DecodeChatInference leaves gateway-only controls to the shared routing plan.
func DecodeChatInference(data []byte) (openai.ChatCompletionRequest, *bool, error) {
	var in struct {
		openai.ChatCompletionRequest
		Stop           chatStops           `json:"stop"`
		EnableThinking *bool               `json:"enable_thinking"`
		ResponseFormat *chatResponseFormat `json:"response_format"`
	}
	err := json.Unmarshal(data, &in)
	in.ChatCompletionRequest.Stop = in.Stop
	in.ChatCompletionRequest.ResponseFormat = in.ResponseFormat.sdk()
	return in.ChatCompletionRequest, in.EnableThinking, err
}

func (r *ExtendedChatRequest) UnmarshalJSON(data []byte) error {
	type request ExtendedChatRequest
	in := struct {
		*request
		Stop           chatStops           `json:"stop"`
		ResponseFormat *chatResponseFormat `json:"response_format"`
	}{request: (*request)(r), Stop: r.Stop}
	// SDK function parameters are untyped. Preserve large integers for typed engines.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return err
	}
	r.Stop = in.Stop
	r.ResponseFormat = in.ResponseFormat.sdk()
	return nil
}

// ExtraFields 返回 go-openai 未覆盖、需要额外合并进请求体的字段。
func (r *ExtendedChatRequest) ExtraFields() map[string]json.RawMessage {
	extra := make(map[string]json.RawMessage)
	if len(r.Thinking) > 0 {
		extra["thinking"] = r.Thinking
	}
	if r.EnableThinking != nil {
		if b, err := json.Marshal(*r.EnableThinking); err == nil {
			extra["enable_thinking"] = b
		}
	}
	return extra
}

// BuildRequestBody 先用 go-openai 序列化标准请求，再叠加扩展字段，
// 生成最终发给后端的请求体 JSON。当没有扩展字段时，等价于直接序列化
// 标准请求。
func (r *ExtendedChatRequest) BuildRequestBody() ([]byte, error) {
	base, err := json.Marshal(r.ChatCompletionRequest)
	if err != nil {
		return nil, err
	}

	extra := r.ExtraFields()
	if len(extra) == 0 {
		return base, nil
	}

	var merged map[string]json.RawMessage
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for k, v := range extra {
		merged[k] = v
	}
	return json.Marshal(merged)
}
