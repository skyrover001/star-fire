//go:build failover_e2e

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gwconfig "star-fire/config"
	"star-fire/internal/models"
	"star-fire/pkg/public"
)

var formatPaths = map[string]string{"openai": "chat/completions", "anthropic": "messages", "responses": "responses"}

// All three upstreams return equivalent usage so the same ledger assertion
// applies to native responses and to both directions of translation.
const messagesUsage = `{"input_tokens":600,"cache_creation_input_tokens":100,"cache_read_input_tokens":300,"output_tokens":200}`
const responsesUsage = `{"input_tokens":1000,"output_tokens":200,"total_tokens":1200,"input_tokens_details":{"cached_tokens":400}}`

func validFormatRequest(protocol string, r *http.Request, stream bool) bool {
	auth := r.Header.Get("Authorization") == "Bearer fixture" && r.Header.Get("x-api-key") == "" && r.Header.Get("anthropic-version") == ""
	if protocol == "anthropic" {
		auth = r.Header.Get("x-api-key") == "fixture" && r.Header.Get("anthropic-version") == "2023-06-01" && r.Header.Get("Authorization") == ""
	}
	return auth && r.URL.Path == "/v1/"+formatPaths[protocol] && (!stream || r.Header.Get("Accept") == "text/event-stream")
}

func formatSuccess(protocol string) chatScript {
	return func(w http.ResponseWriter, r *http.Request, stream bool) {
		if !validFormatRequest(protocol, r, stream) {
			http.Error(w, "wrong protocol, credentials or stream header", http.StatusBadRequest)
			return
		}
		if protocol == "openai" {
			chatSuccess(w, r, stream)
			return
		}
		const usage = messagesUsage
		const response = `{"id":"resp_1","model":"M","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"only-from-B"}]}],"usage":` + responsesUsage + `}`
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			if protocol == "anthropic" {
				fmt.Fprint(w, `{"type":"message","role":"assistant","model":"M","id":"msg_1","content":[{"type":"text","text":"only-from-B"}],"stop_reason":"end_turn","usage":`+usage+`}`)
			} else {
				fmt.Fprint(w, response)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`{"type":"response.output_text.delta","delta":"only-from-B"}`,
			`{"type":"response.completed","response":` + response + `}`,
		}
		if protocol == "anthropic" {
			events = []string{
				`{"type":"message_start","message":{"type":"message","id":"msg_1","role":"assistant","model":"M","content":[],"usage":` + usage + `}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"only-from-B"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":200}}`,
				`{"type":"message_stop"}`,
			}
		}
		for _, event := range events {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}
}

func TestFailoverE2EMultiFormat(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, mode := range []string{"off", "shadow", "enforce"} {
			for _, tc := range []struct{ primary, alternate, native string }{
				{"anthropic", "responses", "openai"},
				{"responses", "openai", "anthropic"},
				{"openai", "anthropic", "responses"},
			} {
				for _, stream := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/%s/stream=%t", kind, mode, formatPaths[tc.native], stream)
					t.Run(name, func(t *testing.T) {
						extra := ""
						if tc.native == "openai" {
							extra = `,"stop":"end"`
						}
						checkFormatDispatch(t, kind, mode, stream, tc.native, tc.native, extra, tc.primary, tc.alternate, tc.native)
					})
				}
			}
		}
	}
}

func TestFailoverE2EFormatConversion(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, tc := range []struct{ user, primary, target, extra string }{
			{"openai", "anthropic", "responses", `,"response_format":{"type":"json_schema","json_schema":{"name":"answer","strict":false,"schema":{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}}}}}`},
			{"anthropic", "responses", "openai", `,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}`},
			{"responses", "anthropic", "openai", `,"text":{"format":{"type":"json_schema","name":"answer","strict":false,"schema":{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}}}}}`},
			{"responses", "anthropic", "anthropic", `,"reasoning":{"effort":"low"}`},
			{"anthropic", "responses", "responses", `,"thinking":{"type":"disabled"}`},
			// The closest target, Responses, cannot represent stop sequences.
			{"openai", "responses", "anthropic", `,"stop":["end"]`},
		} {
			for _, variant := range []struct {
				name                 string
				stream, includeUsage bool
			}{
				{"stream=false", false, false},
				{"stream=true", true, true},
				{"stream=true,usage=false", true, false},
			} {
				if variant.stream && !variant.includeUsage && tc.user != "openai" {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s-to-%s/%s", kind, tc.user, tc.target, variant.name), func(t *testing.T) {
					extra := tc.extra
					chatStream := variant.stream && tc.user == "openai"
					if chatStream {
						extra = strings.ReplaceAll(extra, `["end"]`, `"end"`) + fmt.Sprintf(`,"stream_options":{"include_usage":%t}`, variant.includeUsage)
					}
					formats := []string{tc.primary}
					if tc.target != tc.primary {
						formats = append(formats, tc.target)
					}
					answer := checkFormatDispatch(t, kind, "enforce", variant.stream, tc.user, tc.target, extra, formats...)
					if chatStream {
						assertTranslatedChatStream(t, answer, tc.target, variant.includeUsage)
					}
				})
			}
		}
	}
}

func assertMessagesUsage(t *testing.T, body string, stream, native bool) {
	t.Helper()
	var usage map[string]int
	if !stream {
		var resp struct{ Usage map[string]int }
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		usage = resp.Usage
	} else {
		for _, line := range strings.Split(body, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var frame struct {
				Type    string
				Message struct{ Usage map[string]int }
				Usage   map[string]int
			}
			if err := json.Unmarshal([]byte(data), &frame); err != nil {
				t.Fatal(err)
			}
			if native && frame.Type == "message_start" {
				usage = frame.Message.Usage
			}
			if frame.Type == "message_delta" {
				if native {
					if len(frame.Usage) != 1 || frame.Usage["output_tokens"] != 200 {
						t.Fatalf("rewrote native delta: %s", data)
					}
				} else {
					usage = frame.Usage
				}
			}
		}
	}
	created, reads := 0, 400
	if native {
		created, reads = 100, 300
	}
	if n, ok := usage["cache_creation_input_tokens"]; !ok || n != created || usage["cache_read_input_tokens"] != reads || usage["input_tokens"] != 600 || usage["output_tokens"] != 200 {
		t.Fatalf("wrong Messages usage (native=%t): %v", native, usage)
	}
}

func assertTranslatedChatStream(t *testing.T, body, target string, includeUsage bool) {
	t.Helper()
	var finished, trailer, done bool
	wantChoiceUsage := ""
	if includeUsage {
		wantChoiceUsage = "null"
	}
	var id string
	var created int64
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if done {
			t.Fatalf("unexpected Chat data after [DONE]: %s", body)
		}
		if data == "[DONE]" {
			if !finished || trailer != includeUsage {
				t.Fatalf("invalid Chat termination for include_usage=%t: %s", includeUsage, body)
			}
			done = true
			continue
		}
		var chunk struct {
			ID, Model string
			Created   int64
			Choices   []struct {
				Finish string `json:"finish_reason"`
			}
			Usage json.RawMessage
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil || chunk.Choices == nil || trailer {
			t.Fatalf("invalid Chat chunk sequence: %s", body)
		}
		if id == "" {
			id, created = chunk.ID, chunk.Created
		}
		if id == "" || created <= 0 || chunk.ID != id || chunk.Created != created || chunk.Model != "M" {
			t.Fatalf("missing or inconsistent Chat metadata: %s", body)
		}
		if len(chunk.Choices) > 0 {
			if finished || string(chunk.Usage) != wantChoiceUsage {
				t.Fatalf("unexpected choice or usage: %s", body)
			}
			finished = chunk.Choices[0].Finish != ""
			continue
		}
		var usage public.ChatUsage
		cached := 400
		if target == "anthropic" {
			cached = 300 // creation tokens are billed, but are not cache reads.
		}
		if !finished || json.Unmarshal(chunk.Usage, &usage) != nil || usage.PromptTokens != 1000 || usage.CompletionTokens != 200 || usage.TotalTokens != 1200 || usage.PromptTokensDetails == nil || usage.PromptTokensDetails.CachedTokens != cached {
			t.Fatalf("wrong Chat usage trailer: %s", body)
		}
		trailer = true
	}
	if !done {
		t.Fatalf("missing [DONE]: %s", body)
	}
}

func TestFailoverE2EPersonalLargeResponse(t *testing.T) {
	const path = "chat/completions"
	// One large JSON message (one delta for SSE), not many small tokens.
	text := strings.Repeat("分段传输🚀", 8192) + "尾部"
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			f := newFailoverFixture(t)
			winner := f.backend("personal", "B", quoteB, func(w http.ResponseWriter, _ *http.Request, streaming bool) {
				writeChatAnswer(w, streaming, text, testUsage)
			}, "responses", "openai")
			body := f.post(path, requestBody(path, stream), http.StatusOK)
			if stream {
				if strings.Count(body, "data: [DONE]") != 1 {
					t.Fatal("missing or duplicate stream terminator")
				}
				body, _, _ = strings.Cut(strings.TrimPrefix(body, "data: "), "\n")
			}
			var answer struct {
				Choices []struct{ Message, Delta struct{ Content string } }
			}
			if err := json.Unmarshal([]byte(body), &answer); err != nil || len(answer.Choices) != 1 {
				t.Fatalf("invalid Chat answer: choices=%d err=%v", len(answer.Choices), err)
			}
			got := answer.Choices[0].Message.Content
			if stream {
				got = answer.Choices[0].Delta.Content
			}
			if got != text {
				t.Fatalf("corrupt Chat content: got %d bytes, want %d", len(got), len(text))
			}
			f.waitHandlers(1)
			f.sequence("B")
			if len(f.responseSockets()) != 1 {
				t.Fatal("expected exactly one response socket")
			}
			f.ledger(winner, 1)
			f.released()
		})
	}
}

func TestFailoverE2EFormatCapacity(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		t.Run(kind, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.capacity, gwconfig.Config.NormalMaxConnections = 2, 2
			chat, chatEntered, releaseChat := holdFirst(formatSuccess("openai"))
			defer releaseChat()
			responses, responsesEntered, releaseResponses := holdFirst(formatSuccess("responses"))
			defer releaseResponses()
			winner := f.backend(kind, "B", quoteB, func(w http.ResponseWriter, r *http.Request, stream bool) {
				if r.URL.Path == "/v1/responses" {
					responses(w, r, stream)
					return
				}
				chat(w, r, stream)
			}, "responses", "openai")

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			first := f.startPost(ctx, f.key, "chat/completions", requestBody("chat/completions", false))
			awaitInference(t, ctx, chatEntered)
			second := f.startPost(ctx, f.key, "responses", requestBody("responses", true))
			awaitInference(t, ctx, responsesEntered)
			// Neither conversion target can offer a third slot on this backend.
			body := requestBody("messages", true)
			f.post("messages", body, http.StatusServiceUnavailable)
			f.sequence("B", "B")
			releaseChat()
			a := <-first
			if a.err != nil || a.status != http.StatusOK {
				t.Fatalf("Chat holder: %+v", a)
			}
			assertAnswer(t, "chat/completions", false, a.body)
			assertAnswer(t, "messages", true, f.post("messages", body, http.StatusOK))
			releaseResponses()
			b := <-second
			if b.err != nil || b.status != http.StatusOK {
				t.Fatalf("Responses holder: %+v", b)
			}
			assertAnswer(t, "responses", true, b.body)
			f.waitHandlers(4)
			f.sequence("B", "B", "B")
			f.ledger(winner, 3)
			f.released()
		})
	}
}

func TestFailoverE2EFormatSafety(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, mode := range []string{"off", "shadow", "enforce"} {
			for _, tc := range []struct{ user, target, field, extra string }{
				{"openai", "responses", "stop", `"stop":"end"`},
				{"anthropic", "openai", "tools[0].type", `"tools":[{"type":"web_search_20250305","name":"web_search"}]`},
				{"responses", "openai", "previous_response_id", `"previous_response_id":"resp_1"`},
				{"responses", "anthropic", "tool_choice", `"reasoning":{"effort":"medium"},"tools":[{"type":"function","name":"lookup"}],"tool_choice":"required"`},
				{"openai", "anthropic", "temperature", `"reasoning_effort":"low","temperature":0`},
				{"responses", "anthropic", "top_p", `"reasoning":{"effort":"high"},"top_p":0.5`},
			} {
				path, name := formatPaths[tc.user], formatPaths[tc.user]
				if tc.target == "anthropic" {
					name = "thinking-" + tc.field
				}
				t.Run(kind+"/"+mode+"/"+name, func(t *testing.T) {
					f := newFailoverFixture(t)
					gwconfig.Config.ChatFailoverMode = mode
					f.backend(kind, "A", quoteA, formatSuccess(tc.target), tc.target)
					// Neither a lone backend nor a more expensive native alternative
					// may turn a local conversion failure into a dispatch or a 503.
					for round := range 2 {
						if round == 1 {
							f.backend(kind, "B", quoteB, formatSuccess(tc.user), tc.user)
						}
						for _, stream := range []bool{false, true} {
							body := strings.TrimSuffix(requestBody(path, stream), "}") + "," + tc.extra + "}"
							reply := f.post(path, body, http.StatusBadRequest)
							assertPublicError(t, reply, path, "invalid_request_error")
							if !strings.Contains(reply, tc.field) {
								t.Fatalf("missing conversion diagnostic for %s: %s", tc.field, reply)
							}
						}
						f.waitHandlers((round + 1) * 2)
						f.sequence()
						if len(f.responseSockets()) != 0 {
							t.Fatal("local conversion error opened a response socket")
						}
						f.expectBills()
						f.released()
					}
				})
			}
		}
	}
}

const encryptedHistory = `{"model":"M","stream":%t,"input":[{"role":"user","content":"start"},{"type":"reasoning","encrypted_content":"fixture-private"},{"role":"assistant","content":"answer"},{"role":"user","content":"continue"}]}`

const hostedSearchHistory = `{"type":"web_search_call","id":"fixture-private","status":"completed","action":{"type":"search","query":"Go releases","metadata":"fixture-private"},"encrypted_content":"fixture-private"}`

func TestFailoverE2EEncryptedHistory(t *testing.T) {
	history := strings.Replace(encryptedHistory, `{"role":"assistant"`, hostedSearchHistory+`,{"role":"assistant"`, 1)
	for _, mode := range []string{"off", "shadow", "enforce"} {
		for _, tc := range []struct{ from, to, routing string }{
			{"direct", "direct", "cost"},
			{"direct", "personal", "stability"},
			{"personal", "personal", "balanced"},
			{"personal", "direct", "cost"},
		} {
			t.Run(mode+"/"+tc.from+"-"+tc.to, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				f.headers = http.Header{"X-Sf-Routing": {tc.routing}}
				f.backend(tc.from, "A", quoteA, formatSuccess("openai"), "openai")
				winner := f.backend(tc.to, "B", quoteA, formatSuccess("responses"), "openai", "responses")
				for _, stream := range []bool{false, true} {
					assertAnswer(t, "responses", stream, f.post("responses", fmt.Sprintf(history, stream), 200))
				}
				picks := f.waitHandlers(2)
				f.sequence("B", "B")
				for _, body := range f.bodies {
					if !bytes.Contains(body, []byte(`"encrypted_content":"fixture-private"`)) || !bytes.Contains(body, []byte(hostedSearchHistory)) {
						t.Fatal("lost encrypted or hosted search history on native dispatch")
					}
				}
				key, sockets := "direct:B", 0
				if tc.to == "personal" {
					key, sockets = "personal:B/proxy", 2
				}
				if mode == "shadow" && !slices.Equal(picks, []string{key, key}) || len(f.responseSockets()) != sockets {
					t.Fatalf("shadow picks=%v, response sockets=%v", picks, f.responseSockets())
				}
				f.expectLedger("", mode == "enforce", chatBill{winner, quoteA, 2})
				f.released()
			})
		}
	}
}

func TestFailoverE2EEncryptedChatFallback(t *testing.T) {
	const toolHistory = `{"model":"M","stream":%t,"store":false,"include":["reasoning.encrypted_content"],"input":[
		{"role":"user","content":"start"},{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"fixture-private"},
		` + responsesLookup + `,{"type":"function_call","call_id":"call_2","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","id":"fco_2","output":"second"},{"role":"user","content":"wait"},
		{"type":"function_call_output","call_id":"call_1","output":"found"},
		{"type":"reasoning","summary":[],"encrypted_content":"fixture-private"},
		` + hostedSearchHistory + `,
		{"role":"assistant","content":"answer"},{"role":"user","content":"continue"}]}`
	for _, kind := range []string{"direct", "personal"} {
		for _, mode := range []string{"off", "shadow", "enforce"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				winner := f.backend(kind, "A", quoteA, formatSuccess("openai"), "openai")
				var notes atomic.Int32
				observeChatLog(t, func(line string) {
					if strings.Contains(line, "[chat-conversion]") {
						if strings.Contains(line, "fixture-private") || strings.Contains(line, "Go releases") {
							t.Error("conversion log exposed search history")
						}
						if strings.Contains(line, "hosted_search_notes=1") {
							notes.Add(1)
						}
					}
				})
				for i, history := range []string{encryptedHistory, toolHistory} {
					if i == 1 {
						f.backend("direct", "B", quoteB, formatSuccess("responses"), "responses")
					}
					for _, stream := range []bool{false, true} {
						answer := f.post("responses", fmt.Sprintf(history, stream), http.StatusOK)
						assertAnswer(t, "responses", stream, answer)
						if !stream && !strings.Contains(answer, `"output_text"`) || stream && !strings.Contains(answer, `"response.completed"`) {
							t.Fatalf("expected Responses output: %s", answer)
						}
					}
					f.waitHandlers((i + 1) * 2)
				}
				f.sequence("A", "A", "A", "A")
				if got := notes.Load(); got != 2 {
					t.Fatalf("expected one hosted search diagnostic per converted history, got %d", got)
				}
				key, sockets := "direct:A", 0
				if kind == "personal" {
					key, sockets = "personal:A/proxy", 4
				}
				if picks := f.waitHandlers(4); mode == "shadow" && !slices.Equal(picks, []string{key, key, key, key}) || len(f.responseSockets()) != sockets {
					t.Fatalf("shadow picks=%v, response sockets=%v", picks, f.responseSockets())
				}
				for i, raw := range f.bodies {
					var req struct {
						Stream   bool
						Messages []struct {
							Role     string
							Content  json.RawMessage
							Thinking string                `json:"reasoning_content"`
							Calls    []struct{ ID string } `json:"tool_calls"`
							ID       string                `json:"tool_call_id"`
						}
					}
					if json.Unmarshal(raw, &req) != nil || req.Stream != (i%2 == 1) || bytes.Contains(raw, []byte("fixture-private")) || bytes.Contains(raw, []byte("encrypted_content")) || bytes.Contains(raw, []byte(`"raw_body"`)) {
						t.Fatal("invalid Chat payload or leaked private/internal fields")
					}
					m := req.Messages
					if len(m) != 3+5*(i/2) || m[0].Role != "user" || !bytes.Contains(m[0].Content, []byte("start")) {
						t.Fatalf("lost initial history: %s", raw)
					}
					if i >= 2 && (m[1].Role != "assistant" || m[1].Thinking != "plan" || len(m[1].Calls) != 2 ||
						m[1].Calls[0].ID != "call_1" || m[1].Calls[1].ID != "call_2" ||
						m[2].Role != "tool" || m[2].ID != "call_2" || string(m[2].Content) != `"second"` ||
						m[3].Role != "tool" || m[3].ID != "call_1" || string(m[3].Content) != `"found"` ||
						m[4].Role != "user" || !bytes.Contains(m[4].Content, []byte("wait")) ||
						m[5].Role != "assistant" || len(m[5].Calls) != 0 || !bytes.Contains(m[5].Content, []byte("Go releases")) || !bytes.Contains(m[5].Content, []byte("no visible result"))) {
						t.Fatalf("lost summary or tool history: %s", raw)
					}
					a, u := m[len(m)-2], m[len(m)-1]
					if a.Role != "assistant" || !bytes.Contains(a.Content, []byte("answer")) || a.Thinking != "" || u.Role != "user" || !bytes.Contains(u.Content, []byte("continue")) {
						t.Fatalf("changed visible follow-up: %s", raw)
					}
				}
				f.expectLedger("", mode == "enforce", chatBill{winner, quoteA, 4})
				f.released()
			})
		}
	}
}

func TestFailoverE2EEncryptedNativeRequired(t *testing.T) {
	const encrypted = `{"type":"reasoning","summary":[],"encrypted_content":"fixture-private"}`
	const user = `{"role":"user","content":"continue"}`
	for _, mode := range []string{"off", "shadow", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.ChatFailoverMode = mode
			f.backend("personal", "A", quoteA, formatSuccess("openai"), "openai")
			var diagnostics atomic.Int32
			observeChatLog(t, func(line string) {
				if strings.Contains(line, "[chat-conversion]") {
					if strings.Contains(line, "fixture-private") || strings.Contains(line, "Go releases") {
						t.Error("conversion error log exposed request history")
					}
					if strings.Contains(line, "param=input[2]") && strings.Contains(line, "missing tool result") {
						diagnostics.Add(1)
					}
				}
			})
			cases := []struct{ items, extra, param string }{
				{encrypted, "", "input[0].encrypted_content"},
				{encrypted + `,` + user, `,"previous_response_id":"fixture-private"`, "previous_response_id"},
				{encrypted + `,` + user, `,"store":true`, "store"},
				{encrypted + `,` + responsesLookup + `,` + user, "", "input[1]"},
				{encrypted + `,` + hostedSearchHistory + `,` + responsesLookup + `,` + user, "", "input[2]"},
				{encrypted + `,` + responsesLookup + `,{"type":"function_call","call_id":"call_2","name":"lookup","arguments":"{}"},
					{"type":"function_call_output","output":"one"},{"type":"function_call_output","output":"two"}`, "", "input[3]"},
			}
			for _, tc := range cases {
				body := `{"model":"M","stream":true,"input":[` + tc.items + `]` + tc.extra + `}`
				reply := f.post("responses", body, http.StatusBadRequest)
				assertPublicError(t, reply, "responses", "invalid_request_error")
				if !strings.Contains(reply, `"param":"`+tc.param+`"`) || !strings.Contains(reply, "selected price tier") {
					t.Fatalf("expected safe diagnostic for %s: %s", tc.param, reply)
				}
			}
			f.waitHandlers(len(cases))
			if got := diagnostics.Load(); got != 1 {
				t.Fatalf("expected one redacted indexed diagnostic for the tool-history failure, got %d", got)
			}
			f.sequence()
			if len(f.responseSockets()) != 0 {
				t.Fatal("opened a socket for an incompatible history")
			}
			f.expectBills()
			f.released()
		})
	}
}

func TestFailoverE2EEncryptedPriceBoundary(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.ChatFailoverMode = mode
			f.backend("personal", "A", quoteA, formatSuccess("anthropic"), "anthropic")
			f.backend("direct", "B", quoteB, formatSuccess("responses"), "responses")
			overCap := quoteA
			overCap.CIPPM = 1.01
			f.backend("direct", "C", overCap, formatSuccess("responses"), "responses")
			for _, stream := range []bool{false, true} {
				body := f.post("responses", fmt.Sprintf(encryptedHistory, stream), 400)
				assertPublicError(t, body, "responses", "invalid_request_error")
				if !strings.Contains(body, `"param":"input[1].encrypted_content"`) || !strings.Contains(body, "selected price tier") {
					t.Fatalf("missing encrypted history diagnostic: %s", body)
				}
			}
			if picks := f.waitHandlers(2); mode == "shadow" && !slices.Equal(picks, []string{"none", "none"}) {
				t.Fatalf("incompatible shadow picks: %v", picks)
			}
			f.sequence()
			f.expectBills()
			f.released()
		})
	}
}

func TestFailoverE2EModelFormats(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, mode := range []string{"off", "shadow", "enforce"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				winner := f.backendWithModelFormats(kind, "B", quoteB, formatSuccess("responses"), []string{"openai"}, []string{"anthropic", "responses"})
				native := strings.TrimSuffix(requestBody("responses", true), "}") + `,"vendor_id":9007199254740993}`
				assertAnswer(t, "responses", true, f.post("responses", native, http.StatusOK))
				f.headers = http.Header{"X-Sf-Routing": {"stability"}}
				assertAnswer(t, "chat/completions", false, f.post("chat/completions", requestBody("chat/completions", false), http.StatusOK))
				f.waitHandlers(2)
				f.sequence("B", "B")
				if !bytes.Contains(f.bodies[0], []byte("9007199254740993")) || !bytes.Contains(f.bodies[1], []byte(`"input"`)) {
					t.Fatalf("expected native then converted Responses: %q", f.bodies)
				}
				f.expectLedger("", mode == "enforce", chatBill{winner, quoteB, 2})
				f.released()
			})
		}
	}
}

// Each caller has an ordinary function tool. Exercise the same cost decision
// with only one supply, with a more expensive native rival and after migration.
var formatRequests = []struct{ user, target, extra, converted string }{
	{"openai", "responses", `"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":"required","reasoning_effort":"low"`, `"effort":"low"`},
	{"anthropic", "openai", `"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true},"thinking":{"type":"disabled"}`, `"parallel_tool_calls":false`},
	{"responses", "openai", `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"medium"},"store":false,"prompt_cache_key":"session","client_metadata":{"thread_id":"thread"},"text":{"format":{"type":"text"}}`, `"reasoning_effort":"medium"`},
}

func TestFailoverE2EFormatEligibility(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, mode := range []string{"off", "shadow", "enforce"} {
			for _, tc := range formatRequests {
				path := formatPaths[tc.user]
				t.Run(kind+"/"+mode+"/"+path, func(t *testing.T) {
					f := newFailoverFixture(t)
					gwconfig.Config.ChatFailoverMode = mode
					winner := f.backendWithModelFormats(kind, "A", quoteA, formatSuccess(tc.target), []string{tc.user}, []string{tc.target})
					for round := range 2 {
						if round == 1 {
							rival := "direct"
							if kind == "direct" {
								rival = "personal"
							}
							f.backend(rival, "B", quoteB, formatSuccess(tc.user), tc.user)
						}
						extra := tc.extra
						if tc.user == "responses" {
							extra = strings.Replace(extra, `"tools":[`, `"tools":[{"type":"web_search"},{"type":"tool_search","execution":"client"},`, 1)
						}
						for _, stream := range []bool{false, true} {
							body := strings.TrimSuffix(requestBody(path, stream), "}") + "," + extra + "}"
							assertAnswer(t, path, stream, f.post(path, body, http.StatusOK))
						}
						f.waitHandlers(2 * (round + 1))
						f.released()
					}
					f.sequence("A", "A", "A", "A")
					for _, raw := range f.bodies {
						if tc.user == "responses" && (bytes.Contains(raw, []byte("web_search")) || bytes.Contains(raw, []byte("tool_search"))) {
							t.Fatalf("unsupported tools reached Chat: %s", raw)
						}
						if !bytes.Contains(raw, []byte(tc.converted)) || !bytes.Contains(raw, []byte(`"lookup"`)) || bytes.Contains(raw, []byte(`"client_metadata"`)) {
							t.Fatalf("unexpected translated request: %s", raw)
						}
					}
					f.expectLedger("", mode == "enforce", chatBill{winner, quoteA, 4})
				})
			}
		}
	}
}

func TestFailoverE2EDeploymentMigration(t *testing.T) {
	const req = `{"model":"M","input":"hello","stream":true,"store":false,"tools":[{"type":"function","name":"lookup"},{"type":"custom","name":"apply_patch"},{"type":"namespace","name":"collaboration"},{"type":"tool_search","execution":"client"},{"type":"web_search"}]}`
	for _, mode := range []string{"off", "shadow", "enforce"} {
		for _, pair := range [][2]string{{"direct", "direct"}, {"personal", "direct"}, {"direct", "personal"}, {"personal", "personal"}} {
			t.Run(mode+"/"+pair[0]+"-to-"+pair[1], func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				f.backend(pair[0], "A", quoteA, chatHTTPError(404, "404 page not found", ""), "openai")
				winner := f.backend(pair[1], "B", quoteB, formatSuccess("openai"), "responses", "openai")
				clear(gwconfig.Config.ChatFailoverBindings)
				assertAnswer(t, "responses", true, f.post("responses", req, 200))
				f.waitHandlers(1)
				f.sequence("A", "B")
				for _, body := range f.bodies {
					if !bytes.Contains(body, []byte(`"apply_patch"`)) || !bytes.Contains(body, []byte(`"lookup"`)) || bytes.Contains(body, []byte(`"web_search"`)) || bytes.Contains(body, []byte(`"namespace"`)) || bytes.Contains(body, []byte(`"tool_search"`)) {
						t.Fatalf("fallback changed the converted tool set: %s", body)
					}
				}
				f.expectLedger("", mode == "enforce", chatBill{winner, quoteB, 1})
				f.released()
			})
		}
	}
}

func TestFailoverE2EDeploymentBoundaries(t *testing.T) {
	const path = "responses"
	for _, mode := range []string{"off", "enforce"} {
		t.Run(mode+"/native-hosted", func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.ChatFailoverMode = mode
			f.backend("direct", "A", quoteA, chatHTTPError(404, "", ""), "responses")
			f.backend("direct", "B", quoteB, formatSuccess("openai"), "openai")
			status := 503
			if mode == "enforce" {
				status = 502
			}
			f.post(path, `{"model":"M","input":"hi","tools":[{"type":"web_search"}]}`, status)
			f.sequence("A")
			f.expectBills()
			f.released()
		})
		for _, kind := range []string{"direct", "personal"} {
			t.Run(mode+"/resource/"+kind, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				const missing = `{"error":{"code":"file_not_found","type":"not_found_error"}}`
				f.backend(kind, "A", quoteA, chatHTTPError(404, missing, ""))
				f.backend("direct", "B", quoteB, chatSuccess)
				got := f.post(path, requestBody(path, false), 404)
				if mode == "off" && kind == "direct" && got != missing {
					t.Fatalf("legacy resource error was not preserved: %s", got)
				}
				f.sequence("A")
				f.expectBills()
				f.released()
			})
		}
	}
	t.Run("exhausted", func(t *testing.T) {
		f := newFailoverFixture(t)
		f.backend("direct", "A", quoteA, chatHTTPError(404, "", ""))
		f.backend("direct", "B", quoteB, chatHTTPError(404, `{"error":{"code":"model_not_found"}}`, ""))
		assertPublicError(t, f.post(path, requestBody(path, false), 503), path, "no_available_backend")
		f.post(path, requestBody(path, false), 503)
		f.sequence("A", "B")
		f.expectBills()
		f.released()
	})
}

func TestFailoverE2EFormatMigration(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, mode := range []string{"off", "shadow", "enforce"} {
			for _, tc := range formatRequests {
				path := formatPaths[tc.user]
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%t", kind, mode, path, stream), func(t *testing.T) {
						f := newFailoverFixture(t)
						gwconfig.Config.ChatFailoverMode = mode
						f.backend(kind, "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
							if r.URL.Path != "/v1/"+path {
								t.Errorf("native request sent to %s", r.URL.Path)
							}
							chatHTTPError(503, `{"error":{"type":"overloaded_error"}}`, "")(w, r, stream)
						}, tc.target, tc.user)
						winner := f.backend(kind, "B", quoteB, formatSuccess(tc.target), tc.target)
						body := strings.TrimSuffix(requestBody(path, stream), "}") + "," + tc.extra + "}"
						assertAnswer(t, path, stream, f.post(path, body, http.StatusOK))
						f.waitHandlers(1)
						f.sequence("A", "B")
						if !bytes.Contains(f.bodies[1], []byte(tc.converted)) || !bytes.Contains(f.bodies[1], []byte(`"lookup"`)) {
							t.Fatalf("lost controls on fallback: %s", f.bodies[1])
						}
						f.expectLedger("", mode == "enforce", chatBill{winner, quoteB, 1})
						f.released()
					})
				}
			}
		}
	}
}

func TestFailoverE2EFormatRouting(t *testing.T) {
	for _, user := range []string{"openai", "anthropic", "responses"} {
		path := formatPaths[user]
		t.Run(path, func(t *testing.T) {
			f := newFailoverFixture(t)
			a := f.backend("personal", "A", quoteA, formatSuccess(user), user)
			b := f.backend("direct", "B", quoteB, formatSuccess(user), user)
			f.peers[0].SetCachedScores(0.5, 1)
			candidates := f.s.ChatCandidates(models.ChatSelection{Model: "M", Direct: true, Cap: quoteB})
			for _, candidate := range candidates {
				if candidate.Direct != nil {
					candidate.Direct.ObserveRequestLatency(5000, false)
				}
			}
			prefix := strings.TrimSuffix(requestBody(path, false), "}") + ","
			// A is cheaper but below 0.8 stability. B is preferred for stability
			// unless the latency ceiling excludes it. Default routing is cost.
			for _, fields := range []string{
				`"routing":"stability"`,
				`"routing":"stability","max_latency_ms":1000`,
				`"routing":"cost","min_stability":0.8`,
				`"routing":"cost","min_stability":1.1`,
			} {
				assertAnswer(t, path, false, f.post(path, prefix+fields+"}", http.StatusOK))
			}
			f.waitHandlers(4)
			f.sequence("B", "A", "B", "A")

			f.headers = make(http.Header)
			f.headers.Set("X-SF-Routing", "stability")
			f.headers.Set("X-SF-Max-Latency-Ms", "1000")
			f.headers.Set("X-SF-Min-Stability", "0.8")
			for _, fields := range []string{
				`"routing":1,"max_latency_ms":10000,"min_stability":0.1`,
				`"routing":"stability","max_latency_ms":"slow","min_stability":0.1`,
				`"routing":"cost","max_latency_ms":10000,"min_stability":true`,
				`"routing":"cost","max_latency_ms":10000,"min_stability":0.1`,
			} {
				assertAnswer(t, path, false, f.post(path, prefix+fields+"}", http.StatusOK))
			}
			f.waitHandlers(8)
			f.sequence("B", "A", "B", "A", "B", "A", "B", "A")
			f.expectBills(chatBill{a, quoteA, 4}, chatBill{b, quoteB, 4})
			f.released()
		})
	}
}

func checkFormatDispatch(t *testing.T, kind, mode string, stream bool, user, target, extra string, formats ...string) string {
	t.Helper()
	f := newFailoverFixture(t)
	gwconfig.Config.ChatFailoverMode = mode
	winner := f.backend(kind, "B", quoteB, formatSuccess(target), formats...)
	p := models.ChatSelection{Model: "M", Direct: true, Cap: quoteB}
	cs := f.s.ChatCandidates(p)
	if len(cs) != 1 || cs[0].Format != formats[0] || cs[0].Formats != public.NewChatFormats(formats) {
		t.Fatalf("expected one supply with ordered formats %q, got %+v", formats, cs)
	}
	if kind == "personal" && (cs[0].RouteID != "proxy" || cs[0].Generation == "" || f.modelReads.Load() != 1) {
		t.Fatalf("expected one pinned proxy and one discovery: %+v reads=%d", cs[0], f.modelReads.Load())
	}
	path := formatPaths[user]
	temperature, topP := "0", "0.123456789012345"
	if user == "responses" && target == "anthropic" {
		temperature, topP = "", "0.951234567890123"
	}
	body := strings.TrimSuffix(requestBody(path, stream), "}") + `,"routing":"cost","max_latency_ms":10000,"min_stability":0.1` + extra + `,"top_p":` + topP
	if temperature != "" {
		body += `,"temperature":` + temperature
	}
	if user == "anthropic" {
		body += `,"tool_choice":{"type":"auto","disable_parallel_tool_use":true}`
	} else {
		body += `,"tools":[],"tool_choice":"auto","parallel_tool_calls":true`
	}
	if user == target {
		body += `,"vendor_id":9007199254740993,"raw_body":{"internal":true}`
		if stream && user == "openai" {
			body += `,"stream_options":{"include_usage":false,"vendor":true}`
		}
	}
	answer := f.post(path, body+`}`, 200)
	assertAnswer(t, path, stream, answer)
	if user == "anthropic" {
		assertMessagesUsage(t, answer, stream, user == target)
	}
	if user == "openai" && !stream {
		var chat struct {
			ID, Model string
			Created   int64
			Choices   []struct{ Message struct{ Content string } }
		}
		if err := json.Unmarshal([]byte(answer), &chat); err != nil || len(chat.Choices) != 1 || chat.Choices[0].Message.Content != "only-from-B" {
			t.Fatalf("expected a Chat text response: %s (%v)", answer, err)
		}
		if target != user && (chat.ID == "" || chat.Model != "M" || chat.Created <= 0) {
			t.Fatalf("missing translated Chat metadata: %s", answer)
		}
	}
	if !stream {
		var shape map[string]json.RawMessage
		key := map[string]string{"openai": "choices", "anthropic": "content", "responses": "output"}[user]
		if err := json.Unmarshal([]byte(answer), &shape); err != nil || !strings.Contains(string(shape[key]), "only-from-B") {
			t.Fatalf("expected %s response, got %s", user, answer)
		}
	}
	shadow := f.waitHandlers(1)
	if mode == "shadow" && shadow[0] != cs[0].Key || mode != "shadow" && shadow[0] != "" {
		t.Fatalf("unexpected shadow pick %q", shadow)
	}
	f.sequence("B")
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(f.bodies[0], &sent); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"routing", "max_latency_ms", "min_stability", "raw_body"} {
		if _, ok := sent[key]; ok {
			t.Fatalf("internal field %s reached the upstream", key)
		}
	}
	input := "messages"
	if target == "responses" {
		input = "input"
	}
	if !strings.Contains(string(sent[input]), "hello") || string(sent["temperature"]) != temperature || string(sent["top_p"]) != topP || user == target && string(sent["vendor_id"]) != "9007199254740993" {
		t.Fatalf("lost input or precision: %s", f.bodies[0])
	}
	if sent["tool_choice"] != nil || sent["parallel_tool_calls"] != nil {
		t.Fatalf("%s received tool controls without tools: %s", target, f.bodies[0])
	}
	if user == "responses" && target == "anthropic" && !strings.Contains(string(sent["thinking"]), `"budget_tokens":1024`) {
		t.Fatalf("lost thinking while converting sampling controls: %s", f.bodies[0])
	}
	if strings.Contains(extra, `"json_schema"`) {
		key := "response_format"
		if target == "responses" {
			key = "text"
		}
		constraint := string(sent[key])
		if !strings.Contains(constraint, `"enum":[9007199254740993]`) || !strings.Contains(constraint, `"strict":false`) {
			t.Fatalf("lost schema at %s upstream: %s", target, f.bodies[0])
		}
	}
	if strings.Contains(extra, `"output_config"`) && (string(sent["reasoning_effort"]) != `"high"` || sent["output_config"] != nil) {
		t.Fatalf("lost adaptive effort: %s", f.bodies[0])
	}
	if user == "openai" && target == "openai" && string(sent["stop"]) != `"end"` {
		t.Fatalf("changed native stop: %s", f.bodies[0])
	}
	if user == "openai" && target == "anthropic" && string(sent["stop_sequences"]) != `["end"]` {
		t.Fatalf("lost stop sequence: %s", f.bodies[0])
	}
	if target != "openai" && sent["stream_options"] != nil {
		t.Fatalf("leaked Chat stream options: %s", f.bodies[0])
	}
	if target == "openai" && stream {
		var opts map[string]bool
		if json.Unmarshal(sent["stream_options"], &opts) != nil || !opts["include_usage"] || user == target && !opts["vendor"] {
			t.Fatalf("wrong stream options: %s", f.bodies[0])
		}
	}
	f.expectLedger("", mode == "enforce", chatBill{winner, quoteB, 1})
	f.released()
	return answer
}

// Compare routing modes on the same loopback HTTP/WS and single-connection SQLite fixture.
// Use -cpu to choose concurrency. Each worker models one independent conversation.
func BenchmarkChatFormatStream(b *testing.B) {
	previous := log.Writer()
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(previous) })
	for _, kind := range []string{"direct", "personal"} {
		for _, target := range []string{"openai", "responses"} {
			for _, mode := range []string{"off", "shadow", "enforce"} {
				b.Run(kind+"/"+target+"/"+mode, func(b *testing.B) {
					benchmarkChatFormatStream(b, kind, target, mode)
				})
			}
		}
	}
}

func benchmarkChatFormatStream(b *testing.B, kind, target, mode string) {
	f := newAffinityFixture(b)
	f.capacity = runtime.GOMAXPROCS(0)
	gwconfig.Config.NormalMaxConnections = f.capacity
	gwconfig.Config.ChatFailoverMode = mode
	f.gateway.Client().Timeout = 15 * time.Second
	quote := models.ChatPrice{IPPM: 0.01, OPPM: 0.02, CIPPM: 0.005}
	winner := f.backend(kind, "B", quote, formatSuccess(target), "anthropic", target)
	const path = "chat/completions"
	latencies := make([]time.Duration, b.N)
	var workers, requests atomic.Int64
	ctx := b.Context()
	pool, err := f.s.DB.DB()
	if err != nil {
		b.Fatal(err)
	}
	before := pool.Stats()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		body := strings.Replace(requestBody(path, true), "hello", fmt.Sprintf("worker-%d", workers.Add(1)), 1)
		for pb.Next() {
			i := requests.Add(1) - 1
			start := time.Now()
			r, err := f.request(ctx, path, body, f.key)
			if err != nil {
				b.Error(err)
				return
			}
			data, err := io.ReadAll(r.Body)
			r.Body.Close()
			latencies[i] = time.Since(start)
			if err != nil || r.StatusCode != http.StatusOK || !bytes.Contains(data, []byte("only-from-B")) || !bytes.Contains(data, []byte("data: [DONE]")) {
				b.Errorf("stream: status=%s body=%s err=%v", r.Status, data, err)
				return
			}
		}
	})
	b.StopTimer()
	if b.Failed() {
		return
	}
	f.waitHandlers(b.N)
	after := pool.Stats()
	b.ReportMetric(float64(after.WaitCount-before.WaitCount)/float64(b.N), "db-waits/op")
	b.ReportMetric((after.WaitDuration-before.WaitDuration).Seconds()*1000/float64(b.N), "db-wait-ms/op")
	if len(f.calls) != b.N {
		b.Fatalf("got %d upstream requests, want %d", len(f.calls), b.N)
	}
	f.expectLedger("", mode == "enforce", chatBill{winner, quote, b.N})
	f.released()
	slices.Sort(latencies)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
	for _, p := range []int{95, 99} {
		b.ReportMetric(float64(latencies[(b.N*p-1)/100])/float64(time.Millisecond), fmt.Sprintf("p%d-ms", p))
	}
}
