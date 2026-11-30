package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"star-fire/pkg/public"

	"github.com/gorilla/websocket"
	"github.com/sashabaranov/go-openai"
)

// SDK v1.41 的 Recv 和 RecvRaw 都把 [DONE] 和传输 EOF 合并成 io.EOF。
// 每个请求单独保留响应体，仍由 SDK 校验、构造请求并解析 HTTP 错误。
type streamBodyCapture struct {
	client openai.HTTPDoer
	body   io.ReadCloser
}

func (c *streamBodyCapture) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err == nil {
		c.body = resp.Body
	}
	return resp, err
}

func (e *Engine) handleSDKChatStream(ctx context.Context, fingerprint string, request openai.ChatCompletionRequest, conn *websocket.Conn) error {
	cfg := e.clientConfig
	capture := &streamBodyCapture{client: cfg.HTTPClient}
	cfg.HTTPClient = capture
	stream, err := openai.NewClientWithConfig(cfg).CreateChatCompletionStream(ctx, request)
	if err != nil {
		// HTTP 错误时 SDK 已读取响应体，但没有返回可关闭的 stream。
		if capture.body != nil {
			_ = capture.body.Close()
		}
		var apiErr *openai.APIError
		if errors.As(err, &apiErr) {
			err = fmt.Errorf("API error (type %s): %w", apiErr.Type, err)
		}
		return reportChatError(conn, fingerprint, fmt.Errorf("create chat completion error: %w", err))
	}
	defer stream.Close()
	return forwardChatStream(capture.body, conn, fingerprint, false)
}

func reportChatError(conn *websocket.Conn, fingerprint string, cause error) error {
	if err := conn.WriteJSON(public.WSMessage{Type: public.MODEL_ERROR, Content: cause.Error(), FingerPrint: fingerprint}); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func forwardChatStream(body io.Reader, conn *websocket.Conn, fingerprint string, kimi bool) error {
	reader := bufio.NewReader(body)
	finished := false
	closeMsg := public.WSMessage{Type: public.CLOSE, FingerPrint: fingerprint}
	var pendingUsage json.RawMessage
	for {
		data, err := public.ReadChatStreamData(reader)
		if err == io.EOF && finished {
			break
		}
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return reportChatError(conn, fingerprint, fmt.Errorf("read chat stream: %w", err))
		}
		if bytes.Equal(data, []byte(public.ChatStreamDone)) {
			closeMsg.Content = public.ChatStreamDone
			break
		}
		chunk, err := public.DecodeChatStreamChunk(data)
		if err != nil {
			return reportChatError(conn, fingerprint, fmt.Errorf("decode chat stream: %w", err))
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
					return reportChatError(conn, fingerprint, err)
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
