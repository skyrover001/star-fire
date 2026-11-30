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
	"github.com/gorilla/websocket"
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
	balance, _, _ := server.UserDB.GetBalance(userIDStr)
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

	if request.Stream {
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
	}

	handleChatWithRetry(c, server, extendedRequest, userIDStr)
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
func handleChatWithRetry(c *gin.Context, server *models.Server, extendedRequest public.ExtendedChatRequest, userIDStr string) {
	request := extendedRequest.ChatCompletionRequest
	failedClients := map[string]bool{}
	start := time.Now()

	// P1-M2: 解析路由偏好 + 容忍度。
	routing := resolveRouting(c, extendedRequest.Routing)
	maxLatencyMs := extendedRequest.MaxLatencyMs
	minStability := extendedRequest.MinStability

	// P2: 会话亲和 L0 短路——命中且目标可用则跳过 LoadBalance 直接用粘住 client。
	var affinityKey string
	var affinityClient *models.Client
	var affinityHit bool
	if server.Affinity != nil {
		affinityKey = affinityKeyFromChat(request)
		if affinityKey == "" {
			affinityKey = userIDStr + ":" + request.Model
		}
		if entry, ok := server.Affinity.Get(affinityKey); ok {
			if ac := server.ResolveAffinity(entry, request.Model, userIDStr); ac != nil {
				affinityClient = ac
			} else {
				server.Affinity.MarkLease(affinityKey)
			}
		}
	}

	attempts := 0
	for attempt := 0; attempt < public.MAX_CHAT_RETRY; attempt++ {
		attempts++
		// 全局超时检查，避免极端情况下重试耗时过长
		if time.Since(start) > public.CHAT_RETRY_TOTAL_TIMEOUT*time.Second {
			break
		}

		// 0. Direct 主力池优先（M1 stability 路由）：命中则直连固定后端，失败回退 crowdsource。
		//    cost 路由：PickCheapest 已把 Direct 并入最低价层，此处不再单独优先。
		if configs.Config.DirectBackendsEnabled && routing != RoutingCost {
			if b := server.PickDirect(request.Model, userIDStr, failedClients); b != nil {
				failedClients["direct:"+b.ID] = true
				if handleDirectChat(c, server, b, extendedRequest, userIDStr) {
					return
				}
				time.Sleep(backoff(attempt))
				continue
			}
		}

		// 1. 选 client（排除已失败的）。attempt 0 且亲和命中 → 直接用粘住 client。
		var client *models.Client
		if attempt == 0 && affinityClient != nil {
			client = affinityClient
			affinityHit = true
		} else {
			switch routing {
			case RoutingCost:
				// cost：合并两池按单价选最低价层；层内众包走 pickSmart、Direct 按负载率。
				cc, cb := server.PickCheapest(request.Model, userIDStr, failedClients)
				if cb != nil {
					failedClients["direct:"+cb.ID] = true
					if handleDirectChat(c, server, cb, extendedRequest, userIDStr) {
						return
					}
					time.Sleep(backoff(attempt))
					continue
				}
				client = cc
			case RoutingBalanced:
				// balanced：perfScore 下限过滤 + 容忍度；无候选溢出 Direct。
				client = server.LoadBalanceBalanced(request.Model, userIDStr, failedClients, maxLatencyMs, minStability)
				if client == nil && configs.Config.DirectBackendsEnabled {
					if b := server.PickDirect(request.Model, userIDStr, failedClients); b != nil {
						failedClients["direct:"+b.ID] = true
						if handleDirectChat(c, server, b, extendedRequest, userIDStr) {
							return
						}
						time.Sleep(backoff(attempt))
						continue
					}
				}
			default: // stability
				client = server.LoadBalanceWithTolerance(request.Model, userIDStr, failedClients, maxLatencyMs, minStability)
			}
		}
		if client == nil {
			break
		}
		failedClients[client.ID] = true

		// 2. 从该 client 提取价格（计费使用实际服务的 client 价格）
		ippm := 9.0  // 输入tokens价格（未命中缓存部分）
		oppm := 9.0  // 输出tokens价格
		cippm := 0.0 // 缓存命中输入tokens价格
		for _, m := range client.Models {
			if m.Name == request.Model {
				ippm = m.IPPM
				oppm = m.OPPM
				cippm = m.CIPPM
				break
			}
		}

		// 3. 生成新 fingerprint（每次重试必须重新生成）
		fingerPrint := uuid.NewString()

		if err := server.ClientFingerprintDB.SaveFingerprint(fingerPrint, client.ID, "preparing"); err != nil {
			log.Printf("save fingerprint and client relation failed: %v", err)
		}

		// 默认关闭：每请求一行会刷爆日志。排查时取消注释。
		// log.Println("Client ID:", client.ID, "Model:", request.Model, "IPPM:", ippm, "OPPM:", oppm, "CIPPM:", cippm)

		// ===== 链路日志：server 实际发给 client 的请求体 =====
		// 默认关闭：每请求全量 body 会刷爆日志。排查时取消注释。
		// if rawBody, err := json.Marshal(extendedRequest); err == nil {
		// 	log.Printf("[TRACE] attempt %d send to client %s body=%s", attempt, client.ID, string(rawBody))
		// } else {
		// 	log.Printf("[TRACE] attempt %d marshal body error: %v", attempt, err)
		// }

		// 4. 发送请求到 client（ControlConn 单 writer 串行写入）。
		err := client.SendControl(public.WSMessage{
			Type:        public.MESSAGE,
			Content:     extendedRequest,
			FingerPrint: fingerPrint,
		})
		if err != nil {
			log.Printf("attempt %d: send to client %s failed: %v", attempt, client.ID, err)
			client.IncrFailures() // smart 负载均衡：记录失败
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 5. 等待响应连接就绪（替代自旋），最多等 CHAT_MAX_TIME
		readyCh := server.AddRespClientChan(fingerPrint)
		select {
		case <-readyCh:
		case <-time.After(public.CHAT_MAX_TIME * time.Second):
			server.RemoveRespClientChan(fingerPrint)
			log.Printf("attempt %d: response conn timeout for client %s", attempt, client.ID)
			client.IncrFailures() // smart 负载均衡：记录失败
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 6. 获取响应连接
		respConn, ok := server.GetRespClient(fingerPrint)
		if !ok {
			client.IncrFailures() // smart 负载均衡：记录失败
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 7. 更新 fingerprint 状态为 transmitting
		if err := server.ClientFingerprintDB.UpdateFingerprint(fingerPrint, client.ID, "transmitting"); err != nil {
			log.Printf("save fingerprint and client relation failed: %v", err)
			client.IncrFailures() // smart 负载均衡：记录失败
			respConn.Close()
			server.RemoveRespClient(fingerPrint)
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 进入 transmitting 后，增加该 client 的内存连接计数（会员连接数限制用）
		client.IncrActiveConnections()

		// 8. 读取第一条消息（判断类型）
		var response public.WSMessage
		if err := respConn.ReadJSON(&response); err != nil {
			log.Printf("attempt %d: read first msg from client %s failed: %v", attempt, client.ID, err)
			client.IncrFailures() // smart 负载均衡：记录失败
			respConn.Close()
			server.RemoveRespClient(fingerPrint)
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			client.DecrActiveConnections() // 递减计数，与 +1 对应
			time.Sleep(backoff(attempt))
			continue
		}

		// 9. 判断第一条消息类型
		switch response.Type {
		case public.MESSAGE, public.MESSAGE_STREAM:
			// 成功！进入正常处理流程
			client.ResetFailures() // smart 负载均衡：请求成功，清零失败计数
			// P2: 成功写回亲和。租约未过期且换了 client → 不覆盖（下次仍优先试原 client = 回迁）。
			if server.Affinity != nil {
				if affinityHit || server.Affinity.LeaseExpired(affinityKey) {
					server.Affinity.Touch(affinityKey, client.ID, false)
				}
			}
			// P2: 传给计费层做实测命中校验
			if server.Affinity != nil {
				c.Set("affinity_key", affinityKey)
				if affinityHit {
					c.Set("affinity_hit", true)
				}
			}
			handleChatResponseWithFirst(c, server, fingerPrint, time.Now(), client.ID, ippm, oppm, cippm, request.Model, response, respConn)
			return
		case public.CLOSE:
			log.Printf("attempt %d: client %s closed before first token", attempt, client.ID)
			client.IncrFailures() // smart 负载均衡：记录失败
			respConn.Close()
			server.RemoveRespClient(fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			client.DecrActiveConnections() // 递减计数，与 +1 对应
			time.Sleep(backoff(attempt))
			continue
		case public.MODEL_ERROR:
			log.Printf("attempt %d: model error from client %s: %v", attempt, client.ID, response.Content)
			// 判断是否为"请求本身错误"（4xx 类，如 messages 顺序错误、参数非法等）。
			// 这类错误与 client 无关，重试也无效，不应标记 client 失败（避免污染 smart 评分），
			// 也不应继续重试，直接返回 400 给调用方。
			if isClientRequestError(response.Content) {
				respConn.Close()
				server.RemoveRespClient(fingerPrint)
				server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
				client.DecrActiveConnections() // 递减计数，与 +1 对应
				c.JSON(http.StatusBadRequest, gin.H{
					"error": gin.H{
						"message": fmt.Sprintf("%v", response.Content),
						"type":    "invalid_request_error",
						"param":   nil,
						"code":    "invalid_request_error",
					},
				})
				return
			}
			client.IncrFailures() // smart 负载均衡：记录失败
			respConn.Close()
			server.RemoveRespClient(fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			client.DecrActiveConnections() // 递减计数，与 +1 对应
			time.Sleep(backoff(attempt))
			continue
		default:
			log.Printf("attempt %d: unexpected first msg type %s from client %s", attempt, response.Type, client.ID)
			client.IncrFailures() // smart 负载均衡：记录失败
			respConn.Close()
			server.RemoveRespClient(fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			client.DecrActiveConnections() // 递减计数，与 +1 对应
			time.Sleep(backoff(attempt))
			continue
		}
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

// abortClientRequest 通知 client 停止处理指定 fingerprint 的请求（尽力而为）。
// 用于 server 放弃某 client 时，避免 client 继续生成孤儿 token 浪费算力。
func abortClientRequest(client *models.Client, fingerPrint string) {
	if client == nil {
		return
	}
	if err := client.SendControl(public.WSMessage{
		Type:        public.CLOSE,
		Content:     public.ABORT,
		FingerPrint: fingerPrint,
	}); err != nil {
		log.Printf("send abort to client %s failed: %v", client.ID, err)
	}
}

// cleanupChatRequest 统一清理 chat 请求资源：关闭响应连接、移除 RespClient、
// 并将 fingerprint 状态更新为 completed（避免 transmitting 记录泄漏）。
// 所有 chat 请求结束路径都应调用此函数，确保 fingerprint 不会永久停留在 transmitting。
func cleanupChatRequest(server *models.Server, fingerPrint, clientID string, respConn *websocket.Conn) {
	if fingerPrint == "" && clientID == "" && respConn == nil {
		return
	}
	if respConn != nil {
		_ = respConn.Close()
	}
	server.RemoveRespClient(fingerPrint)
	if clientID != "" {
		_ = server.ClientFingerprintDB.UpdateFingerprint(fingerPrint, clientID, "completed")
		// 递减该 client 的内存连接计数（与 transmitting 时的 +1 对应）
		if c := server.GetClientByID(clientID); c != nil {
			c.DecrActiveConnections()
		}
	}
}

// handleChatResponseWithFirst 处理已读取的第一条响应消息（不再重复 ReadJSON）。
// 由 handleChatWithRetry 在成功读到第一条消息后调用。
func handleChatResponseWithFirst(c *gin.Context, server *models.Server, fingerPrint string, waitStart time.Time, clientID string, ippm, oppm, cippm float64, reqModel string, response public.WSMessage, respConn *websocket.Conn) {
	switch response.Type {
	case public.MESSAGE:
		handleStandardChatResponse(c, server, fingerPrint, response, clientID, ippm, oppm, cippm, reqModel, respConn)
		return

	case public.MESSAGE_STREAM:
		finished := handleStreamChatResponse(c, server, fingerPrint, response, clientID, ippm, oppm, cippm, reqModel, respConn)
		if finished {
			return
		}
		// continue reading stream
		readStreamLoop(c, server, fingerPrint, respConn, waitStart, clientID, ippm, oppm, cippm, reqModel)
		return

	case public.CLOSE:
		log.Println("Client closed connection")
		// 向前端发送 [DONE] 标记，确保 SSE 流正常终止
		if c.Writer.Header().Get("Content-Type") == "text/event-stream" {
			_, _ = c.Writer.Write([]byte("data: [DONE]\n\n"))
			c.Writer.Flush()
		}
		cleanupChatRequest(server, fingerPrint, clientID, respConn)
		return

	case public.MODEL_ERROR:
		log.Println("Model error:", response.Content)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Model error: " + response.Content.(string)})
		cleanupChatRequest(server, fingerPrint, clientID, respConn)
		return

	default:
		log.Println("Unknown message type:", response.Type)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unknown message type: " + response.Type})
		cleanupChatRequest(server, fingerPrint, clientID, respConn)
		return
	}
}

// readStreamLoop 持续读取 stream 消息
func readStreamLoop(c *gin.Context, server *models.Server, fingerPrint string, respConn *websocket.Conn, waitStart time.Time, clientID string, ippm, oppm, cippm float64, reqModel string) {
	for {
		var response public.WSMessage
		err := respConn.ReadJSON(&response)
		if err != nil {
			log.Println("Error while reading json from client:", err)
			cleanupChatRequest(server, fingerPrint, clientID, respConn)
			return
		}
		switch response.Type {
		case public.MESSAGE_STREAM:
			finished := handleStreamChatResponse(c, server, fingerPrint, response, clientID, ippm, oppm, cippm, reqModel, respConn)
			if finished {
				return
			}
		case public.CLOSE:
			log.Println("Client closed connection")
			if c.Writer.Header().Get("Content-Type") == "text/event-stream" {
				_, _ = c.Writer.Write([]byte("data: [DONE]\n\n"))
				c.Writer.Flush()
			}
			cleanupChatRequest(server, fingerPrint, clientID, respConn)
			return
		case public.MODEL_ERROR:
			log.Println("Model error:", response.Content)
			cleanupChatRequest(server, fingerPrint, clientID, respConn)
			return
		default:
			log.Println("Unknown message type:", response.Type)
			cleanupChatRequest(server, fingerPrint, clientID, respConn)
			return
		}
		if time.Since(waitStart) > public.CHAT_MAX_TIME*time.Second {
			log.Println("Chat timeout")
			cleanupChatRequest(server, fingerPrint, clientID, respConn)
			return
		}
	}
}

// handle standard chat response
func handleStandardChatResponse(c *gin.Context, server *models.Server, fingerPrint string, response public.WSMessage, clientID string, ippm, oppm, cippm float64, reqModel string, conn *websocket.Conn) {
	if content, ok := response.Content.(map[string]interface{}); ok {
		jsonData, err := json.Marshal(content)
		if err != nil {
			log.Println("Error marshaling content:", err)
			cleanupChatRequest(server, fingerPrint, clientID, conn)
			return
		}

		var chatResponse openai.ChatCompletionResponse
		err = json.Unmarshal(jsonData, &chatResponse)
		if err != nil {
			log.Println("Error unmarshaling content into ChatResponse struct:", err)
			cleanupChatRequest(server, fingerPrint, clientID, conn)
			return
		}

		c.JSON(http.StatusOK, content)

		// 提取缓存命中tokens
		cachedTokens := 0
		if chatResponse.Usage.PromptTokensDetails != nil && chatResponse.Usage.PromptTokensDetails.CachedTokens > 0 {
			cachedTokens = chatResponse.Usage.PromptTokensDetails.CachedTokens
		}

		recordTokenUsage(c, server, fingerPrint, reqModel,
			chatResponse.Usage.PromptTokens, chatResponse.Usage.CompletionTokens,
			chatResponse.Usage.TotalTokens, cachedTokens, clientID, ippm, oppm, cippm)
		cleanupChatRequest(server, fingerPrint, clientID, conn)
	} else {
		log.Println("Invalid message content format")
		cleanupChatRequest(server, fingerPrint, clientID, conn)
	}
}

// handle stream chat response
func handleStreamChatResponse(c *gin.Context, server *models.Server, fingerPrint string, response public.WSMessage, clientID string, ippm, oppm, cippm float64, reqModel string, conn *websocket.Conn) bool {
	if content, ok := response.Content.(map[string]interface{}); ok {
		jsonData, err := json.Marshal(content)
		if err != nil {
			log.Println("Error marshaling content:", err)
			cleanupChatRequest(server, fingerPrint, clientID, conn)
			return true
		}

		var chatResponse openai.ChatCompletionStreamResponse
		err = json.Unmarshal(jsonData, &chatResponse)
		if err != nil {
			log.Println("Error unmarshaling content into ChatResponse struct:", err)
			cleanupChatRequest(server, fingerPrint, clientID, conn)
			return true
		}

		// 默认关闭：每流式块刷日志。排查时取消注释。
		// if chatResponse.Usage != nil {
		// 	log.Printf("chatResponse: usage prompt=%d, completion=%d, total=%d",
		// 		chatResponse.Usage.PromptTokens, chatResponse.Usage.CompletionTokens, chatResponse.Usage.TotalTokens)
		// }

		// 发送数据到客户端
		_, err = c.Writer.Write([]byte("data: " + string(jsonData) + "\n\n"))
		if err != nil {
			log.Println("Error while writing response:", err)
			cleanupChatRequest(server, fingerPrint, clientID, conn)
			return true
		}
		c.Writer.Flush()

		// 检查是否有 usage 信息（可能在 finish_reason 之后的单独数据块中）
		if chatResponse.Usage != nil && chatResponse.Usage.TotalTokens > 0 {
			// 默认关闭：每请求刷日志。排查时取消注释。
			// log.Printf("Recording usage: prompt=%d, completion=%d, total=%d",
			// 	chatResponse.Usage.PromptTokens, chatResponse.Usage.CompletionTokens, chatResponse.Usage.TotalTokens)

			// 提取缓存命中tokens
			cachedTokens := 0
			if chatResponse.Usage.PromptTokensDetails != nil && chatResponse.Usage.PromptTokensDetails.CachedTokens > 0 {
				cachedTokens = chatResponse.Usage.PromptTokensDetails.CachedTokens
			}

			recordTokenUsage(c, server, fingerPrint, reqModel,
				chatResponse.Usage.PromptTokens, chatResponse.Usage.CompletionTokens,
				chatResponse.Usage.TotalTokens, cachedTokens, clientID, ippm, oppm, cippm)

			// 收到 usage 后发送 [DONE] 并结束
			if _, werr := c.Writer.Write([]byte("data: [DONE]\n\n")); werr != nil {
				log.Println("Error while writing [DONE]:", werr)
			}
			c.Writer.Flush()
			cleanupChatRequest(server, fingerPrint, clientID, conn)
			return true
		}

		// 检查是否完成（finish_reason 为 stop、tool_calls 或 length）
		if len(chatResponse.Choices) > 0 && chatResponse.Choices[0].FinishReason != "" {
			// 默认关闭：每请求刷日志。排查时取消注释。
			// log.Printf("Received finish_reason: %s", chatResponse.Choices[0].FinishReason)
			// 如果这个数据块中已经有 usage，直接处理
			if usage, hasUsage := content["usage"].(map[string]interface{}); hasUsage {
				promptTokens := int(usage["prompt_tokens"].(float64))
				completionTokens := int(usage["completion_tokens"].(float64))
				totalTokens := int(usage["total_tokens"].(float64))

				// 从 prompt_tokens_details 中提取 cached_tokens
				cachedTokens := 0
				if ptd, ok := usage["prompt_tokens_details"].(map[string]interface{}); ok {
					if ct, ok := ptd["cached_tokens"].(float64); ok && ct > 0 {
						cachedTokens = int(ct)
					}
				}

				// 默认关闭：每请求刷日志。排查时取消注释。
				// log.Printf("Recording usage from finish block: prompt=%d, completion=%d, total=%d, cached=%d",
				// 	promptTokens, completionTokens, totalTokens, cachedTokens)

				recordTokenUsage(c, server, fingerPrint, reqModel,
					promptTokens, completionTokens, totalTokens, cachedTokens, clientID, ippm, oppm, cippm)

				if _, werr := c.Writer.Write([]byte("data: [DONE]\n\n")); werr != nil {
					log.Println("Error while writing [DONE]:", werr)
				}
				c.Writer.Flush()
				cleanupChatRequest(server, fingerPrint, clientID, conn)
				return true
			}
			// 如果没有 usage，继续等待下一个可能包含 usage 的数据块
			// 默认关闭：每请求刷日志。排查时取消注释。
			// log.Printf("Finish reason received but no usage yet, waiting for usage block...")
		}

		return false
	} else {
		log.Println("Invalid message content format")
		cleanupChatRequest(server, fingerPrint, clientID, conn)
		return true
	}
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

	// 异步通知 client 收益更新，避免全表扫描阻塞聊天响应
	go func(clientID, model string, income float64, inputTokens, outputTokens, totalTokens, cachedTokens int) {
		totalIncomeResult, totalErr := server.TokenUsageDB.GetTotalIncomeByUserID(chatClient.User.ID, server.ClientDB)
		if totalErr != nil {
			log.Printf("获取用户 %s 总收入失败: %v", chatClient.User.ID, totalErr)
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
	}(clientID, model,
		(ippm*float64(inputTokens-cachedTokens)+cippm*float64(cachedTokens)+oppm*float64(outputTokens))/1000000,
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
