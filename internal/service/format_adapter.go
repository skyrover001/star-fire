package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"

	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

// writeAPIError 按用户格式输出统一错误体。
// OpenAI（openai/responses）使用 {"error":{"message","type","param","code"}}；
// Anthropic 使用 {"type":"error","error":{"type","message"}}。
func writeAPIError(c *gin.Context, status int, isAnthropic bool, errType, message string) {
	writeAPIErrorParam(c, status, isAnthropic, errType, message, nil)
}

func writeAPIErrorParam(c *gin.Context, status int, isAnthropic bool, errType, message string, param *string) {
	if isAnthropic {
		c.JSON(status, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    errType,
				"message": message,
			},
		})
		return
	}
	c.JSON(status, gin.H{
		"error": gin.H{
			"message": message,
			"type":    errType,
			"param":   param,
			"code":    errType,
		},
	})
}

// usesDoneTerminator 判断该用户格式的流式输出是否以 `data: [DONE]` 结尾。
// OpenAI Chat / Responses 以 [DONE] 结尾；Anthropic 以 message_stop 结尾。
func usesDoneTerminator(userConv format.Converter) bool {
	return !format.IsAnthropic(userConv)
}

// HandleMultiFormatChatRequest 是多格式 API 的统一入口。
// userFormat 是调用方使用的格式（openai | anthropic | responses）。
//
// 流程（对应 docs/multi-format-api-design.md 第四章）：
//  1. 按 userFormat 解析请求体 → CanonicalRequest
//  2. 复用现有鉴权/余额/限流（基于 canonical.Model）
//  3. 选定 Direct 或 Personal 路由后，优先原生透传，仅在协议不同时双向转换。
func HandleMultiFormatChatRequest(c *gin.Context, server *models.Server, userFormat string) {
	// 1. 读取请求体
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		writeAPIError(c, http.StatusBadRequest, userFormat == public.FormatAnthropic, "invalid_request_error", "Failed to read request body")
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))

	// 2. 按用户格式解析 → Canonical
	userConv, err := format.GetConverter(userFormat)
	if err != nil {
		writeAPIError(c, http.StatusBadRequest, userFormat == public.FormatAnthropic, "invalid_request_error", fmt.Sprintf("unsupported format: %s", userFormat))
		return
	}
	canonical, err := userConv.ParseRequest(body)
	if err != nil {
		writeAPIError(c, http.StatusBadRequest, format.IsAnthropic(userConv), "invalid_request_error", fmt.Sprintf("invalid %s request: %v", userFormat, err))
		return
	}

	// 记录请求中的停止序列，供响应方向启发式判断使用
	//（finish_reason=stop + 空 content 时映射 Anthropic stop_reason: stop_sequence）。
	c.Set("stop_sequences", canonical.StopSequences)

	// ===== 链路日志：server 收到的原始请求体（用户格式）=====
	// log.Printf("[TRACE] server RAW %s request body=%s", userFormat, string(body))
	// ===== 链路日志：server 解析后的 Canonical 请求（含 tool_calls 的 id/name）=====
	// if canonicalBody, e := json.Marshal(canonical); e == nil {
	// 	log.Printf("[TRACE] server canonical request model=%s messages=%d body=%s", canonical.Model, len(canonical.Messages), string(canonicalBody))
	// }

	// 2.5 思考模型工具循环续接：注入上一轮保存的 reasoning_content，并记录会话键，
	// 以便本轮流式结束时保存新产生的 reasoning_content。
	convKey := extractConversationKey(canonical)
	if convKey != "" {
		c.Set("reasoning_conv_key", convKey)
		if reasoning := server.GetReasoning(convKey); len(reasoning) > 0 {
			format.InjectReasoningContent(canonical, reasoning)
		}
	}

	// 3. 鉴权/余额/限流（复用现有逻辑，基于 canonical.Model）
	userID, _ := c.Get("user_id")
	userIDStr, _ := userID.(string)

	balance, _, balanceErr := server.UserDB.GetBalance(userIDStr)
	if balanceErr != nil {
		writeAPIError(c, http.StatusServiceUnavailable, format.IsAnthropic(userConv), "api_error", "Account balance is temporarily unavailable.")
		return
	}
	if balance <= 0 {
		writeAPIError(c, http.StatusPaymentRequired, format.IsAnthropic(userConv), "insufficient_quota", "You exceeded your current quota, please check your plan and billing details.")
		return
	}

	// 限流
	if server.RateLimiter != nil && configs.Config.RateLimitEnabled {
		membership := server.UserDB.GetEffectiveMembership(userIDStr)
		cfg := rateLimitConfigFor(membership)
		estimatedTokens := estimateCanonicalTokens(canonical)
		var limitKey string
		if apiKeyID, ok := c.Get("api_key_id"); ok && apiKeyID.(string) != "" {
			limitKey = "key:" + apiKeyID.(string)
		} else {
			limitKey = "user:" + userIDStr
		}
		allowed, limitType := server.RateLimiter.Allow(limitKey, cfg, estimatedTokens)
		if !allowed {
			limitName := "requests"
			if limitType == "tpm" {
				limitName = "tokens"
			}
			writeAPIError(c, http.StatusTooManyRequests, format.IsAnthropic(userConv), "rate_limit_exceeded", "You have exceeded your rate limit of "+limitName+" per minute.")
			return
		}
	}

	// 4. 负载均衡选 client + 转发（含重试）
	routeChat(c, server, canonical.Model, userIDStr, chatPlan{raw: body, canonical: canonical, userConv: userConv, userFormat: userFormat})
}

func (f nodeResponseFrame) isChatDoneClose() bool {
	return f.Type == public.CLOSE && rawStringValue(f.Content) == public.ChatStreamDone
}

func (f nodeResponseFrame) errorMessage() string {
	var s string
	if json.Unmarshal(f.Content, &s) == nil {
		return s
	}
	return string(f.Content)
}

var errUserStreamWrite = errors.New("write SSE to user")

// writeUserStreamEvent 写出当前事件及其终止符；调用方负责异常收尾、计费和清理。
func writeUserStreamEvent(c *gin.Context, server *models.Server, ev *public.CanonicalStreamEvent, userConv format.Converter, userWriter format.UserStreamWriter) error {
	if ev == nil {
		return nil
	}
	terminal := ev.Type == public.StreamEventDone || ev.Type == public.StreamEventError
	var frames [][]byte
	if userWriter != nil {
		var err error
		frames, err = userWriter.Write(ev)
		if err != nil {
			return err
		}
	} else if !terminal {
		frame, err := userConv.BuildUserStreamEvent(ev)
		if err != nil {
			return err
		}
		frames = [][]byte{frame}
	}
	if err := writeUserStreamFrames(c, userConv, frames, terminal); err != nil {
		return err
	}
	if ev.Type == public.StreamEventDone {
		saveStreamReasoning(c, server, userWriter)
	}
	return nil
}

func writeUserStreamFrames(c *gin.Context, userConv format.Converter, frames [][]byte, terminal bool) error {
	for _, frame := range frames {
		if err := writeUserSSE(c, userConv, frame); err != nil {
			return err
		}
	}
	if terminal && usesDoneTerminator(userConv) {
		if err := writeSSEFrame(c, "data: [DONE]\n\n"); err != nil {
			return err
		}
	}
	if len(frames) != 0 || terminal {
		return flushUserSSE(c)
	}
	return nil
}

func writeUserSSE(c *gin.Context, userConv format.Converter, data []byte) error {
	frame := ""
	if format.IsAnthropic(userConv) {
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("invalid Anthropic stream event: %w", err)
		}
		frame = "event: " + event.Type + "\n"
	}
	return writeSSEFrame(c, frame+"data: "+string(data)+"\n\n")
}

func writeSSEFrame(c *gin.Context, frame string) error {
	if err := c.Request.Context().Err(); err != nil {
		return err
	}
	// Defer SSE headers until the first frame so an unstarted attempt can retry or return JSON.
	if !c.Writer.Written() {
		h := c.Writer.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
	}
	n, err := c.Writer.Write([]byte(frame))
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errUserStreamWrite, err)
	}
	return nil
}

func flushUserSSE(c *gin.Context) error {
	if err := c.Request.Context().Err(); err != nil {
		return err
	}
	// Gin 的 Flush 没有返回值；底层 net/http writer 支持 FlushError。
	var w http.ResponseWriter = c.Writer
	if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
		w = u.Unwrap()
	}
	if err := http.NewResponseController(w).Flush(); err != nil {
		return fmt.Errorf("%w: %w", errUserStreamWrite, err)
	}
	return c.Request.Context().Err()
}

// saveStreamReasoning 在流结束时把用户 writer 累积到的 reasoning_content 保存到会话状态。
func saveStreamReasoning(c *gin.Context, server *models.Server, userWriter format.UserStreamWriter) {
	if userWriter == nil {
		return
	}
	convKey, ok := c.Get("reasoning_conv_key")
	if !ok {
		return
	}
	key, _ := convKey.(string)
	if key == "" {
		return
	}
	rp, ok := userWriter.(format.ReasoningProvider)
	if !ok {
		return
	}
	server.SaveReasoning(key, rp.ReasoningMap())
}

// saveResponseReasoning 在非流式响应结束时把 Canonical 响应中的 reasoning_content 保存到会话状态。
func saveResponseReasoning(c *gin.Context, server *models.Server, cr *public.CanonicalResponse) {
	convKey, ok := c.Get("reasoning_conv_key")
	if !ok {
		return
	}
	key, _ := convKey.(string)
	if key == "" {
		return
	}
	server.SaveReasoning(key, format.ExtractToolCallReasoning(cr))
}

// stopSequencesFromContext 读取入口处记录的请求停止序列。
func stopSequencesFromContext(c *gin.Context) []string {
	if c == nil {
		return nil
	}
	v, ok := c.Get("stop_sequences")
	if !ok {
		return nil
	}
	stops, _ := v.([]string)
	return stops
}

// Only translated streams use a writer; upstream metering is independent of caller options.
func (p *chatPlan) newUserStreamWriter(c *gin.Context) format.UserStreamWriter {
	if wc, ok := p.userConv.(format.UserStreamWriterConverter); ok {
		w := wc.NewUserStreamWriter()
		if setter, ok := w.(interface{ SetModel(string) }); ok {
			setter.SetModel(p.canonical.Model)
		}
		if setter, ok := w.(interface{ SetIncludeUsage(bool) }); ok {
			setter.SetIncludeUsage(!p.omitStreamUsage)
		}
		if setter, ok := w.(interface{ SetStopSequences([]string) }); ok {
			setter.SetStopSequences(stopSequencesFromContext(c))
		}
		return w
	}
	return nil
}

func (p *chatPlan) finishFailedStream(c *gin.Context) {
	if p.userFormat == public.FormatOpenAI {
		finishChatStream(c)
	} else if err := finishUserStream(c, p.userConv, nil, true); err != nil {
		log.Printf("chat: terminal write failed: %v", err)
	}
}

// finishUserStream 仅在正常兼容收尾时调用 writer.Flush；错误收尾不合成成功事件。
func finishUserStream(c *gin.Context, userConv format.Converter, userWriter format.UserStreamWriter, failed bool) error {
	var frames [][]byte
	if failed {
		data := []byte(`{"type":"response.failed","response":{"status":"failed"}}`)
		if format.IsAnthropic(userConv) {
			data = []byte(`{"type":"error","error":{"type":"api_error","message":"stream failed"}}`)
		}
		frames = [][]byte{data}
	} else if userWriter != nil {
		var err error
		frames, err = userWriter.Flush()
		if err != nil {
			return err
		}
	}
	return writeUserStreamFrames(c, userConv, frames, true)
}

// extractConversationKey 从 Canonical 请求中提取会话标识，用于跨请求保存/回传
// reasoning_content。Codex CLI 的 Responses 请求会携带：
//   - 顶层 prompt_cache_key（会话内稳定，但 fork 子代理时会变化）
//   - client_metadata.thread_id / session_id
//
// 优先级：prompt_cache_key → client_metadata.thread_id → client_metadata.session_id
// → metadata.prompt_cache_key（历史兼容）。未命中返回空串。
func extractConversationKey(cr *public.CanonicalRequest) string {
	if cr == nil || cr.Extra == nil {
		return ""
	}
	// 1. 顶层 prompt_cache_key（ParseRequest 已存入 cr.Extra，值为 JSON 字符串字面量）。
	if key := rawStringValue(cr.Extra["prompt_cache_key"]); key != "" {
		return key
	}
	// 2. client_metadata.thread_id / session_id。
	if cm := cr.Extra["client_metadata"]; len(cm) > 0 {
		var meta map[string]json.RawMessage
		if json.Unmarshal(cm, &meta) == nil {
			if key := rawStringValue(meta["thread_id"]); key != "" {
				return key
			}
			if key := rawStringValue(meta["session_id"]); key != "" {
				return key
			}
		}
	}
	// 3. 历史兼容：metadata.prompt_cache_key。
	if metaRaw := cr.Extra["metadata"]; len(metaRaw) > 0 {
		var meta map[string]json.RawMessage
		if json.Unmarshal(metaRaw, &meta) == nil {
			return rawStringValue(meta["prompt_cache_key"])
		}
	}
	return ""
}

// 三种入口共用同一前缀指纹；提取到顶层的系统提示仍算第一条消息。
func affinityKeyFromCanonical(cr *public.CanonicalRequest) string {
	if cr == nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(cr.Model))
	written := 0
	writeMessage := func(role string, blocks []public.CanonicalContent) {
		h.Write([]byte(role))
		for _, b := range blocks {
			text := b.Text
			switch b.Type {
			case "image":
				text = b.ImageURL
			case "video":
				text = b.VideoURL
			}
			h.Write([]byte(text[:min(256, len(text))]))
		}
		written++
	}
	if len(cr.System) != 0 {
		writeMessage("system", cr.System)
	}
	for _, m := range cr.Messages {
		if written >= 2 {
			break
		}
		writeMessage(m.Role, m.Content)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// rawStringValue 把 json.RawMessage 解析为字符串（空/无效时返回空串）。
func rawStringValue(r json.RawMessage) string {
	if len(r) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	return ""
}

// estimateCanonicalTokens 估算 Canonical 请求的 token 数（用于限流）。
func estimateCanonicalTokens(cr *public.CanonicalRequest) int {
	total := 0
	for _, m := range cr.Messages {
		for _, b := range m.Content {
			total += len(b.Text) / 4
		}
	}
	for _, s := range cr.System {
		total += len(s.Text) / 4
	}
	return total
}

// HandleAnthropicCountTokens 处理 POST /v1/messages/count_tokens。
// 标准 Anthropic count_tokens 请求不含 max_tokens，仅含 model/messages/system/tools，
// 因此无法复用 ParseRequest 的 max_tokens 必填校验——这里补一个占位 max_tokens
// 再复用同一套解析，保证 messages/system 结构（字符串或 block 数组）都能正确解析。
// 聚合网关无精确 tokenizer，返回启发式估算值。
func HandleAnthropicCountTokens(c *gin.Context, server *models.Server) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		writeAPIError(c, http.StatusBadRequest, true, "invalid_request_error", "Failed to read request body")
		return
	}
	var req struct {
		Model    string            `json:"model"`
		System   json.RawMessage   `json:"system"`
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAPIError(c, http.StatusBadRequest, true, "invalid_request_error", "invalid JSON")
		return
	}
	if req.Model == "" {
		writeAPIError(c, http.StatusBadRequest, true, "invalid_request_error", "missing required field 'model'")
		return
	}
	if len(req.Messages) == 0 {
		writeAPIError(c, http.StatusBadRequest, true, "invalid_request_error", "missing required field 'messages'")
		return
	}

	conv, err := format.GetConverter(public.FormatAnthropic)
	if err != nil {
		writeAPIError(c, http.StatusInternalServerError, true, "api_error", "internal error")
		return
	}
	full := struct {
		Model     string            `json:"model"`
		MaxTokens int               `json:"max_tokens"`
		System    json.RawMessage   `json:"system,omitempty"`
		Messages  []json.RawMessage `json:"messages"`
	}{
		Model:     req.Model,
		MaxTokens: 1,
		System:    req.System,
		Messages:  req.Messages,
	}
	fullBody, err := json.Marshal(full)
	if err != nil {
		writeAPIError(c, http.StatusInternalServerError, true, "api_error", "internal error")
		return
	}
	canonical, err := conv.ParseRequest(fullBody)
	if err != nil {
		writeAPIError(c, http.StatusBadRequest, true, "invalid_request_error", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"input_tokens": estimateCanonicalTokens(canonical)})
}
