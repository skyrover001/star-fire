package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

// writeAPIError 按用户格式输出统一错误体。
// OpenAI（openai/responses）使用 {"error":{"message","type","param","code"}}；
// Anthropic 使用 {"type":"error","error":{"type","message"}}。
func writeAPIError(c *gin.Context, status int, isAnthropic bool, errType, message string) {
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
			"param":   nil,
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
//  3. 负载均衡选 client，读取 client 上游格式 UpstreamFormat
//  4. Canonical → 上游格式请求，发给 client（携带 Format）
//  5. 收到上游响应 → Canonical → 用户格式响应，返回给调用方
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

	balance, _, _ := server.UserDB.GetBalance(userIDStr)
	if balance <= 0 {
		writeAPIError(c, http.StatusPaymentRequired, format.IsAnthropic(userConv), "insufficient_quota", "You exceeded your current quota, please check your plan and billing details.")
		return
	}

	// 限流
	if server.RateLimiter != nil && configs.Config.RateLimitEnabled {
		membership := server.UserDB.GetEffectiveMembership(userIDStr)
		cfg := rateLimitConfigFor(membership)
		estimatedTokens := estimateCanonicalTokens(canonical)
		limitKey := userIDStr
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
	handleMultiFormatWithRetry(c, server, canonical, userConv, userIDStr)
}

// handleMultiFormatWithRetry 多格式请求的重试转发。
// 与 handleChatWithRetry 结构一致，但基于 CanonicalRequest，且响应按用户格式回传。
func handleMultiFormatWithRetry(c *gin.Context, server *models.Server, canonical *public.CanonicalRequest, userConv format.Converter, userIDStr string) {
	// 模型存在性校验：模型完全未知时直接 404，避免把「模型不存在」误报为 503。
	if !server.HasModel(canonical.Model) {
		writeAPIError(c, http.StatusNotFound, format.IsAnthropic(userConv), "not_found_error", fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", canonical.Model))
		return
	}

	failedClients := map[string]bool{}
	start := time.Now()

	// P1-M2: 多格式路径无 body 路由字段，从 header 解析路由偏好 + 容忍度。
	routing := resolveRouting(c, "")
	maxLatencyMs, minStability := resolveTolerance(c)

	// P2: 会话亲和 L0 短路（多格式）。优先用显式 prompt_cache_key/thread_id，否则回退内容指纹。
	var affinityKey string
	var affinityClient *models.Client
	var affinityHit bool
	if server.Affinity != nil {
		affinityKey = extractConversationKey(canonical)
		if affinityKey == "" {
			affinityKey = affinityKeyFromCanonical(canonical)
		}
		if affinityKey == "" {
			affinityKey = userIDStr + ":" + canonical.Model
		}
		if entry, ok := server.Affinity.Get(affinityKey); ok {
			if ac := server.ResolveAffinity(entry, canonical.Model, userIDStr); ac != nil {
				affinityClient = ac
			} else {
				server.Affinity.MarkLease(affinityKey)
			}
		}
	}

	ctx := c.Request.Context()
	for attempt := 0; attempt < public.MAX_CHAT_RETRY; attempt++ {
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > public.CHAT_RETRY_TOTAL_TIMEOUT*time.Second {
			break
		}

		// 0. Direct 主力池优先（M1 stability 路由，仅支持 openai 后端）：
		//    命中则把 canonical 转成 openai 上游请求体，经 RawBody 直连固定后端。
		//    cost 路由：PickCheapest 已并入 Direct，此处不再单独优先。
		if configs.Config.DirectBackendsEnabled && routing != RoutingCost {
			if b := server.PickDirect(canonical.Model, userIDStr, failedClients); b != nil {
				failedClients["direct:"+b.ID] = true
				// M1 只支持 openai 后端（非 openai 在 LoadDirectBackends 时已跳过）
				openaiConv, err := format.GetConverter(public.FormatOpenAI)
				if err == nil {
					if upstreamBody, berr := openaiConv.BuildUpstreamRequest(canonical); berr == nil {
						directReq := public.ExtendedChatRequest{}
						directReq.Model = canonical.Model
						directReq.Stream = canonical.Stream
						directReq.RawBody = json.RawMessage(upstreamBody)
						if handleDirectChat(c, server, b, directReq, userIDStr, userConv) {
							return
						}
						time.Sleep(backoff(attempt))
						continue
					} else {
						log.Printf("direct %s: build upstream request failed (attempt=%d): %v", b.ID, attempt, berr)
					}
				} else {
					log.Printf("direct %s: get OpenAI converter failed: %v", b.ID, err)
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
				cc, cb := server.PickCheapest(canonical.Model, userIDStr, failedClients)
				if cb != nil {
					failedClients["direct:"+cb.ID] = true
					openaiConv, err := format.GetConverter(public.FormatOpenAI)
					if err == nil {
						if upstreamBody, berr := openaiConv.BuildUpstreamRequest(canonical); berr == nil {
							directReq := public.ExtendedChatRequest{}
							directReq.Model = canonical.Model
							directReq.Stream = canonical.Stream
							directReq.RawBody = json.RawMessage(upstreamBody)
							if handleDirectChat(c, server, cb, directReq, userIDStr, userConv) {
								return
							}
							time.Sleep(backoff(attempt))
							continue
						} else {
							log.Printf("direct %s: build upstream request failed (attempt=%d): %v", cb.ID, attempt, berr)
						}
					} else {
						log.Printf("direct %s: get OpenAI converter failed: %v", cb.ID, err)
					}
					time.Sleep(backoff(attempt))
					continue
				}
				client = cc
			case RoutingBalanced:
				client = server.LoadBalanceBalanced(canonical.Model, userIDStr, failedClients, maxLatencyMs, minStability)
				if client == nil && configs.Config.DirectBackendsEnabled {
					if b := server.PickDirect(canonical.Model, userIDStr, failedClients); b != nil {
						failedClients["direct:"+b.ID] = true
						openaiConv, err := format.GetConverter(public.FormatOpenAI)
						if err == nil {
							if upstreamBody, berr := openaiConv.BuildUpstreamRequest(canonical); berr == nil {
								directReq := public.ExtendedChatRequest{}
								directReq.Model = canonical.Model
								directReq.Stream = canonical.Stream
								directReq.RawBody = json.RawMessage(upstreamBody)
								if handleDirectChat(c, server, b, directReq, userIDStr, userConv) {
									return
								}
								time.Sleep(backoff(attempt))
								continue
							} else {
								log.Printf("direct %s: build upstream request failed (attempt=%d): %v", b.ID, attempt, berr)
							}
						} else {
							log.Printf("direct %s: get OpenAI converter failed: %v", b.ID, err)
						}
						time.Sleep(backoff(attempt))
						continue
					}
				}
			default: // stability
				client = server.LoadBalanceWithTolerance(canonical.Model, userIDStr, failedClients, maxLatencyMs, minStability)
			}
		}
		if client == nil {
			break
		}
		failedClients[client.ID] = true

		// 2. 读取 client 上游格式
		upstreamFormat := clientUpstreamFormat(client, canonical.Model)
		if upstreamFormat == "" {
			upstreamFormat = public.FormatOpenAI
		}
		upstreamConv, err := format.GetConverter(upstreamFormat)
		if err != nil {
			log.Printf("unsupported upstream format %q: %v", upstreamFormat, err)
			continue
		}

		// 3. 从该 client 提取价格
		ippm, oppm, cippm := 9.0, 9.0, 0.0
		engine := ""
		for _, m := range client.Models {
			if m.Name == canonical.Model {
				ippm, oppm, cippm = m.IPPM, m.OPPM, m.CIPPM
				engine = m.Engine
				break
			}
		}

		// 4. Canonical → 上游格式请求
		upstreamBody, err := upstreamConv.BuildUpstreamRequest(canonical)
		if err != nil {
			log.Printf("convert to upstream format %q failed: %v", upstreamFormat, err)
			continue
		}

		// ===== 链路日志：server 转成上游格式后发给 client 的请求体（含 tool_calls 的 id/name）=====
		// log.Printf("[TRACE] server send to client %s format=%s body=%s", client.ID, upstreamFormat, string(upstreamBody))

		// 5. 生成 fingerprint
		fingerPrint := uuid.NewString()
		if err := server.ClientFingerprintDB.SaveFingerprint(fingerPrint, client.ID, "preparing"); err != nil {
			log.Printf("save fingerprint failed: %v", err)
		}

		// 6. 发送请求到 client（携带上游格式）
		content := json.RawMessage(upstreamBody)
		// 视频透传：上游格式为 openai 时，client 端会把 Content 反序列化为
		// go-openai 的 ExtendedChatRequest，而 ChatMessagePart 不支持 video part，
		// video_url 对象会在反序列化时被丢弃（只剩 {"type":"video_url"}），
		// 导致上游 400 "video_url Field required"。与 chat completions 路径一致，
		// 这里把上游请求体放入 RawBody，client 的 openai 引擎据此走原始 JSON
		// 直连上游，保证视频 part 完整送达。model/stream 提到顶层，供 client
		// 端引擎选择与流式判断使用。
		if upstreamFormat == public.FormatOpenAI && containsVideoInput(upstreamBody) {
			var probe struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			_ = json.Unmarshal(upstreamBody, &probe)
			if wrapped, werr := json.Marshal(struct {
				Model   string          `json:"model"`
				Stream  bool            `json:"stream"`
				RawBody json.RawMessage `json:"raw_body"`
			}{Model: probe.Model, Stream: probe.Stream, RawBody: json.RawMessage(upstreamBody)}); werr == nil {
				content = wrapped
			}
		}
		// 快速节点可能在 SendControl 返回前就建立响应连接。
		readyCh := server.AddRespClientChan(fingerPrint)
		err = client.SendControl(public.WSMessage{
			Type:        public.MESSAGE,
			Content:     content,
			FingerPrint: fingerPrint,
			Format:      upstreamFormat,
		})
		if err != nil {
			log.Printf("attempt %d: send to client %s failed: %v", attempt, client.ID, err)
			server.RemoveRespClientChan(fingerPrint)
			client.IncrFailures()
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 7. 等待响应连接就绪
		select {
		case <-readyCh:
		case <-c.Request.Context().Done():
			server.RemoveRespClientChan(fingerPrint)
			if conn, ok := server.GetRespClient(fingerPrint); ok {
				_ = conn.Close()
				server.RemoveRespClient(fingerPrint)
			}
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			return
		case <-time.After(public.CHAT_MAX_TIME * time.Second):
			server.RemoveRespClientChan(fingerPrint)
			log.Printf("attempt %d: response conn timeout for client %s", attempt, client.ID)
			client.IncrFailures()
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 8. 获取响应连接
		respConn, ok := server.GetRespClient(fingerPrint)
		if !ok {
			client.IncrFailures()
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}

		// 9. 更新 fingerprint 为 transmitting
		if err := server.ClientFingerprintDB.UpdateFingerprint(fingerPrint, client.ID, "transmitting"); err != nil {
			log.Printf("update fingerprint failed: %v", err)
			client.IncrFailures()
			respConn.Close()
			server.RemoveRespClient(fingerPrint)
			abortClientRequest(client, fingerPrint)
			server.ClientFingerprintDB.DeleteFingerprint(fingerPrint)
			time.Sleep(backoff(attempt))
			continue
		}
		client.IncrActiveConnections()

		// 响应连接只属于本次尝试。首帧及后续流共用它的截止时间和清理路径。
		handled := func() bool {
			defer cleanupChatRequest(server, fingerPrint, client.ID, respConn)
			if canonical.Stream {
				_ = respConn.SetReadDeadline(time.Now().Add(public.CHAT_MAX_TIME * time.Second))
				stop := context.AfterFunc(ctx, func() { _ = respConn.Close() })
				defer stop()
			}
			var response nodeResponseFrame
			err := respConn.ReadJSON(&response)
			if ctx.Err() != nil {
				abortClientRequest(client, fingerPrint)
				return true
			}
			if err != nil {
				log.Printf("attempt %d: read first msg failed: %v", attempt, err)
				abortClientRequest(client, fingerPrint)
				return false
			}
			chatStream := canonical.Stream && upstreamFormat == public.FormatOpenAI
			switch {
			case response.Type == public.MESSAGE, response.Type == public.MESSAGE_STREAM, chatStream && response.isChatDoneClose():
				client.ResetFailures()
				if server.Affinity != nil {
					if affinityHit || server.Affinity.LeaseExpired(affinityKey) {
						server.Affinity.Touch(affinityKey, client.ID, false)
					}
					c.Set("affinity_key", affinityKey)
					if affinityHit {
						c.Set("affinity_hit", true)
					}
				}
				handleMultiFormatResponse(c, server, fingerPrint, client.ID, ippm, oppm, cippm, canonical.Model, response, respConn, userConv, upstreamConv, upstreamFormat, engine)
				if ctx.Err() != nil {
					abortClientRequest(client, fingerPrint)
				}
				return true
			case response.Type == public.CLOSE:
				log.Printf("attempt %d: client %s closed before first token", attempt, client.ID)
			case response.Type == public.MODEL_ERROR:
				msg := response.errorMessage()
				log.Printf("attempt %d: model error from client %s: %s", attempt, client.ID, msg)
				if isClientRequestError(msg) {
					if isModelNotFound(msg) {
						writeAPIError(c, http.StatusNotFound, format.IsAnthropic(userConv), "not_found_error", msg)
					} else {
						writeAPIError(c, http.StatusBadRequest, format.IsAnthropic(userConv), "invalid_request_error", msg)
					}
					return true
				}
			default:
				log.Printf("attempt %d: unexpected first msg type %s", attempt, response.Type)
			}
			return false
		}()
		if handled {
			return
		}
		client.IncrFailures()
		time.Sleep(backoff(attempt))
	}

	if ctx.Err() != nil {
		return
	}
	// 调试日志：503 归因（多格式路径）
	log.Printf("[chat-503][multi-format] model=%s routing=%s elapsed=%dms excluded=%v directEnabled=%v directSupply=%v",
		canonical.Model, routing, time.Since(start).Milliseconds(),
		failedClients, configs.Config.DirectBackendsEnabled, server.HasDirectSupply(canonical.Model))
	writeAPIError(c, http.StatusServiceUnavailable, format.IsAnthropic(userConv), "overloaded_error", "All clients failed, please retry")
}

// 保留节点的原始 JSON，避免对每个 chunk 解码为 map[string]any 再重新编码。
type nodeResponseFrame struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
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

// handleMultiFormatResponse 处理已读到的首帧。响应连接和 fingerprint 由本次尝试统一清理。
func handleMultiFormatResponse(c *gin.Context, server *models.Server, fingerPrint, clientID string, ippm, oppm, cippm float64, reqModel string, response nodeResponseFrame, respConn *websocket.Conn, userConv, upstreamConv format.Converter, upstreamFormat, engine string) {
	if response.Type == public.MESSAGE {
		canonicalResp, err := upstreamConv.ParseUpstreamResponse(response.Content)
		if err != nil {
			log.Println("parse upstream response error:", err)
			return
		}
		saveResponseReasoning(c, server, canonicalResp)
		canonicalResp.StopSequences = stopSequencesFromContext(c)
		userBody, err := userConv.BuildResponse(canonicalResp)
		if err != nil {
			log.Println("build user response error:", err)
			return
		}
		c.Data(http.StatusOK, "application/json", userBody)
		recordCanonicalUsage(c, server, fingerPrint, reqModel, canonicalResp.Usage, clientID, ippm, oppm, cippm)
		return
	}

	writer := newUserStreamWriter(c, userConv, reqModel)
	usage, err := readMultiFormatStream(c, server, respConn, response, userConv, writer, upstreamConv, upstreamFormat, engine)
	if c.Request.Context().Err() != nil {
		return
	}
	if err != nil {
		log.Printf("%s stream: %v", upstreamFormat, err)
		if !errors.Is(err, errUserStreamWrite) {
			if err := finishUserStream(c, userConv, writer, true); err != nil {
				log.Printf("write stream failure: %v", err)
			}
		}
		return
	}
	if usage != nil && usage.TotalTokens > 0 {
		recordCanonicalUsage(c, server, fingerPrint, reqModel, *usage, clientID, ippm, oppm, cippm)
	}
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

// newUserStreamWriter 为需要状态化输出的用户格式（Responses）创建 writer。
// 同时把请求中的停止序列注入 writer（Anthropic done 事件启发式需要）。
func newUserStreamWriter(c *gin.Context, userConv format.Converter, model string) format.UserStreamWriter {
	if wc, ok := userConv.(format.UserStreamWriterConverter); ok {
		w := wc.NewUserStreamWriter()
		if setter, ok := w.(interface{ SetModel(string) }); ok {
			setter.SetModel(model)
		}
		if setter, ok := w.(interface{ SetStopSequences([]string) }); ok {
			setter.SetStopSequences(stopSequencesFromContext(c))
		}
		return w
	}
	return nil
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

// readMultiFormatStream 只在成功写完终止事件后返回可计费的 usage。
func readMultiFormatStream(c *gin.Context, server *models.Server, respConn *websocket.Conn, frame nodeResponseFrame, userConv format.Converter, writer format.UserStreamWriter, upstreamConv format.Converter, upstreamFormat, engine string) (*public.CanonicalUsage, error) {
	var acc format.StreamAccumulator
	if conv, ok := upstreamConv.(format.AccumulatingConverter); ok {
		acc = conv.NewStreamAccumulator()
	}
	for {
		if err := c.Request.Context().Err(); err != nil {
			return nil, err
		}
		var events []*public.CanonicalStreamEvent
		var err error
		switch frame.Type {
		case public.MESSAGE_STREAM:
			events, err = feedNodeStreamChunk(frame.Content, upstreamConv, acc, engine)
		case public.CLOSE:
			legacyClose := len(frame.Content) == 0 || bytes.Equal(frame.Content, []byte("null"))
			switch {
			case upstreamFormat == public.FormatOpenAI && acc != nil && frame.isChatDoneClose():
				events, err = acc.Feed([]byte(public.ChatStreamDone))
			case upstreamFormat == public.FormatOpenAI && acc != nil && legacyClose:
				// 旧节点的普通 CLOSE 也可能只是 EOF，由累积器检查 finish_reason。
				var done *public.CanonicalStreamEvent
				done, err = acc.Flush()
				events = []*public.CanonicalStreamEvent{done}
			case upstreamFormat != public.FormatOpenAI && legacyClose:
				return nil, finishUserStream(c, userConv, writer, false)
			default:
				return nil, fmt.Errorf("unexpected stream close: %s", frame.Content)
			}
		case public.MODEL_ERROR:
			return nil, fmt.Errorf("node model error: %s", frame.errorMessage())
		default:
			return nil, fmt.Errorf("unexpected node stream message %q", frame.Type)
		}
		if err != nil {
			return nil, err
		}
		for _, ev := range events {
			if ev == nil {
				continue
			}
			if err := writeUserStreamEvent(c, server, ev, userConv, writer); err != nil {
				return nil, err
			}
			switch ev.Type {
			case public.StreamEventDone:
				return ev.Usage, nil
			case public.StreamEventError:
				return nil, nil // writer 已输出格式化错误。
			}
		}
		if frame.Type == public.CLOSE {
			return nil, nil // 重复收尾时累积器可以不再产生事件。
		}
		frame = nodeResponseFrame{}
		if err := respConn.ReadJSON(&frame); err != nil {
			return nil, fmt.Errorf("read node stream: %w", err)
		}
	}
}

func feedNodeStreamChunk(data json.RawMessage, conv format.Converter, acc format.StreamAccumulator, engine string) ([]*public.CanonicalStreamEvent, error) {
	if chat, ok := acc.(*format.ChatStreamAccumulator); ok && engine == "ollama" {
		// 旧 Ollama 节点在 resp.Done 时同时发送 finish 和 usage，没有独立的 CLOSE。
		chunk, err := public.DecodeChatStreamChunk(data)
		if err != nil {
			return nil, err
		}
		events, err := chat.FeedChunk(chunk)
		if err != nil || chunk.Usage == nil || len(chunk.Choices) == 0 || chunk.Choices[0].FinishReason == "" {
			return events, err
		}
		done, err := chat.Flush()
		if err != nil {
			return nil, err
		}
		return append(events, done), nil
	}
	if acc != nil {
		return acc.Feed(data)
	}
	ev, err := conv.ParseUpstreamStreamEvent(data)
	return []*public.CanonicalStreamEvent{ev}, err
}

// clientUpstreamFormat 读取 client 上某个模型的上游格式。
func clientUpstreamFormat(client *models.Client, model string) string {
	if client == nil {
		return ""
	}
	for _, m := range client.Models {
		if m.Name == model {
			return m.UpstreamFormat
		}
	}
	return ""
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

// affinityKeyFromCanonical 会话指纹（多格式回退）：sha256(model + 前两条消息文本前 256B)[:16]。
// 与 chat.go 的 affinityKeyFromChat 语义一致，保证同会话同 key。
func affinityKeyFromCanonical(cr *public.CanonicalRequest) string {
	if cr == nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(cr.Model))
	written := 0
	for _, m := range cr.Messages {
		if written >= 2 {
			break
		}
		h.Write([]byte(m.Role))
		for _, b := range m.Content {
			text := b.Text
			if len(text) > 256 {
				text = text[:256]
			}
			h.Write([]byte(text))
		}
		written++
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

// recordCanonicalUsage 记录 Canonical 格式的 token 用量。
func recordCanonicalUsage(c *gin.Context, server *models.Server, requestID string, model string, usage public.CanonicalUsage, clientID string, ippm, oppm, cippm float64) {
	recordTokenUsage(c, server, requestID, model,
		usage.InputTokens, usage.OutputTokens, usage.TotalTokens, usage.CachedTokens,
		clientID, ippm, oppm, cippm)
}
