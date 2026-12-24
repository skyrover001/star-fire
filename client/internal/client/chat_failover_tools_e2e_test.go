//go:build failover_e2e

package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"star-fire/pkg/public"
)

const lookupSchema = `{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`
const lookupArgs = `{"q":"hello"}`
const chatLookup = `{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"hello\"}"}}`
const responsesLookup = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"hello\"}","status":"completed"}`
const messagesLookup = `{"type":"tool_use","id":"call_1","name":"lookup","input":` + lookupArgs + `}`

// Independent wire fixtures: never use the gateway converters to build or read test requests.
var lookupRequests = map[string]struct{ tools, choice, history string }{
	"openai": {
		`[{"type":"function","function":{"name":"lookup","parameters":` + lookupSchema + `}}]`,
		`{"type":"function","function":{"name":"lookup"}}`,
		`{"role":"assistant","content":null,"tool_calls":[%s]},{"role":"tool","tool_call_id":"call_1","content":"lookup-result"}`,
	},
	"responses": {
		`[{"type":"function","name":"lookup","parameters":` + lookupSchema + `}]`,
		`{"type":"function","name":"lookup"}`,
		`%s,{"type":"function_call_output","call_id":"call_1","output":"lookup-result"}`,
	},
	"anthropic": {
		`[{"name":"lookup","input_schema":` + lookupSchema + `}]`,
		`{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`,
		`{"role":"assistant","content":[%s]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"lookup-result"}]}`,
	},
}

func lookupRequest(protocol string, stream bool, call string) string {
	spec := lookupRequests[protocol]
	body := fmt.Sprintf(`{"model":"M","routing":"cost","stream":%t,"tools":%s`, stream, spec.tools)
	if protocol != "anthropic" {
		body += `,"parallel_tool_calls":false`
	}
	if call == "" {
		body += `,"tool_choice":` + spec.choice
	}
	if protocol == "responses" {
		body += `,"input":[{"type":"message","role":"user","content":"hello"}`
	} else {
		body += `,"max_tokens":256,"messages":[{"role":"user","content":"hello"}`
	}
	if call != "" {
		body += "," + fmt.Sprintf(spec.history, call)
	}
	return body + `]}`
}

func lookupUpstream(protocol string) chatScript {
	var requests atomic.Int32
	return func(w http.ResponseWriter, r *http.Request, stream bool) {
		if requests.Add(1) != 1 {
			formatSuccess(protocol)(w, r, stream)
			return
		}
		if !validFormatRequest(protocol, r, stream) {
			http.Error(w, "wrong protocol, credentials or stream header", http.StatusBadRequest)
			return
		}
		const response = `{"id":"resp_1","object":"response","created_at":123,"model":"M","status":"completed","output":[` + responsesLookup + `],"usage":` + responsesUsage + `}`
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			switch protocol {
			case "openai":
				fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":123,"model":"M","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[`+chatLookup+`]},"finish_reason":"tool_calls"}],"usage":`+testUsage+`}`)
			case "responses":
				fmt.Fprint(w, response)
			case "anthropic":
				fmt.Fprint(w, `{"type":"message","role":"assistant","model":"M","id":"msg_1","content":[`+messagesLookup+`],"stop_reason":"tool_use","usage":`+messagesUsage+`}`)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		data := func(frame string) { fmt.Fprintf(w, "data: %s\n\n", frame) }
		switch protocol {
		case "openai":
			const chunk = `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":123,"model":"M","choices":`
			data(chunk + `[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]}}],"usage":null}`)
			data(chunk + `[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"hello\"}"}}]}}],"usage":null}`)
			data(chunk + `[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":null}`)
			data(chunk + `[],"usage":` + testUsage + `}`)
			data("[DONE]")
		case "responses":
			data(`{"type":"response.created","response":{"id":"resp_1","object":"response","created_at":123,"model":"M","status":"in_progress","output":[]}}`)
			data(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"","status":"in_progress"}}`)
			data(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"q\":"}`)
			data(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"\"hello\"}"}`)
			data(`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","name":"lookup","arguments":"{\"q\":\"hello\"}"}`)
			data(`{"type":"response.output_item.done","output_index":0,"item":` + responsesLookup + `}`)
			data(`{"type":"response.completed","response":` + response + `}`)
		case "anthropic":
			data(`{"type":"message_start","message":{"type":"message","id":"msg_1","role":"assistant","model":"M","content":[],"usage":` + messagesUsage + `}}`)
			data(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{}}}`)
			data(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`)
			data(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"hello\"}"}}`)
			data(`{"type":"content_block_stop","index":0}`)
			data(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":200}}`)
			data(`{"type":"message_stop"}`)
		}
	}
}

func TestFailoverE2EFormatTools(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for source, path := range formatPaths {
			for target := range formatPaths {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s-to-%s/stream=%t", kind, source, target, stream), func(t *testing.T) {
						f := newFailoverFixture(t)
						winner := f.backend(kind, "B", quoteB, lookupUpstream(target), target)
						body := lookupRequest(source, stream, "")
						choice := lookupRequests[source].choice
						required := `"required"`
						if source == "anthropic" {
							required = `{"type":"any"}`
						}
						invalid := []string{
							strings.Replace(body, choice, strings.Replace(choice, "lookup", "fixture-private", 1), 1),
							strings.TrimSuffix(requestBody(path, stream), "}") + `,"tool_choice":` + required + `}`,
						}
						for _, bad := range invalid {
							reply := f.post(path, bad, http.StatusBadRequest)
							assertPublicError(t, reply, path, "invalid_request_error")
							var failure struct {
								Error struct{ Param, Message string }
							}
							if json.Unmarshal([]byte(reply), &failure) != nil || !strings.Contains(failure.Error.Message, "tool_choice") || source != "anthropic" && failure.Error.Param != "tool_choice" {
								t.Fatalf("missing tool_choice diagnostic: %s", reply)
							}
						}
						f.waitHandlers(len(invalid))
						f.sequence()
						if len(f.responseSockets()) != 0 {
							t.Fatal("invalid tool choice opened a node response socket")
						}
						f.expectBills()
						f.released()

						call := readLookup(t, source, target, stream, f.post(path, body, http.StatusOK))
						answer := f.post(path, lookupRequest(source, stream, call), http.StatusOK)
						assertAnswer(t, path, stream, answer)
						f.waitHandlers(len(invalid) + 2)
						f.sequence("B", "B")
						assertLookupRequests(t, target, stream, f.bodies)
						f.ledger(winner, 2)
						f.released()
					})
				}
			}
		}
	}
}

func TestFailoverE2EFormatToolMedia(t *testing.T) {
	const responses = `[{"type":"input_text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,QUJD"},{"type":"input_text","text":"after"},{"type":"input_video","video_url":"https://example.org/clip"}]`
	const messages = `[{"type":"text","text":"before"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}},{"type":"text","text":"after"},{"type":"video","source":{"type":"url","url":"https://example.org/clip"}}]`
	const want = `"before[image omitted: Chat tool results are text-only]after[video omitted: Chat tool results are text-only]"`
	for _, kind := range []string{"direct", "personal"} {
		for _, tc := range []struct{ source, call, parts string }{
			{"responses", responsesLookup, responses},
			{"anthropic", messagesLookup, messages},
		} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s-to-openai/stream=%t", kind, tc.source, stream), func(t *testing.T) {
					f := newFailoverFixture(t)
					winner := f.backend(kind, "B", quoteB, formatSuccess("openai"), "openai")
					body := strings.Replace(lookupRequest(tc.source, stream, tc.call), `"lookup-result"`, tc.parts, 1)
					body = strings.TrimSuffix(body, `]}`) + `,{"role":"user","content":"continue"}]}`
					path := formatPaths[tc.source]
					answer := f.post(path, body, http.StatusOK)
					assertAnswer(t, path, stream, answer)
					if tc.source == "anthropic" {
						assertMessagesUsage(t, answer, stream, false)
					} else if !strings.Contains(answer, `"output_text"`) && !strings.Contains(answer, `"response.output_text.delta"`) {
						t.Fatal("expected a Responses reply")
					}
					f.waitHandlers(1)
					f.sequence("B")
					var req struct {
						Stream   bool
						Messages []struct {
							Role    string
							ID      string                `json:"tool_call_id"`
							Calls   []struct{ ID string } `json:"tool_calls"`
							Content json.RawMessage
						}
					}
					raw := f.bodies[0]
					if json.Unmarshal(raw, &req) != nil || req.Stream != stream || len(req.Messages) != 4 || strings.Contains(string(raw), "QUJD") || strings.Contains(string(raw), "example.org") {
						t.Fatal("invalid Chat request or exposed tool media")
					}
					m := req.Messages
					if m[0].Role != "user" || m[1].Role != "assistant" || len(m[1].Calls) != 1 || m[1].Calls[0].ID != "call_1" ||
						m[2].Role != "tool" || m[2].ID != "call_1" || string(m[2].Content) != want || m[3].Role != "user" || !strings.Contains(string(m[3].Content), "continue") {
						t.Fatal("changed Chat tool history or follow-up")
					}
					f.ledger(winner, 1)
					f.released()
				})
			}
		}
	}
}

type lookupItem struct {
	ID, Type, Name, Arguments, Status string
	CallID                            string `json:"call_id"`
	Input                             json.RawMessage
}

type lookupResponse struct {
	ID, Type, Model, Role, Object, Status string
	Created                               int64
	CreatedAt                             int64  `json:"created_at"`
	StopReason                            string `json:"stop_reason"`
	Incomplete                            any    `json:"incomplete_details"`
	Content, Output                       []lookupItem
	Choices                               []struct {
		Finish  string `json:"finish_reason"`
		Message struct {
			Role    string
			Content json.RawMessage
			Calls   []json.RawMessage `json:"tool_calls"`
		}
	}
	Usage struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Input      int `json:"input_tokens"`
		Output     int `json:"output_tokens"`
		Total      int `json:"total_tokens"`
		Inputs     struct {
			Cached int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		Prompts struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
}

// Return the actual tool item to the next request, including the generated Responses item ID.
func readLookup(t *testing.T, source, target string, stream bool, body string) string {
	t.Helper()
	if source == "anthropic" {
		assertMessagesUsage(t, body, stream, source == target)
	}
	var resp lookupResponse
	var itemID string
	if stream {
		if source == "openai" {
			assertTranslatedChatStream(t, body, target, true)
		}
		call, final := readLookupStream(t, source, body)
		if source != "responses" {
			return call
		}
		itemID, resp = call, final
	} else if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ID == "" || resp.Model != "M" {
		t.Fatalf("missing response metadata: %s", body)
	}
	cached := 400
	if target == "anthropic" {
		cached = 300
	}
	u := resp.Usage
	var call any
	switch source {
	case "openai":
		if resp.Object != "chat.completion" || resp.Created <= 0 || len(resp.Choices) != 1 || resp.Choices[0].Finish != "tool_calls" || u.Total != 1200 || u.Prompt != 1000 || u.Completion != 200 || u.Prompts.Cached != cached {
			t.Fatalf("invalid Chat response: %s", body)
		}
		msg := resp.Choices[0].Message
		if msg.Role != "assistant" || string(msg.Content) != "null" || len(msg.Calls) != 1 {
			t.Fatalf("invalid tool-only assistant: %s", body)
		}
		var got, want any
		if json.Unmarshal(msg.Calls[0], &got) != nil || json.Unmarshal([]byte(chatLookup), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong Chat call: %s", body)
		}
		return string(msg.Calls[0])
	case "anthropic":
		if resp.Type != "message" || resp.Role != "assistant" || resp.StopReason != "tool_use" || len(resp.Content) != 1 {
			t.Fatalf("invalid Messages response: %s", body)
		}
		item := resp.Content[0]
		if item.ID != "call_1" || item.Type != "tool_use" || item.Name != "lookup" || string(item.Input) != lookupArgs {
			t.Fatalf("wrong Messages call: %s", body)
		}
		call = map[string]any{"type": item.Type, "id": item.ID, "name": item.Name, "input": item.Input}
	case "responses":
		if resp.Object != "response" || resp.CreatedAt <= 0 || resp.Status != "completed" || resp.Incomplete != nil || len(resp.Output) != 1 || u.Total != 1200 || u.Input != 1000 || u.Output != 200 || u.Inputs.Cached != cached {
			t.Fatalf("invalid Responses response: %s", body)
		}
		item := resp.Output[0]
		if item.ID == "" || item.ID == item.CallID || stream && item.ID != itemID || item.CallID != "call_1" || item.Name != "lookup" || item.Type != "function_call" || item.Arguments != lookupArgs || item.Status != "completed" {
			t.Fatalf("wrong Responses call: %s", body)
		}
		call = map[string]any{"type": item.Type, "id": item.ID, "call_id": item.CallID, "name": item.Name, "arguments": item.Arguments, "status": item.Status}
	}
	data, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func readLookupStream(t *testing.T, source, body string) (string, lookupResponse) {
	t.Helper()
	var final lookupResponse
	var args, name, id, itemID, responseID, event string
	var order []string
	for _, line := range strings.Split(body, "\n") {
		if kind, ok := strings.CutPrefix(line, "event: "); ok {
			event = kind
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			order = append(order, data)
			continue
		}
		if source == "openai" {
			chunk, err := public.DecodeChatStreamChunk([]byte(data))
			if err != nil {
				t.Fatal(err)
			}
			for _, ch := range chunk.Choices {
				for _, fn := range ch.Delta.ToolCalls {
					if fn.Index == nil || *fn.Index != 0 {
						t.Fatalf("invalid Chat tool index: %s", data)
					}
					id += fn.ID
					name += fn.Function.Name
					args += fn.Function.Arguments
				}
				if ch.FinishReason != "" {
					order = append(order, string(ch.FinishReason))
				}
			}
			continue
		}
		var ev struct {
			Type, Arguments   string
			Index             *int
			OutputIndex       *int   `json:"output_index"`
			ItemID            string `json:"item_id"`
			Item              lookupItem
			Block             lookupItem `json:"content_block"`
			Delta             json.RawMessage
			Response, Message lookupResponse
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		if source == "anthropic" && event != ev.Type {
			t.Fatalf("missing Messages SSE event: %s", data)
		}
		event = ""
		if strings.HasPrefix(ev.Type, "content_block_") && (ev.Index == nil || *ev.Index != 0) || strings.HasPrefix(ev.Type, "response.") && ev.Type != "response.created" && ev.Type != "response.completed" && (ev.OutputIndex == nil || *ev.OutputIndex != 0) {
			t.Fatalf("wrong block or item index: %s", data)
		}
		switch ev.Type {
		case "message_start":
			if ev.Message.ID == "" || ev.Message.Model != "M" || ev.Message.Role != "assistant" {
				t.Fatalf("bad message start: %s", data)
			}
		case "content_block_start":
			if ev.Block.Type != "tool_use" || string(ev.Block.Input) != "{}" {
				t.Fatalf("bad tool start: %s", data)
			}
			id, name = ev.Block.ID, ev.Block.Name
		case "content_block_delta", "message_delta":
			var delta struct {
				Type    string
				Partial string `json:"partial_json"`
				Stop    string `json:"stop_reason"`
			}
			if json.Unmarshal(ev.Delta, &delta) != nil || ev.Type == "content_block_delta" && delta.Type != "input_json_delta" || ev.Type == "message_delta" && delta.Stop != "tool_use" {
				t.Fatalf("bad Messages delta: %s", data)
			}
			args += delta.Partial
		case "response.created":
			responseID = ev.Response.ID
		case "response.output_item.added":
			if ev.Item.Type != "function_call" || ev.Item.Arguments != "" {
				t.Fatalf("bad item start: %s", data)
			}
			id, name, itemID = ev.Item.CallID, ev.Item.Name, ev.Item.ID
		case "response.function_call_arguments.delta":
			var delta string
			if ev.ItemID != itemID || json.Unmarshal(ev.Delta, &delta) != nil {
				t.Fatalf("bad arguments delta: %s", data)
			}
			args += delta
		case "response.function_call_arguments.done":
			if ev.ItemID != itemID || ev.Arguments != args {
				t.Fatalf("bad final arguments: %s", data)
			}
		case "response.output_item.done":
			if ev.Item.ID != itemID || ev.Item.CallID != id || ev.Item.Name != name || ev.Item.Arguments != args {
				t.Fatalf("bad final item: %s", data)
			}
		case "response.completed":
			final = ev.Response
			if final.ID != responseID {
				t.Fatalf("inconsistent response ID: %s", data)
			}
		}
		if len(order) == 0 || order[len(order)-1] != ev.Type || !strings.HasSuffix(ev.Type, "delta") {
			order = append(order, ev.Type)
		}
	}
	want := map[string]string{
		"openai":    "tool_calls [DONE]",
		"anthropic": "message_start content_block_start content_block_delta content_block_stop message_delta message_stop",
		"responses": "response.created response.output_item.added response.function_call_arguments.delta response.function_call_arguments.done response.output_item.done response.completed [DONE]",
	}
	if strings.Join(order, " ") != want[source] || id != "call_1" || name != "lookup" || args != lookupArgs {
		t.Fatalf("bad %s stream order, call identity or arguments: %s", source, body)
	}
	if source == "responses" {
		return itemID, final
	}
	if source == "anthropic" {
		return fmt.Sprintf(`{"id":%q,"name":%q,"type":"tool_use","input":%s}`, id, name, args), final
	}
	return fmt.Sprintf(`{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}`, id, name, args), final
}

func assertLookupRequests(t *testing.T, target string, stream bool, bodies []json.RawMessage) {
	t.Helper()
	spec := lookupRequests[target]
	var tools, choice any
	if json.Unmarshal([]byte(spec.tools), &tools) != nil || json.Unmarshal([]byte(spec.choice), &choice) != nil {
		t.Fatal("invalid lookup fixture")
	}
	for round, body := range bodies {
		var sent map[string]any
		if json.Unmarshal(body, &sent) != nil || (sent["stream"] == true) != stream || sent["routing"] != nil || sent["raw_body"] != nil || !reflect.DeepEqual(sent["tools"], tools) {
			t.Fatalf("invalid %s upstream tool request: %s", target, body)
		}
		if round == 0 && (!reflect.DeepEqual(sent["tool_choice"], choice) || target != "anthropic" && sent["parallel_tool_calls"] != false || target == "anthropic" && sent["parallel_tool_calls"] != nil) {
			t.Fatalf("wrong selection or parallel control: %s", body)
		}
	}
	key := "messages"
	if target == "responses" {
		key = "input"
	}
	var sent map[string]json.RawMessage
	var history []map[string]any
	if json.Unmarshal(bodies[1], &sent) != nil || json.Unmarshal(sent[key], &history) != nil || len(history) != 3 || history[0]["role"] != "user" {
		t.Fatalf("invalid tool history: %s", bodies[1])
	}
	// Chat may normalize a tool-only assistant's null content to an empty string.
	// Responses item IDs are independent of call IDs and optional on input.
	if target == "openai" && history[1]["content"] == "" {
		history[1]["content"] = nil
	}
	if target == "responses" {
		delete(history[1], "id")
		delete(history[1], "status")
	}
	call := map[string]string{"openai": chatLookup, "anthropic": messagesLookup, "responses": `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"hello\"}"}`}[target]
	var expected []map[string]any
	if json.Unmarshal([]byte("["+fmt.Sprintf(spec.history, call)+"]"), &expected) != nil || !reflect.DeepEqual(history[1:], expected) {
		t.Fatalf("lost or duplicated call/result: %s", bodies[1])
	}
}
