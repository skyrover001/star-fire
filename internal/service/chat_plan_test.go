package service

import (
	"encoding/json"
	"testing"

	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

func preparedTextPlan(t *testing.T, protocol, body string) chatPlan {
	t.Helper()
	conv, err := format.GetConverter(protocol)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := conv.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	p := chatPlan{raw: json.RawMessage(body), canonical: canonical, userFormat: protocol}
	if err := p.prepare(); err != nil {
		t.Fatal(err)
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

func TestChatPlanLossyRequestsStayNative(t *testing.T) {
	for _, body := range []string{
		`{"model":"M","max_tokens":10,"max_completion_tokens":20,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"M","messages":[{"role":"user","content":"hi"},{"role":"system","content":"later"}]}`,
		`{"model":"M","messages":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
	} {
		p := preparedTextPlan(t, public.FormatOpenAI, body)
		if !p.supports(models.ChatCandidate{Format: public.FormatOpenAI}) || p.supports(models.ChatCandidate{Format: public.FormatAnthropic}) || p.supports(models.ChatCandidate{Format: public.FormatResponses}) {
			t.Errorf("expected native only for %s", body)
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
	if !plan.replay {
		t.Fatal("stateless caller-executed function tools should remain replayable")
	}
}
