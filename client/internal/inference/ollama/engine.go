package ollama

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
	"star-fire/pkg/public"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/ollama/ollama/api"
	"github.com/ollama/ollama/types/model"
	"github.com/sashabaranov/go-openai"
)

type discoveredModel struct {
	digest    string
	kind      string
	available bool
}

type Engine struct {
	client    *api.Client
	models    map[string]discoveredModel
	modelsMu  sync.RWMutex
	ollamaURL string
}

func NewEngine(ctx context.Context, ollamaURL string, conf *config.Config) (*Engine, error) {
	engine := &Engine{
		ollamaURL: ollamaURL,
	}

	if err := engine.Initialize(ctx, conf); err != nil {
		return nil, err
	}
	return engine, nil
}

func (e *Engine) Name() string {
	return "ollama"
}

func (e *Engine) Format() string {
	return "openai"
}

func (e *Engine) Initialize(ctx context.Context, conf *config.Config) error {
	httpClient := &http.Client{
		Timeout:       3600 * time.Second,
		CheckRedirect: inference.StopRedirect,
	}

	ollamaURL, err := url.Parse(e.ollamaURL)
	if err != nil {
		return fmt.Errorf("invalid Ollama URL: %w", err)
	}
	e.client = api.NewClient(ollamaURL, httpClient)
	if conf != nil && conf.DesktopInventory {
		return nil // Live discovery probes availability and retries on subsequent refreshes.
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := e.client.Heartbeat(timeoutCtx); err != nil {
		return fmt.Errorf("can not connect to ollama engine: %w", err)
	}
	if _, err := e.ListModels(ctx, conf); err != nil {
		log.Printf("alert: load models error: %v", err)
	}

	return nil
}

func (e *Engine) ListModels(ctx context.Context, _ *config.Config) ([]*public.Model, error) {
	downloaded, err := e.client.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("get ollama downloaded models error: %w", err)
	}
	running := make(map[string]bool)
	runningResp, err := e.client.ListRunning(ctx)
	if err != nil {
		log.Printf("get ollama running models error: %v", err)
	} else {
		for _, m := range runningResp.Models {
			running[m.Name] = true
		}
	}

	// Capabilities follow the manifest digest. Residency is sampled on every refresh.
	e.modelsMu.RLock()
	previous := e.models
	e.modelsMu.RUnlock()
	next := make(map[string]discoveredModel, len(downloaded.Models))
	inventory := make([]*public.Model, 0, len(downloaded.Models))
	for _, m := range downloaded.Models {
		entry := previous[m.Name]
		if m.Digest == "" || entry.digest != m.Digest {
			kind, err := e.modelKind(ctx, m.Name)
			if err != nil {
				log.Printf("skipping Ollama model %q: %v", m.Name, err)
				continue
			}
			entry = discoveredModel{digest: m.Digest, kind: kind}
		}
		entry.available = entry.kind == "embedding" || running[m.Name]
		next[m.Name] = entry
		if entry.available {
			inventory = append(inventory, &public.Model{
				Name: m.Name, Type: entry.kind, Size: fmt.Sprint(m.Size), Engine: e.Name(), Arch: m.Details.QuantizationLevel,
			})
		}
	}
	e.modelsMu.Lock()
	e.models = next
	e.modelsMu.Unlock()
	return inventory, nil
}

func (e *Engine) modelKind(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := e.client.Show(ctx, &api.ShowRequest{Model: name, Name: name})
	if err != nil {
		return "", err
	}
	switch {
	case slices.Contains(info.Capabilities, model.CapabilityCompletion):
		return "LLM", nil
	case slices.Contains(info.Capabilities, model.CapabilityEmbedding):
		return "embedding", nil
	case len(info.Capabilities) != 0:
		return "", fmt.Errorf("unsupported Ollama capabilities %v", info.Capabilities)
	}
	// Older Ollama versions omit capabilities. Keep this fallback aligned with the desktop.
	lower := strings.ToLower(name)
	for _, key := range []string{"bge-large", "bge-base", "bge-small", "bge-m3", "all-minilm", "all-mpnet",
		"paraphrase-multilingual", "multilingual-e5", "e5-large", "e5-base", "e5-small",
		"embed", "sentence", "semantic", "similarity", "retrieval", "rerank", "vector", "encode"} {
		if strings.Contains(lower, key) {
			return "embedding", nil
		}
	}
	return "LLM", nil
}

// 添加转换函数
func convertOpenAIToolToOllama(openaiTool openai.Tool) (api.Tool, error) {
	ollamaTool := api.Tool{
		Type: "function", // OpenAI 的 ToolType 是字符串类型，直接使用 "function"
		Function: api.ToolFunction{
			Name:        openaiTool.Function.Name,
			Description: openaiTool.Function.Description,
		},
	}

	// 转换 Parameters
	if openaiTool.Function.Parameters != nil {
		// 将 OpenAI 的 Parameters 转换为 JSON 再解析到 Ollama 格式
		paramBytes, err := json.Marshal(openaiTool.Function.Parameters)
		if err != nil {
			return api.Tool{}, fmt.Errorf("marshal parameters error: %v", err)
		}

		var paramMap map[string]interface{}
		if err := json.Unmarshal(paramBytes, &paramMap); err != nil {
			return api.Tool{}, fmt.Errorf("unmarshal parameters error: %v", err)
		}

		// 设置基本类型
		if typeVal, ok := paramMap["type"].(string); ok {
			ollamaTool.Function.Parameters.Type = typeVal
		} else {
			ollamaTool.Function.Parameters.Type = "object" // 默认值
		}

		// 设置 Required 字段
		if requiredVal, ok := paramMap["required"].([]interface{}); ok {
			required := make([]string, len(requiredVal))
			for i, req := range requiredVal {
				if reqStr, ok := req.(string); ok {
					required[i] = reqStr
				}
			}
			ollamaTool.Function.Parameters.Required = required
		}

		// 设置 Properties 字段
		if propertiesVal, ok := paramMap["properties"].(map[string]interface{}); ok {
			properties := make(map[string]struct {
				Type        api.PropertyType `json:"type"`
				Items       any              `json:"items,omitempty"`
				Description string           `json:"description"`
				Enum        []any            `json:"enum,omitempty"`
			})

			for propName, propVal := range propertiesVal {
				if propMap, ok := propVal.(map[string]interface{}); ok {
					property := struct {
						Type        api.PropertyType `json:"type"`
						Items       any              `json:"items,omitempty"`
						Description string           `json:"description"`
						Enum        []any            `json:"enum,omitempty"`
					}{}

					// 设置类型
					if typeVal, ok := propMap["type"]; ok {
						if typeStr, ok := typeVal.(string); ok {
							property.Type = api.PropertyType([]string{typeStr})
						} else if typeSlice, ok := typeVal.([]interface{}); ok {
							types := make([]string, len(typeSlice))
							for i, t := range typeSlice {
								if tStr, ok := t.(string); ok {
									types[i] = tStr
								}
							}
							property.Type = api.PropertyType(types)
						}
					}

					// 设置描述
					if descVal, ok := propMap["description"].(string); ok {
						property.Description = descVal
					}

					// 设置枚举
					if enumVal, ok := propMap["enum"].([]interface{}); ok {
						property.Enum = enumVal
					}

					// 设置 Items
					if itemsVal, ok := propMap["items"]; ok {
						property.Items = itemsVal
					}

					properties[propName] = property
				}
			}

			// 类型转换：将 map[string]struct{...} 转换为 map[string]api.ToolProperty
			toolProperties := make(map[string]api.ToolProperty)
			for key, value := range properties {
				toolProperties[key] = api.ToolProperty{
					Type:        value.Type,
					Items:       value.Items,
					Description: value.Description,
					Enum:        value.Enum,
				}
			}
			ollamaTool.Function.Parameters.Properties = toolProperties
		}

		// 设置其他字段
		if defsVal, ok := paramMap["$defs"]; ok {
			ollamaTool.Function.Parameters.Defs = defsVal
		}

		if itemsVal, ok := paramMap["items"]; ok {
			ollamaTool.Function.Parameters.Items = itemsVal
		}
	}

	return ollamaTool, nil
}

func (e *Engine) HandleChat(ctx context.Context, fingerprint string,
	request *public.ExtendedChatRequest, responseConn *websocket.Conn) error {
	// think 开关
	think := &api.ThinkValue{}
	if strings.Contains(request.Model, "qwen") || strings.Contains(request.Model, "DeepSeek v3.1") || strings.Contains(request.Model, "DeepSeek v3.2-exp") {
		// qwen系列 支持think 开关的用 enable_thinking (true | false) ，需要将openai API reasoning_effort
		if request.ReasoningEffort == "none" || request.ReasoningEffort == "" {
			think.Value = false
		} else {
			think.Value = true
		}
	}
	// 前端显式传了 enable_thinking 时以其为准
	if request.EnableThinking != nil {
		think.Value = *request.EnableThinking
	}
	if strings.Contains(request.Model, "Doubao-seed-1-6") || strings.Contains(request.Model, "gpt-5.1") {
		think.Value = request.ReasoningEffort
	}
	ollamaReq := &api.ChatRequest{
		Model:    request.Model,
		Stream:   &request.Stream,
		Messages: convertToOllamaMessages(request.Messages),
		Options: map[string]interface{}{
			"temperature": request.Temperature,
			"top_p":       request.TopP,
			"max_tokens": func() int {
				if request.MaxCompletionTokens > 0 {
					return request.MaxCompletionTokens
				}
				return request.MaxTokens
			}(),
			"reasoning_effort": request.ReasoningEffort,
			"stream_options":   map[string]interface{}{},
			//"num_predict":      -1,
		},
		Think: think,
		Tools: make([]api.Tool, 0, len(request.Tools)),
	}
	for _, tool := range request.Tools {
		ollamaTool, err := convertOpenAIToolToOllama(tool)
		if err != nil {
			log.Printf("convert tool error: %v", err)
			continue
		}
		ollamaReq.Tools = append(ollamaReq.Tools, ollamaTool)
	}

	var thinkingStarted bool
	var writeErr error
	respFunc := func(resp api.ChatResponse) error {
		if request.Stream {
			openAIStreamResp := convertToOpenAIStreamResponse(&resp, fingerprint, &thinkingStarted)
			err := responseConn.WriteJSON(public.WSMessage{
				Type:        public.MESSAGE_STREAM,
				Content:     openAIStreamResp,
				FingerPrint: fingerprint,
			})
			if err != nil {
				writeErr = err
				log.Printf("send message with websocket error: %v", err)
				return err
			}
		} else if resp.Done {
			openAIResp := convertToOpenAIResponse(&resp, fingerprint)
			err := responseConn.WriteJSON(public.WSMessage{
				Type:        public.MESSAGE,
				Content:     openAIResp,
				FingerPrint: fingerprint,
			})
			if err != nil {
				writeErr = err
				log.Printf("send message with websocket error: %v", err)
				return err
			}
			writeErr = responseConn.WriteJSON(public.WSMessage{
				Type:        public.CLOSE,
				Content:     nil,
				FingerPrint: fingerprint,
			})
			return writeErr
		}

		return nil
	}

	err := e.client.Chat(ctx, ollamaReq, respFunc)
	if writeErr != nil {
		return writeErr
	}
	if err != nil {
		return inference.Failure(ctx, responseConn, fingerprint, public.OriginNode, "local_inference_error", "Ollama chat failed", err)
	}

	return nil
}

func convertToOllamaMessages(messages []openai.ChatCompletionMessage) []api.Message {
	ollamaMessages := make([]api.Message, len(messages))
	index := 0
	for i, msg := range messages {
		ollamaMessage := api.Message{
			Role:    msg.Role,
			Content: msg.Content,
		}

		// 处理多媒体内容（包括图片）
		if len(msg.MultiContent) > 0 {
			var images []api.ImageData
			var textContent string

			for _, part := range msg.MultiContent {
				if part.Type == openai.ChatMessagePartTypeText {
					if textContent != "" {
						textContent += "\n"
					}
					textContent += part.Text
				} else if part.Type == openai.ChatMessagePartTypeImageURL && part.ImageURL != nil {
					imageURL := part.ImageURL.URL
					if strings.HasPrefix(imageURL, "data:image/") {
						// 提取 base64 部分
						if commaIndex := strings.Index(imageURL, ","); commaIndex != -1 {
							base64Data := imageURL[commaIndex+1:]
							// 解码 base64 为二进制数据
							if decodedData, err := base64.StdEncoding.DecodeString(base64Data); err == nil {
								images = append(images, decodedData)
							}
						}
					}
				}
			}

			ollamaMessage.Content = textContent
			ollamaMessage.Images = images
		}

		//fmt.Println("function call:", msg.FunctionCall)
		//fmt.Println("tool calls:", msg.ToolCalls)

		// 处理 msg.ToolCalls（新版 OpenAI API 格式，智能体客户端如 hermes/opencode 使用）
		if len(msg.ToolCalls) > 0 {
			ollamaMessage.ToolCalls = make([]api.ToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				var args api.ToolCallFunctionArguments
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
					log.Printf("failed to unmarshal tool call arguments: %v", err)
					args = make(api.ToolCallFunctionArguments)
				}
				ollamaMessage.ToolCalls = append(ollamaMessage.ToolCalls, api.ToolCall{
					Function: api.ToolCallFunction{
						Index:     index,
						Name:      tc.Function.Name,
						Arguments: args,
					},
				})
				index++
			}
		} else if msg.FunctionCall != nil {
			// 处理已弃用的 FunctionCall 格式（向后兼容）
			ollamaMessage.ToolCalls = make([]api.ToolCall, 0, 1)
			var args api.ToolCallFunctionArguments
			if err := json.Unmarshal([]byte(msg.FunctionCall.Arguments), &args); err != nil {
				log.Printf("failed to unmarshal function call arguments: %v", err)
				args = make(api.ToolCallFunctionArguments)
			}
			ollamaMessage.ToolCalls = append(ollamaMessage.ToolCalls, api.ToolCall{
				Function: api.ToolCallFunction{
					Index:     index,
					Name:      msg.FunctionCall.Name,
					Arguments: args,
				},
			})
			index++
		}

		ollamaMessages[i] = ollamaMessage
	}
	return ollamaMessages
}

func convertToOpenAIStreamResponse(resp *api.ChatResponse, fingerprint string, thinkingStarted *bool) openai.ChatCompletionStreamResponse {
	var finishReason openai.FinishReason
	if resp.Done {
		if len(resp.Message.ToolCalls) > 0 {
			finishReason = openai.FinishReasonToolCalls
		} else {
			finishReason = openai.FinishReasonStop
		}
	}
	content := ""
	// 🔥 关键：只在第一次有 thinking 时添加开始标签
	if resp.Message.Thinking != "" {
		if !*thinkingStarted {
			content = "<think>\n"
			*thinkingStarted = true
		}
		content += resp.Message.Thinking
	}

	// 如果 thinking 结束，content 开始
	if resp.Message.Content != "" && *thinkingStarted && resp.Message.Thinking == "" {
		// thinking 刚结束，添加结束标签
		content = "\n</think>\n\n" + resp.Message.Content
		*thinkingStarted = false
	} else if resp.Message.Content != "" {
		content += resp.Message.Content
	}

	realResp := openai.ChatCompletionStreamResponse{
		ID:      fingerprint,
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   resp.Model,
		Choices: []openai.ChatCompletionStreamChoice{
			{
				Index: 0,
				Delta: openai.ChatCompletionStreamChoiceDelta{
					Content: content,
					Role: func() string {
						if !resp.Done {
							return "assistant"
						}
						return ""
					}(),
					ToolCalls: func() []openai.ToolCall {
						if len(resp.Message.ToolCalls) > 0 {
							toolCalls := make([]openai.ToolCall, len(resp.Message.ToolCalls))
							for i, tc := range resp.Message.ToolCalls {
								toolCalls[i] = openai.ToolCall{
									Index: &i,
									ID:    fmt.Sprintf("toolcall-%d", i),
									Type:  "function",
									Function: openai.FunctionCall{
										Name: tc.Function.Name,
										Arguments: func() string {
											argsBytes, err := json.Marshal(tc.Function.Arguments)
											if err != nil {
												return ""
											}
											return string(argsBytes)
										}(),
									},
								}
							}
							return toolCalls
						}
						return nil
					}(),
				},
				FinishReason: finishReason,
			},
		},
	}
	if resp.Done {
		realResp.Usage = &openai.Usage{
			PromptTokens:     resp.PromptEvalCount,
			CompletionTokens: resp.EvalCount,
			TotalTokens:      resp.PromptEvalCount + resp.EvalCount,
		}
	}
	return realResp
}

func convertToOpenAIResponse(resp *api.ChatResponse, fingerprint string) openai.ChatCompletionResponse {
	realResp := openai.ChatCompletionResponse{
		ID:      fingerprint,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   resp.Model,
		Choices: []openai.ChatCompletionChoice{
			{
				Index: 0,
				Message: openai.ChatCompletionMessage{
					Role:    resp.Message.Role,
					Content: resp.Message.Content,
					FunctionCall: func() *openai.FunctionCall {
						fmt.Println("function call:", resp.Message.ToolCalls)
						if len(resp.Message.ToolCalls) > 0 {
							tc := resp.Message.ToolCalls[0]
							return &openai.FunctionCall{
								Name: tc.Function.Name,
								Arguments: func() string {
									argsBytes, err := json.Marshal(tc.Function.Arguments)
									if err != nil {
										return ""
									}
									return string(argsBytes)
								}(),
							}
						}
						return nil
					}(),
					ToolCalls: func() []openai.ToolCall {
						fmt.Println("tool calls:", resp.Message.ToolCalls)
						if len(resp.Message.ToolCalls) > 0 {
							toolCalls := make([]openai.ToolCall, len(resp.Message.ToolCalls))
							for i, tc := range resp.Message.ToolCalls {
								toolCalls[i] = openai.ToolCall{
									Index: &i,
									ID:    fmt.Sprintf("toolcall-%d", i),
									Type:  "function",
									Function: openai.FunctionCall{
										Name: tc.Function.Name,
										Arguments: func() string {
											argsBytes, err := json.Marshal(tc.Function.Arguments)
											if err != nil {
												return ""
											}
											return string(argsBytes)
										}(),
									},
								}
							}
							return toolCalls
						}
						return nil
					}(),
				},
				FinishReason: func() openai.FinishReason {
					if len(resp.Message.ToolCalls) > 0 {
						return openai.FinishReasonToolCalls
					}
					return openai.FinishReasonStop
				}(),
			},
		},
	}
	if resp.Done {
		realResp.Usage = openai.Usage{
			PromptTokens:     resp.PromptEvalCount,
			CompletionTokens: resp.EvalCount,
			TotalTokens:      resp.PromptEvalCount + resp.EvalCount,
		}
	}
	return realResp
}

func (e *Engine) HandleEmbedding(ctx context.Context, fingerprint string,
	request *openai.EmbeddingRequest, responseConn *websocket.Conn) error {
	log.Printf("handle embedding request [%s]: model=%s", fingerprint, request.Model)

	// 使用Ollama的embedding API
	var inputTexts []string

	// 处理不同类型的输入
	switch input := request.Input.(type) {
	case string:
		inputTexts = []string{input}
	case []string:
		inputTexts = input
	case []interface{}:
		for _, item := range input {
			if str, ok := item.(string); ok {
				inputTexts = append(inputTexts, str)
			}
		}
	default:
		return inference.Failure(ctx, responseConn, fingerprint, public.OriginNode, "invalid_request", "unsupported input type for embedding", nil)
	}

	// 为每个输入文本生成embedding
	var embeddings []openai.Embedding
	for i, text := range inputTexts {
		// 使用Ollama的embed API
		embedReq := &api.EmbedRequest{
			Model: string(request.Model),
			Input: text,
		}

		embedResp, err := e.client.Embed(ctx, embedReq)
		if err != nil {
			return inference.Failure(ctx, responseConn, fingerprint, public.OriginNode, "local_inference_error", "Ollama embedding failed", err)
		}
		if len(embedResp.Embeddings) == 0 {
			return inference.Failure(ctx, responseConn, fingerprint, public.OriginNode, "local_inference_error", "empty Ollama embedding response", nil)
		}

		embedding := openai.Embedding{
			Object:    "embedding",
			Index:     i,
			Embedding: embedResp.Embeddings[0], // Ollama返回���embedding向量
		}
		embeddings = append(embeddings, embedding)
	}

	// 构造OpenAI格式的响应
	response := openai.EmbeddingResponse{
		Object: "list",
		Model:  openai.EmbeddingModel(request.Model),
		Data:   embeddings,
		Usage: openai.Usage{
			PromptTokens: calculateInputTokens(inputTexts),
			TotalTokens:  calculateInputTokens(inputTexts),
		},
	}

	log.Printf("[%s] receive embedding response", fingerprint)
	err := responseConn.WriteJSON(public.WSMessage{
		Type:        public.EMBEDDING_RESPONSE,
		Content:     response,
		FingerPrint: fingerprint,
	})

	if err != nil {
		log.Printf("[%s] send embedding response error: %v", fingerprint, err)
		return err
	}

	log.Printf("[%s] send close message", fingerprint)
	err = responseConn.WriteJSON(public.WSMessage{
		Type:        public.CLOSE,
		Content:     nil,
		FingerPrint: fingerprint,
	})
	log.Printf("[%s] send close message success", fingerprint)
	return err
}

func (e *Engine) SupportsEmbedding(modelName string) bool {
	e.modelsMu.RLock()
	defer e.modelsMu.RUnlock()
	return e.models[modelName].kind == "embedding"
}

func (e *Engine) SupportsModel(modelName string, _ *config.Config) bool {
	e.modelsMu.RLock()
	defer e.modelsMu.RUnlock()
	return e.models[modelName].available
}

// calculateInputTokens 估算输入文本的token数量
func calculateInputTokens(texts []string) int {
	totalTokens := 0
	for _, text := range texts {
		// 简单估算：平均每4个字符约等于1个token
		tokens := len(text) / 4
		if tokens < 1 {
			tokens = 1
		}
		totalTokens += tokens
	}
	return totalTokens
}
