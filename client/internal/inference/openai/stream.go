package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"star-fire/client/internal/inference"
	"star-fire/pkg/public"

	"github.com/gorilla/websocket"
	"github.com/sashabaranov/go-openai"
)

// SDK v1.41 的 Recv 和 RecvRaw 都把 [DONE] 和传输 EOF 合并成 io.EOF。
// 每个请求单独保留响应体，仍由 SDK 校验、构造请求并解析 HTTP 错误。
type responseCapture struct {
	client openai.HTTPDoer
	resp   *http.Response
	info   *public.UpstreamErrorInfo
	body   bytes.Buffer
	stream bool
	sent   bool
}

func (c *responseCapture) Do(req *http.Request) (*http.Response, error) {
	c.sent = true
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	c.resp = resp
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, inference.MaxErrorBody))
		_ = resp.Body.Close()
		c.info = public.HTTPErrorInfo(resp.StatusCode, resp.Header, body)
		resp.Body = io.NopCloser(bytes.NewReader(body)) // SDK still constructs its APIError or RequestError.
	} else if !c.stream {
		// SDK success types omit error fields. Observe the bytes the SDK itself
		// reads, preserving its preflight, typed decoding and body lifecycle.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, &c.body), resp.Body}
	}
	return resp, nil
}

func (c *responseCapture) checkJSON(err error) error {
	if c.resp == nil || c.info != nil {
		return err
	}
	body := bytes.TrimSpace(c.body.Bytes())
	c.body = bytes.Buffer{}
	c.info = public.HTTPErrorInfo(c.resp.StatusCode, c.resp.Header, body)
	if err == nil && (len(body) == 0 || body[0] != '{' || !json.Valid(body)) {
		return errors.New("expected an upstream JSON object")
	}
	return err
}

func (e *Engine) captureSDK(stream bool) (*openai.Client, *responseCapture) {
	cfg := e.clientConfig
	if httpClient, ok := cfg.HTTPClient.(*http.Client); ok {
		copy := *httpClient
		copy.CheckRedirect = inference.StopRedirect
		cfg.HTTPClient = &copy
	}
	capture := &responseCapture{client: cfg.HTTPClient, stream: stream}
	cfg.HTTPClient = capture
	return openai.NewClientWithConfig(cfg), capture
}

func (c *responseCapture) failure(ctx context.Context, conn *websocket.Conn, fp string, err error) error {
	if c.info != nil {
		return inference.ReportError(ctx, conn, fp, c.info, "", err)
	}
	if !c.sent {
		message := "invalid SDK request"
		for _, known := range []error{openai.ErrChatCompletionInvalidModel, openai.ErrReasoningModelMaxTokensDeprecated, openai.ErrO1MaxTokensDeprecated, openai.ErrContentFieldsMisused, openai.ErrReasoningModelLimitationsLogprobs, openai.ErrReasoningModelLimitationsOther, openai.ErrO1BetaLimitationsMessageTypes, openai.ErrO1BetaLimitationsTools} {
			if errors.Is(err, known) {
				message = known.Error()
				break
			}
		}
		return inference.Failure(ctx, conn, fp, public.OriginNode, "invalid_request", message, err)
	}
	if c.resp == nil {
		return inference.Failure(ctx, conn, fp, public.OriginTransport, "connection_error", "upstream request failed", err)
	}
	return inference.Failure(ctx, conn, fp, public.OriginTransport, "invalid_response", "invalid upstream response", err)
}

func (e *Engine) handleSDKChat(ctx context.Context, fingerprint string, request openai.ChatCompletionRequest, conn *websocket.Conn) error {
	client, capture := e.captureSDK(false)
	resp, err := client.CreateChatCompletion(ctx, request)
	body := capture.body.Bytes()
	err = capture.checkJSON(err)
	if capture.info != nil || err != nil {
		return capture.failure(ctx, conn, fingerprint, err)
	}
	// Re-encoding SDK usage would turn an absent or null cached_tokens into 0.
	var content any = resp
	if d := resp.Usage.PromptTokensDetails; d != nil && d.CachedTokens == 0 {
		var raw struct {
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return capture.failure(ctx, conn, fingerprint, err)
		}
		content = struct {
			openai.ChatCompletionResponse
			Usage json.RawMessage `json:"usage"`
		}{resp, raw.Usage}
	}
	if err := conn.WriteJSON(public.WSMessage{Type: public.MESSAGE, Content: content, FingerPrint: fingerprint}); err != nil {
		return err
	}
	return conn.WriteJSON(public.WSMessage{Type: public.CLOSE, FingerPrint: fingerprint})
}

func (e *Engine) handleSDKChatStream(ctx context.Context, fingerprint string, request openai.ChatCompletionRequest, conn *websocket.Conn) error {
	client, capture := e.captureSDK(true)
	stream, err := client.CreateChatCompletionStream(ctx, request)
	if err != nil {
		return capture.failure(ctx, conn, fingerprint, err)
	}
	defer stream.Close()
	if capture.info != nil { // SDK treats redirects as successes.
		return capture.failure(ctx, conn, fingerprint, nil)
	}
	return forwardChatStream(ctx, capture.resp, conn, fingerprint, false)
}

func forwardChatStream(ctx context.Context, resp *http.Response, conn *websocket.Conn, fingerprint string, kimi bool) error {
	reader, err := inference.StreamReader(ctx, conn, fingerprint, resp)
	if err != nil {
		return err
	}
	finished := false
	closeMsg := public.WSMessage{Type: public.CLOSE, FingerPrint: fingerprint}
	var pendingUsage json.RawMessage
	for {
		event, data, err := inference.ReadEvent(reader)
		if err == io.EOF && finished {
			break
		}
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			summary := "read chat stream failed"
			if errors.Is(err, io.ErrUnexpectedEOF) {
				summary = "read chat stream: unexpected EOF"
			}
			return inference.Failure(ctx, conn, fingerprint, public.OriginTransport, "read_error", summary, err)
		}
		if info := inference.EventEvidence(resp, event, data); info != nil {
			return inference.ReportError(ctx, conn, fingerprint, info, "", nil)
		}
		if bytes.Equal(data, []byte(public.ChatStreamDone)) {
			closeMsg.Content = public.ChatStreamDone
			break
		}
		chunk, err := public.DecodeChatStreamChunk(data)
		if err != nil {
			return inference.Failure(ctx, conn, fingerprint, public.OriginTransport, "invalid_stream", "decode chat stream failed", err)
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != "" {
			finished = true
		}
		if kimi && chunk.EffectiveUsage() != nil {
			if len(chunk.Choices) == 0 {
				pendingUsage = nil // 独立 usage 是最终值，直接透传。
			} else {
				data, pendingUsage, err = splitKimiUsage(data)
				if err != nil {
					return inference.Failure(ctx, conn, fingerprint, public.OriginTransport, "invalid_stream", "invalid chat usage", err)
				}
			}
		}
		if err := conn.WriteJSON(public.WSMessage{Type: public.MESSAGE_STREAM, Content: json.RawMessage(data), FingerPrint: fingerprint}); err != nil {
			return err
		}
	}
	if pendingUsage != nil {
		if err := conn.WriteJSON(public.WSMessage{Type: public.MESSAGE_STREAM, Content: pendingUsage, FingerPrint: fingerprint}); err != nil {
			return err
		}
	}
	return conn.WriteJSON(closeMsg)
}
