package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"log"
	"star-fire/client/internal/config"
	"star-fire/pkg/public"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sashabaranov/go-openai"
)

type Engine struct {
	client       *openai.Client
	clientConfig openai.ClientConfig
	baseURL      string
	apiKey       string
	modelsMu     sync.RWMutex
	modelList    []openai.Model
	debug        bool
}

func NewEngine(ctx context.Context, apiKey, baseURL string, conf *config.Config) (*Engine, error) {
	engine := &Engine{
		apiKey:  apiKey,
		baseURL: baseURL,
		debug:   conf != nil && conf.Debug,
	}
	if err := engine.Initialize(ctx, conf); err != nil {
		return nil, err
	}
	return engine, nil
}

func (e *Engine) Name() string {
	return "openai"
}

func (e *Engine) Format() string {
	return "openai"
}

func (e *Engine) Initialize(ctx context.Context, conf *config.Config) error {
	clientConfig := openai.DefaultConfig(e.apiKey)
	if e.baseURL != "" && e.baseURL != "https://api.openai.com/v1" {
		clientConfig.BaseURL = e.baseURL
	}
	e.clientConfig = clientConfig
	e.client = openai.NewClientWithConfig(clientConfig)
	log.Printf("openai client created for %s", clientConfig.BaseURL)
	if conf != nil && conf.DesktopInventory {
		return nil // The desktop inventory refresh performs discovery.
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	models, err := e.ListModels(timeoutCtx, conf)
	if err != nil {
		return fmt.Errorf("connect to open ai engine error: %w", err)
	}

	log.Printf("connected to OpenAI engine, discovered %d models", len(models))
	return nil
}

func (e *Engine) ListModels(ctx context.Context, conf *config.Config) ([]*public.Model, error) {
	models, err := e.client.ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("list OpenAI models: %w", err)
	}
	e.modelsMu.Lock()
	e.modelList = models.Models
	e.modelsMu.Unlock()

	publicModels := make([]*public.Model, 0, len(models.Models))
	for _, model := range models.Models {
		publicModel := &public.Model{
			Name:        model.ID,
			Type:        model.Root,
			Size:        "unknown",
			Arch:        model.Object,
			Engine:      "openai",
			OpenAIModel: model,
		}
		publicModels = append(publicModels, publicModel)
	}
	return publicModels, nil
}

func (e *Engine) SupportsModel(modelName string, conf *config.Config) bool {
	e.modelsMu.RLock()
	defer e.modelsMu.RUnlock()
	for _, model := range e.modelList {
		if model.ID == modelName {
			return true
		}
	}
	return false
}

func (e *Engine) HandleChat(ctx context.Context, fingerprint string,
	request *public.ExtendedChatRequest,
	responseConn *websocket.Conn) error {
	log.Printf("handle chat request [%s]: modle=%s, strem=%v, API BASE URL=%s",
		fingerprint, request.Model, request.Stream, e.baseURL)

	// 修复 tool 消息中 content 为空的情况：
	// 原始请求中 tool message 的 content 可能为 null，经 Go 反序列化后变为 ""，
	// 而 go-openai 库的 MarshalJSON 使用 omitempty 会将 "" 从 JSON 中完全移除，
	// 导致某些后端（如 vLLM）因缺少必需的 content 字段而返回 400 错误。
	// 这里仅对 role=tool 且 content 为空的消息补一个空格，其他消息不做任何修改。
	for i := range request.Messages {
		if request.Messages[i].Role == openai.ChatMessageRoleTool && request.Messages[i].Content == "" {
			request.Messages[i].Content = " "
		}
	}

	model := request.Model
	if request.Stream {
		model = strings.ToLower(model)
		if request.StreamOptions == nil {
			request.StreamOptions = &openai.StreamOptions{}
		}
		request.StreamOptions.IncludeUsage = true
	}

	if strings.Contains(model, "kimi") || strings.Contains(model, "moonshot") {
		if request.ReasoningEffort == "none" {
			request.ReasoningEffort = ""
		}
		if request.Stream {
			return e.handleChatRaw(ctx, fingerprint, request, responseConn, true)
		}
	} else if len(request.RawBody) > 0 || len(request.ExtraFields()) > 0 {
		return e.handleChatRaw(ctx, fingerprint, request, responseConn, false)
	}
	if request.Stream {
		if strings.Contains(model, "qwen") {
			request.ReasoningEffort = "low"
		}
		if e.debug {
			if body, err := json.Marshal(request.ChatCompletionRequest); err == nil {
				log.Printf("[TRACE] client send to backend [%s] baseURL=%s body=%s", fingerprint, e.baseURL, body)
			}
		}
		return e.handleSDKChatStream(ctx, fingerprint, request.ChatCompletionRequest, responseConn)
	}

	resp, err := e.client.CreateChatCompletion(ctx, request.ChatCompletionRequest)
	if err != nil {
		return responseConn.WriteJSON(public.WSMessage{
			Type: public.MODEL_ERROR, Content: fmt.Sprintf("create chat error: %v", err), FingerPrint: fingerprint,
		})
	}
	if err := responseConn.WriteJSON(public.WSMessage{
		Type: public.MESSAGE, Content: resp, FingerPrint: fingerprint,
	}); err != nil {
		return err
	}
	return responseConn.WriteJSON(public.WSMessage{Type: public.CLOSE, FingerPrint: fingerprint})
}

// rawChatBody 保留视频 part 和供应商的 stream_options，只覆盖节点需要的 include_usage。
func rawChatBody(request *public.ExtendedChatRequest, kimi bool) ([]byte, error) {
	if len(request.RawBody) == 0 {
		return request.BuildRequestBody()
	}
	if !request.Stream {
		return request.RawBody, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request.RawBody, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected a chat request object")
	}
	var options map[string]json.RawMessage
	if raw := fields["stream_options"]; raw != nil {
		if err := json.Unmarshal(raw, &options); err != nil {
			return nil, fmt.Errorf("invalid stream_options: %w", err)
		}
	}
	if options == nil {
		options = make(map[string]json.RawMessage)
	}
	options["include_usage"] = json.RawMessage("true")
	rawOptions, err := json.Marshal(options)
	if err != nil {
		return nil, err
	}
	fields["stream_options"] = rawOptions
	if kimi && string(fields["reasoning_effort"]) == `"none"` {
		delete(fields, "reasoning_effort")
	}
	return json.Marshal(fields)
}

func (e *Engine) handleChatRaw(ctx context.Context, fingerprint string,
	request *public.ExtendedChatRequest, responseConn *websocket.Conn, kimi bool) error {
	reqBody, err := rawChatBody(request, kimi)
	if err != nil {
		return reportChatError(responseConn, fingerprint, fmt.Errorf("marshal request error: %w", err))
	}

	baseURL := e.baseURL
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	url := strings.TrimSuffix(baseURL, "/") + "/chat/completions"

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return reportChatError(responseConn, fingerprint, fmt.Errorf("create http request error: %w", err))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+e.apiKey)
	if request.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	// ===== 链路日志：client 发给上游后端的 Chat 请求体（含 tool_calls 的 id/name）=====
	if e.debug {
		log.Printf("[TRACE] client send to backend (raw) [%s] baseURL=%s body=%s", fingerprint, e.baseURL, string(reqBody))
	}

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return reportChatError(responseConn, fingerprint, fmt.Errorf("create chat completion error: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return reportChatError(responseConn, fingerprint, fmt.Errorf("API error: status=%d, body=%s", resp.StatusCode, body))
	}

	// 非流式：整体读取后原样转发
	if !request.Stream {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response error: %w", err)
		}
		var content map[string]interface{}
		if err := json.Unmarshal(body, &content); err != nil {
			return fmt.Errorf("unmarshal response error: %w", err)
		}
		if err := responseConn.WriteJSON(public.WSMessage{
			Type:        public.MESSAGE,
			Content:     content,
			FingerPrint: fingerprint,
		}); err != nil {
			return err
		}
		return responseConn.WriteJSON(public.WSMessage{
			Type:        public.CLOSE,
			Content:     nil,
			FingerPrint: fingerprint,
		})
	}

	return forwardChatStream(resp.Body, responseConn, fingerprint, kimi)
}

func (e *Engine) HandleEmbedding(ctx context.Context, fingerprint string,
	request *openai.EmbeddingRequest, responseConn *websocket.Conn) error {
	log.Printf("handle embedding request [%s]: model=%s, input=%v, API BASE URL=%s",
		fingerprint, request.Model, request.Input, e.baseURL)

	resp, err := e.client.CreateEmbeddings(ctx, *request)
	if err != nil {
		errMsg := fmt.Sprintf("create embedding error: %v", err)
		log.Printf("[%s] %s", fingerprint, errMsg)
		err = responseConn.WriteJSON(public.WSMessage{
			Type:        public.MODEL_ERROR,
			Content:     errMsg,
			FingerPrint: fingerprint,
		})
		return err
	}

	log.Printf("[%s] receive embedding response", fingerprint)
	err = responseConn.WriteJSON(public.WSMessage{
		Type:        public.EMBEDDING_RESPONSE,
		Content:     resp,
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
	embeddingModels := []string{
		"text-embedding-ada-002",
		"text-embedding-3-small",
		"text-embedding-3-large",
		// ... 其他 embedding 模型
	}

	for _, embeddingModel := range embeddingModels {
		if strings.Contains(modelName, embeddingModel) || modelName == embeddingModel {
			return true
		}
	}

	e.modelsMu.RLock()
	defer e.modelsMu.RUnlock()
	for _, model := range e.modelList {
		if model.ID == modelName && (strings.Contains(strings.ToLower(model.ID), "embed") ||
			strings.Contains(strings.ToLower(model.ID), "similarity") ||
			strings.Contains(strings.ToLower(model.ID), "search") ||
			strings.Contains(strings.ToLower(model.ID), "bge") ||
			strings.Contains(strings.ToLower(model.ID), "reranker")) {
			return true
		}
	}

	modelLower := strings.ToLower(modelName)
	if strings.Contains(modelLower, "bge-") ||
		strings.Contains(modelLower, "baai/bge") ||
		strings.Contains(modelLower, "bge_") {
		return true
	}

	return false
}
