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

// ValidResponsesTerminal accepts response.done as an alias, not as proof of success by itself.
func ValidResponsesTerminal(event, status string, responseError json.RawMessage) bool {
	return (len(responseError) == 0 || string(responseError) == "null") &&
		(status == "completed" || status == "incomplete") &&
		(event == "response.done" || event == "response."+status)
}

// ChatUsage keeps the SDK's billing fields while distinguishing an explicit
// cache miss from absent or null cached_tokens, including choice-level usage.
type ChatUsage struct {
	openai.Usage
	CacheReadMissing bool `json:"-"`
}

func (u *ChatUsage) UnmarshalJSON(data []byte) error {
	var wire struct {
		openai.Usage
		Details *struct {
			openai.PromptTokensDetails
			CachedTokens *int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	u.Usage = wire.Usage
	u.CacheReadMissing = wire.Details == nil || wire.Details.CachedTokens == nil
	if d := wire.Details; d != nil {
		u.PromptTokensDetails = &d.PromptTokensDetails
		if d.CachedTokens != nil {
			u.PromptTokensDetails.CachedTokens = *d.CachedTokens
		}
	}
	return nil
}

// ChatStreamChunk contains the fields needed for conversion and metering. Nodes forward the original JSON.
type ChatStreamChunk struct {
	Choices []struct {
		Delta struct {
			openai.ChatCompletionStreamChoiceDelta
			Reasoning string `json:"reasoning"`
		} `json:"delta"`
		FinishReason openai.FinishReason `json:"finish_reason"`
		Usage        *ChatUsage          `json:"usage,omitempty"` // Kimi may place usage on a choice.
	} `json:"choices"`
	Usage *ChatUsage `json:"usage"`
}

// EffectiveUsage also accepts Kimi's choice-level usage. A later usage-only chunk can supersede it.
func (c *ChatStreamChunk) EffectiveUsage() *ChatUsage {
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
