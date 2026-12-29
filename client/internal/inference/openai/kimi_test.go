package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"star-fire/pkg/public"
)

func TestKimiNonStreamRequestBody(t *testing.T) {
	const sampling = `"temperature":0,"top_p":0,"vendor_options":{"custom":false}`
	const extensions = `"thinking":{"type":"disabled"},"enable_thinking":false`
	const none = `,"reasoning_effort":"none"`
	const high = `,"reasoning_effort":"high"`
	for _, tt := range []struct {
		model        string
		raw          bool
		params, want string
	}{
		{"kimi-k2", true, sampling + none, sampling},
		{"Moonshot-v1-8k", true, sampling + none, sampling},
		{"moonshot-v1-32k", true, sampling + high, sampling + high},
		{"moonshot-v1-128k", false, extensions + none, extensions},
	} {
		t.Run(tt.model, func(t *testing.T) {
			body := func(params string) string {
				return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],%s}`, tt.model, params)
			}
			var req public.ExtendedChatRequest
			input := []byte(body(tt.params))
			if err := json.Unmarshal(input, &req); err != nil {
				t.Fatal(err)
			}
			if tt.raw {
				req.RawBody = input
			}
			frames, err := runNodeStream(t, req, func(w http.ResponseWriter, r *http.Request) {
				var got map[string]any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				checkJSON(t, got, body(tt.want))
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[]}`)
			})
			if err != nil || len(frames) != 2 || frames[0].Type != public.MESSAGE || frames[1].Type != public.CLOSE {
				t.Fatalf("non-stream response: frames=%+v, err=%v", frames, err)
			}
		})
	}
}
