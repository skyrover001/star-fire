package public

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestChatFormatsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		legacy        string
		formats, want []string
	}{
		{"", nil, []string{"openai"}},
		{" Responses ", []string{}, []string{"responses"}},
		{"openai", []string{" ANTHROPIC ", "responses", "Anthropic"}, []string{"anthropic", "responses"}},
		{"unknown", nil, nil},
		{"openai", []string{"unknown", "openai"}, nil},
		{"openai", []string{"responses", "bad"}, nil},
		{"", []string{"openai", "", "anthropic"}, nil},
	} {
		got, err := NormalizeChatFormats(tc.legacy, tc.formats)
		if (err != nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
			t.Errorf("legacy=%q formats=%q: got %q, %v; want %q", tc.legacy, tc.formats, got, err, tc.want)
		}
	}
}

func TestChatFormatsSnapshot(t *testing.T) {
	for _, tc := range []struct {
		advertised ChatFormats
		legacy     string
		want       ChatFormats
	}{
		{ChatFormats{}, "", ChatFormats{"openai"}},
		{ChatFormats{}, "bad", ChatFormats{}},
		{ChatFormats{}, " Anthropic ", ChatFormats{"anthropic"}},
		{ChatFormats{"bad", "responses", "bad"}, "openai", ChatFormats{"responses"}},
		{ChatFormats{"responses", "", " ANTHROPIC "}, "openai", ChatFormats{"responses", "anthropic"}},
		{ChatFormats{"openai", "OPENAI", "responses"}, "", ChatFormats{"openai", "responses"}},
	} {
		if got := tc.advertised.WithDefault(tc.legacy); got != tc.want {
			t.Errorf("%q with legacy %q: got %q, want %q", tc.advertised, tc.legacy, got, tc.want)
		}
	}
	var formats ChatFormats
	if err := json.Unmarshal([]byte(`[" Responses ","openai","responses","anthropic"]`), &formats); err != nil {
		t.Fatal(err)
	}
	if data, err := json.Marshal(formats); err != nil || string(data) != `["responses","openai","anthropic"]` {
		t.Fatalf("round trip: %s, %v", data, err)
	}
	if err := json.Unmarshal([]byte(`["openai","unknown"]`), &formats); err == nil {
		t.Fatal("accepted an unsupported wire format")
	}
	if err := json.Unmarshal([]byte(`[]`), &formats); err != nil || formats.WithDefault("anthropic") != (ChatFormats{"anthropic"}) {
		t.Fatalf("empty wire list should fall back to legacy: %q, %v", formats, err)
	}
}
