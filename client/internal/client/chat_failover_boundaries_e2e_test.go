//go:build failover_e2e

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"star-fire/client/internal/config"
	gwconfig "star-fire/config"
	"star-fire/internal/models"
)

func assertPublicError(t *testing.T, body, path, code string) {
	t.Helper()
	var ev struct {
		Type  string
		Error struct{ Type, Code, Message string }
	}
	if err := json.Unmarshal([]byte(body), &ev); err != nil || ev.Error.Message == "" || strings.Contains(body, "fixture-private") {
		t.Fatalf("invalid public error: %s", body)
	}
	if path == "messages" {
		if ev.Type != "error" || ev.Error.Type != code {
			t.Fatalf("unexpected Messages error: %s", body)
		}
	} else if ev.Error.Code != code {
		t.Fatalf("unexpected error: %s", body)
	}
}

func TestFailoverE2ENoCandidate(t *testing.T) {
	for _, tc := range []struct{ reason, path string }{
		{"cache-cap", "messages"}, {"same-billing", "responses"}, {"same-quota", "chat/completions"}, {"unknown-account", "messages"}, {"disabled", "responses"}, {"absent", "chat/completions"}, {"unreadable-cap", "chat/completions"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newFailoverFixture(t)
			script := chatHTTPError(402, `{"error":{"message":"fixture-private"}}`, "")
			if tc.reason == "same-quota" {
				script = chatHTTPError(429, `{"error":{"message":"week allocated quota exceeded"}}`, "")
			}
			f.backend("personal", "A", quoteA, script)
			a, b := binding("A"), binding("B")
			q := quoteB
			switch tc.reason {
			case "cache-cap":
				q.CIPPM = 1.01
			case "same-billing":
				b.Billing = a.Billing
			case "same-quota":
				a.Provider, b.Provider, b.Quota = "coding_plan", "coding_plan", a.Quota
			case "unknown-account":
				b.Billing = ""
			}
			if tc.reason != "absent" {
				f.backend("direct", "B", q, chatSuccess)
			}
			gwconfig.Config.ChatFailoverBindings["personal:A/proxy"] = a
			gwconfig.Config.ChatFailoverBindings["direct:B"] = b
			if tc.reason == "disabled" {
				gwconfig.Config.DirectBackendsEnabled = false
			}
			if tc.reason == "unreadable-cap" {
				if err := f.s.DB.Migrator().DropTable(&models.UserModelPriceCap{}); err != nil {
					t.Fatal(err)
				}
			}
			body := f.post(tc.path, requestBody(tc.path, true), 503)
			code := "no_available_backend"
			if tc.path == "messages" {
				code = "overloaded_error"
			}
			assertPublicError(t, body, tc.path, code)
			if tc.reason == "unreadable-cap" {
				f.sequence()
			} else {
				f.sequence("A")
			}
			f.ledger("", 0)
			f.released()
		})
	}
}

func cutUpstream(w http.ResponseWriter, _ *http.Request, _ bool) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func TestFailoverE2ECommittedStream(t *testing.T) {
	for _, kind := range []string{"direct", "personal"} {
		for _, path := range []string{"chat/completions", "messages", "responses"} {
			t.Run(kind+"/"+path, func(t *testing.T) {
				newFailoverFixture(t).checkCommittedStream(kind, path, "")
			})
		}
	}
}

// Truncate A only after the caller has actually read its text, not just metadata.
func (f *failoverFixture) checkCommittedStream(kind, path, earlyUsage string) {
	t := f.t
	t.Helper()
	gate := make(chan struct{})
	proceed := sync.OnceFunc(func() { close(gate) })
	defer proceed()
	f.backend(kind, "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
		w.Header().Set("Content-Type", "text/event-stream")
		if earlyUsage != "" {
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\n", earlyUsage)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"first-from-A\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-gate:
		}
		cutUpstream(w, r, stream)
	})
	f.backend("direct", "B", quoteB, chatSuccess)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := f.request(ctx, path, requestBody(path, true), f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected HTTP response %s %s", r.Status, r.Header.Get("Content-Type"))
	}
	var terminal []string
	var text strings.Builder
	scanner := bufio.NewScanner(r.Body)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			terminal = append(terminal, data)
			continue
		}
		var ev struct{ Type string }
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case "error", "message_stop", "response.completed", "response.failed":
			terminal = append(terminal, ev.Type)
		}
		text.WriteString(data)
		if strings.Contains(data, "first-from-A") {
			proceed()
		}
	}
	want := map[string][]string{"chat/completions": {"[DONE]"}, "messages": {"error"}, "responses": {"response.failed", "[DONE]"}}[path]
	if scanner.Err() != nil || !slices.Equal(terminal, want) || strings.Count(text.String(), "first-from-A") != 1 || strings.Contains(text.String(), "only-from-B") || strings.Contains(text.String(), `"total_tokens":9009`) || strings.Contains(text.String(), `"output_tokens":9`) {
		t.Fatalf("events=%v body=%s err=%v", terminal, text.String(), scanner.Err())
	}
	f.waitHandlers(1)
	f.sequence("A")
	f.ledger("", 0)
	f.released()
}

func (f *failoverFixture) nativeNode(name, protocol string, q models.ChatPrice, script chatScript) {
	f.t.Helper()
	f.node(name, q, []config.ProxyBackend{{Name: "proxy", Format: protocol, Enabled: true, APIKey: "fixture", BaseURL: f.upstream(name, script)}})
	gwconfig.Config.ChatFailoverBindings["personal:"+name+"/proxy"] = binding(name)
}

func TestFailoverE2ERateLimitRecovery(t *testing.T) {
	t.Run("retry-after-cools-then-recovers", func(t *testing.T) {
		f := newFailoverFixture(t)
		var aCalls atomic.Int32
		a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
			if aCalls.Add(1) == 1 {
				chatHTTPError(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded"}}`, "2")(w, r, stream)
				return
			}
			chatSuccess(w, r, stream)
		})
		b := f.backend("direct", "B", quoteB, chatSuccess)
		body := requestBody("chat/completions", false)

		assertAnswer(t, "chat/completions", false, f.post("chat/completions", body, 200))
		f.sequence("A", "B")
		assertAnswer(t, "chat/completions", false, f.post("chat/completions", body, 200))
		f.sequence("A", "B", "B")
		time.Sleep(2100 * time.Millisecond)
		assertAnswer(t, "chat/completions", false, f.post("chat/completions", body, 200))
		f.sequence("A", "B", "B", "A")
		f.expectBills(chatBill{b, quoteB, 2}, chatBill{a, quoteA, 1})
		f.released()
	})

	t.Run("affinity-waits-for-short-window", func(t *testing.T) {
		f := newFailoverFixture(t)
		f.s.Affinity = models.NewMemoryAffinityStore(time.Hour, time.Minute, 100)
		t.Cleanup(f.s.Affinity.Close)
		var aCalls atomic.Int32
		f.backend("personal", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
			if aCalls.Add(1) == 2 {
				chatHTTPError(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded"}}`, "1")(w, r, stream)
				return
			}
			chatSuccess(w, r, stream)
		})
		f.backend("direct", "B", quoteB, chatSuccess)
		body := requestBody("chat/completions", false)

		assertAnswer(t, "chat/completions", false, f.post("chat/completions", body, 200))
		assertAnswer(t, "chat/completions", false, f.post("chat/completions", body, 200))
		f.sequence("A", "A", "A")
		f.ledgerAt("A", 2, quoteA)
		f.released()
	})

	t.Run("total-dispatches-remain-bounded", func(t *testing.T) {
		f := newFailoverFixture(t)
		for _, id := range []string{"A", "B", "C", "D"} {
			f.backend("direct", id, quoteA, chatHTTPError(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded"}}`, "2"))
		}
		assertPublicError(t, f.post("chat/completions", requestBody("chat/completions", false), 503), "chat/completions", "no_available_backend")
		f.sequence("A", "B", "C")
		f.ledger("", 0)
		f.released()
	})
}

func TestFailoverE2EReplaySafety(t *testing.T) {
	for _, tc := range []struct{ name, path, format, fields string }{
		{"responses", "responses", "responses", `"input":"hello","previous_response_id":"resp_A"`},
		{"item-reference", "responses", "responses", `"input":[{"type":"item_reference","id":"msg_1"},{"role":"user","content":"hello"}]`},
		{"messages", "messages", "anthropic", `"max_tokens":32,"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.nativeNode("A", tc.format, quoteA, cutUpstream)
			f.nativeNode("B", tc.format, quoteB, chatSuccess)
			req := `{"model":"M","stream":true,` + tc.fields + "}"
			assertPublicError(t, f.post(tc.path, req, 502), tc.path, "upstream_result_unknown")
			f.sequence("A")
			f.ledger("", 0)
			f.released()
		})
	}
	for _, mode := range []string{"off", "shadow", "enforce"} {
		for _, protocol := range []string{"responses", "openai"} {
			t.Run("encrypted-"+mode+"/"+protocol, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				f.backend("direct", "A", quoteA, cutUpstream, protocol)
				f.backend("direct", "B", quoteA, formatSuccess(protocol), protocol)
				status := http.StatusServiceUnavailable
				if mode == "enforce" {
					status = http.StatusBadGateway
				}
				body := f.post("responses", fmt.Sprintf(encryptedHistory, true), status)
				if mode == "enforce" {
					assertPublicError(t, body, "responses", "upstream_result_unknown")
				}
				f.waitHandlers(1)
				f.sequence("A")
				f.expectBills()
				f.released()
			})
		}
	}
	t.Run("lossless-replay", func(t *testing.T) {
		f := newFailoverFixture(t)
		f.backend("personal", "A", quoteA, cutUpstream)
		winner := f.backend("direct", "B", quoteB, chatSuccess)
		const body = `{"model":"M","messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"data:fixture"}}]},{"role":"assistant","tool_calls":[{"id":"call-123","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-123","content":"ok"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"reasoning_effort":"medium","vendor_option":42}`
		assertAnswer(t, "chat/completions", false, f.post("chat/completions", body, 200))
		f.sequence("A", "B")
		f.mu.Lock()
		for _, raw := range f.bodies {
			var got, want map[string]json.RawMessage
			if json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(body), &want) != nil {
				t.Error("invalid inference JSON")
			}
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want)
			var genericG, genericW any
			_ = json.Unmarshal(g, &genericG)
			_ = json.Unmarshal(w, &genericW)
			g, _ = json.Marshal(genericG)
			w, _ = json.Marshal(genericW)
			if string(g) != string(w) {
				t.Errorf("replay changed request: %s", raw)
			}
		}
		f.mu.Unlock()
		f.ledger(winner, 1)
		f.released()
	})
}

func TestFailoverE2EUncommittedFailure(t *testing.T) {
	for _, tc := range []struct {
		kind, path, payload string
		stream              bool
	}{
		{"direct", "responses", `{"error":{"type":"overloaded_error"}}`, true},
		{"personal", "messages", `{"error":{"type":"overloaded_error"}}`, false},
		{"direct", "chat/completions", `{invalid`, false},
		{"personal", "chat/completions", ": keepalive\n\ndata: {\"error\":{\"type\":\"overloaded_error\"}}\n\n", true},
	} {
		t.Run(tc.kind+"/"+tc.path, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.backend(tc.kind, "A", quoteA, func(w http.ResponseWriter, _ *http.Request, _ bool) {
				if strings.HasPrefix(tc.payload, ":") {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, tc.payload)
			})
			winner := f.backend("direct", "B", quoteB, chatSuccess)
			assertAnswer(t, tc.path, tc.stream, f.post(tc.path, requestBody(tc.path, tc.stream), 200))
			f.sequence("A", "B")
			f.ledger(winner, 1)
			f.released()
		})
	}
}
