package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"log"
	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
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

func NewProxyEngine(apiKey, baseURL string, conf *config.Config) (*Engine, error) {
	engine := &Engine{apiKey: apiKey, baseURL: baseURL, debug: conf != nil && conf.Debug}
	if err := engine.configure(); err != nil {
		return nil, err
	}
	return engine, nil
}

func NewEngine(ctx context.Context, apiKey, baseURL string, conf *config.Config) (*Engine, error) {
	engine := &Engine{apiKey: apiKey, baseURL: baseURL, debug: conf != nil && conf.Debug}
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

func (e *Engine) configure() error {
	if strings.TrimSpace(e.baseURL) == "" {
		return fmt.Errorf("proxy backend requires an explicit base_url")
	}
	clientConfig := openai.DefaultConfig(e.apiKey)
	clientConfig.BaseURL = e.baseURL
	e.clientConfig = clientConfig
	e.client = openai.NewClientWithConfig(clientConfig)
	log.Printf("openai client created for %s", clientConfig.BaseURL)
	return nil
}

func (e *Engine) Initialize(ctx context.Context, conf *config.Config) error {
	if err := e.configure(); err != nil {
		return err
	}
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

	if request.Stream {
		if request.StreamOptions == nil {
			request.StreamOptions = &openai.StreamOptions{}
		}
		request.StreamOptions.IncludeUsage = true
	}

	model := strings.ToLower(request.Model)
	kimi := strings.Contains(model, "kimi") || strings.Contains(model, "moonshot")
	if kimi && request.ReasoningEffort == "none" {
		request.ReasoningEffort = ""
	}
	if (kimi && request.Stream) || len(request.RawBody) > 0 || len(request.ExtraFields()) > 0 {
		return e.handleChatRaw(ctx, fingerprint, request, responseConn, kimi)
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

	return e.handleSDKChat(ctx, fingerprint, request.ChatCompletionRequest, responseConn)
}

// rawChatBody 保留原始字段，仅移除 Kimi 不支持的 reasoning_effort=none，并为流式请求开启 include_usage。
func rawChatBody(request *public.ExtendedChatRequest, kimi bool) ([]byte, error) {
	if len(request.RawBody) == 0 {
		return request.BuildRequestBody()
	}
	if !request.Stream && !kimi {
		return request.RawBody, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request.RawBody, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected a chat request object")
	}
	if kimi && string(fields["reasoning_effort"]) == `"none"` {
		delete(fields, "reasoning_effort")
	} else if !request.Stream {
		return request.RawBody, nil
	}
	if request.Stream {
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
	}
	return json.Marshal(fields)
}

func (e *Engine) handleChatRaw(ctx context.Context, fingerprint string,
	request *public.ExtendedChatRequest, responseConn *websocket.Conn, kimi bool) error {
	reqBody, err := rawChatBody(request, kimi)
	if err != nil {
		return inference.Failure(ctx, responseConn, fingerprint, public.OriginNode, "invalid_request", "invalid chat request", err)
	}

	url := strings.TrimSuffix(e.baseURL, "/") + "/chat/completions"

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return inference.Failure(ctx, responseConn, fingerprint, public.OriginNode, "invalid_endpoint", "invalid upstream endpoint", err)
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

	resp, err := inference.HTTPClient.Do(httpReq)
	if err != nil {
		return inference.Failure(ctx, responseConn, fingerprint, public.OriginTransport, "connection_error", "upstream request failed", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return inference.ReportHTTPError(ctx, responseConn, fingerprint, resp)
	}

	// 非流式：整体读取后原样转发
	if !request.Stream {
		return inference.ForwardJSON(ctx, responseConn, fingerprint, resp)
	}

	return forwardChatStream(ctx, resp, responseConn, fingerprint, kimi)
}

func (e *Engine) HandleEmbedding(ctx context.Context, fingerprint string,
	request *openai.EmbeddingRequest, responseConn *websocket.Conn) error {
	log.Printf("handle embedding request [%s]: model=%s", fingerprint, request.Model)

	client, capture := e.captureSDK(false)
	resp, err := client.CreateEmbeddings(ctx, *request)
	err = capture.checkJSON(err)
	if capture.info != nil || err != nil {
		return capture.failure(ctx, responseConn, fingerprint, err)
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
			public.IsSearchEmbedding(strings.ToLower(model.ID)) ||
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
