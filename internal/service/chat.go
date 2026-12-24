package service

import (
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
	// 保留原始请求，避免 SDK 反序列化丢失视频和厂商扩展字段。
	rawBody, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	rawBody = normalizeChatToolIDs(rawBody)
	request, enableThinking, err := public.DecodeChatInference(rawBody)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	// 仅在用户未显式提供 reasoning_effort 时才填充默认值，
	// 避免覆盖调用方（如 hermes/opencode）自带的值。
	// 注意：不要对空值强制设 "none"，因为某些后端（如 vLLM/GLM-5.1）不支持该参数，
	// 强制设置可能导致模型输出混乱（think块和tool_call混杂）导致截断。
	if request.ReasoningEffort == "" {
		if enableThinking != nil && *enableThinking {
			request.ReasoningEffort = "medium"
		}
		// qwen 系列模型兼容 reasoning effort
		modelLower := strings.ToLower(request.Model)
		if strings.Contains(modelLower, "qwen") && (strings.Contains(modelLower, "think") || strings.Contains(modelLower, "235b")) {
			request.ReasoningEffort = "low"
		}
	}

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
	// if rawBody, err := json.Marshal(request); err == nil {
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

	routeChat(c, server, request.Model, userIDStr, chatPlan{raw: rawBody, native: &request, userFormat: public.FormatOpenAI})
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

// backoff 指数退避：attempt=0 -> 100ms, 1 -> 200ms, 2 -> 400ms
func backoff(attempt int) time.Duration {
	return time.Duration(public.CHAT_RETRY_BASE_DELAY*(1<<attempt)) * time.Millisecond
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

func finishChatStream(c *gin.Context) {
	if err := writeSSEFrame(c, "data: [DONE]\n\n"); err != nil {
		log.Printf("finish chat stream: %v", err)
	} else if err := flushUserSSE(c); err != nil {
		log.Printf("flush chat terminator: %v", err)
	}
}

func notifyChatIncome(server *models.Server, chatClient *models.Client, usage *models.TokenUsage) {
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
}

func feedbackPersonalCache(c *gin.Context, server *models.Server, clientID string, rate float64) {
	if cl := server.GetClientByID(clientID); cl != nil {
		cl.UpdateCacheHit(rate)
	}
	if server.Affinity == nil || !c.GetBool("affinity_hit") || rate >= configs.Config.AffinityMinHitRate {
		return
	}
	if key := c.GetString("affinity_key"); key != "" && server.Affinity.RecordMiss(key) >= int32(configs.Config.AffinityMissK) {
		server.Affinity.Delete(key)
	}
}
