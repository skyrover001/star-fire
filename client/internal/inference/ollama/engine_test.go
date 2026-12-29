package ollama

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"star-fire/client/internal/config"
	"star-fire/pkg/public"
)

func TestOllamaOutputFormat(t *testing.T) {
	const schema = `{"type":"object","properties":{"id":{"enum":[9007199254740993]}}}`
	for _, tc := range []struct {
		format, want string
		invalid      bool
	}{
		{`null`, "", false},
		{`{"type":"text"}`, "", false},
		{`{"type":"json_object"}`, `"json"`, false},
		{`{"type":"json_schema","json_schema":{"name":"answer","schema":` + schema + `}}`, schema, false},
		{`{"type":"json_schema"}`, "", true},
		{`{"type":"json_schema","json_schema":{"schema":null}}`, "", true},
		{`{"type":"json_schema","json_schema":{"schema":[]}}`, "", true},
		{`{"type":"vendor"}`, "", true},
	} {
		var req public.ExtendedChatRequest
		if err := json.Unmarshal([]byte(`{"model":"M","response_format":`+tc.format+`}`), &req); err != nil {
			t.Fatal(err)
		}
		got, err := ollamaOutputFormat(req.ResponseFormat)
		if (err != nil) != tc.invalid || string(got) != tc.want {
			t.Errorf("%s: got %s, err=%v", tc.format, got, err)
		}
	}
}

func TestOllamaToolSchemaPrecision(t *testing.T) {
	const body = `{"model":"M","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}}}}}]}`
	var req public.ExtendedChatRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	tool, err := convertOpenAIToolToOllama(req.Tools[0])
	if err != nil {
		t.Fatal(err)
	}
	if got, err := json.Marshal(tool.Function.Parameters.Properties["id"].Enum); err != nil || string(got) != `[9007199254740993]` {
		t.Errorf("converted tool enum = %s, err = %v", got, err)
	}
}

func TestOllamaToolHistoryPrecision(t *testing.T) {
	const body = `{"model":"M","messages":[
		{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{\"ids\":[9007199254740993]}"}}]},
		{"role":"assistant","function_call":{"name":"lookup","arguments":"{\"ids\":[9007199254740993]}"}}
	]}`
	var req public.ExtendedChatRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	for i, msg := range convertToOllamaMessages(req.Messages) {
		if len(msg.ToolCalls) != 1 {
			t.Fatalf("lost tool call in message %d", i)
		}
		if got, err := json.Marshal(msg.ToolCalls[0].Function.Arguments); err != nil || string(got) != `{"ids":[9007199254740993]}` {
			t.Errorf("message %d: changed arguments: %s, err = %v", i, got, err)
		}
	}
}

func TestOllamaDiscoveryMatchesDispatch(t *testing.T) {
	caps := map[string]string{
		"plain": `["embedding"]`, "embed-chat": `["embedding","completion"]`, "stopped-chat": `["completion"]`,
		"bge-reranker": `null`, "old-chat": `null`, "vision-only": `["vision"]`, "embed-broken": `null`,
	}
	var unload atomic.Bool
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
		case "/api/tags":
			var models []map[string]string
			for name := range caps {
				models = append(models, map[string]string{"name": name, "digest": name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
		case "/api/ps":
			if unload.Load() {
				fmt.Fprint(w, `{"models":[]}`)
			} else {
				fmt.Fprint(w, `{"models":[{"name":"embed-chat"},{"name":"old-chat"},{"name":"vision-only"},{"name":"embed-broken"}]}`)
			}
		case "/api/show":
			var req struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || caps[req.Model] == "" {
				t.Errorf("unexpected show request %q: %v", req.Model, err)
				http.Error(w, "invalid model", http.StatusBadRequest)
			} else if req.Model == "embed-broken" {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			} else if caps[req.Model] == "null" {
				fmt.Fprint(w, `{}`)
			} else {
				fmt.Fprintf(w, `{"capabilities":%s}`, caps[req.Model])
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer h.Close()
	cfg := &config.Config{}
	e, err := NewEngine(t.Context(), h.URL, cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"plain": "embedding", "embed-chat": "LLM", "bge-reranker": "embedding", "old-chat": "LLM"}
	for _, stopped := range []bool{false, true} {
		unload.Store(stopped)
		if stopped {
			delete(want, "embed-chat")
			delete(want, "old-chat")
		}
		inventory, err := e.ListModels(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, m := range inventory {
			got[m.Name] = m.Type
		}
		if !maps.Equal(got, want) {
			t.Errorf("unloaded=%t inventory=%v, want %v", stopped, got, want)
		}
		for name := range caps {
			if e.SupportsModel(name, cfg) != (want[name] != "") || e.SupportsEmbedding(name) != (want[name] == "embedding") {
				t.Errorf("unloaded=%t dispatch eligibility for %q disagrees with expected type %q", stopped, name, want[name])
			}
		}
	}
}
