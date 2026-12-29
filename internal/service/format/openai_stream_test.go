package format

import (
	"testing"

	"star-fire/pkg/public"
)

func TestStreamMissingUsage(t *testing.T) {
	for _, tc := range []struct {
		conv   AccumulatingConverter
		frames []string
	}{
		{&AnthropicConverter{}, []string{
			`{"type":"message_start","message":{}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`,
		}},
		{&ResponsesConverter{}, []string{`{"type":"response.completed","response":{"status":"completed"}}`}},
		{&ResponsesConverter{}, []string{`{"type":"response.done","response":{"status":"completed","usage":null}}`}},
	} {
		events := feedAll(t, tc.conv.NewStreamAccumulator(), tc.frames)
		if len(events) != 1 || events[0].Type != public.StreamEventDone || events[0].Usage != nil {
			t.Errorf("%T: expected successful empty answer without usage, got %+v", tc.conv, events)
		}
	}
}

func TestOpenAIUsageCacheMeasurement(t *testing.T) {
	for _, conv := range []UserStreamWriterConverter{&OpenAIConverter{}, &ResponsesConverter{}} {
		for _, missing := range []bool{true, false} {
			u := public.CanonicalUsage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11, CacheReadMissing: missing}
			body, err := conv.BuildResponse(&public.CanonicalResponse{Usage: u, FinishReason: "stop"})
			if err != nil {
				t.Fatal(err)
			}
			if parsed, err := conv.ParseUpstreamResponse(body); err != nil || parsed.Usage != u {
				t.Errorf("%T changed cache measurement (missing=%t): %s (%v)", conv, missing, body, err)
			}
			done := &public.CanonicalStreamEvent{Type: public.StreamEventDone, Usage: &u, FinishReason: "stop"}
			frames, err := conv.NewUserStreamWriter().Write(done)
			if err != nil || len(frames) == 0 {
				t.Fatalf("%T missing terminal frames: %v", conv, err)
			}
			single, err := conv.BuildUserStreamEvent(done)
			if err != nil {
				t.Fatal(err)
			}
			for _, frame := range [][]byte{single, frames[len(frames)-1]} {
				if ev, err := conv.ParseUpstreamStreamEvent(frame); err != nil || ev == nil || ev.Usage == nil || *ev.Usage != u {
					t.Errorf("%T changed stream measurement (missing=%t): %s (%v)", conv, missing, frame, err)
				}
			}
		}
	}
}

func TestChatAccumulatorRequiresChoice(t *testing.T) {
	const usage = `{"choices":[],"usage":{"total_tokens":7}}`
	for _, tc := range []struct {
		name, frame string
		valid       bool
	}{
		{"done-only", "", false},
		{"usage-only", usage, false},
		{"metadata-only", `{"id":"meta","choices":[]}`, false},
		{"empty-content", `{"choices":[{"delta":{"role":"assistant","content":""}}]}`, true},
		{"finish-only", `{"choices":[{"finish_reason":"stop"}]}`, true},
		{"reasoning", `{"choices":[{"delta":{"reasoning":"thinking"}}]}`, true},
		{"tool", `{"choices":[{"delta":{"tool_calls":[{"id":"c","function":{"name":"f","arguments":"{}"}}]}}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var acc ChatStreamAccumulator
			if tc.frame != "" {
				if _, err := acc.Feed([]byte(tc.frame)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.valid {
				if events, err := acc.Feed([]byte(usage)); err != nil || len(events) != 0 {
					t.Fatalf("usage produced events %v, err %v", events, err)
				}
			}
			events, err := acc.Feed([]byte(public.ChatStreamDone))
			if !tc.valid {
				if err == nil || len(events) != 0 {
					t.Fatalf("stream without a choice completed: events=%v err=%v", events, err)
				}
				return
			}
			if err != nil || len(events) != 1 || events[0].Type != public.StreamEventDone || events[0].Usage == nil || events[0].Usage.TotalTokens != 7 {
				t.Fatalf("missing successful terminal usage: events=%v err=%v", events, err)
			}
		})
	}
}
