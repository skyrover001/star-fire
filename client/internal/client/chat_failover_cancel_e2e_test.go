//go:build failover_e2e

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	gwconfig "star-fire/config"
	"star-fire/internal/models"
	"star-fire/pkg/public"
)

func (f *failoverFixture) cancelRequest(ctx context.Context, cancel context.CancelFunc) {
	f.t.Helper()
	f.mu.Lock()
	serverCtx := f.requestCtx
	f.mu.Unlock()
	cancel()
	if serverCtx == nil {
		f.t.Fatal("request did not reach gateway")
	}
	select {
	case <-serverCtx.Done():
	case <-ctx.Done():
		f.t.Fatal("gateway did not observe downstream cancellation")
	}
}

func (f *failoverFixture) assertAdmitted(at time.Time, cooling string) {
	f.t.Helper()
	p := models.ChatSelection{Model: "M", Direct: true, Cap: models.ChatPrice{IPPM: 3, OPPM: 8, CIPPM: 1}, Bindings: gwconfig.Config.ChatFailoverBindings}
	list := f.s.ChatCandidates(p)
	if len(list) != 2 {
		f.t.Fatalf("expected both candidates back in inventory: %+v", list)
	}
	for _, candidate := range list {
		ok, _, err := f.s.AdmitChat(f.t.Context(), candidate, "M", at, false, 0)
		if err != nil || ok != (candidate.BackendID != cooling) {
			f.t.Fatalf("candidate %s admitted=%t, cooling=%q err=%v", candidate.Key, ok, cooling, err)
		}
	}
}

func (f *failoverFixture) lateUsage(fp string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 3*time.Second)
	defer cancel()
	conn, err := openResponseConn(ctx, f.gateway.URL, fp)
	if err != nil {
		f.t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetReadDeadline(deadline); err != nil {
		f.t.Fatal(err)
	}
	// The gateway may close the upgraded socket before the late usage can be written.
	_ = conn.WriteJSON(public.WSMessage{Type: public.MESSAGE_STREAM, FingerPrint: fp, Content: json.RawMessage(`{"choices":[],"usage":` + testUsage + `}`)})
	_, _, err = conn.ReadMessage()
	var netErr net.Error
	if err == nil || errors.As(err, &netErr) && netErr.Timeout() {
		f.t.Fatalf("gateway did not close late response connection: %v", err)
	}
	if sockets := f.responseSockets(); !slices.Equal(sockets, []string{fp, fp}) {
		f.t.Fatalf("late usage did not reconnect on the cancelled fingerprint: %v", sockets)
	}
}

func TestFailoverE2ECancel(t *testing.T) {
	const path = "chat/completions"
	for _, visible := range []bool{false, true} {
		t.Run(map[bool]string{false: "personal-awaiting-first-frame", true: "personal-after-first-event"}[visible], func(t *testing.T) {
			f := newFailoverFixture(t)
			started, stopped, teardown := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(teardown)
			start, stop := sync.OnceFunc(func() { close(started) }), sync.OnceFunc(func() { close(stopped) })
			f.backend("personal", "A", quoteA, func(w http.ResponseWriter, r *http.Request, _ bool) {
				if visible {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first-from-A\"}}]}\n\n")
					w.(http.Flusher).Flush()
				}
				start()
				select {
				case <-r.Context().Done():
					stop()
				case <-teardown:
				}
			})
			f.backend("direct", "B", quoteB, chatSuccess)
			limit, end := context.WithTimeout(t.Context(), 5*time.Second)
			defer end()
			ctx, cancel := context.WithCancel(limit)
			defer cancel()
			at := time.Now()
			if visible {
				r, err := f.request(ctx, path, requestBody(path, true), f.key)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Body.Close()
				scanner := bufio.NewScanner(r.Body)
				if r.StatusCode != 200 || !scanner.Scan() || !strings.Contains(scanner.Text(), "first-from-A") {
					t.Fatalf("missing first visible event: %s %q, %v", r.Status, scanner.Text(), scanner.Err())
				}
				f.cancelRequest(limit, cancel)
			} else {
				done := f.startPost(ctx, f.key, path, requestBody(path, true))
				awaitInference(t, limit, started)
				f.cancelRequest(limit, cancel)
				if got := <-done; !errors.Is(got.err, context.Canceled) {
					t.Fatalf("downstream received %+v", got)
				}
			}
			awaitInference(t, limit, stopped)
			f.waitHandlers(1)
			f.released()
			fps := f.responseSockets()
			if len(fps) != 1 {
				t.Fatalf("response sockets: %v", fps)
			}
			f.lateUsage(fps[0])
			f.sequence("A")
			f.ledger("", 0)
			f.assertAdmitted(at, "")
		})
	}

	for _, phase := range []string{"short-wait", "before-migration"} {
		t.Run(phase, func(t *testing.T) {
			f := newFailoverFixture(t)
			entered, resume := make(chan struct{}), make(chan struct{})
			open := sync.OnceFunc(func() { close(resume) })
			defer open()
			pause := sync.OnceFunc(func() { close(entered); <-resume })
			var failed atomic.Bool
			body := requestBody(path, false)
			if phase == "short-wait" {
				f.s.Affinity = models.NewMemoryAffinityStore(time.Hour, time.Minute, 100)
				t.Cleanup(f.s.Affinity.Close)
			}
			f.backend("personal", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
				if phase == "short-wait" {
					if !failed.Swap(true) {
						chatSuccess(w, r, stream)
						return
					}
					chatHTTPError(429, `{"error":{"code":"rate_limit_exceeded"}}`, "1")(w, r, stream)
					return
				}
				failed.Store(true)
				chatHTTPError(402, `{"error":{"code":"insufficient_balance"}}`, "")(w, r, stream)
			})
			f.backend("direct", "B", quoteB, chatSuccess)
			finished := 1
			if phase == "short-wait" {
				assertAnswer(t, path, false, f.post(path, body, 200)) // Establish real affinity with A.
				finished++
				observeChatLog(t, func(line string) {
					if strings.Contains(line, " retry=wait_same ") {
						pause()
					}
				})
			} else {
				// The price-cap read for B occurs after A's isolation has been recorded.
				if err := f.s.DB.Callback().Query().Before("gorm:query").Register("fixture:pause_migration", func(tx *gorm.DB) {
					if tx.Statement.Table == "user_model_price_caps" && failed.Load() {
						pause()
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			limit, end := context.WithTimeout(t.Context(), 5*time.Second)
			defer end()
			ctx, cancel := context.WithCancel(limit)
			defer cancel()
			at := time.Now()
			done := f.startPost(ctx, f.key, path, body)
			awaitInference(t, limit, entered)
			f.cancelRequest(limit, cancel)
			open()
			if got := <-done; !errors.Is(got.err, context.Canceled) {
				t.Fatalf("downstream received %+v", got)
			}
			f.waitHandlers(finished)
			f.released()
			if phase == "short-wait" {
				f.sequence("A", "A")
				f.ledgerAt("A", 1, quoteA)
			} else {
				f.sequence("A")
				f.ledger("", 0)
			}
			f.assertAdmitted(at, "A")
		})
	}
}
