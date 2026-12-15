package format

import (
	"testing"

	"star-fire/pkg/public"
)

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
