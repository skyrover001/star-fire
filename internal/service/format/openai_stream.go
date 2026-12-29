package format

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sashabaranov/go-openai"

	"star-fire/pkg/public"
)

type chatUserWriter struct {
	meta         chatCompletion
	includeUsage bool
}

func (*OpenAIConverter) NewUserStreamWriter() UserStreamWriter {
	return &chatUserWriter{
		meta:         chatCompletion{ID: "chatcmpl-" + randSuffix(), Object: "chat.completion.chunk", Created: timeNowUnix()},
		includeUsage: true,
	}
}

func (w *chatUserWriter) SetModel(model string)        { w.meta.Model = model }
func (w *chatUserWriter) SetIncludeUsage(include bool) { w.includeUsage = include }

func (w *chatUserWriter) Write(ev *public.CanonicalStreamEvent) ([][]byte, error) {
	chunk := w.meta
	chunk.Choices = chatStreamChoices(ev)
	if len(chunk.Choices) == 0 {
		return nil, nil
	}
	var frame []byte
	var err error
	if w.includeUsage {
		// With include_usage, every choice chunk must carry an explicit JSON null.
		frame, err = json.Marshal(struct {
			chatCompletion
			Usage *openai.Usage `json:"usage"`
		}{chatCompletion: chunk})
	} else {
		frame, err = json.Marshal(chunk)
	}
	if err != nil {
		return nil, err
	}
	if !w.includeUsage || ev.Type != public.StreamEventDone || ev.Usage == nil {
		return [][]byte{frame}, nil
	}
	u := canonicalToUsage(*ev.Usage)
	chunk.Choices, chunk.Usage = []chatChoice{}, &u
	trailer, err := json.Marshal(chunk)
	if err != nil {
		return nil, err
	}
	return [][]byte{frame, trailer}, nil
}

func (*chatUserWriter) Flush() ([][]byte, error) { return nil, nil }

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
	declarations []public.CanonicalTool
	tools        map[int]*chatToolState
	finishReason string
	usage        *public.CanonicalUsage
	sawChoice    bool
	done         bool
}

type chatToolState struct {
	streamTool
	pending []string
	args    strings.Builder
}

func (c *OpenAIConverter) NewStreamAccumulator() StreamAccumulator {
	return &ChatStreamAccumulator{declarations: c.tools}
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
		out, err := s.feed(index, tc, a.declarations)
		if err != nil {
			return nil, err
		}
		events = append(events, out...)
	}
	return events, nil
}

func (s *chatToolState) feed(index int, tc openai.ToolCall, tools []public.CanonicalTool) ([]*public.CanonicalStreamEvent, error) {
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
		s.toolType = declaredToolType(tools, s.name)
	}
	args := tc.Function.Arguments
	s.args.WriteString(args)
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
		if s.toolType == "function" && a.finishReason != "length" && a.finishReason != "content_filter" && parseFunctionArgs(s.args.String()) == nil {
			return nil, fmt.Errorf("openai: invalid function arguments for tool index %d", index)
		}
	}
	if !explicitDone && a.finishReason == "" {
		return nil, errors.New("openai: stream ended without finish_reason or [DONE]")
	}
	a.done = true
	return a.doneEvent(), nil
}
