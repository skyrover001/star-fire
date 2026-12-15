package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"star-fire/internal/models"
	"star-fire/pkg/public"

	"github.com/gorilla/websocket"
)

func connectAttemptTestNode(t *testing.T, server *models.Server) (*models.Client, *websocket.Conn) {
	t.Helper()
	control, peer := streamSocketPair(t)
	client := &models.Client{ID: "reconnecting", ControlConn: control}
	server.TrackClient(client)
	t.Cleanup(func() { client.CloseControl(); server.UntrackClient(client) })
	limit := 1
	if !server.PublishClient(client, []*public.Model{{Name: "chat"}}, 0, &limit) {
		t.Fatal("could not publish test node")
	}
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return client, peer
}

func TestNodeAttemptFailureReleasesPool(t *testing.T) {
	for _, failure := range []string{"send", "deadline", "disconnect"} {
		t.Run(failure, func(t *testing.T) {
			server := &models.Server{}
			client, peer := connectAttemptTestNode(t, server)
			node := reserveNodeAttempt(server, client, models.ChatSelection{Model: "chat"})
			if node == nil {
				t.Fatal("missing initial slot")
			}
			timeout := 5 * time.Second
			if failure == "deadline" {
				timeout = 250 * time.Millisecond
			} else if failure == "send" {
				// Fail the socket write after selection but before control cancellation.
				_ = client.ControlSocket().Close()
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := node.open(ctx, public.WSMessage{Type: public.MESSAGE}, time.Time{})
				node.close()
				done <- err
			}()
			var request public.WSMessage
			if failure != "send" {
				if err := peer.ReadJSON(&request); err != nil || request.Type != public.MESSAGE {
					t.Fatalf("read dispatch: %v, err=%v", request, err)
				}
				if failure == "disconnect" {
					client.CloseControl()
				}
			}
			err := <-done
			if err == nil || node.sent != (failure != "send") || node.fingerprint == "" || node.attached {
				t.Fatalf("unexpected failed dispatch: sent=%t attached=%t fingerprint=%q err=%v", node.sent, node.attached, node.fingerprint, err)
			}
			if failure == "deadline" {
				var abort public.WSMessage
				if !errors.Is(err, context.DeadlineExceeded) || peer.ReadJSON(&abort) != nil || abort.Type != public.CLOSE || abort.Content != public.ABORT || abort.FingerPrint != request.FingerPrint {
					t.Fatalf("missing timeout abort: %+v, err=%v", abort, err)
				}
			} else if failure == "disconnect" && !errors.Is(err, errNodeDisconnected) {
				t.Fatalf("expected control disconnect, got %v", err)
			}
			if n := client.GetActiveConnections(); n != 0 || server.AttachResponse(node.fingerprint, peer) {
				t.Fatalf("failed attempt still accepts responses or holds %d slots", n)
			}
		})
	}
}

func TestNodeAttemptReplacementKeepsNewSlot(t *testing.T) {
	server := &models.Server{}
	old, peer := connectAttemptTestNode(t, server)
	node := reserveNodeAttempt(server, old, models.ChatSelection{Model: "chat"})
	if node == nil {
		t.Fatal("missing initial slot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		_, err := node.open(ctx, public.WSMessage{Type: public.MESSAGE}, time.Time{})
		opened <- err
	}()
	var request public.WSMessage
	if err := peer.ReadJSON(&request); err != nil {
		t.Fatal(err)
	}
	response, _ := streamSocketPair(t)
	if !server.AttachResponse(request.FingerPrint, response) {
		t.Fatal("missing response waiter")
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	replacement, _ := connectAttemptTestNode(t, server)
	replacementAttempt := reserveNodeAttempt(server, replacement, models.ChatSelection{Model: "chat"})
	if replacementAttempt == nil {
		t.Fatal("could not reserve replacement")
	}
	defer replacementAttempt.close()
	_ = response.SetReadDeadline(time.Now().Add(time.Second))
	_, _, err := response.ReadMessage()
	var netErr net.Error
	if err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
		t.Fatalf("replacing control did not close the attached response: %v", err)
	}
	node.close()
	if old.GetActiveConnections() != 0 || replacement.GetActiveConnections() != 1 || server.AttachResponse(request.FingerPrint, peer) {
		t.Fatalf("old cleanup corrupted pool: old=%d replacement=%d", old.GetActiveConnections(), replacement.GetActiveConnections())
	}
}

func TestNodeStreamFirstFrameTimeoutIgnoresKeepalives(t *testing.T) {
	gateway, node := streamSocketPair(t)
	for _, frame := range []public.WSMessage{
		{Type: public.PING}, {Type: public.PONG}, {Type: public.KEEPALIVE},
		{Type: public.MESSAGE_STREAM, Content: json.RawMessage(`{"type":"ping"}`)},
		{Type: public.MESSAGE_STREAM, Content: json.RawMessage(`{"choices":[],"usage":null}`)},
		{Type: public.MESSAGE_STREAM, Content: json.RawMessage(`{"metadata":{}}`)},
	} {
		if err := node.WriteJSON(frame); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	r := &nodeResponseReader{conn: gateway, fingerprint: "waiting", window: 100 * time.Millisecond, totalDeadline: start.Add(2 * time.Second)}
	r.setWindow(start, "first frame timeout")
	original := r.deadline
	frame, err := r.readFrame()
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() || !strings.Contains(err.Error(), "first frame timeout (fingerprint waiting)") || !r.deadline.Equal(original) || r.progressFrames != 0 || !r.lastProgress.IsZero() {
		t.Fatalf("keepalives changed first-frame handling: frame=%s deadline=%v error=%v", frame.Type, r.deadline, err)
	}
}

func TestNodeResponseDisconnectTrace(t *testing.T) {
	for _, reason := range []string{"attempt_cleanup", "request_ctx_done", "control_ctx_done"} {
		t.Run(reason, func(t *testing.T) {
			var trace strings.Builder
			previous := log.Writer()
			log.SetOutput(&trace)
			defer log.SetOutput(previous)

			server := &models.Server{}
			client, control := connectAttemptTestNode(t, server)
			gateway, peer := streamSocketPair(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			attempt := reserveNodeAttempt(server, client, models.ChatSelection{Model: "chat"})
			go func() {
				var dispatch public.WSMessage
				if err := control.ReadJSON(&dispatch); err == nil {
					server.AttachResponse(dispatch.FingerPrint, gateway)
				}
			}()
			func() {
				defer attempt.close()
				deadline, _ := ctx.Deadline()
				reader, err := attempt.open(ctx, public.WSMessage{Type: public.MESSAGE}, deadline)
				if err != nil {
					t.Fatal(err)
				}
				for _, frame := range []public.WSMessage{
					{Type: public.KEEPALIVE},
					{Type: public.MESSAGE_STREAM, Content: json.RawMessage(`{"choices":[{"delta":{"content":"private-token"}}]}`)},
				} {
					if err := peer.WriteJSON(frame); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := reader.readFrame(); err != nil {
					t.Fatal(err)
				}
				switch reason {
				case "attempt_cleanup":
					_ = peer.Close() // No WebSocket close frame.
				case "request_ctx_done":
					cancel()
				case "control_ctx_done":
					client.CloseControl()
				}
				if _, err := reader.readFrame(); err == nil {
					t.Fatal("expected a read error after disconnect")
				}
			}()
			log.SetOutput(previous)
			text := trace.String()
			prefix := "side=gateway fp=" + attempt.fingerprint + " event="
			read := strings.Index(text, prefix+"response_ws_read_error")
			closeAt := strings.Index(text, prefix+"response_ws_close reason="+reason)
			abortEvent := "abort_write"
			if reason == "control_ctx_done" {
				abortEvent = "abort_skipped"
			}
			abort := strings.Index(text, prefix+abortEvent)
			if read < 0 || closeAt < 0 || abort < read || abort < closeAt || (read < closeAt) != (reason == "attempt_cleanup") ||
				!strings.Contains(text, "progress_frames=1 idle_ms=") || strings.Contains(text, "idle_ms=-1") || strings.Contains(text, "private-token") {
				t.Fatalf("unexpected disconnect trace:\n%s", text)
			}
			if reason == "attempt_cleanup" && (!strings.Contains(text, "1006") || !strings.Contains(text, "request_ctx=<nil> control_ctx=<nil>")) {
				t.Fatalf("missing peer-close evidence:\n%s", text)
			}
		})
	}
}

func TestNodeStreamTotalTimeoutDespiteProgress(t *testing.T) {
	gateway, node := streamSocketPair(t)
	start := time.Now()
	r := &nodeResponseReader{conn: gateway, fingerprint: "busy", window: 250 * time.Millisecond, totalDeadline: start.Add(450 * time.Millisecond)}
	r.setWindow(start, "first frame timeout")
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	chunk := public.WSMessage{Type: public.MESSAGE_STREAM, Content: json.RawMessage(`{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`)}
	for received := 0; received < 50; received++ {
		if err := node.WriteJSON(chunk); err != nil {
			t.Fatal(err)
		}
		if _, err := r.readFrame(); err != nil {
			var timeout net.Error
			if received < 2 || !errors.As(err, &timeout) || !timeout.Timeout() || !strings.Contains(err.Error(), "chat total timeout (fingerprint busy)") || time.Now().Before(r.totalDeadline) {
				t.Fatalf("after %d chunks: %v", received, err)
			}
			return
		}
		<-ticker.C
	}
	t.Fatal("continued receiving chunks past the total deadline")
}

func TestNodePoolWireUpdates(t *testing.T) {
	for _, frame := range []string{public.REGISTER, public.PONG} {
		t.Run(frame, func(t *testing.T) {
			client := &models.Client{}
			apply := func(content string) error {
				raw := json.RawMessage(content)
				if frame == public.REGISTER {
					var r public.ClientRegistration
					if err := decodeNodeUpdate(raw, &r); err != nil {
						return err
					}
					client.UpdateNodeInfo(r.Models, r.BandwidthMbps, r.MaxConnections)
				} else {
					var p public.PPMessage
					if err := decodeNodeUpdate(raw, &p); err != nil {
						return err
					}
					client.UpdateNodeInfo(p.AvailableModels, p.BandwidthMbps, p.MaxConnections)
				}
				return nil
			}
			for _, tc := range []struct {
				json    string
				want    int
				invalid bool
			}{
				{`{"max_connections":4}`, 4, false}, {`{}`, 4, false},
				{`{"max_connections":null}`, 4, true}, {`{"max_connections":-1}`, 4, true},
				{`{"max_connections":"2"}`, 4, true}, {`{"max_connections":1.5}`, 4, true},
				{`{"max_connections":0}`, 0, false},
			} {
				if err := apply(tc.json); (err != nil) != tc.invalid || client.MaxConnectionsOverride != tc.want {
					t.Fatalf("%s: limit=%d err=%v, want limit=%d invalid=%t", tc.json, client.MaxConnectionsOverride, err, tc.want, tc.invalid)
				}
			}
		})
	}
}

func TestHeartbeatLatencyIgnoresUnsolicitedModelUpdate(t *testing.T) {
	client := &models.Client{}
	pong := &public.PPMessage{Timestamp: strconv.FormatInt(time.Now().UnixMilli(), 10)}

	if latency, matched := heartbeatLatency(client, pong); matched || latency != 0 {
		t.Fatalf("unsolicited model update matched heartbeat: latency=%d matched=%v", latency, matched)
	}
}

func TestHeartbeatLatencyMatchesCurrentPing(t *testing.T) {
	client := &models.Client{LastPingTime: time.Now().Add(-10 * time.Millisecond).UnixMilli()}
	pong := &public.PPMessage{Timestamp: strconv.FormatInt(client.LastPingTime, 10)}

	latency, matched := heartbeatLatency(client, pong)
	if !matched || latency < 0 || latency > 1000 {
		t.Fatalf("current heartbeat not matched: latency=%d matched=%v", latency, matched)
	}
}
