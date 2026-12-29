//go:build failover_e2e

package client

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	gwconfig "star-fire/config"
)

func TestFailoverE2EChatStreamEmptyAnswer(t *testing.T) {
	for _, tc := range []struct{ kind, path, choice, terminal string }{
		{"direct", "chat/completions", `{"delta":{"role":"assistant","content":""}}`, `"content":""`},
		{"personal", "messages", `{"finish_reason":"stop"}`, `"type":"message_stop"`},
		{"direct", "responses", `{"delta":{},"finish_reason":"stop"}`, `"type":"response.completed"`},
	} {
		t.Run(tc.kind+"/"+tc.path, func(t *testing.T) {
			f := newFailoverFixture(t)
			winner := f.backend(tc.kind, "A", quoteA, func(w http.ResponseWriter, _ *http.Request, _ bool) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[%s]}\n\ndata: {\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", tc.choice, testUsage)
			})
			f.backend("direct", "B", quoteB, chatSuccess)
			body := f.post(tc.path, requestBody(tc.path, true), 200)
			if strings.Count(body, tc.terminal) != 1 || tc.path != "messages" && strings.Count(body, "data: [DONE]") != 1 {
				t.Fatalf("incomplete empty answer: %s", body)
			}
			f.sequence("A")
			f.ledgerAt(winner, 1, quoteA)
			f.released()
		})
	}
}

func TestFailoverE2EUsageBeforeChoice(t *testing.T) {
	const provisional = `{"prompt_tokens":9000,"completion_tokens":9,"total_tokens":9009}`
	for _, mode := range []string{"off", "enforce"} {
		for _, kind := range []string{"direct", "personal"} {
			for _, path := range []string{"chat/completions", "messages", "responses"} {
				for _, end := range []string{"early-only", "replaced", "cut"} {
					t.Run(strings.Join([]string{mode, kind, path, end}, "/"), func(t *testing.T) {
						f := newFailoverFixture(t)
						gwconfig.Config.ChatFailoverMode = mode
						if end == "cut" {
							f.checkCommittedStream(kind, path, provisional)
							return
						}
						winner := f.backend(kind, "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
							w.Header().Set("Content-Type", "text/event-stream")
							if end == "replaced" {
								fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\n", provisional)
								chatSuccess(w, r, stream)
								return
							}
							fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\n", testUsage)
							fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"only-from-B\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
						})
						body := f.post(path, requestBody(path, true), 200)
						assertAnswer(t, path, true, body)
						want, stale := `"total_tokens":1200`, `"total_tokens":9009`
						if path == "messages" {
							want, stale = `"output_tokens":200`, `"output_tokens":9`
						}
						if strings.Count(body, want) != 1 || strings.Contains(body, stale) {
							t.Fatalf("expected only the final usage: %s", body)
						}
						f.waitHandlers(1)
						f.sequence("A")
						f.expectLedger("caller", mode == "enforce", chatBill{winner, quoteA, 1})
						f.released()
					})
				}
			}
		}
	}
}

func TestFailoverE2EChatStreamWithoutChoices(t *testing.T) {
	const usage = `{"id":"fixture-private","choices":[],"usage":{"prompt_tokens":9000,"completion_tokens":9,"total_tokens":9009}}`
	for _, kind := range []string{"direct", "personal"} {
		for _, path := range []string{"chat/completions", "messages", "responses"} {
			for _, tc := range []struct {
				mode, name string
				withUsage  bool
				withBackup bool
			}{
				{"enforce", "usage-only", true, true},
				{"enforce", "done-only", false, true},
				{"enforce", "no-backup", true, false},
				{"enforce", "done-no-backup", false, false},
				{"off", "usage-only", true, true},
				{"shadow", "done-only", false, true},
				{"shadow", "no-backup", true, false},
			} {
				t.Run(strings.Join([]string{tc.mode, kind, path, tc.name}, "/"), func(t *testing.T) {
					f := newFailoverFixture(t)
					gwconfig.Config.ChatFailoverMode = tc.mode
					f.backend(kind, "A", quoteA, func(w http.ResponseWriter, _ *http.Request, _ bool) {
						w.Header().Set("Content-Type", "text/event-stream")
						if tc.withUsage {
							fmt.Fprintf(w, "data: %s\n\n", usage)
							w.(http.Flusher).Flush()
						}
						fmt.Fprint(w, "data: [DONE]\n\n")
					})
					if tc.withBackup {
						winner := f.backend("direct", "B", quoteB, chatSuccess)
						body := f.post(path, requestBody(path, true), 200)
						assertAnswer(t, path, true, body)
						if strings.Contains(body, "fixture-private") || strings.Contains(body, `"total_tokens":9009`) {
							t.Fatalf("losing usage reached the caller: %s", body)
						}
						f.sequence("A", "B")
						f.expectLedger("caller", tc.mode == "enforce", chatBill{winner, quoteB, 1})
					} else {
						body := f.post(path, requestBody(path, true), 503)
						if tc.mode == "enforce" {
							code := "no_available_backend"
							if path == "messages" {
								code = "overloaded_error"
							}
							assertPublicError(t, body, path, code)
						} else if !strings.Contains(body, "All clients failed") {
							t.Fatalf("expected legacy retry exhaustion, got %s", body)
						}
						f.sequence("A")
						f.ledger("", 0)
					}
					f.released()
				})
			}
		}
	}
}
