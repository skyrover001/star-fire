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
)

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
