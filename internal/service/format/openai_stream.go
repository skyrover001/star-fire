package format

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/sashabaranov/go-openai"

	"star-fire/pkg/public"
)

func chatDeltas(c *public.ChatStreamChunk) (events []*public.CanonicalStreamEvent, tools []openai.ToolCall) {
	if len(c.Choices) == 0 {
		return nil, nil
	}
	d := c.Choices[0].Delta
	reasoning := d.ReasoningContent
	if reasoning == "" {
		reasoning = d.Reasoning
	}
	if reasoning != "" {
		events = append(events, &public.CanonicalStreamEvent{Type: public.StreamEventThinkingDelta, Text: reasoning})
	}
	if d.Content != "" {
		events = append(events, &public.CanonicalStreamEvent{Type: public.StreamEventTextDelta, Text: d.Content})
	}
	return events, d.ToolCalls
}

// ParseUpstreamStreamEvent 仅兼容独立的单事件帧；混合帧必须由每流累积器展开。
func (*OpenAIConverter) ParseUpstreamStreamEvent(data []byte) (*public.CanonicalStreamEvent, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte(public.ChatStreamDone)) {
		return nil, nil
	}
	chunk, err := public.DecodeChatStreamChunk(data)
	if err != nil {
		return nil, err
	}
	events, tools := chatDeltas(chunk)
	var a ChatStreamAccumulator
	a.recordEnd(chunk)
	for _, tc := range tools {
		events = append(events, &public.CanonicalStreamEvent{
			Type:     public.StreamEventToolCallDelta,
			ToolCall: &public.CanonicalToolCall{ID: tc.ID, Name: tc.Function.Name, Index: tc.Index, Arguments: marshalString(tc.Function.Arguments)},
		})
	}
	if a.usage != nil || a.finishReason != "" {
		events = append(events, a.doneEvent())
	}
	switch len(events) {
	case 0:
		return nil, nil
	case 1:
		return events[0], nil
	default:
		return nil, errors.New("openai: mixed stream chunk requires NewStreamAccumulator")
	}
}

// ChatStreamAccumulator holds tool identities and terminal metadata for one Chat stream.
// Its zero value is ready to use.
type ChatStreamAccumulator struct {
	tools        map[int]*chatToolState
	finishReason string
	usage        *public.CanonicalUsage
	sawChoice    bool
	done         bool
}

type chatToolState struct {
	streamTool
	pending []string
}

func (*OpenAIConverter) NewStreamAccumulator() StreamAccumulator {
	return &ChatStreamAccumulator{}
}

func (a *ChatStreamAccumulator) recordEnd(c *public.ChatStreamChunk) {
	if usage := c.EffectiveUsage(); usage != nil {
		u := usageToCanonical(*usage)
		a.usage = &u
	}
	if len(c.Choices) != 0 && c.Choices[0].FinishReason != "" {
		a.finishReason = string(c.Choices[0].FinishReason)
	}
}

func (a *ChatStreamAccumulator) doneEvent() *public.CanonicalStreamEvent {
	return &public.CanonicalStreamEvent{Type: public.StreamEventDone, FinishReason: a.finishReason, Usage: a.usage}
}

func (a *ChatStreamAccumulator) Feed(data []byte) ([]*public.CanonicalStreamEvent, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte(public.ChatStreamDone)) {
		ev, err := a.finish(true)
		if ev == nil {
			return nil, err
		}
		return []*public.CanonicalStreamEvent{ev}, nil
	}
	chunk, err := public.DecodeChatStreamChunk(data)
	if err != nil {
		return nil, err
	}
	return a.FeedChunk(chunk)
}

// FeedChunk accepts a decoded chunk so metering and conversion share one decode.
func (a *ChatStreamAccumulator) FeedChunk(chunk *public.ChatStreamChunk) ([]*public.CanonicalStreamEvent, error) {
	if a.done {
		return nil, errors.New("openai: data after stream termination")
	}
	// An empty answer can have a choice without producing any text delta.
	a.sawChoice = a.sawChoice || len(chunk.Choices) != 0
	a.recordEnd(chunk)
	events, calls := chatDeltas(chunk)
	if len(calls) != 0 && a.tools == nil {
		a.tools = make(map[int]*chatToolState)
	}
	for _, tc := range calls {
		index := 0
		if tc.Index != nil {
			index = *tc.Index
			if index < 0 {
				return nil, fmt.Errorf("openai: negative tool index %d", index)
			}
		} else {
			if len(calls) != 1 || len(a.tools) > 1 {
				return nil, errors.New("openai: ambiguous tool delta without index")
			}
			for i := range a.tools {
				index = i
			}
		}
		s := a.tools[index]
		if s == nil {
			s = &chatToolState{streamTool: streamTool{index: index}}
			a.tools[index] = s
		}
		out, err := s.feed(index, tc)
		if err != nil {
			return nil, err
		}
		events = append(events, out...)
	}
	return events, nil
}

func (s *chatToolState) feed(index int, tc openai.ToolCall) ([]*public.CanonicalStreamEvent, error) {
	if strings.TrimSpace(tc.ID) != "" {
		if s.id != "" && s.id != tc.ID {
			return nil, fmt.Errorf("openai: conflicting ID for tool index %d", index)
		}
		s.id = tc.ID
	}
	if strings.TrimSpace(tc.Function.Name) != "" {
		if s.name != "" && s.name != tc.Function.Name {
			return nil, fmt.Errorf("openai: conflicting name for tool index %d", index)
		}
		s.name = tc.Function.Name
	}
	args := tc.Function.Arguments
	if s.id == "" || s.name == "" {
		if args != "" {
			s.pending = append(s.pending, args)
		}
		return nil, nil
	}
	var events []*public.CanonicalStreamEvent
	for _, part := range s.pending {
		events = append(events, s.delta(part))
	}
	s.pending = nil
	if args != "" || !s.started {
		events = append(events, s.delta(args))
	}
	return events, nil
}

func (a *ChatStreamAccumulator) Flush() (*public.CanonicalStreamEvent, error) { return a.finish(false) }

func (a *ChatStreamAccumulator) finish(explicitDone bool) (*public.CanonicalStreamEvent, error) {
	if a.done {
		return nil, nil
	}
	if !a.sawChoice {
		return nil, errors.New("openai: stream ended without a choice")
	}
	for index, s := range a.tools {
		if s.id == "" {
			return nil, fmt.Errorf("openai: missing ID for tool index %d", index)
		}
		if s.name == "" {
			return nil, fmt.Errorf("openai: missing name for tool index %d", index)
		}
	}
	if !explicitDone && a.finishReason == "" {
		return nil, errors.New("openai: stream ended without finish_reason or [DONE]")
	}
	a.done = true
	return a.doneEvent(), nil
}
