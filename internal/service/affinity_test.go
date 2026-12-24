package service

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/sashabaranov/go-openai"
	configs "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service/format"
	"star-fire/pkg/public"
)

func TestUnifiedAffinityRateEvidence(t *testing.T) {
	store := models.NewMemoryAffinityStore(time.Hour, time.Minute, 100)
	t.Cleanup(store.Close)
	a := models.ChatCandidate{Key: "direct:A", BackendID: "direct:A", Direct: &models.DirectBackend{}}
	store.ConfirmSupply("k", models.AffinityEntry{}, a.AffinityTarget(), false, false, 0)
	p := &chatPlan{affinityKey: "k", selection: models.ChatSelection{Model: "M", UnifiedAffinity: true, AffinityID: a.BackendID, AffinityDirect: true}}
	p.observed, _ = store.Get("k")
	s := &models.Server{Affinity: store}
	r := chatRetry{server: s, plan: p}
	now := time.Now()
	rate := classifyChatError(public.HTTPErrorInfo(429, nil, nil), "deepseek", now)
	r.affinityFailure(a, rate, now) // no verified rate scope
	a.Binding = configs.ChatSupplyBinding{Provider: "deepseek", Domain: "test", Rate: "bucket"}
	weak := rate
	weak.requestOnly = true
	r.affinityFailure(a, weak, now)
	r.affinityFailure(a, transient("upstream_unavailable"), now)
	if got, _ := store.Peek("k"); got.RateLimitFailures != 0 || r.replaceAffinity {
		t.Fatalf("weak evidence advanced migration: %+v", got)
	}
	r.affinityFailure(a, rate, now)
	if got, _ := store.Peek("k"); got != p.observed || got.RateLimitFailures != 1 {
		t.Fatalf("failure snapshot must include the lease and the first 429: request=%+v store=%+v", p.observed, got)
	}
	r.affinityFailure(a, rate, now.Add(time.Second))
	if got, _ := store.Peek("k"); got.RateLimitFailures != 1 || r.replaceAffinity {
		t.Fatalf("same-request retry counted as another turn: %+v", got)
	}
}

func TestUnifiedAffinityCacheRead(t *testing.T) {
	conv := &format.AnthropicConverter{}
	const msg = `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":1}}`
	resp, err := conv.ParseUpstreamResponse([]byte(msg))
	if err != nil {
		t.Fatal(err)
	}
	acc := conv.NewStreamAccumulator()
	if _, err = acc.Feed([]byte(`{"type":"message_start","message":` + msg + `}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = acc.Feed([]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)); err != nil {
		t.Fatal(err)
	}
	done, err := acc.Feed([]byte(`{"type":"message_stop"}`))
	if err != nil || len(done) != 1 || done[0].Usage == nil {
		t.Fatalf("missing usage: %v", err)
	}
	for _, raw := range []*public.CanonicalUsage{&resp.Usage, done[0].Usage} {
		before := *raw
		u := normalizeChatUsage(raw, public.FormatAnthropic)
		if rate, ok := u.cacheRate(); !ok || rate != 0.6 || u.InputTokens != 100 || u.billableCache != 90 || u.CachedTokens != 60 || *raw != before {
			t.Fatalf("rate=%v normalized=%+v raw=%+v", rate, u, raw)
		}
	}
}

func TestUnifiedAffinityAnthropicInputTotals(t *testing.T) {
	conv := &format.AnthropicConverter{}
	for _, tc := range []struct {
		usage                string
		input, cached, reads int
		measured             bool
	}{
		{`{"input_tokens":100,"cache_creation_input_tokens":5,"cache_read_input_tokens":15}`, 120, 20, 15, true},
		{`{"input_tokens":0,"cache_read_input_tokens":60}`, 60, 60, 60, true},
		{`{"input_tokens":10,"cache_creation_input_tokens":30}`, 40, 30, 0, false},
		{`{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":null}`, 40, 30, 0, false},
		{`{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":0}`, 40, 30, 0, true},
	} {
		resp, err := conv.ParseUpstreamResponse([]byte(`{"usage":` + tc.usage + `}`))
		if err != nil {
			t.Fatal(err)
		}
		u := normalizeChatUsage(&resp.Usage, public.FormatAnthropic)
		rate, ok := u.cacheRate()
		if u.invalid || u.InputTokens != tc.input || u.TotalTokens != tc.input || u.billableCache != tc.cached || u.CachedTokens != tc.reads ||
			ok != tc.measured || rate != float64(tc.reads)/float64(tc.input) {
			t.Errorf("%s: normalized=%+v rate=%v measured=%v", tc.usage, u, rate, ok)
		}
	}
}

func TestUnifiedAffinityInclusiveInput(t *testing.T) {
	for _, protocol := range []string{public.FormatOpenAI, public.FormatResponses} {
		raw := public.CanonicalUsage{InputTokens: 100, OutputTokens: 1, TotalTokens: 101, CachedTokens: 60}
		u := normalizeChatUsage(&raw, protocol)
		if rate, ok := u.cacheRate(); !ok || rate != .6 || u.CanonicalUsage != raw || u.billableCache != 60 {
			t.Errorf("%s: cache reads already included in input: %+v rate=%v", protocol, u, rate)
		}
		raw.CachedTokens = 101
		if !normalizeChatUsage(&raw, protocol).invalid {
			t.Errorf("%s: accepted more reads than total input", protocol)
		}
	}
}

func TestUnifiedAffinityInvalidCacheSamples(t *testing.T) {
	for _, counts := range []map[string]int{
		{"input_tokens": 10, "cache_creation_input_tokens": 5, "cache_read_input_tokens": -1},
		{"input_tokens": 10, "cache_creation_input_tokens": math.MaxInt, "cache_read_input_tokens": 1},
		{"input_tokens": math.MaxInt, "output_tokens": 1, "cache_read_input_tokens": 0},
		{"input_tokens": 1, "cache_read_input_tokens": math.MaxInt},
	} {
		body, err := json.Marshal(map[string]any{"usage": counts})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&format.AnthropicConverter{}).ParseUpstreamResponse(body)
		if err != nil {
			t.Fatal(err)
		}
		u := normalizeChatUsage(&resp.Usage, public.FormatAnthropic)
		if _, ok := u.cacheRate(); !u.invalid || ok {
			t.Errorf("invalid counts accepted for billing or feedback: %s -> %+v", body, u)
		}
	}
	for _, u := range []public.CanonicalUsage{
		{InputTokens: -1, CachedTokens: 4, CacheCreationTokens: 2},
		{InputTokens: 10, TotalTokens: 10, CachedTokens: 4, CacheCreationTokens: -1},
		{InputTokens: 10, TotalTokens: 10, CachedTokens: 4, CacheCreationTokens: 5},
		{InputTokens: 10, TotalTokens: 9, CachedTokens: 4, OutputTokens: -1},
		{InputTokens: 10, CachedTokens: 4, TotalTokens: 3},
		{InputTokens: 10, TotalTokens: 10, CachedTokens: -1},
		{InputTokens: math.MaxInt, TotalTokens: math.MaxInt, CachedTokens: 1},
		{InputTokens: math.MaxInt - 1, OutputTokens: 1, TotalTokens: math.MaxInt, CachedTokens: 1},
	} {
		normalized := normalizeChatUsage(&u, public.FormatAnthropic)
		if rate, ok := normalized.cacheRate(); ok || !normalized.invalid {
			t.Errorf("malformed usage %+v accepted for billing or feedback: rate=%v", u, rate)
		}
	}
	conv := &format.OpenAIConverter{}
	for _, tc := range []struct {
		details string
		valid   bool
	}{
		{``, false},
		{`,"prompt_tokens_details":{}`, false},
		{`,"prompt_tokens_details":{"audio_tokens":1}`, false},
		{`,"prompt_tokens_details":{"cached_tokens":null}`, false},
		{`,"prompt_tokens_details":{"cached_tokens":0}`, true},
	} {
		usage := `{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11` + tc.details + `}`
		resp, err := conv.ParseUpstreamResponse([]byte(`{"usage":` + usage + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if rate, ok := normalizeChatUsage(&resp.Usage, public.FormatOpenAI).cacheRate(); ok != tc.valid || rate != 0 {
			t.Errorf("details=%s rate=%v valid=%v", tc.details, rate, ok)
		}
		for _, chunk := range []string{
			`{"choices":[],"usage":` + usage + `}`,
			`{"choices":[{"usage":` + usage + `}],"usage":{"prompt_tokens":10,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":9}}}`,
		} {
			event, err := conv.ParseUpstreamStreamEvent([]byte(chunk))
			if err != nil || event == nil || event.Usage == nil {
				t.Fatalf("stream usage for %s: %v", chunk, err)
			}
			if rate, ok := normalizeChatUsage(event.Usage, public.FormatOpenAI).cacheRate(); ok != tc.valid || rate != 0 {
				t.Errorf("chunk=%s rate=%v valid=%v", chunk, rate, ok)
			}
		}
	}
}

func chatPrefix(t *testing.T, req openai.ChatCompletionRequest) string {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return affinityKeyFromCanonical(preparedTextPlan(t, public.FormatOpenAI, string(body)).canonical)
}

func TestChatAffinityAcrossFormats(t *testing.T) {
	var prefix, session string
	for protocol, body := range map[string]string{
		"openai":    `{"model":"M","messages":[{"role":"system","content":"rules"},{"role":"user","content":"hello"}]}`,
		"responses": `{"model":"M","instructions":"rules","input":"hello"}`,
		"anthropic": `{"model":"M","max_tokens":32,"system":"rules","messages":[{"role":"user","content":"hello"}]}`,
	} {
		cr := preparedTextPlan(t, protocol, body).canonical
		key, unified := affinityKeyFromCanonical(cr), supplySessionKey("user", cr, "")
		if key == "" || unified == "" || prefix != "" && (key != prefix || unified != session) {
			t.Fatalf("%s changed affinity: %q %q, want %q %q", protocol, key, unified, prefix, session)
		}
		prefix, session = key, unified
	}
}

func TestAffinityKeyFromChatStableAcrossTurns(t *testing.T) {
	base := openai.ChatCompletionRequest{
		Model: "deepseek-chat",
		Messages: []openai.ChatCompletionMessage{
			{Role: "system", Content: "You are a helpful assistant."},
			{Role: "user", Content: "Explain quantum computing in simple terms."},
		},
	}
	k1 := chatPrefix(t, base)

	// 多轮对话：追加消息，前缀不变 ⇒ key 不变
	base.Messages = append(base.Messages,
		openai.ChatCompletionMessage{Role: "assistant", Content: "Quantum computing uses qubits..."},
		openai.ChatCompletionMessage{Role: "user", Content: "Give me an example."},
	)
	k2 := chatPrefix(t, base)

	if k1 == "" {
		t.Fatal("affinity key should not be empty")
	}
	if k1 != k2 {
		t.Fatalf("same conversation should map to same key, got %q vs %q", k1, k2)
	}
}

func TestAffinityKeyFromChatDiffersByPrefix(t *testing.T) {
	a := chatPrefix(t, openai.ChatCompletionRequest{
		Model: "deepseek-chat",
		Messages: []openai.ChatCompletionMessage{
			{Role: "system", Content: "You are a helpful assistant."},
			{Role: "user", Content: "Hello"},
		},
	})
	b := chatPrefix(t, openai.ChatCompletionRequest{
		Model: "deepseek-chat",
		Messages: []openai.ChatCompletionMessage{
			{Role: "system", Content: "You are a pirate."},
			{Role: "user", Content: "Hello"},
		},
	})
	if a == b {
		t.Fatalf("different system prefix should map to different keys, both %q", a)
	}
}

func TestAffinityKeyFromChatContentPrefixOnly(t *testing.T) {
	long := make([]byte, 512)
	for i := range long {
		long[i] = 'x'
	}
	req := openai.ChatCompletionRequest{
		Model: "deepseek-chat",
		Messages: []openai.ChatCompletionMessage{
			{Role: "user", Content: string(long)},
		},
	}
	k1 := chatPrefix(t, req)

	// 只改 256B 之后的内容 ⇒ key 不变（只取前缀）
	req.Messages[0].Content = string(long) + "tail-differs"
	k2 := chatPrefix(t, req)
	if k1 != k2 {
		t.Fatalf("content beyond 256B prefix should not affect key, got %q vs %q", k1, k2)
	}
}
