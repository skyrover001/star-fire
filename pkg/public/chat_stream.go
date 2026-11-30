package public

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/sashabaranov/go-openai"
)

// ReadChatStreamData reads one Chat SSE data line. Keep [DONE] distinct from a clean EOF.
func ReadChatStreamData(r *bufio.Reader) ([]byte, error) {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
			if data = bytes.TrimSpace(data); len(data) != 0 {
				return data, nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
}

// ChatStreamChunk contains the fields needed for conversion and metering. Nodes forward the original JSON.
type ChatStreamChunk struct {
	Choices []struct {
		Delta struct {
			openai.ChatCompletionStreamChoiceDelta
			Reasoning string `json:"reasoning"`
		} `json:"delta"`
		FinishReason openai.FinishReason `json:"finish_reason"`
		Usage        *openai.Usage       `json:"usage,omitempty"` // Kimi may place usage on a choice.
	} `json:"choices"`
	Usage *openai.Usage `json:"usage"`
}

// EffectiveUsage also accepts Kimi's choice-level usage. A later usage-only chunk can supersede it.
func (c *ChatStreamChunk) EffectiveUsage() *openai.Usage {
	for _, choice := range c.Choices {
		if choice.Usage != nil {
			return choice.Usage
		}
	}
	return c.Usage
}

func DecodeChatStreamChunk(data []byte) (*ChatStreamChunk, error) {
	var wire *struct {
		ChatStreamChunk
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, errors.New("openai: expected a stream chunk object")
	}
	if len(wire.Error) != 0 && string(wire.Error) != "null" {
		return nil, fmt.Errorf("openai: upstream stream error: %s", wire.Error)
	}
	return &wire.ChatStreamChunk, nil
}
