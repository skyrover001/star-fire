package main

import (
	"star-fire/pkg/public"
	"testing"
)

func TestParseDirectModels(t *testing.T) {
	models, err := parseDirectModels("Old,Priced:2:8:0.2,New:3:15:0.3: OpenAI-Chat |openai-responses|openai,Other:1:2:0:anthropic")
	if err != nil || len(models) != 4 {
		t.Fatalf("models: %+v, %v", models, err)
	}
	if models[0].UpstreamFormat != "" || models[1].UpstreamFormats != (public.ChatFormats{}) || models[1].CIPPM != 0.2 || models[2].UpstreamFormats != (public.ChatFormats{"openai", "responses"}) || models[3].UpstreamFormat != "anthropic" {
		t.Fatalf("incorrect inheritance or protocol override: %+v / %+v / %+v / %+v", *models[0], *models[1], *models[2], *models[3])
	}
	for _, bad := range []string{"M:1:2:3:", "M:1:2:3:openai||responses", "M:1:2:3:unknown", "M:1:2:3:openai:responses", "M:1:2:3:openai,M:1:2:3:anthropic"} {
		if _, err := parseDirectModels(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
