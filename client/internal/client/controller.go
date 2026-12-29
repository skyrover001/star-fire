package client

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
	"star-fire/pkg/public"

	"github.com/gorilla/websocket"
	"github.com/sashabaranov/go-openai"
)

const nodeUserAgent = "StarFireClient/1.0"

func parseHost(host string) (scheme, hostPart string, err error) {
	parsed, err := url.Parse(host)
	if err != nil {
		return "", "", fmt.Errorf("parse host error: %w", err)
	}
	wsScheme := "ws"
	if parsed.Scheme == "https" {
		wsScheme = "wss"
	}
	return wsScheme, parsed.Host, nil
}

func RegisterClient(c *Client, host, token string) error {
	wsScheme, wsHost, err := parseHost(host)
	if err != nil {
		return err
	}
	u := url.URL{Scheme: wsScheme, Host: wsHost, Path: fmt.Sprintf("/register/%s", c.ID)}
	log.Printf("link %s", u.String())

	requestHeader := http.Header{}
	requestHeader.Set("X-Registration-Token", token)
	requestHeader.Set("User-Agent", nodeUserAgent)

	conn, res, err := websocket.DefaultDialer.Dial(u.String(), requestHeader)
	if res != nil && res.StatusCode != http.StatusSwitchingProtocols {
		_ = res.Body.Close()
		return fmt.Errorf("bad status: %v", res.Status)
	}
	if err != nil {
		return fmt.Errorf("WebSocket connet error: %w", err)
	}

	c.wsMu.Lock() // REGISTER must be sent before any TCP-triggered model/pool updates.
	registerInfo := public.WSMessage{
		Type: public.REGISTER,
		Content: public.ClientRegistration{
			ID:             c.ID,
			Models:         c.modelsSnapshot(),
			BandwidthMbps:  c.bandwidthMbps(),
			MaxConnections: c.maxConnections(),
		},
	}
	err = conn.WriteJSON(registerInfo)
	if err == nil {
		c.controlConn = conn
	}
	c.wsMu.Unlock()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("send register info error: %w", err)
	}

	log.Println("client register success")
	return nil
}

// HandleMessages processes messages until the active connection ends.
func (c *Client) HandleMessages() {
	c.wsMu.Lock()
	conn := c.controlConn
	c.wsMu.Unlock()
	if conn == nil {
		return
	}
	readCtx, cancel := context.WithCancel(c.ctx)
	refresh := make(chan struct{}, 1)
	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		for {
			select {
			case <-readCtx.Done():
				return
			case <-refresh:
				changed, err := c.discoverModels(readCtx)
				if err != nil {
					if readCtx.Err() != nil {
						return
					}
					log.Printf("refresh advertised models: %v", err)
				} else if changed {
					c.pushModelUpdate()
				}
			}
		}
	}()
	defer func() {
		cancel()
		c.wsMu.Lock()
		_ = conn.Close()
		if c.controlConn == conn {
			c.controlConn = nil
		}
		c.wsMu.Unlock()
		<-refreshed
	}()

	// 创建消息通道
	messageCh := make(chan public.WSMessage, 1)
	errorCh := make(chan error, 1)

	// 启动消息读取 goroutine
	go func() {
		for {
			var message public.WSMessage
			// Preserve vendor fields and large integers in chat payloads without a float64 round trip.
			var content json.RawMessage
			message.Content = &content
			err := conn.ReadJSON(&message)
			if err == nil && len(content) == 0 {
				message.Content = nil
			} else if err == nil {
				if message.Type == public.MESSAGE {
					message.Content = content
				} else {
					message.Content = nil
					err = json.Unmarshal(content, &message.Content)
				}
			}
			if err != nil {
				errorCh <- err
				return
			}
			select {
			case messageCh <- message:
			case <-readCtx.Done():
				return
			}
		}
	}()

	// 主循环
	confirmed := false
	for {
		select {
		case <-c.ctx.Done():
			log.Println("收到取消信号，停止消息处理")
			return
		case err := <-errorCh:
			log.Printf("WebSocket read error: %v", err)
			return
		case message := <-messageCh:
			switch message.Type {
			case public.KEEPALIVE:
				if c.handleKeepAlive(message, refresh) && !confirmed {
					// The gateway starts sending heartbeats after accepting REGISTER.
					confirmed = true
					log.Println("gateway registration confirmed by heartbeat")
				}
			case public.MESSAGE:
				c.handleChatMessage(message)
			case public.EMBEDDING_REQUEST:
				c.handleEmbeddingMessage(message)
			case public.RECONNECT:
				c.handleReconnect(message)
				continue
			case public.INCOME:
				c.handleIncome(message)
			case public.MODEL_PRICE_UPDATE:
				c.handleModelPriceUpdate(message)
			case public.LATENCY_EXCEEDED:
				c.handleLatencyExceeded(message)
			case public.CLOSE:
				if message.Content == public.ABORT {
					c.handleAbort(message.FingerPrint)
					continue
				}
				log.Println("server close message:", message.Content)
				return
			default:
				log.Printf("not defined message type: %v", message.Type)
			}
		}
	}
}

func (c *Client) handleKeepAlive(message public.WSMessage, refresh chan<- struct{}) bool {
	content, _ := message.Content.(map[string]any)
	timestamp, ok := content["timestamp"].(string)
	if !ok || timestamp == "" {
		log.Print("invalid heartbeat: missing timestamp")
		return false
	}
	c.sendInventory(timestamp)
	select {
	case refresh <- struct{}{}:
	default: // A discovery pass is already queued.
	}
	return true
}

func (c *Client) handleReconnect(message public.WSMessage) {
	log.Println("received replacement registration credential")
	c.cfg.JoinToken = message.FingerPrint
	if err := config.SaveJoinToken(c.cfg.ConfigFile, message.FingerPrint); err != nil {
		log.Printf("persist replacement registration credential failed: %v", err)
	}
}

func (c *Client) handleModelPriceUpdate(message public.WSMessage) {
	data, err := json.Marshal(message.Content)
	if err != nil {
		log.Printf("marshal model price update error: %v", err)
		return
	}

	var update public.ModelPriceUpdate
	if err := json.Unmarshal(data, &update); err != nil || update.Model == "" {
		log.Printf("invalid model price update: %v", err)
		return
	}

	c.modelsMu.Lock()
	for _, model := range c.Models {
		if model.Name == update.Model && (model.IPPM != update.IPPM || model.OPPM != update.OPPM || model.CIPPM != update.CIPPM) {
			model.IPPM = update.IPPM
			model.OPPM = update.OPPM
			model.CIPPM = update.CIPPM
			c.rotateRoutesLocked(model)
		}
	}
	if c.cfg.ModelPrices == nil {
		c.cfg.ModelPrices = make(map[string]config.ModelPrice)
	}
	price := c.cfg.ModelPrices[update.Model]
	price.InputPrice, price.OutputPrice, price.CachedInputPrice = update.IPPM, update.OPPM, update.CIPPM
	c.cfg.ModelPrices[update.Model] = price
	c.modelsMu.Unlock()

	// Re-advertise even on a replay: the gateway may have missed the rotation.
	// A zero timestamp cannot acknowledge an outstanding heartbeat.
	c.sendInventory("0")
	log.Printf("model price updated by server: %s %.6f/%.6f/%.6f", update.Model, update.IPPM, update.OPPM, update.CIPPM)
}

func (c *Client) handleAbort(fingerprint string) {
	cancel, ok := c.requestCancels.Load(fingerprint)
	log.Printf("ts_ms=%d side=node fp=%s event=abort_received matched=%t", time.Now().UnixMilli(), fingerprint, ok)
	if ok {
		cancel.(context.CancelFunc)()
	}
}

// containsVideoPart 检测请求体 JSON 中是否含视频 part（video_url）。
// go-openai 的 ChatMessagePart 不支持 video part，typed 路径反序列化会丢弃
// video_url 对象，因此检测到视频时必须走原始 JSON 透传。
func containsVideoPart(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), `"video_url"`)
}

func (c *Client) handleChatMessage(message public.WSMessage) {
	log.Printf("recieve chat message request: %v", message.FingerPrint)

	tmp, err := json.Marshal(message.Content)
	var openaiReq public.ExtendedChatRequest

	// 多格式：server 发送的 Content 是上游格式的原始 JSON（anthropic/responses）。
	// 通过 WSMessage.Format 判断，并把原始 JSON 放入 Thinking 字段，供对应引擎读取。
	format := message.Format
	if format == "" {
		format = "openai"
	}
	if format != "openai" {
		// Native content blocks and tool calls need not decode as OpenAI messages.
		var probe struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		err = json.Unmarshal(tmp, &probe)
		openaiReq.Model, openaiReq.Stream = probe.Model, probe.Stream
		openaiReq.Thinking = tmp
	} else if err == nil {
		err = json.Unmarshal(tmp, &openaiReq)
	}

	// 视频兜底：openai 上游格式下，若消息含 video part（video_url），说明 server
	// 未走 RawBody 透传（旧版本 server）。此时把原始 JSON 放入 RawBody，让 openai
	// 引擎走原始 JSON 直连上游，避免 ChatMessagePart 反序列化丢弃 video_url 对象。
	// （ChatMessagePart 无 video 字段，typed 路径重序列化后只剩 {"type":"video_url"}，
	// 上游会报 400 "video_url Field required"。）
	if format == "openai" && len(openaiReq.RawBody) == 0 && containsVideoPart(tmp) {
		openaiReq.RawBody = tmp
	}

	// ===== 链路日志：client 收到并解析后的请求体 =====
	if c.Debug {
		if rawBody, err := json.Marshal(openaiReq); err == nil {
			log.Printf("[TRACE] client received chat request %s format=%s body=%s", message.FingerPrint, format, string(rawBody))
		} else {
			log.Printf("[TRACE] client marshal received request error: %v", err)
		}
	}

	route := modelRoute{model: openaiReq.Model, format: format, id: message.TargetRouteID, generation: message.TargetGeneration}
	if err != nil || openaiReq.Model == "" {
		c.handleInference(message.FingerPrint, route, false, nil)
		return
	}
	c.handleInference(message.FingerPrint, route, openaiReq.Stream, func(ctx context.Context, engine inference.Engine, conn *websocket.Conn) error {
		return engine.HandleChat(ctx, message.FingerPrint, &openaiReq, conn)
	})
}

func (c *Client) handleEmbeddingMessage(message public.WSMessage) {
	log.Printf("recieve embedding request: %v", message.FingerPrint)

	tmp, _ := json.Marshal(message.Content)
	var openaiReq openai.EmbeddingRequest
	if err := json.Unmarshal(tmp, &openaiReq); err != nil || openaiReq.Model == "" {
		c.handleInference(message.FingerPrint, modelRoute{embedding: true}, false, nil)
		return
	}

	c.handleInference(message.FingerPrint, modelRoute{model: string(openaiReq.Model), embedding: true, id: message.TargetRouteID, generation: message.TargetGeneration}, false, func(ctx context.Context, engine inference.Engine, conn *websocket.Conn) error {
		return engine.HandleEmbedding(ctx, message.FingerPrint, &openaiReq, conn)
	})
}

func inferenceContext(parent context.Context, streaming bool) (context.Context, context.CancelFunc) {
	if streaming {
		// The gateway enforces the stream deadlines and cancels via ABORT or socket closure.
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, public.CHAT_MAX_TIME*time.Second)
}

func (c *Client) handleInference(fingerprint string, route modelRoute, streaming bool, infer func(context.Context, inference.Engine, *websocket.Conn) error) {
	ctx, cancel := inferenceContext(c.ctx, streaming)
	ctx = inference.WithRoute(ctx, public.ChatRoute{ID: route.id, Generation: route.generation, Format: route.format})
	var cancelOnce sync.Once
	cancelInference := func(reason string) {
		cancelOnce.Do(func() {
			if reason != "worker_exit" && ctx.Err() == nil {
				log.Printf("ts_ms=%d side=node fp=%s event=inference_cancel reason=%s", time.Now().UnixMilli(), fingerprint, reason)
			}
			cancel()
		})
	}
	// Register before returning to the control loop so an immediate ABORT can find the request.
	c.requestCancels.Store(fingerprint, context.CancelFunc(func() { cancelInference("abort_received") }))
	reserved := c.runtime.tryReserve()
	go func() {
		defer c.requestCancels.Delete(fingerprint)
		defer cancelInference("worker_exit")
		if reserved {
			defer c.runtime.release()
		}
		conn, err := openResponseConn(ctx, c.starFireHost, fingerprint)
		if err != nil {
			log.Printf("open response connection for %s: %v", fingerprint, err)
			return
		}
		var closeOnce sync.Once
		closeResponse := func(reason string) {
			closeOnce.Do(func() {
				log.Printf("ts_ms=%d side=node fp=%s event=response_ws_close reason=%s ctx_err=%v parent_ctx=%v",
					time.Now().UnixMilli(), fingerprint, reason, ctx.Err(), c.ctx.Err())
				_ = conn.Close()
			})
		}
		defer closeResponse("worker_exit")
		if !reserved {
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_ = inference.Failure(ctx, conn, fingerprint, public.OriginNode, "node_full", "node pool is full", nil)
			return
		}
		if infer == nil {
			_ = inference.Failure(ctx, conn, fingerprint, public.OriginNode, "invalid_request", "invalid inference request", nil)
			return
		}
		// Closing the response connection cancels inference even if the ABORT frame is lost.
		stop := context.AfterFunc(ctx, func() { closeResponse("inference_ctx_done") })
		defer stop()
		go func() {
			msgType, _, err := conn.ReadMessage()
			log.Printf("ts_ms=%d side=node fp=%s event=response_ws_read_return msg_type=%d read_err=%q ctx_err=%v",
				time.Now().UnixMilli(), fingerprint, msgType, fmt.Sprint(err), ctx.Err())
			cancelInference("response_ws_read_return")
		}()
		engine, actual, err := c.selectEngine(route)
		if err != nil {
			log.Printf("[%s] engine selection: %v", fingerprint, err)
			_ = inference.Failure(ctx, conn, fingerprint, public.OriginNode, "route_unavailable", err.Error(), err)
			return
		}
		if ctx.Err() == nil {
			kind := "chat"
			if route.embedding {
				kind = "embedding"
			}
			log.Printf("node dispatch: %s %s", engine.Name(), kind)
			if err := infer(inference.WithRoute(ctx, actual), engine, conn); err != nil {
				// The desktop log viewer recognizes the "handle inference " prefix.
				log.Printf("handle inference error: ts_ms=%d side=node fp=%s event=inference_error err=%q", time.Now().UnixMilli(), fingerprint, err)
			}
		}
	}()
}

func openResponseConn(ctx context.Context, host, fingerprint string) (*websocket.Conn, error) {
	wsScheme, wsHost, err := parseHost(host)
	if err != nil {
		return nil, fmt.Errorf("parse host error: %w", err)
	}
	u := url.URL{Scheme: wsScheme, Host: wsHost, Path: fmt.Sprintf("/response/%s", fingerprint)}
	log.Printf("open response connection: %s", u.String())

	dialCtx, cancel := context.WithTimeout(ctx, public.CHAT_MAX_TIME*time.Second)
	defer cancel()
	conn, res, err := websocket.DefaultDialer.DialContext(dialCtx, u.String(), http.Header{"User-Agent": {nodeUserAgent}})
	if err != nil {
		if res != nil {
			_ = res.Body.Close()
		}
		return nil, fmt.Errorf("websocket connect error: %w", err)
	}

	return conn, nil
}

func (c *Client) handleIncome(message public.WSMessage) {
	content, ok := message.Content.(map[string]interface{})
	if !ok {
		log.Printf("invalid income message content format")
		return
	}

	// 提取收益信息
	log.Printf("收到收益消息: %+v", content)

	// 提取各个字段
	usage, hasUsage := content["usage"].(map[string]interface{})
	income, hasIncome := content["income"]

	if !hasUsage || !hasIncome {
		log.Printf("income message missing required fields (usage: %v, income: %v)", hasUsage, hasIncome)
		return
	}

	// 将 income 转换为 float64
	var incomeValue float64
	switch v := income.(type) {
	case float64:
		incomeValue = v
	case float32:
		incomeValue = float64(v)
	case int:
		incomeValue = float64(v)
	case int64:
		incomeValue = float64(v)
	default:
		log.Printf("income value has unexpected type: %T", income)
		return
	}

	// 提取可选字段
	model := content["model"]
	totalIncome := content["total_income"]
	timestamp := content["timestamp"]

	// 构造 JSON 消息（发送给 Python 桌面应用）
	incomeData := map[string]interface{}{
		"type":     "income",
		"amount":   fmt.Sprintf("%.8f", incomeValue),
		"currency": "¥",
		"usage":    usage,
		"model":    model,
	}

	// 添加可选字段
	if totalIncome != nil {
		incomeData["total_income"] = totalIncome
	}
	if timestamp != nil {
		incomeData["timestamp"] = timestamp
	}

	jsonBytes, err := json.Marshal(incomeData)
	if err != nil {
		log.Printf("marshal income message error: %v", err)
		return
	}

	// 发送到 TCP 服务器
	if err := c.sendToTCPServer(jsonBytes); err != nil {
		log.Printf("发送收益到 TCP 服务器失败: %v", err)
	} else {
		log.Printf("✓ 收益已发送: %.8f ¥ (模型: %v, 总收益: %v)", incomeValue, model, totalIncome)
	}
}

// handleLatencyExceeded 处理 server 通知：网络延迟过高，暂不采纳该用户的模型算力。
// 将消息转发给 Python 桌面应用，由其提示用户。
func (c *Client) handleLatencyExceeded(message public.WSMessage) {
	content, ok := message.Content.(map[string]interface{})
	if !ok {
		log.Printf("invalid latency_exceeded message content format")
		return
	}

	model, _ := content["model"].(string)
	latency, _ := content["latency"].(float64)
	limit, _ := content["limit"].(float64)

	log.Printf("⚠️ 网络延迟过高，暂不采纳模型算力: model=%s latency=%.0fms limit=%.0fms", model, latency, limit)

	// 构造 JSON 消息（发送给 Python 桌面应用）
	notice := map[string]interface{}{
		"type":    "latency_exceeded",
		"model":   model,
		"latency": latency,
		"limit":   limit,
	}

	jsonBytes, err := json.Marshal(notice)
	if err != nil {
		log.Printf("marshal latency_exceeded message error: %v", err)
		return
	}

	if err := c.sendToTCPServer(jsonBytes); err != nil {
		log.Printf("发送延迟过高通知到 TCP 服务器失败: %v", err)
	}
}
