package format

import (
	"encoding/json"
	"slices"
	"testing"

	"star-fire/pkg/public"
)

func TestInterleavedChatTools(t *testing.T) {
	events := feedAll(t, (&OpenAIConverter{}).NewStreamAccumulator(), []string{
		`{"choices":[{"delta":{"content":"checking","tool_calls":[{"index":0,"id":"call_a","function":{"name":"first","arguments":"{\"x\":"}},{"index":1,"id":"call_b","function":{"name":"second","arguments":"{\"y\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}},{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	})
	ids := []string{"call_a", "call_b"}
	names := []string{"first", "second"}
	args := []string{`{"x":1}`, `{"y":2}`}
	t.Run("Responses", func(t *testing.T) {
		w := (&ResponsesConverter{}).NewUserStreamWriter()
		var items, deltas [2]string
		var argsDone, closed [2]bool
		var terminal int
		for _, ev := range events {
			frames, err := w.Write(ev)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range frames {
				var e struct {
					Type, Delta, Name, Arguments string
					Index                        int    `json:"output_index"`
					ItemID                       string `json:"item_id"`
					Item                         responsesItem
					Response                     responsesResponse
				}
				if err := json.Unmarshal(f, &e); err != nil {
					t.Fatal(err)
				}
				i := e.Index - 1 // output[0] is the preceding text
				switch e.Type {
				case "response.output_item.added", "response.output_item.done":
					if e.Item.Type == "message" {
						continue
					}
					if i < 0 || i >= len(ids) || e.Item.CallID != ids[i] || e.Item.Name != names[i] {
						t.Fatalf("unexpected tool: %s", f)
					}
					if e.Type == "response.output_item.added" {
						if items[i] != "" || e.Item.ID == "" {
							t.Fatalf("invalid start: %s", f)
						}
						items[i] = e.Item.ID
					} else {
						if !argsDone[i] || closed[i] || e.Item.ID != items[i] || e.Item.Arguments != args[i] {
							t.Fatalf("invalid close: %s", f)
						}
						closed[i] = true
					}
				case "response.function_call_arguments.delta", "response.function_call_arguments.done":
					if i < 0 || i >= len(ids) || items[i] == "" || e.ItemID != items[i] || argsDone[i] {
						t.Fatalf("misrouted or late arguments: %s", f)
					}
					if e.Type == "response.function_call_arguments.delta" {
						deltas[i] += e.Delta
					} else {
						if e.Name != names[i] || e.Arguments != deltas[i] {
							t.Fatalf("wrong final arguments: %s", f)
						}
						argsDone[i] = true
					}
				case "response.completed":
					terminal++
					out := e.Response.Output
					if len(out) != 3 || out[0].Type != "message" {
						t.Fatalf("wrong output: %s", f)
					}
					for j, item := range out[1:] {
						if item.ID != items[j] || item.CallID != ids[j] || item.Name != names[j] || item.Arguments != args[j] {
							t.Fatalf("wrong final item: %s", f)
						}
					}
				}
			}
		}
		if terminal != 1 || !closed[0] || !closed[1] || items[0] == items[1] || !slices.Equal(deltas[:], args) {
			t.Fatalf("items %q, closed %v, deltas %q, terminal %d", items, closed, deltas, terminal)
		}
	})
	t.Run("Chat indexes", func(t *testing.T) {
		var got, gotIDs, gotNames [2]string
		for _, ev := range events {
			if ev.ToolCall == nil {
				continue
			}
			frame, err := (&OpenAIConverter{}).BuildUserStreamEvent(ev)
			if err != nil {
				t.Fatal(err)
			}
			chunk, err := public.DecodeChatStreamChunk(frame)
			if err != nil {
				t.Fatal(err)
			}
			call := chunk.Choices[0].Delta.ToolCalls[0]
			if call.Index == nil || *call.Index < 0 || *call.Index >= len(ids) {
				t.Fatalf("wrong tool index: %s", frame)
			}
			i := *call.Index
			gotIDs[i] += call.ID
			gotNames[i] += call.Function.Name
			got[i] += call.Function.Arguments
		}
		if !slices.Equal(got[:], args) || !slices.Equal(gotIDs[:], ids) || !slices.Equal(gotNames[:], names) {
			t.Fatalf("Chat calls: ids=%q names=%q args=%q", gotIDs, gotNames, got)
		}
	})
	t.Run("Anthropic blocks", func(t *testing.T) {
		w := (&AnthropicConverter{}).NewUserStreamWriter()
		active, next := -1, 0
		var got [2]string
		for _, ev := range events {
			frames, err := w.Write(ev)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range frames {
				var e struct {
					Type  string
					Index int
					Block anthropicContentBlock `json:"content_block"`
					Delta struct {
						Partial string `json:"partial_json"`
					}
				}
				if err := json.Unmarshal(f, &e); err != nil {
					t.Fatal(err)
				}
				switch e.Type {
				case "content_block_start":
					if active != -1 || e.Index != next || next > 2 {
						t.Fatalf("invalid start: %s", f)
					}
					if next > 0 && (e.Block.ID != ids[next-1] || e.Block.Name != names[next-1]) {
						t.Fatalf("wrong tool: %s", f)
					}
					active, next = next, next+1
				case "content_block_delta", "content_block_stop":
					if e.Index != active || active < 0 {
						t.Fatalf("invalid block lifecycle: %s", f)
					}
					if active > 0 {
						got[active-1] += e.Delta.Partial
					}
					if e.Type == "content_block_stop" {
						active = -1
					}
				}
			}
		}
		if active != -1 || next != 3 || !slices.Equal(got[:], args) {
			t.Fatalf("open %d, blocks %d, args %q", active, next, got)
		}
	})
}

func TestResponsesParallelSnapshots(t *testing.T) {
	acc := (&ResponsesConverter{}).NewStreamAccumulator()
	events := feedAll(t, acc, []string{
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"first","arguments":""}}`,
		`{"type":"response.custom_tool_call_input.delta","item_id":"ct_b","delta":"abc"}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"custom_tool_call","id":"ct_b","call_id":"call_b","name":"apply_patch","input":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_a","delta":"{\"x\":"}`,
		`{"type":"response.custom_tool_call_input.done","output_index":2,"input":"abcdef"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"first","arguments":"{\"x\":1}"}}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_a","arguments":"{\"x\":1}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"first","arguments":"{\"x\":1}"}}`,
		`{"type":"response.output_item.done","item":{"type":"custom_tool_call","id":"ct_b","call_id":"call_b","name":"apply_patch","input":"abcdef"}}`,
		`{"type":"response.completed","response":{"status":"completed"}}`,
	})
	parts := map[string][]string{}
	for _, ev := range events {
		if call := ev.ToolCall; call != nil {
			parts[call.ID] = append(parts[call.ID], rawToString(call.Arguments))
		}
	}
	if len(parts) != 2 || !slices.Equal(parts["call_a"], []string{"", `{"x":`, `1}`}) || !slices.Equal(parts["call_b"], []string{"abc", "def"}) {
		t.Fatalf("tool deltas = %#v", parts)
	}
}

func TestResponsesEarlyArgumentSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name         string
		early        []string
		added, done  string
		callID, args string
	}{
		{
			name: "function snapshot with mixed identifiers",
			early: []string{
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"x\":"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc","delta":"1"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc","output_index":0,"arguments":"{\"x\":1}"}`,
			},
			added:  `{"type":"response.output_item.added","item":{"type":"function_call","id":"fc","call_id":"call_f","name":"f","arguments":""}}`,
			done:   `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_f","name":"f","arguments":"{\"x\":1}"}}`,
			callID: "call_f", args: `{"x":1}`,
		},
		{
			name: "custom snapshot",
			early: []string{
				`{"type":"response.custom_tool_call_input.delta","item_id":"ct","delta":"patch"}`,
				`{"type":"response.custom_tool_call_input.done","output_index":0,"input":"patch body"}`,
			},
			added:  `{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call_c","name":"apply_patch","input":"patch"}}`,
			done:   `{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call_c","name":"apply_patch","input":"patch body"}}`,
			callID: "call_c", args: "patch body",
		},
		{
			name: "late item carries an initial prefix before a buffered delta",
			early: []string{
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"1}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc","arguments":"{\"x\":1}"}`,
			},
			added:  `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call_f","name":"f","arguments":"{\"x\":"}}`,
			done:   `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call_f","name":"f","arguments":"{\"x\":1}"}}`,
			callID: "call_f", args: `{"x":1}`,
		},
		{
			name: "legacy custom suffix",
			early: []string{
				`{"type":"response.custom_tool_call_input.delta","item_id":"ct","delta":"patch"}`,
				`{"type":"response.custom_tool_call_input.done","output_index":0,"arguments":" body"}`,
			},
			added:  `{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call_c","name":"apply_patch","input":""}}`,
			done:   `{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call_c","name":"apply_patch","input":"patch body"}}`,
			callID: "call_c", args: "patch body",
		},
		{
			name: "legacy custom snapshot",
			early: []string{
				`{"type":"response.custom_tool_call_input.delta","item_id":"ct","delta":"patch"}`,
				`{"type":"response.custom_tool_call_input.done","output_index":0,"arguments":"patch body"}`,
			},
			added:  `{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call_c","name":"apply_patch","input":""}}`,
			done:   `{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call_c","name":"apply_patch","input":"patch body"}}`,
			callID: "call_c", args: "patch body",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := (&ResponsesConverter{}).NewStreamAccumulator()
			for _, frame := range tc.early {
				if early := feedNoErr(t, acc, frame); len(early) != 0 {
					t.Fatalf("emitted tool events before registration: %v", early)
				}
			}
			var args string
			for i, ev := range feedNoErr(t, acc, tc.added) {
				call := ev.ToolCall
				if call == nil || call.ID != tc.callID || call.Continuation != (i > 0) {
					t.Fatalf("unexpected tool event: %+v", ev)
				}
				args += rawToString(call.Arguments)
			}
			if args != tc.args {
				t.Errorf("registered arguments = %q, want %q", args, tc.args)
			}
			if repeated := feedNoErr(t, acc, tc.done); len(repeated) != 0 {
				t.Errorf("item completion emitted duplicate arguments: %v", repeated)
			}
		})
	}
}

func TestResponsesConflictingSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		early []string
		final string
	}{
		{
			name:  "different function args",
			early: []string{`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"f","arguments":"{\"x\":1}"}}`},
			final: `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"f","arguments":"{\"x\":2}"}}`,
		},
		{
			name:  "snapshot matches suffix only",
			early: []string{`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call","name":"apply_patch","input":"patch body"}}`},
			final: `{"type":"response.custom_tool_call_input.done","item_id":"ct","input":" body"}`,
		},
		{
			name:  "explicit empty input",
			early: []string{`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct","call_id":"call","name":"apply_patch","input":"patch"}}`},
			final: `{"type":"response.custom_tool_call_input.done","item_id":"ct","input":""}`,
		},
		{
			name: "conflict before tool registration",
			early: []string{
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"x\":"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc","arguments":"{\"y\":1}"}`,
			},
			final: `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"f","arguments":""}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := (&ResponsesConverter{}).NewStreamAccumulator()
			for _, frame := range tc.early {
				feedNoErr(t, acc, frame)
			}
			frames, err := acc.Feed([]byte(tc.final))
			if err == nil || len(frames) != 0 {
				t.Fatalf("conflicting snapshot emitted %v, err %v", frames, err)
			}
		})
	}
}

func TestResponsesToolReferenceConflict(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"f"}}`
	for _, tc := range []struct {
		name   string
		before []string
		final  string
	}{
		{
			name:   "call ID changed in final response",
			before: []string{added},
			final:  `{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","id":"fc","call_id":"other","name":"f","arguments":"{}"}]}}`,
		},
		{
			name:   "function name changed",
			before: []string{added},
			final:  `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"g","arguments":"{}"}}`,
		},
		{
			name:   "tool type changed",
			before: []string{added},
			final:  `{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"fc","call_id":"call","name":"f","input":"{}"}}`,
		},
		{
			name: "identifiers refer to different calls",
			before: []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"first"}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"second"}}`,
			},
			final: `{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":1,"delta":"{}"}`,
		},
		{
			name: "late identifier would reorder emitted arguments",
			before: []string{
				`{"type":"response.function_call_arguments.delta","item_id":"fc","delta":"{\"x\":"}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_f","name":"f"}}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"1}"}`,
			},
			final: `{"type":"response.function_call_arguments.done","item_id":"fc","output_index":0,"arguments":"{\"x\":1}"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := (&ResponsesConverter{}).NewStreamAccumulator()
			for _, frame := range tc.before {
				feedNoErr(t, acc, frame)
			}
			events, err := acc.Feed([]byte(tc.final))
			if err == nil || len(events) != 0 {
				t.Fatalf("ambiguous tool fragment emitted %v, err %v", events, err)
			}
		})
	}
}
