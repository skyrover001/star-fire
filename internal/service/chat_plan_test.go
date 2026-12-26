package service

import (
	"encoding/json"
	"log"
	"reflect"
	"strings"
	"testing"

	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

func textPlan(t *testing.T, protocol, body string) chatPlan {
	t.Helper()
	conv, err := format.GetConverter(protocol)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := conv.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return chatPlan{raw: json.RawMessage(body), canonical: canonical, userFormat: protocol}
}

func preparedTextPlan(t *testing.T, protocol, body string) chatPlan {
	t.Helper()
	p := textPlan(t, protocol, body)
	if err := p.prepare(); err != nil {
		t.Fatalf("%s: %v (%s: %s)", protocol, err, p.conversionParam, p.conversionReason)
	}
	return p
}

func TestChatPlanTranslatedFields(t *testing.T) {
	const messages = `"messages":[{"role":"user","content":"hello"}]`
	const chat = `{"model":"M","stream":true,"temperature":0,"top_p":0,"max_completion_tokens":32,` + messages
	const anthropic = `{"model":"M","stream":true,"temperature":0,"top_p":0,"max_tokens":32,"stop_sequences":["end"],` + messages + `}`
	for _, tc := range []struct{ from, to, body, limit, stop string }{
		{public.FormatOpenAI, public.FormatAnthropic, chat + `,"stop":["end"]}`, "max_tokens", "stop_sequences"},
		{public.FormatAnthropic, public.FormatOpenAI, anthropic, "max_tokens", "stop"},
		{public.FormatOpenAI, public.FormatResponses, chat + `}`, "max_output_tokens", ""},
		{public.FormatResponses, public.FormatOpenAI, `{"model":"M","stream":true,"temperature":0,"top_p":0,"max_output_tokens":32,"input":"hello"}`, "max_tokens", ""},
		{public.FormatOpenAI, public.FormatOpenAI, chat + `,"stop":["end"],"vendor":true}`, "max_completion_tokens", "stop"},
	} {
		t.Run(tc.from+"-"+tc.to, func(t *testing.T) {
			p := preparedTextPlan(t, tc.from, tc.body)
			c := models.ChatCandidate{Format: tc.to}
			if !p.supports(c) {
				t.Fatal("compatible route excluded")
			}
			if tc.stop != "" && p.supports(models.ChatCandidate{Format: public.FormatResponses}) {
				t.Fatal("Responses cannot express stops")
			}
			up, err := format.GetConverter(tc.to)
			if err != nil {
				t.Fatal(err)
			}
			body, err := p.requestBody(c, up)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"temperature": "0", "top_p": "0", "stream": "true", tc.limit: "32"}
			if tc.stop != "" {
				want[tc.stop] = `["end"]`
			}
			if tc.from == tc.to {
				want["vendor"] = "true"
			}
			for key, value := range want {
				if string(got[key]) != value {
					t.Errorf("want %s=%s in %s", key, value, body)
				}
			}
		})
	}
}

func translatedRequest(t *testing.T, from, to, body string) map[string]json.RawMessage {
	t.Helper()
	p := preparedTextPlan(t, from, body)
	c, ok := p.selectFormat(models.ChatCandidate{Format: to})
	if !ok {
		t.Fatalf("cannot convert %s to %s: %s", from, to, body)
	}
	up, err := format.GetConverter(to)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := p.requestBody(c, up)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestChatPlanToolControls(t *testing.T) {
	const messages = `{"model":"M","messages":[{"role":"user","content":"hello"}],"max_tokens":8000,`
	const responses = `{"model":"M","input":"hello",`
	const chatChoice = `{"type":"function","function":{"name":"lookup"}}`
	const flatChoice = `{"type":"function","name":"lookup"}`
	const chatTools = `"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],`
	const messageTools = `"tools":[{"name":"lookup","input_schema":{"type":"object"}}],`
	const responseTools = `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],`
	for _, tc := range []struct {
		from, to, body string
		want           map[string]string
	}{
		{"responses", "openai", responses + `"tools":[{"type":"custom","name":"edit"},{"type":"function","name":"lookup","strict":false,"parameters":{"enum":[9007199254740993]}},{"type":"function","name":"another","strict":true}],"tool_choice":` + flatChoice + `,"parallel_tool_calls":false,"store":false,"prompt_cache_key":"key","metadata":{"x":"y"}}`,
			map[string]string{"tool_choice": chatChoice, "parallel_tool_calls": "false", "store": "false", "prompt_cache_key": `"key"`, "metadata": `{"x":"y"}`}},
		{"openai", "responses", messages + chatTools + `"tool_choice":` + chatChoice + `,"parallel_tool_calls":true}`, map[string]string{"tool_choice": flatChoice, "parallel_tool_calls": "true"}},
		{"anthropic", "openai", messages + messageTools + `"tool_choice":{"type":"any","disable_parallel_tool_use":false}}`, map[string]string{"tool_choice": `"required"`, "parallel_tool_calls": "true"}},
		{"anthropic", "responses", messages + messageTools + `"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true},"thinking":{"type":"disabled"}}`, map[string]string{"tool_choice": flatChoice, "parallel_tool_calls": "false", "reasoning": `{"effort":"none"}`}},
		{"openai", "anthropic", messages + chatTools + `"tool_choice":` + chatChoice + `,"parallel_tool_calls":false}`, map[string]string{"tool_choice": `{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`}},
		{"responses", "anthropic", responses + responseTools + `"tool_choice":"none","reasoning":{"effort":"low"}}`, map[string]string{"tool_choice": `{"type":"none"}`, "thinking": `{"type":"enabled","budget_tokens":1024}`}},
		{"anthropic", "openai", messages + `"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`, map[string]string{"reasoning_effort": `"high"`}},
		{"anthropic", "responses", messages + `"output_config":{"effort":"max"}}`, map[string]string{"reasoning": `{"effort":"xhigh"}`}},
		{"anthropic", "openai", messages + `"thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, map[string]string{"reasoning_effort": `"none"`}},
		{"responses", "anthropic", responses + `"reasoning":{"effort":"high"},"max_output_tokens":1024}`, map[string]string{"thinking": `{"type":"adaptive"}`}},
		{"responses", "anthropic", responses + `"reasoning":{"effort":"high"},"max_output_tokens":1025}`, map[string]string{"thinking": `{"type":"enabled","budget_tokens":1024}`}},
	} {
		t.Run(tc.from+"-"+tc.to, func(t *testing.T) {
			got := translatedRequest(t, tc.from, tc.to, tc.body)
			for k, want := range tc.want {
				var a, b any
				if json.Unmarshal(got[k], &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
					t.Errorf("%s = %s; want %s", k, got[k], want)
				}
			}
			if tc.from == "responses" && tc.to == "openai" {
				var tools []struct {
					Function struct {
						Name               string
						Strict, Parameters json.RawMessage
					}
				}
				if json.Unmarshal(got["tools"], &tools) != nil || len(tools) != 3 || tools[0].Function.Strict != nil || tools[1].Function.Name != "lookup" || string(tools[1].Function.Strict) != "false" || string(tools[1].Function.Parameters) != `{"enum":[9007199254740993]}` || string(tools[2].Function.Strict) != "true" {
					t.Errorf("lost tool parameters: %s", got["tools"])
				}
			}
		})
	}
}

func TestChatPlanStructuredOutput(t *testing.T) {
	const chat = `{"model":"M","messages":[{"role":"user","content":"hi"}],"response_format":`
	const responses = `{"model":"M","input":"hi","text":{"format":`
	const spec = `"name":"answer","strict":false,"schema":  {"type":"integer","enum":[9007199254740993]}`
	for _, tc := range []struct{ nested, flat string }{
		{`{"type":"json_schema","json_schema":{` + spec + `}}`, `{"type":"json_schema",` + spec + `}`},
		{`{"type":"json_object"}`, `{"type":"json_object"}`},
	} {
		toResponses := translatedRequest(t, "openai", "responses", chat+tc.nested+`}`)
		toChat := translatedRequest(t, "responses", "openai", responses+tc.flat+`}}`)
		for field, want := range map[string]string{string(toResponses["text"]): `{"format":` + tc.flat + `}`, string(toChat["response_format"]): tc.nested} {
			decode := func(s string) any {
				dec := json.NewDecoder(strings.NewReader(s))
				dec.UseNumber()
				var v any
				if err := dec.Decode(&v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			if !reflect.DeepEqual(decode(field), decode(want)) {
				t.Errorf("got %s; want %s", field, want)
			}
		}
	}
	for _, spec := range []string{`"name":"answer","schema":null`, `"name":"answer","schema":[]`, `"schema":{}`, `"name":"   ","schema":{}`} {
		for source, body := range map[string]string{
			"openai":    chat + `{"type":"json_schema","json_schema":{` + spec + `}}}`,
			"responses": responses + `{"type":"json_schema",` + spec + `}}}`,
		} {
			p := preparedTextPlan(t, source, body)
			if p.translate || !p.supportsFormat(source) {
				t.Errorf("invalid schema translated: %s", body)
			}
		}
	}
	p := preparedTextPlan(t, "anthropic", `{"model":"M","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"low","format":{"type":"json_schema","schema":{}}}}`)
	if p.translate || !p.supportsFormat("anthropic") {
		t.Error("unsupported output constraints silently lost")
	}
}

func TestChatPlanNegotiatesWithinSupply(t *testing.T) {
	const chat = `{"model":"M","messages":[{"role":"user","content":"hi"}]`
	const messages = chat + `,"max_tokens":32}`
	const responses = `{"model":"M","input":"hi"}`
	for _, tc := range []struct {
		from, body string
		available  public.ChatFormats
		want       string
	}{
		{"openai", chat + `}`, public.ChatFormats{"anthropic", "responses", "openai"}, "openai"},
		{"anthropic", messages, public.ChatFormats{"openai", "responses", "anthropic"}, "anthropic"},
		{"responses", responses, public.ChatFormats{"anthropic", "openai", "responses"}, "responses"},
		{"openai", chat + `}`, public.ChatFormats{"anthropic", "responses"}, "responses"},
		{"anthropic", messages, public.ChatFormats{"responses", "openai"}, "openai"},
		{"responses", responses, public.ChatFormats{"anthropic", "openai"}, "openai"},
		{"openai", chat + `,"stop":["end"]}`, public.ChatFormats{"responses", "anthropic"}, "anthropic"},
		{"openai", chat + `,"vendor":true}`, public.ChatFormats{"anthropic", "responses"}, "responses"},
		{"openai", chat + `,"tools":[{"type":"function","function":{"name":"f"}}]}`, public.ChatFormats{"responses", "anthropic"}, "responses"},
		{"responses", `{"model":"M","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:any"}]}]}`, public.ChatFormats{"openai", "anthropic"}, "openai"},
		{"responses", `{"model":"M","input":[{"type":"function_call","call_id":"c","name":"snap","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"https://example.org/image"}]}]}`, public.ChatFormats{"openai", "anthropic"}, "anthropic"},
		{"openai", chat + `,"stop":"end"}`, public.ChatFormats{"responses"}, ""},
		{"responses", `{"model":"M","input":[{"type":"item_reference","id":"msg_1"},{"role":"user","content":"hi"}]}`, public.ChatFormats{"openai", "anthropic"}, ""},
		{"responses", responses, public.ChatFormats{}, ""},
		{"responses", responses, public.ChatFormats{"unknown"}, ""},
	} {
		p := preparedTextPlan(t, tc.from, tc.body)
		c := models.ChatCandidate{Format: tc.available[0], Formats: tc.available}
		if got, ok := p.selectFormat(c); ok != (tc.want != "") || ok && got.Format != tc.want {
			t.Errorf("%s %s with %q: format=%q ok=%t, want %q", tc.from, tc.body, tc.available, got.Format, ok, tc.want)
		}
	}
}

func TestChatPlanStreamOptions(t *testing.T) {
	const chat = `{"model":"M","messages":[{"role":"user","content":"hi"}],"stream":`
	for _, tc := range []struct {
		fields   string
		portable bool
	}{
		{`true`, true},
		{`true,"stream_options":null`, true},
		{`true,"stream_options":{}`, true},
		{`true,"stream_options":{"include_usage":true}`, true},
		{`true,"stream_options":{"include_usage":false}`, true},
		{`true,"stream_options":{"include_usage":null}`, false},
		{`true,"stream_options":{"include_usage":true,"vendor":1}`, false},
		{`true,"stream_options":{"include_obfuscation":false}`, false},
		{`false,"stream_options":{"include_usage":true}`, false},
	} {
		p := preparedTextPlan(t, public.FormatOpenAI, chat+tc.fields+`}`)
		for _, target := range public.ValidFormats() {
			if p.supportsFormat(target) != (target == public.FormatOpenAI || tc.portable) {
				t.Errorf("unexpected eligibility for %s with %s", target, tc.fields)
			}
		}
	}
}

func TestChatPlanLossyRequestsStayNative(t *testing.T) {
	for _, body := range []string{
		`{"model":"M","max_tokens":10,"max_completion_tokens":20,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"M","messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"image_url","image_url":{"url":"data:any"}}]}]}`,
		`{"model":"M","messages":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
	} {
		p := preparedTextPlan(t, public.FormatOpenAI, body)
		if !p.supports(models.ChatCandidate{Format: public.FormatOpenAI}) || p.supports(models.ChatCandidate{Format: public.FormatAnthropic}) || p.supports(models.ChatCandidate{Format: public.FormatResponses}) {
			t.Errorf("expected native only for %s", body)
		}
	}
}

func TestChatPlanEmptyTextStaysNative(t *testing.T) {
	for _, tc := range []struct{ protocol, fields string }{
		{"responses", `"input":null`},
		{"responses", `"input":[]`},
		{"responses", `"input":""`},
		{"responses", `"instructions":"keep","input":null`},
		{"responses", `"input":[{"role":"user","content":"hello"},{"role":"assistant","content":""}]`},
		{"responses", `"input":[{"role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_text","text":null}]}]`},
		{"openai", `"messages":[{"role":"system","content":"system only"}]`},
		{"openai", `"messages":[{"role":"user","content":null}]`},
		{"openai", `"messages":[{"role":"user","content":[]}]`},
		{"openai", `"messages":[{"role":"user","content":[{"type":"text","text":""}]}]`},
		{"openai", `"messages":[{"role":"user","content":"hi"}],"stop":[null]`},
		{"anthropic", `"max_tokens":16,"messages":[{"role":"user","content":null}]`},
		{"anthropic", `"max_tokens":16,"messages":[{"role":"user","content":[]}]`},
	} {
		p := preparedTextPlan(t, tc.protocol, `{"model":"M",`+tc.fields+`}`)
		for _, target := range public.ValidFormats() {
			if p.supports(models.ChatCandidate{Format: target}) != (target == tc.protocol) {
				t.Errorf("%s to %s: expected native only for %s; canonical messages: %+v", tc.protocol, target, tc.fields, p.canonical.Messages)
			}
		}
	}
}

func TestChatPlanPortableText(t *testing.T) {
	for _, tc := range []struct{ protocol, fields string }{
		{"openai", `"messages":[{"role":"system","content":"rules"},{"role":"user","content":"video_url"}]`},
		{"responses", `"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]`},
		{"anthropic", `"max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]`},
	} {
		p := preparedTextPlan(t, tc.protocol, `{"model":"M",`+tc.fields+`}`)
		if !p.translate {
			t.Errorf("plain text should be portable: %s", tc.fields)
		}
	}
}

func TestChatPlanResponsesSearchHistory(t *testing.T) {
	const search = `{"type":"web_search_call","id":"ws_1","action":{"type":"search","query":"go"}`
	for _, tc := range []struct {
		items    string
		complete bool
	}{
		{search + `}`, false},
		{search + `,"output":null}`, false},
		{search + `},{"type":"function_call_output","call_id":"ws_1","output":null}`, false},
		{search + `},{"type":"unrecognized","input":{"id":"ctx"}}`, false},
		{search + `},{"type":"function_call_output","call_id":"other","output":"result"}`, false},
		{search + `},{"type":"function_call_output","id":"other","output":"result"}`, false},
		{search + `},{"type":"function_call_output","output":"result"}`, false},
		{search + `},{"type":"function_call_output","id":"ws_1","output":"result"}`, true},
		{search + `,"output":"result"}`, true},
		{search + `},{"type":"function_call_output","call_id":"ws_1","output":"result"}`, true},
		{search + `,"call_id":"c"},{"role":"tool","tool_call_id":"c","content":"result"}`, true},
	} {
		p := preparedTextPlan(t, "responses", `{"model":"M","input":[{"role":"user","content":"search"},`+tc.items+`]}`)
		if p.replay != tc.complete || p.supportsFormat("openai") != tc.complete || p.supportsFormat("anthropic") != tc.complete || !p.supportsFormat("responses") {
			t.Errorf("history %s: replay=%t translate=%t, want %t", tc.items, p.replay, p.translate, tc.complete)
		}
	}
}

func TestChatPlanCompletedHostedSearch(t *testing.T) {
	const search = `{"type":"web_search_call","id":"private-id","status":"completed","encrypted_content":"private-state","action":{"type":"search","query":"Go releases","metadata":"private-meta"}}`
	const summary = `{"type":"reasoning","encrypted_content":"private-reasoning","summary":[{"type":"summary_text","text":"plan"}]},`
	for _, tc := range []struct{ name, items, action string }{
		{"codex", summary + search, "Go releases"},
		{"plain", search, "Go releases"},
		{"no-id", `{"type":"web_search_call","status":"completed","action":{"type":"search","queries":["one","two"]}}`, "two"},
		{"open-page", `{"type":"web_search_call","status":"completed","action":{"type":"open_page","url":"https://example.org"}}`, "example.org"},
		{"find-in-page", `{"type":"web_search_call","status":"completed","action":{"type":"find_in_page","url":"https://example.org","pattern":"needle"}}`, "needle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `[{"role":"user","content":"start"},` + tc.items + `,{"role":"assistant","content":"answer"},{"role":"user","content":"continue"}]`
			body := `{"model":"M","input":` + input + `}`
			p := preparedTextPlan(t, "responses", body)
			if !p.supportsFormat("openai") || p.supportsFormat("anthropic") || p.replay || !p.supportsFormat("responses") {
				t.Fatalf("expected non-replayable Chat fallback: %s: %s", p.conversionParam, p.conversionReason)
			}
			if !strings.Contains(string(p.raw), input) {
				t.Fatal("native history changed")
			}
			raw := translatedRequest(t, "responses", "openai", body)["messages"]
			var messages []struct {
				Role     string
				Content  json.RawMessage
				Thinking string `json:"reasoning_content"`
			}
			if json.Unmarshal(raw, &messages) != nil || len(messages) != 4 || messages[1].Role != "assistant" ||
				!strings.Contains(string(messages[1].Content), tc.action) || !strings.Contains(string(messages[1].Content), "no visible result") ||
				!strings.Contains(string(messages[2].Content), "answer") || !strings.Contains(string(messages[3].Content), "continue") ||
				strings.Contains(string(raw), "private") || strings.Contains(string(raw), "tool_call") || tc.name == "codex" && messages[1].Thinking != "plan" {
				t.Fatalf("invalid search history: %s", raw)
			}
		})
	}
}

func TestChatPlanHostedSearchWithTools(t *testing.T) {
	const prefix = `{"model":"M","input":[{"role":"user","content":"start"},{"type":"reasoning","encrypted_content":"private"},`
	const search = `{"type":"web_search_call","id":"ws","status":"completed","action":{"type":"search","query":"weather"}}`
	const call = `{"type":"function_call","call_id":"f","name":"lookup"}`
	const result = `{"type":"function_call_output","call_id":"f","output":"found"}`
	const other = `{"type":"web_search_call","id":"s","status":"completed","action":{"type":"search","query":"news"}}`
	for _, items := range []string{
		call + `,` + search + `,` + other + `,{"type":"function_call_output","call_id":"s","output":"actual"},` + result,
		call + `,` + search + `,` + other + `,{"type":"function_call_output","id":"s","output":"actual"},` + result,
		call + `,` + search + `,` + other + `,{"role":"tool","tool_call_id":"s","content":"actual"},` + result,
		call + `,` + search + `,` + strings.TrimSuffix(other, "}") + `,"output":"actual"},` + result,
	} {
		raw := translatedRequest(t, "responses", "openai", prefix+items+`]}`)["messages"]
		var messages []struct {
			Content json.RawMessage
			Calls   []struct{ ID string } `json:"tool_calls"`
			ID      string                `json:"tool_call_id"`
		}
		if json.Unmarshal(raw, &messages) != nil || len(messages) != 4 || !strings.Contains(string(messages[1].Content), "weather") ||
			len(messages[1].Calls) != 2 || messages[1].Calls[0].ID != "f" || messages[1].Calls[1].ID != "s" ||
			messages[2].ID != "s" || string(messages[2].Content) != `"actual"` || messages[3].ID != "f" || string(messages[3].Content) != `"found"` {
			t.Fatalf("changed parallel tool associations: %s", raw)
		}
	}
	for _, items := range []string{
		strings.Replace(search, "completed", "in_progress", 1), strings.Replace(search, "completed", "failed", 1),
		strings.Replace(search, "weather", " ", 1), `{"type":"web_search_call","id":"ws","status":"completed"}`,
		search + `,` + search, search + `,` + call, search + `,` + result,
		search + `,{"type":"function_call_output","output":"guess"}`,
		search + `,{"type":"function_call_output","call_id":"ws","output":null}`,
		search + `,{"type":"custom_tool_call_output","id":"ws","output":"wrong kind"}`,
		search + `,{"role":"user","content":"next"},{"role":"tool","tool_call_id":"ws","content":"late"}`,
		search + `,` + strings.ReplaceAll(call+`,`+result, `"f"`, `"ws"`),
	} {
		p := preparedTextPlan(t, "responses", prefix+items+`]}`)
		if p.translate || p.replay || !p.supportsFormat("responses") {
			t.Errorf("unsafe hosted history accepted: %s", items)
		}
	}
}

func TestChatPlanToolHistoryDiagnostics(t *testing.T) {
	const prefix = `{"model":"M","input":[{"type":"reasoning","encrypted_content":"private"},{"role":"user","content":"private"},`
	const call = `{"type":"function_call","call_id":"private-id","name":"private-name"}`
	const result = `{"type":"function_call_output","call_id":"private-id","output":"private-result"}`
	const unknown = `{"type":"function_call_output","output":"private-result"}`
	for _, tc := range []struct{ items, field, reason string }{
		{call, "input[2]", "missing tool result"},
		{call + `,` + call, "input[3]", "duplicate tool call ID"},
		{call + `,` + result + `,` + result, "input[4]", "duplicate tool result"},
		{result, "input[2]", "unmatched tool result"},
		{call + `,{"type":"function_call_output","call_id":"private-id","output":null}`, "input[3].output", "missing tool output"},
		{call + `,{"role":"tool","tool_call_id":"private-id","content":null}`, "input[3].content", "missing tool output"},
		{call + `,{"type":"function_call","call_id":"b","name":"lookup"},` + unknown + `,` + unknown, "input[4]", "ambiguous tool result"},
		{`{"type":"web_search_call","id":"private-id","status":"in_progress"}`, "input[2]", "web_search_call"},
	} {
		p := preparedTextPlan(t, "responses", prefix+tc.items+`]}`)
		c, w := newDirectGin()
		var logged strings.Builder
		func() {
			previous := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(previous)
			p.writeTierError(c)
		}()
		if p.translate || w.Code != 400 || p.conversionParam != tc.field || !strings.Contains(w.Body.String(), tc.reason) || strings.Contains(w.Body.String(), "private") || !strings.Contains(logged.String(), tc.field) || !strings.Contains(logged.String(), tc.reason) || strings.Contains(logged.String(), "private") {
			t.Errorf("expected redacted %s diagnostic: %s, log=%s", tc.field, tc.reason, logged.String())
		}
	}
}

func TestChatPlanParallelSearchHistory(t *testing.T) {
	const a = `{"type":"web_search_call","id":"a","action":{"query":"one"}}`
	const b = `{"type":"web_search_call","id":"b","action":{"query":"two"}}`
	const resultA = `{"type":"function_call_output","call_id":"a","output":"first"}`
	const resultB = `{"role":"tool","tool_call_id":"b","content":"second"}`
	const prefix = `{"model":"M","input":[{"role":"user","content":"search"},{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]},`
	for _, items := range []string{
		a + `,` + b + `,` + resultB + `,` + resultA,
		a + `,` + strings.TrimSuffix(b, "}") + `,"output":"second"},` + resultA,
	} {
		messages := translatedRequest(t, "responses", "openai", prefix+items+`]}`)["messages"]
		var got []struct {
			Role     string
			Thinking string                `json:"reasoning_content"`
			Calls    []struct{ ID string } `json:"tool_calls"`
			ID       string                `json:"tool_call_id"`
		}
		if err := json.Unmarshal(messages, &got); err != nil || len(got) != 4 || got[1].Role != "assistant" || got[1].Thinking != "plan" ||
			len(got[1].Calls) != 2 || got[1].Calls[0].ID != "a" || got[1].Calls[1].ID != "b" ||
			got[2].Role != "tool" || got[2].ID != "b" || got[3].Role != "tool" || got[3].ID != "a" {
			t.Errorf("invalid parallel tool turn: %s (%v)", messages, err)
		}
		messages = translatedRequest(t, "responses", "anthropic", prefix+items+`]}`)["messages"]
		var turns []struct {
			Role    string
			Content []struct {
				ID string `json:"tool_use_id"`
			}
		}
		if err := json.Unmarshal(messages, &turns); err != nil || len(turns) != 3 || turns[2].Role != "user" ||
			len(turns[2].Content) != 2 || turns[2].Content[0].ID != "b" || turns[2].Content[1].ID != "a" {
			t.Errorf("invalid Anthropic result turn: %s (%v)", messages, err)
		}
	}
	for _, items := range []string{
		a + `,` + a + `,` + resultA,
		a + `,` + resultA + `,` + resultA,
		a + `,{"role":"user","content":"interrupt"},` + resultA,
		a + `,` + b + `,` + resultB,
		a + `,` + b + `,` + resultB + `,{"type":"function_call_output","output":"guess"}`,
		a + `,{"type":"custom_tool_call","call_id":"a","name":"edit","input":"x","output":"edited"}`,
		a + `,{"type":"custom_tool_call_output","call_id":"a","output":"edited"}`,
		a + `,{"type":"custom_tool_call_output","id":"a","output":"edited"}`,
		a + `,{"type":"function_call_output","id":"a","output":null}`,
		a + `,` + resultA + `,{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},` + resultA,
		`{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"lookup","arguments":"{}"}}]},` + resultA + `,` + a + `,` + resultA,
	} {
		p := preparedTextPlan(t, "responses", prefix+items+`]}`)
		if p.replay || p.translate || !p.supportsFormat("responses") {
			t.Errorf("unsafe search history did not stay native: %s", items)
		}
	}
}

func TestChatPlanMixedSearchHistory(t *testing.T) {
	const body = `{"model":"M","input":[{"role":"user","content":"start"},
		{"type":"function_call","name":"lookup","call_id":"f","arguments":"{\"n\":1}"},
		{"type":"web_search_call","id":"s","action":{"query":"go"},"output":"found"},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]},
		{"type":"custom_tool_call","name":"edit","call_id":"c","input":"literal"},
		{"type":"custom_tool_call_output","call_id":"c","output":"edited"},
		{"type":"function_call_output","call_id":"f","output":"done"}]}`
	for target, history := range map[string]string{
		"openai": `[{"role":"assistant","content":"","reasoning_content":"plan","tool_calls":[
			{"id":"f","type":"function","function":{"name":"lookup","arguments":"{\"n\":1}"}},
			{"id":"s","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"go\"}"}},
			{"id":"c","type":"function","function":{"name":"edit","arguments":"{\"input\":\"literal\"}"}}]},
			{"role":"tool","tool_call_id":"s","content":"found"},
			{"role":"tool","tool_call_id":"c","content":"edited"},
			{"role":"tool","tool_call_id":"f","content":"done"}]`,
		"anthropic": `[{"role":"assistant","content":[
			{"type":"tool_use","id":"f","name":"lookup","input":{"n":1}},
			{"type":"tool_use","id":"s","name":"web_search","input":{"query":"go"}},
			{"type":"thinking","thinking":"plan"},
			{"type":"tool_use","id":"c","name":"edit","input":{"input":"literal"}}]},
			{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"s","content":"found"},
			{"type":"tool_result","tool_use_id":"c","content":"edited"},
			{"type":"tool_result","tool_use_id":"f","content":"done"}]}]`,
	} {
		messages := translatedRequest(t, "responses", target, body)["messages"]
		var got, want []any
		if err := json.Unmarshal([]byte(history), &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(messages, &got); err != nil || len(got) == 0 || !reflect.DeepEqual(got[1:], want) {
			t.Errorf("invalid %s mixed tool turn: %s (%v)", target, messages, err)
		}
	}
}

func TestChatPlanChatFollowUp(t *testing.T) {
	const body = `{"model":"M","stream_options":null,"stop":[],"max_tokens":null,"max_completion_tokens":32,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"developer","content":"new rules"},{"role":"user","content":"next"}]}`
	p := preparedTextPlan(t, "openai", body)
	if p.supportsFormat("anthropic") || !p.supportsFormat("openai") {
		t.Fatal("must not move instructions into a global prompt")
	}
	req := translatedRequest(t, "openai", "responses", body)
	var turns []struct {
		Role    string
		Content []struct{ Text string }
	}
	if json.Unmarshal(req["input"], &turns) != nil || len(turns) != 4 || turns[2].Role != "developer" || len(turns[2].Content) != 1 || turns[2].Content[0].Text != "new rules" || req["instructions"] != nil || string(req["max_output_tokens"]) != "32" {
		t.Fatalf("lost follow-up fields: %s", req)
	}
}

func TestChatPlanAnthropicFollowUp(t *testing.T) {
	const body = `{"model":"M","max_tokens":512,"system":null,"stop_sequences":[],"mcp_servers":[],"output_config":{"effort":"high","format":null},"messages":[{"role":"user","content":"first"},{"role":"assistant","content":[{"type":"thinking","thinking":""},{"type":"text","text":""},{"type":"tool_use","id":"call_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"result"},{"type":"text","text":"continue"}]}]}`
	p := preparedTextPlan(t, "anthropic", body)
	if !p.supportsFormat("responses") || !strings.Contains(string(p.raw), `"mcp_servers":[]`) {
		t.Fatal("empty options should not require native Messages or change native body")
	}
	req := translatedRequest(t, "anthropic", "openai", body)
	var turns []struct {
		Role  string
		ID    string                `json:"tool_call_id"`
		Calls []struct{ ID string } `json:"tool_calls"`
	}
	if json.Unmarshal(req["messages"], &turns) != nil || len(turns) != 4 || len(turns[1].Calls) != 1 || turns[1].Calls[0].ID != "call_1" || turns[2].ID != "call_1" || turns[3].Role != "user" || string(req["reasoning_effort"]) != `"high"` {
		t.Fatalf("lost tool history or effort: %s", req)
	}
}

func TestChatPlanAnthropicMediaNegotiation(t *testing.T) {
	const body = `{"model":"M","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"image","source":{"type":"url","url":"https://example.org/image"}}]}]}]}`
	p := preparedTextPlan(t, "anthropic", body)
	candidate := models.ChatCandidate{Formats: public.NewChatFormats([]string{"openai", "responses"})}
	selected, ok := p.selectFormat(candidate)
	if !ok || selected.Format != "responses" || p.conversionParam != "" || p.conversionReason != "" {
		t.Fatalf("Chat restriction affected Responses negotiation: %s, %s %s", selected.Format, p.conversionParam, p.conversionReason)
	}
	input := translatedRequest(t, "anthropic", selected.Format, body)["input"]
	if !strings.Contains(string(input), `"image_url":"https://example.org/image"`) {
		t.Fatalf("lost image in tool result: %s", input)
	}
}

func TestChatPlanMediaToolFollowUp(t *testing.T) {
	const image = `{"type":"input_image","image_url":"data:image/png;base64,QUJD"}`
	const video = `{"type":"input_video","video_url":"https://example.org/private"}`
	const call = `{"type":"function_call","call_id":"c","name":"snap","arguments":"{}"},`
	const result = `{"type":"function_call_output","call_id":"c","output":[`
	const next = `]},{"role":"user","content":"continue"}]}`
	const omittedImage = "[image omitted: Chat tool results are text-only]"
	const omittedVideo = "[video omitted: Chat tool results are text-only]"
	history := strings.Repeat(`{"role":"user","content":"question"},{"role":"assistant","content":"answer"},`, 85)
	for _, tc := range []struct{ name, source, body, want string }{
		{"codex-input-171", "responses", `{"model":"M","input":[` + history + call + result + image + next, omittedImage},
		{"mixed", "responses", `{"model":"M","input":[` + call + result + `{"type":"input_text","text":"a"},` + image + `,{"type":"input_text","text":"b"},` + video + `,{"type":"input_text","text":"c"}` + next, "a" + omittedImage + "b" + omittedVideo + "c"},
		{"embedded-tool", "responses", `{"model":"M","input":[` + call + `{"role":"tool","tool_call_id":"c","content":[` + video + next, omittedVideo},
		{"custom", "responses", `{"model":"M","input":[{"type":"custom_tool_call","call_id":"c","name":"snap","input":"frame"},{"type":"custom_tool_call_output","call_id":"c","output":[` + image + next, omittedImage},
		{"inline-custom", "responses", `{"model":"M","input":[{"type":"custom_tool_call","call_id":"c","name":"snap","input":"frame","output":[` + image + next, omittedImage},
		{"recover-single-call", "responses", `{"model":"M","input":[` + call + `{"type":"function_call_output","id":"fco_1","output":[` + image + next, omittedImage},
		{"messages", "anthropic", `{"model":"M","max_tokens":32,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"snap","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"image","source":{"type":"url","url":"https://example.org/private"}},{"type":"text","text":"keep"}]},{"type":"text","text":"continue"}]}]}`, omittedImage + "keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := preparedTextPlan(t, tc.source, tc.body)
			chat, ok := p.selectFormat(models.ChatCandidate{Format: "openai"})
			if !ok {
				t.Fatalf("cannot continue: %s: %s", p.conversionParam, p.conversionReason)
			}
			up, _ := format.GetConverter(chat.Format)
			raw, err := p.requestBody(chat, up)
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				Messages []struct {
					Role    string
					ID      string                `json:"tool_call_id"`
					Calls   []struct{ ID string } `json:"tool_calls"`
					Content json.RawMessage
				}
			}
			if json.Unmarshal(raw, &req) != nil || len(req.Messages) < 3 || strings.Contains(string(raw), "QUJD") || strings.Contains(string(raw), "private") {
				t.Fatal("malformed Chat history or forwarded tool media")
			}
			last := req.Messages[len(req.Messages)-3:]
			if last[0].Role != "assistant" || len(last[0].Calls) != 1 || last[0].Calls[0].ID != "c" || last[1].Role != "tool" || last[1].ID != "c" || string(last[1].Content) != `"`+tc.want+`"` || last[2].Role != "user" {
				t.Fatalf("changed tool history: %+v", last)
			}
			if selected, ok := p.selectFormat(models.ChatCandidate{Formats: public.ChatFormats{"openai", "anthropic", "responses"}}); !ok || selected.Format != tc.source {
				t.Fatalf("native protocol not preferred: %s", selected.Format)
			}
		})
	}
}

func TestChatPlanMediaToolAssociation(t *testing.T) {
	const prefix = `{"model":"M","input":[`
	const callA = `{"type":"function_call","call_id":"a","name":"snap","arguments":"{}"},`
	const callB = `{"type":"function_call","call_id":"b","name":"snap","arguments":"{}"},`
	const calls = prefix + callA + callB
	const result = `{"type":"function_call_output","call_id":"b","output":[{"type":"input_image","image_url":"https://example.org/photo"}]}`
	const inferred = `{"type":"function_call_output","output":[{"type":"input_video","video_url":"https://example.org/clip"}]}`
	const body = calls + result + `,` + inferred + `]}`
	p := preparedTextPlan(t, "responses", body)
	chat := models.ChatCandidate{Format: "openai"}
	if !p.supports(chat) {
		t.Fatalf("parallel results rejected: %s %s", p.conversionParam, p.conversionReason)
	}
	up, _ := format.GetConverter(chat.Format)
	raw, err := p.requestBody(chat, up)
	var req struct {
		Messages []struct {
			ID string `json:"tool_call_id"`
		}
	}
	if err != nil || json.Unmarshal(raw, &req) != nil || len(req.Messages) != 3 || req.Messages[1].ID != "b" || req.Messages[2].ID != "a" {
		t.Fatalf("mismatched parallel results: %s (%v)", raw, err)
	}
	const reused = prefix + callA + `{"type":"function_call_output","call_id":"a","output":"done"},{"role":"user","content":"again"},` + callA
	if single := preparedTextPlan(t, "responses", reused+inferred+`]}`); !single.supports(chat) {
		t.Error("an earlier result consumed the current turn's only call")
	}
	if parallel := preparedTextPlan(t, "responses", reused+callB+inferred+`]}`); parallel.supports(chat) || parallel.conversionParam != "input[5].output" {
		t.Error("an earlier result incorrectly disambiguated parallel calls")
	}
	// A later attempt must still have the original media, even after building Chat.
	candidate := models.ChatCandidate{Formats: public.ChatFormats{"openai", "anthropic"}}
	selected, ok := p.selectFormat(candidate)
	if !ok || selected.Format != "anthropic" {
		t.Fatal("expected media-preserving conversion")
	}
	up, _ = format.GetConverter(selected.Format)
	raw, err = p.requestBody(selected, up)
	if err != nil || !strings.Contains(string(raw), "https://example.org/photo") || !strings.Contains(string(raw), "https://example.org/clip") {
		t.Fatalf("lost media after Chat conversion: %s (%v)", raw, err)
	}
	p = preparedTextPlan(t, "responses", strings.TrimSuffix(body, "}")+`,"text":{"format":{"type":"json_object"}}}`)
	if selected, ok := p.selectFormat(candidate); !ok || selected.Format != "openai" {
		t.Fatal("media preference must not override structured output restrictions")
	}
	for _, tc := range []struct{ results, field string }{
		{inferred, "input[2].output"},
		{result + `,` + result, "input[3].output"},
		{result + `,{"role":"tool","tool_call_id":"unknown","content":[{"type":"input_image","image_url":"private"}]}`, "input[3].content"},
		{`{"type":"function_call_output","call_id":"b","output":"text"},` + result, "input[3].output"},
	} {
		p := preparedTextPlan(t, "responses", calls+tc.results+`]}`)
		if p.supports(chat) || p.conversionParam != tc.field || !p.supportsFormat("responses") {
			t.Errorf("expected native-only result at %s, got %s: %s", tc.field, p.conversionParam, p.conversionReason)
		}
	}
}

func TestChatPlanAnthropicStructuredOutput(t *testing.T) {
	const schema = `{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}},"required":["id"],"additionalProperties":false}`
	const body = `{"model":"M","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"high","format":{"type":"json_schema","schema":` + schema + `}}}`
	for _, target := range []string{"openai", "responses"} {
		req := translatedRequest(t, "anthropic", target, body)
		var spec struct {
			Type, Name string
			Strict     bool
			Schema     json.RawMessage
		}
		var fields map[string]json.RawMessage
		key := "format"
		if target == "openai" {
			if json.Unmarshal(req["response_format"], &fields) != nil || string(fields["type"]) != `"json_schema"` || string(req["reasoning_effort"]) != `"high"` {
				t.Fatalf("bad Chat format: %s", req)
			}
			key = "json_schema"
		} else if json.Unmarshal(req["text"], &fields) != nil || !strings.Contains(string(req["reasoning"]), `"high"`) {
			t.Fatalf("bad Responses format: %s", req)
		}
		if json.Unmarshal(fields[key], &spec) != nil || (target == "responses" && spec.Type != "json_schema") || !spec.Strict || spec.Name == "" || string(spec.Schema) != schema {
			t.Fatalf("lost schema: %s", fields[key])
		}
	}
}

func TestChatPlanResponsesFollowUp(t *testing.T) {
	const body = `{"model":"DeepSeek-V4.1-Flash","stream":true,"store":false,"input":[{"role":"user","content":"first"},{"role":"assistant","content":[{"type":"output_text","text":"answer"}]},{"role":"developer","content":[{"type":"input_text","text":"new rules"}]},{"role":"user","content":"next"}]}`
	p := preparedTextPlan(t, "responses", body)
	if p.supportsFormat("anthropic") || !p.supportsFormat("responses") {
		t.Fatal("mid-conversation instructions require ordered message support")
	}
	messages := translatedRequest(t, "responses", "openai", body)["messages"]
	var turns []struct {
		Role    string
		Content []struct{ Text string }
	}
	if err := json.Unmarshal(messages, &turns); err != nil || len(turns) != 4 || turns[0].Role != "user" || turns[1].Role != "assistant" || turns[2].Role != "system" || len(turns[2].Content) != 1 || turns[2].Content[0].Text != "new rules" || turns[3].Role != "user" {
		t.Fatalf("changed follow-up order: %s (%v)", messages, err)
	}
}

func TestChatPlanResponsesFollowUpPlaceholders(t *testing.T) {
	for _, field := range []string{`"max_output_tokens":null`, `"previous_response_id":""`, `"previous_response_id":null`} {
		body := `{"model":"M",` + field + `,"input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"next"}]}`
		p := preparedTextPlan(t, "responses", body)
		if !p.supportsFormat("openai") || !strings.Contains(string(p.raw), field) {
			t.Errorf("unexpected rejection or native edit for %s", field)
		}
	}
}

func TestChatPlanConversionDiagnostics(t *testing.T) {
	const base = `{"model":"M","max_tokens":64,"messages":[{"role":"user","content":"private"}]`
	for _, tc := range []struct{ source, target, body, field, reason string }{
		{"anthropic", "openai", `{"model":"M","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"private"},{"type":"text","text":"answer"}]}]}`, "messages[0].content[0].type", "redacted_thinking"},
		{"anthropic", "openai", base + `,"output_config":{"effort":"private"}}`, "output_config.effort", "effort"},
		{"anthropic", "openai", base + `,"tools":[{"type":"private","name":"private"}]}`, "tools[0].type", "hosted"},
		{"anthropic", "openai", `{"model":"M","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"private","content":[{"type":"image","source":{"type":"url","url":"private"}}]}]}]}`, "messages[0].content[0].content", "media"},
		{"anthropic", "openai", base + `,"stop_sequences":["a","b","c","d","private"]}`, "stop_sequences", "at most four"},
		{"anthropic", "responses", base + `,"stop_sequences":["private"]}`, "stop_sequences", "stop sequences"},
		{"anthropic", "openai", `{"model":"M","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"private"}]}]}`, "messages[0].content[0].signature", "signed thinking"},
		{"anthropic", "openai", `{"model":"M","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":""},{"type":"text","text":""}]}]}`, "messages[0].content", "no usable content"},
		{"responses", "openai", `{"model":"M","input":[{"type":"function_call_output","call_id":"a","output":[{"type":"input_image","image_url":"private"}]}]}`, "input[0].output", "media"},
		{"responses", "openai", `{"model":"M","input":[{"role":"tool","tool_call_id":"a","content":[{"type":"input_image","image_url":"private"}]}]}`, "input[0].content", "media"},
		{"responses", "openai", `{"model":"M","input":[{"type":"function_call","call_id":"a","name":"snap","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":[{"type":"input_image"}]}]}`, "input[1].output", "unsupported tool result"},
		{"anthropic", "openai", `{"model":"M","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"url","url":"private"}}]}]}]}`, "messages[0].content[0].tool_use_id", "call ID"},
		{"responses", "anthropic", `{"model":"M","input":[{"role":"user","content":"hi"},{"role":"developer","content":"private"}]}`, "input[1].role", "mid-conversation"},
		{"openai", "responses", base + `,"stop":"private"}`, "stop", "stop sequences"},
		{"openai", "anthropic", base + `,"tool_choice":"private"}`, "tool_choice", "tool choice"},
		{"openai", "anthropic", base + `,"response_format":{"type":"json_object"}}`, "response_format", "structured"},
		{"responses", "openai", `{"model":"M","input":[{"type":"reasoning","encrypted_content":"private"}]}`, "input[0].encrypted_content", "encrypted"},
	} {
		p := preparedTextPlan(t, tc.source, tc.body)
		if p.supports(models.ChatCandidate{Format: tc.target}) || !p.supportsFormat(tc.source) {
			t.Errorf("unexpected eligibility for %s", tc.field)
			continue
		}
		c, w := newDirectGin()
		p.writeConversionError(c)
		var reply struct {
			Type  string
			Error struct {
				Message, Type string
				Param         json.RawMessage
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &reply) != nil || w.Code != 400 || reply.Error.Type != "invalid_request_error" || !strings.Contains(reply.Error.Message, tc.field) || !strings.Contains(reply.Error.Message, tc.reason) || strings.Contains(w.Body.String(), "private") {
			t.Errorf("expected safe diagnostic for %s, got %s", tc.field, w.Body)
		}
		if tc.source == "anthropic" {
			if reply.Type != "error" || reply.Error.Param != nil {
				t.Errorf("unexpected Messages envelope: %s", w.Body)
			}
		} else if string(reply.Error.Param) != `"`+tc.field+`"` {
			t.Errorf("missing param: %s", w.Body)
		}
	}
}

func TestChatPlanResponsesOptionalTools(t *testing.T) {
	const tools = `[{"type":"function","name":"web_search"},{"type":"custom","name":"apply_patch"},{"type":"function","name":"a"},{"type":"function","name":"b"},{"type":"function","name":"c"},{"type":"function","name":"d"},{"type":"function","name":"e"},{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"join"}]},{"type":"tool_search","execution":"client"},{"type":"web_search","external_web_access":false}]`
	const body = `{"model":"M","input":"hi","tools":` + tools + `,"tool_choice":"auto","parallel_tool_calls":false}`
	p := preparedTextPlan(t, "responses", body)
	if p.replay || !p.supportsFormat("openai") {
		t.Fatalf("optional declarations blocked conversion or enabled replay: %s %s", p.conversionParam, p.conversionReason)
	}
	up, _ := format.GetConverter("openai")
	raw, err := p.requestBody(models.ChatCandidate{Format: "openai"}, up)
	var chat struct {
		Tools []struct {
			Function struct {
				Name       string
				Parameters json.RawMessage
			}
		}
		Choice   string `json:"tool_choice"`
		Parallel *bool  `json:"parallel_tool_calls"`
	}
	if err != nil || json.Unmarshal(raw, &chat) != nil || len(chat.Tools) != 7 || chat.Tools[0].Function.Name != "web_search" || chat.Tools[1].Function.Name != "apply_patch" || !strings.Contains(string(chat.Tools[1].Function.Parameters), `"input"`) || chat.Choice != "auto" || chat.Parallel == nil || *chat.Parallel {
		t.Fatalf("invalid Chat tools or controls: %s (%v)", raw, err)
	}
	native, ok := p.selectFormat(models.ChatCandidate{Formats: public.ChatFormats{"openai", "responses"}})
	if !ok || native.Format != "responses" || len(p.canonical.Tools) != 10 || !strings.Contains(string(p.raw), tools) {
		t.Fatalf("lost native declarations: %s", p.raw)
	}
}

func TestChatPlanNoToolDeclarations(t *testing.T) {
	const responses = `{"model":"M","input":"hello",`
	const messages = `{"model":"M","messages":[{"role":"user","content":"hello"}],"max_tokens":32,`
	for from, prefix := range map[string]string{"openai": messages, "responses": responses, "anthropic": messages} {
		controls := []string{`"tool_choice":"auto","parallel_tool_calls":true`, `"tool_choice":"none","parallel_tool_calls":false`, `"parallel_tool_calls":true`}
		if from == "anthropic" {
			controls = []string{`"tool_choice":{"type":"auto","disable_parallel_tool_use":true}`, `"tool_choice":{"type":"none"}`}
		}
		for _, to := range []string{"openai", "responses", "anthropic"} {
			for _, tools := range []string{"", `"tools":null,`, `"tools":[ ],`} {
				for _, control := range controls {
					got := translatedRequest(t, from, to, prefix+tools+control+`}`)
					if got["tool_choice"] != nil || got["parallel_tool_calls"] != nil {
						t.Errorf("%s -> %s: unexpected tool controls without tools: %s", from, to, got)
					}
				}
			}
		}
	}
}

func TestChatPlanInvalidForcedChoice(t *testing.T) {
	const messages = `{"model":"M","messages":[{"role":"user","content":"hello"}],"max_tokens":32,`
	const responses = `{"model":"M","input":"hello",`
	for _, tc := range []struct{ from, body string }{
		{"openai", messages + `"tool_choice":"required"}`},
		{"openai", messages + `"tools":[{"type":"function","function":{"name":"lookup"}}],"tool_choice":{"type":"function","function":{"name":"private"}}}`},
		{"responses", responses + `"tools":[],"tool_choice":"required"}`},
		{"responses", responses + `"tools":null,"tool_choice":{"type":"function","name":"private"}}`},
		{"responses", responses + `"tools":[{"type":"function","name":"lookup"}],"tool_choice":{"type":"custom","name":"lookup"}}`},
		{"responses", responses + `"tools":[{"type":"custom","name":"lookup"}],"tool_choice":{"type":"function","name":"lookup"}}`},
		{"responses", responses + `"tools":[{"type":"web_search"},{"type":"function","name":"lookup"}],"tool_choice":{"type":"function","name":"private"}}`},
		{"anthropic", messages + `"tools":null,"tool_choice":{"type":"any"}}`},
		{"anthropic", messages + `"tools":[{"name":"lookup"}],"tool_choice":{"type":"tool","name":"private"}}`},
		{"anthropic", messages + `"tools":[{"name":"lookup"}],"tool_choice":{"type":"tool"}}`},
	} {
		p := textPlan(t, tc.from, tc.body)
		if err := p.prepare(); err != errChatConversion || p.conversionParam != "tool_choice" || p.conversionReason == "" || strings.Contains(p.conversionReason, "private") {
			t.Errorf("%s: expected safe local tool_choice error before routing, got %v (%s: %s)", tc.body, err, p.conversionParam, p.conversionReason)
		}
	}
}

func TestChatPlanNativeToolExtensions(t *testing.T) {
	for _, tc := range []struct{ from, body, choice string }{
		{"openai", `{"model":"M","messages":[{"role":"user","content":"hello"}]`, `{"type":"vendor","mode":"preferred"}`},
		{"responses", `{"model":"M","input":"hello","tools":[{"type":"web_search"}]`, `{"type":"web_search"}`},
		{"responses", `{"model":"M","input":"hello","prompt":{"id":"template"}`, `{"type":"function","name":"lookup"}`},
		{"anthropic", `{"model":"M","messages":[{"role":"user","content":"hello"}],"max_tokens":32,"tools":[{"type":"web_search_20250305","name":"web_search"}]`, `{"type":"tool","name":"web_search"}`},
	} {
		got := translatedRequest(t, tc.from, tc.from, tc.body+`,"tool_choice":`+tc.choice+`}`)
		if string(got["tool_choice"]) != tc.choice {
			t.Errorf("lost native choice %s: %s", tc.choice, got)
		}
	}
}

func TestChatPlanAnthropicThinkingConflicts(t *testing.T) {
	const chat = `{"model":"M","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"medium",`
	const responses = `{"model":"M","input":"hello","reasoning":{"effort":"low"},`
	for _, tc := range []struct{ source, other, body, param string }{
		{"openai", "responses", chat + `"temperature":0}`, "temperature"},
		{"openai", "responses", chat + `"max_tokens":512,"top_p":0.9499999999}`, "top_p"},
		{"openai", "responses", chat + `"tools":[{"type":"function","function":{"name":"lookup"}}],"tool_choice":"required"}`, "tool_choice"},
		{"responses", "openai", responses + `"tools":[{"type":"web_search"},{"type":"function","name":"lookup"}],"tool_choice":{"type":"function","name":"lookup"}}`, "tool_choice"},
		{"responses", "openai", responses + `"temperature":0.7,"top_p":0.5}`, "temperature"},
		{"responses", "openai", responses + `"top_p":1.1}`, "top_p"},
	} {
		p := preparedTextPlan(t, tc.source, tc.body)
		if p.supports(models.ChatCandidate{Format: "anthropic"}) || p.conversionParam != tc.param || p.conversionReason == "" {
			t.Errorf("expected Messages %s conflict: %s (%s: %s)", tc.param, tc.body, p.conversionParam, p.conversionReason)
		}
		c, ok := p.selectFormat(models.ChatCandidate{Formats: public.ChatFormats{"anthropic", tc.other}})
		if !ok || c.Format != tc.other || !p.supportsFormat(tc.source) {
			t.Errorf("conflict blocked compatible protocols for %s", tc.body)
		}
	}
	for _, tc := range []struct{ field, value, want string }{
		{"temperature", "1.0", "1.0"}, {"top_p", "0.95", "0.95"}, {"top_p", "1", "1"}, {"temperature", "null", ""},
	} {
		got := translatedRequest(t, "openai", "anthropic", chat+`"`+tc.field+`":`+tc.value+`}`)
		if got["thinking"] == nil || string(got[tc.field]) != tc.want {
			t.Errorf("lost compatible sampling %s=%s: %s", tc.field, tc.value, got)
		}
	}
	got := translatedRequest(t, "responses", "anthropic", `{"model":"M","input":"hello","reasoning":{"effort":"none"},"temperature":0,"tools":[{"type":"function","name":"lookup"}],"tool_choice":"required"}`)
	if string(got["temperature"]) != "0" || string(got["thinking"]) != `{"type":"disabled"}` || string(got["tool_choice"]) != `{"type":"any"}` {
		t.Fatalf("disabled thinking lost explicit constraints: %s", got)
	}
}

func TestChatPlanResponsesFilteredToolChoice(t *testing.T) {
	const prefix = `{"model":"M","input":"hi","tools":[{"type":"web_search_preview"}`
	for _, choice := range []string{"", `,"tool_choice":"auto"`, `,"tool_choice":"none"`} {
		got := translatedRequest(t, "responses", "openai", prefix+`]`+choice+`,"parallel_tool_calls":true}`)
		if got["tools"] != nil || got["tool_choice"] != nil || got["parallel_tool_calls"] != nil {
			t.Fatalf("dangling tool controls: %s", got)
		}
	}
	msg := translatedRequest(t, "responses", "anthropic", prefix+`,{"type":"custom","name":"edit"}],"tool_choice":{"type":"custom","name":"edit"}}`)
	if strings.Contains(string(msg["tools"]), "web_search_preview") || !strings.Contains(string(msg["tools"]), `"name":"edit"`) || !strings.Contains(string(msg["tool_choice"]), `"name":"edit"`) {
		t.Fatalf("lost selected custom tool in Messages: %s", msg)
	}
	for _, choice := range []string{`"required"`, `{"type":"function","name":"lookup"}`} {
		got := translatedRequest(t, "responses", "openai", prefix+`,{"type":"function","name":"lookup"}],"tool_choice":`+choice+`}`)
		if !strings.Contains(string(got["tools"]), `"lookup"`) || strings.Contains(string(got["tools"]), "web_search_preview") || got["tool_choice"] == nil {
			t.Fatalf("lost forced function: %s", got)
		}
	}
}

func TestChatPlanResponsesConversionError(t *testing.T) {
	for _, tc := range []struct{ fields, param string }{
		{`"previous_response_id":"private","input":"next"`, "previous_response_id"},
		{`"input":[{"type":"item_reference","id":"private"}]`, "input[0].id"},
		{`"input":[{"role":"system","content":"rules"},{"type":"reasoning","encrypted_content":"private"}]`, "input[1].encrypted_content"},
		{`"input":"next","tools":[{"type":"private","name":"private"}]`, "tools[0].type"},
		{`"input":"next","tools":[{"type":"web_search"}],"tool_choice":"required"`, "tool_choice"},
		{`"input":"next","tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}`, "tool_choice"},
		{`"input":"next","tools":[{"type":"namespace","name":"private","tools":[{"type":"function","name":"lookup"}]},{"type":"function","name":"lookup"}],"tool_choice":{"type":"function","name":"lookup","namespace":"private"}`, "tool_choice"},
	} {
		p := preparedTextPlan(t, "responses", `{"model":"M",`+tc.fields+`}`)
		if p.supportsFormat("openai") || !p.supportsFormat("responses") {
			t.Fatalf("unexpected conversion of %s", tc.param)
		}
		c, w := newDirectGin()
		p.writeConversionError(c)
		var reply struct {
			Error struct{ Param, Message, Code string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != 400 || reply.Error.Code != "invalid_request_error" || reply.Error.Param != tc.param || !strings.Contains(reply.Error.Message, tc.param) || strings.Contains(w.Body.String(), "private") {
			t.Errorf("expected safe diagnostic for %s, got %s", tc.param, w.Body)
		}
	}
}

func TestChatPlanResponsesReasoningBoundaries(t *testing.T) {
	const summary = `{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]}`
	const search = `{"type":"web_search_call","id":"s","action":{"query":"go"},"output":"found"}`
	const call = `{"type":"function_call","name":"lookup","call_id":"f","arguments":"{}"}`
	const output = `{"type":"function_call_output","call_id":"f","output":"done"}`
	const prefix = `{"model":"M","input":[{"role":"user","content":"start"},`
	p := preparedTextPlan(t, "responses", prefix+search+`,`+summary+`,`+call+`,`+output+`]}`)
	if !p.translate || len(p.canonical.Messages) != 5 || p.canonical.Messages[3].Content[0].Text != "plan" {
		t.Fatalf("merged two independent tool turns: %+v", p.canonical.Messages)
	}
	for _, items := range []string{summary + `,{"role":"user","content":"next"}`, call + `,` + summary + `,` + output} {
		p := preparedTextPlan(t, "responses", prefix+items+`,{"role":"assistant","content":"reply"}]}`)
		if p.translate || !p.supportsFormat("responses") {
			t.Errorf("reasoning moved across a role boundary: %s", items)
		}
	}
}

func TestChatPlanResponsesReasoningState(t *testing.T) {
	const summary = `"summary":[{"type":"summary_text","text":"plan"}]`
	for _, tc := range []struct {
		item           string
		chat           bool
		encryptedParam string
	}{
		{`{"type":"reasoning","id":"rs","summary":[]}`, false, ""},
		{`{"type":"reasoning","id":"rs"}`, false, ""},
		{`{"type":"reasoning","encrypted_content":"opaque",` + summary + `}`, true, "input[1].encrypted_content"},
		{`{"type":"reasoning","encrypted_content":"opaque","summary":[]}`, true, "input[1].encrypted_content"},
		{`{"type":"reasoning","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"  "}]}`, true, "input[1].encrypted_content"},
		{`{"type":"reasoning","content":[{"type":"vendor_state"}],` + summary + `}`, false, ""},
		{`{"role":"assistant","content":[{"type":"reasoning","encrypted_content":"opaque",` + summary + `}]}`, true, "input[1].content[0].encrypted_content"},
		{`{"role":"assistant","content":[{"type":"reasoning","encrypted_content":"opaque","summary":[]}]}`, true, "input[1].content[0].encrypted_content"},
		{`{"type":"reasoning","summary":[{"type":"summary_text","text":"plan","encrypted_content":"opaque"}]}`, true, "input[1].summary[0].encrypted_content"},
		{`{"type":"reasoning","id":"rs","encrypted_content":null,` + summary + `}`, true, ""},
		{`{"type":"reasoning","encrypted_content":"",` + summary + `}`, true, ""},
		{`{"type":"reasoning","id":"rs","encrypted_content":"","summary":[]}`, false, ""},
	} {
		body := `{"model":"M","input":[{"role":"user","content":"hi"},` + tc.item + `,{"role":"assistant","content":"reply"}]}`
		p := preparedTextPlan(t, "responses", body)
		portable := tc.chat && tc.encryptedParam == ""
		if p.canonical.EncryptedReasoningParam != tc.encryptedParam || p.replay != portable || p.supportsFormat("openai") != tc.chat || p.supportsFormat("anthropic") != portable || !p.supportsFormat("responses") {
			t.Errorf("reasoning %s: encrypted=%q replay=%t translate=%t", tc.item, p.canonical.EncryptedReasoningParam, p.replay, p.translate)
		}
		if !strings.Contains(string(p.raw), tc.item) {
			t.Errorf("lost native item %s: %s", tc.item, p.raw)
		}
	}
}

func TestChatPlanEncryptedHistoryBody(t *testing.T) {
	const body = `{"model":"M","stream":true,"store":false,"include":["reasoning.encrypted_content"],
		"tools":[{"type":"web_search"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"input":[
		{"role":"developer","content":"rules"},{"role":"user","content":"start"},
		{"type":"reasoning","encrypted_content":"opaque-1","summary":[{"type":"summary_text","text":"plan"}]},
		{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"},
		{"type":"function_call","name":"lookup","call_id":"b","arguments":"{}"},
		{"type":"function_call_output","call_id":"b","output":[{"type":"input_image","image_url":"data:image/png;base64,QUJD"}]},
		{"type":"function_call_output","call_id":"a","output":"found"},
		{"type":"reasoning","encrypted_content":"opaque-2","summary":[]},
		{"role":"assistant","content":"answer"},{"role":"user","content":"continue"}]}`
	p := preparedTextPlan(t, "responses", body)
	chat, ok := p.selectFormat(models.ChatCandidate{Node: &models.Client{}, Model: &public.Model{Engine: "openai"}, Formats: public.ChatFormats{"anthropic", "openai"}})
	if !ok || chat.Format != "openai" || p.replay {
		t.Fatalf("expected non-replayable Chat fallback: %s: %s", p.conversionParam, p.conversionReason)
	}
	up, _ := format.GetConverter(chat.Format)
	raw, err := p.requestBody(chat, up)
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]json.RawMessage
	if json.Unmarshal(raw, &sent) != nil || strings.Contains(string(raw), "encrypted_content") || strings.Contains(string(raw), "opaque-") || strings.Contains(string(raw), "QUJD") || strings.Contains(string(raw), "web_search") {
		t.Fatal("invalid Chat envelope or private/unsupported data forwarded")
	}
	nodeBody := sent["raw_body"]
	delete(sent, "raw_body")
	if want, err := json.Marshal(sent); err != nil || string(nodeBody) != string(want) {
		t.Fatal("Personal raw_body must contain exactly the converted Chat request")
	}
	var tools []struct{ Function struct{ Name string } }
	if json.Unmarshal(sent["tools"], &tools) != nil || len(tools) != 1 || tools[0].Function.Name != "lookup" {
		t.Fatalf("lost callable tool: %s", sent["tools"])
	}
	var messages []struct {
		Role     string
		Content  json.RawMessage
		Thinking string                `json:"reasoning_content"`
		Calls    []struct{ ID string } `json:"tool_calls"`
		ID       string                `json:"tool_call_id"`
	}
	if json.Unmarshal(sent["messages"], &messages) != nil || len(messages) != 7 {
		t.Fatalf("unexpected Chat turns: %s", sent["messages"])
	}
	for i, want := range []struct{ role, text, thinking string }{
		{"system", "rules", ""}, {"user", "start", ""}, {"assistant", "", "plan"},
		{"tool", "[image omitted: Chat tool results are text-only]", ""}, {"tool", "found", ""},
		{"assistant", "answer", ""}, {"user", "continue", ""},
	} {
		m := messages[i]
		if m.Role != want.role || !strings.Contains(string(m.Content), `"`+want.text+`"`) || m.Thinking != want.thinking {
			t.Fatalf("changed visible history at turn %d: %s", i, sent["messages"])
		}
	}
	if calls := messages[2].Calls; len(calls) != 2 || calls[0].ID != "a" || calls[1].ID != "b" || messages[3].ID != "b" || messages[4].ID != "a" {
		t.Fatal("lost parallel call/result associations")
	}
	if !strings.Contains(string(p.raw), "opaque-1") || !strings.Contains(string(p.raw), "opaque-2") || !strings.Contains(string(p.raw), "web_search") {
		t.Fatal("conversion mutated native Responses history")
	}
}

func TestChatPlanEncryptedHistoryToolIDs(t *testing.T) {
	const body = `{"model":"M","input":[{"role":"user","content":"start"},
		{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"first"},
		{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"},
		{"type":"function_call_output","id":"fco_2","output":"second"},
		{"type":"function_call","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","output":"third"},
		{"role":"assistant","tool_calls":[{"id":"b","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","content":"fourth"},
		{"type":"reasoning","encrypted_content":"opaque","summary":[]},{"role":"user","content":"next"}]}`
	raw := translatedRequest(t, "responses", "openai", body)["messages"]
	var turns []struct {
		Calls []struct{ ID string } `json:"tool_calls"`
		ID    string                `json:"tool_call_id"`
	}
	if json.Unmarshal(raw, &turns) != nil || len(turns) != 10 {
		t.Fatalf("lost turns: %s", raw)
	}
	for i, want := range []string{"a", "a", "", "b"} {
		calls, id := turns[2*i+1].Calls, turns[2*i+2].ID
		if len(calls) != 1 || id == "" || calls[0].ID != id || want != "" && id != want {
			t.Fatalf("mismatched tool result in turn %d: %s", i, raw)
		}
	}
}

func TestChatPlanResponsesToolTurnRepair(t *testing.T) {
	const encrypted = `{"type":"reasoning","encrypted_content":"opaque","summary":[]}`
	const a = `{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"}`
	const b = `{"type":"function_call","name":"lookup","call_id":"b","arguments":"{}"}`
	const resultA = `{"type":"function_call_output","call_id":"a","output":"first"}`
	const missing = `{"type":"function_call_output","id":"fco_1","output":"second"}`
	const user = `{"role":"user","content":"wait"}`
	const next = `{"role":"user","content":"next"}`
	for _, tc := range []struct {
		name, items string
		want        []string
	}{
		{"late-encryption", a + `,` + b + `,` + missing + `,` + resultA + `,` + encrypted, []string{"b:second", "a:first"}},
		{"interrupted", encrypted + `,` + a + `,` + b + `,` + user + `,` + missing + `,` + next + `,` + resultA, []string{"b:second", "a:first", "user:wait", "user:next"}},
		{"explicit", a + `,` + user + `,` + resultA, []string{"a:first", "user:wait"}},
		{"item-id", encrypted + `,` + a + `,` + b + `,` + missing + `,{"type":"function_call_output","id":"b","output":"first"}`, []string{"a:second", "b:first"}},
		{"embedded", encrypted + `,` + a + `,` + user + `,{"role":"tool","content":"second"}`, []string{"a:second", "user:wait"}},
		{"plain-reserve-last", a + `,` + b + `,` + missing + `,{"type":"function_call_output","call_id":"b","output":"first"}`, []string{"a:second", "b:first"}},
		{"inline-custom", encrypted + `,` + a + `,{"type":"custom_tool_call","call_id":"c","name":"edit","input":"literal","output":"edited"},` + user + `,` + missing, []string{"c:edited", "a:second", "user:wait"}},
		{"reserve-search", encrypted + `,` + b + `,{"type":"web_search_call","id":"a"},` + missing + `,` + resultA + `,` + next, []string{"b:second", "a:first", "user:next"}},
		{"media", a + `,` + b + `,{"type":"function_call_output","output":[{"type":"input_image","image_url":"img"}]},` + user + `,` + resultA, []string{"b:[image omitted: Chat tool results are text-only]", "a:first", "user:wait"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"M","input":[` + tc.items + `]}`
			p := preparedTextPlan(t, "responses", body)
			if !p.supportsFormat("openai") || p.encryptedHistory() && (p.replay || p.supportsFormat("anthropic")) {
				t.Fatalf("unexpected Chat eligibility: %s: %s", p.conversionParam, p.conversionReason)
			}
			up, _ := format.GetConverter("openai")
			raw, err := p.requestBody(models.ChatCandidate{Format: "openai"}, up)
			var req struct {
				Messages []struct {
					Role    string
					ID      string `json:"tool_call_id"`
					Content json.RawMessage
				}
			}
			if err != nil || json.Unmarshal(raw, &req) != nil || len(req.Messages) != 1+len(tc.want) || req.Messages[0].Role != "assistant" || strings.Contains(string(raw), "opaque") {
				t.Fatalf("unexpected Chat body: %s (%v)", raw, err)
			}
			for i, want := range tc.want {
				m := req.Messages[i+1]
				id, text, _ := strings.Cut(want, ":")
				if id == "user" {
					if m.Role != "user" || !strings.Contains(string(m.Content), `"`+text+`"`) {
						t.Fatalf("lost user message %d: %s", i, raw)
					}
				} else if m.Role != "tool" || m.ID != id || string(m.Content) != `"`+text+`"` || p.canonical.Messages[i+1].Content[0].ID != id {
					t.Fatalf("expected %s at %d: %s", want, i, raw)
				}
			}
			var original struct{ Input json.RawMessage }
			native, err := p.requestBody(models.ChatCandidate{Format: "responses"}, nil)
			if err != nil || json.Unmarshal(native, &original) != nil || string(original.Input) != `[`+tc.items+`]` {
				t.Fatalf("changed native history: %s (%v)", native, err)
			}
		})
	}
}

func TestChatPlanResponsesToolTurnBoundaries(t *testing.T) {
	const a = `{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"}`
	const b = `{"type":"function_call","name":"lookup","call_id":"b","arguments":"{}"}`
	const resultA = `{"type":"function_call_output","call_id":"a","output":"first"}`
	const missing = `{"type":"function_call_output","output":"unknown"}`
	const wait = `{"role":"user","content":"wait"}`
	for _, items := range []string{
		a + `,` + b + `,` + wait + `,` + missing + `,` + missing,
		a + `,` + b + `,` + wait + `,` + resultA,
		a + `,` + b + `,` + wait + `,` + resultA + `,` + resultA,
		a + `,` + b + `,` + wait + `,` + resultA + `,{"type":"function_call_output","id":"a","output":"duplicate"}`,
		a + `,` + b + `,` + wait + `,{"type":"function_call_output","id":"a","output":"duplicate"},` + resultA,
		a + `,{"type":"custom_tool_call","name":"edit","call_id":"a","input":"x"},` + wait + `,` + resultA,
		a + `,` + b + `,` + wait + `,{"role":"assistant","content":"new turn"},` + resultA,
	} {
		p := preparedTextPlan(t, "responses", `{"model":"M","input":[`+items+`]}`)
		if p.translate || !p.supportsFormat("responses") || p.canonical.Messages[1].Role != "user" {
			t.Errorf("ambiguous or incomplete turn was translated or reordered: %s", items)
		}
	}

	for _, items := range []string{a + `,` + b + `,` + resultA, a + `,` + b + `,` + resultA + `,` + wait} {
		p := preparedTextPlan(t, "responses", `{"model":"M","input":[`+items+`]}`)
		if p.translate || !p.supportsFormat("responses") {
			t.Errorf("partial parallel results should stay native: %s", items)
		}
	}

	// An output's item ID coincides with an earlier turn's call, not the current one.
	for _, items := range []string{
		a + `,` + wait + `,` + resultA + `,` + b + `,{"type":"function_call_output","id":"a","output":"second"}`,
		`{"type":"web_search_call","id":"a","output":"found"},` + wait + `,{"type":"custom_tool_call","name":"edit","call_id":"b","input":"x"},{"type":"custom_tool_call_output","id":"a","output":"second"}`,
	} {
		p := preparedTextPlan(t, "responses", `{"model":"M","input":[`+items+`]}`)
		m := p.canonical.Messages
		if !p.supportsFormat("openai") || len(m) != 5 || m[1].ToolCallID != "a" || m[2].Role != "user" || m[4].ToolCallID != "b" || m[4].Content[0].ID != "b" {
			t.Fatalf("cross-turn ID leak: %+v", m)
		}
	}
}

func TestChatPlanEncryptedHistoryRestrictions(t *testing.T) {
	const encrypted = `{"type":"reasoning","encrypted_content":"opaque","summary":[]}`
	const call = `{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"}`
	const result = `{"type":"function_call_output","call_id":"a","output":"ok"}`
	const user = `{"role":"user","content":"next"}`
	for _, tc := range []struct{ items, extra string }{
		{encrypted, ""},
		{encrypted + `,` + user, `,"previous_response_id":"prev"`},
		{encrypted + `,` + user, `,"conversation":"conv"`},
		{encrypted + `,` + user, `,"store":true`},
		{encrypted + `,` + user, `,"mcp_servers":[{"name":"tools"}]`},
		{encrypted + `,` + user, `,"tools":[{"type":"web_search"}],"tool_choice":"required"`},
		{`{"type":"item_reference","id":"ref"},` + encrypted + `,` + user, ""},
		{encrypted + `,{"type":"reasoning","id":"rs"},` + user, ""},
		{encrypted + `,{"type":"reasoning","encrypted_content":"other","content":[{"type":"vendor_state"}]},` + user, ""},
		{encrypted + `,{"type":"mcp_call","id":"m"},` + user, ""},
		{encrypted + `,{"type":"web_search_call","id":"s"},` + user, ""},
		{encrypted + `,{"type":"web_search_call","id":"s"},{"role":"tool","content":"guess"},` + user, ""},
		{encrypted + `,{"type":"function_call","name":"lookup","call_id":" "},{"type":"function_call_output","call_id":" ","output":"ok"},` + user, ""},
		{encrypted + `,` + result + `,` + user, ""},
		{encrypted + `,` + call + `,{"role":"developer","content":"rules"},` + result, ""},
		{encrypted + `,` + call + `,{"role":"system","content":"rules"},` + result, ""},
		{encrypted + `,` + call + `,{"role":"assistant","content":"reply"},` + result, ""},
		{encrypted + `,` + call + `,` + user + `,` + call + `,` + result + `,` + result, ""},
		{encrypted + `,` + call + `,` + user + `,{"type":"function_call_output","call_id":"other","output":"wrong"}`, ""},
		{encrypted + `,` + call + `,` + result + `,` + result, ""},
		{`{"type":"custom_tool_call","call_id":"a","name":"edit","input":"first"},{"type":"custom_tool_call","call_id":"a","name":"edit","input":"second"},{"type":"custom_tool_call_output","call_id":"a","output":"ok"},` + encrypted + `,` + user, ""},
		{encrypted + `,` + call + `,{"type":"custom_tool_call","call_id":"a","name":"edit","input":"x","output":"ok"},` + user, ""},
		{encrypted + `,` + call + `,{"type":"function_call_output","call_id":"a"},` + user, ""},
		{encrypted + `,` + user + `,` + call, ""},
		{call + `,{"type":"function_call","name":"lookup","call_id":"b"},{"type":"function_call_output","output":"ambiguous"},` + user + `,{"type":"function_call_output","output":"also ambiguous"},` + encrypted, ""},
	} {
		p := preparedTextPlan(t, "responses", `{"model":"M","input":[`+tc.items+`]`+tc.extra+`}`)
		if p.replay || p.supportsFormat("openai") || p.supportsFormat("anthropic") || !p.supportsFormat("responses") {
			t.Errorf("expected native only: %s %s", tc.items, tc.extra)
		}
	}
}

func TestChatPlanDoesNotReplayHostedAnthropicTools(t *testing.T) {
	const body = `{"model":"M","max_tokens":32,"messages":[{"role":"user","content":"search"}],"tools":[{"type":"web_search_20250305","name":"web_search","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}]}`
	conv, err := format.GetConverter(public.FormatAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := conv.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(canonical.Tools) != 1 || canonical.Tools[0].Type != "function" {
		t.Fatalf("test requires Anthropic parser's normalized tool type: %+v", canonical.Tools)
	}
	plan := chatPlan{raw: json.RawMessage(body), canonical: canonical, userFormat: public.FormatAnthropic}
	if err := plan.prepare(); err != nil {
		t.Fatal(err)
	}
	if plan.replay {
		t.Fatal("hosted tool request is replayable after an uncertain dispatch")
	}
	if plan.translate {
		t.Fatal("hosted tool request is eligible for cross-protocol translation")
	}
}

func TestChatPlanAllowsStatelessAnthropicFunctionToolReplay(t *testing.T) {
	const body = `{"model":"M","max_tokens":32,"messages":[{"role":"user","content":"search"}],"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}]}`
	conv, err := format.GetConverter(public.FormatAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := conv.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	plan := chatPlan{raw: json.RawMessage(body), canonical: canonical, userFormat: public.FormatAnthropic}
	if err := plan.prepare(); err != nil {
		t.Fatal(err)
	}
	if !plan.replay || !plan.supportsFormat(public.FormatOpenAI) || !plan.supportsFormat(public.FormatResponses) {
		t.Fatal("stateless caller-executed function tools should allow replay and translation")
	}
}
