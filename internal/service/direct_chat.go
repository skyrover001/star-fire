package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/sashabaranov/go-openai"
)

func chatMaxDuration() time.Duration {
	timeout := time.Duration(configs.Config.ChatMaxTime) * time.Second
	if timeout <= 0 {
		return 300 * time.Second
	}
	return timeout
}

func dispatchDirectChat(c *gin.Context, s *models.Server, b *models.DirectBackend, req public.ExtendedChatRequest, p *models.ChatSelection, converters ...format.Converter) (done, dispatched bool) {
	if !s.ReserveDirect(b, req.Model) {
		return false, false
	}
	defer b.DecrActive()
	i, o, ci, ok := b.PriceFor(req.Model)
	if !ok {
		return false, false
	}
	allowed, err := p.CheckReservedPrice(c.Request.Context(), s, models.ChatPrice{IPPM: i, OPPM: o, CIPPM: ci}, true)
	if err != nil {
		chatUnavailable(c, len(converters) > 0 && format.IsAnthropic(converters[0]))
		return true, false
	}
	if !allowed {
		return false, false
	}
	return handleDirectChat(c, s, b, req, p.UserID, converters...), true
}

// handleDirectChat 通过 HTTP 直连固定后端处理 chat completions。
// 返回值语义：
//
//	done=true  已向调用方写响应（成功或 4xx 直接回传），调用方 return；
//	done=false 后端失败（5xx/超时/断流且未写出任何字节），调用方记失败后继续重试循环。
func handleDirectChat(c *gin.Context, server *models.Server, b *models.DirectBackend,
	extendedRequest public.ExtendedChatRequest, userIDStr string, userConverters ...format.Converter) (done bool) {

	var userConv format.Converter
	if len(userConverters) > 0 {
		userConv = userConverters[0]
	}

	// 请求体：优先用 RawBody（视频等多模态透传），否则序列化扩展请求
	var reqBody []byte
	if len(extendedRequest.RawBody) > 0 {
		reqBody = extendedRequest.RawBody
	} else if original, exists := c.Get("direct_request_body"); userConv == nil && exists {
		reqBody, _ = original.([]byte)
	}
	if len(reqBody) == 0 {
		var err error
		reqBody, err = extendedRequest.BuildRequestBody()
		if err != nil {
			log.Printf("direct %s: marshal request error: %v", b.ID, err)
			// 本地序列化错误，非后端过错，不采样可靠性
			return false
		}
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(reqBody, &fields); err != nil || fields == nil {
		log.Printf("direct %s: invalid request body", b.ID)
		return false
	}
	delete(fields, "raw_body")
	delete(fields, "routing")
	delete(fields, "max_latency_ms")
	delete(fields, "min_stability")
	if extendedRequest.ReasoningEffort != "" {
		fields["reasoning_effort"], _ = json.Marshal(extendedRequest.ReasoningEffort)
	}
	if extendedRequest.Stream {
		options := map[string]json.RawMessage{}
		if raw := fields["stream_options"]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &options); err != nil {
				log.Printf("direct %s: invalid stream_options: %v", b.ID, err)
				return false
			}
		}
		if options == nil {
			options = make(map[string]json.RawMessage)
		}
		options["include_usage"] = json.RawMessage("true")
		fields["stream_options"], _ = json.Marshal(options)
	}
	reqBody, err := json.Marshal(fields)
	if err != nil {
		log.Printf("direct %s: marshal upstream request error: %v", b.ID, err)
		return false
	}

	// 流式不能设 Client.Timeout（会截断 SSE），用 context 超时控制整体时长
	ctx, cancel := context.WithTimeout(c.Request.Context(), chatMaxDuration())
	defer cancel()

	url := strings.TrimRight(b.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqBody))
	if err != nil {
		log.Printf("direct %s: create request error: %v", b.ID, err)
		// 本地构造请求错误，非后端过错，不采样可靠性
		return false
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if b.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
	if extendedRequest.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	client := &http.Client{} // Timeout=0，靠 context 控制
	startedAt := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		if c.Request.Context().Err() != nil {
			return true
		}
		log.Printf("direct %s: request error: %v", b.ID, err)
		b.IncrFailures()
		b.UpdateReliability(0)
		return false
	}
	defer resp.Body.Close()

	// 4xx：请求本身错误，原样回传，不重试、不记失败
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)
		log.Printf("direct %s: 4xx status=%d body=%s", b.ID, resp.StatusCode, string(body))
		return true
	}

	// 5xx：后端失败，记失败 + 冷却，返回 done=false 让调用方重试
	if resp.StatusCode >= 500 {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("direct %s: 5xx status=%d body=%s", b.ID, resp.StatusCode, string(body))
		b.IncrFailures()
		b.UpdateReliability(0)
		return false
	}

	// 非 2xx 兜底（如 3xx 重定向未跟随）视为失败
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("direct %s: unexpected status=%d", b.ID, resp.StatusCode)
		b.IncrFailures()
		b.UpdateReliability(0)
		return false
	}

	// 成功路径
	if extendedRequest.Stream {
		return handleDirectStream(c, server, b, resp, extendedRequest.Model, userIDStr, userConv, startedAt)
	}
	return handleDirectNonStream(c, server, b, resp, extendedRequest.Model, userIDStr, userConv, startedAt)
}

// handleDirectNonStream 非流式：读全量 body → 解析 usage → 原样写给用户 → 计费。
func handleDirectNonStream(c *gin.Context, server *models.Server, b *models.DirectBackend,
	resp *http.Response, model, userIDStr string, userConv format.Converter, startedAt time.Time) bool {

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("direct %s: read body error: %v", b.ID, err)
		b.IncrFailures()
		b.UpdateReliability(0)
		return false
	}

	// 解析 usage 用于计费
	b.ObserveRequestLatency(time.Since(startedAt).Seconds()*1000, false)
	var chatResp openai.ChatCompletionResponse
	if err := json.Unmarshal(body, &chatResp); err != nil {
		log.Printf("direct %s: invalid OpenAI response: %v", b.ID, err)
		b.IncrFailures()
		b.UpdateReliability(0)
		return false
	}

	if userConv == nil {
		c.Data(http.StatusOK, "application/json", body)
	} else {
		upstreamConv, convErr := format.GetConverter(public.FormatOpenAI)
		if convErr != nil {
			log.Printf("direct %s: get OpenAI converter error: %v", b.ID, convErr)
			// 我方适配器错误，非后端过错，不采样可靠性
			return false
		}
		canonicalResp, convErr := upstreamConv.ParseUpstreamResponse(body)
		if convErr != nil {
			log.Printf("direct %s: parse OpenAI response error: %v", b.ID, convErr)
			b.IncrFailures()
			b.UpdateReliability(0)
			return false
		}
		// 停止序列启发式：把请求中的 stop_sequences 带入响应，供 Anthropic
		// 转换器在 finish_reason=stop + 空 content 时映射 stop_reason: stop_sequence。
		canonicalResp.StopSequences = stopSequencesFromContext(c)
		userBody, convErr := userConv.BuildResponse(canonicalResp)
		if convErr != nil {
			log.Printf("direct %s: build user response error: %v", b.ID, convErr)
			// 我方适配器错误，非后端过错，不采样可靠性
			return false
		}
		saveResponseReasoning(c, server, canonicalResp)
		c.Data(http.StatusOK, "application/json", userBody)
	}

	// 计费
	recordDirectUsage(c, server, b, model, userIDStr, &chatResp.Usage)

	b.ResetFailures()
	b.UpdateReliability(1)
	return true
}

// handleDirectStream 透传 Chat SSE，或经每流累积器转成用户格式。成功收尾后计费一次。
// 已开始写响应时，失败按用户格式终止，不重试。
func handleDirectStream(c *gin.Context, server *models.Server, b *models.DirectBackend,
	resp *http.Response, model, userIDStr string, userConv format.Converter, startedAt time.Time) bool {

	reader := bufio.NewReader(resp.Body)
	var usage *openai.Usage
	var acc format.ChatStreamAccumulator
	userWriter := newUserStreamWriter(c, userConv, model)
	ctx := c.Request.Context()

	upstreamFailure := func(err error) bool {
		if ctx.Err() != nil {
			return true
		}
		log.Printf("direct %s: stream failed: %v", b.ID, err)
		b.IncrFailures()
		b.UpdateReliability(0)
		if !c.Writer.Written() {
			return false
		}
		if userConv == nil {
			_ = writeRawChatSSE(c, []byte(public.ChatStreamDone))
		} else {
			_ = finishUserStream(c, userConv, userWriter, true)
		}
		return true
	}
	sawFinish, sawChoice := false, false
	var pendingUsage []byte
	for {
		data, err := public.ReadChatStreamData(reader)
		if ctx.Err() != nil {
			return true
		}
		if err != nil && err != io.EOF {
			return upstreamFailure(err)
		}
		explicitDone := bytes.Equal(data, []byte(public.ChatStreamDone))
		terminal := explicitDone || err == io.EOF
		var events []*public.CanonicalStreamEvent
		if terminal {
			if userConv != nil {
				if explicitDone {
					events, err = acc.Feed(data)
				} else {
					var done *public.CanonicalStreamEvent
					done, err = acc.Flush()
					events = []*public.CanonicalStreamEvent{done}
				}
				if err != nil {
					return upstreamFailure(err)
				}
			} else if !sawChoice || !explicitDone && !sawFinish {
				return upstreamFailure(io.ErrUnexpectedEOF)
			}
			data = []byte(public.ChatStreamDone)
		} else {
			chunk, err := public.DecodeChatStreamChunk(data)
			if err != nil {
				return upstreamFailure(err)
			}
			if u := chunk.EffectiveUsage(); u != nil {
				usage, pendingUsage = u, nil
				if userConv == nil && len(chunk.Choices) == 0 {
					// Only the last standalone usage belongs to a completed stream.
					pendingUsage = data
					continue
				}
			}
			if len(chunk.Choices) != 0 {
				if !sawChoice {
					b.ObserveRequestLatency(time.Since(startedAt).Seconds()*1000, true)
					sawChoice = true
				}
				sawFinish = sawFinish || chunk.Choices[0].FinishReason != ""
			} else if userConv == nil && !sawChoice {
				continue
			}
			if userConv != nil {
				events, err = acc.FeedChunk(chunk)
				if err != nil {
					return upstreamFailure(err)
				}
			}
		}
		if userConv == nil {
			if terminal && pendingUsage != nil {
				if err := writeUserStreamFrames(c, nil, [][]byte{pendingUsage}, true); err != nil {
					return true
				}
			} else if err := writeRawChatSSE(c, data); err != nil {
				return true
			}
		} else {
			for _, ev := range events {
				if err := writeUserStreamEvent(c, server, ev, userConv, userWriter); err != nil {
					log.Printf("direct %s: user stream: %v", b.ID, err)
					if !errors.Is(err, errUserStreamWrite) && ctx.Err() == nil {
						_ = finishUserStream(c, userConv, userWriter, true)
					}
					return true
				}
			}
		}
		if terminal {
			break
		}
	}

	// 计费
	recordDirectUsage(c, server, b, model, userIDStr, usage)
	b.ResetFailures()
	b.UpdateReliability(1)
	return true
}

func writeRawChatSSE(c *gin.Context, data []byte) error {
	if err := writeUserSSE(c, nil, data); err != nil {
		return err
	}
	return flushUserSSE(c)
}

// recordDirectUsage 计费：与 WS 路径 recordTokenUsage 一致，clientID 用 "direct:"+ID。
func recordDirectUsage(c *gin.Context, server *models.Server, b *models.DirectBackend,
	model, userIDStr string, usage *openai.Usage) {

	if usage == nil {
		log.Printf("direct %s: no usage in response, skip billing", b.ID)
		return
	}
	if usage.PromptTokens > 0 {
		cached := 0
		if usage.PromptTokensDetails != nil {
			cached = usage.PromptTokensDetails.CachedTokens
		}
		b.UpdateCacheHit(float64(cached) / float64(usage.PromptTokens))
	}
	ippm, oppm, cippm, ok := b.PriceFor(model)
	if !ok {
		log.Printf("direct %s: no price for model %s, skip billing", b.ID, model)
		return
	}
	cached := 0
	if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0 {
		cached = usage.PromptTokensDetails.CachedTokens
	}
	requestID := uuid.NewString()
	recordTokenUsage(c, server, requestID, model,
		usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, cached,
		"direct:"+b.ID, ippm, oppm, cippm)
}
