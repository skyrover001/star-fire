package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/pkg/public"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/sashabaranov/go-openai"
)

// rateLimitConfigFor 根据会员等级返回限流配置。
// 优先使用环境变量配置，未配置时使用默认值。
func rateLimitConfigFor(membership string) models.RateLimitConfig {
	switch membership {
	case models.MembershipSVIP:
		if cfg := models.ParseRateLimit(configs.Config.RateLimitSVIP); cfg.RPM > 0 || cfg.TPM > 0 {
			return cfg
		}
		return models.DefaultRateLimit(models.MembershipSVIP)
	case models.MembershipVIP:
		if cfg := models.ParseRateLimit(configs.Config.RateLimitVIP); cfg.RPM > 0 || cfg.TPM > 0 {
			return cfg
		}
		return models.DefaultRateLimit(models.MembershipVIP)
	default:
		if cfg := models.ParseRateLimit(configs.Config.RateLimitNormal); cfg.RPM > 0 || cfg.TPM > 0 {
			return cfg
		}
		return models.DefaultRateLimit(models.MembershipNormal)
	}
}

// handle user chat request
func HandleChatRequest(c *gin.Context, server *models.Server) {
	// ===== 链路日志：调用方发来的【原始请求体】（在反序列化之前，用于确认 content 是否在源头就为空）=====
	// if rawBody, err := io.ReadAll(c.Request.Body); err == nil {
	// 	log.Printf("[TRACE] server RAW request body=%s", string(rawBody))
	// 	// 读完后恢复 body，供后续 ShouldBindJSON 使用
	// 	c.Request.Body = io.NopCloser(bytes.NewReader(rawBody))
	// } else {
	// 	log.Printf("[TRACE] server read raw body error: %v", err)
	// }

	// 多模态视频输入：go-openai 的 ChatMessagePart 不支持 video part，
	// 反序列化时会丢弃 video_url。这里先读取原始请求体并恢复，供后续
	// ShouldBindJSON 使用；若含视频则存入 RawBody，供 client 走原始 JSON
	// 直连上游，避免视频 part 丢失。
	var rawBody []byte
	if rb, rerr := io.ReadAll(c.Request.Body); rerr == nil {
		rawBody = normalizeChatToolIDs(rb)
		c.Request.Body = io.NopCloser(bytes.NewReader(rawBody))
	}

	//扩展结构体（在 go-openai 标准请求之上承载 thinking / enable_thinking）
	var extendedRequest public.ExtendedChatRequest
	err := c.ShouldBindJSON(&extendedRequest)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	c.Set("direct_request_body", rawBody)

	if len(rawBody) > 0 && containsVideoInput(rawBody) {
		extendedRequest.RawBody = rawBody
	}

	// 仅在用户未显式提供 reasoning_effort 时才填充默认值，
	// 避免覆盖调用方（如 hermes/opencode）自带的值。
	// 注意：不要对空值强制设 "none"，因为某些后端（如 vLLM/GLM-5.1）不支持该参数，
	// 强制设置可能导致模型输出混乱（think块和tool_call混杂）导致截断。
	if extendedRequest.ReasoningEffort == "" {
		if extendedRequest.EnableThinking != nil && *extendedRequest.EnableThinking {
			extendedRequest.ReasoningEffort = "medium"
		}
		// qwen 系列模型兼容 reasoning effort
		modelLower := strings.ToLower(extendedRequest.Model)
		if strings.Contains(modelLower, "qwen") && (strings.Contains(modelLower, "think") || strings.Contains(modelLower, "235b")) {
			extendedRequest.ReasoningEffort = "low"
		}
	}

	request := extendedRequest.ChatCompletionRequest

	userID, _ := c.Get("user_id")
	userIDStr, _ := userID.(string)

	// ===== 调试日志：详细输出请求 messages，排查 "System message must be at the beginning" =====
	// log.Printf("[DEBUG] chat request user=%s model=%s stream=%v messages=%d",
	// 	userIDStr, request.Model, request.Stream, len(request.Messages))
	// for i, m := range request.Messages {
	// 	content := m.Content
	// 	if len(content) > 200 {
	// 		content = content[:200] + "...(truncated)"
	// 	}
	// 	// 标记 system message 是否在开头
	// 	pos := "pos=" + strconv.Itoa(i)
	// 	if m.Role == "system" {
	// 		pos += " <-- SYSTEM"
	// 		if i != 0 {
	// 			pos += " (NOT AT BEGINNING!)"
	// 		}
	// 	}
	// 	log.Printf("[DEBUG]   msg[%d] role=%q %s content=%q", i, m.Role, pos, content)
	// }
	// ===== 调试日志结束 =====

	// ===== 链路日志：server 收到的完整请求体（用于排查上游 400 validation errors）=====
	// 默认关闭：每请求全量 body 会刷爆日志。排查时取消注释。
	// if rawBody, err := json.Marshal(extendedRequest); err == nil {
	// 	log.Printf("[TRACE] server received request user=%s body=%s", userIDStr, string(rawBody))
	// } else {
	// 	log.Printf("[TRACE] server marshal request body error: %v", err)
	// }

	// Balance pre-check: reject if balance insufficient (OpenAI-compatible error)
	balance, _, balanceErr := server.UserDB.GetBalance(userIDStr)
	if balanceErr != nil {
		writeAPIError(c, http.StatusServiceUnavailable, false, "server_error", "Account balance is temporarily unavailable.")
		return
	}
	if balance <= 0 {
		c.JSON(http.StatusPaymentRequired, gin.H{
			"error": gin.H{
				"message": "You exceeded your current quota, please check your plan and billing details. For more information on this error, see https://platform.openai.com/docs/guides/error-codes/api-errors.",
				"type":    "insufficient_quota",
				"param":   nil,
				"code":    "insufficient_quota",
			},
		})
		return
	}

	// 限流检查（参考 OpenAI/Anthropic/DeepSeek 的 RPM/TPM 策略）
	if server.RateLimiter != nil && configs.Config.RateLimitEnabled {
		// 根据会员等级获取限流配置
		membership := server.UserDB.GetEffectiveMembership(userIDStr)
		cfg := rateLimitConfigFor(membership)

		// 估算本次请求消耗的 token 数
		estimatedTokens := models.EstimateTokens(request.Messages)

		// 限流 key：优先用 API Key，其次用用户 ID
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
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error": gin.H{
					"message": "You have exceeded your rate limit of " + limitName + " per minute. Please slow down your requests. For more information, see https://platform.openai.com/docs/guides/error-codes/api-errors.",
					"type":    "rate_limit_exceeded",
					"param":   nil,
					"code":    "rate_limit_exceeded",
				},
			})
			return
		}
	}

	selection, handled := routeChat(c, server, extendedRequest.Model, userIDStr, chatPlan{raw: rawBody, native: &extendedRequest, userFormat: public.FormatOpenAI})
	if !handled {
		handleChatWithRetry(c, server, extendedRequest, selection)
	}
}

// normalizeChatToolIDs 修复 /chat/completions 历史中缺失的工具调用 ID。
//
// 调用方（如 OpenCode）可能把"模型调用了不存在的工具"记录成 tool_call.id 为空、
// tool 结果 tool_call_id 为空的条目。这类历史原样转发给 responses 型上游会被
// 以 "Missing required parameter: 'input[N].call_id'" 拒绝。
//
// 此处对 messages 做归一：为空 tool_calls[].id 合成稳定 id，并让紧随其后的
// role=tool 消息的 tool_call_id 复用同一个 id（按消息顺序配对）。assistant 的
// tool_calls[].id 与对应 tool 消息必须使用同一合成值，否则会造成 id 不匹配。
func normalizeChatToolIDs(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return raw
	}
	msgsRaw, ok := root["messages"]
	if !ok {
		return raw
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(msgsRaw, &msgs); err != nil {
		return raw
	}

	changed := false
	var pending []string
	used := 0
	for _, m := range msgs {
		var role string
		if r, ok := m["role"]; ok {
			_ = json.Unmarshal(r, &role)
		}

		// 非 tool 消息 → 关闭配对窗口（tool 消息只与紧邻其前的 assistant 配对）。
		if role != "tool" {
			pending = pending[:0]
			used = 0
		}

		if role == "tool" {
			var tid string
			if r, ok := m["tool_call_id"]; ok {
				_ = json.Unmarshal(r, &tid)
			}
			if strings.TrimSpace(tid) == "" && used < len(pending) {
				tid = pending[used]
				used++
				m["tool_call_id"], _ = json.Marshal(tid)
				changed = true
			}
			continue
		}

		tcRaw, ok := m["tool_calls"]
		if !ok {
			continue
		}
		var tcs []map[string]json.RawMessage
		if err := json.Unmarshal(tcRaw, &tcs); err != nil || len(tcs) == 0 {
			continue
		}
		tcModified := false
		for _, tc := range tcs {
			var id string
			if r, ok := tc["id"]; ok {
				_ = json.Unmarshal(r, &id)
			}
			if strings.TrimSpace(id) == "" {
				id = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")
				tc["id"], _ = json.Marshal(id)
				tcModified = true
			}
			pending = append(pending, id)
		}
		if tcModified {
			if b, err := json.Marshal(tcs); err == nil {
				m["tool_calls"] = b
				changed = true
			}
		}
	}

	if !changed {
		return raw
	}
	nb, err := json.Marshal(msgs)
	if err != nil {
		return raw
	}
	root["messages"] = nb
	out, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return out
}

// handleChatWithRetry 在"第一个 token 前"对失败的请求进行自动重试。
// 每次重试重新 LoadBalance（排除已失败的 client）、重新生成 fingerprint、
// 重新建立响应通道。一旦读到第一条消息（MESSAGE/MESSAGE_STREAM），
// 即进入正常处理流程，不再重试（此时用户可能已收到内容）。
func handleChatWithRetry(c *gin.Context, server *models.Server, extendedRequest public.ExtendedChatRequest, selection models.ChatSelection) {
	userIDStr := selection.UserID
	request := extendedRequest.ChatCompletionRequest
	failedClients := map[string]bool{}
	start := time.Now()
	streamDeadline := nodeStreamDeadline(start, request.Stream)

	// P1-M2: 解析路由偏好 + 容忍度。
	routing := resolveRouting(c, extendedRequest.Routing)
	selection.Routing = routing
	selection.MaxLatency, selection.MinStability = extendedRequest.MaxLatencyMs, extendedRequest.MinStability

	// P2: 会话亲和 L0 短路——命中且目标可用则跳过 LoadBalance 直接用粘住 client。
	var affinityKey string
	var affinityClient *models.Client
	if server.Affinity != nil {
		affinityKey = affinityKeyFromChat(request)
		if affinityKey == "" {
			affinityKey = userIDStr + ":" + request.Model
		}
		if entry, ok := server.Affinity.Get(affinityKey); ok {
			if ac := server.ResolveChatAffinity(entry, selection); ac != nil {
				affinityClient = ac
			} else {
				server.Affinity.MarkLease(affinityKey)
			}
		}
	}

	ctx := c.Request.Context()
	attempts := 0
	for scans := 0; scans < maxChatScans && attempts < public.MAX_CHAT_RETRY; scans++ {
		if ctx.Err() != nil {
			return
		}
		attempt := attempts
		// 全局超时检查，避免极端情况下重试耗时过长
		if time.Since(start) > public.CHAT_RETRY_TOTAL_TIMEOUT*time.Second || (!streamDeadline.IsZero() && time.Until(streamDeadline) <= 0) {
			break
		}

		client, b := server.PickLegacyChat(selection, failedClients, affinityClient)
		affinityHit := client != nil && client == affinityClient
		affinityClient = nil
		if b != nil {
			failedClients["direct:"+b.ID] = true
			done, dispatched := dispatchDirectChat(c, server, b, extendedRequest, &selection)
			if done {
				return
			}
			if dispatched {
				time.Sleep(backoff(attempt))
				attempts++
			}
			continue
		}
		if client == nil {
			break
		}
		failedClients[client.ID] = true
		node, err := reserveLegacyChatNode(ctx, server, client, &selection)
		if err != nil {
			chatUnavailable(c, false)
			return
		}
		if node == nil {
			continue
		}
		attempts++
		handled := func() bool {
			defer node.close()
			respConn, err := node.open(ctx, public.WSMessage{Type: public.MESSAGE, Content: extendedRequest}, streamDeadline)
			if err != nil {
				log.Printf("attempt %d: dispatch to client %s failed: %v", attempt, client.ID, err)
				return false
			}
			chatStream := request.Stream && (node.model.UpstreamFormat == "" || node.model.UpstreamFormat == public.FormatOpenAI)
			response, err := respConn.readFirstChatFrame(chatStream)
			if err != nil {
				return false
			}
			if ctx.Err() != nil {
				return true
			}
			switch response.Type {
			case public.MESSAGE, public.MESSAGE_STREAM:
				client.ResetFailures()
				rememberNodeAffinity(c, server, affinityKey, client.ID, affinityHit)
				node.finished = handleChatResponseWithFirst(c, node, response, respConn)
				return true
			case public.CLOSE:
				node.finished = true
				log.Printf("attempt %d: client %s closed before first token", attempt, client.ID)
			case public.MODEL_ERROR:
				node.finished = true
				msg := response.errorMessage()
				log.Printf("attempt %d: model error from client %s: %s", attempt, client.ID, msg)
				if isClientRequestError(msg) {
					writeAPIError(c, http.StatusBadRequest, false, "invalid_request_error", msg)
					return true
				}
			default:
				log.Printf("attempt %d: unexpected first msg type %s from client %s", attempt, response.Type, client.ID)
			}
			return false
		}()
		if handled || ctx.Err() != nil {
			return
		}
		client.IncrFailures()
		time.Sleep(backoff(attempt))
	}

	if ctx.Err() != nil {
		return
	}
	// 重试耗尽，返回明确错误
	// 调试日志：503 归因（direct 开关 / 模型是否有 direct 供给 / 实际重试次数 / 已排除候选）
	log.Printf("[chat-503] model=%s routing=%s attempts=%d elapsed=%dms excluded=%v directEnabled=%v directSupply=%v",
		request.Model, routing, attempts, time.Since(start).Milliseconds(),
		failedClients, configs.Config.DirectBackendsEnabled, server.HasDirectSupply(request.Model))
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "All clients failed, please retry"})
}

// backoff 指数退避：attempt=0 -> 100ms, 1 -> 200ms, 2 -> 400ms
func backoff(attempt int) time.Duration {
	return time.Duration(public.CHAT_RETRY_BASE_DELAY*(1<<attempt)) * time.Millisecond
}

// affinityKeyFromChat 会话指纹：sha256(model + 前两条消息的 role+content 前 256B)[:16]，hex。
// 多轮对话 messages 只会追加，开头前缀稳定 ⇒ 同会话同 key。
func affinityKeyFromChat(req openai.ChatCompletionRequest) string {
	h := sha256.New()
	h.Write([]byte(req.Model))
	for i := 0; i < len(req.Messages) && i < 2; i++ {
		m := req.Messages[i]
		h.Write([]byte(m.Role))
		content := m.Content
		if len(content) > 256 {
			content = content[:256]
		}
		h.Write([]byte(content))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// containsVideoInput 判断请求体是否含视频输入（video_url / input_video / video 块）。
// go-openai 无法承载 video part，反序列化时会丢弃，因此需要检测并走原始 JSON 透传。
func containsVideoInput(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	// 快速路径：直接字符串匹配，避免完整解析大体积 base64 请求体。
	lower := strings.ToLower(string(body))
	for _, marker := range []string{`"video_url"`, `"input_video"`, `"type":"video"`, `"type": "video"`} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// isClientRequestError 判断 MODEL_ERROR 的内容是否为"请求本身错误"（4xx 类）。
// 这类错误由调用方传入的请求参数导致（如 messages 顺序错误、模型名非法、参数超限等），
// 与 client 无关，重试无效。识别后应直接返回 400，不重试、不标记 client 失败。
func isClientRequestError(content interface{}) bool {
	msg := ""
	switch v := content.(type) {
	case string:
		msg = v
	case error:
		msg = v.Error()
	default:
		msg = fmt.Sprintf("%v", v)
	}
	lower := strings.ToLower(msg)
	// 常见 4xx 请求错误特征
	requestErrorMarkers := []string{
		"system message must be at the beginning",
		"bad request",
		"invalid request",
		"invalid_api_key",
		"invalid parameter",
		"invalid parameters",
		"invalid model",
		"model not found",
		"context length exceeded",
		"maximum context length",
		"prompt is too long",
		"400 bad request",
		"status code: 400",
		"status: 400",
		// 上游 Pydantic/JSON 校验失败（如 video_url Field required、unknown variant）
		"unknown variant",
		"field required",
		"validation error",
		// 上游模型能力拒绝（如 "This model does not support image"）
		"does not support",
		// client openai 引擎 raw 路径的错误格式："API error: status=4xx, body=..."
		"api error: status=400",
		"api error: status=401",
		"api error: status=403",
		"api error: status=404",
		"api error: status=422",
	}
	for _, marker := range requestErrorMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// isModelNotFound 判断上游错误是否为「模型不存在」，此类错误应返回 404 not_found_error。
func isModelNotFound(content interface{}) bool {
	msg := ""
	switch v := content.(type) {
	case string:
		msg = v
	case error:
		msg = v.Error()
	default:
		msg = fmt.Sprintf("%v", v)
	}
	lower := strings.ToLower(msg)
	markers := []string{
		"model not found",
		"invalid model",
		"model_not_found",
		"status code: 404",
		"status: 404",
		"api error: status=404",
	}
	for _, marker := range markers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func rememberNodeAffinity(c *gin.Context, server *models.Server, key, clientID string, hit bool) {
	if server.Affinity == nil {
		return
	}
	if hit || server.Affinity.LeaseExpired(key) {
		server.Affinity.Touch(key, clientID, false)
	}
	c.Set("affinity_key", key)
	if hit {
		c.Set("affinity_hit", true)
	}
}

func handleChatResponseWithFirst(c *gin.Context, node *nodeAttempt, response nodeResponseFrame, conn *nodeResponseReader) bool {
	if response.Type == public.MESSAGE {
		var chat openai.ChatCompletionResponse
		if err := decodeNodeChat(response.Content, &chat); err != nil {
			log.Printf("invalid chat response from %s: %v", node.client.ID, err)
			writeAPIError(c, http.StatusBadGateway, false, "server_error", "Invalid node response")
			return true
		}
		c.JSON(http.StatusOK, response.Content)
		recordNodeChatUsage(c, node, chat.Usage)
		return true
	}

	var usage *openai.Usage
	var pending json.RawMessage
	if conn.pendingUsage != nil {
		first, err := public.DecodeChatStreamChunk(conn.pendingUsage)
		if err != nil {
			return false
		}
		usage, pending = first.Usage, conn.pendingUsage
	}
	sawFinish := false
	complete := func() bool {
		var frames [][]byte
		if pending != nil {
			data, err := json.Marshal(pending)
			if err != nil {
				return false
			}
			frames = append(frames, data)
		}
		if err := writeUserStreamFrames(c, nil, frames, true); err != nil {
			return false
		}
		if usage != nil && usage.TotalTokens > 0 {
			recordNodeChatUsage(c, node, *usage)
		}
		return true
	}
	upstreamFailure := func(finished bool) bool {
		if c.Writer.Written() && c.Request.Context().Err() == nil {
			finishChatStream(c)
		}
		return finished
	}
	for c.Request.Context().Err() == nil {
		switch response.Type {
		case public.MESSAGE_STREAM:
			chunk, err := public.DecodeChatStreamChunk(response.Content)
			if err != nil {
				log.Printf("invalid streaming chat response from %s: %v", node.client.ID, err)
				return upstreamFailure(false)
			}
			if u := chunk.EffectiveUsage(); u != nil {
				usage, pending = u, nil
				if len(chunk.Choices) == 0 {
					pending = response.Content
					break
				}
			}
			// Keep even a pretty-printed node payload on a single SSE data line.
			data, err := json.Marshal(response.Content)
			if err != nil {
				log.Printf("encode chat stream from %s: %v", node.client.ID, err)
				return false
			}
			if err := writeSSEFrame(c, "data: "+string(data)+"\n\n"); err != nil {
				log.Printf("ts_ms=%d side=gateway fp=%s event=user_sse_write_error err=%q", time.Now().UnixMilli(), conn.fingerprint, err)
				return false
			}
			if err := flushUserSSE(c); err != nil {
				log.Printf("ts_ms=%d side=gateway fp=%s event=user_sse_flush_error err=%q", time.Now().UnixMilli(), conn.fingerprint, err)
				return false
			}
			if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != "" {
				sawFinish = true
				// Legacy Ollama ends with a combined finish and usage frame, without CLOSE.
				if node.model != nil && node.model.Engine == "ollama" && chunk.Usage != nil {
					return complete()
				}
			}
		case public.CLOSE:
			if response.isChatDoneClose() || sawFinish && (len(response.Content) == 0 || string(response.Content) == "null") {
				return complete()
			}
			return upstreamFailure(true)
		case public.MODEL_ERROR:
			log.Printf("node %s chat stream error: %s", node.client.ID, response.errorMessage())
			return upstreamFailure(true)
		default:
			log.Printf("unexpected chat stream message %q", response.Type)
			return upstreamFailure(false)
		}
		var err error
		response, err = conn.readFrame()
		if err != nil {
			return upstreamFailure(false)
		}
	}
	return false
}

func decodeNodeChat(content json.RawMessage, target any) error {
	if len(content) == 0 || content[0] != '{' {
		return fmt.Errorf("expected a chat response object")
	}
	return json.Unmarshal(content, target)
}

func finishChatStream(c *gin.Context) {
	if err := writeSSEFrame(c, "data: [DONE]\n\n"); err != nil {
		log.Printf("finish chat stream: %v", err)
	} else if err := flushUserSSE(c); err != nil {
		log.Printf("flush chat terminator: %v", err)
	}
}

func recordNodeChatUsage(c *gin.Context, node *nodeAttempt, usage openai.Usage) {
	cached := 0
	if usage.PromptTokensDetails != nil {
		cached = max(0, usage.PromptTokensDetails.CachedTokens)
	}
	m := node.model
	recordTokenUsage(c, node.server, node.fingerprint, m.Name, usage.PromptTokens, usage.CompletionTokens,
		usage.TotalTokens, cached, node.client.ID, m.IPPM, m.OPPM, m.CIPPM)
}

func recordTokenUsage(c *gin.Context, server *models.Server, requestID string, model string, inputTokens, outputTokens, totalTokens, cachedTokens int, clientID string, ippm, oppm, cippm float64) {
	if server.TokenUsageDB == nil {
		log.Println("Token usage database not initialized")
		return
	}

	userID, exists := c.Get("user_id")
	if !exists {
		log.Println("User ID not found in context")
		return
	}

	apiKeyID := ""
	if id, exists := c.Get("api_key_id"); exists {
		apiKeyID = id.(string)
	}

	clientIP := c.ClientIP()
	usage := &models.TokenUsage{
		RequestID:    requestID,
		UserID:       userID.(string),
		APIKey:       apiKeyID,
		ClientIP:     clientIP,
		ClientID:     clientID,
		Model:        model,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		CachedTokens: cachedTokens,
		TotalTokens:  totalTokens,
		IPPM:         ippm,
		OPPM:         oppm,
		CIPPM:        cippm,
		Timestamp:    time.Now(),
	}

	// Calculate cost: (non-cached input * ippm + cached input * cippm + output * oppm) / 1e6
	cost := (float64(inputTokens-cachedTokens)*ippm + float64(cachedTokens)*cippm + float64(outputTokens)*oppm) / 1000000
	if cost < 0 {
		cost = 0
	}
	usage.Cost = cost

	// Check and deduct balance before saving usage
	userIDStr := userID.(string)
	if err := server.UserDB.DeductBalance(userIDStr, cost); err != nil {
		log.Printf("余额扣费失败: user=%s, cost=%.6f, error=%v", userIDStr, cost, err)
		// Return OpenAI-compatible insufficient balance error
		// We can't set HTTP status here since this is called after streaming starts,
		// so we log and continue. The balance check should happen before sending to client.
		// For non-stream requests we return error; for stream it's best-effort.
		return
	}

	err := server.TokenUsageDB.SaveTokenUsage(usage)
	if err != nil {
		log.Printf("保存token使用记录失败: %v", err)
		return
	}
	// 默认关闭：每请求一行会刷爆日志。排查时取消注释。
	// log.Printf("记录用户 %s 使用 %s 模型，消耗 %d tokens", userID, model, totalTokens)

	// 根据client的用户userid 获取最新的总收入（异步执行，避免阻塞聊天请求）
	chatClient := server.GetClientByModel(model, clientID)
	if chatClient == nil {
		log.Printf("client %s not found for model %s", clientID, model)
		return
	}
	feedbackChatWinner(c, server, chatClient, usage)
}

func feedbackChatWinner(c *gin.Context, server *models.Server, chatClient *models.Client, usage *models.TokenUsage) {
	clientID, model := usage.ClientID, usage.Model
	inputTokens, outputTokens, totalTokens, cachedTokens := usage.InputTokens, usage.OutputTokens, usage.TotalTokens, usage.CachedTokens
	// 异步通知 client 收益更新，避免全表扫描阻塞聊天响应
	go func(clientID, model string, income float64, inputTokens, outputTokens, totalTokens, cachedTokens int) {
		totalIncomeResult, totalErr := server.TokenUsageDB.GetTotalIncomeByUserID(chatClient.UserID, server.ClientDB)
		if totalErr != nil {
			log.Printf("获取用户 %s 总收入失败: %v", chatClient.UserID, totalErr)
			return
		}
		totalIncome, _ := totalIncomeResult.(float64)
		if err := chatClient.SendControl(public.WSMessage{
			Type: public.INCOME,
			Content: map[string]interface{}{
				"model": model,
				"usage": map[string]interface{}{
					"prompt_tokens":     inputTokens,
					"completion_tokens": outputTokens,
					"total_tokens":      totalTokens,
					"cached_tokens":     cachedTokens,
				},
				"income":       income,
				"total_income": totalIncome,
				"timestamp":    strconv.Itoa(int(time.Now().Unix())),
			},
		}); err != nil {
			log.Printf("push income update to client %s failed: %v", clientID, err)
		}
	}(clientID, model, usage.Cost,
		inputTokens, outputTokens, totalTokens, cachedTokens)

	// P2: 实测命中反馈（纯内存，零 DB）。仅用于 tiebreak 与亲和失效校验，不进 perfScore。
	if inputTokens > 0 {
		h := float64(cachedTokens) / float64(inputTokens)
		if cl := server.GetClientByID(clientID); cl != nil {
			cl.UpdateCacheHit(h)
		}
		// 亲和实测校验：粘性命中但实测低命中 → 连续 K 次删除亲和
		if server.Affinity != nil {
			if keyVal, ok := c.Get("affinity_key"); ok {
				if hit, _ := c.Get("affinity_hit"); hit == true {
					if h < configs.Config.AffinityMinHitRate {
						if server.Affinity.RecordMiss(keyVal.(string)) >= int32(configs.Config.AffinityMissK) {
							server.Affinity.Delete(keyVal.(string))
						}
					} // h 达标 → Touch 已在成功分支做过，MissCount 由 Touch 清零
				}
			}
		}
	}
}
