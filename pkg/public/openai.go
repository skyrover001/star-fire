package public

import "github.com/sashabaranov/go-openai"

//type OpenAIMessage struct {
//	Role    string `json:"role"`
//	Content string `json:"content"`
//}

//type OpenAIRequest struct {
//	Model            string          `json:"model"`
//	Messages         []OpenAIMessage `json:"messages"`
//	Temperature      float64         `json:"temperature"`
//	TopP             float64         `json:"top_p"`
//	N                int             `json:"n"`
//	Stream           bool            `json:"stream"`
//	Stop             []string        `json:"stop"`
//	MaxTokens        int             `json:"max_tokens"`
//	PresencePenalty  float64         `json:"presence_penalty"`
//	FrequencyPenalty float64         `json:"frequency_penalty"`
//	User             string          `json:"user"`
//}

//type OpenAIChoice struct {
//	Index        int           `json:"index"`
//	FinishReason string        `json:"finish_reason"`
//	Message      OpenAIMessage `json:"message"`
//}
//type OpenAIUsage struct {
//	PromptTokens     int `json:"prompt_tokens"`
//	CompletionTokens int `json:"completion_tokens"`
//	TotalTokens      int `json:"total_tokens"`
//}

//type OpenAIResponse struct {
//	ID      string         `json:"id"`
//	Object  string         `json:"object"`
//	Created int            `json:"created"`
//	Choices []OpenAIChoice `json:"choices"`
//	Usage   OpenAIUsage    `json:"usage"`
//}

type Model struct {
	Name        string       `json:"name"`
	Type        string       `json:"type"`
	Size        string       `json:"size"`
	Arch        string       `json:"arch"`
	Engine      string       `json:"engine"`
	IPPM        float64      `json:"ippm"`  // 输入tokens价格（未命中缓存部分）
	OPPM        float64      `json:"oppm"`  // 输出tokens价格
	CIPPM       float64      `json:"cippm"` // 缓存命中输入tokens价格 (cached input price per million)
	OpenAIModel openai.Model `json:"openai_model"`
	// UpstreamFormat 是该模型上游服务的协议格式（openai | anthropic | responses）。
	// client 上报时从 Backend.Format 读取，server 据此决定把用户请求转成什么格式。
	UpstreamFormat string `json:"upstream_format,omitempty"`
	// Each advertised chat route serves this model at its single IPPM/OPPM/CIPPM quote.
	Routes []ChatRoute `json:"routes,omitempty"`
}

type ChatRoute struct {
	ID         string `json:"id"`
	Generation string `json:"generation"`
	Format     string `json:"format"`
}
